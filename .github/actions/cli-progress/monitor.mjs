import {Worker, isMainThread, parentPort, workerData} from 'node:worker_threads'
import fs from 'node:fs'
import {join, resolve} from 'node:path'
import {fileURLToPath} from 'node:url'


const events = new Set(['scenario-start','scenario-finish','scenario-cleanup-start',
  'scenario-cleanup-finish','operation-start','operation-finish','operation-error',
  'command-start','command-finish','finalization-start','finalization-finish','assertion-result'])
const fields = {
  protocol: ['OUTLINE','XRAY','TRUST_TUNNEL','MIERU'],
  scenario: ['functional.configure','functional.start-stop-start','functional.core-connection',
    'functional.product-process-loss','functional.network-transition','functional.profile-switch'],
  operation_id: ['configure','connect','tunnel','routing','stability','throughput','disconnect',
    'cleanup','reconnect','second-tunnel','second-routing','leak','final-disconnect','process_loss'],
  command_name: ['powershell.exe','dobby-cli.exe','python.exe','python3','dobby-cli','ip'],
  outcome: ['success','failure','passed','failed','skipped']
}

function validProbe(row) {
  return ['8.8.8.8','1.1.1.1'].includes(row?.resolver) && [4,6].includes(row.family) &&
    ['udp','tcp'].includes(row.transport)
}

function probeLabel({resolver,family,transport}) {
  return {resolver: resolver === '8.8.8.8' ? 'google' : 'cloudflare',family,transport}
}

function numbers(row,keys) {
  const values = {}
  for (const key of keys) {
    if (Number.isSafeInteger(row?.[key]) && row[key]>=0 && row[key]<1000000) values[key]=row[key]
  }
  return values
}

// Reconstruct records. Never publish raw lines, command arguments, exception text or endpoint names.
export function update(state, line) {
  if (line.length > 16384) return
  if (line.startsWith('windows_transition_tls ')) {
    const timing = {}
    for (const token of line.trim().split(' ')) {
      const match = /^(context_ms|handshake_ms|send_ms|headers_wait_ms)=(\d{1,8})$/.exec(token)
      if (match) timing[match[1]] = Number(match[2])
      if (/^handshake_start_ms=\d{13}$/.test(token)) timing.handshake_start_ms = Number(token.split('=')[1])
    }
    state.tls = timing
    return
  }
  if (/^windows_transition_(not_ready|ready) /.test(line)) {
    const timing = {}
    for (const token of line.trim().split(' ')) {
      const match = /^(spent_(?:handshake|context|headers|body|send|connect)_ms|connect_ms|tls_setup_ms|response_budget_ms|route_ms|snapshot_ms|os_code)=(\d{1,8})$/.exec(token)
      if (match) timing[match[1]] = Number(match[2])
    }
    for (const field of ['stage','reason','waiting_for']) {
      const match = line.trim().match(new RegExp(' ' + field + '=(bind|connect|tls|request|response|timeout|reset|connection|os_error|headers|body)(?: |$)'))
      if (match) timing[field] = match[1]
    }
    delete state.tls
    state.https = {ready:line.startsWith('windows_transition_ready '), ...timing}
    return
  }
  let row
  try { row = JSON.parse(line) } catch { return }
  if (row?.kind !== 'dobbyvpn.functional.progress') return
  if (row.event === 'direct-dns-batch' && Array.isArray(row.probes)) {
    state.dns_batch = row.probes.slice(0,8).filter(validProbe).map(probe => ({
      ...probeLabel(probe), ...numbers(probe,['elapsed_ms']), success:probe.success === true
    }))
    return
  }
  if (row.event === 'direct-dns-evidence' && validProbe(row) && Array.isArray(row.capture_views)) {
    state.dns_evidence = {...probeLabel(row), ...numbers(row,['failure_ms','reply_ms','query_ms']),
      views: row.capture_views.slice(0,16).map(view =>
        numbers(view,['capture','queries','replies','query_ms','reply_ms','rcode']))}
    return
  }
  if (!events.has(row.event)) return
  if (row.event === 'scenario-start') {
    for (const key of Object.keys(state)) delete state[key]
  }
  if (row.event === 'operation-start') {
    delete state.command_name
    delete state.operation_id
  }
  if (row.event === 'operation-error') {
    // Cleanup and finalization can report the original profile after a switch.
    const fault = {}
    for (const key of ['protocol','operation_id','scenario']) {
      if (fields[key].includes(row[key])) fault[key] = row[key]
    }
    if (Number.isSafeInteger(row.connection_index) && row.connection_index >= 0 && row.connection_index < 1000000)
      fault.connection_index = row.connection_index
    if (['DNS_PROBE_AFTER_FAILED','LEAK_CONTROL_DNS_FAILED','NETWORK_TRANSITION_PROBE_FAILED',
         'NETWORK_TRANSITION_TIMEOUT'].includes(row.code)) fault.code = row.code
    state.fault = fault
  }
  state.event = row.event
  for (const [key, choices] of Object.entries(fields)) {
    if (choices.includes(row[key])) state[key] = row[key]
  }
  for (const key of ['command_index','connection_index']) {
    if (Number.isSafeInteger(row[key]) && row[key] >= 0 && row[key] < 1000000) state[key] = row[key]
  }
  if (typeof row.timestamp_utc === 'string' && /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z$/.test(row.timestamp_utc))
    state.utc = row.timestamp_utc
}

function readTail(root, parts, visit) {
  let path = root
  for (const part of parts) {
    path = join(path, part)
    if (fs.lstatSync(path).isSymbolicLink()) throw Error('unexpected link')
  }
  if (!fs.lstatSync(path).isFile()) throw Error('not a file')
  const fd = fs.openSync(path, fs.constants.O_RDONLY | (fs.constants.O_NOFOLLOW || 0))
  try {
    const {size} = fs.fstatSync(fd)
    const length = Math.min(size, 256 * 1024)
    const data = Buffer.alloc(length)
    const n = fs.readSync(fd, data, 0, length, size-length)
    const rows = data.toString('utf8',0,n).split('\n')
    for (const line of rows.slice(size > length ? 1 : 0,-1)) visit(line)
    return size
  } finally { fs.closeSync(fd) }
}

export function sample(root, state) {
  return readTail(root, ['torturer-cli','logs','functional.stdout.log'], line => update(state,line))
}

// The installed service log is normally copied only during teardown.
// Keep only numeric offsets and fixed result labels, never addresses or raw messages.
export function backend(root) {
  const events = []
  const backend_bytes = readTail(root,['DobbyVPN','Logs','backend.jsonl'],line => {
    if (line.length > 16384) return
    let row
    try { row=JSON.parse(line) } catch { return }
    if (row?.schema !== 'dobby.log/v1' || typeof row.message !== 'string' ||
        !Number.isSafeInteger(row.process_sequence) || row.process_sequence < 0) return
    const event = {seq_no:row.process_sequence}
    if (row.message.startsWith('[Xray-Core] socket_io ')) event.kind='io'
    else if (/^\[DIALER\] \[Xray\] (delayed )?TCP connect /.test(row.message)) event.kind='dial'
    else if (row.message.startsWith('[DIALER] [Outline] delayed TCP connect ')) event.kind='outline'
    else if (row.message === '[DNSCache] endpoint dial completed' && row.network === 'tcp' &&
             Number.isSafeInteger(row.duration_ms) && row.duration_ms >= 0) {
      event.kind='endpoint'
      event.duration_ms=row.duration_ms
    } else return
    if (/^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{1,9}Z$/.test(row.timestamp)) event.utc=row.timestamp
    for (const token of row.message.split(' ')) {
      const num=/^(stream_id|seq|begin_ms|end_ms|bytes|elapsed_ms|(?:primary|extra)_(?:start|end)_ms)=(\d{1,10})$/.exec(token)
      if (num) event[num[1]]=Number(num[2])
      const at=/^((?:primary|extra)_at_us)=(\d{16})$/.exec(token)
      if (event.kind==='outline' && at && Number.isSafeInteger(Number(at[2]))) event[at[1]]=Number(at[2])
      const label=/^(direction|error|primary_result|extra_result|extra_won|connected)=(read|write|true|false|success|error|deadline|cancelled)$/.exec(token)
      if (label) event[label[1]]=label[2]
    }
    events.push(event)
  })
  return {backend_bytes,transport:events.slice(-32)}
}

export function launcher(root) {
  const dir = fs.readdirSync(root).find(name => /^torturer-logs-cli-[a-z0-9_]+$/.test(name))
  const result = {}
  if (!dir) return result
  result.launcher_bytes = readTail(root,[dir,'raw.log'],line => {
    if (line.length > 16384 || !line.includes('dobbyvpn.local_vm.progress')) return
    let row
    try { row = JSON.parse(line) } catch { return }
    if (row?.kind !== 'dobbyvpn.local_vm.progress' || !['phase-start','phase-finish'].includes(row.event)) return
    const stage = row.command_label || row.phase
    if (['run','service-start','release-stop-service','service-identity','network-interface',
      'service-ready-pipe','functional','functional-suite','final-sustained-load','cleanup',
      'adapter-reset','finalization','service-stop'].includes(stage)) {
      result.launcher_stage = stage
      result.launcher_event = row.event
    }
  })
  return result
}

export async function publish(client, root, name, history) {
  const dir = fs.mkdtempSync(join(root,'cli-snapshot-'))
  const file = join(dir,'progress.json')
  fs.writeFileSync(file, JSON.stringify(history), {flag:'wx',mode:0o600})
  try {
    return await client.uploadArtifact(name,[file],dir,{retentionDays:1})
  } finally {
    fs.unlinkSync(file)
    fs.rmdirSync(dir)
  }
}

// Host-wide counters only. No addresses, interface names or process data.
export function linuxCounters(root='/proc') {
  const result = {}
  const read = path => fs.readFileSync(join(root,path),'utf8')
  try {
    const match = read('meminfo').match(/^MemAvailable:\s+(\d+) kB$/m)
    if (match) result.available_mib = Math.floor(Number(match[1])/1024)
  } catch { /* optional on restricted runners */ }
  try {
    const lines = read('net/snmp').split('\n').filter(line => line.startsWith('Tcp:'))
    const names = lines[0].trim().split(/\s+/)
    const values = lines[1].trim().split(/\s+/)
    if (names.length === values.length) {
      for (const key of ['ActiveOpens','AttemptFails','EstabResets','RetransSegs','OutSegs']) {
        const value = Number(values[names.indexOf(key)])
        if (Number.isSafeInteger(value) && value >= 0) result[key] = value
      }
    }
  } catch { /* no TCP counters */ }
  return result
}

export function guestProgress(root) {
  const guest = {}
  for (const name of ['status','phase','health']) {
    try {
      readTail(root,['torturer-cli','logs','vm-'+name+'.log'], line => {
        if (name==='status' && /^(booted|provisioned|ready|passed|failed)$/.test(line)) guest.status=line
        if (name==='phase' && /^(prepare|run|cleanup)$/.test(line)) guest.phase=line
        if (name==='health') {
          const route = /^route (\d{13}) (tun|uplink|other|unreachable|unknown)$/.exec(line)
          if (route) { guest.routeAtMs=Number(route[1]); guest.route=route[2] }
        }
        if (name==='health' && /^\d{1,10}( (?:-1|\d{1,15})){5}$/.test(line)) {
          const keys=['uptime','ActiveOpens','AttemptFails','EstabResets','RetransSegs','OutSegs']
          line.split(' ').forEach((value,i)=>{guest[keys[i]]=Number(value)})
        }
      })
    } catch { /* guest hasn't opened this channel yet */ }
  }
  return guest
}

// Bound only the diagnostic upload. A stalled SDK request must not own
// the upload slot forever or survive into a subsequent snapshot.
export async function uploadSnapshot(args, budgetMs = 60000) {
  const worker = new Worker(new URL(import.meta.url), {workerData:{args}})
  let timer
  try {
    await new Promise((resolve, reject) => {
      timer = setTimeout(() => reject(new Error('checkpoint deadline')), budgetMs)
      worker.once('message', ok => ok === true ? resolve() : reject(new Error('checkpoint failed')))
      worker.once('error', reject)
      worker.once('exit', () => reject(new Error('checkpoint exited')))
    })
  } finally {
    clearTimeout(timer)
    await worker.terminate()
  }
}

if (!isMainThread && workerData?.args) {
  try {
    const {DefaultArtifactClient} = await import('@actions/artifact')
    await new DefaultArtifactClient().uploadArtifact(...workerData.args)
    parentPort.postMessage(true)
  } catch {
    parentPort.postMessage(false)
  }
} else if (isMainThread && fs.realpathSync(resolve(process.argv[1])) === fileURLToPath(import.meta.url)) {
  const {RUNNER_TEMP: root, PLATFORM, WINDOWS_SHARD, GITHUB_RUN_ATTEMPT} = process.env
  const label = PLATFORM === 'windows' ? 'windows-' + WINDOWS_SHARD : 'linux'
  const client = {uploadArtifact: (...args) => uploadSnapshot(args)}
  const state = {}, history = []
  const start = Date.now()
  let uploadStatus = 'initial'
  let previous, changed = start, uploading = false, next = 0
  setInterval(async () => {
    const now = Date.now()
    const seconds = Math.floor((now-start)/1000)
    let bytes = null
    try { bytes = sample(root,state) } catch { /* not yet available */ }
    let outer = {}
    try { outer = launcher(root) } catch { /* launcher still starting */ }
    const progress = bytes + '/' + outer.launcher_bytes
    if (progress !== previous) { previous = progress; changed = now }
    const record = {seconds,bytes,uploadStatus,unchanged_s:Math.floor((now-changed)/1000),...outer,...state}
    if (PLATFORM === 'linux') record.host = linuxCounters()
    if (process.env.DOBBY_GUEST==='1') record.guest = guestProgress(root)
    let detail={}
    if (PLATFORM==='windows' && process.env.ProgramData) {
      try { detail=backend(process.env.ProgramData) } catch { detail={backend_available:false} }
    }
    history.push({...record,...detail})
    if (history.length > 300) history.shift()
    console.log('[cli-progress] ' + JSON.stringify(record))
    if (uploading || seconds < next) return
    uploading = true
    uploadStatus = 'pending'
    try {
      await publish(client,root,`cli-live-${label}-${GITHUB_RUN_ATTEMPT}-${seconds}`,history)
      uploadStatus = 'sent'
      next = seconds + 90
    } catch (error) {
      uploadStatus = error?.message === 'checkpoint deadline' ? 'stalled' : 'failed'
      console.log('::warning::CLI checkpoint unavailable, retaining history for next upload')
      next = seconds + 30
    } finally { uploading = false }
  }, 10000)
}
