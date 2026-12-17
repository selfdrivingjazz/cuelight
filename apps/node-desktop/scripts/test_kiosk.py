"""Run with an empty 4 MiB tmpfs as HOME and a real release on another filesystem."""
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys

import kiosk


def test_full_disk(image, active):
    home = Path.home()
    assert home.is_mount() and shutil.disk_usage(home).total == 4 << 20 and not any(home.iterdir())
    with image.open('rb') as stream:
        digest = hashlib.file_digest(stream, 'sha256').hexdigest()
    kiosk.UPDATES.mkdir(parents=True)
    (kiosk.ROOT / 'a').symlink_to(active)
    kiosk.activate(kiosk.ROOT / 'a')
    stage = kiosk.UPDATES / '1.2.3'
    stage.mkdir()
    (stage / image.name).symlink_to(image)
    kiosk.REQUEST.touch()
    # The compressed input fits (via the staging link), but the AppImage
    # cannot possibly unpack. The launcher must free the partial extraction.
    result = kiosk.extract_trial(dict(version=stage.name, image=dict(name=image.name, sha256=digest)))
    assert result is None and not kiosk.inactive().exists()
    assert not kiosk.TRIAL.exists() and not kiosk.REQUEST.exists()
    failure = json.loads((kiosk.UPDATES / 'pending-1.2.3.json').read_text())
    assert failure['status'] == 'failed' and 'unsquashfs' in failure['error'], failure
    assert shutil.disk_usage(home).free > 3 << 20

    # Power cut during extraction, with no blocks left even after cleaning up.
    # The preallocated trial must itself be deliverable as the failure record.
    trial = dict(slot='b', version='1.2.4', status='failed', error='Interrupted')
    kiosk.replace(kiosk.TRIAL, json.dumps(trial))
    with (home / 'other-content').open('wb') as stream:
        os.posix_fallocate(stream.fileno(), 0, shutil.disk_usage(home).free)
    assert shutil.disk_usage(home).free == 0
    assert kiosk.prepare_trial() is None
    assert not kiosk.TRIAL.exists() and kiosk.CURRENT.resolve() == active
    assert json.loads((kiosk.UPDATES / 'pending-1.2.4.json').read_text()) == trial
    subprocess.run([kiosk.CURRENT / 'resources/bin/cuelight-player', '--version'], check=True)
    print('PASS: extraction ENOSPC, interrupted trial at zero free bytes, previous player starts')


if __name__ == '__main__':
    test_full_disk(Path(sys.argv[1]).resolve(), Path(sys.argv[2]).resolve())
