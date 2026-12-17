#!/bin/bash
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

# Integration smoke test for OSEP-0031 Phase 2 cgroup v2 QoS isolation.
# Builds a Linux execd binary matching the Docker daemon architecture and runs
# it inside a cgroup v2 container (--cgroupns=private --privileged) to verify:
#   1. Auto-mounting cgroup2 at /sys/fs/cgroup when unmounted (Firecracker path)
#   2. Two-leaf hierarchy (opensandbox-system / opensandbox-workload) and adaptive defaults
#   3. GET /v1/isolated/capabilities reporting hardening.cgroup_qos.state=active
#   4. POST /command atomic placement into 0::/opensandbox-workload (CLONE_INTO_CGROUP)
#   5. /ping responsiveness under 8-worker 1-vCPU contention
#   6. Workload-contained OOM kill leaving execd healthy
#   7. CPU throttling counters for base and workload quotas
#   8. Base throttling and system OOM detection after partial QoS setup
#   9. Visible ancestor budgets, workload throttling and workload-contained OOM
#
# Prerequisites: docker (with cgroup v2), go
#
# Usage:
#   bash components/execd/tests/cgroup_qos_smoke.sh
#
# Exit 0 on success, non-zero on failure.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
EXECD_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
SMOKE_IMAGE="${SMOKE_IMAGE:-python:3.12-slim}"
TMP_DIR="$(mktemp -d)"

cleanup() {
  rm -rf "${TMP_DIR}"
}
trap cleanup EXIT

CGROUP_VER="$(docker info --format '{{.CgroupVersion}}')"
if [[ "${CGROUP_VER}" != "2" ]]; then
  echo "FAIL: Docker daemon is not using cgroup v2 (got version=${CGROUP_VER})" >&2
  exit 1
fi

DOCKER_ARCH="$(docker info --format '{{.Architecture}}')"
case "${DOCKER_ARCH}" in
  x86_64|amd64)  TARGET_ARCH="amd64" ;;
  aarch64|arm64) TARGET_ARCH="arm64" ;;
  *)
    echo "Unsupported Docker architecture: ${DOCKER_ARCH}" >&2
    exit 1
    ;;
esac

echo ">> Building linux/${TARGET_ARCH} execd..."
(cd "${EXECD_DIR}" && GOOS=linux GOARCH="${TARGET_ARCH}" CGO_ENABLED=0 go build -o "${TMP_DIR}/execd" .)

cat >"${TMP_DIR}/verify.sh" <<'EOF'
#!/bin/sh
set -eu

cat >/tmp/isolation.toml <<'TOML'
[qos]
entrypoint = "high"

[qos.cgroup]
enabled = true
TOML

echo "=== [1] Simulate unmounted /sys/fs/cgroup (Firecracker cold boot) ==="
umount /sys/fs/cgroup
if mountpoint -q /sys/fs/cgroup 2>/dev/null; then
  echo "FAIL: /sys/fs/cgroup still mounted" >&2
  exit 1
fi

echo "=== [2] Start execd --init with [qos.cgroup] enabled=true ==="
EXECD_INIT=1 EXECD_ISOLATION_CONFIG=/tmp/isolation.toml \
  /usr/local/bin/execd --init --port 44772 -- /bin/sleep 300 >/tmp/execd.log 2>&1 &
EXECD_PID=$!

cleanup_execd() {
  kill "${EXECD_PID}" 2>/dev/null || true
}
trap cleanup_execd EXIT

ready=0
for _ in $(seq 1 50); do
  if python3 -c 'import urllib.request; urllib.request.urlopen("http://127.0.0.1:44772/ping", timeout=1)' 2>/dev/null; then
    ready=1
    break
  fi
  sleep 0.1
done
if [ "${ready}" -ne 1 ]; then
  echo "FAIL: execd did not become ready" >&2
  cat /tmp/execd.log >&2 || true
  exit 1
fi

echo "=== [3] Verify auto-mount and cgroup v2 hierarchy ==="
grep cgroup2 /proc/self/mounts
test "$(cat /proc/${EXECD_PID}/cgroup)" = "0::/opensandbox-system"
test "$(cat /sys/fs/cgroup/opensandbox-system/cpu.weight)" = "1000"
test "$(cat /sys/fs/cgroup/opensandbox-workload/cpu.weight)" = "100"
test "$(cat /sys/fs/cgroup/opensandbox-system/memory.low)" = "16777216"
test "$(cat /sys/fs/cgroup/opensandbox-workload/memory.max)" = "234881024"
test "$(cat /sys/fs/cgroup/opensandbox-workload/pids.max)" = "128"

python3 - <<'PY'
import json, urllib.request
with urllib.request.urlopen("http://127.0.0.1:44772/metrics", timeout=2) as response:
    metrics = json.load(response)
assert "workload_cpu_nr_throttled" not in metrics, metrics
assert "workload_cpu_throttled_usec" not in metrics, metrics
PY

echo "=== [4] Verify GET /v1/isolated/capabilities ==="
python3 - <<'PY'
import json, urllib.request
data = json.loads(urllib.request.urlopen("http://127.0.0.1:44772/v1/isolated/capabilities", timeout=2).read())
st = data["hardening"]["cgroup_qos"]
print("cgroup_qos:", json.dumps(st))
assert st["state"] == "active", st
assert "auto_mounted=true" in st["message"], st
PY

echo "=== [5] Verify POST /command atomic placement in /opensandbox-workload ==="
python3 - <<'PY'
import json, urllib.request
req = urllib.request.Request(
    "http://127.0.0.1:44772/command",
    data=json.dumps({"command": "cat /proc/self/cgroup"}).encode(),
    headers={"Content-Type": "application/json"},
)
body = urllib.request.urlopen(req, timeout=5).read().decode()
assert "0::/opensandbox-workload" in body, body
print("OK: command placed in 0::/opensandbox-workload")
PY

echo "=== [6] CPU contention check (8 busy workers on 1 vCPU) ==="
python3 - <<'PY'
import json, time, urllib.request
burn_cmd = "for i in 1 2 3 4 5 6 7 8; do python3 -c 'x=0\nwhile True: x+=1' & done; wait"
req = urllib.request.Request(
    "http://127.0.0.1:44772/command",
    data=json.dumps({"command": burn_cmd, "background": True}).encode(),
    headers={"Content-Type": "application/json"},
)
urllib.request.urlopen(req, timeout=5).read()
time.sleep(0.5)
latencies = []
for _ in range(20):
    t0 = time.monotonic()
    urllib.request.urlopen("http://127.0.0.1:44772/ping", timeout=2).read()
    latencies.append((time.monotonic() - t0) * 1000.0)
latencies.sort()
print(f"20x /ping under 8-worker 1-vCPU burn: min={latencies[0]:.2f}ms p50={latencies[10]:.2f}ms p95={latencies[18]:.2f}ms max={latencies[-1]:.2f}ms")
assert latencies[18] < 500.0, f"p95 /ping latency too high under CPU burn: {latencies[18]:.2f}ms"
PY
for p in $(cat /sys/fs/cgroup/opensandbox-workload/cgroup.procs); do
  kill -9 "${p}" 2>/dev/null || true
done
sleep 0.2

echo "=== [7] Workload OOM isolation check ==="
python3 - <<'PY'
import json, urllib.request
oom_cmd = "python3 -c 'a = bytearray(240 * 1024 * 1024); a[0::4096] = b\"x\" * (len(a)//4096)'"
req = urllib.request.Request(
    "http://127.0.0.1:44772/command",
    data=json.dumps({"command": oom_cmd}).encode(),
    headers={"Content-Type": "application/json"},
)
body = urllib.request.urlopen(req, timeout=15).read().decode()
assert "signal: killed" in body, body
assert urllib.request.urlopen("http://127.0.0.1:44772/ping", timeout=2).status == 200
PY

grep -q '^oom_kill [1-9]' /sys/fs/cgroup/opensandbox-workload/memory.events
grep -q '^oom_kill 0$' /sys/fs/cgroup/opensandbox-system/memory.events

echo "=== [8] Pre-exec fallback (EXECD_CLONE3_COMPAT=1) sync exec error & placement ==="
kill "${EXECD_PID}" 2>/dev/null || true
wait "${EXECD_PID}" 2>/dev/null || true

cat >/tmp/isolation-standard.toml <<'TOML'
[qos]
entrypoint = "standard"

[qos.cgroup]
enabled = true
TOML

# 8a: Missing standard ENTRYPOINT under fallback must fail synchronously at startup.
if EXECD_INIT=1 EXECD_CLONE3_COMPAT=1 EXECD_ISOLATION_CONFIG=/tmp/isolation-standard.toml \
  /usr/local/bin/execd --init --port 44773 -- /nonexistent/entrypoint-binary >/tmp/execd-missing-ep.log 2>&1; then
  echo "FAIL: execd with missing ENTRYPOINT unexpectedly succeeded" >&2
  cat /tmp/execd-missing-ep.log >&2 || true
  exit 1
fi
grep -q 'start user entrypoint' /tmp/execd-missing-ep.log
grep -q '/nonexistent/entrypoint-binary' /tmp/execd-missing-ep.log
grep -q 'no such file or directory' /tmp/execd-missing-ep.log

# 8b: Fallback placement succeeds and missing argv command returns synchronous fork/exec PathError.
EXECD_INIT=1 EXECD_CLONE3_COMPAT=1 EXECD_ISOLATION_CONFIG=/tmp/isolation-standard.toml \
  /usr/local/bin/execd --init --port 44773 -- /bin/sleep 300 >/tmp/execd-fallback.log 2>&1 &
EXECD_PID=$!
ready=0
for _ in $(seq 1 50); do
  if python3 -c 'import urllib.request; urllib.request.urlopen("http://127.0.0.1:44773/ping", timeout=1)' 2>/dev/null; then
    ready=1
    break
  fi
  sleep 0.1
done
if [ "${ready}" -ne 1 ]; then
  echo "FAIL: fallback execd did not become ready" >&2
  cat /tmp/execd-fallback.log >&2 || true
  exit 1
fi

python3 - <<'PY'
import json, urllib.request
# Normal command still lands in /opensandbox-workload via pre-exec barrier.
req = urllib.request.Request(
    "http://127.0.0.1:44773/command",
    data=json.dumps({"command": "cat /proc/self/cgroup"}).encode(),
    headers={"Content-Type": "application/json"},
)
body = urllib.request.urlopen(req, timeout=5).read().decode()
assert "/opensandbox-workload" in body, body

# Nonexistent argv binary reports synchronous fork/exec PathError with full path.
req = urllib.request.Request(
    "http://127.0.0.1:44773/command",
    data=json.dumps({"argv": ["/nonexistent/fallback-bin"]}).encode(),
    headers={"Content-Type": "application/json"},
)
body = urllib.request.urlopen(req, timeout=5).read().decode()
print("missing argv SSE:", body.strip())
assert "fork/exec /nonexistent/fallback-bin: no such file or directory" in body, body
print("OK: fallback placement and synchronous exec error verified")
PY

echo "=== ALL CGROUP V2 QOS SMOKE CHECKS PASSED ==="
EOF
chmod +x "${TMP_DIR}/verify.sh"

cat >"${TMP_DIR}/verify-throttling.sh" <<'EOF'
#!/bin/sh
set -eu

echo "=== Verify CPU throttling attribution (${QOS_SMOKE_MODE}) ==="
CGROUP_ROOT=/sys/fs/cgroup
CGROUP_BASE="${CGROUP_ROOT}/sandbox"
# nsdelegate can prevent limit writes at the cgroup namespace root.
mkdir "${CGROUP_ROOT}/runner" "${CGROUP_BASE}"
printf '0\n' >"${CGROUP_ROOT}/runner/cgroup.procs"
printf '+cpu +memory +pids\n' >"${CGROUP_ROOT}/cgroup.subtree_control"
if [ "${QOS_SMOKE_MODE}" = degraded ]; then
  printf '1\n' >"${CGROUP_BASE}/cgroup.max.descendants"
  # Emulate memory_localevents for the base in this mount namespace.
  mount --bind "${CGROUP_BASE}/memory.events.local" "${CGROUP_BASE}/memory.events"
else
  for control in cpu.max memory.max pids.max; do
    cat "${CGROUP_ROOT}/${control}" >"${CGROUP_BASE}/${control}"
  done
fi
export CGROUP_BASE

cat >/tmp/isolation-throttling.toml <<'TOML'
[qos]
entrypoint = "high"

[qos.cgroup]
enabled = true
workload_cpu_max_percent = 50
TOML

(
  printf '0\n' >"${CGROUP_BASE}/cgroup.procs"
  EXECD_INIT=1 EXECD_ISOLATION_CONFIG=/tmp/isolation-throttling.toml \
    exec /usr/local/bin/execd --init --port 44774 -- /bin/sleep 300
) >/tmp/execd-throttling.log 2>&1 &
EXECD_PID=$!
export EXECD_PID
trap 'kill "${EXECD_PID}" 2>/dev/null || true' EXIT

if ! python3 - <<'PY'
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import time
import urllib.error
import urllib.request

url = "http://127.0.0.1:44774"
base = Path(os.environ["CGROUP_BASE"])
system = base / "opensandbox-system"
workload = base / "opensandbox-workload"
burn = "import time\nend = time.monotonic() + 3\nwhile time.monotonic() < end: pass"
base_keys = {
    "cpu_nr_throttled": (base, "nr_throttled"),
    "cpu_throttled_usec": (base, "throttled_usec"),
}
workload_keys = {
    "workload_cpu_nr_throttled": (workload, "nr_throttled"),
    "workload_cpu_throttled_usec": (workload, "throttled_usec"),
}
degraded = os.environ["QOS_SMOKE_MODE"] == "degraded"
keys = base_keys if degraded else base_keys | workload_keys

def get_metrics():
    with urllib.request.urlopen(url + "/metrics", timeout=2) as response:
        return json.load(response)

def raw_counters():
    levels = {
        path: {k: int(v) for k, v in (line.split() for line in (path / "cpu.stat").read_text().splitlines())}
        for path in ((base,) if degraded else (base, workload))
    }
    return {field: levels[path][key] for field, (path, key) in keys.items()}

def stable_snapshot():
    deadline = time.monotonic() + 8
    previous = None
    while time.monotonic() < deadline:
        raw = raw_counters()
        metrics = get_metrics()
        assert all(key in metrics for key in keys), metrics
        if degraded:
            assert not metrics.keys() & workload_keys.keys(), metrics
        sample = {key: metrics[key] for key in keys}
        timestamp = metrics["timestamp"]
        # Require matching values across distinct sampling rounds with no
        # raw increments between them before comparing load deltas.
        if previous is not None and timestamp != previous[0] and (raw, sample) == previous[1:]:
            return raw, sample
        if previous is None or timestamp != previous[0] or raw != previous[1]:
            previous = (timestamp, raw, sample)
        time.sleep(0.1)
    raise AssertionError(f"counters did not settle: {previous}")

def assert_deltas(before, after, prefix):
    raw_before, metrics_before = before
    raw_after, metrics_after = after
    raw_delta = {key: raw_after[key] - raw_before[key] for key in keys}
    metrics_delta = {key: metrics_after[key] - metrics_before[key] for key in keys}
    print(f"{prefix}: raw={raw_delta}, metrics={metrics_delta}", flush=True)
    assert metrics_delta == raw_delta, (metrics_delta, raw_delta)
    for key, delta in raw_delta.items():
        if key.startswith(prefix):
            assert delta > 0, raw_delta
        else:
            assert delta == 0, raw_delta

def join_system():
    (system / "cgroup.procs").write_text("0")

def oom_kills(group):
    return int(dict(line.split() for line in (group / "memory.events").read_text().splitlines())["oom_kill"])

for _ in range(50):
    try:
        get_metrics()
        break
    except urllib.error.URLError:
        time.sleep(0.1)
else:
    raise AssertionError("execd metrics did not become ready")

if degraded:
    assert not workload.exists()
    assert os.environ["EXECD_PID"] in (system / "cgroup.procs").read_text().split()
else:
    assert (workload / "cpu.max").read_text().split() == ["50000", "100000"]
(base / "cpu.max").write_text("25000 100000")
before = stable_snapshot()
assert all(value == 0 for key, value in before[1].items() if key.startswith("workload_")), before
subprocess.run([sys.executable, "-c", burn], preexec_fn=join_system, check=True, timeout=8)
assert_deltas(before, stable_snapshot(), "cpu_")

if degraded:
    log = Path("/tmp/execd-throttling.log")
    (system / "memory.max").write_text(str(96 * 1024 * 1024))
    base_kills, system_kills = oom_kills(base), oom_kills(system)
    allocate = "from pathlib import Path\nPath('/proc/self/oom_score_adj').write_text('1000')\nbytearray(128 * 1024 * 1024)"
    victim = subprocess.run([sys.executable, "-c", allocate], preexec_fn=join_system, timeout=12)
    assert victim.returncode == -signal.SIGKILL, victim.returncode
    assert oom_kills(system) == system_kills + 1
    assert oom_kills(base) == base_kills
    deadline = time.monotonic() + 12
    while time.monotonic() < deadline:
        if any("detected 1 OOM kill(s)" in line and "cgroup=/sandbox/opensandbox-system" in line
               for line in log.read_text().splitlines()):
            print("OK: system OOM detected with local-only base events", flush=True)
            break
        time.sleep(0.1)
    else:
        raise AssertionError("system OOM was missing from execd's watcher output")
    sys.exit(0)

(base / "cpu.max").write_text("100000 100000")
(workload / "cpu.max").write_text("20000 100000")
before = stable_snapshot()
req = urllib.request.Request(
    url + "/command",
    data=json.dumps({"argv": [sys.executable, "-c", burn]}).encode(),
    headers={"Content-Type": "application/json"},
)
with urllib.request.urlopen(req, timeout=10) as response:
    body = response.read().decode()
assert '"type":"execution_complete"' in body and '"type":"error"' not in body, body
assert_deltas(before, stable_snapshot(), "workload_")
PY
then
  cat /tmp/execd-throttling.log >&2
  exit 1
fi

echo "=== CPU THROTTLING ATTRIBUTION CHECKS PASSED ==="
EOF
chmod +x "${TMP_DIR}/verify-throttling.sh"

cat >"${TMP_DIR}/verify-ancestor-budgets.sh" <<'EOF'
#!/bin/sh
set -eu

echo "=== Verify budgets under a limited ancestor ==="
cd /sys/fs/cgroup
mkdir runner limit
printf '0\n' >runner/cgroup.procs
printf '+cpu +memory +pids\n' >cgroup.subtree_control
printf '50000 50000\n' >limit/cpu.max
printf '268435456\n' >limit/memory.max
printf '+cpu +memory +pids\n' >limit/cgroup.subtree_control
mkdir limit/base
printf '256\n' >limit/base/pids.max

cat >/tmp/isolation-ancestor.toml <<'TOML'
[qos]
entrypoint = "high"

[qos.cgroup]
enabled = true
workload_cpu_max_percent = 50
TOML

(
  printf '0\n' >limit/base/cgroup.procs
  EXECD_INIT=1 EXECD_ISOLATION_CONFIG=/tmp/isolation-ancestor.toml \
    exec /usr/local/bin/execd --init --port 44775 -- /bin/sleep 300
) >/tmp/execd-ancestor.log 2>&1 &
EXECD_PID=$!
export EXECD_PID
trap 'kill "${EXECD_PID}" 2>/dev/null || true' EXIT

if ! python3 - <<'PY'
from concurrent.futures import ThreadPoolExecutor
import json
import math
import os
from pathlib import Path
import sys
import time
import urllib.error
import urllib.request

url = "http://127.0.0.1:44775"
ancestor = Path("/sys/fs/cgroup/limit")
base = ancestor / "base"
system = base / "opensandbox-system"
workload = base / "opensandbox-workload"
execd_pid = os.environ["EXECD_PID"]

def ping():
    with urllib.request.urlopen(url + "/ping", timeout=1) as response:
        assert response.status == 200, response.status

def command(argv):
    req = urllib.request.Request(
        url + "/command",
        data=json.dumps({"argv": argv, "timeout": 12000}).encode(),
        headers={"Content-Type": "application/json"},
    )
    with urllib.request.urlopen(req, timeout=15) as response:
        return response.read().decode()

def counters(group, file):
    return {k: int(v) for k, v in (line.split() for line in (group / file).read_text().splitlines())}

def assert_complete(body):
    assert '"type":"execution_complete"' in body and '"type":"error"' not in body, body

for _ in range(50):
    try:
        ping()
        break
    except urllib.error.URLError:
        time.sleep(0.1)
else:
    raise AssertionError("execd did not become ready")

assert (base / "cpu.max").read_text().split()[0] == "max"
assert (base / "memory.max").read_text().strip() == "max"
budgets = tuple((group / file).read_text().strip() for group, file in (
    (workload, "cpu.max"), (workload, "memory.max"), (system, "memory.low"),
))
assert budgets == ("50000 100000", "234881024", "16777216"), f"ancestor budgets: {budgets}"
assert execd_pid in (system / "cgroup.procs").read_text().split()
print(f"ancestor budgets: cpu.max={budgets[0]}, memory.max={budgets[1]}, memory.low={budgets[2]}", flush=True)

cpu_before = [counters(group, "cpu.stat")["nr_throttled"] for group in (workload, ancestor)]
burn = "import time\nend = time.monotonic() + 3\nwhile time.monotonic() < end: pass"
latencies = []
timeouts = 0
with ThreadPoolExecutor(max_workers=1) as pool:
    cpu_load = pool.submit(command, [sys.executable, "-c", burn])
    for _ in range(50):
        if (workload / "cgroup.procs").read_text().strip():
            break
        time.sleep(0.02)
    else:
        raise AssertionError("CPU load did not enter workload cgroup")
    deadline = time.monotonic() + 2
    while time.monotonic() < deadline and not cpu_load.done():
        start = time.monotonic()
        try:
            ping()
        except TimeoutError:
            timeouts += 1
        except urllib.error.URLError as exc:
            if not isinstance(exc.reason, TimeoutError):
                raise
            timeouts += 1
        else:
            latencies.append((time.monotonic() - start) * 1000)
        time.sleep(0.05)
    assert_complete(cpu_load.result())

cpu_delta = [counters(group, "cpu.stat")["nr_throttled"] - before
             for group, before in zip((workload, ancestor), cpu_before)]
ordered = sorted(latencies)
p95 = f"{ordered[math.ceil(len(ordered) * 0.95) - 1]:.2f} ms" if ordered else "n/a"
print(f"CPU nr_throttled delta: workload={cpu_delta[0]}, ancestor={cpu_delta[1]}", flush=True)
print(f"/ping under CPU load: success={len(latencies)}, timeouts={timeouts}, p95={p95}", flush=True)
assert cpu_delta[0] > 0, cpu_delta
assert len(latencies) >= 20 and timeouts == 0

oom_scopes = ((workload, "oom"), (workload, "oom_kill"), (ancestor, "oom"), (system, "oom_kill"))
oom_before = [counters(group, "memory.events.local")[key] for group, key in oom_scopes]
body = command([sys.executable, "-c", "bytearray(300 * 1024 * 1024)"])
oom_delta = [counters(group, "memory.events.local")[key] - before
             for (group, key), before in zip(oom_scopes, oom_before)]
print(f"memory.events.local delta: workload oom={oom_delta[0]}, oom_kill={oom_delta[1]}, "
      f"ancestor oom={oom_delta[2]}, system oom_kill={oom_delta[3]}", flush=True)
assert oom_delta[0] > 0 and oom_delta[1] > 0 and oom_delta[2:] == [0, 0], (oom_delta, body)
assert execd_pid in (system / "cgroup.procs").read_text().split()
ping()
assert_complete(command(["/bin/true"]))
PY
then
  cat /tmp/execd-ancestor.log >&2
  exit 1
fi

echo "=== ANCESTOR BUDGET AND SATURATION CHECKS PASSED ==="
EOF
chmod +x "${TMP_DIR}/verify-ancestor-budgets.sh"

echo ">> Running cgroup v2 smoke container (${SMOKE_IMAGE})..."
docker run --rm \
  --cgroupns=private \
  --privileged \
  --cpus=1 \
  --memory=256m \
  --memory-swap=256m \
  --pids-limit=256 \
  -v "${TMP_DIR}/execd:/usr/local/bin/execd:ro" \
  -v "${TMP_DIR}/verify.sh:/verify.sh:ro" \
  "${SMOKE_IMAGE}" /verify.sh

for mode in active degraded; do
  echo ">> Running CPU throttling attribution container (${SMOKE_IMAGE}, ${mode})..."
  docker run --rm \
    --cgroupns=private \
    --privileged \
    --cpus=1 \
    --memory=256m \
    --memory-swap=256m \
    --pids-limit=256 \
    -e QOS_SMOKE_MODE="${mode}" \
    -v "${TMP_DIR}/execd:/usr/local/bin/execd:ro" \
    -v "${TMP_DIR}/verify-throttling.sh:/verify.sh:ro" \
    "${SMOKE_IMAGE}" /verify.sh
done

echo ">> Running ancestor budget container (${SMOKE_IMAGE})..."
docker run --rm \
  --cgroupns=private \
  --privileged \
  --memory=512m \
  --memory-swap=512m \
  --pids-limit=256 \
  -v "${TMP_DIR}/execd:/usr/local/bin/execd:ro" \
  -v "${TMP_DIR}/verify-ancestor-budgets.sh:/verify.sh:ro" \
  "${SMOKE_IMAGE}" /verify.sh
