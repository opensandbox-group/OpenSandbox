# Copyright 2026 The OpenSandbox Authors
# SPDX-License-Identifier: Apache-2.0
"""Opt-in 4096-subject capacity, recovery, churn and burst check against a mitmdump subprocess.

Run `python3 tests/subject_capacity_runtime.py` from components/egress with the
egress image's Python and mitmdump in a disposable network namespace.
The workload uses the production subject receiver's Unix socket and a loopback-only TLS origin on port 443.
"""

import base64
import hashlib
import http.client
import json
import os
import secrets
import shutil
import socket
import subprocess
import tempfile
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

import bench_subject_revision as bench
import test_credential_bound_runtime as wire

CAPACITY = 4096
TRAFFIC_SUBJECT = CAPACITY - 2


class ReceiverClient:
    def __init__(self, path, token):
        self.path = path
        self.token = token
        self.sequence = 0

    def post(self, path, document, expected=200):
        with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as conn:
            conn.settimeout(10)
            conn.connect(self.path)
            client = http.client.HTTPConnection("localhost", timeout=10)
            client.sock = conn
            try:
                client.request(
                    "POST",
                    path,
                    json.dumps(document),
                    {
                        "Authorization": "Bearer " + self.token,
                        "Content-Type": "application/json",
                    },
                )
                response = client.getresponse()
                value = json.loads(response.read())
                if response.status != expected:
                    raise AssertionError(f"{path} returned {response.status}, expected {expected}")
                return value
            finally:
                client.close()

    def lifecycle(self, operation, index, expected=200):
        self.sequence += 1
        document = {
            "controlGeneration": bench.CONTROL,
            "lifecycleSequence": self.sequence,
            "target": subject(index),
        }
        if operation == "register":
            document["sourceAddresses"] = ["127.0.0.1" if index == TRAFFIC_SUBJECT else bench.address(index)]
        reply = self.post("/v2/subjects/" + operation, document, expected)
        assert reply["lifecycleSequence"] == self.sequence
        return reply["result"]["outcome"]

    def install(self, index, epoch):
        raw = bench.payload(1, version=epoch)
        if index == TRAFFIC_SUBJECT:
            raw = wire.decision_payload([wire.binding(wire.SECRET_ONE)], [wire.SECRET_ONE], epoch)
        revision = {
            "controlGeneration": bench.CONTROL,
            "subjectGeneration": bench.target(index).subject_generation,
            "decisionEpoch": epoch,
            "vaultRevision": epoch,
            "policyEpoch": 0,
            "digest": hashlib.sha256(raw).hexdigest(),
        }
        command = {"target": subject(index), "revision": revision}
        for operation in ("prepare", "commit"):
            body = dict(command)
            if operation == "prepare":
                body["payload"] = base64.b64encode(raw).decode()
            reply = self.post("/v2/revisions/" + operation, body)
            assert reply["revision"] == revision
        return revision

    def active(self, index, expected=200):
        return self.post(
            "/v2/revisions/active", {"controlGeneration": bench.CONTROL, "target": subject(index)}, expected
        )


def subject(index):
    item = bench.target(index)
    return {"subjectKey": item.subject_key, "subjectGeneration": item.subject_generation}


def probe(origin, bound):
    host = wire.BOUND if bound else wire.UNBOUND
    conn = origin.connect(sni=host, trust="mitm" if bound else "origin")
    try:
        status, body = conn.request("GET", "/v1/probe", host)
        assert status == 200
        assert body["private_token"] == (wire.SECRET_ONE if bound else "")
    finally:
        conn.close()


def check(client, origin):
    start = time.monotonic()
    revisions = {}
    for i in range(CAPACITY):
        assert client.lifecycle("register", i) == "registered"
        revisions[i] = client.install(i, 1)
    fill_seconds = time.monotonic() - start
    assert client.lifecycle("register", CAPACITY, 503) == "subject_capacity_exhausted"
    assert client.active(CAPACITY, 404)["error"] == "subject_unknown"
    for bound in (True, False):
        probe(origin, bound)
    for i, revision in revisions.items():
        assert client.active(i)["revision"] == revision
    revisions[CAPACITY - 1] = client.install(CAPACITY - 1, 2)
    # Keep the same peak occupancy while recycling independently addressed subjects.
    start = time.monotonic()
    for i in range(64):
        assert client.lifecycle("unload", i) == "unloaded"
        del revisions[i]
        assert client.active(i, 404)["error"] == "subject_unknown"
        assert client.lifecycle("register", CAPACITY + i) == "registered"
        revisions[CAPACITY + i] = client.install(CAPACITY + i, 1)
    churn_seconds = time.monotonic() - start
    start = time.monotonic()
    indices = list(range(64, 192))
    with ThreadPoolExecutor(max_workers=4) as pool:
        for i, revision in zip(indices, pool.map(lambda i: client.install(i, 2), indices)):
            revisions[i] = revision
    burst_seconds = time.monotonic() - start
    for i, revision in revisions.items():
        assert client.active(i)["revision"] == revision
    assert len(revisions) == CAPACITY
    for i in range(32):
        probe(origin, i % 2 == 0)
    with ThreadPoolExecutor(max_workers=8) as pool:
        list(pool.map(lambda i: probe(origin, i % 2 == 0), range(32)))
    return {
        "active_checked_before_and_after": CAPACITY,
        "overflow_status": 503,
        "fresh_connections_sequential": 32,
        "fresh_connections_burst": 32,
        "connection_workers": 8,
        "overflow_outcome": "subject_capacity_exhausted",
        "recycled_slots": 64,
        "concurrent_writers": 4,
        "updated_subjects_in_burst": len(indices),
        "fill_seconds": fill_seconds,
        "churn_seconds": churn_seconds,
        "burst_seconds": burst_seconds,
    }


def main():
    executable = shutil.which("mitmdump")
    if not executable:
        raise SystemExit("mitmdump is required")
    if not __debug__:
        raise SystemExit("run without Python optimization so assertions are enabled")
    with tempfile.TemporaryDirectory(prefix="subject-scale-", dir="/tmp") as tmp:
        path = os.path.join(tmp, "receiver.sock")
        token = secrets.token_urlsafe(32)
        settings = {
            "MODE": "subject-v2",
            "SOCKET": path,
            "TOKEN": token,
            "CONTROL_GENERATION": bench.CONTROL,
            "MAX_SUBJECTS": str(CAPACITY),
            "MAX_SNAPSHOT_BYTES": str(bench.LIMIT),
            "RETAINED_PAYLOAD_BUDGET": str(2 * CAPACITY * bench.LIMIT),
            "TLS_ADMISSION": "true",
            "TLS_CAPACITY": "32",
            "PROCESS_TLS_CAPACITY": "32768",
            "DRAIN_TIMEOUT_SECONDS": "30",
        }
        env = {k: v for k, v in os.environ.items() if not k.startswith("OPENSANDBOX_")}
        env.update({"OPENSANDBOX_EGRESS_SUBJECT_REVISION_" + k: v for k, v in settings.items()})
        env["OPENSANDBOX_EGRESS_MITMPROXY_PASSTHROUGH_HOSTS"] = "[]"
        origin = wire.LiveRuntimeHarness(Path(tmp))
        try:
            args = [
                executable,
                "--mode",
                "regular",
                "--listen-host",
                "127.0.0.1",
                "--listen-port",
                str(origin.proxy_port),
                "--set",
                "confdir=" + str(Path(tmp) / "ca"),
                "--set",
                "connection_strategy=lazy",
                "--set",
                "http2=false",
                "--set",
                "ssl_verify_upstream_trusted_ca=" + str(Path(tmp) / "origin-ca.pem"),
                "-s",
                str(wire.MITMSCRIPTS / "system.py"),
                "-s",
                str(wire.MITMSCRIPTS / "subject_runtime.py"),
            ]
            with subprocess.Popen(
                args, env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL
            ) as child:
                try:
                    deadline = time.monotonic() + 15
                    while not os.path.exists(path):
                        if child.poll() is not None or time.monotonic() >= deadline:
                            raise RuntimeError("mitmdump did not start its subject receiver")
                        time.sleep(0.02)
                    client = ReceiverClient(path, token)
                    result = check(client, origin)
                finally:
                    child.terminate()
                    try:
                        child.wait(5)
                    except subprocess.TimeoutExpired:
                        child.kill()
                        child.wait()
                        raise RuntimeError("mitmdump did not stop gracefully")
            if child.returncode != 0:
                raise RuntimeError(f"mitmdump exited with {child.returncode}")
        finally:
            origin.stop()
        print(json.dumps(result))


if __name__ == "__main__":
    main()
