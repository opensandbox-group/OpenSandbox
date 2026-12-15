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

"""Replay a BatchSandbox Pool workload for each candidate warm-capacity budget."""

import argparse
import heapq
import json
import sys
from collections import deque
from dataclasses import dataclass
from pathlib import Path
from typing import Optional


@dataclass(frozen=True)
class Request:
    arrival_seconds: int
    replicas: int
    hold_seconds: int


@dataclass(frozen=True)
class Candidate:
    buffer_min: int
    pool_max: int


@dataclass(frozen=True)
class Scenario:
    horizon_seconds: int
    warmup_seconds: int
    requests: list[Request]
    candidates: list[Candidate]


@dataclass(frozen=True)
class Metrics:
    immediate_replicas: int
    longest_wait_seconds: Optional[int]
    unfinished_batches: int
    unallocated_replicas: int
    ready_idle_pod_seconds: int


def read_object(value, name, fields):
    if not isinstance(value, dict):
        raise ValueError(f"{name}: expected an object")
    for field in fields:
        if field not in value:
            raise ValueError(f"{name}.{field}: missing field")
    for field in value:
        if field not in fields:
            raise ValueError(f"{name}: unexpected field {field!r}")
    return value


def read_list(value, name):
    if not isinstance(value, list):
        raise ValueError(f"{name}: expected an array")
    return value


def read_integer(value, name, minimum):
    if type(value) is not int or value < minimum:
        raise ValueError(f"{name}: expected an integer >= {minimum}")
    return value


def parse_scenario(data) -> Scenario:
    data = read_object(
        data, "scenario", ("horizon_seconds", "warmup_seconds", "requests", "candidates")
    )
    horizon = read_integer(data["horizon_seconds"], "horizon_seconds", 1)
    warmup = read_integer(data["warmup_seconds"], "warmup_seconds", 1)

    requests = []
    for index, value in enumerate(read_list(data["requests"], "requests")):
        name = f"requests[{index}]"
        request = read_object(value, name, ("arrival_seconds", "replicas", "hold_seconds"))
        arrival = read_integer(request["arrival_seconds"], f"{name}.arrival_seconds", 0)
        if arrival >= horizon:
            raise ValueError(f"{name}.arrival_seconds: must be less than horizon_seconds")
        replicas = read_integer(request["replicas"], f"{name}.replicas", 1)
        hold = read_integer(request["hold_seconds"], f"{name}.hold_seconds", 1)
        requests.append(Request(arrival, replicas, hold))

    candidates = []
    for index, value in enumerate(read_list(data["candidates"], "candidates")):
        name = f"candidates[{index}]"
        candidate = read_object(value, name, ("bufferMin", "poolMax"))
        buffer_min = read_integer(candidate["bufferMin"], f"{name}.bufferMin", 0)
        pool_max = read_integer(candidate["poolMax"], f"{name}.poolMax", 0)
        if buffer_min > pool_max:
            raise ValueError(f"{name}.bufferMin: must be <= {name}.poolMax")
        candidates.append(Candidate(buffer_min, pool_max))

    return Scenario(horizon, warmup, requests, candidates)


def replay(scenario: Scenario, candidate: Candidate) -> Metrics:
    horizon = scenario.horizon_seconds
    arrivals = deque(sorted(scenario.requests, key=lambda request: request.arrival_seconds))
    pending: deque[tuple[Request, int]] = deque()
    warmups: deque[tuple[int, int]] = deque()
    releases: list[tuple[int, int]] = []
    ready = candidate.buffer_min
    allocated = warming = unallocated = immediate = idle_seconds = previous = 0
    longest_wait = None

    while True:
        now = min(
            horizon,
            arrivals[0].arrival_seconds if arrivals else horizon,
            warmups[0][0] if warmups else horizon,
            releases[0][0] if releases else horizon,
        )
        idle_seconds += ready * (now - previous)
        if now == horizon:
            break
        previous = now

        while releases and releases[0][0] == now:
            _, replicas = heapq.heappop(releases)
            allocated -= replicas
        if warmups and warmups[0][0] == now:
            _, replicas = warmups.popleft()
            warming -= replicas
            ready += replicas
        while arrivals and arrivals[0].arrival_seconds == now:
            request = arrivals.popleft()
            pending.append((request, request.replicas))
            unallocated += request.replicas

        while ready and pending:
            request, remaining = pending.popleft()
            assigned = min(ready, remaining)
            ready -= assigned
            allocated += assigned
            unallocated -= assigned
            if request.arrival_seconds == now:
                immediate += assigned
            if assigned < remaining:
                pending.appendleft((request, remaining - assigned))
            else:
                wait = now - request.arrival_seconds
                longest_wait = wait if longest_wait is None else max(longest_wait, wait)
                heapq.heappush(releases, (now + request.hold_seconds, request.replicas))

        desired = min(candidate.pool_max, allocated + unallocated + candidate.buffer_min)
        to_start = desired - (allocated + ready + warming)
        if to_start > 0:
            warming += to_start
            warmups.append((now + scenario.warmup_seconds, to_start))

    return Metrics(immediate, longest_wait, len(pending), unallocated, idle_seconds)


def format_pod_hours(pod_seconds: int) -> str:
    hours, seconds = divmod(pod_seconds, 3600)
    millionths = (seconds * 1_000_000 + 1800) // 3600
    return f"{hours}.{millionths:06d}".rstrip("0").rstrip(".")


def markdown_report(scenario: Scenario) -> str:
    lines = [
        "| bufferMin | poolMax | Status | Immediate replicas | Longest batch wait (s) | "
        "Unfinished batches | Unallocated replicas | Ready idle Pod-hours |",
        "| ---: | ---: | --- | ---: | ---: | ---: | ---: | ---: |",
    ]
    total = sum(request.replicas for request in scenario.requests)
    for candidate in scenario.candidates:
        prefix = f"| {candidate.buffer_min} | {candidate.pool_max} |"
        oversized = next(
            (
                (index, request.replicas)
                for index, request in enumerate(scenario.requests)
                if request.replicas > candidate.pool_max
            ),
            None,
        )
        if oversized is not None:
            index, replicas = oversized
            lines.append(
                f"{prefix} Infeasible: requests[{index}] requires {replicas} replicas | | | | | |"
            )
            continue

        metrics = replay(scenario, candidate)
        wait = "—" if metrics.longest_wait_seconds is None else str(metrics.longest_wait_seconds)
        lines.append(
            f"{prefix} OK | {metrics.immediate_replicas}/{total} | {wait} | "
            f"{metrics.unfinished_batches} | {metrics.unallocated_replicas} | "
            f"{format_pod_hours(metrics.ready_idle_pod_seconds)} |"
        )
    return "\n".join(lines) + "\n"


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("scenario", type=Path, metavar="SCENARIO.json")
    path = parser.parse_args().scenario
    try:
        scenario = parse_scenario(json.loads(path.read_text(encoding="utf-8")))
    except OSError as error:
        print(f"{path}: {error.strerror}", file=sys.stderr)
        return 2
    except UnicodeDecodeError as error:
        line = error.object.count(b"\n", 0, error.start) + 1
        print(f"{path}: line {line}: expected UTF-8", file=sys.stderr)
        return 2
    except RecursionError:
        print(f"{path}: scenario: JSON nesting is too deep", file=sys.stderr)
        return 2
    except ValueError as error:
        print(f"{path}: {error}", file=sys.stderr)
        return 2

    sys.stdout.buffer.write(markdown_report(scenario).encode("utf-8"))
    return 0


if __name__ == "__main__":
    sys.exit(main())
