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

"""File-backed records for sandswap sandboxes.

Sandswap owns the SandFS record, but the OpenSandbox-only fields (metadata,
env, extensions, expiry, the image the sandbox was created from) have nowhere
to live on the Sandswap side. They are persisted here and reloaded on restart
to restore expiration timers.
"""

from __future__ import annotations

import json
import logging
import threading
from pathlib import Path
from typing import Optional
from uuid import uuid4

logger = logging.getLogger(__name__)

DEFAULT_STORE_DIR = Path.home() / ".opensandbox" / "sandswap"


class SandswapRecordStore:
    """One JSON file per sandbox under ``<root>/<sandbox_id>.json``."""

    def __init__(self, root: Optional[Path] = None) -> None:
        self._root = Path(root) if root is not None else DEFAULT_STORE_DIR
        # Request threads and expiration timers read-modify-write the same files.
        self._lock = threading.Lock()

    def get(self, sandbox_id: str) -> Optional[dict]:
        return self._read(self._path(sandbox_id))

    def put(self, record: dict) -> None:
        with self._lock:
            self._write(self._path(record["sandbox_id"]), record)

    def update(self, sandbox_id: str, **changes) -> Optional[dict]:
        """Apply ``changes`` under the store lock and persist; None when the record is gone."""
        with self._lock:
            record = self._read(self._path(sandbox_id))
            if record is None:
                return None
            record.update(changes)
            self._write(self._path(sandbox_id), record)
            return record

    def delete(self, sandbox_id: str) -> None:
        with self._lock:
            try:
                self._path(sandbox_id).unlink()
            except FileNotFoundError:
                pass

    def list(self) -> list[dict]:
        with self._lock:
            records = []
            for path in sorted(self._root.glob("*.json")):
                record = self._read(path)
                if record is not None:
                    records.append(record)
            return records

    def _path(self, sandbox_id: str) -> Path:
        return self._root / f"{sandbox_id}.json"

    @staticmethod
    def _read(path: Path) -> Optional[dict]:
        try:
            if path.exists():
                return json.loads(path.read_text(encoding="utf-8"))
        except (json.JSONDecodeError, OSError) as exc:
            logger.warning(f"Failed to read sandswap record {path}: {exc}")
        return None

    @staticmethod
    def _write(path: Path, record: dict) -> None:
        path.parent.mkdir(parents=True, exist_ok=True)
        # A temporary name of its own per write so two writers never race on one.
        tmp = path.with_name(f"{path.stem}.{uuid4().hex}.tmp")
        try:
            tmp.write_text(json.dumps(record), encoding="utf-8")
            tmp.replace(path)
        except OSError:
            try:
                tmp.unlink()
            except OSError:
                pass
            raise
