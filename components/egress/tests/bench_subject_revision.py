#!/usr/bin/env python3
# Copyright 2026 The OpenSandbox Authors
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at http://www.apache.org/licenses/LICENSE-2.0
"""Opt-in subject publication baseline; JSONL on stdout, never a CI timing gate.

Setup batches lifecycle registration by suppressing publication until the end.
Every subject has a real receiver and TLS registry, one IPv4 source, and no live
connections. Background subjects have active-empty snapshots; only the changed subject has
a B-binding snapshot. Setup and count
instrumentation are excluded from timing. --ipc serves the production Unix IPC
receiver for the Go subjectbench build-tag benchmarks.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import platform
import resource
import sys
import threading
import time
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "mitmscripts"))
from subject_revision import SubjectRevisionOwner, Target
from revision_receiver import Revision
from subject_admission import SubjectRegistry

CONTROL = "subject-benchmark"
LIMIT = 262144


def target(i):
    return Target(f"s-bench-{i:05d}", f"generation-{i:05d}")


def address(i):
    return f"10.20.{i // 256}.{i % 256}"


def command(owner, operation, item, i=None):
    seq = owner.lifecycle_status(CONTROL)["lastSequence"] + 1
    value = {"controlGeneration": CONTROL, "lifecycleSequence": seq,
             "target": {"subjectKey": item.subject_key, "subjectGeneration": item.subject_generation}}
    if operation == "register" and i is not None:
        value["sourceAddresses"] = [address(i)]
    raw = json.dumps(value, separators=(",", ":")).encode()
    receipt = owner.lifecycle(operation, raw)
    assert receipt["result"]["httpStatus"] == 200, receipt


def payload(bindings, version=1):
    return json.dumps({
        "version": 1, "vaultRevision": version, "effectivePolicyEpoch": 0,
        "interceptionMode": "credential-bound", "state": "active",
        "tlsBindingHostSelectors": ["api.example.com"],
        "fullRenderedBindings": [{"name": f"binding-{i:04d}",
            "match": {"schemes": ["https"], "hosts": ["api.example.com"],
                      "methods": ["GET"], "paths": [f"/api/{i}/*"]},
            "headers": [{"name": "X-Benchmark", "value": "fixture-value"}]} for i in range(bindings)],
        "redactions": ["fixture-value"],
    }, separators=(",", ":")).encode()


def prepare(owner, item, epoch, raw):
    value = json.loads(raw)
    revision = Revision(CONTROL, item.subject_generation, epoch, value["vaultRevision"], 0,
                        hashlib.sha256(raw).hexdigest())
    owner.prepare(item, revision, raw)
    return revision


def seed(n, capacity=None):
    capacity = n if capacity is None else capacity
    owner = SubjectRevisionOwner(CONTROL, max_subjects=capacity + 1, max_snapshot_bytes=LIMIT,
        retained_payload_budget=2 * (capacity + 1) * LIMIT, tls_capacity=8,
        process_tls_capacity=8 * (capacity + 1), static_passthrough=())
    publish = owner._publish_entry
    owner._publish_entry = lambda entry: None
    try:
        for i in range(n):
            command(owner, "register", target(i), i)
            empty = b'{"version":1,"vaultRevision":0,"effectivePolicyEpoch":0,"interceptionMode":"credential-bound","state":"active-empty","tlsBindingHostSelectors":[],"fullRenderedBindings":[],"redactions":[]}'
            owner.commit(target(i), prepare(owner, target(i), 1, empty))
    finally:
        owner._publish_entry = publish
    for entry in owner._entries.values():
        publish(entry)
    assert len(owner._source_index) == n
    return owner


def emit(value):
    print(json.dumps(value, separators=(",", ":")), flush=True)


def maxrss_kib(usage):
    # Darwin reports ru_maxrss in bytes. Linux already reports KiB.
    return usage.ru_maxrss // 1024 if sys.platform == "darwin" else usage.ru_maxrss


class CountMap(dict):
    visits = 0

    def __iter__(self):
        for key in super().__iter__():
            self.visits += 1
            yield key

    def keys(self):
        for key in super().keys():
            self.visits += 1
            yield key

    def items(self):
        for item in super().items():
            self.visits += 1
            yield item

    def values(self):
        for entry in super().values():
            self.visits += 1
            yield entry


def sample_operation(owner, name, raw, epoch, count=False):
    item = target(0)
    extra = target(len(owner._entries))
    if name != "register":
        revision = prepare(owner, item, epoch, raw)
        if name != "commit":
            owner.commit(item, revision)
    if count:
        owner._entries = CountMap(owner._entries)
    calls = [0]
    original = SubjectRegistry.publish_dispatch

    def publish(registry, snapshot, view=None):
        calls[0] += 1
        return original(registry, snapshot, view)

    def execute():
        if name == "commit":
            owner.commit(item, revision)
        elif name == "register":
            command(owner, name, extra, len(owner._entries))
        else:
            command(owner, name, item)

    if count:
        with patch.object(SubjectRegistry, "publish_dispatch", publish):
            execute()
        result = {"entry_visits": owner._entries.visits, "publish_dispatch_calls": calls[0]}
        owner._entries = dict(owner._entries)
    else:
        cpu, wall = time.thread_time_ns(), time.perf_counter_ns()
        execute()
        result = {"wall_ns": time.perf_counter_ns() - wall, "cpu_ns": time.thread_time_ns() - cpu}
    if name == "register":
        command(owner, "unload", extra)
    elif name == "unload":
        command(owner, "register", item, 0)
    return result


def quantiles(values):
    ordered = sorted(values)
    assert ordered
    return {"samples": len(ordered), "p50_ns": ordered[(len(ordered)-1)//2],
            "p99_ns": ordered[min(len(ordered)-1, int(len(ordered)*.99))], "max_ns": ordered[-1]}


def readers(owner, raw, changing, epoch, duration):
    ready, stop = threading.Event(), threading.Event()
    source, expected_target = address(0), target(0)
    rows, errors = [], []

    def read():
        try:
            previous = time.perf_counter_ns()
            ready.set()
            while not stop.is_set():
                start = time.perf_counter_ns()
                found = owner.lookup_source(source)
                end = time.perf_counter_ns()
                assert found is not None and found.target == expected_target
                rows.append((start, end, start - previous))
                previous = start
        except BaseException as exc:
            errors.append(str(exc))

    thread = threading.Thread(target=read)
    thread.start()
    assert ready.wait(5)
    start = time.perf_counter_ns()
    deadline = start + int(duration * 1e9)
    cpu = time.thread_time_ns()
    changes = 0
    if changing:
        while time.perf_counter_ns() < deadline:
            epoch += 1
            owner.commit(target(0), prepare(owner, target(0), epoch, raw))
            changes += 1
    else:
        stop.wait(duration)
    end = time.perf_counter_ns()
    cpu = time.thread_time_ns() - cpu
    stop.set()
    thread.join(5)
    assert not thread.is_alive() and not errors, errors
    # A call crossing the writer boundary remains included; gaps expose GIL
    # scheduling pauses even when the lookup itself starts after the pause.
    selected = [(a, b, gap) for a, b, gap in rows if b >= start and a <= end]
    assert selected
    return {"lookup": quantiles([b-a for a,b,_ in selected]),
            "reader_start_gap": quantiles([gap for _,_,gap in selected]),
            "writer_cpu_ns": cpu, "window_ns": end-start, "changes": changes,
            "next_epoch": epoch}


def ipc_child():
    import subject_revision_ipc as ipc
    config = json.loads(sys.stdin.readline())
    owner = seed(0, config["subjects"])
    entered, release = threading.Event(), threading.Event()
    fault = {"drop": False, "block": False, "drops": 0, "blocks": 0}
    original_reply = ipc._Handler._reply
    original_readback = owner.readback

    def reply(handler, status, value):
        if fault["drop"] and handler.path.endswith("/commit") and status == 200:
            fault["drop"] = False
            fault["drops"] += 1
            handler.close_connection = True
            return
        original_reply(handler, status, value)

    def readback(item):
        if fault["block"] and item == target(0):
            fault["block"] = False
            fault["blocks"] += 1
            entered.set()
            assert release.wait(10), "benchmark reconciliation release timed out"
        return original_readback(item)

    ipc._Handler._reply = reply
    owner.readback = readback
    server = ipc.Server(owner, config["socket"], config["token"],
                        request_timeout=5, max_concurrent_requests=4)
    server.start()
    emit({"ready": True})
    try:
        for line in sys.stdin:
            op = json.loads(line)["command"]
            if op == "arm":
                entered.clear()
                release.clear()
                fault.update(drop=True, block=True)
                emit({"ready": True})
            elif op == "await-block":
                emit({"blocked": entered.wait(5)})
            elif op == "release":
                release.set()
                emit({"ready": True})
            elif op == "metrics":
                usage = resource.getrusage(resource.RUSAGE_SELF)
                emit({"cpu_ns": int((usage.ru_utime+usage.ru_stime)*1e9),
                      "maxrss_kib": maxrss_kib(usage), "drops": fault["drops"], "blocks": fault["blocks"]})
            else:
                raise ValueError("invalid benchmark control")
    finally:
        release.set()
        server.close()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--subjects", default="1,256,1024,2048,4096")
    parser.add_argument("--bindings", default="1,16,256")
    parser.add_argument("--repeats", type=int, default=5)
    parser.add_argument("--reader-seconds", type=float, default=.15)
    parser.add_argument("--gil-switch-seconds", type=float)
    parser.add_argument("--counts-only", action="store_true")
    parser.add_argument("--assert-max-visits", type=int)
    parser.add_argument("--assert-max-publishes", type=int)
    parser.add_argument("--ipc", action="store_true")
    args = parser.parse_args()
    if args.gil_switch_seconds is not None:
        if args.gil_switch_seconds <= 0:
            parser.error("--gil-switch-seconds must be positive")
        sys.setswitchinterval(args.gil_switch_seconds)
    if args.ipc:
        ipc_child()
        return
    emit({"kind": "environment", "python": sys.version, "machine": platform.machine(),
          "gil_switch_seconds": sys.getswitchinterval(), "load": os.getloadavg(),
          "background_subject_snapshot": "active-empty", "source_addresses_per_subject": 1})
    for n in map(int, args.subjects.split(",")):
        owner = seed(n)
        epoch = 1
        try:
            for bindings in map(int, args.bindings.split(",")):
                raw = payload(bindings)
                for repeat in range(args.repeats):
                    for name in ("register", "commit", "unload", "suspend"):
                        epoch += 1
                        counts = sample_operation(owner, name, raw, epoch, count=True)
                        if args.assert_max_visits is not None:
                            assert counts["entry_visits"] <= args.assert_max_visits, counts
                        if args.assert_max_publishes is not None:
                            assert counts["publish_dispatch_calls"] <= args.assert_max_publishes, counts
                        result = {"kind": "operation", "subjects": n, "bindings": bindings,
                                  "repeat": repeat, "operation": name, "payload_bytes": len(raw), **counts}
                        if not args.counts_only:
                            epoch += 1
                            result.update(sample_operation(owner, name, raw, epoch))
                        emit(result)
                    if not args.counts_only:
                        epoch += 1
                        owner.commit(target(0), prepare(owner, target(0), epoch, raw))
                        for changing in (False, True):
                            result = readers(owner, raw, changing, epoch, args.reader_seconds)
                            epoch = result.pop("next_epoch")
                            emit({"kind": "reader", "subjects": n, "bindings": bindings,
                                  "repeat": repeat, "changing": changing, **result})
                emit({"kind": "usage", "subjects": n, "bindings": bindings,
                      "maxrss_kib": maxrss_kib(resource.getrusage(resource.RUSAGE_SELF)),
                      "load": os.getloadavg()})
        finally:
            owner.close()


if __name__ == "__main__":
    main()
