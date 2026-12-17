#!/usr/bin/env python3
"""Install and supervise one Cuelight desktop screen as its login user."""
import argparse
from datetime import datetime, timezone
import hashlib
import json
import os
from pathlib import Path
import shlex
import shutil
import struct
import subprocess
import sys
import time
from urllib.parse import urlsplit

ROOT = Path.home() / '.local/share/cuelight-desktop'
CURRENT = ROOT / 'current'
PROFILE = ROOT / 'profile'
NETWORK = PROFILE / 'networks/kiosk'
UPDATES = NETWORK / 'state/updates'
REQUEST = UPDATES / 'request.json'
TRIAL = UPDATES / 'trial.json'
HEALTH = UPDATES / 'health.json'
CONFIG = Path.home() / '.config'
SERVICE = 'cuelight-desktop.service'
UNIT = '''[Unit]
Description=Cuelight screen
StartLimitIntervalSec=0

[Service]
# A private bus keeps Chromium from moving the player into an independent
# systemd app scope that survives a crash and locks the player database.
ExecStart=/usr/bin/dbus-run-session -- /usr/bin/python3 %h/.local/share/cuelight-desktop/current/resources/kiosk.py run
Restart=always
RestartSec=5
TimeoutStopSec=15
UMask=0077
'''
AUTOSTART = f'systemctl --user import-environment WAYLAND_DISPLAY DISPLAY XDG_CURRENT_DESKTOP XDG_SESSION_TYPE && systemctl --user restart {SERVICE}'


def replace(path, text):
    path.parent.mkdir(parents=True, exist_ok=True)
    temp = path.with_suffix('.new')
    with temp.open('w') as stream:
        stream.write(text)
        stream.flush()
        os.fsync(stream.fileno())
    temp.replace(path)


def activate(slot):
    link = ROOT / 'next'
    link.unlink(missing_ok=True)
    link.symlink_to(slot.name)
    link.replace(CURRENT)


def extract(image, digest, slot):
    # Also recheck a staged image after any time or reboot between sidecar
    # verification and service restart. Never run AppRun (requires a mount).
    with image.open('rb') as stream:
        checksum = hashlib.sha256()
        while chunk := stream.read(1024 * 1024):
            checksum.update(chunk)
        if checksum.hexdigest() != digest:
            raise ValueError('AppImage does not match the signed release')
        # Type 2 AppImages append SquashFS after the ELF section table.
        # The arm64 runtime itself needs libz.so (not on stock Pi OS).
        stream.seek(0)
        header = stream.read(64)
        if header[:6] != b'\x7fELF\x02\x01' or header[8:11] != b'AI\x02':
            raise ValueError('Expected a 64-bit Type 2 AppImage')
        table, = struct.unpack_from('<Q', header, 40)
        size, count = struct.unpack_from('<HH', header, 58)
        if slot.exists():
            shutil.rmtree(slot)
        # Extract from the same open inode that passed the checksum.
        fd = stream.fileno()
        subprocess.run(['unsquashfs', '-strict-errors', '-no-progress', '-offset', str(table + size * count),
                        '-d', slot, f'/proc/self/fd/{fd}'], pass_fds=(fd,), check=True, timeout=180,
                       stdout=subprocess.DEVNULL, stdin=subprocess.DEVNULL)
    for name in ('cuelight', 'resources/bin/cuelight-player', 'resources/kiosk.py'):
        if not (slot / name).is_file():
            raise ValueError(f'AppImage is missing {name}')
    # Use Chromium's user namespace sandbox, not a root-owned setuid helper.
    (slot / 'chrome-sandbox').unlink(missing_ok=True)


def install(args):
    token = sys.stdin.buffer.readline(4097)
    if not token.strip() or len(token) > 4096:
        raise SystemExit('Supply a one-use enrollment token on stdin.')
    origin = args.control_url.rstrip('/')
    url = urlsplit(origin)
    if url.scheme != 'https' or not url.hostname or url.username is not None or url.path or url.query or url.fragment:
        raise SystemExit('Use the HTTPS controller origin, without a path.')
    identity = NETWORK / 'identity'
    if CURRENT.exists() or (identity / 'node.json').exists():
        raise SystemExit('This account already has a kiosk identity. Use a software rollout to update it.')
    ROOT.mkdir(parents=True, exist_ok=True)
    slot = ROOT / 'a'
    extract(args.image, args.sha256, slot)
    command = [slot / 'resources/bin/cuelight-player', 'provision', '--token-stdin', '--control-url', origin,
               '--node-name', args.name, '--output', identity]
    if args.ca_file:
        command.extend(['--ca-file', args.ca_file])
    if args.web_ca_file:
        # The player and embedded Chromium use independent trust stores.
        # Scope this root to the dedicated kiosk home, not the login user.
        store = ROOT / '.pki/nssdb'
        store.mkdir(parents=True, exist_ok=True)
        database = f'sql:{store}'
        if not (store / 'cert9.db').exists():
            subprocess.run(['certutil', '-N', '--empty-password', '-d', database], check=True)
        subprocess.run(['certutil', '-A', '-d', database, '-n', 'Cuelight', '-t', 'C,,',
                        '-i', args.web_ca_file], check=True)
    membership = dict(id='kiosk', name=url.hostname, controlUrl=origin, enabled=True)
    replace(PROFILE / 'settings.json', json.dumps(dict(networks=[membership], fullScreen=True)))
    replace(CONFIG / 'systemd/user' / SERVICE, UNIT)
    subprocess.run(['systemctl', '--user', 'daemon-reload'], check=True)
    node = json.loads(subprocess.check_output(command, input=token))
    activate(slot)
    print(node['nodeId'])


def enable():
    if not CURRENT.is_dir():
        raise SystemExit('Install the screen before enabling autostart.')
    path = CONFIG / 'labwc/autostart'
    # labwc runs only the first autostart it finds. Keep the distribution's
    # session setup when creating a user override for the first time.
    if path.exists():
        text = path.read_text()
    else:
        text = ''
        for directory in os.getenv('XDG_CONFIG_DIRS', '/etc/xdg').split(':'):
            default = Path(directory) / 'labwc/autostart'
            if default.is_file():
                text = f'sh {shlex.quote(str(default))}\n'
                break
    if AUTOSTART not in text.splitlines():
        mode = path.stat().st_mode if path.exists() else 0o700
        replace(path, text.rstrip() + '\n' + AUTOSTART + '\n')
        path.chmod(mode)


def inactive():
    return ROOT / ('b' if CURRENT.readlink().name == 'a' else 'a')


def failed(trial, reason):
    version = trial['version']
    print(f'Rolling back {version}: {reason}', file=sys.stderr)
    # Only remove the inactive slot, never a path supplied by a request.
    slot = inactive()
    if slot.exists():
        shutil.rmtree(slot)
    # TRIAL is already a complete failure record, allocated before extraction.
    # A more specific diagnostic is optional; rollback must work at ENOSPC.
    try:
        replace(TRIAL, json.dumps({**trial, 'error': reason}))
    except OSError as error:
        print(f'Keeping preallocated rollback record: {error}', file=sys.stderr)
    TRIAL.replace(UPDATES / f'pending-{version}.json')


def prepare_trial():
    if TRIAL.exists():
        trial = json.loads(TRIAL.read_text())
        if CURRENT.readlink().name == trial['slot']:
            TRIAL.unlink()
        else:
            failed(trial, trial['error'])
    if not REQUEST.exists():
        return None

    # Ask the *installed* player to authenticate the staged vendor envelope.
    # Never select the image, digest or version from unverified JSON.
    verified = subprocess.check_output([CURRENT / 'resources/bin/cuelight-player',
                                        'update', 'verify-kiosk', UPDATES], timeout=15)
    return extract_trial(json.loads(verified))


def extract_trial(request):
    version, image = request['version'], request['image']
    slot = inactive()
    trial = dict(version=version, slot=slot.name, status='failed',
                 error='Kiosk update interrupted before a healthy report',
                 at=datetime.now(timezone.utc).isoformat())
    replace(TRIAL, json.dumps(trial))
    REQUEST.unlink()
    HEALTH.unlink(missing_ok=True)
    try:
        extract(UPDATES / version / image['name'], image['sha256'], slot)
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        failed(trial, f'Could not install kiosk update: {error}')
        return None
    return trial


def run():
    os.environ.update(CUELIGHT_LINUX_KIOSK='1', HOME=str(ROOT), XDG_CONFIG_HOME=str(ROOT / '.config'),
                      XDG_CACHE_HOME=str(ROOT / '.cache'), XDG_DATA_HOME=str(ROOT / '.local/share'))
    args = ['--ozone-platform=wayland' if os.getenv('WAYLAND_DISPLAY') else '--ozone-platform=x11']
    try:
        trial = prepare_trial()
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        # Failure to authenticate or persist state must not become a restart loop.
        print(f'Cannot prepare kiosk update: {error}', file=sys.stderr)
        if REQUEST.is_file():
            REQUEST.unlink(missing_ok=True)
        trial = None
    if trial is None:
        os.execv(CURRENT / 'cuelight', ['cuelight', *args])

    version = trial['version']
    slot = inactive()
    try:
        child = subprocess.Popen([slot / 'cuelight', *args], env={**os.environ, 'CUELIGHT_KIOSK_HEALTH': str(HEALTH)})
    except OSError as error:
        failed(trial, f'Could not launch kiosk update: {error}')
        return 1
    deadline = time.monotonic() + 120
    while child.poll() is None and time.monotonic() < deadline:
        if HEALTH.exists() and json.loads(HEALTH.read_text())['version'] == version:
            activate(slot)
            TRIAL.unlink()
            print(f'Kiosk {version} confirmed by control', flush=True)
            return child.wait()
        time.sleep(1)
    if child.poll() is None:
        child.terminate()
        reason = 'No healthy playback or ready report accepted by control within 120 seconds'
    else:
        reason = f'Kiosk exited before a healthy report (exit {child.returncode})'
    failed(trial, reason)
    # systemd stops any remaining cgroup members before restarting current.
    return 1


def main():
    if os.geteuid() == 0:
        raise SystemExit('Run as the desktop login user, not root.')
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest='command', required=True)
    setup = commands.add_parser('install')
    setup.add_argument('image', type=Path)
    setup.add_argument('--sha256', required=True, help='AppImage digest from the verified release manifest')
    setup.add_argument('--control-url', required=True)
    setup.add_argument('--name', required=True)
    setup.add_argument('--ca-file', type=Path)
    setup.add_argument('--web-ca-file', type=Path, help='Private root to trust for embedded pages')
    commands.add_parser('enable')
    commands.add_parser('run')
    args = parser.parse_args()
    if args.command == 'install':
        install(args)
    elif args.command == 'enable':
        enable()
    else:
        return run()


if __name__ == '__main__':
    sys.exit(main())
