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

# Entrypoint for the OpenSandbox Ubuntu 24.04 development container.
# Initializes cgroup v2 nesting / shared mount propagation as needed, starts
# dockerd cleanly in the background, waits until the Docker daemon is ready,
# and then runs the requested command (or interactive shell).

set -euo pipefail

DOCKERD_LOG="${DOCKERD_LOG:-/var/log/dockerd.log}"
DOCKERD_WAIT_TIMEOUT="${DOCKERD_WAIT_TIMEOUT:-60}"
SKIP_DOCKERD="${SKIP_DOCKERD:-0}"
FORCE_DOCKERD="${FORCE_DOCKERD:-0}"
DOCKER_STORAGE_DRIVER="${DOCKER_STORAGE_DRIVER:-}"
DOCKER_MIRRORS="${DOCKER_MIRRORS:-}"
DOCKER_INSECURE_REGISTRIES="${DOCKER_INSECURE_REGISTRIES:-}"
DOCKERD_ARGS="${DOCKERD_ARGS:-}"
KIND_AUTO_CREATE="${KIND_AUTO_CREATE:-0}"
KIND_CLUSTER_NAME="${KIND_CLUSTER_NAME:-opensandbox-dev}"
KIND_NODE_IMAGE="${KIND_NODE_IMAGE:-}"
KIND_CONFIG="${KIND_CONFIG:-}"

DOCKERD_PID=""

log() {
    printf '[dev-entrypoint] %s\n' "$*" >&2
}

warn() {
    printf '[dev-entrypoint] WARN: %s\n' "$*" >&2
}

# Prepare cgroup v2 nesting (mirrors moby/moby hack/dind). Without moving the
# container's init processes out of the root cgroup, dockerd/containerd/kind
# fail with EBUSY when writing cgroup.subtree_control.
setup_cgroup_v2_nesting() {
    # In VMs / microVMs without systemd, /sys/fs/cgroup may not be mounted yet.
    if [ ! -f /sys/fs/cgroup/cgroup.controllers ] && ! mountpoint -q /sys/fs/cgroup 2>/dev/null; then
        mkdir -p /sys/fs/cgroup
        if mount -t cgroup2 none /sys/fs/cgroup 2>/dev/null; then
            log "Mounted cgroup2 filesystem at /sys/fs/cgroup"
        else
            warn "Failed to mount cgroup2 at /sys/fs/cgroup"
        fi
    fi

    if [ ! -f /sys/fs/cgroup/cgroup.controllers ]; then
        return 0
    fi
    if [ ! -w /sys/fs/cgroup/cgroup.subtree_control ]; then
        return 0
    fi

    mkdir -p /sys/fs/cgroup/init
    # Move current processes in the root cgroup into /init
    xargs -rn1 < /sys/fs/cgroup/cgroup.procs > /sys/fs/cgroup/init/cgroup.procs 2>/dev/null || true

    # Enable all available controllers on the root cgroup
    local controllers
    controllers="$(sed -e 's/ / +/g' -e 's/^/+/' < /sys/fs/cgroup/cgroup.controllers)"
    if [ -n "${controllers}" ]; then
        echo "${controllers}" > /sys/fs/cgroup/cgroup.subtree_control 2>/dev/null || true
    fi
}

# kind and fast-sandbox XFS/overlay mounts require shared root mount propagation
# and (optionally) bpffs for execd-ebpf / CNI.
setup_mounts() {
    mount --make-rshared / 2>/dev/null || true
    if [ -d /sys/fs/bpf ] && ! mountpoint -q /sys/fs/bpf 2>/dev/null; then
        mount -t bpf bpffs /sys/fs/bpf 2>/dev/null || true
    fi
}

# Raise inotify limits and enable IP forwarding (best-effort) so multi-node kind
# clusters inside DinD don't hit "too many open files" or networking failures.
setup_kind_sysctls() {
    local cur
    cur="$(sysctl -n fs.inotify.max_user_watches 2>/dev/null || echo 0)"
    if [ "${cur}" -lt 524288 ]; then
        sysctl -w fs.inotify.max_user_watches=524288 >/dev/null 2>&1 || true
    fi
    cur="$(sysctl -n fs.inotify.max_user_instances 2>/dev/null || echo 0)"
    if [ "${cur}" -lt 1024 ]; then
        sysctl -w fs.inotify.max_user_instances=1024 >/dev/null 2>&1 || true
    fi
    sysctl -w net.ipv4.ip_forward=1 >/dev/null 2>&1 || true
}

ensure_kind_cluster() {
    if [ "${KIND_AUTO_CREATE}" != "1" ]; then
        return 0
    fi
    if ! command -v kind >/dev/null 2>&1; then
        warn "KIND_AUTO_CREATE=1 but kind CLI not found"
        return 0
    fi
    if ! docker info >/dev/null 2>&1; then
        warn "KIND_AUTO_CREATE=1 but Docker daemon is not reachable; skipping kind cluster creation"
        return 0
    fi
    if kind get clusters 2>/dev/null | grep -Fxq "${KIND_CLUSTER_NAME}"; then
        log "kind cluster '${KIND_CLUSTER_NAME}' already exists; exporting kubeconfig"
        kind export kubeconfig --name "${KIND_CLUSTER_NAME}" >/dev/null 2>&1 || true
        return 0
    fi

    local -a kind_args=(create cluster --name "${KIND_CLUSTER_NAME}")
    [ -n "${KIND_NODE_IMAGE}" ] && kind_args+=(--image "${KIND_NODE_IMAGE}")
    [ -n "${KIND_CONFIG}" ] && kind_args+=(--config "${KIND_CONFIG}")

    log "Creating kind cluster '${KIND_CLUSTER_NAME}'..."
    kind "${kind_args[@]}"
}

# Build extra dockerd CLI flags from environment overrides.
collect_dockerd_flags() {
    local -n out_flags=$1
    out_flags=()

    if [ -n "${DOCKER_STORAGE_DRIVER}" ]; then
        out_flags+=("--storage-driver=${DOCKER_STORAGE_DRIVER}")
    fi

    if [ -n "${DOCKER_MIRRORS}" ]; then
        local IFS=','
        local mirror
        for mirror in ${DOCKER_MIRRORS}; do
            mirror="${mirror//[[:space:]]/}"
            [ -n "${mirror}" ] && out_flags+=("--registry-mirror=${mirror}")
        done
    fi

    if [ -n "${DOCKER_INSECURE_REGISTRIES}" ]; then
        local IFS=','
        local reg
        for reg in ${DOCKER_INSECURE_REGISTRIES}; do
            reg="${reg//[[:space:]]/}"
            [ -n "${reg}" ] && out_flags+=("--insecure-registry=${reg}")
        done
    fi

    if [ -n "${DOCKERD_ARGS}" ]; then
        # Intentionally split user-provided extra flags on whitespace
        # shellcheck disable=SC2206
        local extra=(${DOCKERD_ARGS})
        out_flags+=("${extra[@]}")
    fi
}

# Detect whether iptables-nft works in this kernel; fall back to iptables-legacy
# on hosts where nf_tables is unavailable in the container netns.
ensure_iptables_backend() {
    if iptables -L -n >/dev/null 2>&1; then
        return 0
    fi
    if command -v iptables-legacy >/dev/null 2>&1 && iptables-legacy -L -n >/dev/null 2>&1; then
        warn "iptables-nft unavailable; switching alternatives to iptables-legacy"
        update-alternatives --set iptables /usr/sbin/iptables-legacy >/dev/null 2>&1 || true
        update-alternatives --set ip6tables /usr/sbin/ip6tables-legacy >/dev/null 2>&1 || true
    fi
}

start_dockerd_once() {
    local -a flags=("$@")

    # Remove stale PID/socket files left by ungraceful container stops
    rm -f /var/run/docker.pid /run/docker/containerd/containerd.pid

    mkdir -p "$(dirname "${DOCKERD_LOG}")"
    dockerd "${flags[@]}" >>"${DOCKERD_LOG}" 2>&1 &
    DOCKERD_PID=$!

    local elapsed=0
    while [ "${elapsed}" -lt "${DOCKERD_WAIT_TIMEOUT}" ]; do
        if docker info >/dev/null 2>&1; then
            return 0
        fi
        if ! kill -0 "${DOCKERD_PID}" 2>/dev/null; then
            return 1
        fi
        sleep 1
        elapsed=$((elapsed + 1))
    done

    return 2
}

start_dockerd() {
    if [ "${SKIP_DOCKERD}" = "1" ]; then
        log "SKIP_DOCKERD=1; skipping dockerd startup"
        return 0
    fi

    # If the host's Docker socket is already mounted and healthy, reuse it
    # unless FORCE_DOCKERD=1 is explicitly requested.
    if [ "${FORCE_DOCKERD}" != "1" ] && [ -S /var/run/docker.sock ] && docker info >/dev/null 2>&1; then
        log "Detected an already-running Docker daemon at /var/run/docker.sock; reusing it"
        return 0
    fi

    if [ "$(id -u)" -ne 0 ]; then
        warn "Not running as root; cannot start dockerd automatically"
        return 0
    fi

    setup_cgroup_v2_nesting
    setup_mounts
    setup_kind_sysctls
    ensure_iptables_backend

    local -a flags=()
    collect_dockerd_flags flags

    log "Starting dockerd (log: ${DOCKERD_LOG})..."
    local rc=0
    start_dockerd_once "${flags[@]}" || rc=$?

    # Common DinD pitfall: /var/lib/docker on overlayfs without a volume causes
    # overlay2 to fail at startup. Fall back to vfs if no driver was pinned.
    if [ "${rc}" -ne 0 ] && [ -z "${DOCKER_STORAGE_DRIVER}" ]; then
        if grep -qiE 'overlay2|backing file system is unsupported|driver not supported' "${DOCKERD_LOG}" 2>/dev/null; then
            warn "dockerd failed with default storage driver (likely overlayfs on /var/lib/docker); retrying with --storage-driver=vfs"
            warn "Tip: mount a volume at /var/lib/docker (-v opensandbox-dev-docker:/var/lib/docker) for overlay2 performance"
            rc=0
            start_dockerd_once "${flags[@]}" "--storage-driver=vfs" || rc=$?
        fi
    fi

    if [ "${rc}" -ne 0 ]; then
        log "ERROR: dockerd failed to become ready (rc=${rc}). Last 50 lines of ${DOCKERD_LOG}:"
        tail -n 50 "${DOCKERD_LOG}" >&2 || true
        if [ "${rc}" -eq 1 ]; then
            log "Hint: Docker-in-Docker requires running the container with --privileged"
        fi
        exit 1
    fi

    log "dockerd is ready (pid=${DOCKERD_PID})"
}

stop_dockerd() {
    if [ -n "${DOCKERD_PID}" ] && kill -0 "${DOCKERD_PID}" 2>/dev/null; then
        log "Stopping dockerd (pid=${DOCKERD_PID})..."
        kill -TERM "${DOCKERD_PID}" 2>/dev/null || true
        wait "${DOCKERD_PID}" 2>/dev/null || true
    fi
}

start_dockerd
ensure_kind_cluster

if [ "$#" -eq 0 ]; then
    set -- /bin/bash
fi

# For interactive TTY sessions, exec directly so job control, SIGWINCH, and
# Ctrl-C behave natively while dockerd keeps running in the background.
if [ -t 0 ]; then
    exec "$@"
fi

# For non-interactive / detached containers (e.g. `docker run -d ... sleep infinity`),
# forward termination signals to the child command and stop dockerd cleanly.
CHILD_PID=""
handle_signal() {
    local sig="$1"
    if [ -n "${CHILD_PID}" ] && kill -0 "${CHILD_PID}" 2>/dev/null; then
        kill "-${sig}" "${CHILD_PID}" 2>/dev/null || true
        wait "${CHILD_PID}" 2>/dev/null || true
    fi
    stop_dockerd
    exit 0
}

trap 'handle_signal TERM' TERM
trap 'handle_signal INT' INT

"$@" &
CHILD_PID=$!
set +e
wait "${CHILD_PID}"
EXIT_CODE=$?
set -e

stop_dockerd
exit "${EXIT_CODE}"
