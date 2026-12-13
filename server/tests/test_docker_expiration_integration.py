# Copyright 2025 The OpenSandbox Authors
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


"""Measure expiration against an isolated Docker daemon on either implementation.

Set OPENSANDBOX_TEST_DOCKER=1 and DOCKER_HOST, and preload python:3.12-slim.
Set OPENSANDBOX_TEST_SECOND_DOCKER_HOST to a second isolated daemon for the
cross-daemon cleanup regression.
Keep the daemon idle and run the baseline and candidate sequentially with -s.
Pass the baseline pytest output as OPENSANDBOX_TTL_BASELINE_METRICS for the
candidate to enforce the p95 budget for each batch size.
"""

import json
import math
import os
import subprocess
import sys
import threading
import time
from contextlib import suppress
from datetime import datetime, timedelta, timezone
from pathlib import Path, PurePosixPath
from queue import Empty, Queue
from statistics import median
from uuid import uuid4

import docker
import pytest
from docker.errors import APIError, NotFound

from opensandbox_server.api.schema import RenewSandboxExpirationRequest
from opensandbox_server.config import AppConfig, RuntimeConfig
from opensandbox_server.services.constants import (
    SANDBOX_EXPIRES_AT_LABEL,
    SANDBOX_ID_LABEL,
    SANDBOX_MANAGED_VOLUMES_LABEL,
    SANDBOX_MANUAL_CLEANUP_LABEL,
    SANDBOX_OSSFS_MOUNTS_LABEL,
)
from opensandbox_server.services.docker import DockerSandboxService
from opensandbox_server.services.docker import metadata as docker_metadata
from opensandbox_server.services.docker.networking import EGRESS_SIDECAR_LABEL

pytestmark = pytest.mark.skipif(
    os.environ.get("OPENSANDBOX_TEST_DOCKER") != "1",
    reason="requires explicit real Docker opt-in",
)
RUN_LABEL = "opensandbox.io/ttl-integration-run"
WORKER_LIMIT = 4
METRICS_PREFIX = "TTL_METRICS "
VOLUME_INSTANCE_ID_LABEL = "opensandbox.io/volume-instance-id"
LEGACY_VOLUME_REFERENCE_FOR_LABEL = "opensandbox.io/legacy-volume-reference-for"


@pytest.fixture
def docker_batch(tmp_path, monkeypatch):
    assert os.environ.get("DOCKER_HOST"), "DOCKER_HOST must point to the isolated test daemon"
    client = docker.DockerClient.from_env()
    run_id = uuid4().hex
    filters = {"label": f"{RUN_LABEL}={run_id}"}
    monkeypatch.setattr(docker_metadata, "DEFAULT_STORE_DIR", tmp_path)
    monkeypatch.setattr(docker, "from_env", lambda: client)
    try:
        client.images.get("python:3.12-slim")
        yield client, run_id, filters
    finally:
        refs = client.containers.list(all=True, filters={"label": LEGACY_VOLUME_REFERENCE_FOR_LABEL})
        for ref in refs:
            if ref.labels[LEGACY_VOLUME_REFERENCE_FOR_LABEL].startswith(f"ttl-{run_id}-"):
                ref.remove(force=True, v=True)
        for container in client.containers.list(all=True, filters=filters):
            try:
                container.remove(force=True)
            except NotFound:
                pass
        for volume in client.volumes.list(filters=filters):
            try:
                volume.remove()
            except NotFound:
                pass
        client.close()


def seed_sandbox(
    client, run_id, index, expires_at, *, extra_labels=None, volumes=None, image="python:3.12-slim"
):
    # Seed the same managed container format for both revisions. This keeps
    # execd bootstrap and image pulls out of the expiration measurement.
    sandbox_id = f"ttl-{run_id}-{index}"
    container = client.containers.run(
        image,
        ["sleep", "600"],
        name=f"sandbox-{sandbox_id}",
        labels={
            SANDBOX_ID_LABEL: sandbox_id,
            RUN_LABEL: run_id,
            **({SANDBOX_EXPIRES_AT_LABEL: expires_at.isoformat()} if expires_at else {}),
            **(extra_labels or {}),
        },
        network_mode="none",
        volumes=volumes or {},
        detach=True,
    )
    return sandbox_id, container


def wait_for_removal(container, deadline):
    while time.time() < deadline:
        try:
            container.reload()
        except NotFound:
            return time.time()
        time.sleep(0.05)
    pytest.fail(f"container {container.name} was not removed before the deadline")


def create_managed_volume(client, run_id, *, legacy=False, **kwargs):
    labels = {RUN_LABEL: run_id, SANDBOX_MANAGED_VOLUMES_LABEL: "server"}
    if not legacy:
        labels[VOLUME_INSTANCE_ID_LABEL] = uuid4().hex
    return client.volumes.create(labels=labels, **kwargs)


def volume_bindings(client, volume, *, subpath=False):
    source = volume.name
    if subpath:
        client.containers.run(
            "python:3.12-slim", ["mkdir", "-p", "/volume/subdir"],
            volumes={volume.name: {"bind": "/volume", "mode": "rw"}},
            network_mode="none", remove=True,
        )
        source = str(PurePosixPath(volume.attrs["Mountpoint"]) / "subdir")
    return {source: {"bind": "/test-volume", "mode": "rw"}}


def new_service():
    return DockerSandboxService(
        config=AppConfig(runtime=RuntimeConfig(type="docker", execd_image="unused"))
    )


def renew(service, sandbox_id, expires_at):
    response = service.renew_expiration(
        sandbox_id, RenewSandboxExpirationRequest(expires_at=expires_at)
    )
    assert response.expires_at == expires_at


def process_thread_count():
    tasks = Path("/proc/self/task")
    return len(os.listdir(tasks)) if tasks.is_dir() else threading.active_count()


def check_budget(metrics):
    assert metrics["ttl_threads"] <= WORKER_LIMIT
    assert metrics["peak_docker_api_calls"] <= WORKER_LIMIT
    baseline_path = os.environ.get("OPENSANDBOX_TTL_BASELINE_METRICS")
    if baseline_path and metrics["batch"] == "simultaneous":
        baselines = []
        for line in Path(baseline_path).read_text(encoding="utf-8").splitlines():
            if METRICS_PREFIX in line:
                record = json.loads(line.split(METRICS_PREFIX, 1)[1])
                if record["size"] == metrics["size"] and record["batch"] == metrics["batch"]:
                    assert record["implementation"] == "timer"
                    baselines.append(record["p95_destroy_delay_seconds"])
        assert len(baselines) == 3, "expected three matching baseline rounds"
        assert metrics["p95_destroy_delay_seconds"] <= max(5, median(baselines) * 1.2)


@pytest.mark.parametrize("size", [32, 128])
@pytest.mark.parametrize("batch", ["staggered", "simultaneous"])
@pytest.mark.parametrize("round_number", [1, 2, 3])
def test_expiration_batch(docker_batch, monkeypatch, size, batch, round_number):
    client, run_id, filters = docker_batch
    provisional = datetime.now(timezone.utc) + timedelta(minutes=10)
    sandboxes = [seed_sandbox(client, run_id, index, provisional) for index in range(size)]
    events = Queue()
    stream = client.events(
        since=int(time.time()),
        decode=True,
        filters={
            **filters,
            "type": "container",
            "event": "destroy",
        },
    )

    def collect_events():
        for event in stream:
            events.put(event)

    reader = threading.Thread(target=collect_events, daemon=True)
    reader.start()
    stop_sampling = threading.Event()
    sampling_started = threading.Event()
    idle_threads = 0
    peak_threads = 0

    def sample_threads():
        nonlocal idle_threads, peak_threads
        idle_threads = peak_threads = process_thread_count()
        sampling_started.set()
        while not stop_sampling.wait(0.005):
            peak_threads = max(peak_threads, process_thread_count())

    sampler = threading.Thread(target=sample_threads, daemon=True)
    sampler.start()
    service = None
    in_expiration = threading.local()
    api_lock = threading.Lock()
    active_api_calls = 0
    peak_api_calls = 0
    send = client.api.send

    def tracked_send(*args, **kwargs):
        nonlocal active_api_calls, peak_api_calls
        if not (
            getattr(in_expiration, "active", False)
            or threading.current_thread().name.startswith("docker-expiration-")
        ):
            return send(*args, **kwargs)
        with api_lock:
            active_api_calls += 1
            peak_api_calls = max(peak_api_calls, active_api_calls)
        try:
            return send(*args, **kwargs)
        finally:
            with api_lock:
                active_api_calls -= 1

    try:
        assert sampling_started.wait(5)
        service = new_service()
        expire = service._expire_sandbox_locked

        def tracked_expire(*args, **kwargs):
            in_expiration.active = True
            try:
                return expire(*args, **kwargs)
            finally:
                in_expiration.active = False

        monkeypatch.setattr(service, "_expire_sandbox_locked", tracked_expire)
        monkeypatch.setattr(client.api, "send", tracked_send)
        first_deadline = datetime.now(timezone.utc) + timedelta(seconds=8)
        expected = {}
        for index, (sandbox_id, container) in enumerate(sandboxes):
            offset = 0 if batch == "simultaneous" else 4 * index / size
            expires_at = first_deadline + timedelta(seconds=offset)
            renew(service, sandbox_id, expires_at)
            expected[container.id] = expires_at.timestamp()
        assert datetime.now(timezone.utc) < first_deadline, "batch setup exceeded the TTL lead time"

        destroys = {}
        collect_until = max(expected.values()) + 45
        for _ in range(size):
            try:
                event = events.get(timeout=max(0.01, collect_until - time.time()))
            except Empty:
                break
            container_id = event["Actor"]["ID"]
            assert container_id in expected and container_id not in destroys
            destroys[container_id] = event["timeNano"] / 1e9
        delays = sorted(
            timestamp - expected[container_id] for container_id, timestamp in destroys.items()
        )
        missed = size - len(destroys)
        early = sum(delay < 0 for delay in delays)

        shared_scheduler = hasattr(service, "_expiration_scheduler")
        metrics = {
            "implementation": "shared" if shared_scheduler else "timer",
            "size": size,
            "batch": batch,
            "round": round_number,
            "peak_threads": peak_threads,
            "ttl_threads": peak_threads - idle_threads,
            "peak_docker_api_calls": peak_api_calls,
            "p95_destroy_delay_seconds": (
                round(delays[math.ceil(size * 0.95) - 1], 6) if not missed else None
            ),
            "batch_empty_seconds": (
                round(max(destroys.values()) - first_deadline.timestamp(), 6)
                if not missed
                else None
            ),
            "missed": missed,
            "early": early,
        }
        print(METRICS_PREFIX + json.dumps(metrics, sort_keys=True), flush=True)
        assert missed == 0, "missing main container destroy events"
        assert early == 0, "a main container was destroyed before its final expiresAt"
        assert client.containers.list(all=True, filters=filters) == []
        if shared_scheduler:
            check_budget(metrics)
    finally:
        if service is not None:
            for sandbox_id, _ in sandboxes:
                service._remove_expiration_tracking(sandbox_id)
            service.close()
        stop_sampling.set()
        sampler.join(5)
        stream.close()
        reader.join(5)


def test_renew_survives_original_deadline(docker_batch):
    client, run_id, _ = docker_batch
    original = datetime.now(timezone.utc) + timedelta(seconds=3)
    sandbox_id, container = seed_sandbox(client, run_id, 0, original)
    service = new_service()
    try:
        renewed = original + timedelta(seconds=40)
        renew(service, sandbox_id, renewed)
        assert datetime.now(timezone.utc) < original
        time.sleep(max(0, original.timestamp() - time.time()) + 0.5)
        container.reload()
        assert container.status == "running"
        assert service._metadata_store.get_expiration(sandbox_id) == renewed.isoformat()
        service.delete_sandbox(sandbox_id)
    finally:
        service.close()


def test_restart_recovers_expired_and_renewed_sandboxes(docker_batch, tmp_path):
    client, run_id, _ = docker_batch
    original = datetime.now(timezone.utc) + timedelta(seconds=6)
    expired_id, expired = seed_sandbox(client, run_id, 0, original)
    renewed_id, renewed = seed_sandbox(client, run_id, 1, original)
    renewed_until = original + timedelta(seconds=60)
    # A subprocess drops all outstanding background work, including baseline
    # timers, while keeping the same Docker daemon and on-disk overrides.
    program = """
import sys
from datetime import datetime
from pathlib import Path

from docker.errors import NotFound
from opensandbox_server.api.schema import RenewSandboxExpirationRequest
from opensandbox_server.config import AppConfig, RuntimeConfig
from opensandbox_server.services.docker import DockerSandboxService
from opensandbox_server.services.docker import metadata

phase, path, expired_id, renewed_id, renewed_until = sys.argv[1:]
metadata.DEFAULT_STORE_DIR = Path(path)
service = DockerSandboxService(
    config=AppConfig(runtime=RuntimeConfig(type="docker", execd_image="unused"))
)
try:
    if phase == "renew":
        service.renew_expiration(
            renewed_id, RenewSandboxExpirationRequest(expires_at=datetime.fromisoformat(renewed_until))
        )
    else:
        try:
            service.docker_client.containers.get("sandbox-" + expired_id)
        except NotFound:
            pass
        else:
            raise AssertionError("an expired sandbox survived startup recovery")
        assert service.docker_client.containers.get("sandbox-" + renewed_id).status == "running"
finally:
    service.close()
"""

    def run_phase(phase):
        subprocess.run(
            [
                sys.executable,
                "-c",
                program,
                phase,
                str(tmp_path),
                expired_id,
                renewed_id,
                renewed_until.isoformat(),
            ],
            check=True,
            timeout=30,
        )

    run_phase("renew")
    assert datetime.now(timezone.utc) < original
    time.sleep(max(0, original.timestamp() - time.time()) + 0.5)
    expired.reload()
    renewed.reload()
    assert expired.status == renewed.status == "running"
    run_phase("restore")
    with pytest.raises(NotFound):
        expired.reload()
    renewed.reload()
    assert renewed.status == "running"


@pytest.mark.parametrize("expires_in", [-1, 4, None], ids=["overdue", "future", "manual-only"])
def test_restart_restores_legacy_manual_cleanup_labels(docker_batch, expires_in):
    client, run_id, _ = docker_batch
    expires_at = (
        datetime.now(timezone.utc) + timedelta(seconds=expires_in)
        if expires_in is not None else None
    )
    # Old snapshot restores could inherit manual-cleanup=true from the image
    # even when the newly created container had an explicit expiration.
    sandbox_id, container = seed_sandbox(
        client, run_id, 0, expires_at, extra_labels={SANDBOX_MANUAL_CLEANUP_LABEL: "true"}
    )
    service = new_service()
    try:
        if expires_in == -1:
            with pytest.raises(NotFound):
                container.reload()
        else:
            container.reload()
            assert container.status == "running"
            assert service.get_sandbox(sandbox_id).expires_at == expires_at
            if expires_at is not None:
                assert datetime.now(timezone.utc) < expires_at
                observed = wait_for_removal(container, expires_at.timestamp() + 5)
                assert observed >= expires_at.timestamp()
    finally:
        service.close()


def test_slow_ossfs_cleanup_leaves_a_worker_for_termination(docker_batch, monkeypatch):
    client, run_id, _ = docker_batch
    provisional = datetime.now(timezone.utc) + timedelta(minutes=10)
    slow = {}
    for index in range(WORKER_LIMIT):
        mount = f"/mnt/ossfs/{run_id}/{index}"
        volume = create_managed_volume(client, run_id)
        sandbox_id, app = seed_sandbox(
            client, run_id, index, provisional,
            extra_labels={
                SANDBOX_OSSFS_MOUNTS_LABEL: json.dumps([mount]),
                SANDBOX_MANAGED_VOLUMES_LABEL: json.dumps([volume.name]),
            },
        )
        sidecar = client.containers.create(
            "python:3.12-slim",
            labels={RUN_LABEL: run_id, EGRESS_SIDECAR_LABEL: sandbox_id},
            network_mode="none",
        )
        slow[mount] = (sandbox_id, app, sidecar, volume)
    ordinary_id, ordinary = seed_sandbox(client, run_id, "ordinary", provisional)
    service = new_service()
    entered = Queue()
    finished = Queue()
    release = threading.Event()
    release_mount = service._release_ossfs_mount
    delete_metadata = service._metadata_store.delete

    def wait_for_unmount(mount):
        entered.put(mount)
        assert release.wait(30), "timed out waiting to unblock OSSFS cleanup"
        release_mount(mount)

    def record_metadata_delete(sandbox_id):
        delete_metadata(sandbox_id)
        finished.put(sandbox_id)

    monkeypatch.setattr(service, "_release_ossfs_mount", wait_for_unmount)
    monkeypatch.setattr(service._metadata_store, "delete", record_metadata_delete)
    try:
        slow_deadline = datetime.now(timezone.utc) + timedelta(seconds=2)
        for sandbox_id, _, _, _ in slow.values():
            renew(service, sandbox_id, slow_deadline)

        # Occupy all workers that can run cleanup and leave another slow job queued.
        for _ in range(WORKER_LIMIT - 1):
            mount = entered.get(timeout=10)
            sandbox_id, app, sidecar, volume = slow[mount]
            with pytest.raises(NotFound):
                app.reload()
            with pytest.raises(NotFound):
                sidecar.reload()
            volume.reload()
            assert service._metadata_store.get_expiration(sandbox_id) == slow_deadline.isoformat()
        for _, app, _, _ in slow.values():
            wait_for_removal(app, slow_deadline.timestamp() + 5)

        deadline = datetime.now(timezone.utc) + timedelta(seconds=1)
        renew(service, ordinary_id, deadline)
        observed = wait_for_removal(ordinary, deadline.timestamp() + 5)
        delay = observed - deadline.timestamp()
        assert 0 <= delay <= 5
        print(f"TTL_MIXED termination_delay_seconds={delay:.3f}", flush=True)

        release.set()
        expected = {ordinary_id, *(sandbox_id for sandbox_id, *_ in slow.values())}
        assert {finished.get(timeout=10) for _ in expected} == expected
        for sandbox_id, _, sidecar, volume in slow.values():
            with pytest.raises(NotFound):
                sidecar.reload()
            with pytest.raises(NotFound):
                volume.reload()
            assert service._metadata_store.get_expiration(sandbox_id) is None
        assert not service._ossfs_mount_ref_counts
    finally:
        release.set()
        service.close()


@pytest.mark.parametrize("volume_kind", ["tagged", "legacy", "legacy-subpath"])
def test_restart_recovers_cleanup_backlog_after_shutdown(docker_batch, tmp_path, volume_kind):
    client, run_id, filters = docker_batch
    slow_ids = []
    ordinary_ids = []
    provisional = datetime.now(timezone.utc) + timedelta(minutes=10)
    for index in range(WORKER_LIMIT - 1 + 10):
        slow = index < WORKER_LIMIT - 1
        volume = create_managed_volume(client, run_id, legacy=volume_kind != "tagged")
        labels = {SANDBOX_MANAGED_VOLUMES_LABEL: json.dumps([volume.name])}
        if slow:
            labels[SANDBOX_OSSFS_MOUNTS_LABEL] = json.dumps([f"/mnt/ossfs/{run_id}/{index}"])
        sandbox_id, _ = seed_sandbox(
            client, run_id, index, provisional, extra_labels=labels,
            volumes=volume_bindings(client, volume, subpath=volume_kind == "legacy-subpath"),
        )
        (slow_ids if slow else ordinary_ids).append(sandbox_id)

    program = """
import json
import os
import sys
import time
from datetime import datetime, timedelta, timezone
from pathlib import Path
from queue import Queue
from threading import Event

from opensandbox_server.api.schema import RenewSandboxExpirationRequest
from opensandbox_server.config import AppConfig, RuntimeConfig
from opensandbox_server.services.docker import DockerSandboxService
from opensandbox_server.services.docker import metadata

phase, path, filters, slow_ids, ordinary_ids = sys.argv[1:]
root = Path(path)
metadata.DEFAULT_STORE_DIR = root
filters = json.loads(filters)
service = DockerSandboxService(
    config=AppConfig(runtime=RuntimeConfig(type="docker", execd_image="unused"))
)
client = service.docker_client

def renew_all(ids):
    expires_at = datetime.now(timezone.utc) + timedelta(seconds=1)
    for sandbox_id in json.loads(ids):
        service.renew_expiration(sandbox_id, RenewSandboxExpirationRequest(expires_at=expires_at))
    return expires_at

if phase == "shutdown":
    entered = Queue()
    blocked = Event()

    def block_unmount(mount):
        entered.put(mount)
        blocked.wait()

    service._release_ossfs_mount = block_unmount
    renew_all(slow_ids)
    for _ in json.loads(slow_ids):
        entered.get(timeout=10)
    expires_at = renew_all(ordinary_ids)
    while client.api.containers(all=True, filters=filters):
        assert time.time() <= expires_at.timestamp() + 5, "termination exceeded the TTL budget"
        time.sleep(0.05)
    started = time.monotonic()
    service.close()
    elapsed = time.monotonic() - started
    print(f"TTL_SHUTDOWN seconds={elapsed:.3f}", flush=True)
    assert elapsed <= 1.25, "close exceeded its one-second budget"
    # Leave all three workers blocked when the process exits.
    os._exit(0)

try:
    deadline = time.monotonic() + 10
    while client.volumes.list(filters=filters) or any((root / "_expiration_cleanup").glob("*.json")):
        assert time.monotonic() <= deadline, "restart did not reclaim the pending volumes"
        time.sleep(0.05)
finally:
    service.close()
"""

    def run_phase(phase):
        subprocess.run(
            [
                sys.executable, "-c", program, phase, str(tmp_path), json.dumps(filters),
                json.dumps(slow_ids), json.dumps(ordinary_ids),
            ],
            check=True,
            timeout=30,
        )

    run_phase("shutdown")
    assert not client.containers.list(all=True, filters=filters)
    assert len(client.volumes.list(filters=filters)) == len(slow_ids) + len(ordinary_ids)

    if volume_kind != "tagged":
        volume.reload()
        created_at = volume.attrs["CreatedAt"]
        time.sleep(1.05)
        root = str(PurePosixPath(volume.attrs["Mountpoint"]).parent)
        client.containers.run(
            "python:3.12-slim",
            ["python", "-c", "import os; os.utime('/fixture'); os.utime('/fixture/_data')"],
            volumes={root: {"bind": "/fixture", "mode": "rw"}},
            network_mode="none", remove=True,
        )
        volume.reload()
        assert volume.attrs["CreatedAt"] != created_at

    run_phase("restore")
    assert not client.volumes.list(filters=filters)
    assert not client.containers.list(all=True, filters={"label": LEGACY_VOLUME_REFERENCE_FOR_LABEL})


def test_expiration_removes_legacy_subpath_volume(docker_batch):
    client, run_id, _ = docker_batch
    volume = create_managed_volume(client, run_id, legacy=True)
    mounts = volume_bindings(client, volume, subpath=True)
    expires_at = datetime.now(timezone.utc) + timedelta(seconds=2)
    _, app = seed_sandbox(
        client, run_id, "subpath", expires_at,
        extra_labels={SANDBOX_MANAGED_VOLUMES_LABEL: json.dumps([volume.name])},
        volumes=mounts,
    )
    assert app.attrs["Mounts"][0]["Type"] == "bind"
    service = new_service()
    try:
        wait_for_removal(app, expires_at.timestamp() + 5)
        deadline = time.monotonic() + 5
        while True:
            try:
                volume.reload()
            except NotFound:
                break
            assert time.monotonic() < deadline, "legacy subPath volume was not reclaimed"
            time.sleep(0.05)
    finally:
        service.close()


def test_expiration_reclaims_legacy_volume_after_workload_image_is_removed(docker_batch):
    client, run_id, _ = docker_batch
    source = client.containers.run(
        "python:3.12-slim", ["sleep", "60"], detach=True,
        labels={RUN_LABEL: run_id}, network_mode="none",
    )
    try:
        image = source.commit(repository=f"ttl-workload-{run_id}", tag="test")
    finally:
        source.remove(force=True, v=True)

    try:
        volume = create_managed_volume(client, run_id, legacy=True)
        _, app = seed_sandbox(
            client, run_id, "image-removed", datetime.now(timezone.utc) - timedelta(seconds=1),
            extra_labels={SANDBOX_MANAGED_VOLUMES_LABEL: json.dumps([volume.name])},
            volumes=volume_bindings(client, volume), image=image.id,
        )
        app.kill()
        client.images.remove(image.id, force=True)
        with pytest.raises(NotFound):
            client.images.get(image.id)
        app.reload()
        assert app.status == "exited"

        restored = new_service()
        try:
            with pytest.raises(NotFound):
                app.reload()
            with pytest.raises(NotFound):
                volume.reload()
        finally:
            restored.close()
    finally:
        with suppress(NotFound):
            client.images.remove(image.id, force=True)


def test_restart_keeps_legacy_cleanup_record_after_delete_fails(docker_batch, monkeypatch, tmp_path):
    client, run_id, _ = docker_batch
    volume = create_managed_volume(client, run_id, legacy=True)
    service = new_service()
    failed = threading.Event()
    try:
        sandbox_id, app = seed_sandbox(
            client, run_id, "failed-volume-delete", datetime.now(timezone.utc) - timedelta(seconds=1),
            extra_labels={SANDBOX_MANAGED_VOLUMES_LABEL: json.dumps([volume.name])},
            volumes=volume_bindings(client, volume),
        )
        cleanup = service._expire_sandbox_locked(sandbox_id)
        assert cleanup is not None
        with pytest.raises(NotFound):
            app.reload()
        remove_volume = client.api.remove_volume

        def fail_recorded_delete(name, **kwargs):
            if name == volume.name:
                assert not client.containers.list(
                    all=True, filters={"label": f"{LEGACY_VOLUME_REFERENCE_FOR_LABEL}={sandbox_id}"}
                )
                failed.set()
                raise APIError("injected volume removal failure after releasing reference")
            return remove_volume(name, **kwargs)

        with monkeypatch.context() as context:
            context.setattr(client.api, "remove_volume", fail_recorded_delete)
            with suppress(APIError):
                cleanup()
        assert failed.is_set()
    finally:
        service.close()

    record = tmp_path / "_expiration_cleanup" / f"{sandbox_id}.json"
    pending = record.read_text()
    inspected = threading.Event()
    inspect_volume = client.api.inspect_volume

    def observe_replay(name):
        result = inspect_volume(name)
        if name == volume.name:
            inspected.set()
        return result

    monkeypatch.setattr(client.api, "inspect_volume", observe_replay)
    restored = new_service()
    try:
        assert inspected.wait(5)
    finally:
        restored.close()

    assert record.read_text() == pending
    volume.reload()


@pytest.mark.parametrize("resource", ["volume", "ossfs"])
def test_metadata_write_failure_defers_cleanup_but_stops_workload(docker_batch, monkeypatch, resource):
    client, run_id, _ = docker_batch
    volume = create_managed_volume(client, run_id) if resource == "volume" else None
    if volume is not None:
        labels = {SANDBOX_MANAGED_VOLUMES_LABEL: json.dumps([volume.name])}
        volumes = {volume.name: {"bind": "/test-volume", "mode": "rw"}}
    else:
        labels = {SANDBOX_OSSFS_MOUNTS_LABEL: json.dumps([f"/mnt/ossfs/{run_id}"])}
        volumes = {}
    deadline = datetime.now(timezone.utc) + timedelta(seconds=2)
    _, ordinary = seed_sandbox(client, run_id, "ordinary", deadline)
    _, managed = seed_sandbox(
        client, run_id, "managed", deadline, extra_labels=labels, volumes=volumes,
    )
    attempted = threading.Event()

    def fail_write(path, data):
        attempted.set()
        raise OSError("metadata directory is read-only")

    def assert_cleanup_is_still_recoverable():
        managed.reload()
        assert managed.status == "exited"
        assert all(managed.labels[key] == value for key, value in labels.items())
        if volume is not None:
            volume.reload()

    with monkeypatch.context() as context:
        context.setattr(docker_metadata.DockerMetadataStore, "_write_file", staticmethod(fail_write))
        service = new_service()
        try:
            assert attempted.wait(5)
            wait_for_removal(ordinary, deadline.timestamp() + 5)
            assert_cleanup_is_still_recoverable()
        finally:
            service.close()

        attempted.clear()
        restarted = new_service()
        try:
            assert attempted.is_set()
            assert_cleanup_is_still_recoverable()
        finally:
            restarted.close()

    restored = new_service()
    try:
        with pytest.raises(NotFound):
            managed.reload()
        if volume is not None:
            with pytest.raises(NotFound):
                volume.reload()
        assert not restored._ossfs_mount_ref_counts
    finally:
        restored.close()


@pytest.mark.parametrize("legacy", [False, True], ids=["tagged", "legacy"])
def test_restart_preserves_replacement_volume(docker_batch, tmp_path, monkeypatch, legacy):
    client, run_id, _ = docker_batch
    volume = create_managed_volume(client, run_id, legacy=legacy)
    service = new_service()
    try:
        sandbox_id, app = seed_sandbox(
            client, run_id, "replaced", datetime.now(timezone.utc) - timedelta(seconds=1),
            extra_labels={SANDBOX_MANAGED_VOLUMES_LABEL: json.dumps([volume.name])},
            volumes={volume.name: {"bind": "/test-volume", "mode": "rw"}},
        )
        if legacy:
            time.sleep(1.05)
        assert service._expire_sandbox_locked(sandbox_id) is not None
        with pytest.raises(NotFound):
            app.reload()
    finally:
        service.close()
    record = tmp_path / "_expiration_cleanup" / f"{sandbox_id}.json"
    assert record.exists()
    volume.reload()
    original_time = volume.attrs["CreatedAt"]
    if legacy:
        refs = client.containers.list(
            all=True, filters={"label": f"{LEGACY_VOLUME_REFERENCE_FOR_LABEL}={sandbox_id}"}
        )
        for ref in refs:
            with pytest.raises(APIError) as error:
                volume.remove()
            assert error.value.status_code == 409
            ref.remove(v=True)
    volume.remove()
    replacement = create_managed_volume(client, run_id, legacy=legacy, name=volume.name)
    inspected = threading.Event()
    if legacy:
        inspect_volume = client.api.inspect_volume

        def report_same_creation_time(name):
            info = inspect_volume(name)
            if name == replacement.name:
                info["CreatedAt"] = original_time
                inspected.set()
            return info

        monkeypatch.setattr(client.api, "inspect_volume", report_same_creation_time)
    restored = new_service()
    try:
        if legacy:
            assert inspected.wait(5)
        else:
            deadline = time.monotonic() + 5
            while record.exists() and time.monotonic() < deadline:
                time.sleep(0.05)
    finally:
        restored.close()
    assert record.exists() == legacy
    replacement.reload()


def test_restart_ignores_cleanup_from_another_daemon(docker_batch, monkeypatch, tmp_path):
    other_host = os.environ.get("OPENSANDBOX_TEST_SECOND_DOCKER_HOST")
    if not other_host:
        pytest.skip("requires a second isolated Docker daemon")
    client, run_id, _ = docker_batch
    volume = create_managed_volume(client, run_id)
    other = docker.DockerClient(base_url=other_host)
    foreign_volume = None
    try:
        assert other.info()["ID"] != client.info()["ID"]
        # Use the same name and labels, even the instance label, so only the
        # daemon identity can prevent this volume from being reclaimed.
        foreign_volume = other.volumes.create(name=volume.name, labels=volume.attrs["Labels"])

        service = new_service()
        try:
            sandbox_id, _ = seed_sandbox(
                client, run_id, "foreign", datetime.now(timezone.utc) - timedelta(seconds=1),
                extra_labels={SANDBOX_MANAGED_VOLUMES_LABEL: json.dumps([volume.name])},
                volumes={volume.name: {"bind": "/test-volume", "mode": "rw"}},
            )
            assert service._expire_sandbox_locked(sandbox_id) is not None
        finally:
            service.close()
        record = tmp_path / "_expiration_cleanup" / f"{sandbox_id}.json"
        assert record.exists()

        with monkeypatch.context() as context:
            context.setattr(docker, "from_env", lambda: other)
            elsewhere = new_service()
            try:
                # A daemon with no managed containers must not queue foreign cleanup.
                assert not elsewhere._expiration_scheduler._workers
                foreign_volume.reload()
                assert record.exists()
            finally:
                elsewhere.close()

        restored = new_service()
        try:
            deadline = time.monotonic() + 5
            while record.exists() and time.monotonic() < deadline:
                time.sleep(0.05)
            assert not record.exists()
            with pytest.raises(NotFound):
                volume.reload()
            foreign_volume.reload()
        finally:
            restored.close()
    finally:
        if foreign_volume is not None:
            try:
                foreign_volume.remove()
            except NotFound:
                pass
        other.close()
