"""The manual device lanes must preserve the CLI gate and fixture teardown."""
import itertools
import os
from pathlib import Path
import json
import subprocess
import sys
import tempfile
import unittest

import yaml


class PhysicalWorkflowTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        path = Path(__file__).resolve().parents[1] / 'workflows/torturer_cli.yml'
        cls.workflow = yaml.load(path.read_text(), Loader=yaml.BaseLoader)
        cls.jobs = cls.workflow['jobs']

    def test_device_lanes_are_manual_and_independent(self):
        inputs = self.workflow['on']['workflow_dispatch']['inputs']
        for platform in ('android', 'ios'):
            name = 'firebase_' + platform
            self.assertEqual(inputs['include_' + name]['type'], 'boolean')
            self.assertEqual(inputs['include_' + name]['default'], 'false')
            job = self.jobs[name]
            self.assertEqual(job['if'], "github.event_name == 'workflow_dispatch' && inputs.include_" + name)
            self.assertEqual(job['needs'], ['scope', 'start_vpn'] if platform == 'android' else ['scope'])
            self.assertEqual(job['environment'], 'release-tests')
            steps = job['steps']
            self.assertTrue(any(step.get('uses') == './.github/actions/private-torturer' for step in steps))
            run = next(step for step in steps if 'Run physical' in step.get('name', ''))
            self.assertIn('.github/scripts/run_private_torturer.py --torturer-root', run['run'])
            self.assertEqual(run['env']['FIREBASE_TESTLAB_SA_KEY'], '${{ secrets.FIREBASE_TESTLAB_SA_KEY }}')
            self.assertNotIn('gcloud firebase', str(steps))
            self.assertEqual(steps[-1]['if'], 'always()')
        self.assertEqual(self.jobs['firebase_ios']['runs-on'], 'macos-26')
        self.assertEqual(self.jobs['stop_vpn']['needs'], ['start_vpn', 'cli', 'firebase_android'])
        self.assertEqual(self.jobs['stop_vpn']['if'], "always() && needs.start_vpn.result != 'skipped'")
        self.assertEqual(self.jobs['required']['needs'],
                         ['scope', 'start_vpn', 'cli', 'firebase_android', 'firebase_ios', 'stop_vpn'])

    def test_device_diagnostics_always_collect_and_upload_before_cleanup(self):
        cli_upload = next(step for step in self.jobs['cli']['steps'] if step.get('name') == 'Upload cli diagnostics')
        for platform in ('android', 'ios'):
            steps = self.jobs['firebase_' + platform]['steps']
            collect = next(step for step in steps if step.get('name') == 'Collect firebase diagnostics')
            upload = next(step for step in steps if step.get('name') == 'Upload firebase diagnostics')
            cleanup = steps[-1]
            self.assertEqual(collect['if'], 'always()')
            self.assertEqual(upload['if'], 'always()')
            for name in ('FIREBASE_TESTLAB_SA_KEY', 'HETZNER_API_TOKEN', 'HETZNER_SSH_KEY', 'TORTURER_READ_KEY'):
                self.assertEqual(collect['env'][name], '${{ secrets.' + name + ' }}')
            self.assertIn('collect_diagnostics', collect['run'])
            self.assertNotIn('unlink', collect['run'])  # Keep profile values available for redaction.
            self.assertEqual(upload['uses'], cli_upload['uses'])
            self.assertEqual(upload['with']['retention-days'], "${{ job.status == 'success' && 1 || 7 }}")
            self.assertEqual(upload['with']['name'], 'firebase-' + platform + '-diagnostics-${{ github.run_attempt }}')
            self.assertEqual(upload['with']['path'], '${{ runner.temp }}/firebase-diagnostics')
            self.assertEqual(upload['with']['include-hidden-files'], 'true')
            self.assertLess(steps.index(collect), steps.index(upload))
            self.assertLess(steps.index(upload), steps.index(cleanup))

    def test_both_collection_steps_redact_secrets_and_exclude_private_files(self):
        for platform in ('android', 'ios'):
            with self.subTest(platform=platform), tempfile.TemporaryDirectory() as temporary:
                root = Path(temporary)
                script = next(step['run'] for step in self.jobs['firebase_' + platform]['steps']
                              if step.get('name') == 'Collect firebase diagnostics')
                script = script.split("<<'PYTHON'\n", 1)[1].rsplit('\nPYTHON', 1)[0]
                key = json.dumps({'project_id': 'test-project', 'private_key': 'synthetic-firebase-secret'})
                environment = dict(os.environ, RUNNER_TEMP=str(root), FIREBASE_TESTLAB_SA_KEY=key)
                environment.update({name: 'synthetic-' + name.casefold() for name in
                                    ('HETZNER_API_TOKEN', 'HETZNER_SSH_KEY', 'TORTURER_READ_KEY')})
                # Raw files remain available to compute redactions, but must never enter the bundle.
                (root / 'torturer-profile.toml').write_text('[[Outline]]\nPassword=' + json.dumps('synthetic-vpn-secret') + '\n')
                private = root / 'torturer-firebase/private'
                private.mkdir(parents=True)
                (private / 'account.json').write_text(key)
                (private / 'profile.toml').write_text('raw disposable profile')
                logs = root / 'torturer-firebase/logs'
                logs.mkdir()
                payload = 'full compiler output\n' + '\n'.join([key, 'synthetic-firebase-secret',
                    environment['HETZNER_API_TOKEN'], environment['HETZNER_SSH_KEY'], environment['TORTURER_READ_KEY'], 'synthetic-vpn-secret'])
                (logs / 'build.log').write_text(payload + '\nFULL-END\n')
                result = subprocess.run([sys.executable, '-I', '-c', script],
                                        cwd=Path(__file__).resolve().parents[2], env=environment,
                                        capture_output=True, timeout=15)
                self.assertEqual(result.returncode, 0, result.stderr)
                bundle = root / 'firebase-diagnostics'
                retained = (bundle / 'torturer-firebase/logs/build.log').read_text()
                self.assertIn('full compiler output', retained)
                self.assertIn('FULL-END', retained)
                self.assertNotIn('synthetic-', retained)
                self.assertFalse((bundle / 'torturer-profile.toml').exists())
                self.assertFalse((bundle / 'torturer-firebase/private').exists())

    def test_quota_summary_always_runs_after_private_lane_before_upload(self):
        for platform in ('android', 'ios'):
            steps = self.jobs['firebase_' + platform]['steps']
            run = next(step for step in steps if 'Run physical' in step.get('name', ''))
            summary = next(step for step in steps if step.get('name') == 'Summarize Firebase daily quota')
            upload = next(step for step in steps if step.get('name') == 'Upload firebase diagnostics')
            self.assertEqual(summary['if'], 'always()')
            self.assertEqual(run['env']['DOBBY_FIREBASE_DIAGNOSTICS'], '${{ runner.temp }}/torturer-diagnostics')
            self.assertLess(steps.index(run), steps.index(summary))
            self.assertLess(steps.index(summary), steps.index(upload))
            self.assertNotIn('env', summary)

    def test_quota_summary_reads_only_safe_fields_and_ignores_absent_or_invalid_data(self):
        for platform in ('android', 'ios'):
            script = next(step['run'] for step in self.jobs['firebase_' + platform]['steps']
                          if step.get('name') == 'Summarize Firebase daily quota')
            cases = [None, 'invalid json', [], {},
                     {'used_physical_runs': 'secret', 'remaining_physical_runs': 2, 'reset_madrid': '09:00', 'daily_limit': 5},
                     {'used_physical_runs': 3, 'remaining_physical_runs': 2, 'reset_madrid': '09:00\\nsecret', 'daily_limit': 5},
                     {'used_physical_runs': True, 'remaining_physical_runs': 4, 'reset_madrid': '09:00', 'daily_limit': 5}]
            for complete in (True, False):
                cases.append(dict(used_physical_runs=3, remaining_physical_runs=2, reset_madrid='09:00',
                                  daily_limit=5, complete=complete, private_detail='synthetic-secret'))
            for document in cases:
                with self.subTest(platform=platform, document=document), tempfile.TemporaryDirectory() as temporary:
                    root = Path(temporary)
                    summary = root / 'summary'
                    summary.write_text('Existing summary\n')
                    diagnostics = root / 'torturer-diagnostics'
                    diagnostics.mkdir()
                    if document is not None:
                        (diagnostics / 'firebase-daily-quota.json').write_text(
                            document if isinstance(document, str) else json.dumps(document))
                    result = subprocess.run(['bash', '-e', '-c', script],
                                            env=dict(os.environ, RUNNER_TEMP=str(root), GITHUB_STEP_SUMMARY=str(summary)),
                                            capture_output=True, timeout=15)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    content = summary.read_text()
                    self.assertNotIn('synthetic-secret', content)
                    if isinstance(document, dict) and 'complete' in document:
                        expected = 'Existing summary\nFirebase daily physical runs: 3 / 5 used today, 2 remaining, resets 09:00 Madrid'
                        expected += '' if document['complete'] else ' (partial/unavailable)'
                        self.assertEqual(content, expected + '\n')
                    else:
                        self.assertEqual(content, 'Existing summary\n')

    def test_gate_requires_exact_selected_device_results(self):
        step = self.jobs['required']['steps'][0]
        for platform in ('ANDROID', 'IOS'):
            self.assertEqual(step['env']['INCLUDE_FIREBASE_' + platform],
                             "${{ github.event_name == 'workflow_dispatch' && inputs.include_firebase_" + platform.lower() + " && 'true' || 'false' }}")
        states = ('success', 'failure', 'cancelled', 'skipped', '')
        for android, ios, android_result, ios_result in itertools.product(('true', 'false'), ('true', 'false'), states, states):
            environment = dict(os.environ, SCOPE_RESULT='success', SELECTED='true', CI_SCOPE='full',
                               CI_SCOPE_REASON='non-pull-request-event', START_RESULT='success',
                               CLI_RESULT='success', STOP_RESULT='success',
                               INCLUDE_FIREBASE_ANDROID=android, INCLUDE_FIREBASE_IOS=ios,
                               FIREBASE_ANDROID_RESULT=android_result, FIREBASE_IOS_RESULT=ios_result)
            result = subprocess.run(['bash', '-c', step['run']], env=environment, capture_output=True, timeout=10)
            expected = (android_result == ('success' if android == 'true' else 'skipped') and
                        ios_result == ('success' if ios == 'true' else 'skipped'))
            self.assertEqual(result.returncode == 0, expected,
                             (android, ios, android_result, ios_result))


if __name__ == '__main__':
    unittest.main()
