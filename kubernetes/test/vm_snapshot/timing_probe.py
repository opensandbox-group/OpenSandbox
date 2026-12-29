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

"""Timing and verified backup helpers for disposable, runtime-level VM probes.

This harness never enables production VM gates and is not a metadata publisher.
Only run runtime commands against resources created for the current probe.
"""
from datetime import datetime, timezone
import hashlib
import json
from pathlib import Path, PurePosixPath
import re
import shutil
import tarfile
import time


def sha256_file(path):
    digest = hashlib.sha256()
    with Path(path).open("rb") as source:
        for block in iter(lambda: source.read(1024 * 1024), b""):
            digest.update(block)
    return "sha256:" + digest.hexdigest()


def measure_step(root, name, action):
    """Record wall-clock boundaries and monotonic duration, including failures."""
    root = Path(root)
    root.mkdir(parents=True, exist_ok=True)
    record = {"step": name, "started_at_utc": datetime.now(timezone.utc).isoformat()}
    start = time.monotonic()
    try:
        result = action()
        record.update(status="passed", result=result)
        return result
    except Exception as error:
        record.update(status="failed", error=str(error))
        raise
    finally:
        record.update(finished_at_utc=datetime.now(timezone.utc).isoformat(), elapsed_seconds=round(time.monotonic() - start, 6))
        path = root / "timings.json"
        records = json.loads(path.read_text(encoding="utf-8")) if path.exists() else []
        records.append(record)
        temporary = path.with_suffix(".json.tmp")
        temporary.write_text(json.dumps(records, ensure_ascii=False, indent=2), encoding="utf-8")
        temporary.replace(path)


def archive_checkpoint(source, destination):
    """Back up the entire checkpoint closure without following any links."""
    source, destination = Path(source), Path(destination)
    if not source.is_dir() or source.is_symlink():
        raise ValueError("checkpoint must be a regular directory")
    if destination.resolve().is_relative_to(source.resolve()):
        raise ValueError("backup must be outside the checkpoint directory")
    paths = sorted(source.rglob("*"))
    if not paths:
        raise ValueError("empty checkpoint")
    for path in paths:
        if path.is_symlink() or not (path.is_file() or path.is_dir()):
            raise ValueError("checkpoint contains a link or unsupported file")
    with tarfile.open(destination, "x:gz", compresslevel=1) as archive:
        for path in paths:
            archive.add(path, arcname=path.relative_to(source).as_posix(), recursive=False)
    return {"path": str(destination), "sha256": sha256_file(destination), "bytes": destination.stat().st_size}


def extract_backup(archive_path, destination, expected_digest):
    """Verify bytes before extraction and reject link or path traversal entries."""
    archive_path, destination = Path(archive_path), Path(destination)
    actual = sha256_file(archive_path)
    if not re.fullmatch(r"sha256:[0-9a-f]{64}", expected_digest) or actual != expected_digest:
        raise ValueError("backup digest mismatch")
    if destination.exists():
        raise FileExistsError(destination)
    with tarfile.open(archive_path, "r:gz") as archive:
        members = archive.getmembers()
        names = set()
        for member in members:
            path = PurePosixPath(member.name)
            if not member.name or "\\" in member.name or ":" in member.name or path.is_absolute() or ".." in path.parts or member.name in names or not (member.isfile() or member.isdir()):
                raise ValueError("unsafe backup member: " + member.name)
            names.add(member.name)
        destination.mkdir(mode=0o700)
        for member in members:
            target = destination.joinpath(*PurePosixPath(member.name).parts)
            if member.isdir():
                target.mkdir(parents=True, exist_ok=True)
            else:
                target.parent.mkdir(parents=True, exist_ok=True)
                with archive.extractfile(member) as source, target.open("xb") as output:
                    if member.sparse is None:
                        shutil.copyfileobj(source, output, 1024 * 1024)
                    else:
                        # GNU sparse backups describe only allocated extents.
                        # Keep holes instead of writing tens of GiB of zeros.
                        for offset, length in member.sparse:
                            if offset < 0 or length < 0 or offset + length > member.size:
                                raise ValueError("invalid sparse backup extent")
                            source.seek(offset)
                            output.seek(offset)
                            remaining = length
                            while remaining:
                                block = source.read(min(remaining, 1024 * 1024))
                                if not block:
                                    raise ValueError("truncated sparse backup")
                                output.write(block)
                                remaining -= len(block)
                        output.truncate(member.size)
    return {"path": str(destination), "verified_sha256": actual, "members": len(members)}


def verify_continuity(before, restored):
    nonce = before.get("nonce", "")
    if not isinstance(nonce, str) or not re.fullmatch(r"[0-9a-f]{64}", nonce) or restored.get("nonce") != nonce:
        raise ValueError("restored memory nonce differs from the source")
    counter, journal = restored.get("counter"), restored.get("journalCounter")
    if type(counter) is not int or type(journal) is not int or type(before.get("counter")) is not int or counter < before["counter"] or counter != journal:
        raise ValueError("restored counter or writable journal is inconsistent")
    return {"nonce_matches": True, "counter": counter, "journalCounter": journal}
