"""The standalone physical-device workflow must stay decoupled from the CLI gate."""
import hashlib
import itertools
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import time
import unittest

import yaml


@unittest.skipUnless(hasattr(os, "pread"), "Linux timing observer")
class LinuxProgressTests(unittest.TestCase):
    def setUp(self):
        workflows = Path(__file__).resolve().parents[1] / "workflows"
        cli = yaml.load((workflows / "torturer_cli.yml").read_text(), Loader=yaml.BaseLoader)
        self.command = next(step["run"] for step in cli["jobs"]["cli"]["steps"] if step.get("id") == "cli_run")
        observer = self.command.split("<<'PROGRESS'", 1)[1].split("\n", 1)[1].split("\nPROGRESS\n", 1)[0]
        namespace = {}
        exec(observer.split("started = time.monotonic()", 1)[0], namespace)
        self.last_start = namespace["last_start"]
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        self.log = self.root / "torturer-cli/logs/step-timings.jsonl"
        self.log.parent.mkdir(parents=True)
        self.event = dict(kind="dobbyvpn.local_vm.progress", platform="linux", event="phase-start",
                          phase="functional-suite", private="private-marker")

    def test_only_complete_known_linux_phase_starts_are_reported(self):
        self.assertEqual(self.last_start(self.root), "unknown")
        for phase in ("run", "service-start", "functional-suite", "final-sustained-load"):
            records = [dict(self.event, phase=phase), dict(self.event, phase="run\n::warning::private"),
                       dict(self.event, phase=["run"]), dict(self.event, phase="run", platform="android"),
                       dict(self.event, phase="run", event="phase-finish"), dict(self.event, phase="run", data="x"*17000)]
            self.log.write_bytes(b"x"*140000 + b"\n" + b"".join(json.dumps(r).encode()+b"\n" for r in records)
                                 + b"\xff\n{bad\n" + json.dumps(dict(self.event, phase="run")).encode())
            self.assertEqual(self.last_start(self.root), phase)

    def test_observer_ignores_links_and_special_files(self):
        target = self.root / "other"
        target.write_text(json.dumps(self.event) + "\n")
        self.log.symlink_to(target)
        self.assertEqual(self.last_start(self.root), "unknown")
        self.log.unlink()
        self.log.hardlink_to(target)
        self.assertEqual(self.last_start(self.root), "unknown")
        self.log.unlink()
        os.mkfifo(self.log)
        self.assertEqual(self.last_start(self.root), "unknown")
        self.log.unlink()
        directory = self.root / "other-logs"
        self.log.parent.rename(directory)
        (directory / self.log.name).write_text(json.dumps(self.event) + "\n")
        self.log.parent.symlink_to(directory)
        self.assertEqual(self.last_start(self.root), "unknown")

    def test_observer_stops_with_launcher_and_preserves_its_status(self):
        launcher = self.root / ".github/scripts/run_private_torturer.py"
        launcher.parent.mkdir(parents=True)
        self.log.write_text(json.dumps(self.event) + "\n")
        for platform, status in (("linux", 0), ("linux", 124), ("android", 17)):
            with self.subTest(platform=platform, status=status):
                launcher.write_text(f"import time; time.sleep(.25); raise SystemExit({status})")
                result = subprocess.run(["bash", "-eo", "pipefail", "-c", self.command],
                                        cwd=self.root, capture_output=True, text=True, timeout=5,
                                        env=dict(PATH=os.environ["PATH"], PLATFORM=platform, RUNNER_OS="Linux",
                                                 RUNNER_TEMP=str(self.root), GITHUB_WORKSPACE=str(self.root),
                                                 DOBBYVPN_COMMAND_DEADLINE_MONOTONIC=str(time.monotonic()+120)))
                self.assertEqual(result.returncode, status, result.stderr)
                self.assertEqual(result.stderr, "")
                if platform == "linux":
                    self.assertRegex(result.stdout, r"^\[linux-cli\] tick=0 elapsed_s=\d+ remaining_s=\d+ last_start=functional-suite\n$")
                else:
                    self.assertEqual(result.stdout, "")


class PhysicalWorkflowTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        workflows = Path(__file__).resolve().parents[1] / 'workflows'
        cls.cli_workflow = yaml.load((workflows / 'torturer_cli.yml').read_text(), Loader=yaml.BaseLoader)
        cls.workflow = yaml.load((workflows / 'firebase_devices.yml').read_text(), Loader=yaml.BaseLoader)
        cls.jobs = cls.workflow['jobs']

    def test_cli_workflow_has_no_firebase_jobs_or_inputs(self):
        self.assertNotIn('firebase_android', self.cli_workflow['jobs'])
        self.assertNotIn('firebase_ios', self.cli_workflow['jobs'])
        self.assertLessEqual(set((self.cli_workflow['on']['workflow_dispatch'] or {}).get('inputs') or {}), {'source_sha'})
        self.assertEqual(self.cli_workflow['jobs']['stop_vpn']['needs'], ['start_vpn', 'cli'])
        self.assertEqual(self.cli_workflow['jobs']['required']['needs'],
                         ['scope', 'start_vpn', 'cli', 'stop_vpn'])

    def test_device_lanes_are_standalone_manual_and_independent(self):
        self.assertEqual(list(self.workflow['on'].keys()), ['workflow_dispatch'])
        inputs = self.workflow['on']['workflow_dispatch']['inputs']
        launcher = Path(__file__).resolve().with_name('run_private_torturer.py')
        digest = hashlib.sha256(launcher.read_bytes().replace(b'\r\n', b'\n')).hexdigest()
        for job_name, job in self.jobs.items():
            for step in job['steps']:
                if step.get('uses') == './.github/actions/private-torturer':
                    self.assertEqual(step['with']['launcher-sha256'], digest, job_name)
        for platform in ('android', 'ios'):
            name = 'firebase_' + platform
            self.assertEqual(inputs['include_' + platform]['type'], 'boolean')
            self.assertEqual(inputs['include_' + platform]['default'], 'true')
            job = self.jobs[name]
            self.assertEqual(job['if'], 'inputs.include_' + platform)
            if platform == 'android':
                self.assertEqual(job['needs'], ['start_vpn'])
            else:
                self.assertNotIn('needs', job)
            self.assertEqual(job['environment'], 'release-tests')
            steps = job['steps']
            self.assertTrue(any(step.get('uses') == './.github/actions/private-torturer' for step in steps))
            run = next(step for step in steps if 'Run physical' in step.get('name', ''))
            self.assertIn('.github/scripts/run_private_torturer.py --torturer-root', run['run'])
            self.assertEqual(run['env']['FIREBASE_TESTLAB_SA_KEY'], '${{ secrets.FIREBASE_TESTLAB_SA_KEY }}')
            self.assertNotIn('gcloud firebase', str(steps))
            self.assertEqual(steps[-1]['if'], 'always()')
        self.assertEqual(self.jobs['firebase_ios']['runs-on'], 'macos-26')
        self.assertEqual(self.jobs['start_vpn']['if'], 'inputs.include_android')
        self.assertEqual(self.jobs['stop_vpn']['needs'], ['start_vpn', 'firebase_android'])
        self.assertEqual(self.jobs['stop_vpn']['if'], "always() && needs.start_vpn.result != 'skipped'")
        self.assertEqual(self.jobs['required']['needs'],
                         ['start_vpn', 'firebase_android', 'firebase_ios', 'stop_vpn'])

    def test_device_diagnostics_always_collect_and_upload_before_cleanup(self):
        cli_upload = next(step for step in self.cli_workflow['jobs']['cli']['steps']
                          if step.get('name') == 'Upload cli diagnostics')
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

    def test_gate_requires_at_least_one_selected_lane_and_exact_results(self):
        step = self.jobs['required']['steps'][0]
        self.assertEqual(step['env']['INCLUDE_ANDROID'], "${{ inputs.include_android && 'true' || 'false' }}")
        self.assertEqual(step['env']['INCLUDE_IOS'], "${{ inputs.include_ios && 'true' || 'false' }}")
        states = ('success', 'failure', 'cancelled', 'skipped', '')
        for android, ios, start_res, android_res, stop_res, ios_res in itertools.product(
                ('true', 'false'), ('true', 'false'), ('success', 'failure', 'skipped'), states, ('success', 'failure', 'skipped'), states):
            environment = dict(os.environ, INCLUDE_ANDROID=android, INCLUDE_IOS=ios,
                               START_RESULT=start_res, ANDROID_RESULT=android_res,
                               STOP_RESULT=stop_res, IOS_RESULT=ios_res)
            result = subprocess.run(['bash', '-c', step['run']], env=environment, capture_output=True, timeout=10)
            android_ok = (start_res == android_res == stop_res == 'success') if android == 'true' else (
                start_res == android_res == stop_res == 'skipped')
            ios_ok = (ios_res == 'success') if ios == 'true' else (ios_res == 'skipped')
            expected = (android == 'true' or ios == 'true') and android_ok and ios_ok
            self.assertEqual(result.returncode == 0, expected,
                             (android, ios, start_res, android_res, stop_res, ios_res))


if __name__ == '__main__':
    unittest.main()
