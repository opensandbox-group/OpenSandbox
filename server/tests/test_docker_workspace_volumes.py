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

from threading import Event, Thread
from types import SimpleNamespace
from unittest.mock import Mock
from uuid import UUID

import pytest
from docker.errors import APIError, DockerException, NotFound
from fastapi import FastAPI
from fastapi.testclient import TestClient
from requests import Response

from opensandbox_server.api import volumes
from opensandbox_server.services.constants import SANDBOX_ID_LABEL, SANDBOX_MANAGED_VOLUMES_LABEL
from opensandbox_server.services.docker.workspace_volumes import DockerWorkspaceVolumeService


@pytest.fixture
def backend(monkeypatch):
    engine = Mock()
    stored = {}

    def create(name, labels):
        return stored.setdefault(
            name,
            {
                "Name": name,
                "Mountpoint": f"/var/lib/docker/volumes/{name}/_data",
                "Labels": labels,
            },
        )

    def inspect(name):
        if name not in stored:
            raise NotFound("absent")
        return stored[name]

    engine.create_volume.side_effect = create
    engine.inspect_volume.side_effect = inspect
    engine.remove_volume.side_effect = stored.pop
    engine.containers.return_value = []
    service = DockerWorkspaceVolumeService(engine)
    monkeypatch.setattr(
        volumes.lifecycle, "sandbox_service", SimpleNamespace(workspace_volumes=service)
    )
    app = FastAPI()
    app.include_router(volumes.router, prefix="/v1")
    with TestClient(app) as api:
        yield api, service, engine


def test_lifecycle_and_replacement(backend):
    api, _, engine = backend
    path = "/v1/volumes/work"
    body = {"claimName": "work", "storage": "1Gi", "labels": {"task": "one"}}
    response = api.post("/v1/volumes", json=body)
    assert response.status_code == 201
    summary = response.json()
    uid = str(UUID(summary["uid"]))
    assert summary == {
        "claimName": "work",
        "uid": uid,
        "volumeName": "work",
        "phase": "Bound",
        "labels": {"task": "one"},
        "deletionPending": False,
    }
    assert api.post("/v1/volumes", json=body).status_code == 409
    assert api.get(path).json() == {**summary, "sandboxIds": []}
    assert api.delete(path, params={"uid": uid}).status_code == 204
    assert api.delete(path).status_code == 204
    assert api.get(path).status_code == 404
    replacement = api.post("/v1/volumes", json=body).json()
    assert replacement["uid"] != uid
    assert api.delete(path, params={"uid": uid}).status_code == 409
    engine.remove_volume.assert_called_once_with("work")


@pytest.mark.parametrize(
    "labels",
    [{}, {SANDBOX_MANAGED_VOLUMES_LABEL: "server"}, {SANDBOX_MANAGED_VOLUMES_LABEL: "workspace"}],
)
def test_existing_volume_is_never_adopted(backend, labels):
    api, _, engine = backend
    engine.create_volume("external", labels)
    assert api.post("/v1/volumes", json={"claimName": "external"}).status_code == 409
    assert api.get("/v1/volumes/external").status_code == 404
    assert api.delete("/v1/volumes/external").status_code == 404
    engine.remove_volume.assert_not_called()


def test_label_filter_pagination_and_reserved_labels(backend):
    api, _, engine = backend
    labels = {"task": "build", "stage": "two"}
    for name in ["worker-z", "worker-a"]:
        assert (
            api.post("/v1/volumes", json={"claimName": name, "labels": labels}).status_code == 201
        )
    engine.volumes.return_value = {
        "Volumes": [engine.inspect_volume(n) for n in ("worker-z", "worker-a")]
    }
    response = api.get(
        "/v1/volumes", params={"labels": "task=build&stage=two", "pageSize": 1, "page": 2}
    )
    assert [v["claimName"] for v in response.json()["items"]] == ["worker-z"]
    assert response.json()["pagination"]["totalItems"] == 2
    engine.volumes.assert_called_once_with(
        filters={
            "label": [
                "opensandbox.io/workspace-uid",
                "opensandbox.io/task-label.task=build",
                "opensandbox.io/task-label.stage=two",
            ]
        }
    )
    assert (
        api.post(
            "/v1/volumes",
            json={"claimName": "unsafe", "labels": {"opensandbox.io/workspace-uid": "x"}},
        ).status_code
        == 400
    )
    assert (
        api.get("/v1/volumes", params={"labels": "opensandbox.io/workspace-uid=x"}).status_code
        == 400
    )


def test_task_label_cannot_mark_a_docker_volume_anonymous(backend):
    api, _, engine = backend
    labels = {"com.docker.volume.anonymous": ""}
    response = api.post("/v1/volumes", json={"claimName": "work", "labels": labels})
    assert response.status_code == 201
    assert response.json()["labels"] == labels
    assert "com.docker.volume.anonymous" not in engine.inspect_volume("work")["Labels"]


def test_named_and_bind_mounts_including_stopped_and_external_consumers(backend):
    api, _, engine = backend
    api.post("/v1/volumes", json={"claimName": "work"}).raise_for_status()
    root = engine.inspect_volume("work")["Mountpoint"]
    named = {"Type": "volume", "Name": "work"}
    bind = {"Type": "bind", "Source": root + "/nested"}
    sibling = {"Type": "bind", "Source": root + "2/nested"}
    consumers = [
        {"State": "exited", "Labels": {SANDBOX_ID_LABEL: "sb"}, "Mounts": [bind, named]},
        {"Labels": {}, "Mounts": [named]},
        {"Labels": {SANDBOX_ID_LABEL: "other"}, "Mounts": [sibling]},
    ]
    engine.containers.return_value = consumers
    path = "/v1/volumes/work"
    assert api.get(path).json()["sandboxIds"] == ["sb"]
    engine.containers.assert_called_once_with(all=True)
    for refs in ([consumers[0]], [consumers[1]]):
        engine.containers.return_value = refs
        assert api.delete(path).status_code == 409
    engine.containers.return_value = [consumers[2]]
    assert api.delete(path).status_code == 204


def test_pending_mount_blocks_only_its_volume_and_releases_on_failure(backend):
    api, service, engine = backend
    api.post("/v1/volumes", json={"claimName": "work"}).raise_for_status()
    api.post("/v1/volumes", json={"claimName": "other"}).raise_for_status()
    with pytest.raises(RuntimeError):
        with service.mounting({"work"}, "starting"):
            assert api.get("/v1/volumes/work").json()["sandboxIds"] == ["starting"]
            assert api.delete("/v1/volumes/work").status_code == 409
            assert api.delete("/v1/volumes/other").status_code == 204
            raise RuntimeError("image pull failed")
    assert api.delete("/v1/volumes/work").status_code == 204


def test_duplicate_release_cannot_remove_replacement(backend):
    api, _, engine = backend
    body = {"claimName": "work"}
    uid = api.post("/v1/volumes", json=body).json()["uid"]
    entered, proceed = Event(), Event()
    remove = engine.remove_volume.side_effect

    def paused_remove(name):
        entered.set()
        assert proceed.wait(5)
        return remove(name)

    engine.remove_volume.side_effect = paused_remove
    results = {}

    def release():
        results["release"] = api.delete("/v1/volumes/work", params={"uid": uid}).status_code

    def replace():
        results["replacement"] = api.post("/v1/volumes", json=body).status_code

    deletion = Thread(target=release)
    creation = Thread(target=replace)
    deletion.start()
    try:
        assert entered.wait(5)
        creation.start()
    finally:
        proceed.set()
        deletion.join()
    creation.join()
    assert results == {"release": 204, "replacement": 201}
    assert api.delete("/v1/volumes/work", params={"uid": uid}).status_code == 409


def test_lookup_failures_and_daemon_conflict(backend):
    api, _, engine = backend
    api.post("/v1/volumes", json={"claimName": "work"}).raise_for_status()
    engine.containers.side_effect = DockerException("unavailable")
    assert api.delete("/v1/volumes/work").status_code == 503
    engine.remove_volume.assert_not_called()
    engine.containers.side_effect = None
    response = Response()
    response.status_code = 409
    engine.remove_volume.side_effect = APIError("in use", response=response)
    assert api.delete("/v1/volumes/work").status_code == 409
