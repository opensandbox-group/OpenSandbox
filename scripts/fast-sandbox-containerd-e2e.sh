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

# Lightweight, label-free Fast-Sandbox FastPath integration gate on plain
# Linux / GitHub-hosted ubuntu-latest (no /dev/kvm required).
#
# Deploys Kind + fast-sandbox (containerd ResourceAware SandboxPool) +
# opensandbox-server (multi-tenant, SQLite catalog, FastPath TLS caller auth) +
# opensandbox-ingress-gateway + real opensandbox/egress (fast-sandbox profile),
# then drives three end-to-end phases via pytest:
#   1. header route mode (default chart --role=all): lifecycle, disconnect
#      rollback, f1/f2 signed routing, two-hop PTY WebSocket & /metrics/watch
#      SSE, egress/vault relay CAS, multi-tenant /templates & sandbox 404
#      isolation, ResourceAware 400 / 429 admission & saturation;
#   2. uri route mode: f1/f2 URI-prefixed route scopes, HTTP, SSE, and
#      WebSocket PTY upgrade stripping;
#   3. multi-replica HA split control plane (--role=controller x2 with leader
#      election + --role=fastpath x2): concurrent leader kill + FastPath Pod
#      kill and OpenSandbox Server gRPC channel recovery.

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
WORK_DIR="${WORK_DIR:-/tmp/fast-sandbox-containerd-e2e}"
GEN_DIR="${WORK_DIR}/gen"
KIND_CLUSTER="${KIND_CLUSTER:-fsb-containerd-e2e}"
KIND_K8S_VERSION="${KIND_K8S_VERSION:-v1.30.4}"
KIND_NODE="${KIND_CLUSTER}-control-plane"
KUBECONFIG_PATH="${KUBECONFIG_PATH:-${WORK_DIR}/kubeconfig}"
KEEP_KIND_CLUSTER="${KEEP_KIND_CLUSTER:-0}"

SYSTEM_NS="opensandbox-system"
DATAPLANE_NS="opensandbox-dataplane"
TENANT_A_NS="opensandbox-tenant-a"
TENANT_B_NS="opensandbox-tenant-b"
TENANT_A_KEY="fsb-tenant-a-secret-key"
TENANT_B_KEY="fsb-tenant-b-secret-key"
POOL_NAME="containerd-fastpath-pool"

FSB_PIN_FILE="${REPO_ROOT}/manifests/third-party/fast-sandbox.commit"
FSB_SRC_DIR="${FSB_SRC_DIR:-${REPO_ROOT}/.fast-sandbox/src}"

IMG_FSB_CONTROLLER="opensandbox/fsb-controller:e2e-local"
IMG_FSB_FASTLET="opensandbox/fsb-fastlet:e2e-local"
IMG_FSB_FASTLET_PROXY="opensandbox/fsb-fastlet-proxy:e2e-local"
IMG_SERVER="opensandbox/server:e2e-local"
IMG_EXECD="opensandbox/execd:e2e-local"
IMG_EGRESS="opensandbox/egress:e2e-local"
IMG_INGRESS="opensandbox/ingress:e2e-local"
IMG_WORKLOAD="opensandbox/fsb-containerd-workload:e2e-local"

SERVER_NODEPORT=30080
GATEWAY_NODEPORT=30081
SERVER_LOCAL_PORT="${SERVER_LOCAL_PORT:-18080}"
GATEWAY_LOCAL_PORT="${GATEWAY_LOCAL_PORT:-18081}"

FASTPATH_TLS_SECRET="fast-sandbox-fastpath-tls"
FASTPATH_CA_CONFIGMAP="fastpath-serving-ca"
FASTPATH_ENDPOINT="fast-sandbox-fastpath.${SYSTEM_NS}.svc:9090"
MITM_CA_SECRET="opensandbox-mitm-ca-v1"
VAULT_KEYRING_SECRET="opensandbox-egress-vault-keyring-v1"
OSS_PUBLISH_SECRET="sandbox-oss-credentials"

SERVER_PF_PID=""
GATEWAY_PF_PID=""
SERVER_ACCESS_HOST=""
GATEWAY_ACCESS_HOST=""
SIGNING_KEY=""
EXECD_PINNED_REF=""

log() { printf '\033[1;34m[fsb-containerd-e2e]\033[0m %s\n' "$*"; }
die() { printf '\033[1;31m[fsb-containerd-e2e] ERROR:\033[0m %s\n' "$*" >&2; exit 1; }

stop_port_forwards() {
  if [[ -n "${SERVER_PF_PID}" ]]; then
    kill "${SERVER_PF_PID}" 2>/dev/null || true
    wait "${SERVER_PF_PID}" 2>/dev/null || true
    SERVER_PF_PID=""
  fi
  if [[ -n "${GATEWAY_PF_PID}" ]]; then
    kill "${GATEWAY_PF_PID}" 2>/dev/null || true
    wait "${GATEWAY_PF_PID}" 2>/dev/null || true
    GATEWAY_PF_PID=""
  fi
}

cleanup() {
  local rc=$?
  stop_port_forwards
  if [[ "${rc}" -ne 0 ]]; then
    log "E2E failed (exit=${rc}); dumping cluster diagnostics"
    dump_diagnostics || true
  fi
  if [[ "${KEEP_KIND_CLUSTER}" != "1" ]]; then
    kind delete cluster --name "${KIND_CLUSTER}" >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

dump_diagnostics() {
  export KUBECONFIG="${KUBECONFIG_PATH}"
  echo "=== Nodes ==="
  kubectl get nodes -o wide || true
  echo "=== Pods (-A) ==="
  kubectl get pods -A -o wide || true
  echo "=== Leases (${SYSTEM_NS}) ==="
  kubectl get leases -n "${SYSTEM_NS}" -o wide || true
  echo "=== SandboxPools / Sandboxes / SandboxTemplates (-A) ==="
  kubectl get sandboxpools,sandboxes,sandboxtemplates -A -o wide || true
  for ns in "${SYSTEM_NS}" "${TENANT_A_NS}" "${TENANT_B_NS}"; do
    echo "=== Events (${ns}) ==="
    kubectl get events -n "${ns}" --sort-by=.lastTimestamp | tail -n 40 || true
  done
  for res in "deploy/fast-sandbox-controller" "deploy/fast-sandbox-fastpath" "deploy/opensandbox-server" "deploy/opensandbox-ingress-gateway"; do
    echo "=== Logs (${SYSTEM_NS} ${res}) ==="
    kubectl logs -n "${SYSTEM_NS}" "${res}" --all-containers --tail=120 2>&1 || true
  done
  for ns in "${TENANT_A_NS}" "${TENANT_B_NS}"; do
    echo "=== Fastlet & Egress Logs (${ns}) ==="
    kubectl logs -n "${ns}" -l "app=sandbox-fastlet" --all-containers --tail=100 2>&1 || true
  done
  echo "=== Kind containerd tasks ==="
  docker exec "${KIND_NODE}" ctr -n k8s.io tasks list 2>&1 || true
}

resolve_routable_kind_node_ip() {
  local node_ip
  node_ip="$(kubectl get node "${KIND_NODE}" -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}' 2>/dev/null || true)"
  if [[ -n "${node_ip}" ]] && curl -sk --connect-timeout 2 "https://${node_ip}:6443/livez" >/dev/null 2>&1; then
    printf '%s' "${node_ip}"
    return 0
  fi
  return 1
}

wait_http_ok() {
  local url="$1" label="$2" timeout_sec="${3:-60}"
  local deadline=$((SECONDS + timeout_sec))
  while (( SECONDS < deadline )); do
    if curl -fsS --max-time 3 --noproxy "*" "${url}" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  die "Timed out waiting for ${label} at ${url}"
}

prepare_fast_sandbox_checkout() {
  if [[ -n "${FSB_COMMIT_OVERRIDE:-}" ]]; then
    [[ "${FSB_COMMIT_OVERRIDE}" =~ ^[0-9a-f]{40}$ ]] \
      || die "FSB_COMMIT_OVERRIDE must be a 40-char SHA (got: ${FSB_COMMIT_OVERRIDE})"
    log "Overriding fast-sandbox pin to ${FSB_COMMIT_OVERRIDE}"
    sed -i.bak "s/^commit:.*/commit: ${FSB_COMMIT_OVERRIDE}/" "${FSB_PIN_FILE}"
    rm -f "${FSB_PIN_FILE}.bak"
    "${REPO_ROOT}/manifests/release/build-fast-sandbox.sh" --no-build --sync-crds
  fi

  local fsb_repo fsb_commit
  fsb_repo="$(sed -n 's/^repo:[[:space:]]*//p' "${FSB_PIN_FILE}")"
  fsb_commit="$(sed -n 's/^commit:[[:space:]]*//p' "${FSB_PIN_FILE}")"
  [[ -n "${fsb_repo}" && "${fsb_commit}" =~ ^[0-9a-f]{40}$ ]] \
    || die "Invalid fast-sandbox pin file: ${FSB_PIN_FILE}"

  if [[ ! -d "${FSB_SRC_DIR}/.git" ]]; then
    log "Cloning ${fsb_repo} -> ${FSB_SRC_DIR}"
    mkdir -p "$(dirname "${FSB_SRC_DIR}")"
    git clone --filter=blob:none "${fsb_repo}" "${FSB_SRC_DIR}" 2>/dev/null \
      || git clone "${fsb_repo}" "${FSB_SRC_DIR}"
  fi

  if ! git -C "${FSB_SRC_DIR}" fetch --quiet origin "${fsb_commit}" 2>/dev/null; then
    git -C "${FSB_SRC_DIR}" fetch --quiet origin '+refs/heads/*:refs/remotes/origin/*'
  fi
  git -C "${FSB_SRC_DIR}" checkout --force --quiet "${fsb_commit}"
  log "fast-sandbox ready @ $(git -C "${FSB_SRC_DIR}" rev-parse --short HEAD)"
}

build_logged_bg() {
  local log_file="$1"
  shift
  "$@" >"${log_file}" 2>&1
}

build_images() {
  mkdir -p "${WORK_DIR}/build-logs"
  log "Building fast-sandbox core containerd images (controller, fastlet, fastlet-proxy)"
  make -C "${FSB_SRC_DIR}" images COMPONENT=controller REGISTRY=opensandbox CONTROLLER_IMAGE="${IMG_FSB_CONTROLLER}"
  make -C "${FSB_SRC_DIR}" images COMPONENT=fastlet REGISTRY=opensandbox FASTLET_IMAGE="${IMG_FSB_FASTLET}"
  make -C "${FSB_SRC_DIR}" images COMPONENT=fastlet-proxy REGISTRY=opensandbox FASTLET_PROXY_IMAGE="${IMG_FSB_FASTLET_PROXY}"

  log "Building OpenSandbox server, execd, egress, ingress, and workload images in parallel"
  local pid_server pid_execd pid_egress pid_ingress
  build_logged_bg "${WORK_DIR}/build-logs/server.log" \
    docker build -f "${REPO_ROOT}/server/Dockerfile" -t "${IMG_SERVER}" "${REPO_ROOT}/server" &
  pid_server=$!
  build_logged_bg "${WORK_DIR}/build-logs/execd.log" \
    docker build -f "${REPO_ROOT}/components/execd/Dockerfile" -t "${IMG_EXECD}" "${REPO_ROOT}" &
  pid_execd=$!
  build_logged_bg "${WORK_DIR}/build-logs/egress.log" \
    docker build -f "${REPO_ROOT}/components/egress/Dockerfile" -t "${IMG_EGRESS}" "${REPO_ROOT}" &
  pid_egress=$!
  build_logged_bg "${WORK_DIR}/build-logs/ingress.log" \
    docker build -f "${REPO_ROOT}/components/ingress/Dockerfile" -t "${IMG_INGRESS}" "${REPO_ROOT}" &
  pid_ingress=$!

  printf 'FROM alpine:3.20\nLABEL opensandbox.e2e="fsb-containerd-workload"\n' \
    | docker build -t "${IMG_WORKLOAD}" - >/dev/null

  local pair pid name
  for pair in "${pid_server}:server" "${pid_execd}:execd" "${pid_egress}:egress" "${pid_ingress}:ingress"; do
    pid="${pair%%:*}"
    name="${pair##*:}"
    if ! wait "${pid}"; then
      cat "${WORK_DIR}/build-logs/${name}.log" >&2 || true
      die "Docker build failed for ${name}"
    fi
  done
}

setup_kind_cluster() {
  mkdir -p "${WORK_DIR}" "${GEN_DIR}"
  local existing_clusters
  existing_clusters="$(kind get clusters 2>/dev/null || true)"
  if grep -qx "${KIND_CLUSTER}" <<<"${existing_clusters}"; then
    log "Deleting pre-existing Kind cluster ${KIND_CLUSTER}"
    kind delete cluster --name "${KIND_CLUSTER}"
  fi

  cat > "${GEN_DIR}/kind-config.yaml" <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
name: ${KIND_CLUSTER}
kubeadmConfigPatches:
- |
  kind: ClusterConfiguration
  apiServer:
    extraArgs:
      service-account-jwks-uri: https://kubernetes.default.svc.cluster.local/openid/v1/jwks
- |
  apiVersion: kubelet.config.k8s.io/v1beta1
  kind: KubeletConfiguration
  syncFrequency: 5s
nodes:
- role: control-plane
EOF

  log "Creating Kind cluster ${KIND_CLUSTER} (kindest/node:${KIND_K8S_VERSION})"
  kind create cluster \
    --name "${KIND_CLUSTER}" \
    --image "kindest/node:${KIND_K8S_VERSION}" \
    --config "${GEN_DIR}/kind-config.yaml" \
    --kubeconfig "${KUBECONFIG_PATH}"
  export KUBECONFIG="${KUBECONFIG_PATH}"
  if [[ -n "${GITHUB_ENV:-}" ]]; then
    echo "KUBECONFIG=${KUBECONFIG_PATH}" >> "${GITHUB_ENV}"
  fi

  log "Loading images into Kind cluster ${KIND_CLUSTER}"
  local img
  for img in \
    "${IMG_FSB_CONTROLLER}" \
    "${IMG_FSB_FASTLET}" \
    "${IMG_FSB_FASTLET_PROXY}" \
    "${IMG_SERVER}" \
    "${IMG_EGRESS}" \
    "${IMG_INGRESS}"; do
    kind load docker-image --name "${KIND_CLUSTER}" "${img}"
  done

  # Import execd and the workload image with digests preserved so fastlet's
  # containerd OCI resolver satisfies digest-pinned InfraComponent lookups and
  # warmImages locally without contacting external registries.
  # Capture `ctr images ls` output before running awk to avoid SIGPIPE (141)
  # under `set -o pipefail`.
  docker save "${IMG_EXECD}" \
    | docker exec --privileged -i "${KIND_NODE}" ctr -n k8s.io images import --digests --snapshotter=overlayfs - >/dev/null
  local ctr_images execd_ctr_ref execd_digest
  ctr_images="$(docker exec "${KIND_NODE}" ctr -n k8s.io images ls)"
  execd_ctr_ref="$(awk '!found && $1 ~ /(^|\/)opensandbox\/execd:e2e-local$/ {print $1; found=1}' <<<"${ctr_images}")"
  execd_digest="$(awk '!found && $1 ~ /(^|\/)opensandbox\/execd:e2e-local$/ {print $3; found=1}' <<<"${ctr_images}")"
  [[ "${execd_digest}" =~ ^sha256:[0-9a-f]{64}$ ]] \
    || die "Failed to resolve digest for ${IMG_EXECD} in Kind containerd"
  EXECD_PINNED_REF="docker.io/opensandbox/execd@${execd_digest}"
  docker exec "${KIND_NODE}" ctr -n k8s.io images tag --force "${execd_ctr_ref}" "${EXECD_PINNED_REF}" >/dev/null
  log "Pinned local execd InfraComponent artifact: ${EXECD_PINNED_REF}"

  docker save "${IMG_WORKLOAD}" \
    | docker exec --privileged -i "${KIND_NODE}" ctr -n k8s.io images import --digests --snapshotter=overlayfs - >/dev/null
  local wl_ctr_ref
  ctr_images="$(docker exec "${KIND_NODE}" ctr -n k8s.io images ls)"
  wl_ctr_ref="$(awk '!found && $1 ~ /(^|\/)opensandbox\/fsb-containerd-workload:e2e-local$/ {print $1; found=1}' <<<"${ctr_images}")"
  [[ -n "${wl_ctr_ref}" ]] \
    || die "Failed to locate ${IMG_WORKLOAD} in Kind containerd"
  docker exec "${KIND_NODE}" ctr -n k8s.io images tag --force "${wl_ctr_ref}" "docker.io/${IMG_WORKLOAD}" >/dev/null
}

provision_fastpath_tls_and_control_plane() {
  local ns
  for ns in "${SYSTEM_NS}" "${DATAPLANE_NS}" "${TENANT_A_NS}" "${TENANT_B_NS}"; do
    kubectl create namespace "${ns}" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  done

  local tls_dir="${GEN_DIR}/fastpath-tls"
  mkdir -p "${tls_dir}"
  cat > "${tls_dir}/fastpath.cnf" <<EOF
[req]
distinguished_name = dn
prompt = no
[dn]
CN = fast-sandbox-fastpath-ca
[v3_ca]
basicConstraints = critical, CA:TRUE
keyUsage = critical, keyCertSign, cRLSign
subjectKeyIdentifier = hash
authorityKeyIdentifier = keyid:always
[v3_server]
basicConstraints = CA:FALSE
keyUsage = critical, digitalSignature, keyEncipherment
extendedKeyUsage = serverAuth
subjectKeyIdentifier = hash
authorityKeyIdentifier = keyid, issuer
subjectAltName = DNS:fast-sandbox-fastpath,DNS:fast-sandbox-fastpath.${SYSTEM_NS},DNS:fast-sandbox-fastpath.${SYSTEM_NS}.svc,DNS:fast-sandbox-fastpath.${SYSTEM_NS}.svc.cluster.local
EOF
  openssl req -x509 -new -newkey rsa:2048 -sha256 -nodes -days 30 \
    -keyout "${tls_dir}/ca.key" -out "${tls_dir}/ca.crt" \
    -config "${tls_dir}/fastpath.cnf" -extensions v3_ca >/dev/null 2>&1
  openssl req -new -newkey rsa:2048 -sha256 -nodes \
    -keyout "${tls_dir}/tls.key" -out "${tls_dir}/tls.csr" \
    -subj "/CN=fast-sandbox-fastpath.${SYSTEM_NS}.svc" >/dev/null 2>&1
  openssl x509 -req -sha256 -days 30 \
    -in "${tls_dir}/tls.csr" -CA "${tls_dir}/ca.crt" -CAkey "${tls_dir}/ca.key" \
    -CAcreateserial -out "${tls_dir}/tls.crt" \
    -extfile "${tls_dir}/fastpath.cnf" -extensions v3_server >/dev/null 2>&1

  kubectl -n "${SYSTEM_NS}" create secret tls "${FASTPATH_TLS_SECRET}" \
    --cert="${tls_dir}/tls.crt" --key="${tls_dir}/tls.key" \
    --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  kubectl -n "${SYSTEM_NS}" create configmap "${FASTPATH_CA_CONFIGMAP}" \
    --from-file=ca.crt="${tls_dir}/ca.crt" \
    --dry-run=client -o yaml | kubectl apply -f - >/dev/null

  helm template fsb-base "${REPO_ROOT}/manifests/charts/base" \
    --namespace "${SYSTEM_NS}" \
    --set fastSandbox.callerAuth.enabled=true \
    > "${GEN_DIR}/fsb-base.yaml"
  kubectl apply -f "${GEN_DIR}/fsb-base.yaml" >/dev/null

  helm template fast-sandbox "${REPO_ROOT}/manifests/charts/fast-sandbox" \
    --namespace "${SYSTEM_NS}" \
    --set runtime.enabled=false \
    --set fastpath.callerAuth.enabled=true \
    --set fastpath.tls.existingSecret="${FASTPATH_TLS_SECRET}" \
    --set "fastpath.callerAuth.namespaces={${DATAPLANE_NS},${TENANT_A_NS},${TENANT_B_NS}}" \
    --set controller.image.repository="opensandbox/fsb-controller" \
    --set controller.image.tag="e2e-local" \
    --set controller.fastletProxyImage="${IMG_FSB_FASTLET_PROXY}" \
    --set controller.resources.requests.cpu=100m \
    --set controller.resources.requests.memory=128Mi \
    --set controller.resources.limits.cpu=1 \
    --set controller.resources.limits.memory=512Mi \
    --set controller.fastletProxy.resources.requests.cpu=25m \
    --set controller.fastletProxy.resources.requests.memory=32Mi \
    --set controller.fastletProxy.resources.limits.cpu=250m \
    --set controller.fastletProxy.resources.limits.memory=128Mi \
    > "${GEN_DIR}/fast-sandbox.yaml"
  kubectl apply -f "${GEN_DIR}/fast-sandbox.yaml" >/dev/null

  kubectl -n "${SYSTEM_NS}" rollout status deploy/fast-sandbox-controller --timeout=120s
}

provision_tenant_pools() {
  local mitm_dir="${GEN_DIR}/mitm-ca"
  mkdir -p "${mitm_dir}"
  openssl req -x509 -new -newkey rsa:2048 -sha256 -nodes -days 30 \
    -keyout "${mitm_dir}/tls.key" -out "${mitm_dir}/tls.crt" \
    -subj "/CN=${MITM_CA_SECRET}" \
    -addext "basicConstraints=critical,CA:TRUE" \
    -addext "keyUsage=critical,keyCertSign,cRLSign" >/dev/null 2>&1

  local kek_b64 keyring_file="${GEN_DIR}/keyring.json"
  kek_b64="$(openssl rand -base64 32 | tr -d '\n')"
  jq -nc --arg kid "pool-kek-v1" --arg key "${kek_b64}" \
    '{activeKid: $kid, keys: {($kid): $key}}' > "${keyring_file}"

  local tenant_ns
  for tenant_ns in "${TENANT_A_NS}" "${TENANT_B_NS}"; do
    kubectl -n "${tenant_ns}" create secret generic "${MITM_CA_SECRET}" \
      --from-file=tls.crt="${mitm_dir}/tls.crt" \
      --from-file=tls.key="${mitm_dir}/tls.key" \
      --from-file=ca.crt="${mitm_dir}/tls.crt" \
      --dry-run=client -o yaml | kubectl apply -f - >/dev/null

    kubectl -n "${tenant_ns}" create secret generic "${VAULT_KEYRING_SECRET}" \
      --from-file=keyring.json="${keyring_file}" \
      --dry-run=client -o yaml | kubectl apply -f - >/dev/null

    kubectl -n "${tenant_ns}" create secret generic "${OSS_PUBLISH_SECRET}" \
      --from-literal=accessKeyId="e2e-ak" \
      --from-literal=secretAccessKey="e2e-sk" \
      --dry-run=client -o yaml | kubectl apply -f - >/dev/null

    cat <<EOF | kubectl apply -f - >/dev/null
apiVersion: sandbox.fast.io/v1alpha2
kind: SandboxPool
metadata:
  name: ${POOL_NAME}
  namespace: ${tenant_ns}
spec:
  runtime: container
  capacity:
    poolMin: 1
    poolMax: 1
    bufferMin: 0
    bufferMax: 0
  maxSandboxesPerPod: 2
  warmImages:
  - docker.io/${IMG_WORKLOAD}
  infraComponents:
  - name: execd
    artifact:
      source:
        image:
          reference: ${EXECD_PINNED_REF}
      mappings:
      - sourcePath: /execd
        targetPath: /.fast/components/execd/execd
    process:
      command: ["/.fast/components/execd/execd"]
      restartPolicy: OnFailure
      healthCheck:
        httpGet:
          path: /ping
        timeoutSeconds: 10
    endpoint:
      protocol: HTTP
      port: 44772
  actionHandlers:
  - name: egress
    targetHTTPPort: 18080
    hooks:
    - sandbox.runtime-ready
    - sandbox.data-plane-ready
  sandboxResources:
    mode: ResourceAware
    cpu: 500m
    memory: 256Mi
    pids: 128
    overcommitRatio:
      cpu: "2"
      memory: "2"
  fastletTemplate:
    spec:
      containers:
      - name: fastlet
        image: ${IMG_FSB_FASTLET}
        imagePullPolicy: IfNotPresent
      - name: egress
        image: ${IMG_EGRESS}
        imagePullPolicy: IfNotPresent
        env:
        - name: OPENSANDBOX_EGRESS_PROFILE
          value: "fast-sandbox"
        - name: OPENSANDBOX_EGRESS_MODE
          value: "dns+nft"
        - name: OPENSANDBOX_EGRESS_VAULT_DIR
          value: /var/lib/opensandbox-egress/vault
        - name: OPENSANDBOX_EGRESS_VAULT_KEYRING_FILE
          value: /var/egress/vault-keyring/keyring.json
        - name: OPENSANDBOX_EGRESS_POLICY_DIR
          value: /var/lib/opensandbox-egress/policy
        - name: OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT
          value: "true"
        - name: OPENSANDBOX_EGRESS_MITM_CA_SEED_DIR
          value: /var/egress/mitm-ca-seed
        - name: OPENSANDBOX_EGRESS_MITMPROXY_UPSTREAM_EXTRA_CA
          value: /var/egress/mitm-ca-seed/tls.crt
        volumeMounts:
        - name: egress-state
          mountPath: /var/lib/opensandbox-egress
        - name: mitm-ca-seed
          mountPath: /var/egress/mitm-ca-seed
          readOnly: true
        - name: vault-keyring
          mountPath: /var/egress/vault-keyring
          readOnly: true
        securityContext:
          capabilities:
            add:
            - NET_ADMIN
            - NET_RAW
        resources:
          requests:
            cpu: 50m
            memory: 64Mi
          limits:
            cpu: 500m
            memory: 256Mi
      volumes:
      - name: egress-state
        emptyDir: {}
      - name: mitm-ca-seed
        secret:
          secretName: ${MITM_CA_SECRET}
          items:
          - key: tls.crt
            path: tls.crt
          - key: tls.key
            path: tls.key
      - name: vault-keyring
        secret:
          secretName: ${VAULT_KEYRING_SECRET}
          defaultMode: 0400
EOF
  done

  for tenant_ns in "${TENANT_A_NS}" "${TENANT_B_NS}"; do
    log "Waiting for ready Fastlet Pod in ${tenant_ns}/${POOL_NAME}"
    local deadline=$((SECONDS + 180))
    while (( SECONDS < deadline )); do
      local ready_pods invalid_msg
      ready_pods="$(kubectl -n "${tenant_ns}" get sandboxpool "${POOL_NAME}" -o jsonpath='{.status.readyPods}' 2>/dev/null || echo 0)"
      if [[ "${ready_pods:-0}" -ge 1 ]]; then
        break
      fi
      invalid_msg="$(kubectl -n "${tenant_ns}" get sandboxpool "${POOL_NAME}" -o jsonpath='{.status.conditions[?(@.type=="RuntimeReady")].message}' 2>/dev/null || true)"
      if [[ "${invalid_msg}" == *"Invalid"* || "${invalid_msg}" == *"must not"* || "${invalid_msg}" == *"unsupported"* ]]; then
        die "SandboxPool ${tenant_ns}/${POOL_NAME} rejected: ${invalid_msg}"
      fi
      sleep 2
    done
    kubectl wait --for=condition=Ready pod -l "app=sandbox-fastlet,fast-sandbox.io/pool=${POOL_NAME}" -n "${tenant_ns}" --timeout=120s
  done
}

deploy_opensandbox_server_and_gateway() {
  local route_mode="$1"
  stop_port_forwards

  local kind_node_ip=""
  if kind_node_ip="$(resolve_routable_kind_node_ip)"; then
    SERVER_ACCESS_HOST="${kind_node_ip}:${SERVER_NODEPORT}"
    GATEWAY_ACCESS_HOST="${kind_node_ip}:${GATEWAY_NODEPORT}"
  else
    SERVER_ACCESS_HOST="127.0.0.1:${SERVER_LOCAL_PORT}"
    GATEWAY_ACCESS_HOST="127.0.0.1:${GATEWAY_LOCAL_PORT}"
  fi

  if [[ -z "${SIGNING_KEY}" ]]; then
    SIGNING_KEY="$(openssl rand -base64 32 | tr -d '\n')"
    local execd_key
    execd_key="$(openssl rand -base64 32 | tr -d '\n')"
    kubectl -n "${SYSTEM_NS}" create secret generic opensandbox-execd-signing \
      --from-literal=keys.json="{\"active\":\"v1\",\"keys\":{\"v1\":\"${execd_key}\"}}" \
      --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  fi

  cat > "${GEN_DIR}/tenants.toml" <<EOF
[[tenants]]
name = "tenant-a"
namespace = "${TENANT_A_NS}"
api_keys = ["${TENANT_A_KEY}"]

[[tenants]]
name = "tenant-b"
namespace = "${TENANT_B_NS}"
api_keys = ["${TENANT_B_KEY}"]
EOF

  cat > "${GEN_DIR}/server-config.toml" <<EOF
[server]
host = "0.0.0.0"
port = 80

[log]
level = "INFO"

[tenants]
provider = "file"

[store]
type = "sqlite"
path = "/var/lib/opensandbox-server/opensandbox.db"

[runtime]
type = "kubernetes"
execd_image = "${IMG_EXECD}"
execd_run_as_init = false

[execd]
auth_signing_key_file = "/var/run/secrets/opensandbox/execd-signing/keys.json"

[kubernetes]
namespace = "${DATAPLANE_NS}"
fastpath_endpoint = "${FASTPATH_ENDPOINT}"
fastpath_auth_enabled = true
fastpath_tls_ca_file = "/etc/opensandbox/fastpath-ca/ca.crt"
fastpath_resource_pool = "${POOL_NAME}"
fastpath_wait_ready_seconds = 30.0
template_s3_publish_secret = "${OSS_PUBLISH_SECRET}"
template_mitm_ca_secret = "${MITM_CA_SECRET}"
template_mitm_ca_secret_key = "ca.crt"
EOF

  helm template opensandbox-server "${REPO_ROOT}/manifests/charts/server" \
    --namespace "${SYSTEM_NS}" \
    --set server.image.repository="opensandbox/server" \
    --set server.image.tag="e2e-local" \
    --set server.strategy.type=Recreate \
    --set server.service.type=NodePort \
    --set server.service.nodePort="${SERVER_NODEPORT}" \
    --set server.terminationGracePeriodSeconds=5 \
    --set server.lifecycle=null \
    --set server.resources.requests.cpu=100m \
    --set server.resources.requests.memory=256Mi \
    --set server.resources.limits.cpu=1 \
    --set server.resources.limits.memory=1Gi \
    --set server.fastpath.caConfigMap="${FASTPATH_CA_CONFIGMAP}" \
    --set server.execdAuth.existingSecret=opensandbox-execd-signing \
    --set "server.env[0].name=SANDBOX_TENANTS_CONFIG_PATH" \
    --set "server.env[0].value=/etc/opensandbox/tenants.toml" \
    --set "server.volumes[0].name=server-store" \
    --set "server.volumes[0].hostPath.path=/var/lib/opensandbox-server-store" \
    --set "server.volumes[0].hostPath.type=DirectoryOrCreate" \
    --set "server.volumeMounts[0].name=server-store" \
    --set "server.volumeMounts[0].mountPath=/var/lib/opensandbox-server" \
    --set-file "extraFiles.tenants\\.toml=${GEN_DIR}/tenants.toml" \
    --set-file configToml="${GEN_DIR}/server-config.toml" \
    --set server.gateway.enabled=true \
    --set server.gateway.host="${GATEWAY_ACCESS_HOST}" \
    --set server.gateway.gatewayRouteMode="${route_mode}" \
    --set server.gateway.secureAccess.activeKey=a \
    --set "server.gateway.secureAccess.keys[0].key_id=a" \
    --set "server.gateway.secureAccess.keys[0].key=${SIGNING_KEY}" \
    > "${GEN_DIR}/osb-server-${route_mode}.yaml"
  kubectl apply -f "${GEN_DIR}/osb-server-${route_mode}.yaml" >/dev/null

  helm template opensandbox-ingress-gateway "${REPO_ROOT}/manifests/charts/ingress-gateway" \
    --namespace "${SYSTEM_NS}" \
    --set gateway.image.repository="opensandbox/ingress" \
    --set gateway.image.tag="e2e-local" \
    --set gateway.replicaCount=1 \
    --set gateway.strategy.type=Recreate \
    --set gateway.terminationGracePeriodSeconds=5 \
    --set gateway.lifecycle=null \
    --set gateway.providerType=fast-sandbox \
    --set gateway.gatewayRouteMode="${route_mode}" \
    --set gateway.fastpathEndpoint="${FASTPATH_ENDPOINT}" \
    --set gateway.fastpathAuth.enabled=true \
    --set gateway.fastpathAuth.caConfigMap="${FASTPATH_CA_CONFIGMAP}" \
    --set "gateway.secureAccess.keys[0].key_id=a" \
    --set "gateway.secureAccess.keys[0].key=${SIGNING_KEY}" \
    --set gateway.service.type=NodePort \
    --set gateway.service.nodePort="${GATEWAY_NODEPORT}" \
    --set gateway.resources.requests.cpu=100m \
    --set gateway.resources.requests.memory=128Mi \
    --set gateway.resources.limits.cpu=1 \
    --set gateway.resources.limits.memory=512Mi \
    > "${GEN_DIR}/osb-gateway-${route_mode}.yaml"
  kubectl apply -f "${GEN_DIR}/osb-gateway-${route_mode}.yaml" >/dev/null

  kubectl -n "${SYSTEM_NS}" rollout status deploy/opensandbox-server --timeout=120s
  kubectl -n "${SYSTEM_NS}" rollout status deploy/opensandbox-ingress-gateway --timeout=120s

  if [[ -z "${kind_node_ip}" ]]; then
    kubectl -n "${SYSTEM_NS}" port-forward svc/opensandbox-server "${SERVER_LOCAL_PORT}:80" >/tmp/fsb-osb-server-pf.log 2>&1 &
    SERVER_PF_PID=$!
    kubectl -n "${SYSTEM_NS}" port-forward svc/opensandbox-ingress-gateway "${GATEWAY_LOCAL_PORT}:80" >/tmp/fsb-osb-gw-pf.log 2>&1 &
    GATEWAY_PF_PID=$!
  fi

  wait_http_ok "http://${SERVER_ACCESS_HOST}/health" "opensandbox-server (${route_mode})" 60
  wait_http_ok "http://${GATEWAY_ACCESS_HOST}/status.ok" "opensandbox-ingress-gateway (${route_mode})" 60
  log "OpenSandbox server (${SERVER_ACCESS_HOST}) & gateway (${GATEWAY_ACCESS_HOST}) ready [route_mode=${route_mode}]"
}

switch_to_split_ha_control_plane() {
  log "Switching fast-sandbox control plane from single-process (--role=all) to split multi-replica HA (--role=controller x2 + --role=fastpath x2)"
  kubectl -n "${SYSTEM_NS}" delete deploy/fast-sandbox-controller --ignore-not-found=true --wait=true >/dev/null

  cat <<EOF | kubectl apply -f - >/dev/null
apiVersion: apps/v1
kind: Deployment
metadata:
  name: fast-sandbox-controller
  namespace: ${SYSTEM_NS}
  labels:
    app: fast-sandbox-controller
    fast-sandbox.io/control-plane-role: controller
spec:
  replicas: 2
  selector:
    matchLabels:
      app: fast-sandbox-controller
      fast-sandbox.io/control-plane-role: controller
  template:
    metadata:
      labels:
        app: fast-sandbox-controller
        fast-sandbox.io/control-plane-role: controller
    spec:
      serviceAccountName: fast-sandbox-controller
      terminationGracePeriodSeconds: 5
      containers:
      - name: manager
        image: ${IMG_FSB_CONTROLLER}
        imagePullPolicy: IfNotPresent
        command: ["./controller"]
        args:
        - --role=controller
        - --metrics-bind-address=:9091
        - --health-probe-bind-address=:5758
        - --fastlet-heartbeat-interval=3s
        - --fastlet-proxy-image=${IMG_FSB_FASTLET_PROXY}
        - --fastlet-proxy-request-cpu=25m
        - --fastlet-proxy-request-memory=32Mi
        - --fastlet-proxy-limit-cpu=250m
        - --fastlet-proxy-limit-memory=128Mi
        - --runtime-environment-namespace=${SYSTEM_NS}
        env:
        - name: POD_UID
          valueFrom:
            fieldRef:
              fieldPath: metadata.uid
        - name: FAST_SANDBOX_ROUTE_VERIFY_PUBLIC_KEY
          valueFrom:
            secretKeyRef:
              name: fast-sandbox-route-keys
              key: public-key
        ports:
        - name: health
          containerPort: 5758
        - name: metrics
          containerPort: 9091
        readinessProbe:
          httpGet:
            path: /readyz
            port: health
        livenessProbe:
          httpGet:
            path: /healthz
            port: health
        resources:
          requests:
            cpu: 50m
            memory: 128Mi
          limits:
            cpu: "1"
            memory: 512Mi
        volumeMounts:
        - name: artifact-store
          mountPath: /etc/fast-sandbox/artifact-store
          readOnly: true
      volumes:
      - name: artifact-store
        configMap:
          name: fast-sandbox-artifact-store
          optional: true
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: fast-sandbox-fastpath
  namespace: ${SYSTEM_NS}
  labels:
    app: fast-sandbox-fastpath
    fast-sandbox.io/control-plane-role: fastpath
spec:
  replicas: 2
  selector:
    matchLabels:
      app: fast-sandbox-fastpath
      fast-sandbox.io/control-plane-role: fastpath
  template:
    metadata:
      labels:
        app: fast-sandbox-fastpath
        fast-sandbox.io/control-plane-role: fastpath
    spec:
      serviceAccountName: fast-sandbox-fastpath
      terminationGracePeriodSeconds: 5
      containers:
      - name: manager
        image: ${IMG_FSB_CONTROLLER}
        imagePullPolicy: IfNotPresent
        command: ["./controller"]
        args:
        - --role=fastpath
        - --metrics-bind-address=:9091
        - --health-probe-bind-address=:5758
        - --fastpath-bind-address=:9090
        - --fastlet-heartbeat-interval=3s
        - --fastpath-auth-enabled=true
        - --fastpath-auth-policy-file=/etc/fast-sandbox/callers/callers.json
        - --fastpath-tls-cert-file=/etc/fast-sandbox/tls/tls.crt
        - --fastpath-tls-key-file=/etc/fast-sandbox/tls/tls.key
        env:
        - name: POD_UID
          valueFrom:
            fieldRef:
              fieldPath: metadata.uid
        - name: FAST_SANDBOX_ROUTE_SIGNING_PRIVATE_KEY
          valueFrom:
            secretKeyRef:
              name: fast-sandbox-route-keys
              key: private-key
        ports:
        - name: grpc
          containerPort: 9090
        - name: health
          containerPort: 5758
        - name: metrics
          containerPort: 9091
        readinessProbe:
          httpGet:
            path: /readyz
            port: health
        livenessProbe:
          httpGet:
            path: /healthz
            port: health
        resources:
          requests:
            cpu: 50m
            memory: 128Mi
          limits:
            cpu: "1"
            memory: 512Mi
        volumeMounts:
        - name: fastpath-callers
          mountPath: /etc/fast-sandbox/callers
          readOnly: true
        - name: fastpath-tls
          mountPath: /etc/fast-sandbox/tls
          readOnly: true
      volumes:
      - name: fastpath-callers
        configMap:
          name: fast-sandbox-fastpath-callers
      - name: fastpath-tls
        secret:
          secretName: ${FASTPATH_TLS_SECRET}
---
apiVersion: v1
kind: Service
metadata:
  name: fast-sandbox-fastpath
  namespace: ${SYSTEM_NS}
spec:
  selector:
    app: fast-sandbox-fastpath
    fast-sandbox.io/control-plane-role: fastpath
  ports:
  - name: grpc
    port: 9090
    targetPort: grpc
EOF

  kubectl -n "${SYSTEM_NS}" rollout status deploy/fast-sandbox-controller --timeout=120s
  kubectl -n "${SYSTEM_NS}" rollout status deploy/fast-sandbox-fastpath --timeout=120s

  local deadline=$((SECONDS + 60))
  while (( SECONDS < deadline )); do
    local holder
    holder="$(kubectl -n "${SYSTEM_NS}" get lease fast-sandbox-reconciler.sandbox.fast.io -o jsonpath='{.spec.holderIdentity}' 2>/dev/null || true)"
    if [[ -n "${holder}" ]]; then
      log "Split HA control plane ready (active controller leader: ${holder})"
      return 0
    fi
    sleep 1
  done
  die "Timed out waiting for Lease fast-sandbox-reconciler.sandbox.fast.io holderIdentity"
}

run_pytest_phase() {
  local phase="$1"
  export OPENSANDBOX_TEST_FSB_GATE="1"
  export OPENSANDBOX_TEST_FSB_GATE_PHASE="${phase}"
  export OPENSANDBOX_TEST_DOMAIN="${SERVER_ACCESS_HOST}"
  export OPENSANDBOX_TEST_GATEWAY="${GATEWAY_ACCESS_HOST}"
  export OPENSANDBOX_TEST_PROTOCOL="http"
  export OPENSANDBOX_TEST_FSB_TENANT_A_KEY="${TENANT_A_KEY}"
  export OPENSANDBOX_TEST_FSB_TENANT_B_KEY="${TENANT_B_KEY}"
  export OPENSANDBOX_TEST_FSB_TENANT_A_NS="${TENANT_A_NS}"
  export OPENSANDBOX_TEST_FSB_TENANT_B_NS="${TENANT_B_NS}"
  export OPENSANDBOX_TEST_FSB_SYSTEM_NS="${SYSTEM_NS}"
  export OPENSANDBOX_TEST_FSB_KIND_NODE="${KIND_NODE}"
  export OPENSANDBOX_TEST_FSB_WORKLOAD_IMAGE="docker.io/${IMG_WORKLOAD}"
  export KUBECONFIG="${KUBECONFIG_PATH}"

  log "Running pytest phase=${phase}"
  (
    cd "${REPO_ROOT}/tests/python"
    uv sync --quiet
    uv run pytest -v -s "tests/test_fsb_fastpath_gate_e2e.py" -k "phase_${phase}"
  )
}

main() {
  prepare_fast_sandbox_checkout
  build_images
  setup_kind_cluster
  provision_fastpath_tls_and_control_plane
  provision_tenant_pools

  # Phase 1: header route mode on default chart topology
  deploy_opensandbox_server_and_gateway "header"
  run_pytest_phase "header"

  # Phase 2: uri route mode (f1./f2. path-prefix scopes + WebSocket/SSE)
  deploy_opensandbox_server_and_gateway "uri"
  run_pytest_phase "uri"

  # Phase 3: split multi-replica HA control plane leader & FastPath failover
  switch_to_split_ha_control_plane
  run_pytest_phase "ha"

  log "All Fast-Sandbox Containerd FastPath gate phases PASSED"
}

main "$@"
