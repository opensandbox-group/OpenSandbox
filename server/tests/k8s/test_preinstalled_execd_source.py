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

"""Dedicated preinstalled-execd source path; synthetic Pods are not VM proof."""

from copy import deepcopy
from unittest.mock import AsyncMock, MagicMock

import pytest
import yaml
from fastapi import HTTPException

from opensandbox_server.api.schema import CreateSandboxRequest, ImageSpec, PlatformSpec, ResourceLimits, Volume
from opensandbox_server.config import AppConfig, KubernetesRuntimeConfig, RuntimeConfig, SecureRuntimeConfig
from opensandbox_server.extensions import validate_extensions
from opensandbox_server.services.k8s.batchsandbox_provider import BatchSandboxProvider


MODE_KEY = "bootstrap.execd.mode"


def source_config(template=None):
    return AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="execd:test"),
        kubernetes=KubernetesRuntimeConfig(
            namespace="test-ns", workload_provider="batchsandbox", batchsandbox_template_file=template,
        ),
        secure_runtime=SecureRuntimeConfig(type="firecracker", k8s_runtime_class="source-fc"),
    )


def render(client, config=None, **overrides):
    kwargs = dict(
        sandbox_id="test-source", namespace="test-ns",
        image_spec=ImageSpec(uri="registry.example/vm-source@sha256:" + "a" * 64),
        entrypoint=["tail", "-f", "/dev/null"], env={"APP_MODE": "capture"},
        resource_limits={"cpu": "1", "memory": "1Gi"}, labels={}, expires_at=None,
        execd_image="execd:test", extensions={MODE_KEY: "preinstalled"},
    )
    kwargs.update(overrides)
    BatchSandboxProvider(client, config or source_config()).create_workload(**kwargs)
    return client.create_custom_object.call_args.kwargs["body"]


def test_preinstalled_source_keeps_bootstrap_but_has_no_installer_or_volume():
    client = MagicMock()
    body = render(client)
    spec = body["spec"]["template"]["spec"]
    assert len(spec["containers"]) == 1
    assert not spec.get("initContainers")
    assert not spec.get("volumes")
    assert spec["automountServiceAccountToken"] is False
    assert spec["runtimeClassName"] == "source-fc"
    main = spec["containers"][0]
    assert not main.get("volumeMounts")
    assert main["command"] == ["/opt/opensandbox/bootstrap.sh", "tail", "-f", "/dev/null"]
    assert {v["name"]: v["value"] for v in main["env"]}["EXECD"] == "/opt/opensandbox/execd"
    assert {v["name"]: v["value"] for v in main["env"]}["APP_MODE"] == "capture"


@pytest.mark.parametrize("extensions", [None, {}, {MODE_KEY: "init"}])
def test_default_source_still_installs_execd(extensions):
    body = render(MagicMock(), extensions=extensions)
    spec = body["spec"]["template"]["spec"]
    assert spec["initContainers"][0]["name"] == "execd-installer"
    assert spec["volumes"][0]["name"] == "opensandbox-bin"
    assert spec["containers"][0]["volumeMounts"][0]["name"] == "opensandbox-bin"


@pytest.mark.parametrize("mode", ["", "PREINSTALLED", "pre-installed", "true", " preinstalled "])
def test_unknown_bootstrap_mode_rejected(mode):
    with pytest.raises(HTTPException) as exc:
        validate_extensions({MODE_KEY: mode})
    assert exc.value.status_code == 400


@pytest.mark.parametrize("runtime_type", ["kata", "gvisor", "none"])
def test_preinstalled_source_rejects_non_firecracker_config(runtime_type):
    config = source_config()
    config.secure_runtime = None if runtime_type == "none" else SecureRuntimeConfig(
        type=runtime_type, k8s_runtime_class="other-runtime",
    )
    client = MagicMock()
    with pytest.raises(ValueError, match="preinstalled"):
        render(client, config)
    client.create_custom_object.assert_not_called()


@pytest.mark.parametrize("override", [
    {"extensions": {MODE_KEY: "preinstalled", "poolRef": "existing-pool"}},
    {"extensions": {MODE_KEY: "preinstalled", "bootstrap.execd.isolation": "enable"}},
    {"restore_from_snapshot": "existing-vm-snapshot"},
    {"credential_proxy_enabled": True},
    {"platform": PlatformSpec(os="windows", arch="amd64")},
    {"resource_limits": {"cpu": "1", "memory": "1Gi", "gpu": "1"}},
])
def test_preinstalled_source_rejects_incompatible_request(override):
    client = MagicMock()
    with pytest.raises(ValueError, match="preinstalled"):
        render(client, **override)
    client.create_custom_object.assert_not_called()


@pytest.mark.parametrize("pod_extra", [
    {"initContainers": [{"name": "config-init", "image": "busybox"}]},
    {"ephemeralContainers": [{"name": "debug", "image": "busybox"}]},
    {"volumes": [{"name": "extra", "emptyDir": {}}]},
    {"containers": [{"name": "sandbox", "volumeMounts": [{"name": "extra", "mountPath": "/data"}]}]},
    {"hostNetwork": True}, {"hostPID": True}, {"hostIPC": True},
    {"shareProcessNamespace": True},
])
def test_preinstalled_source_rejects_final_template_extras(tmp_path, pod_extra):
    path = tmp_path / "source-template.yaml"
    path.write_text(yaml.safe_dump({"spec": {"template": {"spec": pod_extra}}}), encoding="utf-8")
    client = MagicMock()
    with pytest.raises(ValueError, match="preinstalled"):
        render(client, source_config(str(path)))
    client.create_custom_object.assert_not_called()


@pytest.mark.asyncio
async def test_preinstalled_request_rejected_before_pvc_creation(k8s_service):
    request = CreateSandboxRequest(
        image=ImageSpec(uri="source:test"), entrypoint=["sleep", "infinity"],
        resourceLimits=ResourceLimits(root={"cpu": "1", "memory": "1Gi"}),
        extensions={MODE_KEY: "preinstalled"},
        volumes=[Volume.model_validate({
            "name": "data", "mountPath": "/data",
            "pvc": {"claimName": "business-pvc", "createIfNotExists": True},
        })],
    )
    k8s_service._ensure_pvc_volumes = MagicMock(return_value=[])
    k8s_service.workload_provider.create_workload.side_effect = ValueError("provider rejected")
    with pytest.raises(HTTPException) as exc:
        await k8s_service.create_sandbox(request)
    assert exc.value.status_code == 400
    k8s_service._ensure_pvc_volumes.assert_not_called()
    k8s_service.workload_provider.create_workload.assert_not_called()


def test_rendered_source_passes_existing_vm_topology_admission():
    from opensandbox_server.services.k8s.snapshot_source import inspect_snapshot_source
    from opensandbox_server.services.snapshot_models import SnapshotType
    from opensandbox_server.services.snapshot_runtime import SnapshotCreateSpec

    body = render(MagicMock())
    body["metadata"]["uid"] = "source-uid"
    pod = deepcopy(body["spec"]["template"])
    pod["metadata"].update(
        name="source-pod", namespace="test-ns", uid="pod-uid",
        ownerReferences=[{
            "apiVersion": "sandbox.opensandbox.io/v1alpha1", "kind": "BatchSandbox",
            "name": "test-source", "uid": "source-uid", "controller": True,
        }],
    )
    pod["spec"]["nodeName"] = "compatible-node"
    pod["status"] = {"phase": "Running", "conditions": [{"type": "Ready", "status": "True"}]}
    client = MagicMock()
    client.get_custom_object.return_value = body
    client.list_pods.return_value = [pod]
    name, spec = inspect_snapshot_source(
        client, "test-ns", "test-source", SnapshotCreateSpec(snapshot_type=SnapshotType.VM_SNAPSHOT),
        vm_runtime_class_name="source-fc", rootfs_runtime_class_name=None,
    )
    assert name == "test-source" and spec.runtime_class_name == "source-fc"


def test_preinstalled_source_waits_for_execd_ping_readiness():
    body = render(MagicMock(), env={"EXECD_ACCESS_TOKEN": "synthetic-test-token"})
    main = body["spec"]["template"]["spec"]["containers"][0]
    probe = main["readinessProbe"]
    assert probe["httpGet"]["path"] == "/ping"
    assert probe["httpGet"]["port"] == 44772
    assert probe["httpGet"]["httpHeaders"] == [{
        "name": "X-EXECD-ACCESS-TOKEN", "value": "synthetic-test-token",
    }]


@pytest.mark.asyncio
async def test_preinstalled_source_service_renders_dedicated_source(k8s_service, mock_workload):
    config = source_config()
    k8s_service.app_config = config
    k8s_service.namespace = "test-ns"
    k8s_service.workload_provider = BatchSandboxProvider(k8s_service.k8s_client, config)
    k8s_service._wait_for_sandbox_ready = AsyncMock(return_value=mock_workload)
    k8s_service.workload_provider.get_status = MagicMock(return_value={
        "state": "Running", "reason": "RUNNING", "message": "ready",
        "last_transition_at": None,
    })
    request = CreateSandboxRequest(
        image=ImageSpec(uri="source:local"), entrypoint=["tail", "-f", "/dev/null"],
        resourceLimits=ResourceLimits(root={"cpu": "1", "memory": "1Gi"}),
        extensions={MODE_KEY: "preinstalled"},
    )
    result = await k8s_service.create_sandbox(request)
    assert result.status.state == "Running"
    body = k8s_service.k8s_client.create_custom_object.call_args.kwargs["body"]
    assert not body["spec"]["template"]["spec"].get("initContainers")


@pytest.mark.asyncio
@pytest.mark.parametrize("backend", ["docker", "flux"])
async def test_other_backends_reject_preinstalled_before_any_runtime_call(backend):
    from opensandbox_server.services.docker.docker_service import DockerSandboxService
    from opensandbox_server.services.flux.flux_service import FluxSandboxService

    cls = DockerSandboxService if backend == "docker" else FluxSandboxService
    service = object.__new__(cls)
    service.app_config = source_config()
    service.app_config.runtime.type = backend
    request = CreateSandboxRequest(
        image=ImageSpec(uri="source:local"), entrypoint=["sleep", "infinity"],
        resourceLimits=ResourceLimits(root={"cpu": "1", "memory": "1Gi"}),
        extensions={MODE_KEY: "preinstalled"},
    )
    with pytest.raises(HTTPException) as exc:
        await service.create_sandbox(request)
    assert exc.value.status_code == 400
    assert "preinstalled" in exc.value.detail["message"]


@pytest.mark.parametrize("field", ["privileged", "shareProcessNamespace"])
def test_final_vm_restore_template_rejects_privilege_and_shared_process_namespace(field):
    body = {"spec": {"replicas": 1}}
    pod = {"containers": [{"name": "sandbox"}]}
    if field == "privileged":
        pod["containers"][0]["securityContext"] = {"privileged": True}
    else:
        pod[field] = True
    with pytest.raises(ValueError):
        BatchSandboxProvider._validate_vm_restore_template(body, pod)
