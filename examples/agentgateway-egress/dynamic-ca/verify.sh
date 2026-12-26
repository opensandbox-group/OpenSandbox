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

# Hermetic Docker verification for OpenSandbox Egress Forward Mode + agentgateway
# dynamicCa TLS termination and scoped API key injection (build 42 vs. build 43).

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
EGRESS_IMG="${EGRESS_IMG:-opensandbox/egress:release-1.3.0}"
GATEWAY_IMG="${GATEWAY_IMG:-cr.agentgateway.dev/agentgateway:v1.8.1}"
PEER_IMG="${PEER_IMG:-python:3.12-alpine}"

WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/ag-build42-e2e.XXXXXX")"
CERTS_DIR="${WORK_DIR}/certs"
mkdir -p "${CERTS_DIR}"

PREFIX="$(basename "${WORK_DIR}" | tr '[:upper:].' '[:lower:]-' | tr -cd 'a-z0-9-')"
NET="${PREFIX}-net"
UPSTREAM="${PREFIX}-upstream"
GATEWAY="${PREFIX}-gateway"
EGRESS_AUTH="${PREFIX}-egress-auth"
EGRESS_OTHER="${PREFIX}-egress-other"
EGRESS_BADAUTH="${PREFIX}-egress-badauth"
SBX_AUTH="${PREFIX}-sbx-auth"
SBX_OTHER="${PREFIX}-sbx-other"
SBX_BADAUTH="${PREFIX}-sbx-badauth"

cleanup() {
  docker rm -f \
    "${SBX_AUTH}" "${SBX_OTHER}" "${SBX_BADAUTH}" \
    "${EGRESS_AUTH}" "${EGRESS_OTHER}" "${EGRESS_BADAUTH}" \
    "${GATEWAY}" "${UPSTREAM}" >/dev/null 2>&1 || true
  docker network rm "${NET}" >/dev/null 2>&1 || true
  rm -rf "${WORK_DIR}" || true
}
trap cleanup EXIT

ip_of() {
  docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$1"
}

wait_log() {
  local container="$1" pattern="$2"
  for _ in $(seq 1 40); do
    if docker logs "${container}" 2>&1 | grep -q "${pattern}"; then
      return 0
    fi
    sleep 0.25
  done
  echo "Timed out waiting for '${pattern}' in ${container}" >&2
  docker logs "${container}" >&2 || true
  exit 1
}

wait_healthz() {
  local addr="$1"
  for _ in $(seq 1 40); do
    local code
    code="$(curl -s -o /dev/null -w '%{http_code}' "http://${addr}/healthz" || true)"
    if [ "${code}" = "200" ]; then
      return 0
    fi
    sleep 0.5
  done
  echo "Timed out waiting for /healthz at ${addr}" >&2
  exit 1
}

echo "=== 1. Generating 3 independent CA chains ==="
# Trust boundary 1: Outer gateway TLS (trusted only by opensandbox/egress)
openssl req -x509 -newkey rsa:2048 -nodes -days 30 \
  -keyout "${CERTS_DIR}/outer-ca.key" -out "${CERTS_DIR}/outer-ca.crt" \
  -subj "/CN=Outer Gateway Test CA" \
  -addext "basicConstraints=critical,CA:TRUE" \
  -addext "keyUsage=critical,keyCertSign,cRLSign" 2>/dev/null
openssl req -newkey rsa:2048 -nodes \
  -keyout "${CERTS_DIR}/outer-gw.key" -out "${CERTS_DIR}/outer-gw.csr" \
  -subj "/CN=gateway.internal.test" 2>/dev/null
printf "basicConstraints=CA:FALSE\nkeyUsage=critical,digitalSignature,keyEncipherment\nextendedKeyUsage=serverAuth\nsubjectAltName=DNS:gateway.internal.test\n" \
  > "${CERTS_DIR}/outer-gw.ext"
openssl x509 -req -in "${CERTS_DIR}/outer-gw.csr" \
  -CA "${CERTS_DIR}/outer-ca.crt" -CAkey "${CERTS_DIR}/outer-ca.key" -CAcreateserial \
  -out "${CERTS_DIR}/outer-gw.crt" -days 30 -extfile "${CERTS_DIR}/outer-gw.ext" 2>/dev/null

# Trust boundary 2: Inner dynamicCa MITM CA (trusted only by sandbox workloads)
openssl req -x509 -newkey rsa:2048 -nodes -days 30 \
  -keyout "${CERTS_DIR}/dynamic-ca.key" -out "${CERTS_DIR}/dynamic-ca.crt" \
  -subj "/CN=Agentgateway Dynamic MITM CA" \
  -addext "basicConstraints=critical,CA:TRUE" \
  -addext "keyUsage=critical,keyCertSign,cRLSign" 2>/dev/null

# Trust boundary 3: Upstream build service CA (trusted only by agentgateway backendTLS)
openssl req -x509 -newkey rsa:2048 -nodes -days 30 \
  -keyout "${CERTS_DIR}/upstream-ca.key" -out "${CERTS_DIR}/upstream-ca.crt" \
  -subj "/CN=Upstream Build Service CA" \
  -addext "basicConstraints=critical,CA:TRUE" \
  -addext "keyUsage=critical,keyCertSign,cRLSign" 2>/dev/null
openssl req -newkey rsa:2048 -nodes \
  -keyout "${CERTS_DIR}/upstream.key" -out "${CERTS_DIR}/upstream.csr" \
  -subj "/CN=api.internal.example.com" 2>/dev/null
printf "basicConstraints=CA:FALSE\nkeyUsage=critical,digitalSignature,keyEncipherment\nextendedKeyUsage=serverAuth\nsubjectAltName=DNS:api.internal.example.com,DNS:other.internal.example.com\n" \
  > "${CERTS_DIR}/upstream.ext"
openssl x509 -req -in "${CERTS_DIR}/upstream.csr" \
  -CA "${CERTS_DIR}/upstream-ca.crt" -CAkey "${CERTS_DIR}/upstream-ca.key" -CAcreateserial \
  -out "${CERTS_DIR}/upstream.crt" -days 30 -extfile "${CERTS_DIR}/upstream.ext" 2>/dev/null
chmod 644 "${CERTS_DIR}/"*

echo "=== 2. Validating agentgateway configuration ==="
docker run --rm \
  -v "${SCRIPT_DIR}/agentgateway.yaml:/etc/agentgateway/config.yaml:ro" \
  -v "${CERTS_DIR}:/etc/agentgateway/certs:ro" \
  "${GATEWAY_IMG}" \
  -f /etc/agentgateway/config.yaml --validate-only

echo "=== 3. Creating isolated Docker network and starting upstream HTTPS build service ==="
docker network create "${NET}" >/dev/null

docker run -d --name "${UPSTREAM}" \
  --network "${NET}" \
  --network-alias api.internal.example.com \
  --network-alias other.internal.example.com \
  -e UPSTREAM_EXPECTED_API_KEY="build-42-secret-key" \
  -v "${SCRIPT_DIR}/upstream.py:/upstream.py:ro" \
  -v "${CERTS_DIR}/upstream.crt:/certs/upstream.crt:ro" \
  -v "${CERTS_DIR}/upstream.key:/certs/upstream.key:ro" \
  "${PEER_IMG}" \
  python -u /upstream.py /certs/upstream.crt /certs/upstream.key >/dev/null
wait_log "${UPSTREAM}" '"event": "listening"'

echo "=== 4. Starting agentgateway (${GATEWAY_IMG}) ==="
docker run -d --name "${GATEWAY}" \
  --network "${NET}" \
  --network-alias gateway.internal.test \
  -p 127.0.0.1::15021 \
  -v "${SCRIPT_DIR}/agentgateway.yaml:/etc/agentgateway/config.yaml:ro" \
  -v "${CERTS_DIR}:/etc/agentgateway/certs:ro" \
  "${GATEWAY_IMG}" \
  -f /etc/agentgateway/config.yaml >/dev/null
GW_HEALTH="$(docker port "${GATEWAY}" 15021/tcp | head -n1)"
for _ in $(seq 1 40); do
  if [ "$(curl -s -o /dev/null -w '%{http_code}' "http://${GW_HEALTH}/healthz/ready" || true)" = "200" ]; then
    break
  fi
  sleep 0.25
done
[ "$(curl -s -o /dev/null -w '%{http_code}' "http://${GW_HEALTH}/healthz/ready" || true)" = "200" ] || {
  echo "agentgateway not ready" >&2
  docker logs "${GATEWAY}" >&2 || true
  exit 1
}
GATEWAY_IP="$(ip_of "${GATEWAY}")"

echo "=== 5. Starting OpenSandbox egress sidecars (${EGRESS_IMG}) and sandboxes ==="
start_pair() {
  local egress_name="$1" sbx_name="$2" sbx_id="$3" auth_hdr="$4"
  docker run -d --name "${egress_name}" \
    --network "${NET}" \
    --cap-add=NET_ADMIN \
    --sysctl net.ipv6.conf.all.disable_ipv6=1 \
    --sysctl net.ipv6.conf.default.disable_ipv6=1 \
    -e OPENSANDBOX_EGRESS_MODE=forward \
    -e OPENSANDBOX_EGRESS_UPSTREAM_PROXY="https://gateway.internal.test:3128" \
    -e OPENSANDBOX_EGRESS_UPSTREAM_PROXY_AUTH="${auth_hdr}" \
    -e OPENSANDBOX_EGRESS_SANDBOX_ID="${sbx_id}" \
    -e OPENSANDBOX_EGRESS_MITMPROXY_UPSTREAM_EXTRA_CA="/certs/outer-ca.crt" \
    -v "${CERTS_DIR}/outer-ca.crt:/certs/outer-ca.crt:ro" \
    -p 127.0.0.1::18080 \
    "${EGRESS_IMG}" >/dev/null
  local api_addr
  api_addr="$(docker port "${egress_name}" 18080/tcp | head -n1)"
  wait_healthz "${api_addr}"

  docker run -d --name "${sbx_name}" \
    --network "container:${egress_name}" \
    --cap-drop NET_ADMIN --cap-drop NET_RAW \
    -v "${SCRIPT_DIR}/client.py:/client.py:ro" \
    -v "${CERTS_DIR}/dynamic-ca.crt:/certs/dynamic-ca.crt:ro" \
    "${PEER_IMG}" \
    sleep infinity >/dev/null
}

start_pair "${EGRESS_AUTH}" "${SBX_AUTH}" "sbx-authorized" "Bearer opensandbox-demo-token"
start_pair "${EGRESS_OTHER}" "${SBX_OTHER}" "sbx-other" "Bearer opensandbox-demo-token"
start_pair "${EGRESS_BADAUTH}" "${SBX_BADAUTH}" "sbx-badauth" "Bearer wrong-token"

echo "=== 6. Running secret-isolation and scoped credential injection assertions ==="
export UPSTREAM GATEWAY GATEWAY_IP SBX_AUTH SBX_OTHER SBX_BADAUTH

python3 - <<'PY'
import json
import os
import subprocess

UPSTREAM = os.environ["UPSTREAM"]
GATEWAY = os.environ["GATEWAY"]
GATEWAY_IP = os.environ["GATEWAY_IP"]
SBX_AUTH = os.environ["SBX_AUTH"]
SBX_OTHER = os.environ["SBX_OTHER"]
SBX_BADAUTH = os.environ["SBX_BADAUTH"]


def exec_client(container: str, *args: str) -> tuple[int, dict]:
    cmd = ["docker", "exec", container, "python", "/client.py", *args]
    proc = subprocess.run(cmd, capture_output=True, text=True)
    out = proc.stdout.strip()
    try:
        data = json.loads(out) if out else {"raw_stderr": proc.stderr.strip()}
    except json.JSONDecodeError:
        data = {"raw_stdout": out, "raw_stderr": proc.stderr.strip()}
    return proc.returncode, data


def upstream_requests() -> list[dict]:
    raw = subprocess.check_output(["docker", "logs", UPSTREAM], text=True)
    reqs = []
    for line in raw.splitlines():
        line = line.strip()
        if not line:
            continue
        obj = json.loads(line)
        if obj.get("event") == "request":
            reqs.append(obj)
    return reqs


def assert_true(cond: bool, msg: str) -> None:
    if not cond:
        raise AssertionError(msg)


# 0. Collect file/env metadata inside each sandbox without passing secret literals,
#    then perform all credential-absence assertions on the host.
collect_script = "\n".join([
    "import json, os",
    "print(json.dumps({",
    "    'upstream_exists': os.path.exists('/upstream.py'),",
    "    'mock_exists': os.path.exists('/mock_services.py'),",
    "    'client_src': open('/client.py', encoding='utf-8').read(),",
    "    'env': dict(os.environ),",
    "}))",
])
for sbx in (SBX_AUTH, SBX_OTHER, SBX_BADAUTH):
    proc = subprocess.run(
        ["docker", "exec", sbx, "python", "-c", collect_script],
        capture_output=True,
        text=True,
    )
    assert_true(
        proc.returncode == 0,
        f"Secret isolation probe failed in {sbx}: rc={proc.returncode} out={proc.stdout!r} err={proc.stderr!r}",
    )
    snap = json.loads(proc.stdout)
    assert_true(
        not snap["upstream_exists"] and not snap["mock_exists"],
        f"Unexpected upstream helper found in {sbx}: {snap}",
    )
    env_blob = "\n".join(f"{k}={v}" for k, v in snap["env"].items())
    for secret in ("build-42-secret-key", "opensandbox-demo-token"):
        assert_true(
            secret not in snap["client_src"] and secret not in env_blob,
            f"Secret {secret!r} leaked into {sbx}",
        )
print("[PASS] No sandbox contains upstream helper code or demo credentials in files or environment")

# 1. Authorized sandbox + GET /v1/builds/42/status -> 200 with key injected
prev_n = len(upstream_requests())
rc, res = exec_client(SBX_AUTH, "client", "/certs/dynamic-ca.crt", "GET", "https://api.internal.example.com/v1/builds/42/status")
reqs = upstream_requests()[prev_n:]
assert_true(rc == 0 and res["status"] == 200, f"Case 1 failed: {res}")
assert_true(res["cert_issuer_cn"] == "Agentgateway Dynamic MITM CA", f"Expected dynamicCa issuer, got {res}")
assert_true("build-42-secret-key" not in res["body"], "Key leaked in response body")
assert_true(len(reqs) == 1 and reqs[0]["peer"] == GATEWAY_IP, f"Unexpected upstream peer: {reqs}")
assert_true(reqs[0]["api_key_present"] and reqs[0]["api_key_value"] == "build-42-secret-key", f"Missing key on upstream: {reqs}")
print("[PASS] Authorized sandbox GET /v1/builds/42/status -> 200 (dynamicCa issuer verified, X-API-Key injected)")

# 2. Authorized sandbox + GET /v1/builds/42/status?detail=1 -> 200 (exact path match ignores query string)
prev_n = len(upstream_requests())
rc, res = exec_client(SBX_AUTH, "client", "/certs/dynamic-ca.crt", "GET", "https://api.internal.example.com/v1/builds/42/status?detail=1")
reqs = upstream_requests()[prev_n:]
assert_true(rc == 0 and res["status"] == 200, f"Case 2 failed: {res}")
assert_true(len(reqs) == 1 and reqs[0]["api_key_present"] and reqs[0]["api_key_value"] == "build-42-secret-key", f"Case 2 missing key: {reqs}")
print("[PASS] Authorized sandbox GET /v1/builds/42/status?detail=1 -> 200 (X-API-Key injected)")

# 3. Authorized sandbox + GET /v1/builds/43/status -> 401 (key withheld)
prev_n = len(upstream_requests())
rc, res = exec_client(SBX_AUTH, "client", "/certs/dynamic-ca.crt", "GET", "https://api.internal.example.com/v1/builds/43/status")
reqs = upstream_requests()[prev_n:]
assert_true(rc == 0 and res["status"] == 401, f"Case 3 expected 401, got {res}")
assert_true(len(reqs) == 1 and reqs[0]["path"] == "/v1/builds/43/status" and not reqs[0]["api_key_present"], f"Case 3 key leaked: {reqs}")
print("[PASS] Authorized sandbox GET /v1/builds/43/status -> 401 (X-API-Key withheld)")

# 4. Authorized sandbox + POST /v1/builds/42/status -> 401 (key withheld)
prev_n = len(upstream_requests())
rc, res = exec_client(SBX_AUTH, "client", "/certs/dynamic-ca.crt", "POST", "https://api.internal.example.com/v1/builds/42/status")
reqs = upstream_requests()[prev_n:]
assert_true(rc == 0 and res["status"] == 401, f"Case 4 expected 401, got {res}")
assert_true(len(reqs) == 1 and reqs[0]["method"] == "POST" and not reqs[0]["api_key_present"], f"Case 4 key leaked: {reqs}")
print("[PASS] Authorized sandbox POST /v1/builds/42/status -> 401 (X-API-Key withheld)")

# 5. Unauthorized sandbox (sbx-other), both without header and with forged X-API-Key -> 401, key absent
prev_n = len(upstream_requests())
rc, res = exec_client(SBX_OTHER, "client", "/certs/dynamic-ca.crt", "GET", "https://api.internal.example.com/v1/builds/42/status")
reqs = upstream_requests()[prev_n:]
assert_true(rc == 0 and res["status"] == 401, f"Case 5a expected 401, got {res}")
assert_true(len(reqs) == 1 and not reqs[0]["api_key_present"], f"Case 5a key leaked: {reqs}")

prev_n = len(upstream_requests())
rc, res = exec_client(SBX_OTHER, "client", "/certs/dynamic-ca.crt", "GET", "https://api.internal.example.com/v1/builds/42/status", "X-API-Key: forged-by-sandbox")
reqs = upstream_requests()[prev_n:]
assert_true(rc == 0 and res["status"] == 401, f"Case 5b expected 401, got {res}")
assert_true(len(reqs) == 1 and not reqs[0]["api_key_present"], f"Case 5b forged key not stripped: {reqs}")
print("[PASS] Unauthorized sandbox sbx-other -> 401 (source.connectHeaders mismatch withheld key and stripped forged X-API-Key)")

# 6. Unmatched host -> 404 from gateway, 0 upstream requests
prev_n = len(upstream_requests())
rc, res = exec_client(SBX_AUTH, "client", "/certs/dynamic-ca.crt", "GET", "https://other.internal.example.com/v1/builds/42/status")
reqs = upstream_requests()[prev_n:]
assert_true(rc == 0 and res["status"] == 404, f"Case 6 expected 404, got {res}")
assert_true(len(reqs) == 0, f"Case 6 unexpectedly reached upstream: {reqs}")
print("[PASS] Unmatched host other.internal.example.com -> 404 (0 upstream requests)")

# 7. Anti-spoofing: connect to arbitrary IP 203.0.113.10:443 with SNI=api.internal.example.com
prev_n = len(upstream_requests())
rc, res = exec_client(SBX_AUTH, "client-spoof", "/certs/dynamic-ca.crt", "203.0.113.10", "443", "api.internal.example.com", "GET", "/v1/builds/42/status")
reqs = upstream_requests()[prev_n:]
assert_true(rc == 0 and res["status"] == 200, f"Case 7 expected 200, got {res}")
assert_true(len(reqs) == 1 and reqs[0]["api_key_present"] and reqs[0]["api_key_value"] == "build-42-secret-key", f"Case 7 failed: {reqs}")
print("[PASS] Anti-spoofing 203.0.113.10:443 (SNI=api.internal.example.com) -> 200 (gateway dialed DNS origin)")

# 8. Invalid outer Proxy-Authorization -> rejected before inner TLS/HTTP
prev_n = len(upstream_requests())
rc, res = exec_client(SBX_BADAUTH, "client", "/certs/dynamic-ca.crt", "GET", "https://api.internal.example.com/v1/builds/42/status")
reqs = upstream_requests()[prev_n:]
assert_true(rc != 0 and not res.get("ok"), f"Case 8 expected connection failure, got {res}")
assert_true(len(reqs) == 0, f"Case 8 reached upstream: {reqs}")
print("[PASS] Invalid Proxy-Authorization rejected at outer CONNECT tunnel")

# 9. Gateway access log attribution
gw_logs = subprocess.check_output(["docker", "logs", GATEWAY], text=True)
assert_true("sbx-authorized" in gw_logs and "sbx-other" in gw_logs, "Missing sandbox_id attribution in gateway logs")
print("[PASS] Gateway access logs attribute decrypted requests to sbx-authorized and sbx-other")
print("ALL_CHECKS_PASSED")
PY
