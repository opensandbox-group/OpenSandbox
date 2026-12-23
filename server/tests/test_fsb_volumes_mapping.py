# pyright: reportAttributeAccessIssue=false
# protobuf-generated modules expose dynamic attributes.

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

"""Focused unit tests for OSEP-0037 Volume.pvc mapping, error mapping, and PCI stamping."""

import asyncio
from datetime import datetime, timezone
from types import SimpleNamespace
from unittest.mock import AsyncMock, Mock, patch
import uuid

from fastapi import HTTPException
import grpc
import grpc.aio
import pytest

from opensandbox_server.api.schema import (
    CreateFsbTemplateRequest,
    CreateSandboxRequest,
    ImageSpec,
    PVC,
    ResourceLimits,
    Volume,
)
from opensandbox_server.config import AppConfig, KubernetesRuntimeConfig, RuntimeConfig
from opensandbox_server.repositories.templates.sqlite import SQLiteFastSandboxTemplateRepository
from opensandbox_server.services.constants import SandboxErrorCodes
from opensandbox_server.services.fast_sandbox.cr_reader import PoolSnapshot
from opensandbox_server.services.fast_sandbox.create_mapping import (
    FSB_VOLUME_UUID_NS,
    UnsupportedFieldError,
    derive_volume_fs_uuid,
    map_create_request,
    map_template_create_request,
)
from opensandbox_server.services.fast_sandbox.fastpath_client import (
    ERROR_DOMAIN_FASTPATH,
    FastPathFailedPrecondition,
    FastPathResourceExhausted,
    REASON_VOLUME_CAPACITY_MISMATCH,
    REASON_VOLUME_IN_USE,
    REASON_VOLUME_NOT_FOUND,
    _to_fastpath_error,
)
from opensandbox_server.services.fast_sandbox.generated import fastpath_pb2 as pb2
from opensandbox_server.services.fast_sandbox.service import FastSandboxService
from opensandbox_server.services.k8s.client import K8sClient
from opensandbox_server.services.k8s.informer import WorkloadInformer
from opensandbox_server.services.templates.template_models import (
    FastSandboxTemplatePhase,
    FastSandboxTemplateRecord,
)
from opensandbox_server.services.templates.template_service import (
    FastSandboxTemplateService,
    ResolvedTemplateForCreate,
    template_to_response,
)

NOW = datetime(2026, 12, 20, 12, 0, 0, tzinfo=timezone.utc)


def _req(volumes, **overrides):
    payload = {
        "image": ImageSpec(uri="python:3.11"),
        "entrypoint": ["sleep", "infinity"],
        "timeout": 3600,
        "resource_limits": ResourceLimits(root={"cpu": "500m"}),
        "volumes": volumes,
    }
    payload.update(overrides)
    return CreateSandboxRequest(**payload)


def _encode_varint(value: int) -> bytes:
    out = bytearray()
    while True:
        byte = value & 0x7F
        value >>= 7
        if value:
            out.append(byte | 0x80)
        else:
            out.append(byte)
            return bytes(out)


def _encode_ld_field(field_num: int, payload: bytes) -> bytes:
    return _encode_varint((field_num << 3) | 2) + _encode_varint(len(payload)) + payload


def _make_error_info_rpc_error(code: grpc.StatusCode, details: str, domain: str, reason: str):
    error_info = _encode_ld_field(1, reason.encode("utf-8")) + _encode_ld_field(
        2, domain.encode("utf-8")
    )
    any_msg = _encode_ld_field(1, b"type.googleapis.com/google.rpc.ErrorInfo") + _encode_ld_field(
        2, error_info
    )
    status_msg = _encode_ld_field(3, any_msg)

    class _FakeRpcError(grpc.RpcError):
        def code(self):
            return code

        def details(self):
            return details

        def trailing_metadata(self):
            return (("grpc-status-details-bin", status_msg),)

    return _FakeRpcError()


def test_schema_allows_template_id_with_volumes():
    req = CreateSandboxRequest(
        templateId="tpl-123",
        timeout=600,
        volumes=[
            Volume(
                name="ws",
                pvc=PVC(claimName="ws-claim"),
                mountPath="/workspace",
            )
        ],
    )
    assert req.template_id == "tpl-123"
    assert req.volumes is not None and len(req.volumes) == 1

    mapped = map_template_create_request(
        req,
        sandbox_id="fsb-1",
        namespace="ns-1",
        image_ref="oci://registry.example.com/tpl@sha256:abc",
        entrypoint=["tail", "-f", "/dev/null"],
        now=NOW,
        pool_runtime="firecracker",
        pool_volumes_enabled=True,
    )
    assert len(mapped.volumes) == 1
    assert mapped.volumes[0].claim_name == "ws-claim"


def test_uuidv5_derivation_is_deterministic():
    expected = str(uuid.uuid5(FSB_VOLUME_UUID_NS, "ns-alpha/claim-a"))
    assert derive_volume_fs_uuid("ns-alpha", "claim-a") == expected
    assert derive_volume_fs_uuid("ns-beta", "claim-a") != expected


def test_same_claim_deduplicates_mounts_and_combines_read_only():
    req = _req(
        [
            Volume(
                name="ws-src",
                pvc=PVC(claimName="shared-ws", storage="4Gi", storageClass="fsb-blk-sync"),
                mountPath="/mnt/src",
                subPath="src",
                readOnly=True,
            ),
            Volume(
                name="ws-out",
                pvc=PVC(claimName="shared-ws", storageClass="fsb-blk-sync"),
                mountPath="/mnt/out",
                subPath="out",
                readOnly=False,
            ),
        ]
    )
    mapped = map_create_request(
        req,
        "fsb-1",
        "ns-1",
        now=NOW,
        pool_runtime="firecracker",
        pool_volumes_enabled=True,
    )
    assert len(mapped.volumes) == 1
    vol = mapped.volumes[0]
    assert vol.name == "ws-src"
    assert vol.claim_name == "shared-ws"
    assert vol.fs_uuid == derive_volume_fs_uuid("ns-1", "shared-ws")
    assert vol.size_bytes == 4 * 1024 * 1024 * 1024
    assert vol.cache_mode == pb2.VOLUME_CACHE_WRITEBACK
    assert vol.read_only is False
    assert [(m.mount_path, m.sub_path, m.read_only) for m in vol.mounts] == [
        ("/mnt/src", "src", True),
        ("/mnt/out", "out", False),
    ]


@pytest.mark.parametrize(
    "second_pvc",
    [
        PVC(claimName="shared-ws", createIfNotExists=False),
        PVC(claimName="shared-ws", deleteOnSandboxTermination=True),
        PVC(claimName="shared-ws", storageClass="fsb-blk-sync"),
    ],
)
def test_same_claim_conflicting_flags_rejected(second_pvc):
    req = _req(
        [
            Volume(name="v1", pvc=PVC(claimName="shared-ws"), mountPath="/mnt/a"),
            Volume(name="v2", pvc=second_pvc, mountPath="/mnt/b"),
        ]
    )
    with pytest.raises(UnsupportedFieldError) as exc_info:
        map_create_request(
            req,
            "fsb-1",
            "ns-1",
            now=NOW,
            pool_runtime="firecracker",
            pool_volumes_enabled=True,
        )
    assert exc_info.value.code == SandboxErrorCodes.INVALID_PARAMETER


@pytest.mark.parametrize(
    "storage_class,expected_mode",
    [
        (None, pb2.VOLUME_CACHE_UNSAFE),
        ("", pb2.VOLUME_CACHE_UNSAFE),
        ("fsb-blk", pb2.VOLUME_CACHE_UNSAFE),
        ("fsb-blk-sync", pb2.VOLUME_CACHE_WRITEBACK),
    ],
)
def test_storage_class_cache_mode_mapping(storage_class, expected_mode):
    req = _req(
        [
            Volume(
                name="v1",
                pvc=PVC(claimName="claim-1", storageClass=storage_class),
                mountPath="/mnt/data",
            )
        ]
    )
    mapped = map_create_request(
        req,
        "fsb-1",
        "ns-1",
        now=NOW,
        pool_runtime="firecracker",
        pool_volumes_enabled=True,
    )
    assert mapped.volumes[0].cache_mode == expected_mode


def test_invalid_storage_class_and_access_modes_rejected():
    for pvc, read_only in (
        (PVC(claimName="c1", storageClass="gp3"), False),
        (PVC(claimName="c1", accessModes=["ReadWriteMany"]), False),
        (PVC(claimName="c1", accessModes=["ReadOnlyMany"]), False),
    ):
        with pytest.raises(UnsupportedFieldError) as exc_info:
            map_create_request(
                _req([Volume(name="v1", pvc=pvc, mountPath="/data", readOnly=read_only)]),
                "fsb-1",
                "ns-1",
                now=NOW,
                pool_runtime="firecracker",
                pool_volumes_enabled=True,
            )
        assert exc_info.value.code == SandboxErrorCodes.INVALID_PARAMETER


@pytest.mark.parametrize(
    "bad_mount",
    [
        "/",
        "//",
        "///",
        "/proc",
        "//proc",
        "/proc/1",
        "/sys/fs",
        "/dev/shm",
        "/run",
        "/opt/opensandbox/bin",
        "//opt/opensandbox/bin",
        "/.fast/volumes",
        "//.fast/volumes",
    ],
)
def test_reserved_and_root_mount_paths_rejected(bad_mount):
    req = _req([Volume(name="v1", pvc=PVC(claimName="c1"), mountPath=bad_mount)])
    with pytest.raises(UnsupportedFieldError):
        map_create_request(
            req,
            "fsb-1",
            "ns-1",
            now=NOW,
            pool_runtime="firecracker",
            pool_volumes_enabled=True,
        )


def test_subpath_traversal_and_duplicate_mount_rejected():
    for vols in (
        [Volume(name="v1", pvc=PVC(claimName="c1"), mountPath="/data", subPath="../escape")],
        [Volume(name="v1", pvc=PVC(claimName="c1"), mountPath="/data", subPath="/abs")],
        [
            Volume(name="v1", pvc=PVC(claimName="c1"), mountPath="/data/"),
            Volume(name="v2", pvc=PVC(claimName="c2"), mountPath="/data"),
        ],
        [
            Volume(name="v1", pvc=PVC(claimName="c1"), mountPath="/data"),
            Volume(name="v2", pvc=PVC(claimName="c2"), mountPath="//data"),
        ],
    ):
        with pytest.raises(UnsupportedFieldError):
            map_create_request(
                _req(vols),
                "fsb-1",
                "ns-1",
                now=NOW,
                pool_runtime="firecracker",
                pool_volumes_enabled=True,
            )


def test_duplicate_volume_name_across_distinct_claims_rejected():
    req = _req(
        [
            Volume(name="same-name", pvc=PVC(claimName="c1"), mountPath="/mnt/a"),
            Volume(name="same-name", pvc=PVC(claimName="c2"), mountPath="/mnt/b"),
        ]
    )
    with pytest.raises(UnsupportedFieldError) as exc_info:
        map_create_request(
            req,
            "fsb-1",
            "ns-1",
            now=NOW,
            pool_runtime="firecracker",
            pool_volumes_enabled=True,
        )
    assert exc_info.value.code == SandboxErrorCodes.DUPLICATE_VOLUME_NAME


def test_same_claim_size_and_rox_conflicts_and_size_promotion():
    with pytest.raises(UnsupportedFieldError) as exc_info:
        map_create_request(
            _req(
                [
                    Volume(name="v1", pvc=PVC(claimName="c1", storage="2Gi"), mountPath="/mnt/a"),
                    Volume(name="v2", pvc=PVC(claimName="c1", storage="4Gi"), mountPath="/mnt/b"),
                ]
            ),
            "fsb-1",
            "ns-1",
            now=NOW,
            pool_runtime="firecracker",
            pool_volumes_enabled=True,
        )
    assert exc_info.value.code == SandboxErrorCodes.VOLUME_CAPACITY_MISMATCH

    promoted = map_create_request(
        _req(
            [
                Volume(name="v1", pvc=PVC(claimName="c1"), mountPath="/mnt/a"),
                Volume(name="v2", pvc=PVC(claimName="c1", storage="3Gi"), mountPath="/mnt/b"),
            ]
        ),
        "fsb-1",
        "ns-1",
        now=NOW,
        pool_runtime="firecracker",
        pool_volumes_enabled=True,
    )
    assert promoted.volumes[0].size_bytes == 3 * 1024 * 1024 * 1024

    with pytest.raises(UnsupportedFieldError) as exc_info:
        map_create_request(
            _req(
                [
                    Volume(
                        name="v1",
                        pvc=PVC(claimName="c1", accessModes=["ReadOnlyMany"]),
                        mountPath="/mnt/a",
                        readOnly=True,
                    ),
                    Volume(
                        name="v2",
                        pvc=PVC(claimName="c1"),
                        mountPath="/mnt/b",
                        readOnly=False,
                    ),
                ]
            ),
            "fsb-1",
            "ns-1",
            now=NOW,
            pool_runtime="firecracker",
            pool_volumes_enabled=True,
        )
    assert exc_info.value.code == SandboxErrorCodes.INVALID_PARAMETER


@pytest.mark.parametrize("sizes", [(None, "2Gi"), ("2Gi", None)])
def test_unused_default_size_is_not_validated(sizes):
    volumes = [
        Volume(name=f"v{i}", pvc=PVC(claimName="c1", storage=size), mountPath=f"/mnt/v{i}")
        for i, size in enumerate(sizes)
    ]
    created = map_create_request(
        _req(volumes),
        "fsb-1",
        "ns-1",
        now=NOW,
        pool_runtime="firecracker",
        pool_volumes_enabled=True,
        volume_default_size="1G",
    )
    assert [volume.size_bytes for volume in created.volumes] == [2 * 1024 * 1024 * 1024]


def test_invalid_default_size_is_rejected_when_used():
    with pytest.raises(UnsupportedFieldError, match="'1G' must be a whole MiB multiple"):
        map_create_request(
            _req([Volume(name="v1", pvc=PVC(claimName="c1"), mountPath="/mnt/a")]),
            "fsb-1",
            "ns-1",
            now=NOW,
            pool_runtime="firecracker",
            pool_volumes_enabled=True,
            volume_default_size="1G",
        )


def test_eight_drive_cap_enforced():
    vols = [
        Volume(name=f"v{i}", pvc=PVC(claimName=f"claim-{i}"), mountPath=f"/mnt/v{i}")
        for i in range(9)
    ]
    with pytest.raises(UnsupportedFieldError, match="maximum is 8"):
        map_create_request(
            _req(vols),
            "fsb-1",
            "ns-1",
            now=NOW,
            pool_runtime="firecracker",
            pool_volumes_enabled=True,
        )


@pytest.mark.parametrize("bad_size", ["32Mi", "1025Gi", "2Ti", "65537Ki", "100.5Mi"])
def test_storage_bounds_and_mib_alignment_enforced(bad_size):
    req = _req(
        [Volume(name="v1", pvc=PVC(claimName="c1", storage=bad_size), mountPath="/data")]
    )
    with pytest.raises(UnsupportedFieldError) as exc_info:
        map_create_request(
            req,
            "fsb-1",
            "ns-1",
            now=NOW,
            pool_runtime="firecracker",
            pool_volumes_enabled=True,
        )
    assert exc_info.value.code == SandboxErrorCodes.VOLUME_CAPACITY_MISMATCH


def test_storage_accepts_exact_1024gi_cap():
    req = _req(
        [Volume(name="v1", pvc=PVC(claimName="c1", storage="1024Gi"), mountPath="/data")]
    )
    mapped = map_create_request(
        req,
        "fsb-1",
        "ns-1",
        now=NOW,
        pool_runtime="firecracker",
        pool_volumes_enabled=True,
    )
    assert mapped.volumes[0].size_bytes == 1024 * 1024 * 1024 * 1024


def test_full_snapshot_restore_rejects_volumes():
    req = CreateSandboxRequest(
        entrypoint=["sleep", "infinity"],
        timeout=3600,
        snapshotId="11111111-2222-4333-8444-555555555555",
        volumes=[Volume(name="v1", pvc=PVC(claimName="c1"), mountPath="/data")],
    )
    req.image = ImageSpec(uri="python:3.11")
    req._resolved_snapshot_runtime_envs = {}
    with pytest.raises(UnsupportedFieldError) as exc_info:
        map_create_request(
            req,
            "fsb-1",
            "ns-1",
            now=NOW,
            pool_runtime="firecracker",
            pool_volumes_enabled=True,
        )
    assert exc_info.value.code == SandboxErrorCodes.FSB_UNSUPPORTED


def test_pool_capability_gate_rejects_non_firecracker_or_disabled_pool():
    req = _req([Volume(name="v1", pvc=PVC(claimName="c1"), mountPath="/data")])
    for runtime, enabled in (("container", True), ("firecracker", False), ("", False)):
        with pytest.raises(UnsupportedFieldError) as exc_info:
            map_create_request(
                req,
                "fsb-1",
                "ns-1",
                now=NOW,
                pool_runtime=runtime,
                pool_volumes_enabled=enabled,
            )
        assert exc_info.value.code == SandboxErrorCodes.FSB_UNSUPPORTED


@pytest.mark.parametrize(
    "grpc_code,reason,expected_status,expected_code",
    [
        (grpc.StatusCode.ALREADY_EXISTS, REASON_VOLUME_IN_USE, 409, SandboxErrorCodes.VOLUME_IN_USE),
        (
            grpc.StatusCode.INVALID_ARGUMENT,
            REASON_VOLUME_CAPACITY_MISMATCH,
            400,
            SandboxErrorCodes.VOLUME_CAPACITY_MISMATCH,
        ),
        (
            grpc.StatusCode.NOT_FOUND,
            REASON_VOLUME_NOT_FOUND,
            404,
            SandboxErrorCodes.PVC_VOLUME_NOT_FOUND,
        ),
    ],
)
def test_grpc_error_info_maps_to_volume_http_errors(
    grpc_code, reason, expected_status, expected_code
):
    rpc_exc = _make_error_info_rpc_error(grpc_code, f"detail-{reason}", ERROR_DOMAIN_FASTPATH, reason)
    fp_exc = _to_fastpath_error(rpc_exc)
    assert fp_exc.error_domain == ERROR_DOMAIN_FASTPATH
    assert fp_exc.error_reason == reason

    config = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="execd:test"),
        kubernetes=KubernetesRuntimeConfig(),
    )
    svc = FastSandboxService(config)
    http_exc = svc._fastpath_http_error(fp_exc)
    assert http_exc.status_code == expected_status
    assert http_exc.detail["code"] == expected_code


@pytest.mark.parametrize(
    "grpc_code,reason,expected_status,expected_code",
    [
        (grpc.StatusCode.ALREADY_EXISTS, REASON_VOLUME_IN_USE, 409, SandboxErrorCodes.VOLUME_IN_USE),
        (
            grpc.StatusCode.INVALID_ARGUMENT,
            REASON_VOLUME_CAPACITY_MISMATCH,
            400,
            SandboxErrorCodes.VOLUME_CAPACITY_MISMATCH,
        ),
        (
            grpc.StatusCode.NOT_FOUND,
            REASON_VOLUME_NOT_FOUND,
            404,
            SandboxErrorCodes.PVC_VOLUME_NOT_FOUND,
        ),
    ],
)
def test_grpc_aio_metadata_error_info_maps_to_volume_http_errors(
    grpc_code, reason, expected_status, expected_code
):
    error_info = _encode_ld_field(1, reason.encode("utf-8")) + _encode_ld_field(
        2, ERROR_DOMAIN_FASTPATH.encode("utf-8")
    )
    any_msg = _encode_ld_field(1, b"type.googleapis.com/google.rpc.ErrorInfo") + _encode_ld_field(
        2, error_info
    )
    status_msg = _encode_ld_field(3, any_msg)
    aio_exc = grpc.aio.AioRpcError(
        code=grpc_code,
        initial_metadata=grpc.aio.Metadata(),
        trailing_metadata=grpc.aio.Metadata(("grpc-status-details-bin", status_msg)),
        details=f"detail-{reason}",
    )
    fp_exc = _to_fastpath_error(aio_exc)
    assert fp_exc.error_domain == ERROR_DOMAIN_FASTPATH
    assert fp_exc.error_reason == reason

    config = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="execd:test"),
        kubernetes=KubernetesRuntimeConfig(),
    )
    svc = FastSandboxService(config)
    http_exc = svc._fastpath_http_error(fp_exc)
    assert http_exc.status_code == expected_status
    assert http_exc.detail["code"] == expected_code


@pytest.mark.parametrize("fmt", ["overlaybd", "native"])
@pytest.mark.parametrize("pci_enabled", [False, True])
def test_template_service_stamps_pci_annotation(monkeypatch, fmt, pci_enabled):
    monkeypatch.setattr(WorkloadInformer, "start", lambda self: None)
    with patch.object(K8sClient, "_load_config"):
        k8s = K8sClient(KubernetesRuntimeConfig())
    config = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="execd:test"),
        kubernetes=KubernetesRuntimeConfig(
            namespace="ns-1",
            template_s3_publish_secret="s3-secret",
            template_oci_publish_secret="oci-secret",
            template_pci_enabled=pci_enabled,
        ),
    )
    svc = FastSandboxTemplateService(config, repository=lambda: None, k8s_client=k8s)
    record = FastSandboxTemplateRecord(
        template_id="tpl-1",
        crd_name="tpl-1",
        namespace="ns-1",
        spec={
            "image": "python:3.11",
            "publish": "oci://reg.example.com/tpl:1" if fmt == "overlaybd" else "s3://bucket/tpl-1",
            "format": fmt,
        },
        phase=FastSandboxTemplatePhase.PENDING,
        created_at=NOW,
        updated_at=NOW,
    )
    crd = svc._build_crd(record)
    annotations = crd["metadata"].get("annotations") or {}
    if pci_enabled:
        assert annotations.get("sandbox.fast.io/pci-enabled") == "true"
    else:
        assert "sandbox.fast.io/pci-enabled" not in annotations


@pytest.mark.parametrize("pci_enabled", [False, True])
def test_template_create_persists_pci_flag_and_resolves_for_create(tmp_path, pci_enabled):
    repo = SQLiteFastSandboxTemplateRepository(tmp_path / "templates.db")
    k8s = Mock()
    k8s.watch_custom_objects.return_value = Mock()
    config = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="execd:test"),
        kubernetes=KubernetesRuntimeConfig(
            namespace="ns-1",
            template_s3_publish_secret="s3-secret",
            template_pci_enabled=pci_enabled,
        ),
    )
    svc = FastSandboxTemplateService(config, repository=repo, k8s_client=k8s)
    record = svc.create_template(
        CreateFsbTemplateRequest(
            image="python:3.11",
            publish="s3://bucket/tpl",
            format="native",
        )
    )
    assert record.spec["pciEnabled"] is pci_enabled
    created_crd = k8s.create_custom_object.call_args.args[4]
    annotations = created_crd["metadata"].get("annotations") or {}
    if pci_enabled:
        assert annotations.get("sandbox.fast.io/pci-enabled") == "true"
    else:
        assert "sandbox.fast.io/pci-enabled" not in annotations
    # Public template response must not expose internal pciEnabled flag.
    assert not hasattr(template_to_response(record), "pci_enabled")

    repo.update_status(
        record.template_id,
        "ns-1",
        phase=FastSandboxTemplatePhase.SUCCEEDED,
        manifest_ref=None,
        message=None,
    )
    resolved = svc.resolve_template_for_create(record.template_id)
    assert resolved.pci_enabled is pci_enabled

    # Pre-existing catalog rows without pciEnabled resolve as None (unknown) so
    # pre-upgrade PCI templates are not falsely rejected at preflight.
    legacy_row = FastSandboxTemplateRecord(
        template_id="tpl-pre-field",
        crd_name="tpl-pre-field",
        namespace="ns-1",
        spec={"image": "python:3.11", "publish": "s3://bucket/legacy", "format": "native"},
        phase=FastSandboxTemplatePhase.SUCCEEDED,
        created_at=NOW,
        updated_at=NOW,
    )
    repo.create(legacy_row)
    assert svc.resolve_template_for_create("tpl-pre-field").pci_enabled is None
    repo.close()


def test_map_template_create_rejects_legacy_mmio_template_with_volumes():
    req = CreateSandboxRequest(
        template_id="tpl-mmio",
        timeout=3600,
        volumes=[Volume(name="work", pvc=PVC(claim_name="data-a"), mount_path="/workspace")],
    )
    with pytest.raises(UnsupportedFieldError) as exc_info:
        map_template_create_request(
            req,
            sandbox_id="sbx-mmio",
            namespace="ns-1",
            image_ref="tpl-mmio",
            entrypoint=["sleep", "infinity"],
            now=NOW,
            pool_runtime="firecracker",
            pool_volumes_enabled=True,
            template_pci_enabled=False,
        )
    assert exc_info.value.status_code == 400
    assert exc_info.value.code == SandboxErrorCodes.FSB_UNSUPPORTED
    assert "VirtIO-PCI" in str(exc_info.value)

    # Legacy MMIO template without volumes still succeeds.
    volumeless = CreateSandboxRequest(template_id="tpl-mmio", timeout=3600)
    mapped_volumeless = map_template_create_request(
        volumeless,
        sandbox_id="sbx-mmio-ok",
        namespace="ns-1",
        image_ref="tpl-mmio",
        entrypoint=["sleep", "infinity"],
        now=NOW,
        pool_runtime="firecracker",
        pool_volumes_enabled=True,
        template_pci_enabled=False,
    )
    assert len(mapped_volumeless.volumes) == 0

    # PCI-enabled template and unknown (pre-field) template with volumes pass preflight.
    for pci_state in (True, None):
        mapped = map_template_create_request(
            req,
            sandbox_id=f"sbx-pci-{pci_state}",
            namespace="ns-1",
            image_ref="tpl-pci",
            entrypoint=["sleep", "infinity"],
            now=NOW,
            pool_runtime="firecracker",
            pool_volumes_enabled=True,
            template_pci_enabled=pci_state,
        )
        assert len(mapped.volumes) == 1


def test_fsb_service_create_sandbox_rejects_legacy_mmio_template_before_fastpath():
    config = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="execd:test"),
        kubernetes=KubernetesRuntimeConfig(namespace="ns-1", fastpath_resource_pool="pool-a"),
    )
    svc = FastSandboxService(config)
    pool_snap = PoolSnapshot(
        name="pool-a",
        namespace="ns-1",
        resources={"cpu": "1", "memory": "512Mi"},
        is_resource_aware=False,
        action_handlers=("egress",),
        runtime="firecracker",
        volumes_enabled=True,
    )
    svc._pool_reader = SimpleNamespace(
        get_cached=lambda ns, name: pool_snap,
        get=lambda ns, name: pool_snap,
    )  # type: ignore[assignment]
    fastpath_mock = AsyncMock()
    svc._fastpath_client = fastpath_mock  # type: ignore[assignment]
    tpl_svc = Mock()
    tpl_svc.resolve_template_for_create.return_value = ResolvedTemplateForCreate(
        image_ref="tpl-mmio",
        entrypoint=["sleep", "infinity"],
        machine={"cpu": "1", "memory": "512Mi"},
        source_image="python:3.11",
        resource_limits=None,
        pci_enabled=False,
    )
    svc._template_service = tpl_svc

    req = CreateSandboxRequest(
        template_id="tpl-mmio",
        timeout=3600,
        volumes=[Volume(name="work", pvc=PVC(claim_name="data-a"), mount_path="/workspace")],
    )
    with pytest.raises(HTTPException) as exc_info:
        asyncio.run(svc.create_sandbox(req))

    assert exc_info.value.status_code == 400
    assert exc_info.value.detail["code"] == SandboxErrorCodes.FSB_UNSUPPORTED
    fastpath_mock.create_sandbox_async.assert_not_called()


@pytest.mark.parametrize(
    "fp_exc",
    [
        FastPathResourceExhausted(
            "RESOURCE_EXHAUSTED",
            "all Fastlet candidates rejected admission: PROFILE_MISMATCH: "
            "incompatible artifact: volume attachments require a VirtIO-PCI enabled template",
        ),
        FastPathFailedPrecondition(
            "FAILED_PRECONDITION",
            "required affinity Fastlet incompatible: PROFILE_MISMATCH: "
            "volume attachments require a VirtIO-PCI enabled template",
        ),
        FastPathResourceExhausted(
            "RESOURCE_EXHAUSTED",
            "all Fastlet candidates rejected admission: "
            "volume attachments are not supported on Full snapshot restore",
        ),
    ],
)
def test_fastpath_volume_boot_incompatible_error_maps_to_400_fsb_unsupported(fp_exc):
    config = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="execd:test"),
        kubernetes=KubernetesRuntimeConfig(),
    )
    svc = FastSandboxService(config)
    http_exc = svc._fastpath_http_error(fp_exc)
    assert http_exc.status_code == 400
    assert http_exc.detail["code"] == SandboxErrorCodes.FSB_UNSUPPORTED


def test_fastpath_ordinary_resource_exhausted_still_maps_to_429():
    config = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="execd:test"),
        kubernetes=KubernetesRuntimeConfig(),
    )
    svc = FastSandboxService(config)
    http_exc = svc._fastpath_http_error(
        FastPathResourceExhausted("RESOURCE_EXHAUSTED", "no fastlet candidates available")
    )
    assert http_exc.status_code == 429
    assert http_exc.detail["code"] == SandboxErrorCodes.FSB_API_ERROR
