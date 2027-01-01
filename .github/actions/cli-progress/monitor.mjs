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
    'cleanup','reconnect','second-tunnel','second-routing','final-disconnect','process_loss'],
  command_name: ['powershell.exe','dobby-cli.exe','python.exe','python3','dobby-cli','ip'],
  outcome: ['success','failure','passed','failed','skipped']
}

// Reconstruct records. Never publish raw lines, command arguments, exception text or endpoint names.
export function update(state, line) {
  if (line.length > 16384) return
  if (/^windows_transition_(not_ready|ready) /.test(line)) {
    const timing = {}
    for (const token of line.trim().split(' ')) {
      const match = /^(spent_(?:handshake|context|headers|body|send|connect)_ms|tls_setup_ms|response_budget_ms|route_ms|snapshot_ms|os_code)=(\d{1,8})$/.exec(token)
      if (match) timing[match[1]] = Number(match[2])
    }
    state.https = {ready:line.startsWith('windows_transition_ready '), ...timing}
    return
  }
  let row
  try { row = JSON.parse(line) } catch { return }
  if (row?.kind !== 'dobbyvpn.functional.progress') return
  // Only bounded counters may reach live public checkpoints.
  if (row.event === 'outline-handshake' && Array.isArray(row.packets)) {
    const flags = row.packets.slice(0,32).map(packet => packet?.flag)
    state.outline = {syn:flags.filter(f=>f==='syn').length,
      synAck:flags.filter(f=>f==='syn_ack').length, incomplete:row.omitted!==0}
    return
  }
  if (row.event === 'direct-dns-batch' && Array.isArray(row.probes)) {
    const probes = row.probes.slice(0,8)
    state.direct = {before:row.phase==='before', count:probes.length,
      failed:probes.filter(p=>p?.ok===false).length}
    return
  }
  if (['direct-dns-failed','restored-control-failed'].includes(row.event)
      && Array.isArray(row.dns_evidence) && row.dns_evidence.length) {
    const count = v => Number.isSafeInteger(v) && v>=0 && v<=65535 ? v : null
    state.failedDns = row.dns_evidence.slice(0,8).map(p=>({
      queries:count(p?.queries),replies:count(p?.replies),elapsed:count(p?.elapsed_ms)}))
    return
  }
  if (!events.has(row.event)) return
  if (row.event === 'scenario-start') {
    for (const key of Object.keys(state)) delete state[key]
  }
  if (row.event === 'operation-start') delete state.command_name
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

if (resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const {RUNNER_TEMP: root, PLATFORM, WINDOWS_SHARD, GITHUB_RUN_ATTEMPT} = process.env
  const label = PLATFORM === 'windows' ? 'windows-' + WINDOWS_SHARD : 'linux'
  const {DefaultArtifactClient} = await import('@actions/artifact')
  const client = new DefaultArtifactClient()
  const state = {}, history = []
  const start = Date.now()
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
    const record = {seconds,bytes,unchanged_s:Math.floor((now-changed)/1000),...outer,...state}
    history.push(record)
    if (history.length > 300) history.shift()
    console.log('[cli-progress] ' + JSON.stringify(record))
    if (uploading || seconds < next) return
    uploading = true
    try {
      await publish(client,root,`cli-live-${label}-${GITHUB_RUN_ATTEMPT}-${seconds}`,history)
      next = seconds + 90
    } catch {
      console.log('::warning::CLI checkpoint unavailable, retaining history for next upload')
      next = seconds + 30
    } finally { uploading = false }
  }, 10000)
}
