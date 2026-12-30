#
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
#
"""Shared header helpers for lifecycle control-plane requests."""

from collections.abc import Mapping

LIFECYCLE_API_KEY_HEADER = "OPEN-SANDBOX-API-KEY"


def _api_key_header_names(headers: Mapping[str, str]) -> list[str]:
    target = LIFECYCLE_API_KEY_HEADER.lower()
    return [name for name in headers if name.lower() == target]


def has_header(headers: Mapping[str, str], name: str) -> bool:
    """Return True if ``headers`` contains ``name`` (case-insensitive)."""
    target = name.lower()
    return any(existing.lower() == target for existing in headers)


def resolve_lifecycle_api_key(
    headers: Mapping[str, str],
    api_key: str | None,
) -> str:
    """Return the API key lifecycle requests will send for ``headers``.

    An explicit API-key header wins over the configured key, including an
    empty one. When the same header is present under several spellings, the
    first one wins, matching :func:`apply_default_lifecycle_api_key`.
    """
    supplied = _api_key_header_names(headers)
    if supplied:
        return headers[supplied[0]]
    return api_key or ""


def apply_default_lifecycle_api_key(
    headers: Mapping[str, str],
    api_key: str | None,
) -> dict[str, str]:
    """Return a copy of ``headers`` with one API-key spelling and the default.

    Header names are case-insensitive but dict keys are not, so an explicit
    key may appear under several spellings. Only the first spelling is kept;
    any duplicates are dropped so the request cannot send two key values.
    """
    resolved = dict(headers)
    supplied = _api_key_header_names(resolved)
    if supplied:
        for duplicate in supplied[1:]:
            del resolved[duplicate]
    elif api_key:
        resolved[LIFECYCLE_API_KEY_HEADER] = api_key
    return resolved
