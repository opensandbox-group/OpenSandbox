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
    EGRESS_SIGNING_KID_FILE,
    OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KEY_DIR,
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

    # Also accepts JWK JSON bytes without private d, including PyJWT exports
    # that omit optional kid/alg/use fields.
    jwk2 = parse_public_key_bytes_to_jwk(json.dumps(jwk).encode("utf-8"), "pool.team.a.v1")
    assert jwk2 == jwk

    from jwt.algorithms import ECAlgorithm

    minimal_jwk = ECAlgorithm.to_jwk(priv.public_key(), as_dict=True)
    assert "alg" not in minimal_jwk and "use" not in minimal_jwk and "kid" not in minimal_jwk
    assert parse_public_key_bytes_to_jwk(
        json.dumps(minimal_jwk).encode("utf-8"), "pool.team.a.v1"
    ) == jwk

    # Explicit mismatched alg/use is still rejected.
    assert parse_public_key_bytes_to_jwk(
        json.dumps({**minimal_jwk, "alg": "ES256"}).encode("utf-8"), "pool.team.a.v1"
    ) is None
    assert parse_public_key_bytes_to_jwk(
        json.dumps({**minimal_jwk, "use": "enc"}).encode("utf-8"), "pool.team.a.v1"
    ) is None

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
    # Signing Secret volume uses defaultMode 0o400 and projects signing.key and kid.
    signing_vols = [v for v in volumes if v["name"] == EGRESS_SIGNING_KEY_VOLUME_NAME]
    assert len(signing_vols) == 1
    assert signing_vols[0]["secret"]["secretName"] == "opensandbox-egress-signing-sbx-1"
    assert signing_vols[0]["secret"]["defaultMode"] == 0o400
    assert signing_vols[0]["secret"]["items"] == [
        {"key": EGRESS_SIGNING_KEY_FILE, "path": EGRESS_SIGNING_KEY_FILE},
        {"key": EGRESS_SIGNING_KID_FILE, "path": EGRESS_SIGNING_KID_FILE},
    ]

    # App container never mounts the signing volume.
    assert not any(
        m["name"] == EGRESS_SIGNING_KEY_VOLUME_NAME for m in containers[0]["volumeMounts"]
    )

    # Egress container mounts read-only and has only DIR env (never KID env or private PEM).
    egress = containers[1]
    assert egress["name"] == "egress"
    assert {
        "name": EGRESS_SIGNING_KEY_VOLUME_NAME,
        "mountPath": EGRESS_SIGNING_KEY_MOUNT_PATH,
        "readOnly": True,
    } in egress["volumeMounts"]
    env_map = {e["name"]: e["value"] for e in egress["env"]}
    assert env_map[OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KEY_DIR] == EGRESS_SIGNING_KEY_MOUNT_PATH
    assert "OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KID" not in env_map
    assert "BEGIN PRIVATE KEY" not in json.dumps(containers)

    # Owned Secret carries ownerReferences for auto-GC and stores both signing.key and kid.
    secret = build_egress_signing_secret(
        sandbox_id="sbx-1",
        private_pem=material.private_pem,
        kid=material.kid,
        owner_uid="uid-123",
        owner_api_version="sandbox.opensandbox.io/v1alpha1",
        owner_kind="BatchSandbox",
        owner_name="sbx-1",
    )
    assert secret.metadata.name == "opensandbox-egress-signing-sbx-1"
    assert secret.metadata.owner_references[0].uid == "uid-123"
    assert EGRESS_SIGNING_KEY_FILE in secret.data
    assert base64.b64decode(secret.data[EGRESS_SIGNING_KID_FILE]).decode("ascii") == material.kid

    # Resume rotation updates annotation and signing Secret volume reference.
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
                "spec": {"containers": containers, "volumes": volumes},
            }
        },
    }
    new_secret_name = build_egress_signing_secret_name("sbx-1", incarnation=new_material.incarnation)
    patch = build_egress_signing_rotation_patch(
        workload,
        "template",
        new_jwk_json=new_material.jwk_json,
        new_secret_name=new_secret_name,
    )
    assert patch["metadata"]["annotations"][EGRESS_SIGNING_JWK_ANNOTATION] == new_material.jwk_json
    patched_vol = patch["spec"]["template"]["spec"]["volumes"][0]
    assert patched_vol["secret"]["secretName"] == new_secret_name
    assert patched_vol["secret"]["items"] == [
        {"key": EGRESS_SIGNING_KEY_FILE, "path": EGRESS_SIGNING_KEY_FILE},
        {"key": EGRESS_SIGNING_KID_FILE, "path": EGRESS_SIGNING_KID_FILE},
    ]


def test_docker_0400_signing_key_archive():
    material = generate_sidecar_signing_material("sbx-docker-1", scope="docker")
    archive_bytes = build_docker_signing_key_archive(material.private_pem, kid=material.kid)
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
        kid_member = members["run/opensandbox/egress-signing/kid"]
        assert kid_member.mode == 0o400
        assert kid_member.uid == 0
        assert kid_member.gid == 0
        extracted_kid = tar.extractfile(kid_member)
        assert extracted_kid is not None
        assert extracted_kid.read().decode("ascii") == material.kid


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
        ],
    }

    # 1. BatchSandbox resume creates a per-incarnation Secret and switches volume + kid + JWK
    #    atomically guarded by metadata.resourceVersion, then deletes the retired Secret.
    bs_provider = BatchSandboxProvider.__new__(BatchSandboxProvider)
    bs_provider.group = "sandbox.opensandbox.io"
    bs_provider.version = "v1alpha1"
    bs_provider.plural = "batchsandboxes"
    bs_provider.k8s_client = MagicMock()
    initial_bs_secret = build_egress_signing_secret_name("sbx-rot-1", incarnation=initial.incarnation)
    bs_workload = {
        "metadata": {
            "name": "sbx-rot-1",
            "uid": "uid-bs-1",
            "resourceVersion": "42",
            "annotations": {EGRESS_SIGNING_JWK_ANNOTATION: initial.jwk_json},
        },
        "spec": {
            "template": {
                "metadata": {"annotations": {EGRESS_SIGNING_JWK_ANNOTATION: initial.jwk_json}},
                "spec": {
                    "containers": [egress_container],
                    "volumes": [
                        {
                            "name": EGRESS_SIGNING_KEY_VOLUME_NAME,
                            "secret": {"secretName": initial_bs_secret, "defaultMode": 0o400},
                        }
                    ],
                },
            }
        },
        "status": {"phase": "Paused", "conditions": []},
    }
    bs_provider.get_workload = MagicMock(return_value=bs_workload)
    bs_provider.patch_workload = MagicMock()

    bs_provider.resume_sandbox("sbx-rot-1", "default")
    bs_provider.k8s_client.create_secret.assert_called_once()
    created_secret = bs_provider.k8s_client.create_secret.call_args.kwargs["body"]
    assert bs_provider.k8s_client.create_secret.call_args.kwargs["namespace"] == "default"
    assert created_secret.metadata.name.startswith("opensandbox-egress-signing-sbx-rot-1-")
    assert created_secret.metadata.name != initial_bs_secret
    assert EGRESS_SIGNING_KEY_FILE in created_secret.data
    assert EGRESS_SIGNING_KID_FILE in created_secret.data
    assert bs_provider.patch_workload.call_count == 1
    rot_patch = bs_provider.patch_workload.call_args_list[0].args[2]
    assert rot_patch["metadata"]["resourceVersion"] == "42"
    new_jwk = json.loads(rot_patch["metadata"]["annotations"][EGRESS_SIGNING_JWK_ANNOTATION])
    assert new_jwk["kid"] != initial.kid
    assert new_jwk["kid"].startswith("sbx.default.sbx-rot-1.")
    assert base64.b64decode(created_secret.data[EGRESS_SIGNING_KID_FILE]).decode("ascii") == new_jwk["kid"]
    patched_vols = rot_patch["spec"]["template"]["spec"]["volumes"]
    assert patched_vols[0]["secret"]["secretName"] == created_secret.metadata.name
    assert patched_vols[0]["secret"]["items"] == [
        {"key": EGRESS_SIGNING_KEY_FILE, "path": EGRESS_SIGNING_KEY_FILE},
        {"key": EGRESS_SIGNING_KID_FILE, "path": EGRESS_SIGNING_KID_FILE},
    ]
    assert rot_patch["spec"]["pause"] is False
    bs_provider.k8s_client.delete_secret.assert_called_once_with(
        namespace="default", name=initial_bs_secret
    )

    # 2. AgentSandbox resume creates a per-incarnation Secret and switches volume + kid + JWK
    #    atomically guarded by metadata.resourceVersion.
    as_provider = AgentSandboxProvider.__new__(AgentSandboxProvider)
    as_provider.group = "agents.x-k8s.io"
    as_provider.version = "v1alpha1"
    as_provider.plural = "sandboxes"
    as_provider.k8s_client = MagicMock()
    initial_as_secret = build_egress_signing_secret_name("sbx-rot-2", incarnation=initial.incarnation)
    as_workload = {
        "metadata": {
            "name": "sandbox-sbx-rot-2",
            "uid": "uid-as-2",
            "resourceVersion": "77",
            "annotations": {EGRESS_SIGNING_JWK_ANNOTATION: initial.jwk_json},
        },
        "spec": {
            "podTemplate": {
                "metadata": {"annotations": {EGRESS_SIGNING_JWK_ANNOTATION: initial.jwk_json}},
                "spec": {
                    "containers": [egress_container],
                    "volumes": [
                        {
                            "name": EGRESS_SIGNING_KEY_VOLUME_NAME,
                            "secret": {"secretName": initial_as_secret, "defaultMode": 0o400},
                        }
                    ],
                },
            }
        },
        "status": {},
    }
    as_provider.get_workload = MagicMock(return_value=as_workload)
    as_provider.get_status = MagicMock(return_value={"state": "Paused"})

    as_provider.resume_sandbox("sbx-rot-2", "default")
    as_provider.k8s_client.create_secret.assert_called_once()
    as_created_secret = as_provider.k8s_client.create_secret.call_args.kwargs["body"]
    assert as_created_secret.metadata.name.startswith("opensandbox-egress-signing-sbx-rot-2-")
    assert as_created_secret.metadata.owner_references[0].name == "sandbox-sbx-rot-2"
    assert as_provider.k8s_client.patch_custom_object.call_count == 1
    as_rot_patch = as_provider.k8s_client.patch_custom_object.call_args_list[0].kwargs["body"]
    assert as_rot_patch["metadata"]["resourceVersion"] == "77"
    as_new_jwk = json.loads(as_rot_patch["metadata"]["annotations"][EGRESS_SIGNING_JWK_ANNOTATION])
    assert as_new_jwk["kid"] != initial.kid
    assert as_new_jwk["kid"].startswith("sbx.default.sbx-rot-2.")
    assert base64.b64decode(as_created_secret.data[EGRESS_SIGNING_KID_FILE]).decode("ascii") == as_new_jwk["kid"]
    assert as_rot_patch["spec"]["podTemplate"]["spec"]["volumes"][0]["secret"]["secretName"] == (
        as_created_secret.metadata.name
    )
    assert as_rot_patch["spec"]["operatingMode"] == "Running"
    as_provider.k8s_client.delete_secret.assert_called_once_with(
        namespace="default", name=initial_as_secret
    )

    # 3. Quarantined AgentSandbox fails BEFORE creating Secret or patching CR.
    as_provider.k8s_client.create_secret.reset_mock()
    as_provider.k8s_client.patch_custom_object.reset_mock()
    quarantined_egress = {
        "name": "egress",
        "image": "egress:latest",
        "env": [
            {"name": OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KEY_DIR, "value": EGRESS_SIGNING_KEY_MOUNT_PATH},
            {"name": "OPENSANDBOX_EGRESS_SCAN_DETECTION", "value": "quarantine"},
        ],
    }
    as_provider.get_workload = MagicMock(
        return_value={
            "metadata": {
                "name": "sandbox-sbx-q",
                "uid": "uid-q",
                "resourceVersion": "99",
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
    as_provider.k8s_client.create_secret.assert_not_called()
    as_provider.k8s_client.patch_custom_object.assert_not_called()


def test_concurrent_k8s_resumes_never_mismatch_private_and_public_keys():
    from copy import deepcopy

    from kubernetes.client import ApiException

    from opensandbox_server.services.egress_signing import ec_public_key_to_jwk
    from opensandbox_server.services.k8s.batchsandbox_provider import BatchSandboxProvider

    initial = generate_sidecar_signing_material("sbx-race-1", scope="default")
    initial_secret_name = build_egress_signing_secret_name(
        "sbx-race-1", incarnation=initial.incarnation
    )

    secrets_store: dict[str, dict[str, str]] = {
        initial_secret_name: {
            EGRESS_SIGNING_KEY_FILE: base64.b64encode(
                initial.private_pem.encode("ascii")
            ).decode("ascii"),
            EGRESS_SIGNING_KID_FILE: base64.b64encode(
                initial.kid.encode("ascii")
            ).decode("ascii"),
        }
    }
    workload_store = {
        "metadata": {
            "name": "sbx-race-1",
            "uid": "uid-race-1",
            "resourceVersion": "1",
            "annotations": {EGRESS_SIGNING_JWK_ANNOTATION: initial.jwk_json},
        },
        "spec": {
            "pause": True,
            "template": {
                "metadata": {"annotations": {EGRESS_SIGNING_JWK_ANNOTATION: initial.jwk_json}},
                "spec": {
                    "containers": [
                        {
                            "name": "egress",
                            "image": "egress:latest",
                            "env": [
                                {
                                    "name": OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KEY_DIR,
                                    "value": EGRESS_SIGNING_KEY_MOUNT_PATH,
                                },
                            ],
                        }
                    ],
                    "volumes": [
                        {
                            "name": EGRESS_SIGNING_KEY_VOLUME_NAME,
                            "secret": {"secretName": initial_secret_name, "defaultMode": 0o400},
                        }
                    ],
                },
            },
        },
        "status": {"phase": "Paused", "conditions": []},
    }

    class _OptimisticK8sClient:
        def create_secret(self, namespace: str, body):
            secrets_store[body.metadata.name] = dict(body.data)
            return body

        def delete_secret(self, namespace: str, name: str):
            secrets_store.pop(name, None)

        def patch_custom_object(self, *, body, **_kwargs):
            rv = (body.get("metadata") or {}).get("resourceVersion")
            if rv != workload_store["metadata"]["resourceVersion"]:
                raise ApiException(status=409, reason="Conflict")
            workload_store["metadata"]["resourceVersion"] = str(int(rv) + 1)
            workload_store["metadata"]["annotations"].update(
                body["metadata"]["annotations"]
            )
            workload_store["spec"]["pause"] = body["spec"]["pause"]
            workload_store["spec"]["template"]["spec"].update(
                deepcopy(body["spec"]["template"]["spec"])
            )
            return deepcopy(workload_store)

    # Both concurrent callers read the exact same Paused snapshot at resourceVersion="1".
    snapshot_a = deepcopy(workload_store)
    snapshot_b = deepcopy(workload_store)

    provider_a = BatchSandboxProvider.__new__(BatchSandboxProvider)
    provider_a.group = "sandbox.opensandbox.io"
    provider_a.version = "v1alpha1"
    provider_a.plural = "batchsandboxes"
    provider_a.k8s_client = _OptimisticK8sClient()
    provider_a.get_workload = MagicMock(return_value=snapshot_a)

    provider_b = BatchSandboxProvider.__new__(BatchSandboxProvider)
    provider_b.group = "sandbox.opensandbox.io"
    provider_b.version = "v1alpha1"
    provider_b.plural = "batchsandboxes"
    provider_b.k8s_client = _OptimisticK8sClient()
    provider_b.get_workload = MagicMock(return_value=snapshot_b)

    # A wins; B encounters 409 Conflict, cleans up its orphan Secret, and does not corrupt A.
    provider_a.resume_sandbox("sbx-race-1", "default")
    with pytest.raises(ValueError, match="concurrent update conflict"):
        provider_b.resume_sandbox("sbx-race-1", "default")

    # Mounted Secret (signing.key + kid) and advertised JWK all belong to the exact same keypair.
    mounted_secret = workload_store["spec"]["template"]["spec"]["volumes"][0]["secret"][
        "secretName"
    ]
    assert list(secrets_store.keys()) == [mounted_secret]
    mounted_pem = base64.b64decode(secrets_store[mounted_secret][EGRESS_SIGNING_KEY_FILE])
    mounted_kid = base64.b64decode(secrets_store[mounted_secret][EGRESS_SIGNING_KID_FILE]).decode("ascii")
    mounted_priv = load_pem_private_key(mounted_pem, password=None)
    assert isinstance(mounted_priv, ec.EllipticCurvePrivateKey)
    advertised_jwk = json.loads(
        workload_store["metadata"]["annotations"][EGRESS_SIGNING_JWK_ANNOTATION]
    )
    assert mounted_kid == advertised_jwk["kid"]
    assert ec_public_key_to_jwk(mounted_priv.public_key(), advertised_jwk["kid"]) == advertised_jwk
