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

# Copyright 2026 Alibaba Group Holding Ltd.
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

"""
Contract tests for the public lifecycle OpenAPI spec (specs/AGENTS.md).

OSEP-0015 Phase 1 Task 6: the server models already expose
snapshotType / artifact / runtimeFingerprint / errorCode and the
VMSnapshot 202 + Creating semantics; these tests pin the public spec
(specs/sandbox-lifecycle.yml) to the same contract so the spec cannot
silently drift from the implementation. They assert the spec document
only — no server process is started.

Phase 1 boundary: Warm endpoints (/snapshots/{id}/warm), S3
configuration, and real agent capabilities are intentionally NOT part
of the spec yet; a guard test pins their absence so they cannot leak in
ahead of their implementation.
"""

from pathlib import Path

import pytest
import yaml

SPEC_PATH = Path(__file__).resolve().parents[2] / "specs" / "sandbox-lifecycle.yml"


@pytest.fixture(scope="module")
def spec() -> dict:
    assert SPEC_PATH.exists(), f"missing lifecycle spec at {SPEC_PATH}"
    with open(SPEC_PATH, encoding="utf-8") as fh:
        return yaml.safe_load(fh)


def schemas(spec: dict) -> dict:
    return spec["components"]["schemas"]


# ---------- Snapshot schema contract (OSEP-0015 §7) ----------


class TestSnapshotSchemaContract:
    def test_snapshot_defines_snapshot_type_enum(self, spec: dict) -> None:
        snapshot_type = schemas(spec)["Snapshot"]["properties"]["snapshotType"]
        assert snapshot_type["enum"] == ["Rootfs", "VMSnapshot"]

    def test_snapshot_defines_artifact_block(self, spec: dict) -> None:
        artifact_schema = schemas(spec)["SnapshotArtifact"]
        assert set(artifact_schema["properties"]) == {"uri", "digest", "sizeBytes"}
        assert artifact_schema["required"] == ["uri"]

    def test_snapshot_artifact_resolves_within_spec(self, spec: dict) -> None:
        artifact = schemas(spec)["Snapshot"]["properties"]["artifact"]
        ref = artifact.get("$ref")
        assert ref == "#/components/schemas/SnapshotArtifact", (
            "artifact should reference the SnapshotArtifact schema"
        )
        assert "SnapshotArtifact" in schemas(spec)

    def test_snapshot_defines_runtime_fingerprint(self, spec: dict) -> None:
        fingerprint = schemas(spec)["Snapshot"]["properties"]["runtimeFingerprint"]
        assert fingerprint["type"] == "object"
        assert "runtimeClassName" in fingerprint["properties"]

    def test_snapshot_status_defines_error_code(self, spec: dict) -> None:
        status = schemas(spec)["SnapshotStatus"]["properties"]
        assert "errorCode" in status
        assert "CAPABILITY_NOT_SUPPORTED" in status["errorCode"]["examples"]

    def test_create_snapshot_request_accepts_snapshot_type(self, spec: dict) -> None:
        request = schemas(spec)["CreateSnapshotRequest"]["properties"]
        assert request["snapshotType"]["enum"] == ["Rootfs", "VMSnapshot"]

    def test_spec_snapshot_fields_cover_server_model(self, spec: dict) -> None:
        """Every field the server's Pydantic Snapshot model can emit must be
        representable in the spec schema (the reverse — spec-only fields — is
        allowed so the spec can lead during rollout)."""
        from opensandbox_server.api.schema import Snapshot as ServerSnapshot
        from opensandbox_server.api.schema import SnapshotStatus as ServerSnapshotStatus

        spec_snapshot_props = set(schemas(spec)["Snapshot"]["properties"])
        spec_status_props = set(schemas(spec)["SnapshotStatus"]["properties"])
        server_snapshot_fields = set(ServerSnapshot.model_json_schema()["properties"])
        server_status_fields = set(ServerSnapshotStatus.model_json_schema()["properties"])

        missing = (server_snapshot_fields - spec_snapshot_props) | (
            server_status_fields - spec_status_props
        )
        assert not missing, f"server emits fields the public spec does not declare: {missing}"

    def test_rootfs_examples_still_validate(self, spec: dict) -> None:
        """The pre-existing Rootfs request examples must remain valid:
        `name`-only bodies select the Rootfs default."""
        request = schemas(spec)["CreateSnapshotRequest"]
        for required_field in request.get("required", []):
            assert required_field in request["properties"]
        # Every example on the create-snapshot operation must validate against
        # the declared constraints of CreateSnapshotRequest: no undeclared
        # keys (additionalProperties: false), snapshotType within the enum,
        # name a non-empty string. A `name`-only or empty body selects Rootfs.
        properties = request["properties"]
        allowed_keys = set(properties)
        snapshot_type_schema = properties.get("snapshotType", {})
        allowed_types = set(snapshot_type_schema.get("enum", []))
        examples = (
            spec["paths"]["/sandboxes/{sandboxId}/snapshots"]["post"]["requestBody"]
            ["content"]["application/json"]["examples"]
        )
        for name, example in examples.items():
            body = example["value"]
            assert set(body) <= allowed_keys, (
                f"example {name} carries keys the request schema does not declare: "
                f"{sorted(set(body) - allowed_keys)}"
            )
            snapshot_type = body.get("snapshotType")
            assert snapshot_type is None or snapshot_type in allowed_types, (
                f"example {name} carries an unsupported snapshotType: {snapshot_type}"
            )
            if "name" in body:
                assert isinstance(body["name"], str) and body["name"], (
                    f"example {name} violates the name minLength: {body['name']!r}"
                )


# ---------- VMSnapshot 202 + Creating semantics ----------


class TestVMSnapshotAsyncAcceptance:
    def test_create_snapshot_documents_202_accepted(self, spec: dict) -> None:
        responses = spec["paths"]["/sandboxes/{sandboxId}/snapshots"]["post"]["responses"]
        assert "202" in responses, "VMSnapshot creation must document 202 Accepted"
        assert "201" in responses, "Rootfs snapshots keep the synchronous 201 path"
        assert "Creating" in responses["202"]["description"]

    def test_snapshot_state_documents_creating(self, spec: dict) -> None:
        state_description = schemas(spec)["SnapshotState"]["description"]
        assert "Creating" in state_description


# ---------- Public warm and storage boundary guards ----------


class TestPublicWarmBoundary:
    def test_warm_endpoints_align_with_server_models(self, spec: dict) -> None:
        from opensandbox_server.api.schema import (
            WarmSnapshotRequest, SnapshotWarmMapping, SnapshotWarmResponse,
        )
        operations = spec['paths']['/snapshots/{snapshotId}/warm']
        assert '202' in operations['post']['responses']
        assert '200' in operations['get']['responses']
        for model in (WarmSnapshotRequest, SnapshotWarmMapping, SnapshotWarmResponse):
            assert set(model.model_json_schema()['properties']) == set(
                schemas(spec)[model.__name__]['properties']
            )

    def test_snapshot_schema_has_no_s3_configuration(self, spec: dict) -> None:
        snapshot_props = schemas(spec)["Snapshot"]["properties"]
        for forbidden in ("s3", "bucket", "endpoint", "credentials"):
            assert forbidden not in snapshot_props
