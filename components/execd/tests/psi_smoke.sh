#!/usr/bin/env bash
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

set -euo pipefail

cd "$(dirname "$0")/../../.."
repo="$PWD"
if [[ -n ${MSYSTEM:-} ]]; then
    repo="$(pwd -W)"
    export MSYS_NO_PATHCONV=1
fi
[[ $(docker info --format '{{.OSType}}/{{.CgroupVersion}}') == linux/2 ]] ||
    { echo "Requires a Linux Docker engine with cgroup v2" >&2; exit 1; }

run="osb-psi-$$"
target="$run-target"
control="$run-control"
fixture="$run-fixture"
python_image=python:3.12-slim

cleanup() {
    if [[ -n ${memory_high_path:-} ]]; then
        set_control "$memory_high_path" max || true
    fi
    docker rm -f "$target" "$control" "$fixture" >/dev/null 2>&1 || true
    docker network rm "$run" >/dev/null 2>&1 || true
    docker volume rm "$run-bin" "$run-data" >/dev/null 2>&1 || true
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

docker network create "$run" >/dev/null
docker volume create "$run-bin" >/dev/null
docker volume create "$run-data" >/dev/null
docker run --rm \
    --mount "type=bind,source=$repo,target=/repo,readonly" \
    -e GOPROXY -v "$run-bin:/build" -v osb-psi-gomod:/go/pkg/mod \
    -v osb-psi-gocache:/root/.cache/go-build -w /repo/components/execd \
    golang:1.26.11-bookworm go build -o /build/execd .

for sandbox in "$target" "$control"; do
    volumes=(-v "$run-bin:/build:ro")
    if [[ $sandbox == "$target" ]]; then
        volumes+=(-v "$run-data:/data")
    fi
    docker run -d --name "$sandbox" --network "$run" --user 65534:65534 \
        --memory 384m --memory-swap 384m "${volumes[@]}" "$python_image" /build/execd >/dev/null
    docker exec "$sandbox" sh -ec '
        test "$(cat /proc/self/cgroup)" = 0::/
        grep -q " /sys/fs/cgroup ro[, ]" /proc/self/mountinfo
        test "$(cut -d" " -f1 /sys/fs/cgroup/cpu.max)" = max
    '
done

# This fixture locates and adjusts only the two disposable Docker cgroups.
# Execd and the load generators use the normal container cgroup mount.
docker run -d --name "$fixture" --network "$run" --pid host --cgroupns host \
    --privileged "$python_image" sleep infinity >/dev/null

cgroup_dir() {
    local id pid
    id=$(docker inspect --format '{{.Id}}' "$1")
    pid=$(docker inspect --format '{{.State.Pid}}' "$1")
    docker exec "$fixture" sh -ec '
        path=$(sed -n "s/^0:://p" "/proc/$1/cgroup")
        case "$path" in
            */"$2"|*/docker-"$2".scope) printf "/sys/fs/cgroup%s" "$path" ;;
            *) echo "Cannot confirm Docker cgroup for PID $1" >&2; exit 1 ;;
        esac
    ' sh "$pid" "$id"
}
target_dir=$(cgroup_dir "$target")
control_dir=$(cgroup_dir "$control")

set_control() {
    docker exec "$fixture" sh -ec 'printf "%s\n" "$2" > "$1"' sh "$1" "$2"
}

observe() {
    docker exec -i "$fixture" python - "$target" "$control" "$target_dir" "$control_dir" "$@" <<'PY'
import http.client
import json
from pathlib import Path
import statistics
import sys
import threading
import time

target, control, target_dir, control_dir, phase, duration, focus, prior = sys.argv[1:]
fields = {
    "cpu": ("cpu_some_pressure_avg10", "some"),
    "memory": ("mem_full_pressure_avg10", "full"),
    "io": ("io_full_pressure_avg10", "full"),
}
groups = {target: Path(target_dir), control: Path(control_dir)}


def raw(path, system=False):
    result = {}
    for resource, (field, kind) in fields.items():
        filename = resource if system else f"{resource}.pressure"
        line = next(line for line in (path / filename).read_text().splitlines()
                    if line.split()[0] == kind)
        result[field] = float(dict(part.split("=") for part in line.split()[1:])["avg10"])
    return result


def get(connection):
    connection.request("GET", "/metrics")
    response = connection.getresponse()
    body = response.read()
    if response.status != 200:
        raise RuntimeError(f"GET /metrics: {response.status} {body!r}")
    return json.loads(body)


frames = []
watch_errors = []
finished = threading.Event()


def watch():
    try:
        conn = http.client.HTTPConnection(target, 44772, timeout=8)
        conn.request("GET", "/metrics/watch")
        response = conn.getresponse()
        assert response.status == 200, response.status
        while not finished.is_set():
            line = response.readline()
            if not line:
                raise RuntimeError("metrics watch closed")
            frames.append(json.loads(line))
    except Exception as exc:
        watch_errors.append(exc)


connections = {name: http.client.HTTPConnection(name, 44772, timeout=2) for name in groups}
for conn in connections.values():
    for attempt in range(30):
        try:
            get(conn)
            break
        except (OSError, RuntimeError, http.client.HTTPException):
            conn.close()
            if attempt == 29:
                raise
            time.sleep(0.2)

threading.Thread(target=watch, daemon=True).start()
samples = {name: {} for name in groups}
raw_samples = {name: [] for name in groups}
host = []
deadline = time.monotonic() + float(duration)
while time.monotonic() < deadline:
    for name, conn in connections.items():
        raw_samples[name].append((time.time_ns() // 1_000_000, raw(groups[name])))
        try:
            sample = get(conn)
        except (OSError, http.client.HTTPException):
            conn.close()
            continue
        samples[name][sample["timestamp"]] = sample
    host.append(raw(Path("/proc/pressure"), system=True))
    time.sleep(0.06)
finished.set()
assert not watch_errors, watch_errors
same = [frame for frame in frames if frame["timestamp"] in samples[target]]
assert len(same) >= 2 and all(samples[target][f["timestamp"]] == f for f in same), frames

for name, snapshots in samples.items():
    expected = {field for field, _ in fields.values()}
    if phase == "denied" and name == target:
        expected.remove(fields[focus][0])
    confirmed = 0
    for stamp, sample in snapshots.items():
        nearby = [values for when, values in raw_samples[name] if abs(when - stamp) <= 350]
        if not nearby:
            continue
        assert expected == {f for f, _ in fields.values() if f in sample}, (name, phase, sample)
        for field in expected:
            assert any(sample[field] == values[field] for values in nearby), (name, phase, sample, nearby)
        confirmed += 1
    assert confirmed >= 2, (name, confirmed)

summary = {}
for name, records in raw_samples.items():
    last = records[-1][0]
    summary[name] = {field: statistics.median(values[field] for when, values in records if when >= last - 2000)
                     for field, _ in fields.values()}
value = summary[target][fields[focus][0]]
host_peak = {field: max(values[field] for values in host) for field, _ in fields.values()}
if phase == "loaded":
    assert value > float(prior), (focus, "no increase in raw PSI", prior, value)
    assert value > summary[control][fields[focus][0]], (focus, "control also under pressure", summary)
elif phase == "unloaded":
    assert value < float(prior), (focus, "raw PSI did not decay", prior, value)
elif phase == "denied":
    assert host_peak[fields["cpu"][0]] > 0, "host CPU PSI stayed zero during the permission test"
print(json.dumps({"resource": focus, "phase": phase, "raw": summary,
                  "host_avg10_peak": host_peak, "matched_get_watch": len(same)}), file=sys.stderr)
print(value)
PY
}

load_code=$(cat <<'PY'
import mmap
import multiprocessing
import os
from pathlib import Path
import signal
import subprocess
import sys
import time

resource = sys.argv[1]
signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))
Path("/tmp/psi-load.pid").write_text(str(os.getpid()))

if resource == "cpu":
    os.sched_setaffinity(0, {min(os.sched_getaffinity(0))})

    def spin():
        while True:
            pass

    for _ in range(4):
        multiprocessing.Process(target=spin, daemon=True).start()
    time.sleep(120)
elif resource == "memory":
    # Refault file-backed pages so reclaim can make progress under memory.high.
    with open("/data/psi-memory", "rb") as backing:
        with mmap.mmap(backing.fileno(), 0, access=mmap.ACCESS_READ) as region:
            while True:
                for offset in range(0, len(region), mmap.PAGESIZE):
                    region[offset]
                region.madvise(mmap.MADV_DONTNEED)
else:
    while True:
        subprocess.run(
            ["dd", "if=/dev/zero", "of=/data/psi-smoke", "bs=1M", "count=64",
             "oflag=direct", "conv=notrunc", "status=none"], check=True,
        )
PY
)

start_load() {
    docker exec -d -u 0 "$target" sh -c 'exec python -c "$1" "$2" >/tmp/psi-load.log 2>&1' \
        sh "$load_code" "$1"
    docker exec -u 0 "$target" sh -ec '
        for i in $(seq 30); do
            if test -s /tmp/psi-load.pid && kill -0 "$(cat /tmp/psi-load.pid)" 2>/dev/null; then exit 0; fi
            sleep .1
        done
        cat /tmp/psi-load.log >&2
        exit 1
    '
}

stop_load() {
    docker exec -u 0 "$target" sh -ec '
        if ! kill -TERM "$(cat /tmp/psi-load.pid)"; then cat /tmp/psi-load.log >&2; exit 1; fi
        rm /tmp/psi-load.pid
    '
}

device=$(docker exec "$target" python -c 'import os; d = os.stat("/data").st_dev; print(f"{os.major(d)}:{os.minor(d)}")')
docker exec "$fixture" test -e "/sys/dev/block/$device"
docker exec -u 0 "$target" dd if=/dev/zero of=/data/psi-memory bs=1M count=256 oflag=direct status=none
for resource in memory cpu io; do
    idle=$(observe idle 5 "$resource" 0)
    if [[ $resource == io ]]; then
        set_control "$target_dir/io.max" "$device wbps=4194304"
    fi
    start_load "$resource"
    if [[ $resource == memory ]]; then
        memory_high_path="$target_dir/memory.high"
        set_control "$memory_high_path" 100663296
    fi
    loaded=$(observe loaded 14 "$resource" "$idle")
    case "$resource" in
        memory)
            set_control "$memory_high_path" max
            memory_high_path=
            ;;
        io) set_control "$target_dir/io.max" "$device wbps=max" ;;
    esac
    stop_load
    observe unloaded 12 "$resource" "$loaded" >/dev/null
done

start_load cpu
mode=$(docker exec "$fixture" stat -c %a "$target_dir/cpu.pressure")
docker exec "$fixture" chmod 000 "$target_dir/cpu.pressure"
docker exec "$target" test ! -r /sys/fs/cgroup/cpu.pressure
# Let the sampler replace its last snapshot after the mode changes.
sleep 2
observe denied 6 cpu 0 >/dev/null
docker exec "$fixture" chmod "$mode" "$target_dir/cpu.pressure"
sleep 2
observe restored 6 cpu 0 >/dev/null
stop_load
echo "PSI smoke passed"
