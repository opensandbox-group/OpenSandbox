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

from datetime import datetime, timezone

from app.history.resources import parse_memory_gi
from app.history.store import _eligible_for_missing_close


def test_parse_memory_gi_matches_server_decimal_g() -> None:
    assert parse_memory_gi("1G") == 1_000_000_000 / (1024**3)
    assert parse_memory_gi("1Gi") == 1
    assert parse_memory_gi("1073741824") == 1
    assert parse_memory_gi("512Mi") == 0.5


def test_eligible_for_missing_close_skips_rows_created_after_scan() -> None:
    started = datetime(2026, 1, 1, 12, 0, tzinfo=timezone.utc)
    before = datetime(2026, 1, 1, 11, 0, tzinfo=timezone.utc)
    after = datetime(2026, 1, 1, 12, 30, tzinfo=timezone.utc)
    assert _eligible_for_missing_close(
        {"sandbox_id": "a", "lifecycle_created_at": before},
        started,
    )
    assert not _eligible_for_missing_close(
        {"sandbox_id": "b", "lifecycle_created_at": after},
        started,
    )