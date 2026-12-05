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

import json
from types import SimpleNamespace
from typing import cast
from unittest.mock import call, MagicMock

import pytest
from fastapi import HTTPException
from kubernetes.client import V1ResourceRequirements

from opensandbox_server.services.constants import SANDBOX_ID_LABEL, SandboxErrorCodes
from opensandbox_server.services.k8s.k8s_diagnostics import K8sDiagnosticsMixin


class _DiagnosticsService(K8sDiagnosticsMixin):
    def __init__(self, pods, resolved_namespace: str | None = None):
        self.namespace = "sandbox-system"
        self.resolved_namespace = resolved_namespace or self.namespace
        self.k8s_client = MagicMock()
        self.k8s_client.list_pods.return_value = pods
        self.core_v1 = MagicMock()
        self.k8s_client.get_core_v1_api.return_value = self.core_v1

    def _resolve_namespace(self) -> str:
        return self.resolved_namespace


def _status(
    *,
    running=None,
    waiting=None,
    terminated=None,
    last_terminated=None,
):
    return SimpleNamespace(
        name="main",
        ready=True,
        restart_count=2,
        image="python:3.12",
        state=SimpleNamespace(
            running=running,
            waiting=waiting,
            terminated=terminated,
        ),
        last_state=SimpleNamespace(terminated=last_terminated),
    )


def _pod(
    container_statuses=None,
    init_container_statuses=None,
    conditions=None,
    namespace="sandbox-system",
):
    return SimpleNamespace(
        metadata=SimpleNamespace(
            name="pod-1",
            namespace=namespace,
            labels={SANDBOX_ID_LABEL: "sbx-1", "app": "opensandbox"},
        ),
        spec=SimpleNamespace(
            node_name="node-1",
            runtime_class_name="gvisor",
            containers=[
                SimpleNamespace(
                    name="main",
                    resources=V1ResourceRequirements(
                        requests={"cpu": "500m"},
                        limits={"memory": "512Mi"},
                    ),
                )
            ],
        ),
        status=SimpleNamespace(
            phase="Running",
            pod_ip="10.1.2.3",
            host_ip="192.168.1.10",
            start_time="2026-01-01T00:00:00Z",
            container_statuses=container_statuses or [],
            init_container_statuses=init_container_statuses or [],
            conditions=conditions or [],
        ),
    )


def test_find_pod_uses_label_selector_and_maps_errors() -> None:
    service = _DiagnosticsService([_pod()])

    pod = service._find_pod_for_sandbox("sbx-1")

    assert pod.metadata.name == "pod-1"
    service.k8s_client.list_pods.assert_called_once_with(
        namespace="sandbox-system",
        label_selector=f"{SANDBOX_ID_LABEL}=sbx-1",
    )

    service.k8s_client.list_pods.return_value = []
    with pytest.raises(HTTPException) as not_found:
        service._find_pod_for_sandbox("missing")
    assert not_found.value.status_code == 404

    service.k8s_client.list_pods.side_effect = RuntimeError("api down")
    with pytest.raises(HTTPException) as api_error:
        service._find_pod_for_sandbox("sbx-1")
    assert api_error.value.status_code == 500


def _pooled_service(
    pod_names: list[str], released: list[str] | None = None
) -> _DiagnosticsService:
    """A service whose sandbox has no labelled pod but a BatchSandbox pool allocation."""
    from opensandbox_server.services.k8s.batchsandbox_provider import BatchSandboxProvider

    annotations = {
        "sandbox.opensandbox.io/alloc-status": json.dumps(
            {"pods": pod_names, "poolRef": "pool-a"}
        ),
    }
    if released is not None:
        annotations["sandbox.opensandbox.io/alloc-release"] = json.dumps({"pods": released})
    service = _DiagnosticsService([])
    batch_provider = BatchSandboxProvider(service.k8s_client)
    service.workload_provider = MagicMock()
    service.workload_provider.get_workload.return_value = {
        "metadata": {"name": "sbx-1", "uid": "uid-sbx-1", "annotations": annotations},
        "spec": {"poolRef": "pool-a"},
    }
    service.workload_provider.get_allocated_pod_names.side_effect = (
        batch_provider.get_allocated_pod_names
    )
    if hasattr(batch_provider, "list_workload_pods"):
        service.workload_provider.list_workload_pods.side_effect = (
            batch_provider.list_workload_pods
        )
    return service


def test_find_pod_uses_custom_provider_allocated_pod_names() -> None:
    service = _DiagnosticsService([])
    service.workload_provider = MagicMock()
    service.workload_provider.get_workload.return_value = {
        "metadata": {"name": "sbx-1"},
        "status": {"podName": "sandboxset-pod-9"},
    }
    service.workload_provider.get_allocated_pod_names.side_effect = (
        lambda w: [w["status"]["podName"]]
    )
    pool_pod = _pod()
    service.k8s_client.read_pod.return_value = pool_pod

    assert service._find_pod_for_sandbox("sbx-1") is pool_pod
    service.k8s_client.read_pod.assert_called_once_with("sandbox-system", "sandboxset-pod-9")


def test_find_pod_falls_back_to_pool_allocation() -> None:
    service = _pooled_service(["pool-pod-7"])
    pool_pod = _pod()
    service.k8s_client.read_pod.return_value = pool_pod

    assert service._find_pod_for_sandbox("sbx-1") is pool_pod
    service.k8s_client.read_pod.assert_called_once_with("sandbox-system", "pool-pod-7")


def test_find_pod_skips_pods_released_back_to_the_pool() -> None:
    # A released pod may already serve another sandbox, so it must not be used.
    service = _pooled_service(["pool-pod-7", "pool-pod-8"], released=["pool-pod-7"])
    pool_pod = _pod()
    service.k8s_client.read_pod.return_value = pool_pod

    assert service._find_pod_for_sandbox("sbx-1") is pool_pod
    service.k8s_client.read_pod.assert_called_once_with("sandbox-system", "pool-pod-8")


def test_find_pod_returns_404_when_allocated_pod_is_gone() -> None:
    service = _pooled_service(["pool-pod-7"])
    service.k8s_client.read_pod.return_value = None

    with pytest.raises(HTTPException) as not_found:
        service._find_pod_for_sandbox("sbx-1")
    assert not_found.value.status_code == 404


def test_paused_pooled_sandbox_does_not_leak_recycled_pool_pod_logs_or_context() -> None:
    from opensandbox_server.services.constants import BATCHSANDBOX_NAME_LABEL
    from opensandbox_server.services.k8s.batchsandbox_provider import BatchSandboxProvider

    service = _DiagnosticsService([])
    service._resolve_namespace_for_lookup = lambda _sandbox_id: "sandbox-system"
    batch_provider = BatchSandboxProvider(service.k8s_client)
    service.workload_provider = batch_provider
    detached_workload = {
        "metadata": {
            "name": "sbx-1",
            "namespace": "sandbox-system",
            "uid": "uid-sbx-1",
            "creationTimestamp": "2026-01-01T00:00:00Z",
            "labels": {SANDBOX_ID_LABEL: "sbx-1"},
            "annotations": {
                "sandbox.opensandbox.io/alloc-status": json.dumps(
                    {"pods": ["pool-pod-7"], "poolRef": "pool-a", "generation": 1}
                ),
            },
        },
        "spec": {
            "replicas": 1,
            "pause": True,
            "template": {"spec": {"containers": [{"name": "sandbox", "image": "python:3.12"}]}},
        },
        "status": {"phase": "Paused"},
    }
    service.k8s_client.get_custom_object.return_value = detached_workload
    recycled_other_tenant_pod = _pod()
    recycled_other_tenant_pod.metadata.name = "pool-pod-7"
    recycled_other_tenant_pod.metadata.labels = {"sandbox.opensandbox.io/pool-name": "pool-a"}
    service.k8s_client.read_pod.return_value = recycled_other_tenant_pod
    service.core_v1.read_namespaced_pod_log.return_value = "other-tenant-secret-log"

    context = service.get_sandbox_diagnostic_context("sbx-1")
    assert "podName" not in context.backend_identifiers

    with pytest.raises(HTTPException) as not_found:
        service.get_sandbox_logs("sbx-1")
    assert not_found.value.status_code == 404
    service.k8s_client.read_pod.assert_not_called()
    assert service.k8s_client.list_pods.call_args_list == [
        call(namespace="sandbox-system", label_selector=f"{SANDBOX_ID_LABEL}=sbx-1"),
        call(namespace="sandbox-system", label_selector=f"{BATCHSANDBOX_NAME_LABEL}=sbx-1"),
    ]


def test_resumed_pooled_sandbox_reads_owned_dedicated_pod_instead_of_recycled_pool_pod() -> None:
    from opensandbox_server.services.constants import BATCHSANDBOX_NAME_LABEL
    from opensandbox_server.services.k8s.batchsandbox_provider import BatchSandboxProvider

    service = _DiagnosticsService([])
    batch_provider = BatchSandboxProvider(service.k8s_client)
    service.workload_provider = batch_provider
    resumed_workload = {
        "metadata": {
            "name": "sbx-1",
            "namespace": "sandbox-system",
            "uid": "uid-sbx-1",
            "creationTimestamp": "2026-01-01T00:00:00Z",
            "labels": {SANDBOX_ID_LABEL: "sbx-1"},
            "annotations": {
                "sandbox.opensandbox.io/alloc-status": json.dumps(
                    {"pods": ["pool-pod-7"], "poolRef": "pool-a", "generation": 1}
                ),
                "sandbox.opensandbox.io/endpoints": '["10.244.0.9"]',
            },
        },
        "spec": {
            "replicas": 1,
            "pause": False,
            "template": {
                "spec": {"containers": [{"name": "sandbox", "image": "registry/snap:v1"}]}
            },
        },
        "status": {"phase": "Succeed", "ready": 1, "allocated": 1},
    }
    service.k8s_client.get_custom_object.return_value = resumed_workload

    stale_foreign_pod = _pod()
    stale_foreign_pod.metadata.name = "sbx-1-0-old"
    stale_foreign_pod.metadata.labels = {BATCHSANDBOX_NAME_LABEL: "sbx-1"}
    stale_foreign_pod.metadata.owner_references = [
        SimpleNamespace(controller=True, uid="older-uid")
    ]

    resumed_pod = _pod()
    resumed_pod.metadata.name = "sbx-1-0"
    resumed_pod.metadata.labels = {BATCHSANDBOX_NAME_LABEL: "sbx-1"}
    resumed_pod.metadata.owner_references = [
        SimpleNamespace(controller=True, uid="uid-sbx-1")
    ]

    def _list_pods(*, namespace: str, label_selector: str = ""):
        assert namespace == "sandbox-system"
        if label_selector == f"{SANDBOX_ID_LABEL}=sbx-1":
            return []
        if label_selector == f"{BATCHSANDBOX_NAME_LABEL}=sbx-1":
            return [stale_foreign_pod, resumed_pod]
        return []

    service.k8s_client.list_pods.side_effect = _list_pods
    recycled_pool_pod = _pod()
    recycled_pool_pod.metadata.name = "pool-pod-7"
    service.k8s_client.read_pod.return_value = recycled_pool_pod
    service.core_v1.read_namespaced_pod_log.side_effect = (
        lambda **kwargs: "resumed sandbox log"
        if kwargs["name"] == "sbx-1-0"
        else "other-tenant-secret-log"
    )

    assert service.get_sandbox_logs("sbx-1", tail=20) == "resumed sandbox log"
    service.core_v1.list_namespaced_event.return_value = SimpleNamespace(items=[])
    assert service.get_sandbox_events("sbx-1") == "(no events)"
    service.k8s_client.read_pod.assert_not_called()
    service.core_v1.read_namespaced_pod_log.assert_called_once_with(
        name="sbx-1-0",
        namespace="sandbox-system",
        container="main",
        tail_lines=20,
        timestamps=True,
    )
    service.core_v1.list_namespaced_event.assert_called_once_with(
        namespace="sandbox-system",
        field_selector="involvedObject.name=sbx-1-0",
        limit=50,
    )


def test_find_pod_uses_resolved_tenant_namespace() -> None:
    service = _DiagnosticsService([_pod(namespace="tenant-a")], resolved_namespace="tenant-a")

    service._find_pod_for_sandbox("sbx-1")

    service.k8s_client.list_pods.assert_called_once_with(
        namespace="tenant-a",
        label_selector=f"{SANDBOX_ID_LABEL}=sbx-1",
    )


def test_get_sandbox_logs_passes_tail() -> None:
    service = _DiagnosticsService([_pod()])
    service.core_v1.read_namespaced_pod_log.return_value = "log line"

    assert service.get_sandbox_logs("sbx-1", tail=10) == "log line"

    # Single-container pod uses its only container ("main") as the default.
    service.core_v1.read_namespaced_pod_log.assert_called_once_with(
        name="pod-1",
        namespace="sandbox-system",
        container="main",
        tail_lines=10,
        timestamps=True,
    )


def test_get_sandbox_logs_uses_found_pod_namespace() -> None:
    service = _DiagnosticsService([_pod(namespace="tenant-a")], resolved_namespace="tenant-a")
    service.core_v1.read_namespaced_pod_log.return_value = "tenant log"

    assert service.get_sandbox_logs("sbx-1") == "tenant log"

    service.core_v1.read_namespaced_pod_log.assert_called_once_with(
        name="pod-1",
        namespace="tenant-a",
        container="main",
        tail_lines=100,
        timestamps=True,
    )


def test_get_sandbox_logs_returns_placeholder_for_empty_output() -> None:
    service = _DiagnosticsService([_pod()])
    service.core_v1.read_namespaced_pod_log.return_value = ""

    assert service.get_sandbox_logs("sbx-1") == "(no logs)"


def _multi_container_pod():
    """Pod modelled after a real OSB sandbox: init + user "sandbox" + egress sidecar."""
    return SimpleNamespace(
        metadata=SimpleNamespace(
            name="pod-1",
            namespace="sandbox-system",
            labels={SANDBOX_ID_LABEL: "sbx-1"},
        ),
        spec=SimpleNamespace(
            node_name="node-1",
            runtime_class_name=None,
            containers=[
                SimpleNamespace(name="sandbox", resources=None),
                SimpleNamespace(name="egress", resources=None),
            ],
            init_containers=[SimpleNamespace(name="execd-installer", resources=None)],
        ),
        status=SimpleNamespace(
            phase="Running",
            pod_ip="10.1.2.3",
            host_ip="192.168.1.10",
            start_time="2026-01-01T00:00:00Z",
            container_statuses=[],
            init_container_statuses=[],
            conditions=[],
        ),
    )


def test_get_sandbox_logs_defaults_to_sandbox_container_on_multi_container_pod() -> None:
    service = _DiagnosticsService([_multi_container_pod()])
    service.core_v1.read_namespaced_pod_log.return_value = "user log"

    assert service.get_sandbox_logs("sbx-1", tail=5) == "user log"

    service.core_v1.read_namespaced_pod_log.assert_called_once_with(
        name="pod-1",
        namespace="sandbox-system",
        container="sandbox",
        tail_lines=5,
        timestamps=True,
    )


def test_get_sandbox_logs_maps_kubernetes_400_to_400_response() -> None:
    from kubernetes.client.exceptions import ApiException

    service = _DiagnosticsService([_multi_container_pod()])
    api_exc = ApiException(status=400, reason="Bad Request")
    api_exc.body = (
        'a container name must be specified for pod sbx-1-0, '
        'choose one of: [sandbox egress]'
    )
    service.core_v1.read_namespaced_pod_log.side_effect = api_exc

    with pytest.raises(HTTPException) as exc:
        service.get_sandbox_logs("sbx-1")
    assert exc.value.status_code == 400
    assert "sandbox" in str(exc.value.detail["message"])


def test_get_sandbox_logs_maps_kubernetes_403_to_forbidden_response() -> None:
    from kubernetes.client.exceptions import ApiException

    service = _DiagnosticsService([_multi_container_pod()])
    api_exc = ApiException(status=403, reason="Forbidden")
    api_exc.body = "pods/log forbidden"
    service.core_v1.read_namespaced_pod_log.side_effect = api_exc

    with pytest.raises(HTTPException) as exc:
        service.get_sandbox_logs("sbx-1")
    assert exc.value.status_code == 403


@pytest.mark.parametrize("api_status", [None, 503])
def test_get_sandbox_logs_maps_undocumented_kubernetes_failures_to_500(
    api_status: int | None,
) -> None:
    from kubernetes.client.exceptions import ApiException

    service = _DiagnosticsService([_multi_container_pod()])
    api_exc = ApiException(status=api_status, reason="Kubernetes log API error")
    api_exc.body = "log API unavailable"
    service.core_v1.read_namespaced_pod_log.side_effect = api_exc

    with pytest.raises(HTTPException) as exc:
        service.get_sandbox_logs("sbx-1")

    assert exc.value.status_code == 500
    detail = cast(dict[str, str], exc.value.detail)
    assert detail["code"] == SandboxErrorCodes.K8S_API_ERROR
    assert "pod-1" in detail["message"]
    assert api_exc.body in detail["message"]


def test_get_sandbox_events_formats_events_and_empty_result() -> None:
    service = _DiagnosticsService([_pod()])
    service.core_v1.list_namespaced_event.return_value = SimpleNamespace(
        items=[
            SimpleNamespace(
                last_timestamp="2026-01-01T00:00:00Z",
                event_time=None,
                first_timestamp=None,
                type="Warning",
                reason="Failed",
                message="container failed",
            ),
            SimpleNamespace(
                last_timestamp=None,
                event_time="2026-01-01T00:00:01Z",
                first_timestamp=None,
                type="Normal",
                reason=None,
                message=None,
            ),
        ]
    )

    output = service.get_sandbox_events("sbx-1", limit=2)

    assert "[2026-01-01T00:00:00Z] Warning" in output
    assert "Failed" in output
    assert "container failed" in output
    assert "N/A" in output
    service.core_v1.list_namespaced_event.assert_called_once_with(
        namespace="sandbox-system",
        field_selector="involvedObject.name=pod-1",
        limit=2,
    )

    service.core_v1.list_namespaced_event.return_value = SimpleNamespace(items=[])
    assert service.get_sandbox_events("sbx-1") == "(no events)"


def test_get_sandbox_events_uses_found_pod_namespace() -> None:
    service = _DiagnosticsService([_pod(namespace="tenant-a")], resolved_namespace="tenant-a")
    service.core_v1.list_namespaced_event.return_value = SimpleNamespace(items=[])

    assert service.get_sandbox_events("sbx-1") == "(no events)"

    service.core_v1.list_namespaced_event.assert_called_once_with(
        namespace="tenant-a",
        field_selector="involvedObject.name=pod-1",
        limit=50,
    )


def test_get_sandbox_events_follows_continuation_until_limit() -> None:
    service = _DiagnosticsService([_pod()])

    def event(index: int) -> SimpleNamespace:
        return SimpleNamespace(
            last_timestamp=f"2026-01-01T00:00:{index:02d}Z",
            event_time=None,
            first_timestamp=None,
            type="Normal",
            reason="Started",
            message=f"event-{index}",
        )

    service.core_v1.list_namespaced_event.side_effect = [
        SimpleNamespace(
            items=[event(index) for index in range(50)],
            metadata=SimpleNamespace(_continue="next-page-token"),
        ),
        SimpleNamespace(
            items=[event(50)],
            metadata=SimpleNamespace(_continue=None),
        ),
    ]

    output = service.get_sandbox_events("sbx-1", limit=51)

    assert len(output.splitlines()) == 51
    assert "event-50" in output
    assert service.core_v1.list_namespaced_event.call_args_list == [
        call(
            namespace="sandbox-system",
            field_selector="involvedObject.name=pod-1",
            limit=51,
        ),
        call(
            namespace="sandbox-system",
            field_selector="involvedObject.name=pod-1",
            limit=51,
            _continue="next-page-token",
        ),
    ]


def test_stable_event_diagnostics_policy_is_owned_by_kubernetes_service() -> None:
    service = _DiagnosticsService([_pod()])
    events = [f"event {index}" for index in range(51)]
    service.get_sandbox_events = MagicMock(return_value="\n".join(events))

    result = service.get_sandbox_event_diagnostics("sbx-1", scope="ALL")

    assert result.scope == "all"
    assert result.content.splitlines() == events[:50]
    assert result.truncated is True
    assert result.warnings == (
        "The current backend only contributes runtime events to the all scope.",
    )
    service.get_sandbox_events.assert_called_once_with("sbx-1", limit=51)


def test_stable_log_diagnostics_policy_is_owned_by_kubernetes_service() -> None:
    service = _DiagnosticsService([_pod()])
    lines = [f"line {index}" for index in range(101)]
    service.get_sandbox_logs = MagicMock(return_value="\n".join(lines))

    result = service.get_sandbox_log_diagnostics("sbx-1", scope="ALL")

    assert result.scope == "all"
    assert result.content.splitlines() == lines[-100:]
    assert result.truncated is True
    assert result.warnings == (
        "The current backend only contributes sandbox container logs to the all scope.",
    )
    service.get_sandbox_logs.assert_called_once_with(
        "sbx-1",
        tail=101,
    )


@pytest.mark.parametrize(
    ("method_name", "scope", "kind", "supported"),
    [
        ("get_sandbox_log_diagnostics", "lifecycle", "logs", "container, all"),
        ("get_sandbox_event_diagnostics", "network", "events", "runtime, all"),
    ],
)
def test_stable_diagnostics_reject_unsupported_kubernetes_scopes(
    method_name: str,
    scope: str,
    kind: str,
    supported: str,
) -> None:
    service = _DiagnosticsService([_pod()])

    with pytest.raises(HTTPException) as exc:
        getattr(service, method_name)("sbx-1", scope)

    assert exc.value.status_code == 400
    assert exc.value.detail == {
        "code": "DIAGNOSTICS_SCOPE_UNSUPPORTED",
        "message": (
            f"Unsupported {kind} diagnostics scope {scope!r}. Supported scopes: {supported}."
        ),
    }
    service.k8s_client.list_pods.assert_not_called()


@pytest.mark.parametrize(
    ("api_status", "expected_status", "expected_code"),
    [
        (400, 400, SandboxErrorCodes.K8S_API_ERROR),
        (403, 403, SandboxErrorCodes.K8S_API_ERROR),
        (404, 404, SandboxErrorCodes.K8S_SANDBOX_NOT_FOUND),
        (503, 500, SandboxErrorCodes.K8S_API_ERROR),
    ],
)
def test_get_sandbox_events_maps_kubernetes_api_errors(
    api_status: int,
    expected_status: int,
    expected_code: str,
) -> None:
    from kubernetes.client.exceptions import ApiException

    service = _DiagnosticsService([_pod()])
    api_exc = ApiException(status=api_status, reason="Kubernetes event API error")
    api_exc.body = f"event API failed with status {api_status}"
    service.core_v1.list_namespaced_event.side_effect = api_exc

    with pytest.raises(HTTPException) as exc:
        service.get_sandbox_events("sbx-1")

    assert exc.value.status_code == expected_status
    detail = exc.value.detail
    assert isinstance(detail, dict)
    typed_detail = cast(dict[str, str], detail)
    assert typed_detail["code"] == expected_code
    assert "pod-1" in typed_detail["message"]
    assert api_exc.body in typed_detail["message"]
