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

from __future__ import annotations


_MAX_RELATIVE_PATH_LEN = 512


def normalize_relative_path(raw: str) -> str | None:
    if "\x00" in raw or any(ord(ch) < 32 or ord(ch) == 127 for ch in raw):
        return None
    trimmed = raw.strip().replace("\\", "/")
    if not trimmed or trimmed.startswith("/") or len(trimmed) > _MAX_RELATIVE_PATH_LEN:
        return None
    parts = [part for part in trimmed.split("/") if part]
    normalized: list[str] = []
    for part in parts:
        if part == ".":
            continue
        if part == "..":
            return None
        normalized.append(part)
    if not normalized:
        return None
    result = "/".join(normalized)
    if len(result) > _MAX_RELATIVE_PATH_LEN:
        return None
    return result
