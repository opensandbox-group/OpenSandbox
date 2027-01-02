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

import threading
from datetime import datetime, timedelta, timezone
from unittest.mock import Mock

import pytest

from opensandbox_server.api.schema import RenewSandboxExpirationResponse
from opensandbox_server.services import lifecycle_history as history_module


def test_concurrent_renewals_are_recorded_in_the_order_they_were_applied(monkeypatch) -> None:
    """An HTTP renewal and a renew-intent renewal of one sandbox can race.

    The first one applied is still finishing in the runtime when the second
    starts; the second must not reach the history writer first.
    """
    first = datetime.now(timezone.utc) + timedelta(hours=1)
    second = first + timedelta(hours=1)
    written: list[datetime] = []
    first_applied = threading.Event()
    finish_first = threading.Event()

    class Repo:
        def update_expiration(self, sandbox_id: str, expires_at: datetime) -> None:
            written.append(expires_at)

    monkeypatch.setattr(history_module, "lifecycle_history_enabled", lambda: True)
    monkeypatch.setattr(history_module, "get_lifecycle_history_repository", lambda: Repo())

    def slow_first_renewal() -> RenewSandboxExpirationResponse:
        first_applied.set()
        assert finish_first.wait(timeout=10)
        return RenewSandboxExpirationResponse(expiresAt=first)

    def second_renewal() -> RenewSandboxExpirationResponse:
        return RenewSandboxExpirationResponse(expiresAt=second)

    a = threading.Thread(
        target=history_module.renew_with_lifecycle_history, args=("sbx-race", slow_first_renewal)
    )
    b = threading.Thread(
        target=history_module.renew_with_lifecycle_history, args=("sbx-race", second_renewal)
    )
    a.start()
    assert first_applied.wait(timeout=10)
    b.start()
    b.join(timeout=0.2)
    finish_first.set()
    a.join(timeout=10)
    b.join(timeout=10)
    history_module.drain_lifecycle_history_renewals()

    # The first deadline may be coalesced away, but never written after the second.
    assert written in ([first, second], [second])


def test_renewals_queued_behind_a_slow_write_collapse_to_the_newest(monkeypatch) -> None:
    """With PostgreSQL slow or down, the backlog must not grow with each renewal."""
    base = datetime.now(timezone.utc) + timedelta(hours=1)
    deadlines = [base + timedelta(minutes=i) for i in range(10)]
    written: list[datetime] = []
    first_write_started = threading.Event()
    release_first_write = threading.Event()

    class Repo:
        def update_expiration(self, sandbox_id: str, expires_at: datetime) -> None:
            if not written:
                first_write_started.set()
                assert release_first_write.wait(timeout=10)
            written.append(expires_at)

    monkeypatch.setattr(history_module, "lifecycle_history_enabled", lambda: True)
    monkeypatch.setattr(history_module, "get_lifecycle_history_repository", lambda: Repo())

    def renewal(expires_at: datetime):
        return lambda: RenewSandboxExpirationResponse(expiresAt=expires_at)

    history_module.renew_with_lifecycle_history("sbx-slow", renewal(deadlines[0]))
    assert first_write_started.wait(timeout=10)
    for deadline in deadlines[1:]:
        history_module.renew_with_lifecycle_history("sbx-slow", renewal(deadline))
    release_first_write.set()
    history_module.drain_lifecycle_history_renewals()

    assert written == [deadlines[0], deadlines[-1]]


def test_failed_renewal_queues_no_history_write(monkeypatch) -> None:
    written: list[datetime] = []

    class Repo:
        def update_expiration(self, sandbox_id: str, expires_at: datetime) -> None:
            written.append(expires_at)

    monkeypatch.setattr(history_module, "lifecycle_history_enabled", lambda: True)
    monkeypatch.setattr(history_module, "get_lifecycle_history_repository", lambda: Repo())

    def rejected() -> RenewSandboxExpirationResponse:
        raise RuntimeError("runtime rejected the renewal")

    try:
        history_module.renew_with_lifecycle_history("sbx-rejected", rejected)
    except RuntimeError:
        pass
    history_module.drain_lifecycle_history_renewals()

    assert written == []


@pytest.mark.parametrize("fail_creation", [True, False], ids=["create-writer", "submit-write"])
def test_queue_failure_allows_next_renewal_to_be_recorded(monkeypatch, fail_creation) -> None:
    sandbox_id = "sbx-retry"
    first = datetime(2026, 12, 27, 12, tzinfo=timezone.utc)
    second = first + timedelta(hours=1)
    writer = Mock()
    make_writer = Mock(return_value=writer)
    repository = Mock()
    if fail_creation:
        make_writer.side_effect = [RuntimeError("cannot create writer"), writer]
    else:
        writer.submit.side_effect = [RuntimeError("cannot submit write"), None]
    monkeypatch.setattr(history_module, "ThreadPoolExecutor", make_writer)
    monkeypatch.setattr(history_module, "_renew_writer", None)
    monkeypatch.setattr(history_module, "_pending_renewals", {})
    monkeypatch.setattr(history_module, "lifecycle_history_enabled", lambda: True)
    monkeypatch.setattr(history_module, "get_lifecycle_history_repository", lambda: repository)

    try:
        for deadline in (first, second):
            result = history_module.renew_with_lifecycle_history(
                sandbox_id, lambda: RenewSandboxExpirationResponse(expires_at=deadline)
            )
            assert result.expires_at == deadline

        assert writer.submit.call_count == (1 if fail_creation else 2)
        callback, key = writer.submit.call_args.args
        callback(key)
        repository.update_expiration.assert_called_once_with(sandbox_id, second)
    finally:
        history_module.drain_lifecycle_history_renewals()
