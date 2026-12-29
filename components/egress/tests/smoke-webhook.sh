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

# Hermetic smoke test for denied-hostname webhook delivery in dns+nft mode:
# verifies that a blocked DNS query delivers a JSON event via the sidecar's
# mark-scoped webhook socket even under defaultAction=deny, while direct
# workload HTTP requests to the same receiver IP remain blocked.
#
# Requires Docker with --cap-add=NET_ADMIN. No external network needed.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../../.." && pwd)"

IMG="${IMG:-opensandbox/egress:local}"
RECEIVER_IMG="${RECEIVER_IMG:-python:3.11-alpine}"
CURL_IMG="${CURL_IMG:-curlimages/curl}"
SIDE_CONTAINER="egress-smoke-webhook"
RECV_CONTAINER="egress-smoke-webhook-receiver"
POLICY_PORT=18080
WEBHOOK_PORT=8088
SANDBOX_ID="smoke-webhook"
DENIED_HOST="denied-webhook.example.test"

info() { echo "[$(date +%H:%M:%S)] $*"; }
pass() { info "PASS: $*"; }
fail() { echo "FAIL: $*" >&2; exit 1; }

cleanup() {
  docker rm -f "${SIDE_CONTAINER}" "${RECV_CONTAINER}" >/dev/null 2>&1 || true
}
trap cleanup EXIT

if [ "${SKIP_BUILD:-0}" != "1" ]; then
  info "Building image ${IMG}"
  docker build -t "${IMG}" -f "${REPO_ROOT}/components/egress/Dockerfile" "${REPO_ROOT}"
fi

cleanup

info "Starting local webhook receiver (${RECV_CONTAINER})"
docker run -d --name "${RECV_CONTAINER}" "${RECEIVER_IMG}" \
  python -u -c "
import http.server
class H(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        n = int(self.headers.get('content-length', '0'))
        body = self.rfile.read(n).decode('utf-8', 'replace')
        with open('/tmp/events.jsonl', 'a', encoding='utf-8') as f:
            f.write(body + '\n')
        self.send_response(204)
        self.end_headers()
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b'ok')
    def log_message(self, *args):
        pass
http.server.HTTPServer(('0.0.0.0', ${WEBHOOK_PORT}), H).serve_forever()
" >/dev/null

RECEIVER_IP="$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "${RECV_CONTAINER}")"
[ -n "${RECEIVER_IP}" ] || fail "failed to determine webhook receiver IP"

for _ in $(seq 1 30); do
  if docker exec "${RECV_CONTAINER}" python -c "import urllib.request; urllib.request.urlopen('http://127.0.0.1:${WEBHOOK_PORT}/', timeout=1).read()" >/dev/null 2>&1; then
    break
  fi
  sleep 0.5
done

info "Starting egress sidecar (dns+nft, defaultAction=deny, deny webhook -> ${RECEIVER_IP}:${WEBHOOK_PORT})"
docker run -d --name "${SIDE_CONTAINER}" \
  --cap-add=NET_ADMIN \
  --sysctl net.ipv6.conf.all.disable_ipv6=1 \
  --sysctl net.ipv6.conf.default.disable_ipv6=1 \
  -e OPENSANDBOX_EGRESS_MODE=dns+nft \
  -e OPENSANDBOX_EGRESS_DNS_UPSTREAM=127.0.0.1:5399 \
  -e OPENSANDBOX_EGRESS_RULES='{"defaultAction":"deny"}' \
  -e OPENSANDBOX_EGRESS_SANDBOX_ID="${SANDBOX_ID}" \
  -e OPENSANDBOX_EGRESS_DENY_WEBHOOK="http://${RECEIVER_IP}:${WEBHOOK_PORT}/blocked" \
  -p "${POLICY_PORT}:18080" \
  "${IMG}" >/dev/null

ready=0
for _ in $(seq 1 50); do
  if curl -sf "http://127.0.0.1:${POLICY_PORT}/healthz" >/dev/null; then
    ready=1
    break
  fi
  sleep 0.5
done
if [ "${ready}" != "1" ]; then
  docker logs "${SIDE_CONTAINER}" || true
  fail "egress policy server did not become ready"
fi

info "Test: direct workload HTTP to webhook receiver must remain blocked"
if docker run --rm --network "container:${SIDE_CONTAINER}" "${CURL_IMG}" \
  -sf --max-time 4 "http://${RECEIVER_IP}:${WEBHOOK_PORT}/direct" >/dev/null 2>&1; then
  fail "workload bypassed default-deny policy and reached webhook receiver directly"
fi
pass "direct workload HTTP to receiver IP blocked"

info "Test: denied DNS query triggers mark-scoped webhook delivery"
docker run --rm --network "container:${SIDE_CONTAINER}" "${CURL_IMG}" \
  -sS --max-time 4 "http://${DENIED_HOST}/" >/dev/null 2>&1 || true

matched=0
for _ in $(seq 1 30); do
  if docker exec "${RECV_CONTAINER}" python -c "
import json, pathlib, sys
p = pathlib.Path('/tmp/events.jsonl')
if not p.exists():
    sys.exit(1)
for line in p.read_text(encoding='utf-8').splitlines():
    ev = json.loads(line)
    if (
        ev.get('hostname', '').rstrip('.') == '${DENIED_HOST}'
        and ev.get('source') == 'opensandbox-egress'
        and ev.get('sandboxId') == '${SANDBOX_ID}'
        and ev.get('timestamp')
    ):
        sys.exit(0)
sys.exit(1)
" >/dev/null 2>&1; then
    matched=1
    break
  fi
  sleep 0.5
done

if [ "${matched}" != "1" ]; then
  echo "--- receiver events ---" >&2
  docker exec "${RECV_CONTAINER}" sh -c 'cat /tmp/events.jsonl 2>/dev/null || true' >&2
  echo "--- sidecar logs ---" >&2
  docker logs "${SIDE_CONTAINER}" >&2 || true
  fail "did not observe expected blocked webhook payload for ${DENIED_HOST}"
fi
pass "blocked webhook payload delivered with mark-scoped bypass"

info "All webhook smoke tests passed."
