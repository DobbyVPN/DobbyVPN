import {join} from 'node:path'

export function command(env) {
  if (env.PLATFORM === 'linux' && env.DOBBY_GUEST === '1') {
    return ['python3', ['.github/scripts/linux_vm/host.py']]
  }
  const python = env.RUNNER_OS === 'Windows' ? 'python' : 'python3'
  const shard = env.WINDOWS_SHARD ? ['--windows-shard', env.WINDOWS_SHARD] : []
  return [python, ['.github/scripts/run_private_torturer.py', '--torturer-root',
    join(env.GITHUB_WORKSPACE, 'torturer'), '--label', 'cli', '--timeout-seconds', '2700',
    '--', python, '-m', 'torturer_runner.ci_cli', 'run', ...shard, '--platform', env.PLATFORM,
    '--product-root', env.GITHUB_WORKSPACE, '--run-dir', join(env.RUNNER_TEMP, 'torturer-cli'),
    '--profile', join(env.RUNNER_TEMP, 'torturer-profile.toml')]]
}

export function launcherEnv(env) {
  return Object.fromEntries(Object.entries(env).filter(([key]) => !/^ACTIONS_/i.test(key)))
}
