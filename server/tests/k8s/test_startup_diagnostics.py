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
import time
from types import SimpleNamespace
from typing import cast

import pytest
from fastapi import HTTPException
from kubernetes.client import ApiException

from opensandbox_server.api import lifecycle
from opensandbox_server.api.schema import ImageAuth
from opensandbox_server.services.constants import SandboxErrorCodes
from opensandbox_server.services.k8s import k8s_diagnostics, kubernetes_service
from opensandbox_server.services.k8s.agent_sandbox_provider import AgentSandboxProvider
from opensandbox_server.services.k8s.batchsandbox_provider import BatchSandboxProvider


@pytest.fixture
def startup(k8s_service, mock_workload, monkeypatch):
    metadata = mock_workload["metadata"]
    metadata["namespace"] = "test-namespace"
    monkeypatch.setattr(k8s_service, "generate_sandbox_id", lambda: metadata["name"])
    provider = k8s_service.workload_provider
    provider.create_workload.return_value = {"name": metadata["name"], "uid": metadata["uid"]}
    provider.get_workload.return_value = mock_workload
    mock_workload["status"] = {"phase": "Failed"}
    provider.get_status.return_value = BatchSandboxProvider(k8s_service.k8s_client).get_status(
        mock_workload
    )
    return k8s_service


def _failed_pod():
    return SimpleNamespace(
        metadata=SimpleNamespace(
            name="sbx-pod-0",
            namespace="test-namespace",
            uid="pod-uid",
            owner_references=[
                SimpleNamespace(name="test-sandbox-123", uid="abc-123", controller=True)
            ],
        ),
        status=SimpleNamespace(
            container_statuses=[
                SimpleNamespace(
                    name="sandbox",
                    state=SimpleNamespace(
                        terminated=SimpleNamespace(exit_code=1, reason="Error", message=None)
                    ),
                )
            ],
        ),
    )


@pytest.mark.asyncio
async def test_early_exit_collected_once_before_rollback(startup, create_sandbox_request):
    calls = []

    def list_pods(**kwargs):
        if "delete" in calls:
            return []
        calls.append("pods")
        return [_failed_pod()]

    startup.k8s_client.list_pods.side_effect = list_pods
    startup.workload_provider.delete_workload.side_effect = lambda *_: calls.append("delete")

    with pytest.raises(HTTPException) as error:
        await startup.create_sandbox(create_sandbox_request)

    assert error.value.status_code == 500
    detail = cast(dict[str, str], error.value.detail)
    assert detail["code"] == SandboxErrorCodes.K8S_POD_FAILED
    assert "Operation failed" in detail["message"]
    assert "container sandbox terminated (exit=1): Error" in detail["message"]
    assert calls == ["pods", "delete"]
    startup.k8s_client.list_pods.assert_called_once()
    assert 0 < sum(startup.k8s_client.list_pods.call_args.kwargs["request_timeout"]) <= 1


def test_create_error_over_http(startup, client, auth_headers, sample_sandbox_request, monkeypatch):
    monkeypatch.setattr(lifecycle, "sandbox_service", startup)
    pod = _failed_pod()
    pod.status.container_statuses[0].state.terminated.message = "private termination output"
    startup.k8s_client.list_pods.return_value = [pod]
    core = startup.k8s_client.get_core_v1_api.return_value

    def event(uid, message):
        return SimpleNamespace(
            involved_object=SimpleNamespace(namespace="test-namespace", name="sbx-pod-0", uid=uid),
            reason="Unhealthy",
            message=message,
            last_timestamp="2026-01-01T00:00:00Z",
        )

    core.list_namespaced_event.return_value = SimpleNamespace(
        items=[
            event("old-pod", "Readiness probe failed: stale"),
            event("pod-uid", "Startup probe failed: private probe output"),
        ]
    )
    response = client.post(
        "/v1/sandboxes", headers=auth_headers, json={**sample_sandbox_request, "metadata": {}}
    )
    assert response.status_code == 500, response.text
    assert response.json() == {
        "code": SandboxErrorCodes.K8S_POD_FAILED,
        "message": "Sandbox test-sandbox-123 failed: Operation failed. Pod startup details: "
        "pod sbx-pod-0: container sandbox terminated (exit=1): Error; event Unhealthy (Startup probe failed)",
    }
    core.read_namespaced_pod_log.assert_not_called()
    startup.workload_provider.delete_workload.assert_called_once()

    startup.workload_provider.get_workload.return_value = None
    response = client.get("/v1/sandboxes/test-sandbox-123", headers=auth_headers)
    assert response.status_code == 404
    assert set(response.json()) == {"code", "message"}
    startup.k8s_client.list_pods.assert_called_once()


@pytest.mark.asyncio
@pytest.mark.parametrize("init", [True, False])
async def test_exit_survives_event_denial_and_failed_cleanup(startup, create_sandbox_request, init):
    pod = _failed_pod()
    container = pod.status.container_statuses[0]
    if init:
        pod.status.init_container_statuses = [container]
        pod.status.container_statuses = []
        container.name = "installer"
        expected = "init container installer terminated (exit=1): Error"
    else:
        container.state = SimpleNamespace(waiting=SimpleNamespace(reason="CrashLoopBackOff"))
        container.restart_count = 1
        container.last_state = SimpleNamespace(
            terminated=SimpleNamespace(exit_code=137, signal=9, reason="OOMKilled")
        )
        expected = "container sandbox previously terminated (exit=137, signal=9): OOMKilled"
    startup.k8s_client.list_pods.return_value = [pod]
    core = startup.k8s_client.get_core_v1_api.return_value
    core.list_namespaced_event.side_effect = ApiException(status=403)
    startup.workload_provider.delete_workload.side_effect = ApiException(status=500)

    with pytest.raises(HTTPException) as error:
        await startup.create_sandbox(create_sandbox_request)

    assert error.value.status_code == 500
    detail = cast(dict[str, str], error.value.detail)
    assert detail["code"] == SandboxErrorCodes.K8S_POD_FAILED
    assert expected in detail["message"]
    startup.workload_provider.delete_workload.assert_called_once()


@pytest.mark.asyncio
@pytest.mark.parametrize("mismatch", ["owner", "namespace", "deleting", "missing", "denied"])
async def test_no_unrelated_evidence(startup, create_sandbox_request, mismatch):
    pod = _failed_pod()
    client = startup.k8s_client
    client.list_pods.return_value = [pod]
    if mismatch == "owner":
        pod.metadata.owner_references[0].uid = "replacement"
    elif mismatch == "namespace":
        pod.metadata.namespace = "other"
    elif mismatch == "deleting":
        pod.metadata.deletion_timestamp = "2026-01-01T00:00:00Z"
    else:
        client.list_pods.side_effect = ApiException(status=403 if mismatch == "denied" else 404)

    with pytest.raises(HTTPException) as error:
        await startup.create_sandbox(create_sandbox_request)

    assert error.value.detail == {
        "code": SandboxErrorCodes.K8S_POD_FAILED,
        "message": "Sandbox test-sandbox-123 failed: Operation failed",
    }
    if mismatch in ("missing", "denied"):
        client.get_core_v1_api.assert_not_called()
    else:
        events = client.get_core_v1_api.return_value.list_namespaced_event
        events.assert_called_once()
        assert events.call_args.kwargs["namespace"] == "test-namespace"
        assert events.call_args.kwargs["field_selector"] == (
            "involvedObject.name=test-sandbox-123,involvedObject.uid=abc-123,type=Warning"
        )
    startup.workload_provider.delete_workload.assert_called_once()


@pytest.mark.asyncio
async def test_current_pod_without_details_skips_workload_events(startup, create_sandbox_request):
    old = _failed_pod()
    old.metadata.deletion_timestamp = "2026-01-01T00:00:00Z"
    current = _failed_pod()
    current.metadata.name = "sbx-pod-1"
    current.metadata.uid = "current-uid"
    current.status = None
    startup.k8s_client.list_pods.return_value = [old, current]
    events = startup.k8s_client.get_core_v1_api.return_value.list_namespaced_event
    events.return_value = SimpleNamespace(items=[])

    with pytest.raises(HTTPException) as error:
        await startup.create_sandbox(create_sandbox_request)

    assert cast(dict[str, str], error.value.detail)["message"] == (
        "Sandbox test-sandbox-123 failed: Operation failed"
    )
    events.assert_called_once()
    assert events.call_args.kwargs["field_selector"] == (
        "involvedObject.name=sbx-pod-1,involvedObject.uid=current-uid,type=Warning"
    )


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("provider", "condition", "fallback"),
    [
        (BatchSandboxProvider, {"type": "PodFailed", "status": "True"}, "Operation failed"),
        (
            AgentSandboxProvider,
            {"type": "Ready", "status": "False", "reason": "PodFailed"},
            "Sandbox pod failed.",
        ),
    ],
)
@pytest.mark.parametrize("from_controller", [True, False])
async def test_only_provider_fallback_needs_pod_details(
    startup, mock_workload, create_sandbox_request, provider, condition, fallback, from_controller
):
    condition = {**condition, "message": fallback if from_controller else "  "}
    mock_workload["status"]["conditions"] = [condition]
    startup.workload_provider.get_status.side_effect = provider(startup.k8s_client).get_status
    startup.k8s_client.list_pods.return_value = [_failed_pod()]

    with pytest.raises(HTTPException) as error:
        await startup.create_sandbox(create_sandbox_request)

    assert error.value.status_code == 500
    message = cast(dict[str, str], error.value.detail)["message"]
    prefix = f"Sandbox test-sandbox-123 failed: {fallback}"
    if from_controller:
        assert message == prefix
        startup.k8s_client.list_pods.assert_not_called()
    else:
        assert message.startswith(prefix.removesuffix(".") + ". Pod startup details:")
        assert "container sandbox terminated (exit=1): Error" in message
        startup.k8s_client.list_pods.assert_called_once()
    startup.workload_provider.delete_workload.assert_called_once()


@pytest.mark.parametrize(
    ("state", "reason", "message", "expected", "lookups"),
    [
        ("Failed", "ContainerFailed", "  ", "failed: ContainerFailed", 1),
        ("Failed", None, "Mount rejected", "failed: Mount rejected", 0),
        ("Failed", None, None, "failed: no failure details", 1),
        ("Terminated", "SANDBOX_EXPIRED", "  ", "ready: SANDBOX_EXPIRED", 0),
        ("Terminated", None, "Setup stopped", "ready: Setup stopped", 0),
        ("Terminated", "Completed", "Finished", "ready: Completed (Finished)", 0),
    ],
)
def test_terminal_message_and_single_rollback_over_http(
    startup,
    client,
    auth_headers,
    sample_sandbox_request,
    monkeypatch,
    state,
    reason,
    message,
    expected,
    lookups,
):
    monkeypatch.setattr(lifecycle, "sandbox_service", startup)
    startup.workload_provider.get_status.return_value = {
        "state": state,
        "reason": reason,
        "message": message,
    }
    startup.k8s_client.list_pods.return_value = []
    response = client.post(
        "/v1/sandboxes", headers=auth_headers, json={**sample_sandbox_request, "metadata": {}}
    )
    assert response.status_code == (500 if state == "Failed" else 409)
    assert response.json()["message"].endswith(expected)
    assert startup.k8s_client.list_pods.call_count == lookups
    startup.workload_provider.delete_workload.assert_called_once()


@pytest.mark.asyncio
async def test_pool_task_failure_uses_workload_only(startup, create_sandbox_request, mock_workload):
    mock_workload["spec"]["poolRef"] = "warm"
    mock_workload["status"] = {"phase": "Succeed", "taskFailed": 1, "ready": 1}
    startup.workload_provider.get_status.side_effect = BatchSandboxProvider(
        startup.k8s_client
    ).get_status

    with pytest.raises(HTTPException) as error:
        await startup.create_sandbox(create_sandbox_request)

    assert "1 sandbox task(s) failed" in cast(dict[str, str], error.value.detail)["message"]
    startup.k8s_client.list_pods.assert_not_called()
    startup.k8s_client.read_pod.assert_not_called()
    startup.k8s_client.get_core_v1_api.assert_not_called()


@pytest.mark.asyncio
@pytest.mark.parametrize("provider", [BatchSandboxProvider, AgentSandboxProvider])
async def test_secret_rejection_before_provider_rollback(
    startup, create_sandbox_request, mock_workload, provider
):
    client = startup.k8s_client
    create_sandbox_request.image.auth = ImageAuth(username="example", password="synthetic")
    client.create_custom_object.return_value = mock_workload
    rejection = ApiException(status=403, reason="Forbidden")
    rejection.body = "private admission response"
    client.create_secret.side_effect = rejection
    startup.workload_provider.create_workload.side_effect = provider(client).create_workload

    with pytest.raises(HTTPException) as error:
        await startup.create_sandbox(create_sandbox_request)

    detail = cast(dict[str, str], error.value.detail)
    assert detail["code"] == SandboxErrorCodes.K8S_API_ERROR
    assert "imagePullSecret" in detail["message"] and "403" in detail["message"]
    assert "private" not in detail["message"] and "synthetic" not in detail["message"]
    client.delete_custom_object.assert_called_once()
    startup.workload_provider.delete_workload.assert_called_once()
    client.list_pods.assert_not_called()


@pytest.mark.asyncio
async def test_timed_out_read_does_not_start_an_event_lookup_after_rollback(
    startup, monkeypatch, create_sandbox_request
):
    release = threading.Event()
    slots = threading.BoundedSemaphore(1)
    monkeypatch.setattr(k8s_diagnostics, "_STARTUP_READ_SLOTS", slots)

    def slow_read(**kwargs):
        release.wait(2)
        return [_failed_pod()]

    monkeypatch.setattr(kubernetes_service, "_EARLY_FAILURE_DETAILS_TIMEOUT_SECONDS", 0.05)
    startup.k8s_client.list_pods.side_effect = slow_read
    try:
        started = time.monotonic()
        with pytest.raises(HTTPException) as error:
            await startup.create_sandbox(create_sandbox_request)
        assert time.monotonic() - started < 1
        assert "Pod startup details" not in cast(dict[str, str], error.value.detail)["message"]
        startup.workload_provider.delete_workload.assert_called_once()
        # The blocked worker still occupies the only slot after the caller times out.
        assert not slots.acquire(blocking=False)
    finally:
        release.set()
    assert slots.acquire(timeout=1)
    startup.k8s_client.get_core_v1_api.return_value.list_namespaced_event.assert_not_called()


@pytest.mark.asyncio
async def test_replaced_workload_is_neither_diagnosed_nor_deleted(
    startup, create_sandbox_request, mock_workload
):
    mock_workload["metadata"]["uid"] = "replacement"
    with pytest.raises(HTTPException) as error:
        await startup.create_sandbox(create_sandbox_request)

    assert error.value.status_code == 409
    startup.workload_provider.get_status.assert_not_called()
    startup.k8s_client.list_pods.assert_not_called()
    startup.workload_provider.delete_workload.assert_not_called()


@pytest.mark.asyncio
async def test_controller_exit_is_sufficient_without_termination_output(
    startup, mock_workload, create_sandbox_request
):
    summary = (
        "1/1 observed pods failed; primary reason=ContainerFailed; sample pod=sbx-0; "
        "sample detail=Pod sbx-0 container sandbox exited with code 137 (OOMKilled)"
    )
    mock_workload["status"] = {
        "phase": "Failed",
        "conditions": [
            {
                "type": "PodFailed",
                "status": "True",
                "reason": "ContainerFailed",
                "message": summary + ": private termination output",
            }
        ],
    }
    startup.workload_provider.get_status.side_effect = BatchSandboxProvider(
        startup.k8s_client
    ).get_status
    with pytest.raises(HTTPException) as error:
        await startup.create_sandbox(create_sandbox_request)
    assert cast(dict[str, str], error.value.detail)["message"].endswith(summary)
    startup.k8s_client.list_pods.assert_not_called()


@pytest.mark.asyncio
@pytest.mark.parametrize("state", ["Running", "Allocated", "Stopping", "Terminated"])
async def test_non_failure_states_skip_startup_diagnostics(startup, create_sandbox_request, state):
    startup.workload_provider.get_status.return_value.update(
        state=state, reason="", message="init warning", last_transition_at=None
    )
    if state in ("Running", "Allocated"):
        response = await startup.create_sandbox(create_sandbox_request)
        assert response.status.state == "Running"
        startup.workload_provider.delete_workload.assert_not_called()
    else:
        with pytest.raises(HTTPException) as error:
            await startup.create_sandbox(create_sandbox_request)
        assert error.value.status_code == 409
    startup.k8s_client.list_pods.assert_not_called()
    startup.k8s_client.get_core_v1_api.assert_not_called()


@pytest.mark.asyncio
async def test_partial_create_has_no_verified_uid(startup, create_sandbox_request):
    rejection = ApiException(status=422, reason="Unprocessable Entity")
    rejection.body = "rejected spec with private environment values"
    rejection.headers = {"Example": "private header"}
    startup.workload_provider.create_workload.side_effect = rejection
    with pytest.raises(HTTPException) as error:
        await startup.create_sandbox(create_sandbox_request)
    detail = cast(dict[str, str], error.value.detail)
    assert detail["code"] == SandboxErrorCodes.K8S_API_ERROR
    assert "422" in detail["message"] and "private" not in detail["message"]
    startup.workload_provider.delete_workload.assert_called_once()
    startup.k8s_client.list_pods.assert_not_called()


@pytest.mark.asyncio
async def test_expired_workload_has_no_new_pod_attribution(
    startup, create_sandbox_request, mock_workload
):
    mock_workload["spec"]["expireTime"] = "2020-01-01T00:00:00Z"
    startup.workload_provider.get_expiration.side_effect = BatchSandboxProvider(
        startup.k8s_client
    ).get_expiration
    with pytest.raises(HTTPException) as error:
        await startup.create_sandbox(create_sandbox_request)
    assert error.value.status_code == 500
    startup.k8s_client.list_pods.assert_not_called()
