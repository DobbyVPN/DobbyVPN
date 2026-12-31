import {spawn} from 'node:child_process'
import {join} from 'node:path'
import {pathToFileURL} from 'node:url'
import {once} from 'node:events'
import {setTimeout as wait} from 'node:timers/promises'
import assert from 'node:assert/strict'
const dir = join(process.env.RUNNER_TEMP, 'cli-progress')
const {DefaultArtifactClient} = await import(pathToFileURL(join(dir,'node_modules/@actions/artifact/lib/artifact.js')))
const client = new DefaultArtifactClient()
const proc = spawn(process.execPath, [join(dir,'monitor.mjs')], {stdio:'inherit'})
const closed = once(proc,'close')
const prefix = 'cli-live-windows-2-' + process.env.GITHUB_RUN_ATTEMPT + '-'
async function snapshot() {
  const {artifacts} = await client.listArtifacts()
  return artifacts.find(a=>a.name.startsWith(prefix) && a.size>0)
}
let saved
try {
  for (let i=0;i<16 && proc.exitCode===null;i++) {
    await wait(4000)
    saved = await snapshot()
    if (saved) break
  }
  assert.ok(saved, 'No finalized snapshot')
  assert.equal(proc.exitCode,null)
} finally {
  if(proc.exitCode===null) proc.kill('SIGKILL')
}
await closed
assert.ok(proc.killed)
assert.equal((await snapshot())?.id,saved.id)
console.log('Verified finalized checkpoint after forced monitor termination')
