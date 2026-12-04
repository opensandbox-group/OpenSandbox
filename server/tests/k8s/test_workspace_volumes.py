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

from types import SimpleNamespace
from unittest.mock import AsyncMock
from uuid import uuid4

import pytest
from fastapi import FastAPI, HTTPException
from fastapi.testclient import TestClient
from kubernetes.client import (
    ApiException,
    V1ObjectMeta,
    V1PersistentVolumeClaim,
    V1PersistentVolumeClaimSpec,
    V1PersistentVolumeClaimStatus,
)

from opensandbox_server.api import volumes
from opensandbox_server.api.schema import Volume
from opensandbox_server.services.k8s.batchsandbox_provider import BatchSandboxProvider
from opensandbox_server.services.k8s.volume_helper import batch_claim_names
from opensandbox_server.services.constants import (
    SANDBOX_ID_LABEL,
    SANDBOX_MANAGED_VOLUMES_LABEL,
    SANDBOX_TENANT_LABEL,
)
from opensandbox_server.tenants.context import get_current_tenant, set_current_tenant
from opensandbox_server.tenants.models import TenantEntry


@pytest.fixture
def api(k8s_service, monkeypatch):
    monkeypatch.setattr(volumes.lifecycle, "sandbox_service", k8s_service)
    app = FastAPI()
    app.include_router(volumes.router, prefix="/v1")
    return TestClient(app)


@pytest.fixture(autouse=True)
def tenant():
    previous = get_current_tenant()
    set_current_tenant(TenantEntry("alice", "shared"))
    yield
    set_current_tenant(previous)


def claim(name="work", owner="alice"):
    return V1PersistentVolumeClaim(
        metadata=V1ObjectMeta(
            name=name,
            uid=str(uuid4()),
            resource_version="8",
            labels={
                SANDBOX_MANAGED_VOLUMES_LABEL: "workspace",
                SANDBOX_TENANT_LABEL: owner,
                "task": "build",
            },
        ),
        spec=V1PersistentVolumeClaimSpec(volume_name=None),
        status=V1PersistentVolumeClaimStatus(phase="Pending"),
    )


def test_create_list_and_filter(api, k8s_service):
    client = k8s_service.k8s_client
    client.create_pvc.return_value = claim()
    response = api.post(
        "/v1/volumes",
        json={
            "claimName": "work",
            "storage": "4Gi",
            "storageClass": "",
            "accessModes": ["ReadWriteMany"],
            "labels": {"task": "build"},
        },
    )
    assert response.status_code == 201
    assert response.json()["volumeName"] is None
    namespace, pvc = client.create_pvc.call_args.args
    assert namespace == "shared"
    assert pvc.metadata.labels == client.create_pvc.return_value.metadata.labels
    assert pvc.spec == {
        "accessModes": ["ReadWriteMany"],
        "resources": {"requests": {"storage": "4Gi"}},
        "storageClassName": "",
    }
    client.list_pvcs.return_value = [claim("z"), claim("a")]
    for params in ({}, {"labels": "task=build"}):
        data = api.get("/v1/volumes", params={**params, "page": 2, "pageSize": 1}).json()
        assert [v["claimName"] for v in data["items"]] == ["z"]
        assert data["items"][0]["labels"] == {"task": "build"}
        assert data["pagination"]["totalItems"] == 2
        assert client.list_pvcs.call_args.args == (
            "shared",
            "opensandbox.io/volume-managed-by=workspace,opensandbox.io/tenant=alice"
            + (",task=build" if params else ""),
        )
    assert (
        api.post(
            "/v1/volumes", json={"claimName": "work", "labels": {SANDBOX_TENANT_LABEL: "bob"}}
        ).status_code
        == 400
    )
    assert api.get("/v1/volumes", params={"labels": "broken"}).status_code == 400


@pytest.mark.parametrize(
    ("group", "template"),
    [("sandbox.opensandbox.io", "template"), ("agents.x-k8s.io", "podTemplate")],
)
def test_workload_without_pod_remains_in_use(api, k8s_service, group, template):
    pvc = claim()
    k8s_service.k8s_client.get_pvc.return_value = pvc
    workloads = [
        {
            "metadata": {"labels": {SANDBOX_ID_LABEL: name, SANDBOX_TENANT_LABEL: owner}},
            "spec": {
                template: {"spec": {"volumes": [{"persistentVolumeClaim": {"claimName": "work"}}]}}
            },
        }
        for name, owner in [("paused", "alice"), ("other", "bob")]
    ]

    def list_workloads(api_group, version, namespace, plural, *, fresh):
        assert namespace == "shared" and fresh
        return workloads if api_group == group and plural != "pools" else []

    k8s_service.k8s_client.list_custom_objects.side_effect = list_workloads
    assert api.get("/v1/volumes/work").json()["sandboxIds"] == ["paused"]
    assert api.delete("/v1/volumes/work").status_code == 409
    k8s_service.k8s_client.delete_pvc.assert_not_called()


def test_shard_claims_without_pods(api, k8s_service):
    client = k8s_service.k8s_client
    client.get_pvc.side_effect = lambda namespace, name: claim(name)
    client.list_pods.return_value = []
    volume = {"name": "data", "persistentVolumeClaim": {"claimName": "base"}}
    patch_volume = {"name": "data", "persistentVolumeClaim": {"claimName": "work"}}
    spec = {
        "replicas": 1,
        "template": {"spec": {"volumes": [volume]}},
        "shardPatches": [{"spec": {"volumes": [patch_volume]}}],
    }
    workload = {
        "metadata": {"labels": {SANDBOX_ID_LABEL: "paused", SANDBOX_TENANT_LABEL: "alice"}},
        "spec": spec,
    }
    client.list_custom_objects.side_effect = (
        lambda g, v, ns, plural, **kw: [workload] if plural == "batchsandboxes" else []
    )
    assert api.get("/v1/volumes/work").json()["sandboxIds"] == ["paused"]
    assert api.delete("/v1/volumes/work").status_code == 409
    assert api.get("/v1/volumes/base").json()["sandboxIds"] == []
    spec["replicas"] = 2
    assert api.get("/v1/volumes/base").json()["sandboxIds"] == ["paused"]
    client.delete_pvc.assert_not_called()
    spec["shardPatches"].clear()
    client.get_pvc.side_effect = [claim(), None]
    assert api.delete("/v1/volumes/work").status_code == 204


@pytest.mark.parametrize(
    ("patch_volumes", "expected"),
    [
        ([{"name": "data", "persistentVolumeClaim": {"readOnly": True}}], {"base"}),
        ([{"name": "data", "$patch": "delete"}], set()),
        ([{"persistentVolumeClaim": {"claimName": "work"}}], {"base", "work"}),
        ([{"name": "data", "$retainKeys": ["name", "emptyDir"], "emptyDir": {}}], set()),
        (
            [
                {"$patch": "replace"},
                {"name": "new", "persistentVolumeClaim": {"claimName": "work"}},
            ],
            {"work"},
        ),
    ],
)
def test_shard_volume_merge(patch_volumes, expected):
    base = {"name": "data", "persistentVolumeClaim": {"claimName": "base"}}
    assert (
        batch_claim_names(
            {
                "template": {"spec": {"volumes": [base]}},
                "shardPatches": [{"spec": {"volumes": patch_volumes}}],
            }
        )
        == expected
    )


@pytest.mark.parametrize("clone", [False, True], ids=["mounted", "clone-source"])
def test_zero_pod_pool_reserves_name_and_blocks_release_until_reference_removed(
    api, k8s_service, clone
):
    client = k8s_service.k8s_client
    volumes = [{"name": "data", "persistentVolumeClaim": {"claimName": "work"}}]
    if clone:
        spec = {"dataSource": {"kind": "PersistentVolumeClaim", "name": "work"}}
        volumes = [{"name": "data", "ephemeral": {"volumeClaimTemplate": {"spec": spec}}}]
    pool = {"spec": {"template": {"spec": {"volumes": volumes}}}}

    def list_resources(group, version, namespace, plural, *, fresh):
        assert namespace == "shared" and fresh
        return [{}, pool] if plural == "pools" else []

    client.list_custom_objects.side_effect = list_resources
    assert api.post("/v1/volumes", json={"claimName": "work"}).status_code == 409
    client.create_pvc.assert_not_called()
    client.get_pvc.return_value = claim()
    assert api.get("/v1/volumes/work").json()["sandboxIds"] == []
    assert api.delete("/v1/volumes/work").status_code == 409
    client.delete_pvc.assert_not_called()
    volumes.clear()
    client.get_pvc.side_effect = [claim(), None]
    assert api.delete("/v1/volumes/work").status_code == 204


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "owner,changed,expected_error",
    [("bob", False, 404), ("alice", True, 409), ("alice", False, None)],
)
async def test_template_workspace_mount(
    k8s_service, create_sandbox_request, tmp_path, monkeypatch, owner, changed, expected_error
):
    client = k8s_service.k8s_client
    pvc = claim(owner=owner)
    client.get_pvc.return_value = pvc
    client.patch_pvc.return_value = pvc
    if changed:
        client.patch_pvc.side_effect = ApiException(status=409)
    template = tmp_path / "batch.yaml"
    template.write_text("""
spec:
  template:
    spec:
      volumes:
        - name: data
          persistentVolumeClaim: {claimName: work}
      containers:
        - name: sandbox
          volumeMounts: [{name: data, mountPath: /data}]
""")
    k8s_service.app_config.kubernetes.batchsandbox_template_file = str(template)
    provider = BatchSandboxProvider(client, k8s_service.app_config)
    k8s_service.workload_provider = provider
    client.create_custom_object.side_effect = lambda **kw: {
        "metadata": {"name": kw["body"]["metadata"]["name"], "uid": "cr-uid"}
    }
    monkeypatch.setattr(
        k8s_service,
        "_wait_for_sandbox_ready",
        AsyncMock(return_value={"status": {"phase": "Running"}}),
    )

    if expected_error is None:
        response = await k8s_service.create_sandbox(create_sandbox_request)
        assert response.status.state == "Running"
    else:
        with pytest.raises(HTTPException) as error:
            await k8s_service.create_sandbox(create_sandbox_request)
        assert error.value.status_code == expected_error
    client.get_pvc.assert_called_once_with("shared", "work")
    if owner != "alice":
        client.create_custom_object.assert_not_called()
        client.patch_pvc.assert_not_called()
    else:
        client.create_custom_object.assert_called_once()
        namespace, name, patch = client.patch_pvc.call_args.args
        assert (namespace, name, patch["metadata"]["uid"]) == ("shared", "work", pvc.metadata.uid)
        if changed:
            client.delete_custom_object.assert_called_once()


def test_pod_without_sandbox_id_still_blocks_release(api, k8s_service):
    client = k8s_service.k8s_client
    client.get_pvc.return_value = claim()
    volume = SimpleNamespace(persistent_volume_claim=SimpleNamespace(claim_name="work"))
    client.list_pods.return_value = [
        SimpleNamespace(spec=SimpleNamespace(volumes=[volume]), metadata=V1ObjectMeta())
    ]
    assert api.get("/v1/volumes/work").json()["sandboxIds"] == []
    assert api.delete("/v1/volumes/work").status_code == 409
    client.delete_pvc.assert_not_called()


@pytest.mark.parametrize("foreign", [True, False])
def test_existing_pvc_is_not_adopted(api, k8s_service, foreign):
    pvc = claim(owner="bob")
    if not foreign:
        pvc.metadata.labels = {}
    k8s_service.k8s_client.get_pvc.return_value = pvc
    assert api.get("/v1/volumes/work").status_code == 404
    assert api.delete("/v1/volumes/work").status_code == 404
    k8s_service.k8s_client.delete_pvc.assert_not_called()
    volume = Volume(
        name="data", pvc={"claimName": "work", "createIfNotExists": False}, mountPath="/data"
    )
    if foreign:
        with pytest.raises(HTTPException) as exc:
            k8s_service._ensure_pvc_volumes([volume], "sandbox")
        assert exc.value.status_code == 404
    else:
        assert k8s_service._ensure_pvc_volumes([volume], "sandbox") == ([], {})


def test_release_preconditions_pending_and_retry(api, k8s_service):
    client = k8s_service.k8s_client
    pvc = claim()
    client.get_pvc.return_value = pvc
    assert api.delete("/v1/volumes/work", params={"uid": str(uuid4())}).status_code == 409
    client.delete_pvc.assert_not_called()
    assert api.delete("/v1/volumes/work", params={"uid": pvc.metadata.uid}).status_code == 202
    client.delete_pvc.assert_called_once_with(
        "shared", "work", uid=pvc.metadata.uid, resource_version="8"
    )
    pvc.metadata.deletion_timestamp = "2026-01-01T00:00:00Z"
    assert api.delete("/v1/volumes/work").status_code == 202
    client.get_pvc.return_value = None
    assert api.delete("/v1/volumes/work").status_code == 204
    client.delete_pvc.assert_called_once()


def test_release_fails_closed_if_reference_lookup_fails(api, k8s_service):
    k8s_service.k8s_client.get_pvc.return_value = claim()
    k8s_service.k8s_client.list_custom_objects.side_effect = ApiException(status=403)
    assert api.delete("/v1/volumes/work").status_code == 503
    k8s_service.k8s_client.delete_pvc.assert_not_called()


def test_concurrent_mount_or_replacement_causes_conflict(api, k8s_service):
    client = k8s_service.k8s_client
    pvc = claim()
    client.get_pvc.return_value = pvc
    client.delete_pvc.side_effect = ApiException(status=409)
    assert api.delete("/v1/volumes/work").status_code == 409
    client.patch_pvc.side_effect = ApiException(status=422)
    with pytest.raises(HTTPException) as exc:
        k8s_service.workspace_volumes.confirm_mounts({"work": pvc.metadata.uid}, "sandbox")
    assert exc.value.status_code == 409
    assert client.patch_pvc.call_args.args[2]["metadata"]["uid"] == pvc.metadata.uid


@pytest.mark.asyncio
async def test_release_winning_mount_race_rolls_back_workload(k8s_service, create_sandbox_request):
    pvc = claim()
    k8s_service.k8s_client.get_pvc.return_value = pvc
    k8s_service.k8s_client.patch_pvc.side_effect = ApiException(status=404)
    create_sandbox_request.volumes = [
        Volume(
            name="data", mountPath="/data", pvc={"claimName": "work", "createIfNotExists": False}
        )
    ]
    with pytest.raises(HTTPException) as exc:
        await k8s_service.create_sandbox(create_sandbox_request)
    assert exc.value.status_code == 409
    provider = k8s_service.workload_provider
    sandbox_id = provider.create_workload.call_args.kwargs["sandbox_id"]
    provider.delete_workload.assert_called_once_with(sandbox_id, "shared")
    k8s_service.k8s_client.delete_pvc.assert_not_called()
