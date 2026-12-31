import {spawn} from 'node:child_process'
import {join} from 'node:path'
import {command, launcherEnv} from './command.mjs'

const env = process.env
const [python, args] = command(env)
const cli = spawn(python, args, {stdio:'inherit', env:launcherEnv(env)})
let monitor
if (env.PLATFORM === 'linux' || env.PLATFORM === 'windows') {
  // The uploader runs separately: no network delay or failed upload may hold up the CLI.
  monitor = spawn(process.execPath, [join(env.RUNNER_TEMP, 'cli-progress', 'monitor.mjs')],
    {stdio:['ignore','inherit','ignore']})
  const warn = () => console.log('::warning::CLI progress monitor stopped early')
  monitor.on('error', warn)
  monitor.on('exit', () => { if (cli.exitCode === null && cli.signalCode === null) warn() })
}
for (const signal of ['SIGINT','SIGTERM']) {
  process.on(signal, () => { monitor?.kill(); cli.kill(signal) })
}
cli.on('error', () => { monitor?.kill(); process.exitCode = 1 })
cli.on('close', code => { monitor?.kill(); process.exitCode = code ?? 1 })
