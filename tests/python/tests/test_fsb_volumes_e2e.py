#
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
#
"""OSEP-0037 multi-backend E2E acceptance suite for Fast Sandbox virtio-blk volumes.

Drives the public Python SDK against a live Fast Sandbox cluster with
``runtime.volumeStore.enabled=true`` across all three storage tiers:
  - Tier 1: single-node/CI ``posix`` (XFS/ext4)
  - Tier 2: bare-metal KVM multi-node ``nfs4`` (vers=4.0 and vers=4.1+)
  - Tier 3: bare-metal KVM multi-node ``juicefs`` (host systemd CE/EE)

Requires ``VOLUME_STORE=1 integration-env.sh up`` and is driven by
``integration-env.sh volumes-e2e`` (or directly with the
``OPENSANDBOX_TEST_FSB_VOLUME_*`` env vars). Skipped otherwise and excluded
from the default ``make test`` run.
"""

from __future__ import annotations

import asyncio
import json
import logging
import os
import shlex
import shutil
import subprocess
import time
import uuid
from datetime import timedelta
from pathlib import Path

import pytest
from opensandbox.config import ConnectionConfig
from opensandbox.exceptions import SandboxApiException
from opensandbox.manager import SandboxManager
from opensandbox.models.sandboxes import PVC, Volume
from opensandbox.sandbox import Sandbox

logger = logging.getLogger(__name__)

FSB_VOLUMES_ENABLED = os.getenv("OPENSANDBOX_TEST_FSB_VOLUMES", "") == "1"
OVERLAYBD_TEMPLATE_ID = os.getenv(
    "OPENSANDBOX_TEST_FSB_VOLUME_OVERLAYBD_TEMPLATE_ID", ""
).strip()
NATIVE_TEMPLATE_ID = os.getenv(
    "OPENSANDBOX_TEST_FSB_VOLUME_NATIVE_TEMPLATE_ID", ""
).strip()
LEGACY_TEMPLATE_ID = os.getenv(
    "OPENSANDBOX_TEST_FSB_VOLUME_LEGACY_TEMPLATE_ID", ""
).strip()

VOLUME_BACKEND = os.getenv("OPENSANDBOX_TEST_FSB_VOLUME_BACKEND", "auto").strip()
VOLUME_MULTINODE = os.getenv("OPENSANDBOX_TEST_FSB_VOLUME_MULTINODE", "0") == "1"
VOLUME_STORE_PATH = os.getenv("OPENSANDBOX_TEST_FSB_VOLUME_STORE_PATH", "").strip()
VOLUME_KUBE_NS = os.getenv(
    "OPENSANDBOX_TEST_FSB_VOLUME_KUBE_NS", "opensandbox-dataplane"
).strip()
VOLUME_POOL_NAME = os.getenv("OPENSANDBOX_TEST_FSB_VOLUME_POOL", "").strip()
SMALL_FILE_COUNT = int(os.getenv("OPENSANDBOX_TEST_FSB_VOLUME_SMALL_FILE_COUNT", "5000"))

FSB_DOMAIN = os.getenv("OPENSANDBOX_TEST_DOMAIN", "127.0.0.1:18080")
FSB_PROTOCOL = os.getenv("OPENSANDBOX_TEST_PROTOCOL", "http")
FSB_API_KEY = os.getenv("OPENSANDBOX_TEST_API_KEY", "fast-sandbox-env")
FSB_SECURE_ACCESS = (
    os.getenv("OPENSANDBOX_TEST_FSB_SECURE_ACCESS", "true").strip().lower()
    in {"1", "true", "yes", "on"}
)

PRIMARY_PCI_TEMPLATE_ID = OVERLAYBD_TEMPLATE_ID or NATIVE_TEMPLATE_ID
SECONDARY_PCI_TEMPLATE_ID = (
    NATIVE_TEMPLATE_ID
    if OVERLAYBD_TEMPLATE_ID and NATIVE_TEMPLATE_ID
    else PRIMARY_PCI_TEMPLATE_ID
)

PCI_TEMPLATE_PARAMS: list[tuple[str, str]] = []
if OVERLAYBD_TEMPLATE_ID:
    PCI_TEMPLATE_PARAMS.append(("overlaybd", OVERLAYBD_TEMPLATE_ID))
if NATIVE_TEMPLATE_ID:
    PCI_TEMPLATE_PARAMS.append(("native", NATIVE_TEMPLATE_ID))

RUN_ID = uuid.uuid4().hex[:8]

COLD_READY_TIMEOUT = timedelta(minutes=15)
WARM_READY_TIMEOUT = timedelta(minutes=5)

pytestmark = pytest.mark.skipif(
    not FSB_VOLUMES_ENABLED or not PRIMARY_PCI_TEMPLATE_ID,
    reason="requires the fsb integration environment with VOLUME_STORE=1 "
    "(OPENSANDBOX_TEST_FSB_VOLUMES=1 + PCI template ID)",
)


def _claim(label: str) -> str:
    """Return a unique, DNS-label-safe claimName scoped to this test run."""
    clean = "".join(ch if ch.isalnum() or ch == "-" else "-" for ch in label.lower()).strip("-")
    return f"vol-{RUN_ID}-{clean}"[:63].rstrip("-")


def _connection_config() -> ConnectionConfig:
    return ConnectionConfig(
        domain=FSB_DOMAIN,
        protocol=FSB_PROTOCOL,
        api_key=FSB_API_KEY,
        request_timeout=timedelta(seconds=120),
    )


async def _wait_until(operation, timeout: timedelta, description: str):
    """Poll ``operation`` until it returns truthy (callable, not coroutine)."""
    deadline = time.monotonic() + timeout.total_seconds()
    start = time.monotonic()
    last = None
    while time.monotonic() < deadline:
        result = operation()
        if asyncio.iscoroutine(result):
            result = await result
        last = result
        if result:
            logger.info(
                "[wait] %s: satisfied (%.1fs)",
                description,
                time.monotonic() - start,
            )
            return result
        await asyncio.sleep(2)
    raise AssertionError(
        f"timed out after {timeout} waiting for {description}: {last!r}"
    )


async def _state_is(manager: SandboxManager, sandbox_id: str, state: str) -> bool:
    try:
        info = await manager.get_sandbox_info(sandbox_id)
    except SandboxApiException as exc:
        if exc.status_code == 404:
            return False
        raise
    return info is not None and info.status.state == state


async def _kill_and_wait_gone(
    manager: SandboxManager, sandbox_id: str, *, wait_timeout: timedelta = timedelta(minutes=2)
) -> None:
    try:
        await manager.kill_sandbox(sandbox_id)
    except SandboxApiException as exc:
        if exc.status_code != 404:
            logger.warning("cleanup: kill %s failed: %s", sandbox_id, exc)
    except Exception as exc:  # noqa: BLE001 - cleanup must never mask failures
        logger.warning("cleanup: kill %s failed: %s", sandbox_id, exc)
    finally:

        async def _gone() -> bool:
            try:
                await manager.get_sandbox_info(sandbox_id)
                return False
            except SandboxApiException as exc:
                return exc.status_code == 404

        await _wait_until(_gone, wait_timeout, f"sandbox {sandbox_id} deleted")


async def _run_ok(sandbox: Sandbox, command: str) -> str:
    result = await sandbox.commands.run(command)
    stdout = "".join(item.text for item in result.logs.stdout)
    stderr = "".join(item.text for item in result.logs.stderr)
    assert result.error is None, (
        f"command failed: {command!r}\nerror={result.error}\nstdout={stdout}\nstderr={stderr}"
    )
    return stdout


def _kubectl_available() -> bool:
    return bool(shutil.which("kubectl") and VOLUME_KUBE_NS)


def _kubectl(*args: str, check: bool = True) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        ["kubectl", *args],
        check=check,
        capture_output=True,
        text=True,
    )


def _sandbox_node_and_fastlet(sandbox_id: str) -> tuple[str, str]:
    """Return ``(node_name, fastlet_pod_name)`` for a live Sandbox CR."""
    proc = _kubectl(
        "-n",
        VOLUME_KUBE_NS,
        "get",
        "sandbox",
        sandbox_id,
        "-o",
        "json",
        check=False,
    )
    if proc.returncode != 0 or not proc.stdout.strip():
        return "", ""
    doc = json.loads(proc.stdout)
    status = doc.get("status") or {}
    placement = status.get("placement") or {}
    runtime = status.get("runtime") or {}
    assigned_pod = (
        placement.get("fastletName")
        or status.get("assignedPod")
        or runtime.get("fastletName")
        or (doc.get("metadata") or {}).get("annotations", {}).get("fast-sandbox.io/assigned-pod")
        or ""
    )
    node_name = status.get("nodeName") or runtime.get("nodeName") or ""
    if assigned_pod and not node_name:
        pod_proc = _kubectl(
            "-n",
            VOLUME_KUBE_NS,
            "get",
            "pod",
            assigned_pod,
            "-o",
            "jsonpath={.spec.nodeName}",
            check=False,
        )
        if pod_proc.returncode == 0:
            node_name = pod_proc.stdout.strip()
    return node_name, assigned_pod


def _maybe_e2fsck_claim(claim_name: str) -> None:
    """Run read-only ``e2fsck -fn`` on the claim's backing disk.ext4 when accessible."""
    if not VOLUME_STORE_PATH or not shutil.which("e2fsck"):
        return
    disk_path = Path(VOLUME_STORE_PATH) / "claims" / VOLUME_KUBE_NS / claim_name / "disk.ext4"
    if not disk_path.is_file():
        logger.info("e2fsck: %s not present locally; skipping host fsck check", disk_path)
        return
    proc = subprocess.run(
        ["e2fsck", "-fn", str(disk_path)],
        capture_output=True,
        text=True,
    )
    assert proc.returncode == 0, (
        f"e2fsck -fn {disk_path} failed (rc={proc.returncode}):\n"
        f"stdout={proc.stdout}\nstderr={proc.stderr}"
    )
    logger.info("e2fsck -fn %s: clean", disk_path)


def _read_claim_meta(claim_name: str) -> dict | None:
    if not VOLUME_STORE_PATH:
        return None
    meta_path = Path(VOLUME_STORE_PATH) / "claims" / VOLUME_KUBE_NS / claim_name / "meta.json"
    if not meta_path.is_file():
        return None
    try:
        return json.loads(meta_path.read_text(encoding="utf-8"))
    except Exception:  # noqa: BLE001
        return None


def _log_claim_recovery_diagnostics(
    claim_name: str,
    *,
    previous_sandbox_id: str,
    fastlet_pod: str,
) -> None:
    """Capture claim meta.json and owning fastlet logs immediately on failure.

    Later tests (e.g. test_12 fastlet crash recovery) may terminate the fastlet
    Pod before the end-of-suite dump runs, erasing the quiesce log line that
    explained why ``needsRecovery`` was set.
    """
    logger.error(
        "[diag] claim=%s meta.json=%r (prev_sandbox=%s fastlet_pod=%s)",
        claim_name,
        _read_claim_meta(claim_name),
        previous_sandbox_id,
        fastlet_pod or "<unknown>",
    )
    if not fastlet_pod or not _kubectl_available():
        return
    proc = _kubectl(
        "-n",
        VOLUME_KUBE_NS,
        "logs",
        fastlet_pod,
        "-c",
        "fastlet",
        "--tail=300",
        check=False,
    )
    if proc.returncode != 0:
        logger.error(
            "[diag] failed to fetch logs for fastlet pod %s (rc=%d): %s",
            fastlet_pod,
            proc.returncode,
            proc.stderr.strip(),
        )
        return
    needles = (
        previous_sandbox_id,
        claim_name,
        "quiesce",
        "NeedsRecovery",
        "busyMounts",
        "lifecycle.go",
    )
    lines = proc.stdout.splitlines()
    matched = [line for line in lines if any(needle and needle in line for needle in needles)]
    excerpt = matched[-40:] if matched else lines[-30:]
    if excerpt:
        logger.error(
            "[diag] fastlet pod %s relevant log lines (%d/%d):\n%s",
            fastlet_pod,
            len(excerpt),
            len(lines),
            "\n".join(excerpt),
        )


def _assert_api_error(exc: SandboxApiException, *, status_code: int, code: str) -> None:
    assert exc.status_code == status_code, (
        f"expected HTTP {status_code}, got {exc.status_code} ({exc})"
    )
    assert exc.error is not None and exc.error.code == code, (
        f"expected error code {code!r}, got {exc.error!r} ({exc})"
    )


class TestFsbVolumesE2E:
    """OSEP-0037 virtio-blk volume SDK acceptance suite."""

    @pytest.fixture(scope="class")
    def connection_config(self) -> ConnectionConfig:
        return _connection_config().with_transport_if_missing()

    @pytest.fixture(scope="class")
    async def manager(self, connection_config: ConnectionConfig) -> SandboxManager:
        mgr = await SandboxManager.create(connection_config)
        try:
            yield mgr
        finally:
            await mgr.close()

    @pytest.mark.timeout(900)
    async def test_01_legacy_mmio_template_compatibility_and_fail_fast(
        self, manager: SandboxManager, connection_config: ConnectionConfig
    ) -> None:
        """Legacy MMIO templates without volumes keep working; requesting
        volumes against a legacy MMIO template fails fast with 400
        FSB::API_NOT_SUPPORTED."""
        if not LEGACY_TEMPLATE_ID:
            pytest.skip("OPENSANDBOX_TEST_FSB_VOLUME_LEGACY_TEMPLATE_ID is not set")

        # 1. Volume-less sandbox on legacy MMIO template succeeds.
        sbx = await Sandbox.create_from_template(
            LEGACY_TEMPLATE_ID,
            timeout=timedelta(minutes=30),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=COLD_READY_TIMEOUT,
            connection_config=connection_config,
            metadata={"origin": "fsb-volumes-e2e-legacy-ok"},
        )
        try:
            assert await sbx.is_healthy()
            out = await _run_ok(sbx, "echo legacy-mmio-ok")
            assert "legacy-mmio-ok" in out
        finally:
            await _kill_and_wait_gone(manager, sbx.id)

        # 2. Legacy MMIO template with Volume.pvc fails fast with 400 FSB::API_NOT_SUPPORTED.
        claim = _claim("legacy-reject")
        with pytest.raises(SandboxApiException) as exc_info:
            await Sandbox.create_from_template(
                LEGACY_TEMPLATE_ID,
                timeout=timedelta(minutes=15),
                secure_access=FSB_SECURE_ACCESS,
                ready_timeout=WARM_READY_TIMEOUT,
                connection_config=connection_config,
                volumes=[
                    Volume(
                        name="work",
                        pvc=PVC(claim_name=claim, storage_class="fsb-blk", storage="1Gi"),
                        mount_path="/mnt/work",
                    )
                ],
                metadata={"origin": "fsb-volumes-e2e-legacy-reject"},
            )
        _assert_api_error(exc_info.value, status_code=400, code="FSB::API_NOT_SUPPORTED")

    @pytest.mark.timeout(1200)
    @pytest.mark.parametrize(
        "template_kind,template_id",
        PCI_TEMPLATE_PARAMS or [("unset", "")],
    )
    @pytest.mark.parametrize("storage_class", ["fsb-blk", "fsb-blk-sync"])
    async def test_02_pci_templates_and_storage_classes(
        self,
        manager: SandboxManager,
        connection_config: ConnectionConfig,
        template_kind: str,
        template_id: str,
        storage_class: str,
    ) -> None:
        """Both OverlayBD and Native PCI Golden Templates mount Volume.pvc
        under storageClass='fsb-blk' (default) and 'fsb-blk-sync' (Writeback)
        as ext4 over /dev/vd[b-z] and persist data across sandboxes."""
        claim = _claim(f"tpl-{template_kind}-{storage_class}")
        marker = f"{template_kind}:{storage_class}:{RUN_ID}"

        t0 = time.monotonic()
        writer = await Sandbox.create_from_template(
            template_id,
            timeout=timedelta(minutes=30),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=COLD_READY_TIMEOUT,
            connection_config=connection_config,
            volumes=[
                Volume(
                    name="data",
                    pvc=PVC(
                        claim_name=claim,
                        storage_class=storage_class,
                        storage="1Gi",
                    ),
                    mount_path="/mnt/data",
                )
            ],
            metadata={"origin": f"fsb-volumes-e2e-{template_kind}"},
        )
        create_ms = (time.monotonic() - t0) * 1000.0
        logger.info(
            "create_from_template(%s, %s, new volume) ready in %.1f ms",
            template_kind,
            storage_class,
            create_ms,
        )
        try:
            mount_info = await _run_ok(
                writer,
                "awk '$2==\"/mnt/data\"{print $1\" \"$3\" \"$4}' /proc/mounts",
            )
            assert "/dev/vd" in mount_info and "ext4" in mount_info, (
                f"expected /dev/vd* ext4 mount at /mnt/data, got: {mount_info!r}"
            )
            await _run_ok(
                writer,
                f"printf '%s\\n' {shlex.quote(marker)} > /mnt/data/marker.txt && sync",
            )
        finally:
            await _kill_and_wait_gone(manager, writer.id)

        # Warm re-attach: verify persistence and clean up claim via deleteOnSandboxTermination=False
        # (pre-existing claim persists).
        t1 = time.monotonic()
        reader = await Sandbox.create_from_template(
            template_id,
            timeout=timedelta(minutes=30),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=WARM_READY_TIMEOUT,
            connection_config=connection_config,
            volumes=[
                Volume(
                    name="data",
                    pvc=PVC(
                        claim_name=claim,
                        storage_class=storage_class,
                        create_if_not_exists=False,
                    ),
                    mount_path="/mnt/data",
                )
            ],
            metadata={"origin": f"fsb-volumes-e2e-{template_kind}-reattach"},
        )
        warm_ms = (time.monotonic() - t1) * 1000.0
        logger.info(
            "create_from_template(%s, %s, warm volume) ready in %.1f ms",
            template_kind,
            storage_class,
            warm_ms,
        )
        try:
            observed = (await _run_ok(reader, "cat /mnt/data/marker.txt")).strip()
            assert observed == marker
        finally:
            await _kill_and_wait_gone(manager, reader.id)

        _maybe_e2fsck_claim(claim)

    @pytest.mark.timeout(1200)
    async def test_03_small_file_workload_integrity_and_fdatasync(
        self, manager: SandboxManager, connection_config: ConnectionConfig
    ) -> None:
        """Write 5,000 x 4 KiB files with explicit fdatasync, compute full
        SHA-256 manifest, and verify bit-for-bit durability on a new sandbox."""
        claim = _claim("small-5k")
        write_script = f"""
python3 - <<'PY'
import hashlib, json, os, time

root = "/mnt/bench/files"
os.makedirs(root, exist_ok=True)
count = {SMALL_FILE_COUNT}
t0 = time.monotonic()
h_all = hashlib.sha256()
for i in range(count):
    sub = os.path.join(root, f"d{{i // 250:02d}}")
    if i % 250 == 0:
        os.makedirs(sub, exist_ok=True)
    path = os.path.join(sub, f"f-{{i:05d}}.bin")
    seed = f"fsb-vol-5k-{RUN_ID}-{{i:05d}}".encode()
    payload = (seed * ((4096 // len(seed)) + 1))[:4096]
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o644)
    try:
        os.write(fd, payload)
        if i % 500 == 0 or i == count - 1:
            os.fdatasync(fd)
    finally:
        os.close(fd)
    h_all.update(hashlib.sha256(payload).digest())
# Explicit boundary sync across the mounted ext4 filesystem.
os.sync()
elapsed = time.monotonic() - t0
print(json.dumps({{"count": count, "elapsed_s": round(elapsed, 4), "files_per_s": round(count / max(elapsed, 1e-6), 1), "digest": h_all.hexdigest()}}))
PY
"""
        verify_script = f"""
python3 - <<'PY'
import hashlib, json, os

root = "/mnt/bench/files"
count = {SMALL_FILE_COUNT}
h_all = hashlib.sha256()
seen = 0
for i in range(count):
    path = os.path.join(root, f"d{{i // 250:02d}}", f"f-{{i:05d}}.bin")
    with open(path, "rb") as f:
        data = f.read()
    assert len(data) == 4096, f"{{path}} size={{len(data)}}"
    h_all.update(hashlib.sha256(data).digest())
    seen += 1
print(json.dumps({{"seen": seen, "digest": h_all.hexdigest()}}))
PY
"""
        writer = await Sandbox.create_from_template(
            PRIMARY_PCI_TEMPLATE_ID,
            timeout=timedelta(minutes=30),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=COLD_READY_TIMEOUT,
            connection_config=connection_config,
            volumes=[
                Volume(
                    name="bench",
                    pvc=PVC(claim_name=claim, storage_class="fsb-blk", storage="1Gi"),
                    mount_path="/mnt/bench",
                )
            ],
            metadata={"origin": "fsb-volumes-e2e-5k-write"},
        )
        writer_fastlet = ""
        try:
            if _kubectl_available():
                _, writer_fastlet = _sandbox_node_and_fastlet(writer.id)
            write_out = (await _run_ok(writer, write_script)).strip().splitlines()[-1]
            write_stats = json.loads(write_out)
            logger.info(
                "[benchmark:%s] small-file %dx4KiB create: %.1f files/s (%.3fs)",
                VOLUME_BACKEND,
                write_stats["count"],
                write_stats["files_per_s"],
                write_stats["elapsed_s"],
            )
            assert write_stats["count"] == SMALL_FILE_COUNT
        finally:
            await _kill_and_wait_gone(manager, writer.id)

        _maybe_e2fsck_claim(claim)

        try:
            verifier = await Sandbox.create_from_template(
                SECONDARY_PCI_TEMPLATE_ID,
                timeout=timedelta(minutes=30),
                secure_access=FSB_SECURE_ACCESS,
                ready_timeout=WARM_READY_TIMEOUT,
                connection_config=connection_config,
                volumes=[
                    Volume(
                        name="bench",
                        pvc=PVC(claim_name=claim, create_if_not_exists=False),
                        mount_path="/mnt/bench",
                        read_only=True,
                    )
                ],
                metadata={"origin": "fsb-volumes-e2e-5k-verify"},
            )
        except SandboxApiException:
            _log_claim_recovery_diagnostics(
                claim,
                previous_sandbox_id=writer.id,
                fastlet_pod=writer_fastlet,
            )
            raise
        try:
            verify_out = (await _run_ok(verifier, verify_script)).strip().splitlines()[-1]
            verify_stats = json.loads(verify_out)
            assert verify_stats["seen"] == SMALL_FILE_COUNT
            assert verify_stats["digest"] == write_stats["digest"]
        finally:
            await _kill_and_wait_gone(manager, verifier.id)

    @pytest.mark.timeout(1200)
    async def test_04_multi_mount_subpath_dedup_and_mixed_rwo_rox(
        self, manager: SandboxManager, connection_config: ConnectionConfig
    ) -> None:
        """Multi-mount same-claimName deduplicates onto a single virtio-blk
        drive with per-mount subPath & readOnly isolation, alongside a second
        ROX volume in the same sandbox."""
        claim_rw = _claim("dedup-rw")
        claim_rox = _claim("mixed-rox")

        # Seed the ROX claim first so it exists with known content.
        seeder = await Sandbox.create_from_template(
            PRIMARY_PCI_TEMPLATE_ID,
            timeout=timedelta(minutes=20),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=COLD_READY_TIMEOUT,
            connection_config=connection_config,
            volumes=[
                Volume(
                    name="seed",
                    pvc=PVC(claim_name=claim_rox, storage_class="fsb-blk", storage="1Gi"),
                    mount_path="/mnt/seed",
                )
            ],
            metadata={"origin": "fsb-volumes-e2e-rox-seed"},
        )
        try:
            await _run_ok(seeder, "echo shared-readonly-payload > /mnt/seed/readme.txt && sync")
        finally:
            await _kill_and_wait_gone(manager, seeder.id)

        # Seed claim_rw with two subdirs (sub-a and sub-b).
        seeder_rw = await Sandbox.create_from_template(
            PRIMARY_PCI_TEMPLATE_ID,
            timeout=timedelta(minutes=20),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=WARM_READY_TIMEOUT,
            connection_config=connection_config,
            volumes=[
                Volume(
                    name="seed-rw",
                    pvc=PVC(claim_name=claim_rw, storage_class="fsb-blk", storage="1Gi"),
                    mount_path="/mnt/rootvol",
                )
            ],
            metadata={"origin": "fsb-volumes-e2e-dedup-seed"},
        )
        try:
            await _run_ok(
                seeder_rw,
                "mkdir -p /mnt/rootvol/sub-a /mnt/rootvol/sub-b && "
                "echo from-sub-a > /mnt/rootvol/sub-a/a.txt && "
                "echo from-sub-b > /mnt/rootvol/sub-b/b.txt && sync",
            )
        finally:
            await _kill_and_wait_gone(manager, seeder_rw.id)

        # Mount claim_rw TWICE (sub-a RW, sub-b RO) + claim_rox (ROX) in one sandbox.
        sbx = await Sandbox.create_from_template(
            PRIMARY_PCI_TEMPLATE_ID,
            timeout=timedelta(minutes=30),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=WARM_READY_TIMEOUT,
            connection_config=connection_config,
            volumes=[
                Volume(
                    name="sub-rw",
                    pvc=PVC(claim_name=claim_rw, create_if_not_exists=False),
                    mount_path="/mnt/sub-a",
                    sub_path="sub-a",
                    read_only=False,
                ),
                Volume(
                    name="sub-ro",
                    pvc=PVC(claim_name=claim_rw, create_if_not_exists=False),
                    mount_path="/mnt/sub-b",
                    sub_path="sub-b",
                    read_only=True,
                ),
                Volume(
                    name="shared-ro",
                    pvc=PVC(
                        claim_name=claim_rox,
                        create_if_not_exists=False,
                        access_modes=["ReadOnlyMany"],
                    ),
                    mount_path="/mnt/shared",
                    read_only=True,
                ),
            ],
            metadata={"origin": "fsb-volumes-e2e-multi-mount"},
        )
        try:
            # Verify sub-a and sub-b share ONE backing /dev/vdX, distinct from /mnt/shared (/dev/vdY).
            devs_json = await _run_ok(
                sbx,
                """python3 - <<'PY'
import json
devs = {}
with open("/proc/mounts") as f:
    for line in f:
        src, dst, fstype, opts, *_ = line.split()
        if dst in ("/mnt/sub-a", "/mnt/sub-b", "/mnt/shared"):
            devs[dst] = {"src": src, "fstype": fstype, "opts": opts}
print(json.dumps(devs))
PY""",
            )
            devs = json.loads(devs_json.strip().splitlines()[-1])
            assert devs["/mnt/sub-a"]["src"] == devs["/mnt/sub-b"]["src"], (
                f"same-claim subPath mounts did not deduplicate onto one drive: {devs}"
            )
            assert devs["/mnt/shared"]["src"] != devs["/mnt/sub-a"]["src"], (
                f"distinct claims unexpectedly shared a block device: {devs}"
            )

            # Verify subPath isolation and per-mount read-only enforcement.
            assert (await _run_ok(sbx, "cat /mnt/sub-a/a.txt")).strip() == "from-sub-a"
            assert (await _run_ok(sbx, "cat /mnt/sub-b/b.txt")).strip() == "from-sub-b"
            assert (await _run_ok(sbx, "cat /mnt/shared/readme.txt")).strip() == "shared-readonly-payload"

            await _run_ok(sbx, "echo written-rw > /mnt/sub-a/new.txt")
            ro_check = await _run_ok(
                sbx,
                """python3 - <<'PY'
import errno
for path in ("/mnt/sub-b/fail.txt", "/mnt/shared/fail.txt"):
    try:
        with open(path, "w") as f:
            f.write("nope")
        raise SystemExit(f"unexpected write success on {path}")
    except OSError as exc:
        assert exc.errno == errno.EROFS, f"{path}: expected EROFS, got {exc}"
print("erofs-ok")
PY""",
            )
            assert "erofs-ok" in ro_check

            # Tier-1 staging root must be detached from guest path namespace.
            staging_check = await _run_ok(
                sbx,
                "awk '$2 ~ /^\\/\\.fast\\/volumes/ {print $2}' /proc/mounts",
            )
            assert staging_check.strip() == "", (
                f"Tier-1 staging mount leaked in guest namespace: {staging_check!r}"
            )
        finally:
            await _kill_and_wait_gone(manager, sbx.id)

    @pytest.mark.timeout(1500)
    async def test_05_pause_resume_integrity_and_open_fd_continuity(
        self, manager: SandboxManager, connection_config: ConnectionConfig
    ) -> None:
        """Pause -> Resume (cross-node when multi-node is enabled) preserves
        volume data integrity and open file descriptor continuity."""
        claim = _claim("pause-resume")
        sbx = await Sandbox.create_from_template(
            PRIMARY_PCI_TEMPLATE_ID,
            timeout=timedelta(hours=1),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=COLD_READY_TIMEOUT,
            connection_config=connection_config,
            volumes=[
                Volume(
                    name="state",
                    pvc=PVC(claim_name=claim, storage_class="fsb-blk", storage="1Gi"),
                    mount_path="/mnt/state",
                )
            ],
            metadata={"origin": "fsb-volumes-e2e-pause-resume"},
        )
        drained_fastlet = ""
        try:
            # Write baseline payload + start a background process holding an open FD on the volume.
            pre_digest = (
                await _run_ok(
                    sbx,
                    """python3 - <<'PY'
import hashlib, os
data = os.urandom(256 * 1024)
with open("/mnt/state/blob.bin", "wb") as f:
    f.write(data)
    f.flush()
    os.fdatasync(f.fileno())
print(hashlib.sha256(data).hexdigest())
PY""",
                )
            ).strip().splitlines()[-1]

            await _run_ok(
                sbx,
                "nohup python3 -c '"
                "import os, time\n"
                "f = open(\"/mnt/state/open-fd.log\", \"a\", buffering=1)\n"
                "i = 0\n"
                "while i < 600:\n"
                "    f.write(f\"tick-{i}\\n\")\n"
                "    f.flush()\n"
                "    i += 1\n"
                "    time.sleep(0.5)\n"
                "' >/dev/null 2>&1 </dev/null & echo $! > /tmp/fd-writer.pid",
            )
            await asyncio.sleep(1.5)
            ticks_before = int(
                (await _run_ok(sbx, "wc -l < /mnt/state/open-fd.log")).strip()
            )
            assert ticks_before >= 1

            uptime_before = float(
                (await _run_ok(sbx, "cut -d' ' -f1 /proc/uptime")).strip()
            )
            source_node = ""
            source_fastlet = ""
            if VOLUME_MULTINODE and _kubectl_available():
                source_node, source_fastlet = _sandbox_node_and_fastlet(sbx.id)

            await sbx.pause()
            await _wait_until(
                lambda: _state_is(manager, sbx.id, "Paused"),
                timedelta(minutes=4),
                "sandbox Paused",
            )

            # Force cross-node cold-cache Resume when running on a multi-node cluster:
            # wait for checkpoint publication (soft Preferred affinity) and mark the
            # source Fastlet Pod draining so FastPath places Resume on another node.
            if VOLUME_MULTINODE and source_node and source_fastlet and _kubectl_available():
                await _wait_until(
                    lambda: _checkpoint_published(sbx.id),
                    timedelta(minutes=4),
                    "checkpoint Published before cross-node resume",
                )
                ann = _kubectl(
                    "-n",
                    VOLUME_KUBE_NS,
                    "annotate",
                    "pod",
                    source_fastlet,
                    "fast-sandbox.io/draining=true",
                    "--overwrite",
                    check=False,
                )
                if ann.returncode == 0:
                    drained_fastlet = source_fastlet
                    logger.info(
                        "marked source fastlet %s on %s draining to force cross-node resume",
                        source_fastlet,
                        source_node,
                    )
                    await asyncio.sleep(2.0)

            resumed = await Sandbox.resume(
                sbx.id,
                connection_config=connection_config,
                resume_timeout=WARM_READY_TIMEOUT,
            )
            assert await resumed.is_healthy()

            if drained_fastlet:
                target_node, target_fastlet = _sandbox_node_and_fastlet(resumed.id)
                logger.info(
                    "pause/resume placement: %s (%s) -> %s (%s)",
                    source_node,
                    source_fastlet,
                    target_node,
                    target_fastlet,
                )
                assert target_node and target_node != source_node, (
                    f"expected cross-node resume off {source_node}, landed on {target_node} ({target_fastlet})"
                )

            uptime_after = float(
                (await _run_ok(resumed, "cut -d' ' -f1 /proc/uptime")).strip()
            )
            assert uptime_after >= uptime_before

            # Wait for the open-FD writer to append additional ticks after Resume.
            await _wait_until(
                lambda: _open_fd_advanced(resumed, ticks_before),
                timedelta(seconds=30),
                "open FD writer advancing post-resume",
            )
            post_digest = (
                await _run_ok(
                    resumed,
                    "python3 -c 'import hashlib; print(hashlib.sha256(open(\"/mnt/state/blob.bin\",\"rb\").read()).hexdigest())'",
                )
            ).strip().splitlines()[-1]
            assert post_digest == pre_digest
        finally:
            if drained_fastlet:
                _kubectl(
                    "-n",
                    VOLUME_KUBE_NS,
                    "annotate",
                    "pod",
                    drained_fastlet,
                    "fast-sandbox.io/draining-",
                    check=False,
                )
            await _kill_and_wait_gone(manager, sbx.id)

        _maybe_e2fsck_claim(claim)

    @pytest.mark.timeout(1800)
    async def test_06_snapshot_guards_and_rootfsonly_volume_workdir(
        self, manager: SandboxManager, connection_config: ConnectionConfig
    ) -> None:
        """Full snapshot on a volume-attached sandbox fails closed with 409
        SNAPSHOT::RUNTIME_PREFLIGHT_FAILED; RootfsOnly succeeds and cold-boots
        with WORKDIR inside a mounted volume (verifying fsb.vol_init=1)."""
        claim_src = _claim("snap-src")
        claim_workdir = _claim("snap-workdir")

        # 1. Pre-populate a volume that will be mounted directly at the image's WORKDIR (/srv/app).
        seeder = await Sandbox.create_from_template(
            PRIMARY_PCI_TEMPLATE_ID,
            timeout=timedelta(minutes=20),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=COLD_READY_TIMEOUT,
            connection_config=connection_config,
            volumes=[
                Volume(
                    name="wd",
                    pvc=PVC(claim_name=claim_workdir, storage_class="fsb-blk", storage="1Gi"),
                    mount_path="/mnt/wd",
                )
            ],
            metadata={"origin": "fsb-volumes-e2e-workdir-seed"},
        )
        try:
            await _run_ok(
                seeder,
                f"printf '%s\\n' 'workdir-barrier-{RUN_ID}' > /mnt/wd/workdir-sentinel.txt && sync",
            )
        finally:
            await _kill_and_wait_gone(manager, seeder.id)

        # 2. Source sandbox with an attached volume.
        source = await Sandbox.create_from_template(
            PRIMARY_PCI_TEMPLATE_ID,
            timeout=timedelta(hours=1),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=WARM_READY_TIMEOUT,
            connection_config=connection_config,
            volumes=[
                Volume(
                    name="srcdata",
                    pvc=PVC(claim_name=claim_src, storage_class="fsb-blk", storage="1Gi"),
                    mount_path="/mnt/srcdata",
                )
            ],
            extensions={"bootstrap.execd.runtime-init": "enable"},
            metadata={"origin": "fsb-volumes-e2e-snap-src"},
        )
        snapshot_id = ""
        try:
            await _wait_until(
                lambda: _state_is(manager, source.id, "Running"),
                timedelta(minutes=5),
                "source sandbox Running",
            )
            await _run_ok(
                source,
                "echo rootfs-snap-ok > /var/tmp/rootfs-marker.txt && "
                "echo vol-snap-excluded > /mnt/srcdata/excluded.txt && sync",
            )

            # Full snapshot must fail closed with 409 SNAPSHOT::RUNTIME_PREFLIGHT_FAILED.
            with pytest.raises(SandboxApiException) as exc_info:
                await manager.create_snapshot(
                    source.id, name=f"vol-full-reject-{RUN_ID}", mode="full"
                )
            _assert_api_error(
                exc_info.value,
                status_code=409,
                code="SNAPSHOT::RUNTIME_PREFLIGHT_FAILED",
            )

            # RootfsOnly snapshot must succeed.
            snap = await manager.create_snapshot(
                source.id, name=f"vol-rootfs-{RUN_ID}", mode="rootfsOnly"
            )
            snapshot_id = snap.id
            if snap.status.state != "Ready":

                async def _snap_ready() -> bool:
                    info = await manager.get_snapshot(snapshot_id)
                    return info is not None and info.status.state == "Ready"

                await _wait_until(_snap_ready, timedelta(minutes=8), f"snapshot {snapshot_id} Ready")

            # 3. Cold-boot RootfsOnly snapshot with WORKDIR (/srv/app) backed by claim_workdir.
            # sandbox-init waits on fsb.vol_init=1 before `cd /srv/app` and execd launch,
            # so execd's live /proc/<pid>/cwd must resolve onto the mounted volume's st_dev
            # (not the covered rootfs /dev/vda) and expose workdir-sentinel.txt immediately.
            cold = await Sandbox.create(
                snapshot_id=snapshot_id,
                timeout=timedelta(minutes=30),
                secure_access=FSB_SECURE_ACCESS,
                resource={"cpu": "1", "memory": "512Mi", "pids": "128"},
                volumes=[
                    Volume(
                        name="workdir",
                        pvc=PVC(claim_name=claim_workdir, create_if_not_exists=False),
                        mount_path="/srv/app",
                    )
                ],
                extensions={"bootstrap.execd.runtime-init": "enable"},
                connection_config=connection_config,
                ready_timeout=timedelta(minutes=10),
            )
            try:
                assert await cold.is_healthy()
                assert (
                    await _run_ok(cold, "cat /var/tmp/rootfs-marker.txt")
                ).strip() == "rootfs-snap-ok"
                cmdline = await _run_ok(cold, "cat /proc/cmdline")
                assert "fsb.vol_init=1" in cmdline, f"missing fsb.vol_init=1 in {cmdline!r}"
                assert (
                    await _run_ok(cold, "cat /srv/app/workdir-sentinel.txt")
                ).strip() == f"workdir-barrier-{RUN_ID}"
                mount_src = (
                    await _run_ok(cold, "awk '$2==\"/srv/app\"{print $1}' /proc/mounts")
                ).strip()
                assert mount_src.startswith("/dev/vd"), (
                    f"expected /srv/app backed by virtio-blk, got {mount_src!r}"
                )
                cwd_check = await _run_ok(
                    cold,
                    """python3 - <<'PY'
import os
assert os.path.exists("/run/fsb-boot-mounts.ready"), "missing /run/fsb-boot-mounts.ready"
vol_dev = os.stat("/srv/app").st_dev
root_dev = os.stat("/").st_dev
assert vol_dev != root_dev, f"/srv/app shares st_dev with / ({vol_dev})"

# Verify the baked workload process launched after fsb.vol_init=1 (cd /srv/app && tail -f /dev/null)
# holds its cwd on the mounted volume's st_dev rather than the covered rootfs directory.
matched = []
for pid in os.listdir("/proc"):
    if not pid.isdigit():
        continue
    try:
        cmdline = open(f"/proc/{pid}/cmdline", "rb").read().split(bytes([0]))
        cwd_link = os.readlink(f"/proc/{pid}/cwd")
        cwd_dev = os.stat(f"/proc/{pid}/cwd").st_dev
    except OSError:
        continue
    if cwd_link == "/srv/app" and b"tail" in (cmdline[0] if cmdline else b""):
        matched.append((pid, cwd_dev))

assert matched, "no baked workload process found with cwd=/srv/app"
for pid, cwd_dev in matched:
    assert cwd_dev == vol_dev, (
        f"workload pid {pid} cwd st_dev ({cwd_dev}) != mounted /srv/app st_dev ({vol_dev})"
    )
print("workdir-barrier-ok")
PY""",
                )
                assert "workdir-barrier-ok" in cwd_check
            finally:
                await _kill_and_wait_gone(manager, cold.id)
        finally:
            await _kill_and_wait_gone(manager, source.id)
            if snapshot_id:
                try:
                    await manager.delete_snapshot(snapshot_id)
                except Exception as exc:  # noqa: BLE001
                    logger.warning("cleanup: delete snapshot %s failed: %s", snapshot_id, exc)

    @pytest.mark.timeout(1200)
    async def test_07_mutual_exclusion_fencing_and_concurrent_rox(
        self, manager: SandboxManager, connection_config: ConnectionConfig
    ) -> None:
        """Verify RWO vs RWO/ROX -> 409 VOLUME::IN_USE, concurrent 2x ROX
        readers with EROFS on writes, and ROX vs RWO -> 409 VOLUME::IN_USE."""
        claim = _claim("mutex-rox")
        sentinel = f"fenced-data-{RUN_ID}"

        writer = await Sandbox.create_from_template(
            PRIMARY_PCI_TEMPLATE_ID,
            timeout=timedelta(minutes=30),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=COLD_READY_TIMEOUT,
            connection_config=connection_config,
            volumes=[
                Volume(
                    name="shared",
                    pvc=PVC(claim_name=claim, storage_class="fsb-blk", storage="1Gi"),
                    mount_path="/mnt/shared",
                )
            ],
            metadata={"origin": "fsb-volumes-e2e-rwo-holder"},
        )
        try:
            await _run_ok(
                writer,
                f"printf '%s\\n' {shlex.quote(sentinel)} > /mnt/shared/sentinel.txt && sync",
            )

            # Concurrent RWO -> 409 VOLUME::IN_USE.
            with pytest.raises(SandboxApiException) as exc_rwo:
                await Sandbox.create_from_template(
                    PRIMARY_PCI_TEMPLATE_ID,
                    timeout=timedelta(minutes=15),
                    secure_access=FSB_SECURE_ACCESS,
                    ready_timeout=WARM_READY_TIMEOUT,
                    connection_config=connection_config,
                    volumes=[
                        Volume(
                            name="shared",
                            pvc=PVC(claim_name=claim, create_if_not_exists=False),
                            mount_path="/mnt/shared",
                        )
                    ],
                )
            _assert_api_error(exc_rwo.value, status_code=409, code="VOLUME::IN_USE")

            # Concurrent ROX while RWO held -> 409 VOLUME::IN_USE.
            with pytest.raises(SandboxApiException) as exc_rox:
                await Sandbox.create_from_template(
                    PRIMARY_PCI_TEMPLATE_ID,
                    timeout=timedelta(minutes=15),
                    secure_access=FSB_SECURE_ACCESS,
                    ready_timeout=WARM_READY_TIMEOUT,
                    connection_config=connection_config,
                    volumes=[
                        Volume(
                            name="shared",
                            pvc=PVC(
                                claim_name=claim,
                                create_if_not_exists=False,
                                access_modes=["ReadOnlyMany"],
                            ),
                            mount_path="/mnt/shared",
                            read_only=True,
                        )
                    ],
                )
            _assert_api_error(exc_rox.value, status_code=409, code="VOLUME::IN_USE")
        finally:
            await _kill_and_wait_gone(manager, writer.id)

        # Mount same claimName concurrently across 2 sandboxes as ROX.
        rox_vol = [
            Volume(
                name="shared",
                pvc=PVC(
                    claim_name=claim,
                    create_if_not_exists=False,
                    access_modes=["ReadOnlyMany"],
                ),
                mount_path="/mnt/shared",
                read_only=True,
            )
        ]
        r1 = await Sandbox.create_from_template(
            PRIMARY_PCI_TEMPLATE_ID,
            timeout=timedelta(minutes=30),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=WARM_READY_TIMEOUT,
            connection_config=connection_config,
            volumes=rox_vol,
            metadata={"origin": "fsb-volumes-e2e-rox-1"},
        )
        r2: Sandbox | None = None
        try:
            r2 = await Sandbox.create_from_template(
                PRIMARY_PCI_TEMPLATE_ID,
                timeout=timedelta(minutes=30),
                secure_access=FSB_SECURE_ACCESS,
                ready_timeout=WARM_READY_TIMEOUT,
                connection_config=connection_config,
                volumes=rox_vol,
                metadata={"origin": "fsb-volumes-e2e-rox-2"},
            )
            for idx, reader in enumerate((r1, r2), start=1):
                assert (await _run_ok(reader, "cat /mnt/shared/sentinel.txt")).strip() == sentinel
                erofs = await _run_ok(
                    reader,
                    """python3 - <<'PY'
import errno
try:
    with open("/mnt/shared/illegal.txt", "w") as f:
        f.write("bad")
    raise SystemExit("ROX write unexpectedly succeeded")
except OSError as exc:
    assert exc.errno == errno.EROFS, f"expected EROFS, got {exc}"
print("erofs-ok")
PY""",
                )
                assert "erofs-ok" in erofs, f"reader {idx} failed EROFS check"

            # Concurrent RWO while ROX readers are active -> 409 VOLUME::IN_USE.
            with pytest.raises(SandboxApiException) as exc_rwo_vs_rox:
                await Sandbox.create_from_template(
                    PRIMARY_PCI_TEMPLATE_ID,
                    timeout=timedelta(minutes=15),
                    secure_access=FSB_SECURE_ACCESS,
                    ready_timeout=WARM_READY_TIMEOUT,
                    connection_config=connection_config,
                    volumes=[
                        Volume(
                            name="shared",
                            pvc=PVC(claim_name=claim, create_if_not_exists=False),
                            mount_path="/mnt/shared",
                        )
                    ],
                )
            _assert_api_error(exc_rwo_vs_rox.value, status_code=409, code="VOLUME::IN_USE")
        finally:
            if r2 is not None:
                await _kill_and_wait_gone(manager, r2.id)
            await _kill_and_wait_gone(manager, r1.id)

    @pytest.mark.timeout(1200)
    async def test_08_back_to_back_delete_create_zero_false_409(
        self, manager: SandboxManager, connection_config: ConnectionConfig
    ) -> None:
        """Back-to-back Delete -> Create(same claimName) succeeds with zero
        false 409 (VolumeClaimTracker Releasing bounded wait)."""
        claim = _claim("delete-create-race")
        last_sandbox_id = ""
        for iteration in range(3):
            sbx = await Sandbox.create_from_template(
                PRIMARY_PCI_TEMPLATE_ID,
                timeout=timedelta(minutes=20),
                secure_access=FSB_SECURE_ACCESS,
                ready_timeout=WARM_READY_TIMEOUT,
                connection_config=connection_config,
                volumes=[
                    Volume(
                        name="race",
                        pvc=PVC(
                            claim_name=claim,
                            storage_class="fsb-blk",
                            storage="1Gi",
                            create_if_not_exists=(iteration == 0),
                        ),
                        mount_path="/mnt/race",
                    )
                ],
                metadata={"origin": f"fsb-volumes-e2e-race-{iteration}"},
            )
            last_sandbox_id = sbx.id
            try:
                if iteration > 0:
                    prev = (await _run_ok(sbx, "cat /mnt/race/iter.txt")).strip()
                    assert prev == f"iter-{iteration - 1}"
                await _run_ok(sbx, f"echo iter-{iteration} > /mnt/race/iter.txt && sync")
            finally:
                # Tight delete: call kill_sandbox directly without extra sleep
                # so the next create immediately tests the Releasing wait window.
                await manager.kill_sandbox(sbx.id)

        # Clean up the last sandbox once deleted.
        await _wait_until(
            lambda: _sandbox_absent(manager, last_sandbox_id),
            timedelta(minutes=2),
            f"final race sandbox {last_sandbox_id} gone",
        )

    @pytest.mark.timeout(900)
    async def test_09_capacity_mismatch_guard(
        self, manager: SandboxManager, connection_config: ConnectionConfig
    ) -> None:
        """Requesting storage > existing sizeBytes fails with 400
        VOLUME::CAPACITY_MISMATCH."""
        claim = _claim("cap-guard")
        sbx = await Sandbox.create_from_template(
            PRIMARY_PCI_TEMPLATE_ID,
            timeout=timedelta(minutes=20),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=WARM_READY_TIMEOUT,
            connection_config=connection_config,
            volumes=[
                Volume(
                    name="cap",
                    pvc=PVC(claim_name=claim, storage_class="fsb-blk", storage="1Gi"),
                    mount_path="/mnt/cap",
                )
            ],
            metadata={"origin": "fsb-volumes-e2e-cap-init"},
        )
        await _kill_and_wait_gone(manager, sbx.id)

        unexpected: Sandbox | None = None
        try:
            with pytest.raises(SandboxApiException) as exc_info:
                unexpected = await Sandbox.create_from_template(
                    PRIMARY_PCI_TEMPLATE_ID,
                    timeout=timedelta(minutes=15),
                    secure_access=FSB_SECURE_ACCESS,
                    ready_timeout=WARM_READY_TIMEOUT,
                    connection_config=connection_config,
                    volumes=[
                        Volume(
                            name="cap",
                            pvc=PVC(
                                claim_name=claim,
                                storage_class="fsb-blk",
                                storage="2Gi",
                                create_if_not_exists=True,
                            ),
                            mount_path="/mnt/cap",
                        )
                    ],
                    metadata={"origin": "fsb-volumes-e2e-cap-mismatch"},
                )
            _assert_api_error(exc_info.value, status_code=400, code="VOLUME::CAPACITY_MISMATCH")
        finally:
            if unexpected is not None:
                await _kill_and_wait_gone(manager, unexpected.id)

    @pytest.mark.timeout(900)
    async def test_10_inotify_filesystem_watch_on_volume(
        self, manager: SandboxManager, connection_config: ConnectionConfig
    ) -> None:
        """OSEP-0036 inotify filesystem watch delivers create/write/rename/remove
        events on a mounted virtio-blk ext4 volume."""
        claim = _claim("inotify")
        sbx = await Sandbox.create_from_template(
            PRIMARY_PCI_TEMPLATE_ID,
            timeout=timedelta(minutes=20),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=WARM_READY_TIMEOUT,
            connection_config=connection_config,
            volumes=[
                Volume(
                    name="watchvol",
                    pvc=PVC(claim_name=claim, storage_class="fsb-blk", storage="1Gi"),
                    mount_path="/mnt/watchvol",
                )
            ],
            metadata={"origin": "fsb-volumes-e2e-inotify"},
        )
        try:
            await _run_ok(sbx, "mkdir -p /mnt/watchvol/dir")
            observed: list[tuple[str, str]] = []
            init_ready = asyncio.Event()

            async def _watch_task() -> None:
                async with sbx.files.watch("/mnt/watchvol/dir", recursive=True) as stream:
                    async for event in stream:
                        observed.append((event.type, event.path or ""))
                        if event.type == "init":
                            init_ready.set()
                        seen_types = {t for t, _ in observed}
                        if {"create", "rename", "remove"}.issubset(seen_types):
                            return

            watcher = asyncio.create_task(_watch_task())
            try:
                await asyncio.wait_for(init_ready.wait(), timeout=30)
                await _run_ok(
                    sbx,
                    "printf 'v1\\n' > /mnt/watchvol/dir/a.txt && "
                    "printf 'v2\\n' >> /mnt/watchvol/dir/a.txt && "
                    "mv /mnt/watchvol/dir/a.txt /mnt/watchvol/dir/b.txt && "
                    "rm /mnt/watchvol/dir/b.txt",
                )
                await asyncio.wait_for(watcher, timeout=30)
            finally:
                if not watcher.done():
                    watcher.cancel()
                    try:
                        await watcher
                    except asyncio.CancelledError:
                        pass

            event_types = {t for t, _ in observed}
            assert "init" in event_types
            assert "create" in event_types
            assert "rename" in event_types
            assert "remove" in event_types
        finally:
            await _kill_and_wait_gone(manager, sbx.id)

    @pytest.mark.timeout(1200)
    async def test_11_delete_on_sandbox_termination_semantics(
        self, manager: SandboxManager, connection_config: ConnectionConfig
    ) -> None:
        """deleteOnSandboxTermination=true deletes a claim created by this
        sandbox, and never deletes a pre-existing claim or one with remaining
        ROX readers."""
        # Case A: claim created by this sandbox with deleteOnSandboxTermination=true -> deleted.
        ephemeral = _claim("ephemeral-del")
        sbx_a = await Sandbox.create_from_template(
            PRIMARY_PCI_TEMPLATE_ID,
            timeout=timedelta(minutes=20),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=WARM_READY_TIMEOUT,
            connection_config=connection_config,
            volumes=[
                Volume(
                    name="eph",
                    pvc=PVC(
                        claim_name=ephemeral,
                        storage_class="fsb-blk",
                        storage="1Gi",
                        create_if_not_exists=True,
                        delete_on_sandbox_termination=True,
                    ),
                    mount_path="/mnt/eph",
                )
            ],
            metadata={"origin": "fsb-volumes-e2e-del-eph"},
        )
        await _run_ok(sbx_a, "echo bye > /mnt/eph/tmp.txt && sync")
        await _kill_and_wait_gone(manager, sbx_a.id)

        with pytest.raises(SandboxApiException) as exc_missing:
            await Sandbox.create_from_template(
                PRIMARY_PCI_TEMPLATE_ID,
                timeout=timedelta(minutes=15),
                secure_access=FSB_SECURE_ACCESS,
                ready_timeout=WARM_READY_TIMEOUT,
                connection_config=connection_config,
                volumes=[
                    Volume(
                        name="eph",
                        pvc=PVC(claim_name=ephemeral, create_if_not_exists=False),
                        mount_path="/mnt/eph",
                    )
                ],
            )
        _assert_api_error(exc_missing.value, status_code=404, code="VOLUME::PVC_NOT_FOUND")

        # Case B: pre-existing claim mounted with deleteOnSandboxTermination=true -> NOT deleted.
        preexisting = _claim("preexisting-keep")
        creator = await Sandbox.create_from_template(
            PRIMARY_PCI_TEMPLATE_ID,
            timeout=timedelta(minutes=20),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=WARM_READY_TIMEOUT,
            connection_config=connection_config,
            volumes=[
                Volume(
                    name="keep",
                    pvc=PVC(
                        claim_name=preexisting,
                        storage_class="fsb-blk",
                        storage="1Gi",
                        delete_on_sandbox_termination=False,
                    ),
                    mount_path="/mnt/keep",
                )
            ],
            metadata={"origin": "fsb-volumes-e2e-preexist-creator"},
        )
        try:
            await _run_ok(creator, "echo stay-alive > /mnt/keep/data.txt && sync")
        finally:
            await _kill_and_wait_gone(manager, creator.id)

        # Attach pre-existing claim with deleteOnSandboxTermination=true + concurrent ROX readers.
        r1 = await Sandbox.create_from_template(
            PRIMARY_PCI_TEMPLATE_ID,
            timeout=timedelta(minutes=20),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=WARM_READY_TIMEOUT,
            connection_config=connection_config,
            volumes=[
                Volume(
                    name="keep",
                    pvc=PVC(
                        claim_name=preexisting,
                        create_if_not_exists=False,
                        delete_on_sandbox_termination=True,
                        access_modes=["ReadOnlyMany"],
                    ),
                    mount_path="/mnt/keep",
                    read_only=True,
                )
            ],
            metadata={"origin": "fsb-volumes-e2e-preexist-r1"},
        )
        r2: Sandbox | None = None
        r1_deleted = False
        try:
            r2 = await Sandbox.create_from_template(
                PRIMARY_PCI_TEMPLATE_ID,
                timeout=timedelta(minutes=20),
                secure_access=FSB_SECURE_ACCESS,
                ready_timeout=WARM_READY_TIMEOUT,
                connection_config=connection_config,
                volumes=[
                    Volume(
                        name="keep",
                        pvc=PVC(
                            claim_name=preexisting,
                            create_if_not_exists=False,
                            delete_on_sandbox_termination=False,
                            access_modes=["ReadOnlyMany"],
                        ),
                        mount_path="/mnt/keep",
                        read_only=True,
                    )
                ],
                metadata={"origin": "fsb-volumes-e2e-preexist-r2"},
            )
            await _kill_and_wait_gone(manager, r1.id)
            r1_deleted = True
            assert (await _run_ok(r2, "cat /mnt/keep/data.txt")).strip() == "stay-alive"
        finally:
            if r2 is not None:
                await _kill_and_wait_gone(manager, r2.id)
            if not r1_deleted:
                await _kill_and_wait_gone(manager, r1.id)

        # Confirm pre-existing claim still exists and retains data after all readers exit.
        verifier = await Sandbox.create_from_template(
            PRIMARY_PCI_TEMPLATE_ID,
            timeout=timedelta(minutes=20),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=WARM_READY_TIMEOUT,
            connection_config=connection_config,
            volumes=[
                Volume(
                    name="keep",
                    pvc=PVC(claim_name=preexisting, create_if_not_exists=False),
                    mount_path="/mnt/keep",
                    read_only=True,
                )
            ],
        )
        try:
            assert (await _run_ok(verifier, "cat /mnt/keep/data.txt")).strip() == "stay-alive"
        finally:
            await _kill_and_wait_gone(manager, verifier.id)

    @pytest.mark.timeout(1500)
    async def test_12_recovery_smoke_paused_delete_and_fastlet_crash(
        self, manager: SandboxManager, connection_config: ConnectionConfig
    ) -> None:
        """Orphaned Paused delete and Fastlet crash/restart cleanly reconcile
        dead leases via SandboxReconciler / NodeJanitor (including ROX gate
        while needsRecovery == true until RWO recovery clears it)."""
        # Part A: Delete a Paused sandbox holding a volume -> immediate RWO re-attach succeeds.
        claim_paused = _claim("paused-del")
        sbx_p = await Sandbox.create_from_template(
            PRIMARY_PCI_TEMPLATE_ID,
            timeout=timedelta(minutes=30),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=WARM_READY_TIMEOUT,
            connection_config=connection_config,
            volumes=[
                Volume(
                    name="pdata",
                    pvc=PVC(claim_name=claim_paused, storage_class="fsb-blk", storage="1Gi"),
                    mount_path="/mnt/pdata",
                )
            ],
            metadata={"origin": "fsb-volumes-e2e-paused-del"},
        )
        try:
            await _run_ok(sbx_p, "echo paused-delete-ok > /mnt/pdata/p.txt && sync")
            await sbx_p.pause()
            await _wait_until(
                lambda: _state_is(manager, sbx_p.id, "Paused"),
                timedelta(minutes=4),
                "sandbox Paused before delete",
            )
        finally:
            await _kill_and_wait_gone(manager, sbx_p.id)

        reattached = await Sandbox.create_from_template(
            PRIMARY_PCI_TEMPLATE_ID,
            timeout=timedelta(minutes=20),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=WARM_READY_TIMEOUT,
            connection_config=connection_config,
            volumes=[
                Volume(
                    name="pdata",
                    pvc=PVC(claim_name=claim_paused, create_if_not_exists=False),
                    mount_path="/mnt/pdata",
                )
            ],
            metadata={"origin": "fsb-volumes-e2e-paused-reattach"},
        )
        try:
            assert (await _run_ok(reattached, "cat /mnt/pdata/p.txt")).strip() == "paused-delete-ok"
        finally:
            await _kill_and_wait_gone(manager, reattached.id)

        # Part B: Abrupt Fastlet Pod termination leaves dead lease -> reconciled on demand.
        if not _kubectl_available():
            logger.info("kubectl unavailable; skipping Fastlet crash recovery part")
            return

        claim_crash = _claim("fastlet-crash")
        victim = await Sandbox.create_from_template(
            PRIMARY_PCI_TEMPLATE_ID,
            timeout=timedelta(minutes=30),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=WARM_READY_TIMEOUT,
            connection_config=connection_config,
            volumes=[
                Volume(
                    name="cdata",
                    pvc=PVC(claim_name=claim_crash, storage_class="fsb-blk", storage="1Gi"),
                    mount_path="/mnt/cdata",
                )
            ],
            metadata={"origin": "fsb-volumes-e2e-crash-victim"},
        )
        try:
            await _run_ok(victim, "echo survived-crash > /mnt/cdata/c.txt && sync")
            _, fastlet_pod = _sandbox_node_and_fastlet(victim.id)
            assert fastlet_pod, f"could not determine Fastlet Pod for sandbox {victim.id}"
            logger.info("simulating Fastlet crash: force-deleting pod %s", fastlet_pod)
            _kubectl(
                "-n",
                VOLUME_KUBE_NS,
                "delete",
                "pod",
                fastlet_pod,
                "--grace-period=0",
                "--force",
            )
        finally:
            await _kill_and_wait_gone(manager, victim.id, wait_timeout=timedelta(minutes=4))

        # Wait for a live Ready Fastlet pod (excluding the crashed one) before validating recovery.
        if VOLUME_POOL_NAME:
            await _wait_until(
                lambda: _pool_has_ready_fastlet(VOLUME_POOL_NAME, exclude_pod=fastlet_pod),
                timedelta(minutes=4),
                f"SandboxPool {VOLUME_POOL_NAME} has Ready fastlet",
            )

        # If the abrupt crash left needsRecovery=true, ROX must be rejected fail-closed
        # until an RWO mount recovers and clears needsRecovery.
        meta_before = _read_claim_meta(claim_crash)
        if meta_before and meta_before.get("needsRecovery") is True:
            with pytest.raises(SandboxApiException) as exc_rox_dirty:
                await Sandbox.create_from_template(
                    PRIMARY_PCI_TEMPLATE_ID,
                    timeout=timedelta(minutes=15),
                    secure_access=FSB_SECURE_ACCESS,
                    ready_timeout=WARM_READY_TIMEOUT,
                    connection_config=connection_config,
                    volumes=[
                        Volume(
                            name="cdata",
                            pvc=PVC(
                                claim_name=claim_crash,
                                create_if_not_exists=False,
                                access_modes=["ReadOnlyMany"],
                            ),
                            mount_path="/mnt/cdata",
                            read_only=True,
                        )
                    ],
                )
            _assert_api_error(exc_rox_dirty.value, status_code=409, code="VOLUME::IN_USE")

        # RWO create reconciles any dead lease on demand (fast-sandbox#524) and clears needsRecovery.
        recovered = await Sandbox.create_from_template(
            PRIMARY_PCI_TEMPLATE_ID,
            timeout=timedelta(minutes=20),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=WARM_READY_TIMEOUT,
            connection_config=connection_config,
            volumes=[
                Volume(
                    name="cdata",
                    pvc=PVC(claim_name=claim_crash, create_if_not_exists=False),
                    mount_path="/mnt/cdata",
                )
            ],
            metadata={"origin": "fsb-volumes-e2e-crash-recovered"},
        )
        try:
            assert (await _run_ok(recovered, "cat /mnt/cdata/c.txt")).strip() == "survived-crash"
        finally:
            await _kill_and_wait_gone(manager, recovered.id)

        # Post-recovery ROX mount must now succeed.
        rox_after = await Sandbox.create_from_template(
            PRIMARY_PCI_TEMPLATE_ID,
            timeout=timedelta(minutes=20),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=WARM_READY_TIMEOUT,
            connection_config=connection_config,
            volumes=[
                Volume(
                    name="cdata",
                    pvc=PVC(
                        claim_name=claim_crash,
                        create_if_not_exists=False,
                        access_modes=["ReadOnlyMany"],
                    ),
                    mount_path="/mnt/cdata",
                    read_only=True,
                )
            ],
            metadata={"origin": "fsb-volumes-e2e-crash-rox-after"},
        )
        try:
            assert (await _run_ok(rox_after, "cat /mnt/cdata/c.txt")).strip() == "survived-crash"
        finally:
            await _kill_and_wait_gone(manager, rox_after.id)


async def _open_fd_advanced(sandbox: Sandbox, ticks_before: int) -> bool:
    try:
        ticks_now = int((await _run_ok(sandbox, "wc -l < /mnt/state/open-fd.log")).strip())
        return ticks_now > ticks_before
    except Exception:  # noqa: BLE001
        return False


async def _sandbox_absent(manager: SandboxManager, sandbox_id: str) -> bool:
    try:
        await manager.get_sandbox_info(sandbox_id)
        return False
    except SandboxApiException as exc:
        return exc.status_code == 404


def _checkpoint_published(sandbox_id: str) -> bool:
    """Return True when the Sandbox CR checkpoint is remote-durable (Published)."""
    proc = _kubectl(
        "-n",
        VOLUME_KUBE_NS,
        "get",
        "sandbox",
        sandbox_id,
        "-o",
        "json",
        check=False,
    )
    if proc.returncode != 0 or not proc.stdout.strip():
        return False
    doc = json.loads(proc.stdout)
    runtime = (doc.get("status") or {}).get("runtime") or {}
    ckpt = runtime.get("checkpoint") or {}
    if not ckpt.get("manifestRef"):
        return False
    pub_state = ckpt.get("publishState") or ""
    return pub_state in ("", "Published")


def _pool_has_ready_fastlet(pool_name: str, *, exclude_pod: str = "") -> bool:
    proc = _kubectl(
        "-n",
        VOLUME_KUBE_NS,
        "get",
        "pods",
        "-l",
        f"app=sandbox-fastlet,fast-sandbox.io/pool={pool_name}",
        "-o",
        "json",
        check=False,
    )
    if proc.returncode != 0 or not proc.stdout.strip():
        return False
    items = json.loads(proc.stdout).get("items") or []
    for pod in items:
        meta = pod.get("metadata") or {}
        if meta.get("deletionTimestamp"):
            continue
        if exclude_pod and meta.get("name") == exclude_pod:
            continue
        for cond in (pod.get("status") or {}).get("conditions") or []:
            if cond.get("type") == "Ready" and cond.get("status") == "True":
                return True
    return False
