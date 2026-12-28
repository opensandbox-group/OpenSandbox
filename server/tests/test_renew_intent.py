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

"""Renew-intent JSON parsing tests."""

import json
from datetime import datetime, timedelta, timezone

import pytest

from opensandbox_server.integrations.renew_intent.intent import parse_renew_intent_json
from opensandbox_server.integrations.renew_intent.consumer import RenewIntentConsumer


def test_parse_matches_ingress_intent_shape():
    raw = (
        '{"sandbox_id":"abc","observed_at":"2026-03-22T12:00:00.123456789Z",'
        '"port":8080,"request_uri":"/x"}'
    )
    intent = parse_renew_intent_json(raw)
    assert intent is not None
    assert intent.sandbox_id == "abc"
    assert intent.port == 8080
    assert intent.request_uri == "/x"
    assert intent.observed_at.tzinfo is not None


@pytest.mark.parametrize(
    ("observed_at", "microsecond"),
    [
        # Go's RFC3339Nano drops trailing zeros, so any fraction length can arrive.
        ("2026-03-22T12:00:00.5Z", 500000),
        ("2026-03-22T12:00:00.12Z", 120000),
        ("2026-03-22T12:00:00.1234Z", 123400),
        ("2026-03-22T12:00:00.12345Z", 123450),
        ("2026-03-22T12:00:00.12345+08:00", 123450),
    ],
)
def test_parse_accepts_short_fractional_seconds(observed_at, microsecond):
    intent = parse_renew_intent_json(json.dumps({"sandbox_id": "abc", "observed_at": observed_at}))
    assert intent is not None
    assert intent.observed_at.microsecond == microsecond


def test_parse_rejects_bad_json():
    assert parse_renew_intent_json("not json") is None


@pytest.mark.parametrize("raw", ["[]", "null", '"sbx-1"', "1"])
def test_parse_rejects_non_object_json(raw):
    assert parse_renew_intent_json(raw) is None


def test_parse_reads_ingress_namespace():
    raw = (
        '{"namespace":"tenant-a","sandbox_id":"abc",'
        '"observed_at":"2026-03-22T12:00:00.123456789Z"}'
    )
    intent = parse_renew_intent_json(raw)
    assert intent is not None
    assert intent.namespace == "tenant-a"


@pytest.mark.parametrize(
    "namespace_json",
    [None, '""', '"   "', "7"],
)
def test_parse_namespace_absent_or_invalid(namespace_json):
    base = '"sandbox_id":"abc","observed_at":"2026-03-22T12:00:00Z"'
    raw = "{" + base + "}" if namespace_json is None else (
        "{" + base + f',"namespace":{namespace_json}' + "}"
    )
    intent = parse_renew_intent_json(raw)
    assert intent is not None
    assert intent.namespace is None


@pytest.mark.parametrize(
    "observed_at,expect_stale",
    [
        (datetime.now(timezone.utc) - timedelta(seconds=400), True),
        (datetime.now(timezone.utc) - timedelta(seconds=10), False),
    ],
)
def test_stale_gate(observed_at, expect_stale):
    assert RenewIntentConsumer._is_stale(observed_at) is expect_stale


def test_access_renew_records_new_deadline_in_lifecycle_history(monkeypatch):
    from datetime import datetime, timedelta, timezone
    from types import SimpleNamespace

    from opensandbox_server.api.schema import RenewSandboxExpirationResponse
    from opensandbox_server.integrations.renew_intent.controller import AccessRenewController
    from opensandbox_server.services import lifecycle_history as history_module

    new_deadline = datetime.now(timezone.utc) + timedelta(minutes=30)
    written: list[tuple[str, datetime]] = []

    class Sandboxes:
        def get_sandbox(self, sandbox_id):
            return SimpleNamespace(
                status=SimpleNamespace(state="Running"),
                expires_at=datetime.now(timezone.utc) + timedelta(minutes=1),
            )

        def renew_expiration(self, sandbox_id, request, extend_only=False):
            return RenewSandboxExpirationResponse(expiresAt=new_deadline)

    class Extensions:
        def get_access_renew_extend_seconds(self, sandbox_id):
            return 1800

    class Repo:
        def update_expiration(self, sandbox_id, expires_at):
            written.append((sandbox_id, expires_at))

    monkeypatch.setattr(history_module, "lifecycle_history_enabled", lambda: True)
    monkeypatch.setattr(history_module, "get_lifecycle_history_repository", lambda: Repo())

    controller = AccessRenewController(Sandboxes(), Extensions())
    assert controller._try_renew_sync("sbx-renew", source="proxy") is True
    history_module.drain_lifecycle_history_renewals()
    assert written == [("sbx-renew", new_deadline)]
