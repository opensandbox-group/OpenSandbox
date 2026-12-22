# Copyright 2026 The OpenSandbox Authors
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at http://www.apache.org/licenses/LICENSE-2.0

import base64
import json
from datetime import datetime, timedelta, timezone
from types import SimpleNamespace

import pytest
from fastapi import HTTPException
from kubernetes.client import ApiException

from opensandbox_server.api.schema import CreateSandboxRequest, RenewSandboxExpirationRequest
from opensandbox_server.config import ExecdConfig, IngressConfig
from opensandbox_server.services.constants import SANDBOX_SECURE_ACCESS_TOKEN_METADATA_KEY
from opensandbox_server.services.k8s import kubernetes_service


@pytest.fixture
def service(monkeypatch, mock_k8s_client, k8s_app_config):
    monkeypatch.setattr(kubernetes_service, "K8sClient", lambda config: mock_k8s_client)
    k8s_app_config.kubernetes.workload_provider = "openkruise-agents"
    k8s_app_config.kubernetes.image_pull_policy = "Always"
    k8s_app_config.kubernetes.sandbox_create_timeout_seconds = 2
    return kubernetes_service.KubernetesSandboxService(k8s_app_config)


@pytest.fixture
def provider(service):
    return service.workload_provider


@pytest.fixture
def execd_auth(tmp_path, k8s_app_config):
    key_file = tmp_path / "keys.json"
    key = base64.b64encode(b"test-key-for-openkruise-execd-000").decode()
    key_file.write_text(json.dumps({"active": "test", "keys": {"test": key}}))
    k8s_app_config.execd = ExecdConfig(auth_signing_key_file=str(key_file))


@pytest.fixture
def ready_pod():
    return SimpleNamespace(
        metadata=SimpleNamespace(
            uid="pod-1",
            deletion_timestamp=None,
            owner_references=[SimpleNamespace(controller=True, uid="sandbox-uid")],
        ),
        status=SimpleNamespace(
            pod_ip="10.0.0.2",
            conditions=[SimpleNamespace(type="Ready", status="True")],
        ),
    )


@pytest.fixture
def ready_sandbox(mock_k8s_client, ready_pod, k8s_app_config):
    mock_k8s_client.read_pod.return_value = ready_pod
    return {
        "apiVersion": "agents.kruise.io/v1alpha1",
        "kind": "Sandbox",
        "metadata": {
            "name": "sandbox-id",
            "namespace": k8s_app_config.kubernetes.namespace,
            "resourceVersion": "19",
            "creationTimestamp": "2026-01-01T00:00:00Z",
            "generation": 1,
            "uid": "sandbox-uid",
            "labels": {"opensandbox.io/id": "sandbox-id"},
            "annotations": {},
        },
        "spec": {
            "template": {
                "spec": {"containers": [{"command": ["/opt/opensandbox/bootstrap.sh", "run"]}]}
            }
        },
        "status": {
            "phase": "Running",
            "observedGeneration": 1,
            "conditions": [{"type": "Ready", "status": "True"}],
            "podInfo": {"podUID": "pod-1", "podIP": "10.0.0.2"},
        },
    }


@pytest.mark.asyncio
@pytest.mark.usefixtures("execd_auth")
async def test_create_sandbox_from_image(
    service, mock_k8s_client, create_sandbox_request, ready_sandbox
):
    def create(group, version, namespace, plural, body):
        stored = {
            **body,
            "metadata": {**ready_sandbox["metadata"], **body["metadata"]},
            "status": ready_sandbox["status"],
        }
        mock_k8s_client.get_custom_object.return_value = stored
        return stored

    mock_k8s_client.create_custom_object.side_effect = create
    response = await service.create_sandbox(create_sandbox_request)
    sandbox = service.get_sandbox(response.id)
    assert sandbox.id == response.id
    assert sandbox.expires_at == response.expires_at
    manifest = service.k8s_client.create_custom_object.call_args.args[-1]
    assert manifest["spec"]["runtimes"] == [{"name": "agent-runtime"}]
    pod = manifest["spec"]["template"]["spec"]
    assert [c["image"] for c in pod["initContainers"]] == [service.execd_image]
    assert pod["volumes"] == [{"name": "opensandbox-bin", "emptyDir": {}}]
    main = pod["containers"][0]
    assert main["imagePullPolicy"] == "Always"
    assert main["volumeMounts"] == pod["initContainers"][0]["volumeMounts"]
    assert pod["restartPolicy"] == "Never"
    assert main["command"] == ["/opt/opensandbox/bootstrap.sh", *create_sandbox_request.entrypoint]
    assert "args" not in main
    subscription = service.k8s_client.subscribe_custom_objects.call_args.kwargs
    assert subscription["names"] == [response.id]
    assert subscription["plural"] == "sandboxes"
    env = {item["name"]: item["value"] for item in main["env"]}
    assert env["EXECD_ACCESS_TOKEN"].startswith("sha256:test:")
    assert env["EXECD_INIT_AUTH"] == "1"
    assert env["OPENSANDBOX_ID"] == manifest["metadata"]["name"] == response.id
    assert env["ENV"] == "test"
    assert main["readinessProbe"]["httpGet"] == {"path": "/ready", "port": 44772}
    assert manifest["apiVersion"] == "agents.kruise.io/v1alpha1"
    assert manifest["kind"] == "Sandbox"
    assert response.entrypoint == create_sandbox_request.entrypoint


def test_controller_labels_stay_on_the_sandbox(service, mock_k8s_client, ready_sandbox):
    labels = ready_sandbox["metadata"]["labels"]
    labels.update({"agents.kruise.io/sandbox-id": "kruise-id", "team": "dev"})
    mock_k8s_client.get_custom_object.return_value = ready_sandbox
    mock_k8s_client.list_custom_objects.return_value = [ready_sandbox]
    mock_k8s_client.patch_custom_object.return_value = ready_sandbox

    sandbox = service.get_sandbox("sandbox-id")
    assert sandbox.metadata == {"team": "dev"}
    assert service.list_sandbox_objects()[0].metadata == sandbox.metadata
    patched = service.patch_sandbox_metadata("sandbox-id", sandbox.metadata)
    assert patched.metadata == sandbox.metadata
    assert patched.entrypoint == sandbox.entrypoint
    sent = mock_k8s_client.patch_custom_object.call_args.kwargs["body"]["metadata"]["labels"]
    assert sent["team"] == "dev"
    assert "agents.kruise.io/sandbox-id" not in sent
    assert ready_sandbox["metadata"]["labels"]["agents.kruise.io/sandbox-id"] == "kruise-id"
    mock_k8s_client.read_pod.assert_not_called()


@pytest.mark.parametrize("value", ["other", None])
def test_rejects_controller_label_changes(service, mock_k8s_client, ready_sandbox, value):
    mock_k8s_client.get_custom_object.return_value = ready_sandbox
    with pytest.raises(HTTPException) as error:
        service.patch_sandbox_metadata("sandbox-id", {"agents.kruise.io/sandbox-id": value})
    assert error.value.status_code == 400
    mock_k8s_client.patch_custom_object.assert_not_called()


def test_renew_and_delete(provider, ready_sandbox):
    client = provider.k8s_client
    client.get_custom_object.return_value = ready_sandbox
    expires = datetime(2030, 1, 1, microsecond=123456, tzinfo=timezone.utc)
    provider.update_expiration("sandbox-id", "test", expires)
    client.patch_custom_object.assert_called_once_with(
        group="agents.kruise.io",
        version="v1alpha1",
        namespace="test",
        plural="sandboxes",
        name="sandbox-id",
        body={"spec": {"shutdownTime": expires.isoformat()}},
    )
    ready_sandbox["spec"]["shutdownTime"] = "2030-01-01T00:00:00.123456Z"
    assert provider.get_expiration(ready_sandbox) == expires
    provider.delete_workload("sandbox-id", "test")
    client.delete_custom_object.assert_called_once_with(
        "agents.kruise.io", "v1alpha1", "test", "sandboxes", "sandbox-id"
    )


@pytest.mark.parametrize("concurrent_renewal", [False, True])
def test_renew_on_access(service, mock_k8s_client, ready_sandbox, concurrent_renewal):
    now = datetime.now(timezone.utc)
    candidate = now + timedelta(minutes=5)
    manual = now + timedelta(minutes=10)
    ready_sandbox["spec"]["shutdownTime"] = (now + timedelta(minutes=1)).isoformat()
    mock_k8s_client.get_custom_object.return_value = ready_sandbox
    if concurrent_renewal:
        latest = {
            **ready_sandbox,
            "metadata": {**ready_sandbox["metadata"], "resourceVersion": "20"},
            "spec": {**ready_sandbox["spec"], "shutdownTime": manual.isoformat()},
        }
        mock_k8s_client.get_custom_object.side_effect = [ready_sandbox, latest]
        mock_k8s_client.patch_custom_object.side_effect = ApiException(status=409)

    result = service.renew_expiration(
        "sandbox-id", RenewSandboxExpirationRequest(expires_at=candidate), extend_only=True
    )

    assert result.expires_at == (manual if concurrent_renewal else candidate)
    mock_k8s_client.patch_custom_object.assert_called_once()
    assert mock_k8s_client.patch_custom_object.call_args.kwargs["body"] == {
        "metadata": {"resourceVersion": "19"},
        "spec": {"shutdownTime": candidate.isoformat()},
    }


def test_does_not_delete_native_sandbox_without_id(provider, ready_sandbox):
    ready_sandbox["metadata"]["labels"] = {}
    provider.k8s_client.get_custom_object.return_value = ready_sandbox
    with pytest.raises(HTTPException) as error:
        provider.delete_workload("sandbox-id", "test")
    assert error.value.status_code == 404
    provider.k8s_client.delete_custom_object.assert_not_called()


def test_resolve_current_pod(provider, ready_sandbox, ready_pod):
    endpoint = provider.get_endpoint_info(ready_sandbox, 8080, "sandbox-id")
    assert endpoint.endpoint == "10.0.0.2:8080"
    provider.k8s_client.read_pod.assert_called_once_with(
        ready_sandbox["metadata"]["namespace"], ready_sandbox["metadata"]["name"]
    )

    ready_pod.metadata.uid = "pod-2"
    assert provider.get_endpoint_info(ready_sandbox, 8080, "sandbox-id") is None
    ready_sandbox["status"]["podInfo"] = {"podUID": "pod-2", "podIP": "10.0.0.3"}
    assert provider.get_endpoint_info(ready_sandbox, 8080, "sandbox-id") is None
    ready_pod.status.pod_ip = "10.0.0.3"
    endpoint = provider.get_endpoint_info(ready_sandbox, 8080, "sandbox-id")
    assert endpoint.endpoint == "10.0.0.3:8080"


def test_renewal_keeps_ready_pod_routable(provider, ready_sandbox):
    deadline = datetime.now(timezone.utc) + timedelta(minutes=5)
    ready_sandbox["spec"]["shutdownTime"] = deadline.isoformat()
    ready_sandbox["metadata"]["generation"] = 2
    assert provider.get_status(ready_sandbox)["state"] == "Running"
    endpoint = provider.get_internal_endpoint(ready_sandbox, 8080, "sandbox-id")
    assert endpoint.endpoint == "10.0.0.2:8080"


@pytest.mark.parametrize(
    "deleting, state, reason",
    [
        (False, "Terminated", "SANDBOX_EXPIRED"),
        (True, "Stopping", "DELETING"),
    ],
)
def test_shutdown_status_uses_transition_time(provider, ready_sandbox, deleting, state, reason):
    expired_at = "2026-01-01T01:00:00Z"
    deleted_at = "2026-01-01T01:00:01Z"
    ready_sandbox["spec"]["shutdownTime"] = expired_at
    if deleting:
        ready_sandbox["metadata"]["deletionTimestamp"] = deleted_at
    status = provider.get_status(ready_sandbox)
    assert status["state"] == state
    assert status["reason"] == reason
    assert status["last_transition_at"] == (deleted_at if deleting else expired_at)
    assert provider.get_endpoint_info(ready_sandbox, 8080, "sandbox-id") is None


def test_secure_endpoint_uses_gateway(service, provider, ready_sandbox):
    provider.ingress_config = IngressConfig.model_validate(
        {"mode": "gateway", "gateway": {"address": "gateway.test", "route": {"mode": "uri"}}}
    )
    ready_sandbox["metadata"]["annotations"][SANDBOX_SECURE_ACCESS_TOKEN_METADATA_KEY] = "token"
    assert (
        provider.get_endpoint_info(ready_sandbox, 8080, "sandbox-id").endpoint
        == "gateway.test/sandbox-id/8080"
    )
    provider.k8s_client.read_pod.assert_not_called()
    provider.k8s_client.get_custom_object.return_value = ready_sandbox
    endpoint = service.get_endpoint("sandbox-id", 8080, resolve_internal=True)
    assert endpoint.endpoint == "10.0.0.2:8080"
    assert endpoint.headers["OpenSandbox-Secure-Access"] == "token"


def test_pool_ref_is_rejected_by_default(provider):
    request = CreateSandboxRequest.model_validate({"extensions": {"poolRef": "warm"}})
    with pytest.raises(HTTPException) as error:
        provider.validate_create_request(request, "test")
    assert error.value.status_code == 400
    provider.k8s_client.create_custom_object.assert_not_called()


@pytest.mark.parametrize(
    "reason, message, expected",
    [
        ("StartContainerFailed", "container config error", "Failed"),
        ("Unschedulable", "insufficient memory", "Pending"),
        ("PodCreateFailed", "admission webhook unavailable", "Pending"),
    ],
)
def test_reports_ready_condition(provider, ready_sandbox, reason, message, expected):
    ready_sandbox["spec"]["template"]["spec"]["nodeSelector"] = {"kubernetes.io/arch": "arm64"}
    transition = "2026-01-01T00:00:01Z"
    ready_sandbox["status"]["conditions"] = [
        {
            "type": "Ready",
            "status": "False",
            "reason": reason,
            "message": message,
            "lastTransitionTime": transition,
        }
    ]
    assert provider.get_status(ready_sandbox) == {
        "state": expected,
        "reason": reason,
        "message": message,
        "last_transition_at": transition,
    }


@pytest.mark.asyncio
@pytest.mark.parametrize("reported_by", ["sandbox", "pod"])
async def test_platform_mismatch_fails_fast(
    service, ready_sandbox, ready_pod, reported_by, monkeypatch
):
    monkeypatch.setattr(kubernetes_service, "_UNSCHEDULABLE_PROBE_INTERVAL_SECONDS", 0)
    ready_sandbox["spec"]["template"]["spec"]["nodeSelector"] = {"kubernetes.io/arch": "arm64"}
    message = "0/3 nodes are available: 3 node(s) didn't match Pod's node affinity/selector."
    condition = {"status": "False", "reason": "Unschedulable", "message": message}
    ready_sandbox["status"] = {"phase": "Pending"}
    if reported_by == "sandbox":
        ready_sandbox["status"]["conditions"] = [{"type": "Ready", **condition}]
    else:
        ready_pod.status.conditions = [SimpleNamespace(type="PodScheduled", **condition)]
    service.k8s_client.get_custom_object.return_value = ready_sandbox
    with pytest.raises(HTTPException) as error:
        await service._wait_for_sandbox_ready("sandbox-id", timeout_seconds=1)
    assert error.value.status_code == 400
    assert message in error.value.detail["message"]
    if reported_by == "sandbox":
        service.k8s_client.read_pod.assert_not_called()


@pytest.mark.asyncio
async def test_quota_rejection_does_not_wait_for_timeout(service, ready_sandbox):
    ready_sandbox["status"] = {
        "phase": "Pending",
        "conditions": [
            {
                "type": "Ready",
                "status": "False",
                "reason": "PodCreateFailed",
                "message": "exceeded quota: cpu",
            }
        ],
    }
    service.k8s_client.get_custom_object.return_value = ready_sandbox
    with pytest.raises(HTTPException) as error:
        await service._wait_for_sandbox_ready("sandbox-id", timeout_seconds=1)
    assert error.value.status_code == 403
    assert "exceeded quota" in error.value.detail["message"]
    service.k8s_client.get_custom_object.assert_called_once()


@pytest.mark.parametrize("phase, expected", [("Succeeded", "Terminated"), ("Failed", "Failed")])
def test_process_exit_takes_precedence_over_readiness(provider, ready_sandbox, phase, expected):
    ready_sandbox["status"]["phase"] = phase
    ready_sandbox["status"]["conditions"][0]["lastTransitionTime"] = "2026-01-01T00:00:05Z"
    status = provider.get_status(ready_sandbox)
    assert status["state"] == expected
    assert status["last_transition_at"] is None
    assert provider.get_endpoint_info(ready_sandbox, 8080, "sandbox-id") is None
