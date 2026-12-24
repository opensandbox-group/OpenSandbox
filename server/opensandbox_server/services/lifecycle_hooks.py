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

"""Server-triggered lifecycle hooks (OSEP-0020).

``prePause`` and ``postResume`` run inside the sandbox, but the server drives
them: it triggers the hook through execd's event-only ``POST /v1/lifecycle/run``
and applies the hook's ``failurePolicy`` to the outcome. A paused container still
accepts TCP connections but never answers, so ``prePause`` has to finish before
the freeze and ``postResume`` can only run after the thaw.

"""

from __future__ import annotations

import time
from dataclasses import dataclass
from http import HTTPStatus

import httpx

from opensandbox_server.api.schema import Endpoint, SandboxLifecycle

RUN_PATH = "/v1/lifecycle/run"
STATUS_PATH = "/v1/lifecycle/status"

# execd answers 504 at the hook's own timeout; the margin covers its process
# teardown and the transport on both sides of the exchange.
HTTP_TIMEOUT_MARGIN_SECONDS = 10
# R4: the server and execd both default an omitted hook timeout to 60 seconds.
DEFAULT_HOOK_TIMEOUT_SECONDS = 60
STARTUP_POLL_INTERVAL_SECONDS = 0.5
# execd reports the last 4 KiB of each stream; an error message keeps a readable tail.
REPORTED_OUTPUT_LIMIT = 200

_STARTUP_STATES = {"pending", "running", "succeeded", "failed"}


@dataclass(frozen=True)
class HookFailure:
    """Why a triggered hook, or the startup gate before it, did not succeed."""

    reason: str
    detail: str


def run_transition_hook(endpoint: Endpoint, event: str, timeout_seconds: int) -> HookFailure | None:
    """Trigger ``event`` in the sandbox and wait for its outcome; ``None`` when it succeeded."""
    try:
        with _client(httpx.Timeout(timeout_seconds + HTTP_TIMEOUT_MARGIN_SECONDS)) as client:
            response = client.post(
                _execd_url(endpoint, RUN_PATH), json={"event": event}, headers=endpoint.headers
            )
    except httpx.HTTPError as exc:
        return HookFailure("unreachable", f"execd could not be reached: {exc}")

    # execd answers 504 with the same result shape when the hook times out.
    if failure := _status_failure(response, "run", ok=(HTTPStatus.OK, HTTPStatus.GATEWAY_TIMEOUT)):
        return failure
    result = _decode(response, "run result")
    if isinstance(result, HookFailure):
        return result

    if result.get("executed"):
        return _failed_run(result)
    # A hook the server believes is configured reporting not_configured counts
    # as a failure (OSEP-0020 R5): the configured state must not silently vanish.
    reason = result.get("reason") or "not_configured"
    detail = {
        "hook_timeout": f"the hook did not finish within {timeout_seconds} seconds",
        "not_configured": f"execd has no {event} hook configured",
    }.get(reason, f"execd did not run the hook ({reason})")
    return HookFailure(reason, detail)


def wait_for_lifecycle_startup(endpoint: Endpoint, timeout_seconds: float) -> HookFailure | None:
    """Block until execd reports lifecycle startup ``succeeded``; ``None`` once it does.

    ``/ping`` already answers while ``preStart`` runs, so liveness alone cannot
    tell whether the sandbox is ready for ``postResume`` (OSEP-0020 R14).
    """
    deadline = time.monotonic() + timeout_seconds
    while True:
        state, failure = _startup_state(endpoint)
        if failure is not None:
            return failure
        if state == "succeeded":
            return None
        if state == "failed":
            return HookFailure("startup_failed", "execd reported that lifecycle startup failed")
        if time.monotonic() >= deadline:
            return HookFailure(
                "startup_timeout",
                f"lifecycle startup did not complete within {timeout_seconds:g} seconds",
            )
        time.sleep(STARTUP_POLL_INTERVAL_SECONDS)


def startup_wait_budget(lifecycle: SandboxLifecycle) -> float:
    """How long resume may wait for ``preStart`` to finish: the hook's own timeout."""
    pre_start = lifecycle.pre_start
    if pre_start is not None and pre_start.timeout_seconds is not None:
        return pre_start.timeout_seconds + HTTP_TIMEOUT_MARGIN_SECONDS
    return DEFAULT_HOOK_TIMEOUT_SECONDS + HTTP_TIMEOUT_MARGIN_SECONDS


def _client(timeout: httpx.Timeout) -> httpx.Client:
    # A sandbox is an internal target: operator proxy settings must not apply.
    return httpx.Client(timeout=timeout, trust_env=False)


def _execd_url(endpoint: Endpoint, path: str) -> str:
    base = endpoint.endpoint.rstrip("/")
    if not base.startswith(("http://", "https://")):
        base = f"http://{base}"
    return base + path


def _status_failure(
    response: httpx.Response, what: str, ok: tuple[HTTPStatus, ...]
) -> HookFailure | None:
    if response.status_code == HTTPStatus.NOT_FOUND:
        # An execd built without the lifecycle API can never run or report on hooks.
        return HookFailure(
            "unsupported", f"the sandbox execd does not expose the lifecycle {what} endpoint"
        )
    if response.status_code not in ok:
        return HookFailure("unreachable", f"execd answered HTTP {response.status_code}")
    return None


def _decode(response: httpx.Response, what: str) -> dict | HookFailure:
    try:
        result = response.json()
    except ValueError:
        result = None
    if not isinstance(result, dict):
        return HookFailure("unreachable", f"execd returned an unreadable {what}")
    return result


def _failed_run(result: dict) -> HookFailure | None:
    exit_code = result.get("exitCode")
    if exit_code is None:
        return HookFailure("hook_failed", result.get("error") or "the command could not be started")
    if exit_code == 0:
        return None
    detail = f"exit code {exit_code}"
    stderr_tail = _tail(result.get("stderr"))
    if stderr_tail:
        detail += f"; stderr: {stderr_tail}"
    return HookFailure("hook_failed", detail)


def _tail(text: object) -> str:
    collapsed = " ".join(str(text).split())
    return collapsed[-REPORTED_OUTPUT_LIMIT:]


def _startup_state(endpoint: Endpoint) -> tuple[str | None, HookFailure | None]:
    try:
        with _client(httpx.Timeout(HTTP_TIMEOUT_MARGIN_SECONDS)) as client:
            response = client.get(_execd_url(endpoint, STATUS_PATH), headers=endpoint.headers)
    except httpx.HTTPError as exc:
        return None, HookFailure(
            "unreachable", f"execd lifecycle status could not be reached: {exc}"
        )

    if failure := _status_failure(response, "status", ok=(HTTPStatus.OK,)):
        return None, failure
    result = _decode(response, "lifecycle status")
    state = result.get("startup", {}).get("state") if isinstance(result, dict) else None
    if state not in _STARTUP_STATES:
        return None, HookFailure("unreachable", "execd returned an unreadable lifecycle status")
    return state, None
