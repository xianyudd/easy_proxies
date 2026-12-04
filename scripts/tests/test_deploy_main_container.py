import fcntl
import hashlib
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


SCRIPT = Path(__file__).resolve().parents[1] / "deploy_main_container.sh"
OLD = b"previous binary\n"
NEW = b"candidate binary\n"
SECRET = "trojan://private-password@node.invalid:443"


def sha(data):
    return hashlib.sha256(data).hexdigest()


MOCK = r'''#!/usr/bin/env python3
import hashlib
import json
import os
from pathlib import Path
import sys
import time

root = Path(os.environ['DEPLOY_TEST_ROOT'])
command = Path(sys.argv[0]).name
args = sys.argv[1:]
scenario = os.environ['DEPLOY_TEST_SCENARIO']
source = root / 'easy proxies'
running = root / 'running'
count_file = root / 'restart-count'
count = int(count_file.read_text()) if count_file.exists() else 0
old = b'previous binary\n'
new = b'candidate binary\n'
secret = 'trojan://private-password@node.invalid:443'
with (root / 'calls').open('a') as stream:
    stream.write(json.dumps([command, *args]) + '\n')

if command == 'podman' and args[:4] == ['--remote=false', 'container', 'inspect', '--']:
    if args[4] not in ('main', str(count) * 64):
        sys.exit(1)
    destination = '/usr/local/bin/easy_proxies'
    mounts = [{'Type': 'bind', 'Source': str(source), 'Destination': destination}]
    if scenario == 'image-only':
        mounts = []
    elif scenario == 'wrong-source':
        mounts[0]['Source'] = str(root / 'not-authorized')
    elif scenario == 'volume-not-bind':
        mounts[0]['Type'] = 'volume'
    elif scenario == 'overlapping-mount':
        mounts.append({'Type': 'bind', 'Source': '/other', 'Destination': '/usr/local/bin'})
    print(json.dumps([{
        'Id': str(count) * 64,
        'Name': 'main',
        'HostConfig': {'PidMode': 'host' if scenario == 'host-pid' else 'private'},
        'State': {'Running': scenario != 'never-ready' or count != 1, 'ConmonPid': 4321,
                  'StartedAt': f'start-{count}'},
        'Mounts': mounts,
    }]))
    sys.exit(0)

if command == 'podman' and args[:2] == ['--remote=false', 'exec']:
    if args[2:5] != ['--user', '10001', str(count) * 64]:
        sys.exit(1)
    if args[5:] == ['readlink', '/proc/1/exe']:
        print('/usr/bin/tini' if scenario == 'wrapper-pid' else '/usr/local/bin/easy_proxies')
    elif args[5:] == ['sha256sum', '/proc/1/exe']:
        value = b'not the host binary' if scenario == 'wrong-baseline' else running.read_bytes()
        print(hashlib.sha256(value).hexdigest() + '  /proc/1/exe')
    else:
        sys.exit(1)
    sys.exit(0)

if command == 'systemctl' and args[:4] == ['--user', 'show', '--property=MainPID', '--value']:
    print(9876 if scenario == 'wrong-unit' else 4321)
    sys.exit(args[4:] != ['--', 'main.service'])

if command == 'systemctl' and args == ['--user', 'restart', '--', 'main.service']:
    count_file.write_text(str(count + 1))
    print(secret, file=sys.stderr)
    if scenario == 'interrupt' and count == 0:
        import signal
        os.kill(os.getppid(), signal.SIGKILL)
        sys.exit(1)
    if count == 0 and scenario == 'restart-hangs':
        time.sleep(60)
    if count == 0 and scenario == 'unexpected-source':
        source.write_bytes(b'operator replacement')
        sys.exit(1)
    if count == 0 and scenario in ('restart-fails', 'rollback-restart-fails'):
        sys.exit(1)
    if count == 1 and scenario == 'rollback-restart-fails':
        sys.exit(1)
    contents = source.read_bytes()
    if count == 1 and scenario == 'bad-rollback-hash':
        contents = b'wrong rollback runtime'
    if count == 0 and scenario == 'stale-runtime':
        contents = old
    running.write_bytes(contents)
    sys.exit(0)

if command == 'smoke':
    print(secret)
    print(secret, file=sys.stderr)
    if scenario == 'smoke-hangs' and count == 1:
        time.sleep(60)
    if scenario == 'baseline-smoke-fails' and count == 0:
        sys.exit(9)
    if scenario in ('smoke-fails', 'bad-rollback-hash', 'rollback-smoke-fails') and count == 1:
        sys.exit(9)
    if scenario == 'rollback-smoke-fails' and count == 2:
        sys.exit(9)
    sys.exit(0)

# Legacy implementation: inert stand-ins, no real CLI or service calls.
if command in ('go', 'podman', 'systemctl', 'curl', 'git'):
    sys.exit(0)
sys.exit(99)
'''


class DeployMainContainerTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.commands = self.root / 'bin'
        self.commands.mkdir()
        for name in ('podman', 'systemctl', 'smoke', 'go', 'curl', 'git'):
            cmd = self.commands / name
            cmd.write_text(MOCK)
            cmd.chmod(0o700)
        self.source = self.root / 'easy proxies'
        self.source.write_bytes(OLD)
        self.source.chmod(0o751)
        self.running = self.root / 'running'
        self.running.write_bytes(OLD)
        self.candidate = self.root / 'candidate'
        self.candidate.write_bytes(NEW)
        self.state = self.root / '.easy proxies.deploy'

    def args(self):
        return ['--apply', '--container', 'main', '--unit', 'main.service',
                '--bind-source', str(self.source), '--binary', str(self.candidate),
                '--sha256', sha(NEW), '--smoke-verifier', str(self.commands / 'smoke'),
                '--ready-timeout', '1', '--smoke-timeout', '1', '--restart-timeout', '1']

    def run_deploy(self, scenario='ok', args=None, **env_changes):
        env = os.environ.copy()
        env.update(PATH=f'{self.commands}{os.pathsep}{env["PATH"]}',
                   DEPLOY_TEST_ROOT=str(self.root), DEPLOY_TEST_SCENARIO=scenario)
        env.update(env_changes)
        return subprocess.run(['bash', str(SCRIPT), *(self.args() if args is None else args)],
                              cwd=self.root, env=env, text=True, capture_output=True, timeout=12)

    def calls(self):
        logfile = self.root / 'calls'
        return [json.loads(line) for line in logfile.read_text().splitlines()] if logfile.exists() else []

    def count(self, command, operand=None):
        return sum(call[0] == command and (operand is None or operand in call[1:]) for call in self.calls())

    def assert_clean_failure(self, result):
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(self.source.read_bytes(), OLD)
        self.assertEqual(self.count('systemctl', 'restart'), 0)
        self.assertFalse((self.state / 'pending').exists())
        self.assertNotIn(SECRET, result.stdout + result.stderr)

    def assert_backup(self):
        backups = list(self.state.glob('txn-*/previous'))
        self.assertEqual(len(backups), 1)
        self.assertEqual(backups[0].read_bytes(), OLD)
        self.assertEqual(backups[0].stat().st_mode & 0o777, 0o751)
        self.assertTrue((backups[0].parent / 'journal.json').is_file())
        events = (backups[0].parent / 'events.log').read_text()
        self.assertNotIn(SECRET, events)
        return events

    def test_requires_explicit_apply_and_rejects_legacy_modes_before_cli(self):
        for args in ([], self.args()[1:], ['--skip-restart'], ['--full'], self.args() + ['--full']):
            with self.subTest(args=args):
                self.assert_clean_failure(self.run_deploy(args=args))
                self.assertEqual(self.calls(), [])

    def test_unapproved_digest_is_rejected_before_cli(self):
        args = self.args()
        args[args.index('--sha256') + 1] = '0' * 64
        self.assert_clean_failure(self.run_deploy(args=args))
        self.assertEqual(self.calls(), [])

    def test_rejects_wrong_mount_and_unverified_baseline(self):
        for scenario in ('image-only', 'wrong-source', 'volume-not-bind', 'overlapping-mount',
                         'wrapper-pid', 'host-pid', 'wrong-baseline', 'wrong-unit',
                         'baseline-smoke-fails'):
            with self.subTest(scenario=scenario):
                self.assert_clean_failure(self.run_deploy(scenario))

    def test_deploys_and_verifies_running_hash_and_smoke_without_exposing_uri(self):
        original_inode = self.source.stat().st_ino
        result = self.run_deploy()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.source.read_bytes(), NEW)
        self.assertEqual(self.running.read_bytes(), NEW)
        self.assertNotEqual(self.source.stat().st_ino, original_inode)
        self.assertEqual(self.source.stat().st_mode & 0o777, 0o751)
        self.assertEqual(self.count('systemctl', 'restart'), 1)
        self.assertEqual(self.count('smoke'), 2)
        self.assertGreaterEqual(self.count('podman', 'sha256sum'), 2)
        self.assertEqual(self.count('podman', 'tag'), 0)
        self.assertEqual(self.count('go'), 0)
        self.assertNotIn(SECRET, result.stdout + result.stderr)
        self.assertFalse((self.state / 'pending').exists())
        self.assertIn('deploy verified', self.assert_backup())

    def test_restart_failure_restores_and_verifies_previous_binary(self):
        result = self.run_deploy('restart-fails')
        self.assert_verified_rollback(result)
        self.assertEqual(self.count('smoke'), 2)

    def test_restart_timeout_restores_and_verifies_previous_binary(self):
        self.assert_verified_rollback(self.run_deploy('restart-hangs'))

    def test_rollback_does_not_overwrite_unexpected_bind_source(self):
        result = self.run_deploy('unexpected-source')
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('rollback NOT verified', result.stderr)
        self.assertEqual(self.source.read_bytes(), b'operator replacement')
        self.assertTrue((self.state / 'pending').exists())
        self.assertEqual(self.count('systemctl', 'restart'), 1)
        self.assert_backup()

    def test_verified_noop_does_not_restart_or_create_backup(self):
        self.candidate.write_bytes(OLD)
        args = self.args()
        args[args.index('--sha256') + 1] = sha(OLD)
        result = self.run_deploy(args=args)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('already running and smoke verified', result.stdout)
        self.assertEqual(self.count('smoke'), 1)
        self.assertEqual(self.count('systemctl', 'restart'), 0)
        self.assertFalse(list(self.state.glob('txn-*')))

    def test_stale_running_binary_cannot_pass_even_if_smoke_would_succeed(self):
        result = self.run_deploy('stale-runtime')
        self.assert_verified_rollback(result)
        self.assertEqual(self.count('smoke'), 2)

    def test_readiness_failure_restores_and_verifies_previous_binary(self):
        self.assert_verified_rollback(self.run_deploy('never-ready'))

    def test_smoke_failure_restores_and_verifies_previous_binary(self):
        result = self.run_deploy('smoke-fails')
        self.assert_verified_rollback(result)
        self.assertEqual(self.count('smoke'), 3)

    def test_smoke_timeout_restores_and_verifies_previous_binary(self):
        self.assert_verified_rollback(self.run_deploy('smoke-hangs'))

    def assert_verified_rollback(self, result):
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('rollback verified', result.stdout + result.stderr)
        self.assertNotIn(SECRET, result.stdout + result.stderr)
        self.assertEqual(self.source.read_bytes(), OLD)
        self.assertEqual(self.running.read_bytes(), OLD)
        self.assertEqual(self.count('systemctl', 'restart'), 2)
        self.assertFalse((self.state / 'pending').exists())
        self.assertIn('rollback verified', self.assert_backup())

    def test_failed_rollback_verification_blocks_next_invocation(self):
        result = self.run_deploy('bad-rollback-hash')
        self.assert_failed_rollback(result)
        previous_calls = self.calls()
        retry = self.run_deploy()
        self.assertNotEqual(retry.returncode, 0)
        self.assertIn('pending', retry.stderr)
        self.assertEqual(self.calls(), previous_calls)

    def test_failed_rollback_restart_retains_backup_and_pending_marker(self):
        self.assert_failed_rollback(self.run_deploy('rollback-restart-fails'))

    def test_failed_rollback_smoke_retains_backup_and_pending_marker(self):
        self.assert_failed_rollback(self.run_deploy('rollback-smoke-fails'))

    def assert_failed_rollback(self, result):
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('rollback NOT verified', result.stderr)
        self.assertNotIn(SECRET, result.stdout + result.stderr)
        self.assertEqual(self.source.read_bytes(), OLD)
        self.assertEqual(self.count('systemctl', 'restart'), 2)
        self.assertTrue((self.state / 'pending').is_file())
        self.assertIn('rollback NOT verified', self.assert_backup())

    def test_interruption_preserves_backup_and_blocks_next_invocation(self):
        result = self.run_deploy('interrupt')
        self.assertEqual(result.returncode, -9, result.stderr)
        self.assertEqual(self.source.read_bytes(), NEW)
        self.assertTrue((self.state / 'pending').is_file())
        self.assert_backup()
        previous_calls = self.calls()
        retry = self.run_deploy()
        self.assertNotEqual(retry.returncode, 0)
        self.assertIn('pending', retry.stderr)
        self.assertEqual(self.calls(), previous_calls)

    def test_backup_capacity_stops_before_switch_and_keeps_old_backups(self):
        self.assertEqual(self.run_deploy().returncode, 0)
        replacement = b'next approved binary'
        self.candidate.write_bytes(replacement)
        args = self.args() + ['--max-backups', '1']
        args[args.index('--sha256') + 1] = sha(replacement)
        result = self.run_deploy(args=args)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('backup limit', result.stderr)
        self.assertEqual(self.source.read_bytes(), NEW)
        self.assertEqual(self.count('systemctl', 'restart'), 1)
        self.assert_backup()

    def test_lock_prevents_concurrent_invocation_for_source(self):
        self.state.mkdir(mode=0o700)
        with (self.state / 'lock').open('w') as lock:
            fcntl.flock(lock.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
            result = self.run_deploy()
        self.assert_clean_failure(result)
        self.assertIn('lock', result.stderr)
        self.assertEqual(self.calls(), [])


if __name__ == '__main__':
    unittest.main()
