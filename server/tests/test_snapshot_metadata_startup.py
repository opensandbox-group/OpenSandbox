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

"""Fail closed before any shared metadata service can start."""

from pathlib import Path
from types import SimpleNamespace
import subprocess
import sys

import pytest
import yaml
from kubernetes.client import ApiException
from pydantic import ValidationError

from opensandbox_server.config import AppConfig
from opensandbox_server.repositories.snapshots.factory import create_snapshot_repository


def test_fresh_process_can_import_repository_factory_without_service_import_cycle():
    result = subprocess.run(
        [sys.executable, "-c", "from opensandbox_server.repositories.snapshots.factory import create_snapshot_repository"],
        capture_output=True, text=True,
    )
    assert result.returncode == 0, result.stderr


def shared_config(namespace="metadata-test"):
    return AppConfig.model_validate(
        {
            "runtime": {"type": "kubernetes", "execd_image": "execd:test"},
            "store": {"type": "kubernetes"},
            "kubernetes": {"namespace": namespace},
        }
    )


def test_sqlite_remains_default(tmp_path):
    cfg = AppConfig.model_validate(
        {
            "runtime": {"type": "docker", "execd_image": "execd:test"},
            "store": {"path": str(tmp_path / "old.db")},
        }
    )
    assert type(create_snapshot_repository(cfg)).__name__ == "SQLiteSnapshotRepository"


@pytest.mark.parametrize("namespace", [None, "", " ", "unsafe/namespace", "Upper", "x" * 64])
def test_shared_store_rejects_implicit_or_invalid_namespace(namespace):
    with pytest.raises(ValidationError, match="namespace"):
        shared_config(namespace)


def test_shared_store_rejects_non_kubernetes_runtime():
    with pytest.raises(ValidationError, match="runtime"):
        AppConfig.model_validate(
            {
                "runtime": {"type": "docker", "execd_image": "execd:test"},
                "store": {"type": "kubernetes"},
            }
        )


class DiscoveryAPI:
    def __init__(self, schema):
        self.schema = schema
        self.failure = None
        self.requests = []

    def call_api(self, path, method, **kwargs):
        self.requests.append((path, method))
        if self.failure:
            raise ApiException(status=self.failure)
        if path == "/apis/sandbox.opensandbox.io/v1alpha1":
            return {
                "resources": [
                    {
                        "name": "snapshotrecords",
                        "kind": "SnapshotRecord",
                        "namespaced": True,
                        "verbs": ["get", "list", "create", "update", "delete"],
                    }
                ]
            }
        return {"components": {"schemas": {"metadata.record": self.schema}}}


class AuthorizationAPI:
    def __init__(self):
        self.requests = []
        self.denied = None
        self.error = None

    def create_self_subject_access_review(self, body, **kwargs):
        attrs = body.spec.resource_attributes
        self.requests.append((attrs.namespace, attrs.group, attrs.resource, attrs.verb))
        return SimpleNamespace(
            status=SimpleNamespace(
                allowed=attrs.verb != self.denied,
                denied=False,
                evaluation_error=self.error,
            )
        )


@pytest.fixture
def boundary():
    manifest = (
        Path(__file__).resolve().parents[2]
        / "kubernetes/config/crd/bases/sandbox.opensandbox.io_snapshotrecords.yaml"
    )
    crd = yaml.safe_load(manifest.read_text(encoding="utf-8"))
    schema = crd["spec"]["versions"][0]["schema"]["openAPIV3Schema"]
    schema["x-kubernetes-group-version-kind"] = [
        {"group": "sandbox.opensandbox.io", "version": "v1alpha1", "kind": "SnapshotRecord"}
    ]
    return DiscoveryAPI(schema), AuthorizationAPI()


def preflight(boundary):
    from opensandbox_server.repositories.snapshots.preflight import validate_snapshot_metadata_api

    discovery, authorization = boundary
    validate_snapshot_metadata_api(discovery, authorization, "metadata-test")


def test_generated_schema_and_all_five_namespace_permissions_pass(boundary):
    preflight(boundary)
    assert boundary[1].requests == [
        ("metadata-test", "sandbox.opensandbox.io", "snapshotrecords", verb)
        for verb in ("get", "list", "create", "update", "delete")
    ]
    assert all(method == "GET" for _, method in boundary[0].requests)


def test_known_legacy_schema_passes_without_the_optional_restore_reference_field(boundary):
    del boundary[0].schema["properties"]["spec"]["properties"]["activeRestoreReferences"]
    preflight(boundary)
    assert len(boundary[1].requests) == 5


@pytest.mark.parametrize("legacy", [False, True])
@pytest.mark.parametrize("corruption", ["missing", "extra", "required", "type"])
def test_bridge_rejects_other_schema_changes(boundary, legacy, corruption):
    spec = boundary[0].schema["properties"]["spec"]
    if legacy:
        del spec["properties"]["activeRestoreReferences"]
    if corruption == "missing":
        del spec["properties"]["submission"]
    elif corruption == "extra":
        spec["properties"]["unrecognized"] = {"type": "string"}
    elif corruption == "required":
        spec["required"].remove("sourceSandboxId")
    else:
        spec["properties"]["restoreConfig"]["properties"]["runtimeGeneration"]["type"] = "string"
    with pytest.raises(RuntimeError, match="schema"):
        preflight(boundary)
    assert boundary[1].requests == []


@pytest.mark.parametrize("corruption", ["type", "item", "required", "missing-items", "item-required", "item-timestamp", "item-unknown", "item-minimum"])
def test_bridge_does_not_ignore_present_but_incompatible_restore_reference_field(boundary, corruption):
    spec = boundary[0].schema["properties"]["spec"]
    refs = spec["properties"]["activeRestoreReferences"]
    if corruption == "type":
        refs["type"] = "string"
    elif corruption == "item":
        refs["items"]["properties"]["sandboxId"]["type"] = "integer"
    elif corruption == "missing-items":
        del refs["items"]
    elif corruption == "item-required":
        refs["items"]["required"].remove("sandboxId")
    elif corruption == "item-timestamp":
        refs["items"]["properties"]["acquiredAt"].pop("format")
    elif corruption == "item-unknown":
        refs["items"]["x-kubernetes-preserve-unknown-fields"] = True
    elif corruption == "item-minimum":
        refs["items"]["properties"]["sandboxId"].pop("minLength")
    else:
        spec["required"].append("activeRestoreReferences")
    with pytest.raises(RuntimeError, match="schema"):
        preflight(boundary)
    assert boundary[1].requests == []


@pytest.mark.parametrize("verb", ["get", "list", "create", "update", "delete"])
def test_any_denied_permission_stops_startup(boundary, verb):
    boundary[1].denied = verb
    with pytest.raises(RuntimeError, match="permission"):
        preflight(boundary)


@pytest.mark.parametrize("status", [403, 404, 429, 500])
def test_discovery_errors_stop_startup_without_fallback(boundary, status):
    boundary[0].failure = status
    with pytest.raises(RuntimeError):
        preflight(boundary)
    assert boundary[1].requests == []


@pytest.mark.parametrize("corruption", ["missing", "type", "required", "unknown-map", "enum"])
def test_incompatible_schema_stops_before_permissions(boundary, corruption):
    spec = boundary[0].schema["properties"]["spec"]
    if corruption == "missing":
        del spec["properties"]["submission"]
    elif corruption == "type":
        spec["properties"]["restoreConfig"]["properties"]["resources"]["properties"]["cpu"][
            "type"
        ] = "string"
    elif corruption == "required":
        spec["required"].remove("id")
    elif corruption == "unknown-map":
        spec["properties"]["restoreConfig"]["x-kubernetes-preserve-unknown-fields"] = True
    else:
        spec["properties"]["status"]["properties"]["state"]["enum"] = ["Creating"]
    with pytest.raises(RuntimeError, match="schema"):
        preflight(boundary)
    assert boundary[1].requests == []


def test_ambiguous_access_review_stops_startup(boundary):
    boundary[1].error = "authorizer unavailable"
    with pytest.raises(RuntimeError, match="permission"):
        preflight(boundary)


def test_factory_uses_checked_shared_backend_and_does_not_open_sqlite(
    monkeypatch, boundary, tmp_path
):
    from opensandbox_server.repositories.snapshots import factory
    from tests.test_snapshot_repository_kubernetes import RawAPI, record
    from opensandbox_server.repositories.snapshots.kubernetes_api import KubernetesSnapshotAPI

    factory.close_snapshot_repositories()
    cfg = shared_config()
    cfg.store.path = str(tmp_path / "must-not-exist.db")
    raw = RawAPI()

    def checked_api(config):
        preflight(boundary)
        return KubernetesSnapshotAPI(raw, config.kubernetes.namespace)

    monkeypatch.setattr(factory, "create_checked_kubernetes_api", checked_api)
    repo = create_snapshot_repository(cfg)
    saved = repo.create(record())
    assert repo.get(saved.id) == saved
    assert not Path(cfg.store.path).exists()
    boundary[1].denied = "update"
    factory.close_snapshot_repositories()
    with pytest.raises(RuntimeError):
        create_snapshot_repository(cfg)
    assert not Path(cfg.store.path).exists()


def test_factory_reuses_preflighted_repository_for_restore_reads(monkeypatch):
    from opensandbox_server.repositories.snapshots import factory
    from opensandbox_server.repositories.snapshots.kubernetes_api import KubernetesSnapshotAPI
    from tests.test_snapshot_repository_kubernetes import RawAPI

    factory.close_snapshot_repositories()
    raw = RawAPI()
    calls = []

    def checked_api(config):
        calls.append(config.kubernetes.namespace)
        return KubernetesSnapshotAPI(raw, config.kubernetes.namespace)

    monkeypatch.setattr(factory, "create_checked_kubernetes_api", checked_api)
    cfg = shared_config("metadata-cache-test")
    first = factory.create_snapshot_repository(cfg)
    second = factory.create_snapshot_repository(cfg)
    try:
        assert first is second
        assert calls == ["metadata-cache-test"]
    finally:
        factory.close_snapshot_repositories()
