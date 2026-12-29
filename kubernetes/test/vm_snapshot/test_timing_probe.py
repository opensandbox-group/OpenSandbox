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

"""Validate measured diagnostic evidence without treating cold boots as restores."""
import io
import json
from pathlib import Path
import tarfile
import tempfile
import unittest

from timing_probe import archive_checkpoint, extract_backup, measure_step, verify_continuity


class TimingProbeTest(unittest.TestCase):
    def test_failed_step_is_recorded_and_propagated(self):
        with tempfile.TemporaryDirectory() as tmp:
            def fail():
                raise RuntimeError("checkpoint failed")
            with self.assertRaisesRegex(RuntimeError, "checkpoint failed"):
                measure_step(Path(tmp), "checkpoint", fail)
            result = json.loads((Path(tmp) / "timings.json").read_text())
            self.assertEqual("failed", result[0]["status"])
            self.assertGreaterEqual(result[0]["elapsed_seconds"], 0)
            self.assertTrue(result[0]["started_at_utc"])
            self.assertTrue(result[0]["finished_at_utc"])

    def test_backup_round_trip_and_digest_rejection(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            source = root / "source"
            source.mkdir()
            (source / "memory").write_bytes(b"memory-state" * 20)
            (source / "state").write_bytes(b"cpu-state")
            archive = root / "backup.tar.gz"
            artifact = archive_checkpoint(source, archive)
            extract_backup(archive, root / "restore", artifact["sha256"])
            self.assertEqual((source / "memory").read_bytes(), (root / "restore/memory").read_bytes())
            with self.assertRaisesRegex(ValueError, "digest"):
                extract_backup(archive, root / "invalid", "sha256:" + "0" * 64)
            self.assertFalse((root / "invalid").exists())

    def test_backup_refuses_existing_destination(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            source = root / "source"
            source.mkdir()
            (source / "state").write_bytes(b"cpu-state")
            target = root / "backup.tar.gz"
            archive_checkpoint(source, target)
            with self.assertRaises(FileExistsError):
                archive_checkpoint(source, target)
            self.assertTrue(target.is_file())

    def test_extraction_rejects_traversal_and_links(self):
        import hashlib
        for name, kind in [("../escape", tarfile.REGTYPE), ("/escape", tarfile.REGTYPE), ("link", tarfile.SYMTYPE), ("hardlink", tarfile.LNKTYPE)]:
            with self.subTest(name=name), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                archive = root / "bad.tar.gz"
                with tarfile.open(archive, "w:gz") as out:
                    member = tarfile.TarInfo(name)
                    member.type = kind
                    member.linkname = "../escape"
                    member.size = 1 if kind == tarfile.REGTYPE else 0
                    out.addfile(member, io.BytesIO(b"x"))
                digest = "sha256:" + hashlib.sha256(archive.read_bytes()).hexdigest()
                with self.assertRaises(ValueError):
                    extract_backup(archive, root / "restore", digest)
                self.assertFalse((root / "escape").exists())

    def test_continuity_rejects_cold_boot_or_disk_mismatch(self):
        before = {"nonce": "a" * 64, "counter": 10, "journalCounter": 10}
        restored = {"nonce": "a" * 64, "counter": 11, "journalCounter": 11}
        verify_continuity(before, restored)
        for change in [{"nonce": "b" * 64}, {"counter": 9, "journalCounter": 9}, {"journalCounter": 5}, {"nonce": ""}]:
            with self.subTest(change=change), self.assertRaises(ValueError):
                verify_continuity(before, dict(restored, **change))


if __name__ == "__main__":
    unittest.main()
