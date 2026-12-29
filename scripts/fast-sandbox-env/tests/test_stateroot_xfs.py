# Copyright 2026 The OpenSandbox Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

import os
from pathlib import Path
import re
import subprocess
import tempfile
import unittest


ENV_DIR = Path(__file__).resolve().parents[1]
ENV_SH = ENV_DIR / "integration-env.sh"


def shell_function(name, path=ENV_SH):
    match = re.search(rf"^{name}\(\) [({{].*?^[)}}]", path.read_text(), re.MULTILINE | re.DOTALL)
    if match is None:
        raise AssertionError(f"Missing shell function: {name}")
    return match.group(0)


class StateRootXFSTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="stateroot-xfs-test-")
        self.addCleanup(self.tmp.cleanup)
        self.work = Path(self.tmp.name)
        self.mount_point = self.work / "stateroot"
        self.mount_point.mkdir()
        self.loop_file = self.work / "fast-sandbox.img"
        self.loop_file.write_bytes(b"")
        self.calls = self.work / "calls"
        self.calls.touch()

    def run_shell(self, functions, body, definitions="", **overrides):
        script_parts = ["set -eEuo pipefail"]
        for fn in functions:
            script_parts.append(shell_function(fn))
        script_parts.append(
            'log() { printf "%s\\n" "$*" >&2; }\n'
            'pass() { printf "%s\\n" "$*"; }\n'
            'die() { printf "DIE: %s\\n" "$*" >&2; exit 1; }\n'
            'sudo_() { "$@"; }\n'
        )
        if definitions:
            script_parts.append(definitions)
        script_parts.append(body)
        env = dict(
            os.environ,
            XFS_STATEROOT="1",
            XFS_MOUNT_POINT=str(self.mount_point),
            XFS_LOOP_FILE=str(self.loop_file),
            CALLS=str(self.calls),
            **overrides,
        )
        return subprocess.run(
            ["bash", "-c", "\n".join(script_parts)],
            env=env,
            capture_output=True,
            text=True,
            timeout=15,
        )

    def test_defaults_provide_headroom_above_hostready_floor(self):
        text = ENV_SH.read_text()
        self.assertIn('XFS_SIZE="${XFS_SIZE:-48G}"', text)
        self.assertIn('XFS_MIN_FREE_GIB="${XFS_MIN_FREE_GIB:-28}"', text)

    def test_stateroot_scrub_removes_overlaybd_and_runtime_caches(self):
        for node in ("control-plane", "worker"):
            fc = self.mount_point / node / "firecracker"
            for sub in (
                "images",
                "agent",
                "jails",
                "cache",
                "snapshots",
                "overlaybd",
                "oci",
                "sandboxes",
                "native-attempts",
            ):
                d = fc / sub
                d.mkdir(parents=True)
                (d / "marker").write_text("stale")
            keep = fc / "keep-custom"
            keep.mkdir(parents=True)
            (keep / "marker").write_text("keep")

        proc = self.run_shell(["stateroot_scrub"], "stateroot_scrub")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        for node in ("control-plane", "worker"):
            fc = self.mount_point / node / "firecracker"
            for sub in (
                "images",
                "agent",
                "jails",
                "cache",
                "snapshots",
                "overlaybd",
                "oci",
                "sandboxes",
                "native-attempts",
            ):
                self.assertFalse((fc / sub).exists(), f"{node}/{sub} should be purged")
            self.assertTrue((fc / "keep-custom" / "marker").exists())

    def test_stateroot_xfs_up_attaches_loop_device_with_direct_io(self):
        self.loop_file.unlink()
        stubs = r'''
findmnt() { return 1; }
mkfs.xfs() { printf 'mkfs.xfs %s\n' "$*" >> "$CALLS"; }
truncate() { printf 'truncate %s\n' "$*" >> "$CALLS"; : > "$XFS_LOOP_FILE"; }
losetup() {
    printf 'losetup %s\n' "$*" >> "$CALLS"
    case "$*" in
        *"--show"*) printf '/dev/loop7\n' ;;
    esac
}
mount() { printf 'mount %s\n' "$*" >> "$CALLS"; }
tee() { cat; }
cp() { printf 'cp %s\n' "$*" >> "$CALLS"; return 0; }
rm() { printf 'rm %s\n' "$*" >> "$CALLS"; }
'''
        proc = self.run_shell(
            ["ensure_xfsprogs", "stateroot_xfs_mount_loop", "stateroot_xfs_up"],
            "stateroot_xfs_up",
            definitions=stubs,
            XFS_SIZE="48G",
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        calls = self.calls.read_text()
        self.assertIn(f"losetup --find --show --direct-io=on {self.loop_file}", calls)
        self.assertIn(f"mount -o noatime /dev/loop7 {self.mount_point}", calls)
        self.assertNotIn(f"mount -o noatime {self.loop_file}", calls)

    def test_stateroot_xfs_up_detaches_loop_device_when_mount_fails(self):
        self.loop_file.unlink()
        stubs = r'''
findmnt() { return 1; }
mkfs.xfs() { printf 'mkfs.xfs %s\n' "$*" >> "$CALLS"; }
truncate() { : > "$XFS_LOOP_FILE"; }
losetup() {
    printf 'losetup %s\n' "$*" >> "$CALLS"
    case "$*" in
        *"--show"*) printf '/dev/loop7\n' ;;
    esac
}
mount() { return 1; }
'''
        proc = self.run_shell(
            ["ensure_xfsprogs", "stateroot_xfs_mount_loop", "stateroot_xfs_up"],
            "stateroot_xfs_up",
            definitions=stubs,
            XFS_SIZE="48G",
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("losetup --detach /dev/loop7", self.calls.read_text())

    def test_stateroot_xfs_up_remounts_leftover_buffered_loop_mount(self):
        stubs = r'''
findmnt() {
    case "$*" in
        *"FSTYPE"*) printf 'xfs\n' ;;
        *"SOURCE"*) printf '/dev/loop3\n' ;;
    esac
}
df() { printf 'Avail\n30G\n'; }
cat() {
    case "$*" in
        *"/loop/dio"*) printf '0\n' ;;
        *) command cat "$@" ;;
    esac
}
umount() { printf 'umount %s\n' "$*" >> "$CALLS"; }
losetup() {
    printf 'losetup %s\n' "$*" >> "$CALLS"
    case "$*" in
        *"--show"*) printf '/dev/loop7\n' ;;
        *"-j "*) printf '/dev/loop3\n' ;;
    esac
}
mount() { printf 'mount %s\n' "$*" >> "$CALLS"; }
'''
        proc = self.run_shell(
            [
                "stateroot_scrub",
                "stateroot_free_gib",
                "stateroot_xfs_detach_loop",
                "stateroot_xfs_direct_io",
                "stateroot_xfs_mount_loop",
                "stateroot_xfs_up",
            ],
            "stateroot_xfs_up",
            definitions=stubs,
            XFS_SIZE="48G",
            XFS_MIN_FREE_GIB="28",
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        calls = self.calls.read_text()
        self.assertIn(f"umount {self.mount_point}", calls)
        self.assertIn("losetup --detach /dev/loop3", calls)
        self.assertIn(f"losetup --find --show --direct-io=on {self.loop_file}", calls)
        self.assertIn(f"mount -o noatime /dev/loop7 {self.mount_point}", calls)
        self.assertIn("direct I/O", proc.stdout)

    def test_stateroot_xfs_up_reuses_leftover_direct_io_loop_mount(self):
        stubs = r'''
findmnt() {
    case "$*" in
        *"FSTYPE"*) printf 'xfs\n' ;;
        *"SOURCE"*) printf '/dev/loop3\n' ;;
    esac
}
df() { printf 'Avail\n30G\n'; }
cat() {
    case "$*" in
        *"/loop/dio"*) printf '1\n' ;;
        *) command cat "$@" ;;
    esac
}
umount() { printf 'umount %s\n' "$*" >> "$CALLS"; }
losetup() { printf 'losetup %s\n' "$*" >> "$CALLS"; }
mount() { printf 'mount %s\n' "$*" >> "$CALLS"; }
'''
        proc = self.run_shell(
            ["stateroot_scrub", "stateroot_free_gib", "stateroot_xfs_direct_io", "stateroot_xfs_up"],
            "stateroot_xfs_up",
            definitions=stubs,
            XFS_SIZE="48G",
            XFS_MIN_FREE_GIB="28",
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("XFS StateRoot ready (reflink CoW rootfs, scrubbed)", proc.stdout)
        self.assertEqual(self.calls.read_text(), "")

    def test_stateroot_xfs_down_unmounts_loop_device_matched_by_losetup_j(self):
        stubs = r'''
findmnt() {
    case "$*" in
        *"FSTYPE"*) printf 'xfs\n' ;;
        *"SOURCE"*) printf '/dev/loop0\n' ;;
    esac
}
losetup() {
    printf 'losetup %s\n' "$*" >> "$CALLS"
    case "$*" in
        *"-j "*) printf '/dev/loop0\n' ;;
    esac
}
umount() {
    printf 'umount %s\n' "$*" >> "$CALLS"
}
'''
        proc = self.run_shell(
            ["stateroot_xfs_is_loop_mount", "stateroot_xfs_detach_loop", "stateroot_xfs_down"],
            "stateroot_xfs_down",
            definitions=stubs,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        calls = self.calls.read_text()
        self.assertIn(f"umount {self.mount_point}", calls)
        self.assertIn("losetup --detach /dev/loop0", calls)
        self.assertLess(
            calls.index("losetup --detach /dev/loop0"),
            calls.index(f"umount {self.mount_point}"),
        )
        self.assertFalse(self.loop_file.exists())

    def test_stateroot_xfs_down_unmounts_unlinked_deleted_loop_backing_file(self):
        self.loop_file.unlink()
        stubs = r'''
findmnt() {
    case "$*" in
        *"FSTYPE"*) printf 'xfs\n' ;;
        *"SOURCE"*) printf '/dev/loop3\n' ;;
    esac
}
losetup() {
    printf 'losetup %s\n' "$*" >> "$CALLS"
    case "$*" in
        *"-j "*) return 1 ;;
        *"BACK-FILE"*) printf '%s (deleted)\n' "$XFS_LOOP_FILE" ;;
    esac
}
umount() {
    printf 'umount %s\n' "$*" >> "$CALLS"
}
'''
        proc = self.run_shell(
            ["stateroot_xfs_is_loop_mount", "stateroot_xfs_detach_loop", "stateroot_xfs_down"],
            "stateroot_xfs_down",
            definitions=stubs,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        calls = self.calls.read_text()
        self.assertIn(f"umount {self.mount_point}", calls)
        # losetup -j cannot match the unlinked path, so the mount source is used.
        self.assertIn("losetup --detach /dev/loop3", calls)
        self.assertLess(
            calls.index("losetup --detach /dev/loop3"),
            calls.index(f"umount {self.mount_point}"),
        )

    def test_stateroot_xfs_down_skips_unrelated_host_xfs_mount(self):
        stubs = r'''
findmnt() {
    case "$*" in
        *"FSTYPE"*) printf 'xfs\n' ;;
        *"SOURCE"*) printf '/dev/nvme0n1p2\n' ;;
    esac
}
losetup() {
    printf 'losetup %s\n' "$*" >> "$CALLS"
    return 1
}
umount() {
    printf 'umount %s\n' "$*" >> "$CALLS"
}
'''
        proc = self.run_shell(
            ["stateroot_xfs_is_loop_mount", "stateroot_xfs_detach_loop", "stateroot_xfs_down"],
            "stateroot_xfs_down",
            definitions=stubs,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertNotIn("umount", self.calls.read_text())

    def test_stateroot_xfs_down_skips_other_loop_backing_file(self):
        stubs = r'''
findmnt() {
    case "$*" in
        *"FSTYPE"*) printf 'xfs\n' ;;
        *"SOURCE"*) printf '/dev/loop5\n' ;;
    esac
}
losetup() {
    case "$*" in
        *"-j "*) return 1 ;;
        *"BACK-FILE"*) printf '/var/lib/other/disk.img\n' ;;
    esac
}
umount() {
    printf 'umount %s\n' "$*" >> "$CALLS"
}
'''
        proc = self.run_shell(
            ["stateroot_xfs_is_loop_mount", "stateroot_xfs_detach_loop", "stateroot_xfs_down"],
            "stateroot_xfs_down",
            definitions=stubs,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertNotIn("umount", self.calls.read_text())

    def test_failure_dump_includes_node_firecracker_ready_and_stateroot_usage(self):
        text = shell_function("failure_dump")
        self.assertIn("FirecrackerReady", text)
        self.assertIn('df -h "$XFS_MOUNT_POINT"', text)
        self.assertIn('findmnt -o TARGET,SOURCE,FSTYPE,OPTIONS "$XFS_MOUNT_POINT"', text)


if __name__ == "__main__":
    unittest.main()
