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

# Shared helpers for the Kubernetes Python E2E entrypoints:
#   scripts/python-k8s-e2e.sh, scripts/python-k8s-e2e-ingress.sh
# (this file is scripts/common/kubernetes-e2e.sh — library only, not the top-level runner).
# Source after setting REPO_ROOT and the usual E2E_* / image env vars.
#
# Optional:
#   E2E_SERVER_GATEWAY_ENABLED=true — enable the server [ingress] announcement and
#     deploy the ingress-gateway chart (components/ingress) alongside the server.
#   E2E_GATEWAY_ROUTE_MODE — when gateway enabled: header | uri (default header). Matches
#     server.gateway.gatewayRouteMode and ingress-gateway gateway.gatewayRouteMode.

k8s_e2e_export_kubeconfig() {
  export KUBECONFIG="${KUBECONFIG_PATH}"
  if [ -n "${GITHUB_ENV:-}" ]; then
    echo "KUBECONFIG=${KUBECONFIG_PATH}" >> "${GITHUB_ENV}"
  fi
}

# Resolve the Kind control-plane container IP when directly routable from the
# runner host (Linux CI). Direct NodePort access avoids kubectl port-forward's
# SPDY multiplexer wedging ("error creating error stream: Timeout occurred")
# after half-closed SSE watch streams; macOS Docker Desktop falls back to
# kubectl port-forward automatically.
k8s_e2e_resolve_routable_kind_node_ip() {
  local node_ip
  node_ip="$(kubectl get node "${KIND_CLUSTER}-control-plane" -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}' 2>/dev/null || true)"
  if [ -n "${node_ip}" ] && curl -sk --connect-timeout 2 "https://${node_ip}:6443/livez" >/dev/null 2>&1; then
    printf '%s' "${node_ip}"
    return 0
  fi
  return 1
}

k8s_e2e_configure_kind_snapshot_registry() {
  local namespace="$1"
  local registry_host="$2"
  local registry_addr="$3"
  local cluster_ip
  cluster_ip="$(kubectl get service docker-registry -n "${namespace}" -o jsonpath='{.spec.clusterIP}')"
  if [ -z "${cluster_ip}" ] || [ "${cluster_ip}" = "None" ]; then
    echo "docker-registry Service in ${namespace} has no ClusterIP: ${cluster_ip}" >&2
    return 1
  fi

  local node
  for node in $(kind get nodes --name "${KIND_CLUSTER}"); do
    docker exec "${node}" sh -c 'set -eu
config=/etc/containerd/config.toml
dump=$(containerd config dump)
hosts_dir=$(printf "%s\n" "$dump" | awk -F "[\"\047]" '\''
  /^[[:space:]]*\[/ { registry = /\.registry\]/ }
  registry && /^[[:space:]]*config_path[[:space:]]*=/ { print $2; exit }
'\'')
restart=false
if [ -z "$hosts_dir" ]; then
  hosts_dir=/etc/containerd/certs.d
  plugin=io.containerd.grpc.v1.cri
  if grep -Eq "^[[:space:]]*version[[:space:]]*=[[:space:]]*3([[:space:]]|$)" "$config"; then
    plugin=io.containerd.cri.v1.images
  fi
  tmp=$(mktemp)
  trap "rm -f \"$tmp\"" EXIT
  awk -v plugin="$plugin" -v dir="$hosts_dir" '\''
    /^[[:space:]]*\[/ {
      header = $0
      sub(/#.*/, "", header)
      gsub(/[[:space:]"\047]/, "", header)
      registry = (header == "[plugins." plugin ".registry]")
      if (registry) {
        print
        print "  config_path = \"" dir "\""
        found = 1
        next
      }
    }
    registry && /^[[:space:]]*["\047]?config_path["\047]?[[:space:]]*=/ { next }
    { print }
    END {
      if (!found) {
        print "[plugins.\"" plugin "\".registry]"
        print "  config_path = \"" dir "\""
      }
    }
  '\'' "$config" > "$tmp"
  containerd --config "$tmp" config dump >/dev/null
  cat "$tmp" > "$config"
  restart=true
fi
hosts_dir=${hosts_dir%%:*}/$2
mkdir -p "$hosts_dir"
cat > "$hosts_dir/hosts.toml" <<EOF
server = "http://$2"

[host."http://$2"]
  capabilities = ["pull", "resolve"]
EOF
awk -v host="$1" '\''$2 != host'\'' /etc/hosts > /tmp/pause-resume-hosts
printf "%s %s\n" "$3" "$1" >> /tmp/pause-resume-hosts
cat /tmp/pause-resume-hosts > /etc/hosts
rm -f /tmp/pause-resume-hosts
if [ "$restart" = true ]; then
  systemctl restart containerd
fi
' sh "${registry_host}" "${registry_addr}" "${cluster_ip}"
  done
}

k8s_e2e_deploy_snapshot_registry() {
  local registry_host="docker-registry.${E2E_NAMESPACE}.svc.cluster.local"
  local registry_addr="${registry_host}:5000"
  kubectl get namespace "${E2E_NAMESPACE}" >/dev/null 2>&1 || kubectl create namespace "${E2E_NAMESPACE}"

  local secret_name
  for secret_name in registry-snapshot-push-secret registry-pull-secret; do
    kubectl delete secret "${secret_name}" -n "${E2E_NAMESPACE}" --ignore-not-found=true >/dev/null 2>&1 || true
    kubectl create secret docker-registry "${secret_name}" \
      --docker-server="${registry_addr}" \
      --docker-username=e2e-user \
      --docker-password=e2e-pass \
      -n "${E2E_NAMESPACE}"
  done

  kubectl patch serviceaccount default -n "${E2E_NAMESPACE}" \
    -p '{"imagePullSecrets":[{"name":"registry-pull-secret"}]}'

  cat <<EOF | kubectl apply -n "${E2E_NAMESPACE}" -f -
apiVersion: apps/v1
kind: Deployment
metadata:
  name: docker-registry
spec:
  replicas: 1
  selector:
    matchLabels:
      app: docker-registry
  template:
    metadata:
      labels:
        app: docker-registry
    spec:
      containers:
        - name: registry
          image: ${SNAPSHOT_REGISTRY_LOCAL_IMG:-opensandbox/e2e-registry:e2e-local}
          imagePullPolicy: IfNotPresent
          ports:
            - containerPort: 5000
          volumeMounts:
            - name: data
              mountPath: /var/lib/registry
      volumes:
        - name: data
          emptyDir: {}
---
apiVersion: v1
kind: Service
metadata:
  name: docker-registry
spec:
  type: ClusterIP
  selector:
    app: docker-registry
  ports:
    - port: 5000
      targetPort: 5000
EOF
  kubectl wait --for=condition=available --timeout=120s deployment/docker-registry -n "${E2E_NAMESPACE}"
  k8s_e2e_configure_kind_snapshot_registry "${E2E_NAMESPACE}" "${registry_host}" "${registry_addr}"
}

k8s_e2e_setup_kind_and_controller() {
  cd "${REPO_ROOT}/kubernetes"
  make setup-test-e2e KIND_CLUSTER="${KIND_CLUSTER}" KIND_K8S_VERSION="${KIND_K8S_VERSION}"
  kind export kubeconfig --name "${KIND_CLUSTER}" --kubeconfig "${KUBECONFIG_PATH}"

  make docker-build-controller CONTROLLER_IMG="${CONTROLLER_IMG}"
  kind load docker-image --name "${KIND_CLUSTER}" "${CONTROLLER_IMG}"
  if [ "${E2E_RUN_TASK_CLEANUP:-false}" = "true" ]; then
    TASK_EXECUTOR_IMG="${TASK_EXECUTOR_IMG:-opensandbox/task-executor:e2e-local}"
    make docker-build-task-executor TASK_EXECUTOR_IMG="${TASK_EXECUTOR_IMG}"
    kind load docker-image --name "${KIND_CLUSTER}" "${TASK_EXECUTOR_IMG}"
    export OPENSANDBOX_TEST_TASK_EXECUTOR_IMAGE="${TASK_EXECUTOR_IMG}"
  fi
  if [ "${E2E_K8S_SNAPSHOT_ENABLED:-false}" = "true" ]; then
    IMAGE_COMMITTER_IMG="${IMAGE_COMMITTER_IMG:-opensandbox/image-committer:e2e-local}"
    SNAPSHOT_REGISTRY="docker-registry.${E2E_NAMESPACE}.svc.cluster.local:5000"
    make docker-build-image-committer IMAGE_COMMITTER_IMG="${IMAGE_COMMITTER_IMG}"
    kind load docker-image --name "${KIND_CLUSTER}" "${IMAGE_COMMITTER_IMG}"
    printf 'FROM %s\nLABEL opensandbox.e2e="snapshot-registry"\n' "${SNAPSHOT_REGISTRY_IMAGE:-registry:2}" \
      | docker build -t "${SNAPSHOT_REGISTRY_LOCAL_IMG:-opensandbox/e2e-registry:e2e-local}" -
    kind load docker-image --name "${KIND_CLUSTER}" "${SNAPSHOT_REGISTRY_LOCAL_IMG:-opensandbox/e2e-registry:e2e-local}"
  fi
  make install
  if [ "${E2E_K8S_SNAPSHOT_ENABLED:-false}" = "true" ]; then
    make deploy \
      CONTROLLER_IMG="${CONTROLLER_IMG}" \
      SNAPSHOT_REGISTRY="${SNAPSHOT_REGISTRY}" \
      IMAGE_COMMITTER_IMG="${IMAGE_COMMITTER_IMG}"
    kubectl patch deployment opensandbox-controller-manager -n opensandbox-system \
      --type='json' \
      -p='[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--snapshot-exclude-containers=egress"}]'
  else
    make deploy CONTROLLER_IMG="${CONTROLLER_IMG}"
  fi
  kubectl rollout status deployment/opensandbox-controller-manager -n opensandbox-system --timeout=180s
  if [ "${E2E_K8S_SNAPSHOT_ENABLED:-false}" = "true" ]; then
    k8s_e2e_deploy_snapshot_registry
  fi
  cd "${REPO_ROOT}"
}

k8s_e2e_build_runtime_images() {
  docker build -f server/Dockerfile -t "${SERVER_IMG}" server
  docker build -f components/execd/Dockerfile -t "${EXECD_IMG}" "${REPO_ROOT}"
  docker build -f components/egress/Dockerfile -t "${EGRESS_IMG}" "${REPO_ROOT}"
  if [ "${E2E_SERVER_GATEWAY_ENABLED:-false}" = "true" ]; then
    docker build -f components/ingress/Dockerfile -t "${INGRESS_IMG}" "${REPO_ROOT}"
    printf 'FROM %s\nLABEL opensandbox.e2e="renew-redis"\n' "${RENEW_REDIS_IMAGE:-redis:7-alpine}" \
      | docker build -t "${RENEW_REDIS_LOCAL_IMG:-opensandbox/renew-redis:e2e-local}" -
  fi
  if [ "${E2E_STORE_BACKEND:-sqlite}" = "postgresql" ]; then
    printf 'FROM %s\nLABEL opensandbox.e2e="postgres"\n' "${POSTGRES_IMAGE:-postgres:16-alpine}" \
      | docker build -t "${POSTGRES_LOCAL_IMG:-opensandbox/e2e-postgres:e2e-local}" -
  fi
  docker pull "${SANDBOX_TEST_IMAGE}"
}

k8s_e2e_kind_load_runtime_images() {
  kind load docker-image --name "${KIND_CLUSTER}" "${SERVER_IMG}"
  kind load docker-image --name "${KIND_CLUSTER}" "${EXECD_IMG}"
  kind load docker-image --name "${KIND_CLUSTER}" "${EGRESS_IMG}"
  if [ "${E2E_SERVER_GATEWAY_ENABLED:-false}" = "true" ]; then
    kind load docker-image --name "${KIND_CLUSTER}" "${INGRESS_IMG}"
    kind load docker-image --name "${KIND_CLUSTER}" "${RENEW_REDIS_LOCAL_IMG:-opensandbox/renew-redis:e2e-local}"
  fi
  if [ "${E2E_STORE_BACKEND:-sqlite}" = "postgresql" ]; then
    kind load docker-image --name "${KIND_CLUSTER}" "${POSTGRES_LOCAL_IMG:-opensandbox/e2e-postgres:e2e-local}"
  fi
  # Load the multi-arch test image without kind load: it runs
  # "ctr images import --all-platforms", which fails with "content digest ...
  # not found" when only the pulled platform's blobs exist locally
  # (kubernetes-sigs/kind#4255). Import the docker-save tar directly instead.
  docker save "${SANDBOX_TEST_IMAGE}" | docker exec --privileged -i "${KIND_CLUSTER}-control-plane" ctr --namespace=k8s.io images import --digests --snapshotter=overlayfs -
}

k8s_e2e_apply_pvc_and_seed() {
  kubectl get namespace "${E2E_NAMESPACE}" >/dev/null 2>&1 || kubectl create namespace "${E2E_NAMESPACE}"

  cat <<EOF | kubectl apply -f -
apiVersion: v1
kind: PersistentVolume
metadata:
  name: ${PV_NAME}
spec:
  capacity:
    storage: 2Gi
  accessModes:
    - ReadWriteOnce
  persistentVolumeReclaimPolicy: Retain
  storageClassName: manual
  hostPath:
    # NOT under /tmp: the kind node mounts /tmp as a noexec tmpfs, so a
    # hostPath PV there is not executable (writes/reads work, exec fails with
    # EACCES regardless of Landlock). /var lives on the node's rootfs.
    path: /var/opensandbox-e2e/${PV_NAME}
    type: DirectoryOrCreate
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: ${PVC_NAME}
  namespace: ${E2E_NAMESPACE}
spec:
  accessModes:
    - ReadWriteOnce
  storageClassName: manual
  resources:
    requests:
      storage: 1Gi
  volumeName: ${PV_NAME}
EOF

  kubectl wait --for=jsonpath='{.status.phase}'=Bound --timeout=120s "pvc/${PVC_NAME}" -n "${E2E_NAMESPACE}"

  cat <<EOF | kubectl apply -f -
apiVersion: v1
kind: Pod
metadata:
  name: opensandbox-e2e-pvc-seed
  namespace: ${E2E_NAMESPACE}
spec:
  restartPolicy: Never
  containers:
    - name: seed
      image: alpine:3.20
      command:
        - /bin/sh
        - -c
        - |
          set -eux
          mkdir -p /data/datasets/train
          echo 'pvc-marker-data' > /data/marker.txt
          echo 'pvc-subpath-marker' > /data/datasets/train/marker.txt
      volumeMounts:
        - name: pvc
          mountPath: /data
  volumes:
    - name: pvc
      persistentVolumeClaim:
        claimName: ${PVC_NAME}
EOF

  kubectl wait --for=jsonpath='{.status.phase}'=Succeeded --timeout=120s pod/opensandbox-e2e-pvc-seed -n "${E2E_NAMESPACE}"
  kubectl delete pod/opensandbox-e2e-pvc-seed -n "${E2E_NAMESPACE}" --ignore-not-found=true
}

k8s_e2e_execd_auth_secret_name() {
  printf '%s' "${E2E_EXECD_AUTH_SECRET_NAME:-opensandbox-execd-signing-keys}"
}

k8s_e2e_execd_auth_enabled() {
  # Default on for gateway-mode K8s nightly E2E legs (ingress-header,
  # ingress-uri, k8s-pool-e2e). Legs that use the deprecated server proxy
  # (OPENSANDBOX_TEST_USE_SERVER_PROXY=true) stay off because execd_auth does
  # not support use_server_proxy.
  if [ -n "${E2E_EXECD_AUTH_ENABLED:-}" ]; then
    [ "${E2E_EXECD_AUTH_ENABLED}" = "true" ]
    return
  fi
  [ "${E2E_SERVER_GATEWAY_ENABLED:-false}" = "true" ] && [ "${OPENSANDBOX_TEST_USE_SERVER_PROXY:-false}" != "true" ]
}

k8s_e2e_ensure_execd_auth_secret() {
  local secret_name
  secret_name="$(k8s_e2e_execd_auth_secret_name)"
  if kubectl get secret "${secret_name}" -n "${SERVER_NAMESPACE}" >/dev/null 2>&1; then
    return 0
  fi
  local master_key
  master_key=$(openssl rand -base64 32 | tr -d '\n')
  kubectl create secret generic "${secret_name}" \
    --namespace "${SERVER_NAMESPACE}" \
    --from-literal=keys.json="{\"active\":\"v1\",\"keys\":{\"v1\":\"${master_key}\"}}"
}

k8s_e2e_write_server_helm_values() {
  local signing_key
  signing_key=$(openssl rand -base64 32 | tr -d '\n')
  local execd_auth_secret
  execd_auth_secret="$(k8s_e2e_execd_auth_secret_name)"

  {
    cat <<EOF
server:
  image:
    repository: ${SERVER_IMG_REPOSITORY}
    tag: "${SERVER_IMG_TAG}"
    pullPolicy: IfNotPresent
  replicaCount: 1
  service:
    type: NodePort
    nodePort: ${SERVER_NODE_PORT:-30080}
  resources:
    limits:
      cpu: "1"
      memory: 2Gi
    requests:
      cpu: "250m"
      memory: 512Mi
EOF
    if k8s_e2e_execd_auth_enabled; then
      cat <<EOF
  execdAuth:
    existingSecret: "${execd_auth_secret}"
EOF
    fi
    if [ "${E2E_SERVER_GATEWAY_ENABLED:-false}" = "true" ]; then
      cat <<EOF
  gateway:
    enabled: true
    host: "${INGRESS_GATEWAY_ADDRESS}"
    gatewayRouteMode: "${E2E_GATEWAY_ROUTE_MODE:-header}"
    secureAccess:
      activeKey: "a"
      keys:
        - key_id: "a"
          key: "${signing_key}"
EOF
    fi
    cat <<EOF
configToml: |
  [server]
  host = "0.0.0.0"
  port = 80
  api_key = "kubernetes-e2e"

  [log]
  level = "INFO"

  [runtime]
  type = "kubernetes"
  execd_image = "${EXECD_IMG}"
  execd_run_as_init = ${E2E_EXECD_RUN_AS_INIT:-true}

  [egress]
  image = "${EGRESS_IMG}"
  mode = "dns+nft"

  [kubernetes]
  namespace = "${E2E_NAMESPACE}"
  workload_provider = "batchsandbox"
  sandbox_create_timeout_seconds = 180
  sandbox_create_poll_interval_seconds = 1.0
  batchsandbox_template_file = "${E2E_BATCHSANDBOX_TEMPLATE_FILE:-/etc/opensandbox/e2e.batchsandbox-template.yaml}"
EOF
    if k8s_e2e_execd_auth_enabled; then
      cat <<EOF

  [execd]
  auth_signing_key_file = "/var/run/secrets/opensandbox/execd-signing/keys.json"
EOF
    fi
    cat <<EOF

  [storage]
  allowed_host_paths = []
EOF
    if [ "${E2E_STORE_BACKEND:-sqlite}" = "postgresql" ]; then
      cat <<EOF

  [store]
  type = "postgresql"

  [store.postgresql]
  dsn = "postgresql://opensandbox:opensandbox@opensandbox-postgres.${SERVER_NAMESPACE}.svc.cluster.local:5432/opensandbox"
  min_pool_size = 1
  max_pool_size = 5
  snapshot_recovery_interval_seconds = 2.0

  [store.lifecycle_history]
  enabled = true
EOF
    fi
    cat <<EOF

  [renew_intent]
  enabled = true
  min_interval_seconds = 2
EOF
    if [ "${E2E_SERVER_GATEWAY_ENABLED:-false}" = "true" ]; then
      cat <<EOF
  redis.enabled = true
  redis.dsn = "redis://opensandbox-renew-redis.${SERVER_NAMESPACE}.svc.cluster.local:6379/0"
  redis.queue_key = "opensandbox:renew:intent"
EOF
    fi
  } > "${SERVER_VALUES_FILE}"

  if [ "${E2E_SERVER_GATEWAY_ENABLED:-false}" = "true" ]; then
    GATEWAY_VALUES_FILE="${SERVER_VALUES_FILE%.yaml}-ingress-gateway.yaml"
    {
      cat <<EOF
gateway:
  dataplaneNamespace: "${E2E_NAMESPACE}"
  replicaCount: 1
  service:
    type: NodePort
    port: 80
    nodePort: ${GATEWAY_NODE_PORT:-30081}
  gatewayRouteMode: "${E2E_GATEWAY_ROUTE_MODE:-header}"
  image:
    repository: ${INGRESS_IMG_REPOSITORY}
    tag: "${INGRESS_IMG_TAG}"
  resources:
    limits:
      cpu: "1"
      memory: 1Gi
    requests:
      cpu: "250m"
      memory: 512Mi
  secureAccess:
    keys:
      - key_id: "a"
        key: "${signing_key}"
  renewIntent:
    enabled: true
    minIntervalSeconds: 2
    queueKey: "opensandbox:renew:intent"
    redisDsn: "redis://opensandbox-renew-redis.${SERVER_NAMESPACE}.svc.cluster.local:6379/0"
EOF
    } > "${GATEWAY_VALUES_FILE}"
  fi
}

k8s_e2e_validate_rendered_config_toml() {
  python3 - <<'PY' "${REPO_ROOT}" "${SERVER_VALUES_FILE}"
import subprocess
import sys

try:
    import tomllib
except ModuleNotFoundError:
    import tomli as tomllib

repo_root, values_file = sys.argv[1], sys.argv[2]
chart_path = f"{repo_root}/manifests/charts/server"

rendered = subprocess.run(
    ["helm", "template", "opensandbox-server", chart_path, "-f", values_file],
    check=True,
    capture_output=True,
    text=True,
).stdout

config_lines = []
capturing = False
for line in rendered.splitlines():
    if line == "  config.toml: |":
        capturing = True
        continue
    if capturing:
        if line.startswith("---"):
            break
        if line.startswith("    "):
            config_lines.append(line[4:])
            continue
        if line.strip() == "":
            config_lines.append("")
            continue
        break

if not config_lines:
    raise RuntimeError("Failed to extract config.toml from rendered Helm manifest")

tomllib.loads("\n".join(config_lines) + "\n")
PY
}

k8s_e2e_deploy_renew_redis() {
  cat <<EOF | kubectl apply -n "${SERVER_NAMESPACE}" -f -
apiVersion: apps/v1
kind: Deployment
metadata:
  name: opensandbox-renew-redis
spec:
  replicas: 1
  selector:
    matchLabels:
      app: opensandbox-renew-redis
  template:
    metadata:
      labels:
        app: opensandbox-renew-redis
    spec:
      containers:
        - name: redis
          image: ${RENEW_REDIS_LOCAL_IMG:-opensandbox/renew-redis:e2e-local}
          imagePullPolicy: IfNotPresent
          ports:
            - containerPort: 6379
          resources:
            requests:
              cpu: 50m
              memory: 64Mi
            limits:
              cpu: 250m
              memory: 128Mi
---
apiVersion: v1
kind: Service
metadata:
  name: opensandbox-renew-redis
spec:
  selector:
    app: opensandbox-renew-redis
  ports:
    - port: 6379
      targetPort: 6379
EOF
  kubectl wait --for=condition=available --timeout=120s deployment/opensandbox-renew-redis -n "${SERVER_NAMESPACE}"
}

k8s_e2e_deploy_postgres() {
  cat <<EOF | kubectl apply -n "${SERVER_NAMESPACE}" -f -
apiVersion: apps/v1
kind: Deployment
metadata:
  name: opensandbox-postgres
spec:
  replicas: 1
  selector:
    matchLabels:
      app: opensandbox-postgres
  template:
    metadata:
      labels:
        app: opensandbox-postgres
    spec:
      containers:
        - name: postgres
          image: ${POSTGRES_LOCAL_IMG:-opensandbox/e2e-postgres:e2e-local}
          imagePullPolicy: IfNotPresent
          env:
            - name: POSTGRES_USER
              value: opensandbox
            - name: POSTGRES_PASSWORD
              value: opensandbox
            - name: POSTGRES_DB
              value: opensandbox
          ports:
            - containerPort: 5432
          readinessProbe:
            exec:
              command: ["pg_isready", "-U", "opensandbox", "-d", "opensandbox"]
            initialDelaySeconds: 2
            periodSeconds: 2
          resources:
            requests:
              cpu: 100m
              memory: 128Mi
            limits:
              cpu: 500m
              memory: 512Mi
---
apiVersion: v1
kind: Service
metadata:
  name: opensandbox-postgres
spec:
  selector:
    app: opensandbox-postgres
  ports:
    - port: 5432
      targetPort: 5432
EOF
  kubectl wait --for=condition=available --timeout=120s deployment/opensandbox-postgres -n "${SERVER_NAMESPACE}"
}

k8s_e2e_helm_install_server() {
  kubectl get namespace "${SERVER_NAMESPACE}" >/dev/null 2>&1 || kubectl create namespace "${SERVER_NAMESPACE}"
  if [ "${E2E_STORE_BACKEND:-sqlite}" = "postgresql" ]; then
    k8s_e2e_deploy_postgres
  fi
  if [ "${E2E_SERVER_GATEWAY_ENABLED:-false}" = "true" ]; then
    k8s_e2e_deploy_renew_redis
  fi
  if k8s_e2e_execd_auth_enabled; then
    k8s_e2e_ensure_execd_auth_secret
  fi
  k8s_e2e_validate_rendered_config_toml

  helm upgrade --install "${SERVER_RELEASE}" "${REPO_ROOT}/manifests/charts/server" \
    --namespace "${SERVER_NAMESPACE}" \
    --create-namespace \
    -f "${SERVER_VALUES_FILE}"
  if [ "${E2E_SERVER_GATEWAY_ENABLED:-false}" = "true" ]; then
    helm upgrade --install opensandbox-ingress-gateway "${REPO_ROOT}/manifests/charts/ingress-gateway" \
      --namespace "${SERVER_NAMESPACE}" \
      --create-namespace \
      -f "${GATEWAY_VALUES_FILE}"
  fi
  if ! kubectl wait --for=condition=available --timeout=180s deployment/opensandbox-server -n "${SERVER_NAMESPACE}"; then
    kubectl get pods -n "${SERVER_NAMESPACE}" -o wide || true
    kubectl describe deployment/opensandbox-server -n "${SERVER_NAMESPACE}" || true
    kubectl describe pods -n "${SERVER_NAMESPACE}" -l app.kubernetes.io/name=opensandbox-server || true
    kubectl logs -n "${SERVER_NAMESPACE}" deployment/opensandbox-server --all-containers=true || true
    exit 1
  fi
  if [ "${E2E_SERVER_GATEWAY_ENABLED:-false}" = "true" ]; then
    kubectl wait --for=condition=available --timeout=180s deployment/opensandbox-ingress-gateway -n "${SERVER_NAMESPACE}"
  fi
}

k8s_e2e_wait_http_ok() {
  local url="$1"
  local i
  for i in $(seq 1 30); do
    if curl -fsS "${url}" >/dev/null; then
      return 0
    fi
    sleep 2
  done
  curl -fsS "${url}" >/dev/null
}

# Exports for tests/python (see tests/base_e2e_test.get_e2e_sandbox_resource).
k8s_e2e_export_sandbox_resource_env() {
  export OPENSANDBOX_E2E_SANDBOX_CPU="${OPENSANDBOX_E2E_SANDBOX_CPU:-250m}"
  export OPENSANDBOX_E2E_SANDBOX_MEMORY="${OPENSANDBOX_E2E_SANDBOX_MEMORY:-512Mi}"
  export OPENSANDBOX_E2E_STORE_BACKEND="${E2E_STORE_BACKEND:-sqlite}"
}

k8s_e2e_generate_sdk_and_run_kubernetes_mini() {
  cd "${REPO_ROOT}/sdks/sandbox/python"
  make generate-api
  cd "${REPO_ROOT}/tests/python"
  uv sync --all-extras --refresh
  # Safety net for transient flakes (gateway chunked-read resets, teardown
  # races through port-forward). Set PYTEST_RERUNS=0 to disable.
  local reruns="${PYTEST_RERUNS:-2}"
  if [ "${reruns}" -gt 0 ]; then
    export PYTEST_ADDOPTS="${PYTEST_ADDOPTS:-} --reruns ${reruns} --reruns-delay 5"
  fi
  if [ "${E2E_TEST_SUITE:-mini}" = "pool" ]; then
    uv run pytest tests/test_sandbox_pool_e2e_sync.py tests/test_server_pool_e2e_sync.py
  else
    make test-kubernetes-mini
  fi
}
