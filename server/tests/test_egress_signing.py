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

from __future__ import annotations

import base64
import io
import json
import tarfile
from unittest.mock import MagicMock

import pytest
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.hazmat.primitives.serialization import (
    Encoding,
    PublicFormat,
    load_pem_private_key,
)

from opensandbox_server.config import KubernetesRuntimeConfig
from opensandbox_server.services.constants import (
    EGRESS_SIGNING_JWK_ANNOTATION,
    EGRESS_SIGNING_KEY_FILE,
    EGRESS_SIGNING_KEY_MOUNT_PATH,
    EGRESS_SIGNING_KEY_VOLUME_NAME,
    OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KEY_DIR,
    OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KID,
)
from opensandbox_server.services.egress_signing import (
    ES512_COORD_BYTES,
    ParsedPoolKid,
    ParsedSidecarKid,
    build_docker_signing_key_archive,
    build_egress_signing_secret,
    build_egress_signing_secret_name,
    generate_sidecar_signing_material,
    is_valid_kid,
    parse_kid,
    parse_public_key_bytes_to_jwk,
    parse_recorded_jwk,
)
from opensandbox_server.services.k8s.egress_helper import (
    apply_egress_to_spec,
    build_egress_signing_rotation_patch,
    validate_egress_signing_pod_spec,
)
from opensandbox_server.services.k8s.workload_provider import EgressWorkloadSettings


def _b64url_decode(val: str) -> bytes:
    return base64.urlsafe_b64decode(val + "=" * (-len(val) % 4))


def test_kid_grammar_accepts_sidecar_and_dotted_pool_names():
    sbx = parse_kid("sbx.default.550e8400-e29b-41d4-a716-446655440000.a1b2c3d4e5f6")
    assert isinstance(sbx, ParsedSidecarKid)
    assert sbx.scope == "default"
    assert sbx.sandbox_id == "550e8400-e29b-41d4-a716-446655440000"
    assert sbx.incarnation == "a1b2c3d4e5f6"

    pool = parse_kid("pool.team.a.v12")
    assert isinstance(pool, ParsedPoolKid)
    assert pool.pool == "team.a"
    assert pool.version == "v12"

    assert is_valid_kid(f"pool.{'a' * 253}.v1")
    assert not is_valid_kid(f"pool.{'a' * 254}.v1")

    for bad in (
        "",
        "pool-a:v1",
        "pool.pool-a.v0",
        "pool.team..a.v1",
        "pool..v1",
        "sbx.default.sbx1.short",
        "sbx.default.sbx1.0123456789abcdefg",
        "sbx.default/../x.a1b2c3d4",
        "sbx.default.SBX.a1b2c3d4",
    ):
        assert not is_valid_kid(bad), f"{bad!r} must be rejected"


def test_generate_sidecar_signing_material_es512():
    material = generate_sidecar_signing_material(
        "550e8400-e29b-41d4-a716-446655440000", scope="tenant-a"
    )
    parsed_kid = parse_kid(material.kid)
    assert isinstance(parsed_kid, ParsedSidecarKid)
    assert parsed_kid.scope == "tenant-a"
    assert parsed_kid.sandbox_id == "550e8400-e29b-41d4-a716-446655440000"
    assert 8 <= len(parsed_kid.incarnation) <= 16

    priv = load_pem_private_key(material.private_pem.encode("ascii"), password=None)
    assert isinstance(priv, ec.EllipticCurvePrivateKey)
    assert isinstance(priv.curve, ec.SECP521R1)

    jwk = material.jwk
    assert jwk["kty"] == "EC"
    assert jwk["crv"] == "P-521"
    assert jwk["alg"] == "ES512"
    assert jwk["use"] == "sig"
    assert jwk["kid"] == material.kid
    assert "d" not in jwk
    assert len(_b64url_decode(jwk["x"])) == ES512_COORD_BYTES
    assert len(_b64url_decode(jwk["y"])) == ES512_COORD_BYTES

    assert parse_recorded_jwk(material.jwk_json, expected_kid=material.kid) == jwk
    assert parse_recorded_jwk(material.jwk_json, expected_kid="sbx.tenant-a.other.a1b2c3d4") is None

    # Private 'd' must always be rejected.
    with_d = {**jwk, "d": "AAAA"}
    assert parse_recorded_jwk(json.dumps(with_d)) is None


def test_parse_public_key_bytes_pem_and_jwk():
    priv = ec.generate_private_key(ec.SECP521R1())
    pub_pem = priv.public_key().public_bytes(Encoding.PEM, PublicFormat.SubjectPublicKeyInfo)
    jwk = parse_public_key_bytes_to_jwk(pub_pem, "pool.team.a.v1")
    assert jwk is not None
    assert jwk["kty"] == "EC"
    assert jwk["crv"] == "P-521"
    assert jwk["alg"] == "ES512"
    assert jwk["kid"] == "pool.team.a.v1"

    # Also accepts JWK JSON bytes without private d.
    jwk2 = parse_public_key_bytes_to_jwk(json.dumps(jwk).encode("utf-8"), "pool.team.a.v1")
    assert jwk2 == jwk

    # Rejects P-256 PEM.
    p256 = ec.generate_private_key(ec.SECP256R1())
    p256_pem = p256.public_key().public_bytes(Encoding.PEM, PublicFormat.SubjectPublicKeyInfo)
    assert parse_public_key_bytes_to_jwk(p256_pem, "pool.team.a.v1") is None


def test_k8s_egress_mount_is_0400_egress_only_and_never_in_env():
    material = generate_sidecar_signing_material("sbx-1", scope="default")
    settings = EgressWorkloadSettings(
        network_policy=None,
        image="egress:latest",
        mode="dns+nft",
        auth_token="tok",
        credential_proxy_enabled=True,
        env={},
        disable_ipv6=False,
        resource_requests=None,
        resource_limits=None,
        signing_key_secret_name=build_egress_signing_secret_name("sbx-1"),
        signing_kid=material.kid,
    )
    containers = [{"name": "sandbox", "image": "python:3.12", "env": [], "volumeMounts": []}]
    volumes: list[dict] = []
    apply_egress_to_spec(
        containers=containers,
        egress_settings=settings,
        sandbox_id="sbx-1",
        pod_volumes=volumes,
    )
    # Signing Secret volume uses defaultMode 0o400 and projects signing.key only.
    signing_vols = [v for v in volumes if v["name"] == EGRESS_SIGNING_KEY_VOLUME_NAME]
    assert len(signing_vols) == 1
    assert signing_vols[0]["secret"]["secretName"] == "opensandbox-egress-signing-sbx-1"
    assert signing_vols[0]["secret"]["defaultMode"] == 0o400
    assert signing_vols[0]["secret"]["items"] == [
        {"key": EGRESS_SIGNING_KEY_FILE, "path": EGRESS_SIGNING_KEY_FILE}
    ]

    # App container never mounts the signing volume.
    assert not any(
        m["name"] == EGRESS_SIGNING_KEY_VOLUME_NAME for m in containers[0]["volumeMounts"]
    )

    # Egress container mounts read-only and has only DIR + KID env (never private PEM).
    egress = containers[1]
    assert egress["name"] == "egress"
    assert {
        "name": EGRESS_SIGNING_KEY_VOLUME_NAME,
        "mountPath": EGRESS_SIGNING_KEY_MOUNT_PATH,
        "readOnly": True,
    } in egress["volumeMounts"]
    env_map = {e["name"]: e["value"] for e in egress["env"]}
    assert env_map[OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KEY_DIR] == EGRESS_SIGNING_KEY_MOUNT_PATH
    assert env_map[OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KID] == material.kid
    assert "BEGIN PRIVATE KEY" not in json.dumps(containers)

    # Owned Secret carries ownerReferences for auto-GC.
    secret = build_egress_signing_secret(
        sandbox_id="sbx-1",
        private_pem=material.private_pem,
        owner_uid="uid-123",
        owner_api_version="sandbox.opensandbox.io/v1alpha1",
        owner_kind="BatchSandbox",
        owner_name="sbx-1",
    )
    assert secret.metadata.name == "opensandbox-egress-signing-sbx-1"
    assert secret.metadata.owner_references[0].uid == "uid-123"
    assert EGRESS_SIGNING_KEY_FILE in secret.data

    # Resume rotation updates annotation and egress kid env.
    new_material = generate_sidecar_signing_material("sbx-1", scope="default")
    workload = {
        "metadata": {
            "name": "sbx-1",
            "uid": "uid-123",
            "annotations": {EGRESS_SIGNING_JWK_ANNOTATION: material.jwk_json},
        },
        "spec": {
            "template": {
                "metadata": {"annotations": {EGRESS_SIGNING_JWK_ANNOTATION: material.jwk_json}},
                "spec": {"containers": containers},
            }
        },
    }
    patch = build_egress_signing_rotation_patch(
        workload,
        "template",
        new_kid=new_material.kid,
        new_jwk_json=new_material.jwk_json,
    )
    assert patch["metadata"]["annotations"][EGRESS_SIGNING_JWK_ANNOTATION] == new_material.jwk_json
    patched_egress = [
        c for c in patch["spec"]["template"]["spec"]["containers"] if c["name"] == "egress"
    ][0]
    patched_env = {e["name"]: e["value"] for e in patched_egress["env"]}
    assert patched_env[OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KID] == new_material.kid


def test_docker_0400_signing_key_archive():
    material = generate_sidecar_signing_material("sbx-docker-1", scope="docker")
    archive_bytes = build_docker_signing_key_archive(material.private_pem)
    with tarfile.open(fileobj=io.BytesIO(archive_bytes), mode="r:") as tar:
        members = {m.name: m for m in tar.getmembers()}
        assert "run/opensandbox" in members
        assert members["run/opensandbox"].mode == 0o755
        assert "run/opensandbox/egress-signing" in members
        assert members["run/opensandbox/egress-signing"].mode == 0o700
        key_member = members["run/opensandbox/egress-signing/signing.key"]
        assert key_member.mode == 0o400
        assert key_member.uid == 0
        assert key_member.gid == 0
        extracted = tar.extractfile(key_member)
        assert extracted is not None
        assert extracted.read().decode("ascii") == material.private_pem


def test_validate_egress_signing_pod_spec_blocks_non_egress_mounts():
    egress_only_spec = {
        "containers": [
            {"name": "sandbox", "volumeMounts": [{"name": "workspace", "mountPath": "/work"}]},
            {
                "name": "egress",
                "volumeMounts": [
                    {
                        "name": EGRESS_SIGNING_KEY_VOLUME_NAME,
                        "mountPath": EGRESS_SIGNING_KEY_MOUNT_PATH,
                        "readOnly": True,
                    }
                ],
            },
        ]
    }
    validate_egress_signing_pod_spec(egress_only_spec)

    for field, container_name in (
        ("containers", "sandbox"),
        ("initContainers", "user-init"),
        ("ephemeralContainers", "debug"),
    ):
        bad_spec = {
            field: [
                {
                    "name": container_name,
                    "volumeMounts": [
                        {"name": EGRESS_SIGNING_KEY_VOLUME_NAME, "mountPath": "/steal"}
                    ],
                }
            ]
        }
        with pytest.raises(ValueError, match=EGRESS_SIGNING_KEY_VOLUME_NAME):
            validate_egress_signing_pod_spec(bad_spec)


def test_config_rejects_shared_mitm_and_signing_secret():
    cfg = KubernetesRuntimeConfig(
        namespace="default",
        template_mitm_ca_secret="opensandbox-mitm-ca-v1",
        egress_signing_key_secrets=["opensandbox-egress-signing-pool-a-v1"],
    )
    assert cfg.egress_signing_key_secrets == ["opensandbox-egress-signing-pool-a-v1"]

    with pytest.raises(ValueError, match="separate from template_mitm_ca_secret"):
        KubernetesRuntimeConfig(
            namespace="default",
            template_mitm_ca_secret="shared-secret",
            egress_signing_key_secrets=["shared-secret"],
        )

    with pytest.raises(ValueError, match="unique"):
        KubernetesRuntimeConfig(
            namespace="default",
            egress_signing_key_secrets=["dup", "dup"],
        )


def test_k8s_batchsandbox_and_agentsandbox_resume_rotates_signing_key():
    from opensandbox_server.services.k8s.agent_sandbox_provider import AgentSandboxProvider
    from opensandbox_server.services.k8s.batchsandbox_provider import BatchSandboxProvider

    initial = generate_sidecar_signing_material("sbx-rot-1", scope="default")
    egress_container = {
        "name": "egress",
        "image": "egress:latest",
        "env": [
            {"name": OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KEY_DIR, "value": EGRESS_SIGNING_KEY_MOUNT_PATH},
            {"name": OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KID, "value": initial.kid},
        ],
    }

    # 1. BatchSandbox resume rotates Secret + annotation + egress container kid env.
    bs_provider = BatchSandboxProvider.__new__(BatchSandboxProvider)
    bs_provider.group = "sandbox.opensandbox.io"
    bs_provider.version = "v1alpha1"
    bs_provider.plural = "batchsandboxes"
    bs_provider.k8s_client = MagicMock()
    bs_workload = {
        "metadata": {
            "name": "sbx-rot-1",
            "uid": "uid-bs-1",
            "annotations": {EGRESS_SIGNING_JWK_ANNOTATION: initial.jwk_json},
        },
        "spec": {
            "template": {
                "metadata": {"annotations": {EGRESS_SIGNING_JWK_ANNOTATION: initial.jwk_json}},
                "spec": {"containers": [egress_container]},
            }
        },
        "status": {"phase": "Paused", "conditions": []},
    }
    bs_provider.get_workload = MagicMock(return_value=bs_workload)
    bs_provider.patch_workload = MagicMock()

    bs_provider.resume_sandbox("sbx-rot-1", "default")
    bs_provider.k8s_client.upsert_secret.assert_called_once()
    upsert_kwargs = bs_provider.k8s_client.upsert_secret.call_args.kwargs
    assert upsert_kwargs["namespace"] == "default"
    assert upsert_kwargs["name"] == "opensandbox-egress-signing-sbx-rot-1"
    assert EGRESS_SIGNING_KEY_FILE in upsert_kwargs["body"].data
    assert bs_provider.patch_workload.call_count == 1
    rot_patch = bs_provider.patch_workload.call_args_list[0].args[2]
    new_jwk = json.loads(rot_patch["metadata"]["annotations"][EGRESS_SIGNING_JWK_ANNOTATION])
    assert new_jwk["kid"] != initial.kid
    assert new_jwk["kid"].startswith("sbx.default.sbx-rot-1.")
    assert rot_patch["spec"]["pause"] is False

    # 2. AgentSandbox resume rotates Secret + annotation + egress container kid env in one atomic patch.
    as_provider = AgentSandboxProvider.__new__(AgentSandboxProvider)
    as_provider.group = "agents.x-k8s.io"
    as_provider.version = "v1alpha1"
    as_provider.plural = "sandboxes"
    as_provider.k8s_client = MagicMock()
    as_workload = {
        "metadata": {
            "name": "sandbox-sbx-rot-2",
            "uid": "uid-as-2",
            "annotations": {EGRESS_SIGNING_JWK_ANNOTATION: initial.jwk_json},
        },
        "spec": {
            "podTemplate": {
                "metadata": {"annotations": {EGRESS_SIGNING_JWK_ANNOTATION: initial.jwk_json}},
                "spec": {"containers": [egress_container]},
            }
        },
        "status": {},
    }
    as_provider.get_workload = MagicMock(return_value=as_workload)
    as_provider.get_status = MagicMock(return_value={"state": "Paused"})

    as_provider.resume_sandbox("sbx-rot-2", "default")
    as_provider.k8s_client.upsert_secret.assert_called_once()
    as_upsert = as_provider.k8s_client.upsert_secret.call_args.kwargs
    assert as_upsert["name"] == "opensandbox-egress-signing-sbx-rot-2"
    assert as_upsert["body"].metadata.owner_references[0].name == "sandbox-sbx-rot-2"
    assert as_provider.k8s_client.patch_custom_object.call_count == 1
    as_rot_patch = as_provider.k8s_client.patch_custom_object.call_args_list[0].kwargs["body"]
    as_new_jwk = json.loads(as_rot_patch["metadata"]["annotations"][EGRESS_SIGNING_JWK_ANNOTATION])
    assert as_new_jwk["kid"] != initial.kid
    assert as_new_jwk["kid"].startswith("sbx.default.sbx-rot-2.")
    assert as_rot_patch["spec"]["operatingMode"] == "Running"

    # 3. Quarantined AgentSandbox fails BEFORE mutating Secret or CR.
    as_provider.k8s_client.upsert_secret.reset_mock()
    as_provider.k8s_client.patch_custom_object.reset_mock()
    quarantined_egress = {
        "name": "egress",
        "image": "egress:latest",
        "env": [
            {"name": OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KEY_DIR, "value": EGRESS_SIGNING_KEY_MOUNT_PATH},
            {"name": OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KID, "value": initial.kid},
            {"name": "OPENSANDBOX_EGRESS_SCAN_DETECTION", "value": "quarantine"},
        ],
    }
    as_provider.get_workload = MagicMock(
        return_value={
            "metadata": {
                "name": "sandbox-sbx-q",
                "uid": "uid-q",
                "annotations": {EGRESS_SIGNING_JWK_ANNOTATION: initial.jwk_json},
            },
            "spec": {
                "podTemplate": {
                    "metadata": {"annotations": {EGRESS_SIGNING_JWK_ANNOTATION: initial.jwk_json}},
                    "spec": {"containers": [quarantined_egress]},
                }
            },
            "status": {},
        }
    )
    with pytest.raises(ValueError, match="quarantine"):
        as_provider.resume_sandbox("sbx-q", "default")
    as_provider.k8s_client.upsert_secret.assert_not_called()
    as_provider.k8s_client.patch_custom_object.assert_not_called()
