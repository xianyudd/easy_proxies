#!/usr/bin/env bash
# Keep the shell entry point used by epctl. Use Python for JSON, deadlines and durable renames.
exec python3 -I - "$@" <<'PY'
import argparse
from contextlib import contextmanager
import datetime
import fcntl
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import re
import shutil
import signal
import stat
import subprocess
import sys
import tempfile
import time


DESTINATION = '/usr/local/bin/easy_proxies'
PODMAN = ('podman', '--remote=false')


class DeployError(Exception):
    pass


class Parser(argparse.ArgumentParser):
    def error(self, _message):
        self.print_usage(sys.stderr)
        self.exit(2, 'Invalid or missing deployment operands; see --help.\n')


def parse_args():
    parser = Parser(prog='deploy_main_container.sh', allow_abbrev=False,
                    description='Deploy one approved prebuilt binary to an existing local Podman file bind mount.',
                    formatter_class=argparse.RawDescriptionHelpFormatter, epilog='''\
Run as the account managing the local Podman container and its explicit systemd
user unit (MainPID must be the container's conmon PID). The binary must be a
single-file bind at /usr/local/bin/easy_proxies and must run as container PID 1
in a private PID namespace. --exec-user must be able to read /proc/1/exe there.
Use canonical absolute paths on a trusted local filesystem. Do not modify the
bind source, unit/container, or verifier through a second tool during deploy.
There is no build, image/tag deploy, skip-restart, or remote mode.

The operator-provided verifier is run locally with no arguments (stdin and
output discarded). It must test the specified target's management readiness
and actual proxy forwarding to a known endpoint, validate the responses, and
return nonzero on failure. It may retry startup within --smoke-timeout; a
static dashboard, a port-open check, or a no-op is not a valid verifier. Keep
credentials out of arguments and avoid writing sensitive payloads to logs.

Recovery: a pending marker blocks subsequent deployments. In the bind source's
sibling .<basename>.deploy directory, take the same flock on lock, read pending
(the transaction directory name), then inspect that transaction's journal.json
and events.log. Resolve any in-flight systemd jobs before proceeding. Verify
previous against previous_sha256, restore it using a metadata-preserving copy
to a temporary sibling and atomic rename over the bind source, then restart
the recorded user unit. Independently verify the named container's bind mount,
running PID 1 executable hash and the same smoke verifier. Only then archive
the pending marker. Preserve the backup; the script never prunes transactions.
At the backup limit, archive eligible transactions under the same lock only
outside the observation period; keep the current rollback backup and any pending
transaction. Verify free disk space before retrying.
''')
    parser.add_argument('--apply', action='store_true', required=True)
    parser.add_argument('--container', required=True, help='exact Podman container name')
    parser.add_argument('--unit', required=True, help='exact local systemd user .service unit')
    parser.add_argument('--bind-source', required=True, help='absolute host executable path configured in the bind')
    parser.add_argument('--binary', required=True, help='absolute path to the approved prebuilt artifact')
    parser.add_argument('--sha256', required=True, help='approved SHA-256 of the prebuilt artifact')
    parser.add_argument('--smoke-verifier', required=True, help='absolute path to trusted executable verifier')
    parser.add_argument('--exec-user', default='10001', help='numeric in-container UID for PID 1 checks (default 10001)')
    parser.add_argument('--max-backups', type=int, choices=range(1, 21), default=5, metavar='1-20',
                        help='maximum retained transactions before deployment stops (default 5)')
    for name, default in [('ready', 30), ('smoke', 60), ('restart', 90)]:
        parser.add_argument(f'--{name}-timeout', type=int, default=default,
                            help=f'{name} timeout in seconds, 1-600 (default {default})')
    args = parser.parse_args()
    if (not re.fullmatch(r'[0-9A-Za-z][0-9A-Za-z_.-]*', args.container)
            or not re.fullmatch(r'[0-9A-Za-z][0-9A-Za-z_.@-]*\.service', args.unit)
            or not re.fullmatch(r'[0-9]{1,10}', args.exec_user)
            or not re.fullmatch(r'[0-9a-fA-F]{64}', args.sha256)
            or any(not 1 <= value <= 600 for value in
                   (args.ready_timeout, args.smoke_timeout, args.restart_timeout))):
        parser.error('invalid target, digest or timeout')
    for name in ('bind_source', 'binary', 'smoke_verifier'):
        raw = getattr(args, name)
        path = Path(raw)
        if (not path.is_absolute() or raw != str(path.resolve())
                or any(not char.isprintable() for char in raw)):
            raise DeployError('bind source, binary and verifier must use canonical absolute paths')
        setattr(args, name, path)
    args.sha256 = args.sha256.lower()
    return args


@contextmanager
def regular_file(path):
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, 'rb') as stream:
        if not stat.S_ISREG(os.fstat(stream.fileno()).st_mode):
            raise DeployError('expected a regular local file')
        yield stream


def digest(stream):
    checksum = hashlib.sha256()
    for chunk in iter(lambda: stream.read(1024 * 1024), b''):
        checksum.update(chunk)
    return checksum.hexdigest()


def file_digest(path):
    with regular_file(path) as stream:
        return digest(stream)


def source_signature(path):
    st = path.lstat()
    if (not stat.S_ISREG(st.st_mode) or not st.st_size or st.st_nlink != 1
            or not st.st_mode & 0o111 or st.st_mode & 0o7000):
        raise DeployError('bind source must be a nonempty standalone executable file without special mode bits')
    return (st.st_dev, st.st_ino, st.st_size, st.st_ctime_ns, st.st_mtime_ns)


def sync_dir(path):
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def durable_text(path, value, mode='x'):
    with path.open(mode, encoding='utf-8') as stream:
        stream.write(value + '\n')
        stream.flush()
        os.fsync(stream.fileno())


def copy_binary(source, output, metadata):
    # Fail before rename if the runtime file's ownership, mode, ACLs or labels cannot be reproduced.
    with regular_file(source) as contents, regular_file(metadata) as attrs:
        shutil.copyfileobj(contents, output)
        output.flush()
        src, dst = attrs.fileno(), output.fileno()
        st, target = os.fstat(src), os.fstat(dst)
        if (st.st_uid, st.st_gid) != (target.st_uid, target.st_gid):
            os.fchown(dst, st.st_uid, st.st_gid)
        os.fchmod(dst, stat.S_IMODE(st.st_mode))
        expected = {name: os.getxattr(src, name) for name in os.listxattr(src)}
        actual = {name: os.getxattr(dst, name) for name in os.listxattr(dst)}
        for name in actual.keys() - expected.keys():
            os.removexattr(dst, name)
        for name, value in expected.items():
            if actual.get(name) != value:
                os.setxattr(dst, name, value)
        if stat.S_IMODE(os.fstat(dst).st_mode) != stat.S_IMODE(st.st_mode):
            raise DeployError('cannot preserve bind source file mode')
        os.fsync(dst)


@contextmanager
def stage_binary(path, contents, metadata, expected):
    fd, scratch = tempfile.mkstemp(prefix='.easy-proxies-stage-', dir=path.parent)
    try:
        with os.fdopen(fd, 'wb') as output:
            copy_binary(contents, output, metadata)
        if file_digest(scratch) != expected:
            raise DeployError('staged binary SHA-256 mismatch')
        yield scratch
    finally:
        Path(scratch).unlink(missing_ok=True)


@contextmanager
def deployment_lock(state):
    state.mkdir(mode=0o700, exist_ok=True)
    st = state.lstat()
    if not stat.S_ISDIR(st.st_mode) or st.st_uid != os.geteuid() or stat.S_IMODE(st.st_mode) != 0o700:
        raise DeployError('deployment state must be a private directory owned by the deploy user')
    fd = os.open(state / 'lock', os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW | os.O_NONBLOCK, 0o600)
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode) or st.st_uid != os.geteuid() or st.st_nlink != 1:
            raise DeployError('invalid deployment lock')
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise DeployError('deployment lock is already held') from None
        yield
    finally:
        os.close(fd)


def invoke(command, timeout, *, capture=True):
    # CLI diagnostics and verifier output may contain credentials; do not relay them.
    env = os.environ.copy()
    if command[0] == 'systemctl':
        env.pop('DBUS_SESSION_BUS_ADDRESS', None)
        env.pop('SYSTEMD_BUS_ADDRESS', None)
    with subprocess.Popen(command, stdin=subprocess.DEVNULL,
                          stdout=subprocess.PIPE if capture else subprocess.DEVNULL,
                          stderr=subprocess.DEVNULL, start_new_session=True, env=env) as proc:
        try:
            output, _ = proc.communicate(timeout=timeout)
        except BaseException as error:
            try:
                os.killpg(proc.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            if isinstance(error, subprocess.TimeoutExpired):
                raise DeployError('command timed out') from None
            raise
        if proc.returncode:
            raise DeployError('command returned nonzero')
        return output


def systemctl(args, *command):
    return ('systemctl', '--user', *command, '--', args.unit)


def inspect(args, name, run):
    try:
        result = json.loads(run((*PODMAN, 'container', 'inspect', '--', name)))
        if len(result) != 1:
            raise DeployError('expected exactly one inspected container')
        container = result[0]
        ident = container['Id']
        if (container['Name'] != args.container or not re.fullmatch(r'[a-f0-9]{64}', ident)
                or (name != args.container and ident != name)):
            raise DeployError('container identity does not match the authorized target')
        if container['HostConfig']['PidMode'] not in ('private', ''):
            raise DeployError('only a private container PID namespace is supported')
        destination = PurePosixPath(DESTINATION)
        proc_exe = PurePosixPath('/proc/1/exe')
        mounts = []
        for mount in container['Mounts']:
            where = PurePosixPath(os.path.normpath(mount['Destination']))
            if where == proc_exe or where in proc_exe.parents or proc_exe in where.parents:
                raise DeployError('overlapping /proc/1/exe mounts are unsupported')
            if where == destination or where in destination.parents or destination in where.parents:
                mounts.append((mount, where))
        if (len(mounts) != 1 or mounts[0][1] != destination or mounts[0][0]['Type'] != 'bind'
                or mounts[0][0]['Source'] != str(args.bind_source)):
            raise DeployError('expected exactly one matching file bind at /usr/local/bin/easy_proxies')
        state = container['State']
        return ident, state['Running'], state['StartedAt'], state['ConmonPid']
    except (KeyError, IndexError, TypeError, ValueError):
        raise DeployError('unrecognized Podman inspect data') from None


def runtime(args, expected, deadline):
    def run(command):
        left = deadline - time.monotonic()
        if left <= 0:
            raise DeployError('runtime verification deadline expired')
        return invoke(command, min(left, 3))

    original = inspect(args, args.container, run)
    ident, running, started, conmon = original
    if running is not True or not isinstance(started, str) or not started or type(conmon) is not int or conmon <= 0:
        raise DeployError('container is not running')
    run(systemctl(args, 'is-active', '--quiet'))
    if run(systemctl(args, 'show', '--property=MainPID', '--value')).strip() != str(conmon).encode():
        raise DeployError('the authorized unit does not supervise the inspected container')
    exec_cmd = (*PODMAN, 'exec', '--user', args.exec_user, ident)
    if run((*exec_cmd, 'readlink', '/proc/1/exe')) != (DESTINATION + '\n').encode():
        raise DeployError('Easy Proxies is not the container PID 1 executable')
    if run((*exec_cmd, 'sha256sum', '/proc/1/exe')).split() != [expected.encode(), b'/proc/1/exe']:
        raise DeployError('running PID 1 executable does not match the expected SHA-256')
    if inspect(args, ident, run) != original:
        raise DeployError('container changed during verification')
    return ident, started, conmon


def wait_for_runtime(args, expected, previous):
    deadline = time.monotonic() + args.ready_timeout
    while True:
        try:
            current = runtime(args, expected, deadline)
            if current[:2] == previous[:2]:
                raise DeployError('the restart did not produce a new container start')
            return current
        except DeployError as error:
            left = deadline - time.monotonic()
            if left <= 0:
                raise DeployError(f'runtime readiness failed: {error}') from None
            time.sleep(min(left, 0.25))


def smoke(args, expected, instance):
    try:
        invoke((str(args.smoke_verifier),), args.smoke_timeout, capture=False)
    except DeployError as error:
        raise DeployError(f'smoke verifier failed: {error}') from None
    if (runtime(args, expected, time.monotonic() + args.ready_timeout) != instance
            or file_digest(args.bind_source) != expected):
        raise DeployError('bind source or container changed during the smoke verification')


def restart(args):
    try:
        invoke(systemctl(args, 'restart'), args.restart_timeout, capture=False)
    except DeployError as error:
        raise DeployError(f'user unit restart failed: {error}') from None


def transaction(args, state, previous, old_hash, signature):
    path = args.bind_source
    txn = Path(tempfile.mkdtemp(prefix='txn-', dir=state))
    backup, pending = txn / 'previous', state / 'pending'

    def event(message):
        now = datetime.datetime.now(datetime.timezone.utc).isoformat(timespec='seconds')
        durable_text(txn / 'events.log', f'{now} {message}', 'a')
        print(message, flush=True)

    def finish(message):
        event(message)
        pending.unlink()
        sync_dir(state)

    with backup.open('xb') as output:
        copy_binary(path, output, path)
    if file_digest(backup) != old_hash:
        raise DeployError('backup SHA-256 did not match the verified running executable')
    durable_text(txn / 'journal.json', json.dumps({
        'unit': args.unit, 'container': args.container, 'old_container_id': previous[0],
        'bind_source': str(path), 'destination': DESTINATION, 'exec_user': args.exec_user,
        'smoke_verifier': str(args.smoke_verifier), 'previous_sha256': old_hash,
        'candidate_sha256': args.sha256,
    }, indent=2))
    event('backup and journal saved')
    sync_dir(txn)
    sync_dir(state)
    with stage_binary(path, args.binary, backup, args.sha256) as staged:
        if (source_signature(path) != signature
                or runtime(args, old_hash, time.monotonic() + args.ready_timeout) != previous):
            raise DeployError('the baseline changed before activation')
        marker = txn / 'marker'
        durable_text(marker, txn.name)
        # Link a complete marker; interruption cannot leave an empty pending file.
        os.link(marker, pending)
        sync_dir(state)
        try:
            os.replace(staged, path)
            sync_dir(path.parent)
            event('candidate activated on disk; restarting')
            restart(args)
            activated = wait_for_runtime(args, args.sha256, previous)
            smoke(args, args.sha256, activated)
        except (DeployError, OSError) as error:
            reason = str(error) if isinstance(error, DeployError) else 'local I/O or command execution error'
            print(f'Deployment failed: {reason}; attempting rollback.', file=sys.stderr, flush=True)
            try:
                # A failure to write the event log must not prevent restoration.
                try:
                    event(f'deployment failed: {reason}; restoring previous binary')
                except OSError:
                    pass
                source_signature(path)
                if file_digest(path) not in (old_hash, args.sha256):
                    raise DeployError('refusing to overwrite an unexpected bind source during rollback')
                with stage_binary(path, backup, backup, old_hash) as restored:
                    os.replace(restored, path)
                    sync_dir(path.parent)
                restart(args)
                rolled_back = wait_for_runtime(args, old_hash, previous)
                smoke(args, old_hash, rolled_back)
                finish('rollback verified')
            except (DeployError, OSError) as rollback_error:
                reason = str(rollback_error) if isinstance(rollback_error, DeployError) else 'local I/O or command execution error'
                try:
                    event(f'rollback NOT verified: {reason}')
                except OSError:
                    pass
                raise DeployError(f'rollback NOT verified: {reason}. See {txn} and --help for recovery.') from None
            raise DeployError(f'deployment failed; rollback verified. Backup and journal: {txn}') from None
        finish('deploy verified')
    print(f'Backup and journal: {txn}', flush=True)


def main():
    args = parse_args()
    if os.geteuid() == 0 and os.environ.get('SUDO_USER'):
        raise DeployError('run directly as the account managing the target user unit, not via sudo')
    os.umask(0o077)
    parent = args.bind_source.parent.lstat()
    if parent.st_uid not in (0, os.geteuid()) or parent.st_mode & 0o022:
        raise DeployError('bind source parent must be owned by root or the deploy user and not group/world writable')
    state = args.bind_source.with_name(f'.{args.bind_source.name}.deploy')
    verifier = args.smoke_verifier.stat()
    if not stat.S_ISREG(verifier.st_mode) or not os.access(args.smoke_verifier, os.X_OK):
        raise DeployError('smoke verifier must be an executable local file')
    with deployment_lock(state):
        sync_dir(state.parent)
        if os.path.lexists(state / 'pending'):
            raise DeployError(f'pending deployment in {state}; see --help for recovery before retrying')
        if file_digest(args.binary) != args.sha256 or not args.binary.stat().st_size:
            raise DeployError('prebuilt binary is empty or does not match the approved SHA-256')
        signature = source_signature(args.bind_source)
        previous_hash = file_digest(args.bind_source)
        current = runtime(args, previous_hash, time.monotonic() + args.ready_timeout)
        smoke(args, previous_hash, current)
        if previous_hash == args.sha256:
            print('Approved binary is already running and smoke verified; no changes made.')
            return
        if sum(1 for _ in state.glob('txn-*')) >= args.max_backups:
            raise DeployError('deployment backup limit reached; review retained transactions before retrying')
        required = args.bind_source.stat().st_size + max(args.bind_source.stat().st_size, args.binary.stat().st_size)
        if shutil.disk_usage(state).free < required + 1024 * 1024:
            raise DeployError('insufficient disk space for a durable backup and staged replacement')
        transaction(args, state, current, previous_hash, signature)


def interrupt(_signum, _frame):
    raise KeyboardInterrupt


for sig in (signal.SIGTERM, signal.SIGHUP):
    signal.signal(sig, interrupt)
try:
    main()
except DeployError as error:
    sys.exit(f'ERROR: {error}')
except (OSError, RuntimeError):
    sys.exit('ERROR: local filesystem or command execution error; check prerequisites and any retained transaction state (--help).')
except KeyboardInterrupt:
    sys.exit('ERROR: interrupted; check any retained pending deployment before retrying (--help).')
PY
