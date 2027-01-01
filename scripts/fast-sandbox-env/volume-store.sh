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

# OSEP-0037 shared-filesystem virtio-blk volumeStore backend lifecycle,
# per-node HostToContainer mount management, in-place driver hot-switching
# (all = posix -> nfs4 -> juicefs on one Kind cluster), and negative admission
# suites. Sourced by scripts/fast-sandbox-env/integration-env.sh.

# --- config defaults & validation ---------------------------------------------

VOLUME_STORE="${VOLUME_STORE:-0}"
VOLUME_STORE_DRIVER="${VOLUME_STORE_DRIVER:-auto}"
# Active runtime driver during in-place `VOLUME_STORE_DRIVER=all` hot-switching.
VOLUME_STORE_ACTIVE_DRIVER="${VOLUME_STORE_ACTIVE_DRIVER:-}"
# Preserve whether the caller explicitly pinned VOLUME_STORE_MOUNT_PATH so
# all hostPath drivers default to a child mountpoint under a dedicated parent
# (/var/lib/fast-sandbox-volumes/store) outside /var/lib/fast-sandbox StateRoot,
# allowing HostToContainer propagation of host remounts into running Pods.
VOLUME_STORE_MOUNT_PATH_EXPLICIT="${VOLUME_STORE_MOUNT_PATH:-}"
VOLUME_STORE_MOUNT_PATH="${VOLUME_STORE_MOUNT_PATH:-/var/lib/fast-sandbox-volumes/store}"
VOLUME_STORE_HOST_PATH="${VOLUME_STORE_HOST_PATH:-/var/lib/fast-sandbox-volumes}"
VOLUME_STORE_PER_NODE_MOUNT="${VOLUME_STORE_PER_NODE_MOUNT:-auto}"
VOLUME_STORE_PER_NODE_CONTAINER_ROOT="${VOLUME_STORE_PER_NODE_CONTAINER_ROOT:-/var/lib/fast-sandbox-volumes}"
VOLUME_STORE_EXISTING_CLAIM="${VOLUME_STORE_EXISTING_CLAIM:-}"
VOLUME_STORE_SEED_SIZES="${VOLUME_STORE_SEED_SIZES:-1Gi,10Gi}"
VOLUME_STORE_LOOP_FILE="${VOLUME_STORE_LOOP_FILE:-$WORK/volume-store.img}"
# Sparse loopback backing image (48G gives enough headroom for full-suite
# physical clones on NFSv4.0/4.1, which lack wire SEEK_DATA).
VOLUME_STORE_LOOP_SIZE="${VOLUME_STORE_LOOP_SIZE:-48G}"

# Self-hosted Tier 2 NFSv4 profile (nfs-kernel-server / nfs-utils on host).
# control-plane mounts over 127.0.0.1 in the host netns, while worker mounts
# inside a dedicated netns + veth pair with its own /sys/fs/nfs/net/nfs_client/
# identifier so nfsd registers two distinct NFSv4 client IDs (required for true
# NFSv4.1+ CB_RECALL delegation semantics; `-o nosharecache` alone in one netns
# splits superblocks but still shares one nfs_client/clientid).
# Note: single-host NFSv4 validates mount admission, SEEK_DATA sparse seed
# cloning, F_OFD_SETLK fencing, COMMIT durability, and cross-client delegation
# recalls, but cannot replace a two-host check for real NFSv4.0 hard-panic
# lease grace periods (45-90s) or cross-network disconnects.
VOLUME_STORE_NFS_EXPORT_PATH="${VOLUME_STORE_NFS_EXPORT_PATH:-/var/lib/fast-sandbox-nfs-export}"
VOLUME_STORE_NFS_VERS="${VOLUME_STORE_NFS_VERS:-4.0}"
VOLUME_STORE_NFS_VERSIONS="${VOLUME_STORE_NFS_VERSIONS:-4.0,4.1}"
VOLUME_STORE_NFS_TRY_42="${VOLUME_STORE_NFS_TRY_42:-1}"
VOLUME_STORE_NFS_EXPORTS_FILE="${VOLUME_STORE_NFS_EXPORTS_FILE:-/etc/exports.d/fast-sandbox-env.exports}"
VOLUME_STORE_NFS_FSID="${VOLUME_STORE_NFS_FSID:-3701}"
VOLUME_STORE_NFS_STATE_FILE="$WORK/nfs4-state"
VOLUME_STORE_NFS_WORKER_NETNS="${VOLUME_STORE_NFS_WORKER_NETNS:-fsb-nfs4-worker}"
VOLUME_STORE_NFS_WORKER_HOST_VETH="${VOLUME_STORE_NFS_WORKER_HOST_VETH:-fsb-nfs4-h}"
VOLUME_STORE_NFS_WORKER_PEER_VETH="${VOLUME_STORE_NFS_WORKER_PEER_VETH:-fsb-nfs4-w}"
VOLUME_STORE_NFS_WORKER_HOST_IP="${VOLUME_STORE_NFS_WORKER_HOST_IP:-198.18.37.1}"
VOLUME_STORE_NFS_WORKER_CLIENT_IP="${VOLUME_STORE_NFS_WORKER_CLIENT_IP:-198.18.37.2}"
VOLUME_STORE_NFS_WORKER_PREFIX_LEN="${VOLUME_STORE_NFS_WORKER_PREFIX_LEN:-30}"
VOLUME_STORE_NFS_WORKER_CLIENT_ID="${VOLUME_STORE_NFS_WORKER_CLIENT_ID:-fast-sandbox-env-worker}"

# Self-hosted Tier 3 JuiceFS CE profile (ephemeral Redis + existing RustFS S3
# bucket, two independent host FUSE mount processes with distinct --cache-dir
# directories propagated into Kind nodes via HostToContainer).
VOLUME_STORE_JFS_VERSION="${VOLUME_STORE_JFS_VERSION:-1.3.0}"
VOLUME_STORE_JFS_BIN="${VOLUME_STORE_JFS_BIN:-}"
VOLUME_STORE_JFS_REDIS_PORT="${VOLUME_STORE_JFS_REDIS_PORT:-16379}"
VOLUME_STORE_JFS_REDIS_CONTAINER="${VOLUME_STORE_JFS_REDIS_CONTAINER:-fast-sandbox-jfs-redis}"
VOLUME_STORE_JFS_BUCKET="${VOLUME_STORE_JFS_BUCKET:-opensandbox-jfs-volumes}"
VOLUME_STORE_JFS_VOL_NAME="${VOLUME_STORE_JFS_VOL_NAME:-fsb-volumes}"
VOLUME_STORE_JFS_BLOCK_SIZE_KIB="${VOLUME_STORE_JFS_BLOCK_SIZE_KIB:-4096}"
VOLUME_STORE_JFS_BUFFER_SIZE_MIB="${VOLUME_STORE_JFS_BUFFER_SIZE_MIB:-512}"
VOLUME_STORE_JFS_CACHE_SIZE_MIB="${VOLUME_STORE_JFS_CACHE_SIZE_MIB:-4096}"
VOLUME_STORE_JFS_CACHE_ROOT="${VOLUME_STORE_JFS_CACHE_ROOT:-$WORK/juicefs-cache}"
VOLUME_STORE_JFS_META_URL="redis://127.0.0.1:${VOLUME_STORE_JFS_REDIS_PORT}/1"

# Server-side [kubernetes].template_pci_enabled toggle (defaults to true when
# VOLUME_STORE=1, false otherwise).
TEMPLATE_PCI_ENABLED="${TEMPLATE_PCI_ENABLED:-}"

case "$VOLUME_STORE_DRIVER" in
	auto|posix|nfs4|juicefs|cephfs|all) ;;
	*)
		printf '[fast-sandbox-env] ERROR: VOLUME_STORE_DRIVER must be one of auto, posix, nfs4, juicefs, cephfs, all (got: %s)\n' "$VOLUME_STORE_DRIVER" >&2
		exit 1 ;;
esac
case "$VOLUME_STORE_PER_NODE_MOUNT" in
	auto|0|1) ;;
	*)
		printf '[fast-sandbox-env] ERROR: VOLUME_STORE_PER_NODE_MOUNT must be auto, 0, or 1 (got: %s)\n' "$VOLUME_STORE_PER_NODE_MOUNT" >&2
		exit 1 ;;
esac
case "$VOLUME_STORE_NFS_VERS" in
	4.0|4.1|4.2) ;;
	*)
		printf '[fast-sandbox-env] ERROR: VOLUME_STORE_NFS_VERS must be 4.0, 4.1, or 4.2 (got: %s)\n' "$VOLUME_STORE_NFS_VERS" >&2
		exit 1 ;;
esac
if [[ -n "$VOLUME_STORE_EXISTING_CLAIM" && ( "$VOLUME_STORE_DRIVER" == "juicefs" || "$VOLUME_STORE_DRIVER" == "all" ) ]]; then
	printf '[fast-sandbox-env] ERROR: VOLUME_STORE_EXISTING_CLAIM cannot be used with VOLUME_STORE_DRIVER=%s\n' "$VOLUME_STORE_DRIVER" >&2
	exit 1
fi

# --- effective settings & option generators -----------------------------------

effective_volume_store_delivery_mode() {
	if [[ -n "$VOLUME_STORE_EXISTING_CLAIM" ]]; then
		printf 'csi-pvc'
	else
		printf 'hostpath'
	fi
}

volume_store_is_all_matrix() {
	[[ "$VOLUME_STORE" == "1" && "$VOLUME_STORE_DRIVER" == "all" && -z "$VOLUME_STORE_EXISTING_CLAIM" ]]
}

# Concrete driver passed to Helm (runtime.volumeStore.driver) and SandboxPool
# (FAST_SANDBOX_VOLUME_DRIVER). Resolves `all` to the active hot-switched
# backend (persisted in $WORK/volume-store across separate CLI invocations so
# post-volumes stages like verify-egress-mode match the live mount).
effective_volume_store_runtime_driver() {
	if [[ -n "$VOLUME_STORE_ACTIVE_DRIVER" ]]; then
		printf '%s' "$VOLUME_STORE_ACTIVE_DRIVER"
		return 0
	fi
	if [[ "$VOLUME_STORE_DRIVER" == "all" ]]; then
		if [[ -f "$WORK/volume-store" ]]; then
			local persisted
			persisted="$(sed -n 's/^activeDriver=//p' "$WORK/volume-store" | head -n 1)"
			if [[ -n "$persisted" ]]; then
				printf '%s' "$persisted"
				return 0
			fi
		fi
		printf 'posix'
		return 0
	fi
	printf '%s' "$VOLUME_STORE_DRIVER"
}

volume_store_has_external_nfs4_mount() {
	command -v findmnt >/dev/null 2>&1 || return 1
	local fstype
	fstype="$(findmnt -no FSTYPE --mountpoint "$VOLUME_STORE_HOST_PATH" 2>/dev/null || true)"
	[[ "$fstype" == "nfs4" ]]
}

volume_store_nfs4_is_self_hosted() {
	[[ "$VOLUME_STORE" == "1" ]] || return 1
	[[ "$VOLUME_STORE_DRIVER" == "nfs4" ]] || return 1
	[[ -z "$VOLUME_STORE_EXISTING_CLAIM" ]] || return 1
	! volume_store_has_external_nfs4_mount
}

volume_store_has_external_juicefs_mount() {
	command -v findmnt >/dev/null 2>&1 || return 1
	local fstype
	fstype="$(findmnt -no FSTYPE --mountpoint "$VOLUME_STORE_HOST_PATH" 2>/dev/null | tail -n 1 || true)"
	[[ "$fstype" == fuse.juicefs* ]]
}

volume_store_juicefs_is_self_hosted() {
	[[ "$VOLUME_STORE" == "1" ]] || return 1
	[[ "$VOLUME_STORE_DRIVER" == "juicefs" ]] || return 1
	[[ -z "$VOLUME_STORE_EXISTING_CLAIM" ]] || return 1
	! volume_store_has_external_juicefs_mount
}

# Per-node host mounts bind $VOLUME_STORE_HOST_PATH/<role> -> parent containerPath
# with Kind propagation=HostToContainer so each Kind node sees an independent
# mount (e.g. netns-isolated NFSv4 clients, dual JuiceFS FUSE clients, or `all`
# in-place driver hot-switching) and host-side remounts propagate live.
volume_store_uses_per_node_mounts() {
	[[ "$VOLUME_STORE" == "1" && -z "$VOLUME_STORE_EXISTING_CLAIM" ]] || return 1
	case "$VOLUME_STORE_PER_NODE_MOUNT" in
		1) return 0 ;;
		0) return 1 ;;
		auto) volume_store_is_all_matrix || volume_store_nfs4_is_self_hosted || volume_store_juicefs_is_self_hosted ;;
	esac
}

effective_volume_store_mount_path() {
	if [[ -n "$VOLUME_STORE_MOUNT_PATH_EXPLICIT" ]]; then
		printf '%s' "$VOLUME_STORE_MOUNT_PATH_EXPLICIT"
	elif volume_store_uses_per_node_mounts; then
		printf '%s/store' "${VOLUME_STORE_PER_NODE_CONTAINER_ROOT%/}"
	else
		printf '%s' "$VOLUME_STORE_MOUNT_PATH"
	fi
}

effective_volume_store_kind_container_root() {
	local mp parent
	mp="$(effective_volume_store_mount_path)"
	parent="$(dirname "$mp")"
	if [[ "$parent" == "/" || "$parent" == "/var/lib/fast-sandbox" ]]; then
		die "per-node volumeStore mountPath '$mp' cannot live directly under '$parent' (collides with root or StateRoot)"
	fi
	printf '%s' "$parent"
}

effective_volume_store_mount_leaf() {
	basename "$(effective_volume_store_mount_path)"
}

volume_store_nfs4_exports_line() {
	local opts="rw,sync,no_root_squash,no_subtree_check,fsid=${VOLUME_STORE_NFS_FSID}"
	printf '%s 127.0.0.1(%s) %s(%s)\n' \
		"$VOLUME_STORE_NFS_EXPORT_PATH" "$opts" \
		"$VOLUME_STORE_NFS_WORKER_CLIENT_IP" "$opts"
}

volume_store_nfs4_server_addr() { # <role>
	if [[ "$1" == "worker" ]]; then
		printf '%s' "$VOLUME_STORE_NFS_WORKER_HOST_IP"
	else
		printf '127.0.0.1'
	fi
}

volume_store_nfs4_worker_netns_path() {
	printf '/var/run/netns/%s' "$VOLUME_STORE_NFS_WORKER_NETNS"
}

volume_store_nfs4_mount_opts() { # <vers> [extra_opts]
	local vers="$1" extra="${2:-}" opts=""
	opts="vers=${vers}"
	if [[ "$vers" == "3" ]]; then
		opts+=",nolock"
	fi
	opts+=",hard,timeo=600,retrans=2"
	if [[ -n "$extra" ]]; then
		opts+=",${extra}"
	fi
	printf '%s' "$opts"
}

volume_store_juicefs_mount_args() { # <cache_dir> [open_cache=0] [writeback=0] [log_file]
	local cache_dir="$1" open_cache="${2:-0}" writeback="${3:-0}" log_file="${4:-}"
	printf '%s\n' \
		"--cache-dir=${cache_dir}" \
		"--cache-size=${VOLUME_STORE_JFS_CACHE_SIZE_MIB}" \
		"--free-space-ratio=0.15" \
		"--buffer-size=${VOLUME_STORE_JFS_BUFFER_SIZE_MIB}" \
		"--max-uploads=32" \
		"--prefetch=1" \
		"--open-cache=${open_cache}" \
		"--attr-cache=1" \
		"--entry-cache=1" \
		"--heartbeat=12" \
		"--no-usage-report"
	if [[ "$writeback" == "1" ]]; then
		printf '%s\n' "--writeback"
	fi
	if [[ -n "$log_file" ]]; then
		printf '%s\n' "--log=${log_file}"
	fi
	printf '%s\n' "-o" "allow_other"
}

effective_template_pci_enabled() {
	case "$TEMPLATE_PCI_ENABLED" in
		1|true|TRUE) printf 'true' ;;
		0|false|FALSE) printf 'false' ;;
		"")
			if [[ "$VOLUME_STORE" == "1" ]]; then
				printf 'true'
			else
				printf 'false'
			fi ;;
		*)
			printf '[fast-sandbox-env] ERROR: TEMPLATE_PCI_ENABLED must be true, false, 1, or 0 (got: %s)\n' "$TEMPLATE_PCI_ENABLED" >&2
			exit 1 ;;
	esac
}

# --- shared loopback & per-node mount helpers ---------------------------------

volume_store_is_loop_mount() { # [mountpoint]
	local mp="${1:-$VOLUME_STORE_HOST_PATH}" src backing
	findmnt --mountpoint "$mp" >/dev/null 2>&1 || return 1
	src="$(findmnt -no SOURCE --mountpoint "$mp" 2>/dev/null || true)"
	[[ -n "$src" ]] || return 1
	[[ "$src" == "$VOLUME_STORE_LOOP_FILE" ]] && return 0
	[[ "$src" == /dev/loop* ]] || return 1
	if command -v losetup >/dev/null 2>&1; then
		if sudo_ losetup -l -n -O NAME -j "$VOLUME_STORE_LOOP_FILE" 2>/dev/null | grep -Fxq "$src"; then
			return 0
		fi
		backing="$(sudo_ losetup -l -n -O BACK-FILE "$src" 2>/dev/null | head -n 1 || true)"
		backing="${backing% (deleted)}"
		[[ "$backing" == "$VOLUME_STORE_LOOP_FILE" ]] && return 0
	fi
	if [[ -r "/sys/block/${src#/dev/}/loop/backing_file" ]]; then
		backing="$(cat "/sys/block/${src#/dev/}/loop/backing_file" 2>/dev/null || true)"
		backing="${backing% (deleted)}"
		[[ "$backing" == "$VOLUME_STORE_LOOP_FILE" ]] && return 0
	fi
	return 1
}

volume_store_create_loop_fs() { # <mountpoint>
	local mp="$1"
	mkdir -p "$(dirname "$VOLUME_STORE_LOOP_FILE")"
	rm -f "$VOLUME_STORE_LOOP_FILE"
	truncate -s "$VOLUME_STORE_LOOP_SIZE" "$VOLUME_STORE_LOOP_FILE"
	if command -v mkfs.xfs >/dev/null 2>&1; then
		mkfs.xfs -q -m reflink=1,crc=1 -f "$VOLUME_STORE_LOOP_FILE" \
			|| die "mkfs.xfs failed on $VOLUME_STORE_LOOP_FILE"
	elif command -v mkfs.ext4 >/dev/null 2>&1; then
		mkfs.ext4 -q -F "$VOLUME_STORE_LOOP_FILE" \
			|| die "mkfs.ext4 failed on $VOLUME_STORE_LOOP_FILE"
	else
		die "mkfs.xfs or mkfs.ext4 is required to create the dedicated volumeStore loop mount"
	fi
	sudo_ mkdir -p "$mp"
	sudo_ mount -o loop,noatime "$VOLUME_STORE_LOOP_FILE" "$mp" \
		|| die "mount $VOLUME_STORE_LOOP_FILE at $mp failed"
}

volume_store_nfs4_roles() {
	if [[ "$KIND_SINGLE" == "1" ]]; then
		printf 'control-plane\n'
	else
		printf 'control-plane\nworker\n'
	fi
}

volume_store_nfs4_node_host_root() { # <role>
	printf '%s/%s' "${VOLUME_STORE_HOST_PATH%/}" "$1"
}

volume_store_nfs4_node_mountpoint() { # <role>
	printf '%s/%s/%s' "${VOLUME_STORE_HOST_PATH%/}" "$1" "$(effective_volume_store_mount_leaf)"
}

volume_store_nfs4_ensure_rshared_root() { # <role>
	local host_root
	host_root="$(volume_store_nfs4_node_host_root "$1")"
	sudo_ mkdir -p "$host_root"
	if ! findmnt --mountpoint "$host_root" >/dev/null 2>&1; then
		sudo_ mount --bind "$host_root" "$host_root" \
			|| die "self-bind mount failed on $host_root"
		# Detach from the parent mount's shared peer group before creating a
		# fresh rshared peer group; otherwise a mount under $host_root reflects
		# back onto the parent mount and creates duplicate stacked mounts.
		# Only run on initial creation so Kind's existing rslave link stays intact.
		sudo_ mount --make-private "$host_root" \
			|| die "mount --make-private failed on $host_root"
		sudo_ mount --make-rshared "$host_root" \
			|| die "mount --make-rshared failed on $host_root"
	fi
}

volume_store_nfs4_unmount_node() { # <role>
	local mp attempt=0
	mp="$(volume_store_nfs4_node_mountpoint "$1")"
	while findmnt --mountpoint "$mp" >/dev/null 2>&1 && (( attempt < 5 )); do
		if sudo_ umount "$mp" 2>/dev/null; then
			break
		fi
		sleep 0.2
		attempt=$((attempt + 1))
	done
	if findmnt --mountpoint "$mp" >/dev/null 2>&1; then
		sudo_ umount -l "$mp" 2>/dev/null || true
	fi
}

# --- Tier 1: POSIX loop filesystem --------------------------------------------

# Dedicated loop filesystem for Tier 1 posix hostPath volumeStore so
# CheckVolumeStoreMount sees an isolated mountpoint (st_dev != parent.st_dev,
# mountinfo root == "/", and st_dev != stateRoot.st_dev). Skips when an
# operator-managed mount (nfs4/juicefs/cephfs/dedicated disk) already exists.
volume_store_posix_up() {
	[[ "$VOLUME_STORE" == "1" ]] || return 0
	[[ -z "$VOLUME_STORE_EXISTING_CLAIM" ]] || return 0
	if findmnt --mountpoint "$VOLUME_STORE_HOST_PATH" >/dev/null 2>&1; then
		log "volumeStore host mount already active at $VOLUME_STORE_HOST_PATH ($(findmnt -no FSTYPE --mountpoint "$VOLUME_STORE_HOST_PATH" 2>/dev/null || echo unknown))"
		return 0
	fi
	if [[ "$VOLUME_STORE_DRIVER" != "posix" && "$VOLUME_STORE_DRIVER" != "auto" ]]; then
		die "VOLUME_STORE_DRIVER=$VOLUME_STORE_DRIVER requires an already-mounted filesystem at $VOLUME_STORE_HOST_PATH"
	fi
	volume_store_create_loop_fs "$VOLUME_STORE_HOST_PATH"
	pass "volumeStore dedicated loop mount ready at $VOLUME_STORE_HOST_PATH ($(findmnt -no FSTYPE --mountpoint "$VOLUME_STORE_HOST_PATH" 2>/dev/null || echo loop), $VOLUME_STORE_LOOP_SIZE)"
}

# Per-node POSIX setup for `VOLUME_STORE_DRIVER=all`: mounts the dedicated XFS
# loop filesystem at $VOLUME_STORE_NFS_EXPORT_PATH (filesystem root "/") and
# bind-mounts it into each node's rshared store leaf so CheckVolumeStoreMount
# sees mountinfo root == "/" and distinct st_dev, while allowing live in-place
# hot-switching to nfs4 and juicefs on the same Kind cluster.
volume_store_posix_per_node_up() {
	[[ "$VOLUME_STORE" == "1" && -z "$VOLUME_STORE_EXISTING_CLAIM" ]] || return 0
	if ! volume_store_is_loop_mount "$VOLUME_STORE_NFS_EXPORT_PATH"; then
		volume_store_create_loop_fs "$VOLUME_STORE_NFS_EXPORT_PATH"
	fi
	sudo_ chmod 0755 "$VOLUME_STORE_NFS_EXPORT_PATH"
	local role mp
	while IFS= read -r role; do
		volume_store_nfs4_ensure_rshared_root "$role"
		volume_store_nfs4_unmount_node "$role"
		mp="$(volume_store_nfs4_node_mountpoint "$role")"
		sudo_ mkdir -p "$mp"
		sudo_ mount --bind "$VOLUME_STORE_NFS_EXPORT_PATH" "$mp" \
			|| die "bind mount $VOLUME_STORE_NFS_EXPORT_PATH -> $mp failed"
	done < <(volume_store_nfs4_roles)
	pass "volumeStore per-node posix loop mount ready (backing=$VOLUME_STORE_NFS_EXPORT_PATH, $VOLUME_STORE_LOOP_SIZE)"
}

volume_store_posix_down() {
	if volume_store_is_loop_mount "$VOLUME_STORE_HOST_PATH"; then
		log "unmounting dedicated volumeStore loop mount $VOLUME_STORE_HOST_PATH"
		sudo_ umount "$VOLUME_STORE_HOST_PATH"
	fi
	rm -f "$VOLUME_STORE_LOOP_FILE"
}

# --- Tier 2: self-hosted NFSv4 ------------------------------------------------

volume_store_nfs4_has_bin() {
	local name="$1"
	command -v "$name" >/dev/null 2>&1 || [[ -x "/sbin/$name" || -x "/usr/sbin/$name" ]]
}

volume_store_nfs4_ensure_tools() {
	if volume_store_nfs4_has_bin exportfs && volume_store_nfs4_has_bin mount.nfs4; then
		return 0
	fi
	[[ "$SKIP_TOOL_INSTALL" != "1" ]] \
		|| die "exportfs/mount.nfs4 missing and SKIP_TOOL_INSTALL=1; install nfs-kernel-server+nfs-common or nfs-utils"
	log "installing NFSv4 server/client packages for self-hosted Tier 2 volumeStore"
	if command -v apt-get >/dev/null 2>&1; then
		sudo_ apt-get update -qq >/dev/null 2>&1 || true
		sudo_ env DEBIAN_FRONTEND=noninteractive apt-get install -y -qq nfs-kernel-server nfs-common >/dev/null \
			|| die "failed to install nfs-kernel-server nfs-common"
	elif command -v dnf >/dev/null 2>&1; then
		sudo_ dnf install -y -q nfs-utils >/dev/null || die "failed to install nfs-utils"
	elif command -v yum >/dev/null 2>&1; then
		sudo_ yum install -y -q nfs-utils >/dev/null || die "failed to install nfs-utils"
	else
		die "no supported package manager (apt-get/dnf/yum) to install NFSv4 server/client tools"
	fi
	volume_store_nfs4_has_bin exportfs && volume_store_nfs4_has_bin mount.nfs4 \
		|| die "exportfs/mount.nfs4 still missing after package installation"
}

volume_store_nfs4_detect_service() {
	command -v systemctl >/dev/null 2>&1 || return 1
	local svc
	for svc in nfs-kernel-server nfs-server; do
		if systemctl list-unit-files "${svc}.service" 2>/dev/null | grep -Fq "${svc}.service"; then
			printf '%s' "$svc"
			return 0
		fi
	done
	return 1
}

volume_store_nfs4_ensure_worker_netns() {
	command -v ip >/dev/null 2>&1 || die "ip (iproute2) is required for NFSv4 worker netns isolation"
	command -v nsenter >/dev/null 2>&1 || die "nsenter (util-linux) is required for NFSv4 worker netns isolation"
	sudo_ modprobe nfs 2>/dev/null || true
	sudo_ modprobe nfsv4 2>/dev/null || true

	local ns="$VOLUME_STORE_NFS_WORKER_NETNS"
	local host_veth="$VOLUME_STORE_NFS_WORKER_HOST_VETH"
	local peer_veth="$VOLUME_STORE_NFS_WORKER_PEER_VETH"
	local host_ip="$VOLUME_STORE_NFS_WORKER_HOST_IP"
	local client_ip="$VOLUME_STORE_NFS_WORKER_CLIENT_IP"
	local prefix="$VOLUME_STORE_NFS_WORKER_PREFIX_LEN"
	local client_id="$VOLUME_STORE_NFS_WORKER_CLIENT_ID"

	local ready="0"
	if [[ -e "$(volume_store_nfs4_worker_netns_path)" ]] \
		&& ip -o -4 addr show dev "$host_veth" 2>/dev/null | grep -Fq "${host_ip}/${prefix}" \
		&& sudo_ ip -n "$ns" -o -4 addr show dev "$peer_veth" 2>/dev/null | grep -Fq "${client_ip}/${prefix}"; then
		ready="1"
	fi

	if [[ "$ready" != "1" ]]; then
		sudo_ ip link del "$host_veth" 2>/dev/null || true
		sudo_ ip netns del "$ns" 2>/dev/null || true
		sudo_ ip netns add "$ns" || die "ip netns add $ns failed"
		sudo_ ip link add "$host_veth" type veth peer name "$peer_veth" \
			|| die "failed to create veth pair $host_veth <-> $peer_veth"
		sudo_ ip link set "$peer_veth" netns "$ns" \
			|| die "failed to move $peer_veth into netns $ns"
		sudo_ ip addr add "${host_ip}/${prefix}" dev "$host_veth" \
			|| die "failed to assign ${host_ip}/${prefix} to $host_veth"
		sudo_ ip link set "$host_veth" up \
			|| die "failed to bring up $host_veth"
		sudo_ ip -n "$ns" link set lo up \
			|| die "failed to bring up lo in netns $ns"
		sudo_ ip -n "$ns" addr add "${client_ip}/${prefix}" dev "$peer_veth" \
			|| die "failed to assign ${client_ip}/${prefix} to $peer_veth in netns $ns"
		sudo_ ip -n "$ns" link set "$peer_veth" up \
			|| die "failed to bring up $peer_veth in netns $ns"
	fi

	# Permit host <-> worker-netns traffic across the dedicated point-to-point
	# veth pair when firewalld or host INPUT/OUTPUT iptables policies filter
	# non-loopback interfaces (e.g. RHEL/ALinux default firewalld zones).
	if command -v firewall-cmd >/dev/null 2>&1 \
		&& systemctl is-active --quiet firewalld 2>/dev/null; then
		sudo_ firewall-cmd --zone=trusted --add-interface="$host_veth" >/dev/null 2>&1 || true
	fi
	if command -v iptables >/dev/null 2>&1; then
		sudo_ iptables -C INPUT -i "$host_veth" -s "$client_ip" -d "$host_ip" -j ACCEPT 2>/dev/null \
			|| sudo_ iptables -I INPUT 1 -i "$host_veth" -s "$client_ip" -d "$host_ip" -j ACCEPT 2>/dev/null || true
		sudo_ iptables -C OUTPUT -o "$host_veth" -s "$host_ip" -d "$client_ip" -j ACCEPT 2>/dev/null \
			|| sudo_ iptables -I OUTPUT 1 -o "$host_veth" -s "$host_ip" -d "$client_ip" -j ACCEPT 2>/dev/null || true
	fi

	# Set a distinct per-netns NFSv4 client identifier so worker sends a
	# different co_ownerid than the host netns (control-plane), even though
	# both share the host UTS hostname.
	sudo_ ip netns exec "$ns" bash -c '
		set -euo pipefail
		[[ -w /sys/fs/nfs/net/nfs_client/identifier ]] \
			|| { echo "missing writable /sys/fs/nfs/net/nfs_client/identifier" >&2; exit 1; }
		printf "%s\n" "$1" > /sys/fs/nfs/net/nfs_client/identifier
	' _ "$client_id" \
		|| die "failed to set /sys/fs/nfs/net/nfs_client/identifier=$client_id in netns $ns"
	local got_id host_id=""
	got_id="$(sudo_ ip netns exec "$ns" cat /sys/fs/nfs/net/nfs_client/identifier 2>/dev/null || true)"
	[[ "$got_id" == "$client_id" ]] \
		|| die "expected worker netns nfs_client/identifier='$client_id', got '$got_id'"
	if [[ -r /sys/fs/nfs/net/nfs_client/identifier ]]; then
		host_id="$(cat /sys/fs/nfs/net/nfs_client/identifier 2>/dev/null || true)"
		[[ "$host_id" != "$client_id" ]] \
			|| die "worker netns nfs_client/identifier collided with host root netns ($host_id)"
	fi
}

volume_store_nfs4_has_active_worker_mount() { # [mountinfo_file]
	local mountinfo="${1:-/proc/self/mountinfo}"
	local target="${VOLUME_STORE_NFS_WORKER_HOST_IP}:${VOLUME_STORE_NFS_EXPORT_PATH}"
	if [[ -r "$mountinfo" ]] && grep -Fq "$target" "$mountinfo"; then
		return 0
	fi
	if [[ "$mountinfo" == "/proc/self/mountinfo" ]] \
		&& command -v docker >/dev/null 2>&1 \
		&& docker ps -q --filter "name=^/${KIND_CLUSTER}-worker$" 2>/dev/null | grep -q .; then
		if docker exec "${KIND_CLUSTER}-worker" grep -Fq "$target" /proc/self/mountinfo 2>/dev/null; then
			return 0
		fi
	fi
	return 1
}

volume_store_nfs4_teardown_worker_netns() {
	if volume_store_nfs4_has_active_worker_mount; then
		log "WARNING: skipping teardown of worker netns $VOLUME_STORE_NFS_WORKER_NETNS because a mount from ${VOLUME_STORE_NFS_WORKER_HOST_IP}:${VOLUME_STORE_NFS_EXPORT_PATH} is still active"
		return 0
	fi
	local host_veth="$VOLUME_STORE_NFS_WORKER_HOST_VETH"
	local host_ip="$VOLUME_STORE_NFS_WORKER_HOST_IP"
	local client_ip="$VOLUME_STORE_NFS_WORKER_CLIENT_IP"
	if command -v firewall-cmd >/dev/null 2>&1 \
		&& systemctl is-active --quiet firewalld 2>/dev/null; then
		sudo_ firewall-cmd --zone=trusted --remove-interface="$host_veth" >/dev/null 2>&1 || true
	fi
	if command -v iptables >/dev/null 2>&1; then
		while sudo_ iptables -D INPUT -i "$host_veth" -s "$client_ip" -d "$host_ip" -j ACCEPT 2>/dev/null; do :; done
		while sudo_ iptables -D OUTPUT -o "$host_veth" -s "$host_ip" -d "$client_ip" -j ACCEPT 2>/dev/null; do :; done
	fi
	if ip link show "$host_veth" >/dev/null 2>&1; then
		sudo_ ip link del "$host_veth" 2>/dev/null || true
	fi
	if [[ -e "$(volume_store_nfs4_worker_netns_path)" ]]; then
		log "removing self-hosted NFSv4 worker netns $VOLUME_STORE_NFS_WORKER_NETNS"
		sudo_ ip netns del "$VOLUME_STORE_NFS_WORKER_NETNS" 2>/dev/null || true
	fi
}

volume_store_nfs4_check_clients_dir() { # <vers> [clients_dir]
	local vers="$1" clients_dir="${2:-/proc/fs/nfsd/clients}"
	local minor="${vers#4.}" info_file info_text status_line clid addr_line name_line
	local cp_clid="" cp_name="" worker_clid="" worker_name=""
	local cp_matches=0 worker_matches=0
	while IFS= read -r info_file; do
		[[ -n "$info_file" ]] || continue
		if [[ "$clients_dir" == "/proc/fs/nfsd/clients" ]]; then
			info_text="$(sudo_ cat "$info_file" 2>/dev/null || true)"
		else
			info_text="$(cat "$info_file" 2>/dev/null || true)"
		fi
		printf '%s\n' "$info_text" | grep -Fxq "minor version: $minor" || continue
		# Linux <5.15 omits the `status:` line in /proc/fs/nfsd/clients/*/info;
		# filter only when present so v5.4/v5.10 hosts stay compatible while
		# v5.15+ ignores unconfirmed/courtesy/expirable clients.
		status_line="$(printf '%s\n' "$info_text" | grep -m1 '^status: ' || true)"
		if [[ -n "$status_line" && "$status_line" != "status: confirmed" ]]; then
			continue
		fi
		clid="$(printf '%s\n' "$info_text" | sed -n 's/^clientid: //p' | head -n 1)"
		addr_line="$(printf '%s\n' "$info_text" | grep -m1 '^address: ' || true)"
		name_line="$(printf '%s\n' "$info_text" | sed -n 's/^name: //p' | head -n 1)"
		if printf '%s\n' "$addr_line" | grep -Fq "127.0.0.1"; then
			cp_matches=$((cp_matches + 1))
			cp_clid="$clid"
			cp_name="$name_line"
		fi
		if printf '%s\n' "$addr_line" | grep -Fq "$VOLUME_STORE_NFS_WORKER_CLIENT_IP" \
			&& printf '%s\n' "$info_text" | grep -Fq "$VOLUME_STORE_NFS_WORKER_CLIENT_ID"; then
			worker_matches=$((worker_matches + 1))
			worker_clid="$clid"
			worker_name="$name_line"
		fi
	done < <(
		if [[ "$clients_dir" == "/proc/fs/nfsd/clients" ]]; then
			sudo_ find "$clients_dir" -maxdepth 2 -name info 2>/dev/null
		else
			find "$clients_dir" -maxdepth 2 -name info 2>/dev/null
		fi
	)
	(( cp_matches == 1 && worker_matches == 1 )) \
		|| die "expected exactly 1 active nfsd client per node on vers=$vers (control-plane matches=$cp_matches clid=${cp_clid:-missing}, worker matches=$worker_matches clid=${worker_clid:-missing})"
	[[ -n "$cp_clid" && -n "$worker_clid" && "$cp_clid" != "$worker_clid" ]] \
		|| die "expected distinct active nfsd clientids on vers=$vers (control-plane=${cp_clid:-missing}, worker=${worker_clid:-missing})"
	printf 'control-plane clid=%s name=%s != worker clid=%s name=%s' \
		"$cp_clid" "${cp_name:-<unknown>}" "$worker_clid" "${worker_name:-<unknown>}"
}

volume_store_nfs4_verify_multinode_isolation() { # <vers>
	local vers="$1" cp_dev worker_dev client_summary
	cp_dev="$(stat -c %d "$(volume_store_nfs4_node_mountpoint control-plane)")"
	worker_dev="$(stat -c %d "$(volume_store_nfs4_node_mountpoint worker)")"
	[[ "$cp_dev" != "$worker_dev" ]] \
		|| die "expected distinct st_dev on vers=$vers across control-plane ($cp_dev) and worker ($worker_dev)"

	if [[ "$vers" == 4.* && -d /proc/fs/nfsd/clients ]]; then
		client_summary="$(volume_store_nfs4_check_clients_dir "$vers")"
		log "nfs4 client isolation verified (vers=$vers): control-plane st_dev=$cp_dev != worker st_dev=$worker_dev; $client_summary ($VOLUME_STORE_NFS_WORKER_CLIENT_ID @ $VOLUME_STORE_NFS_WORKER_CLIENT_IP)"
	else
		log "nfs4 isolation verified (vers=$vers): control-plane st_dev=$cp_dev != worker st_dev=$worker_dev"
	fi
}

volume_store_nfs4_mount_node() { # <role> <vers> [extra_opts]
	local role="$1" vers="$2" extra="${3:-}" fstype="nfs4" opts mp server_addr
	[[ "$vers" == "3" ]] && fstype="nfs"
	volume_store_nfs4_ensure_rshared_root "$role"
	volume_store_nfs4_unmount_node "$role"
	mp="$(volume_store_nfs4_node_mountpoint "$role")"
	sudo_ mkdir -p "$mp"
	server_addr="$(volume_store_nfs4_server_addr "$role")"
	opts="$(volume_store_nfs4_mount_opts "$vers" "$extra")"
	if [[ "$role" == "worker" ]]; then
		volume_store_nfs4_ensure_worker_netns
		local netns_path probe_attempt probe_ok="0" probe_err=""
		netns_path="$(volume_store_nfs4_worker_netns_path)"
		# Enter only the worker netns (not its mount namespace) so the NFS
		# mount lands in the host mount namespace and propagates into Kind via
		# HostToContainer, while using worker's isolated struct nfs_net/clientid.
		for probe_attempt in $(seq 1 10); do
			if probe_err="$(sudo_ nsenter --net="$netns_path" \
				timeout 2 bash -c "exec 3<>/dev/tcp/${server_addr}/2049" 2>&1)"; then
				probe_ok="1"
				break
			fi
			sleep 0.5
		done
		if [[ "$probe_ok" != "1" ]]; then
			log "nfs4 worker netns probe stderr: ${probe_err:-<empty>}"
			log "nfs4 host listeners (:2049): $(ss -ltn '( sport = :2049 )' 2>/dev/null | tr '\n' ' ' || true)"
			log "nfs4 host veth: $(ip -o addr show dev "$VOLUME_STORE_NFS_WORKER_HOST_VETH" 2>/dev/null | tr '\n' ' ' || true)"
			log "nfs4 worker netns addr: $(sudo_ ip -n "$VOLUME_STORE_NFS_WORKER_NETNS" -o addr show 2>/dev/null | tr '\n' ' ' || true)"
			log "nfs4 worker netns route: $(sudo_ ip -n "$VOLUME_STORE_NFS_WORKER_NETNS" route show 2>/dev/null | tr '\n' ' ' || true)"
			log "nfs4 host INPUT rules: $(sudo_ iptables -S INPUT 2>/dev/null | head -n 15 | tr '\n' ';' || true)"
			die "worker netns ($VOLUME_STORE_NFS_WORKER_NETNS, $VOLUME_STORE_NFS_WORKER_CLIENT_IP) cannot reach nfsd at ${server_addr}:2049"
		fi
		sudo_ nsenter --net="$netns_path" \
			mount -t "$fstype" -o "$opts" "${server_addr}:${VOLUME_STORE_NFS_EXPORT_PATH}" "$mp" \
			|| die "nsenter --net=$netns_path mount -t $fstype -o $opts ${server_addr}:${VOLUME_STORE_NFS_EXPORT_PATH} $mp failed"
	else
		sudo_ mount -t "$fstype" -o "$opts" "${server_addr}:${VOLUME_STORE_NFS_EXPORT_PATH}" "$mp" \
			|| die "mount -t $fstype -o $opts ${server_addr}:${VOLUME_STORE_NFS_EXPORT_PATH} $mp failed"
	fi
	local got_fs got_opts
	got_fs="$(findmnt -no FSTYPE --mountpoint "$mp" 2>/dev/null | tail -n 1 || true)"
	got_opts="$(findmnt -no OPTIONS --mountpoint "$mp" 2>/dev/null | tail -n 1 || true)"
	log "nfs4 mount ($role): $mp fstype=$got_fs opts=$got_opts"
	if [[ "$vers" != "3" ]]; then
		[[ "$got_fs" == "nfs4" ]] || die "expected fstype=nfs4 at $mp, got '$got_fs'"
		[[ ",$got_opts," == *",vers=${vers},"* ]] \
			|| die "expected vers=${vers} at $mp, got '$got_opts'"
	fi
}

volume_store_nfs4_service_up() {
	sudo_ modprobe nfsd 2>/dev/null || true
	sudo_ mkdir -p "$(dirname "$VOLUME_STORE_NFS_EXPORTS_FILE")"
	volume_store_nfs4_exports_line | sudo_ tee "$VOLUME_STORE_NFS_EXPORTS_FILE" >/dev/null

	local nfs_svc started_nfs="0" started_rpcbind="0"
	nfs_svc="$(volume_store_nfs4_detect_service)" \
		|| die "could not find nfs-kernel-server or nfs-server systemd service"
	if systemctl list-unit-files rpcbind.service 2>/dev/null | grep -Fq rpcbind.service; then
		if ! systemctl is-active --quiet rpcbind.service; then
			sudo_ systemctl start rpcbind.service || true
			started_rpcbind="1"
		fi
	fi
	if ! systemctl is-active --quiet "${nfs_svc}.service"; then
		sudo_ systemctl start "${nfs_svc}.service" \
			|| die "failed to start ${nfs_svc}.service"
		started_nfs="1"
	fi
	mkdir -p "$WORK"
	printf 'nfs_service=%s\nstarted_nfs=%s\nstarted_rpcbind=%s\n' \
		"$nfs_svc" "$started_nfs" "$started_rpcbind" > "$VOLUME_STORE_NFS_STATE_FILE"
	sudo_ exportfs -ra || die "exportfs -ra failed"
	local attempt
	for attempt in $(seq 1 30); do
		if (exec 3<>/dev/tcp/127.0.0.1/2049) 2>/dev/null; then
			break
		fi
		sleep 0.5
	done
	(exec 3<>/dev/tcp/127.0.0.1/2049) 2>/dev/null \
		|| die "self-hosted NFS server did not open 127.0.0.1:2049"
	sudo_ exportfs -v | grep -Fq "$VOLUME_STORE_NFS_EXPORT_PATH" \
		|| die "exportfs did not expose $VOLUME_STORE_NFS_EXPORT_PATH"
	if [[ -r /proc/fs/nfsd/versions ]]; then
		log "nfsd supported versions: $(tr -s ' ' < /proc/fs/nfsd/versions)"
	fi
}

volume_store_nfs4_up() {
	[[ "$VOLUME_STORE" == "1" && -z "$VOLUME_STORE_EXISTING_CLAIM" ]] || return 0
	if volume_store_has_external_nfs4_mount; then
		log "volumeStore external nfs4 mount already active at $VOLUME_STORE_HOST_PATH"
		return 0
	fi
	volume_store_nfs4_ensure_tools
	if ! volume_store_is_loop_mount "$VOLUME_STORE_NFS_EXPORT_PATH"; then
		volume_store_create_loop_fs "$VOLUME_STORE_NFS_EXPORT_PATH"
	fi
	sudo_ chmod 0755 "$VOLUME_STORE_NFS_EXPORT_PATH"
	volume_store_nfs4_service_up
	local role
	while IFS= read -r role; do
		volume_store_nfs4_mount_node "$role" "$VOLUME_STORE_NFS_VERS"
	done < <(volume_store_nfs4_roles)
	if [[ "$KIND_SINGLE" != "1" ]]; then
		volume_store_nfs4_verify_multinode_isolation "$VOLUME_STORE_NFS_VERS"
	fi
	pass "volumeStore self-hosted nfs4 (vers=$VOLUME_STORE_NFS_VERS) ready (single-host netns-isolated clients; multi-host hard-panic grace periods require two hosts)"
}

# Tears down NFS mounts, export entry, started NFS service, and backing loop
# filesystem while leaving per-node rshared host roots and the worker netns
# intact (used during in-place `all` hot-switch from nfs4 -> juicefs without
# breaking Kind's HostToContainer propagation link or cutting the netns route
# underneath any lazily-unmounted hard NFSv4 superblock while Kind is still up).
volume_store_nfs4_teardown_mounts_and_server() {
	local role
	for role in control-plane worker; do
		volume_store_nfs4_unmount_node "$role"
	done
	if [[ -f "$VOLUME_STORE_NFS_EXPORTS_FILE" ]]; then
		log "removing self-hosted NFS export $VOLUME_STORE_NFS_EXPORTS_FILE"
		sudo_ rm -f "$VOLUME_STORE_NFS_EXPORTS_FILE"
		if volume_store_nfs4_has_bin exportfs; then
			sudo_ exportfs -ra 2>/dev/null || true
		fi
	fi
	if [[ -f "$VOLUME_STORE_NFS_STATE_FILE" ]]; then
		local nfs_svc started_nfs started_rpcbind
		nfs_svc="$(sed -n 's/^nfs_service=//p' "$VOLUME_STORE_NFS_STATE_FILE")"
		started_nfs="$(sed -n 's/^started_nfs=//p' "$VOLUME_STORE_NFS_STATE_FILE")"
		started_rpcbind="$(sed -n 's/^started_rpcbind=//p' "$VOLUME_STORE_NFS_STATE_FILE")"
		if [[ "$started_nfs" == "1" && -n "$nfs_svc" ]]; then
			log "stopping ${nfs_svc}.service started by fast-sandbox-env"
			sudo_ systemctl stop "${nfs_svc}.service" 2>/dev/null || true
		fi
		if [[ "$started_rpcbind" == "1" ]]; then
			sudo_ systemctl stop rpcbind.service 2>/dev/null || true
		fi
		rm -f "$VOLUME_STORE_NFS_STATE_FILE"
	fi
	if volume_store_is_loop_mount "$VOLUME_STORE_NFS_EXPORT_PATH"; then
		log "unmounting NFS backing loop filesystem $VOLUME_STORE_NFS_EXPORT_PATH"
		sudo_ umount "$VOLUME_STORE_NFS_EXPORT_PATH" 2>/dev/null || sudo_ umount -l "$VOLUME_STORE_NFS_EXPORT_PATH" 2>/dev/null || true
	fi
	rm -f "$VOLUME_STORE_LOOP_FILE"
}

volume_store_nfs4_down() {
	volume_store_nfs4_teardown_mounts_and_server
	volume_store_nfs4_teardown_worker_netns
	local role host_root
	for role in control-plane worker; do
		host_root="$(volume_store_nfs4_node_host_root "$role")"
		if findmnt --mountpoint "$host_root" >/dev/null 2>&1; then
			log "unmounting volumeStore per-node root $host_root"
			sudo_ umount "$host_root" 2>/dev/null || sudo_ umount -l "$host_root" 2>/dev/null || true
		fi
	done
}

# --- Tier 3: self-hosted dual-instance JuiceFS CE -----------------------------

volume_store_juicefs_ensure_bin() {
	if [[ -n "$VOLUME_STORE_JFS_BIN" ]]; then
		[[ -x "$VOLUME_STORE_JFS_BIN" ]] || die "VOLUME_STORE_JFS_BIN=$VOLUME_STORE_JFS_BIN is not executable"
		return 0
	fi
	if command -v juicefs >/dev/null 2>&1; then
		VOLUME_STORE_JFS_BIN="$(command -v juicefs)"
		return 0
	fi
	local cached="$WORK/tools/bin/juicefs"
	if [[ -x "$cached" ]]; then
		VOLUME_STORE_JFS_BIN="$cached"
		return 0
	fi
	[[ "$SKIP_TOOL_INSTALL" != "1" ]] \
		|| die "juicefs binary missing and SKIP_TOOL_INSTALL=1; install juicefs or set VOLUME_STORE_JFS_BIN"
	local arch tmp_dir url
	case "$(uname -m)" in
		x86_64|amd64) arch="amd64" ;;
		aarch64|arm64) arch="arm64" ;;
		*) die "unsupported host architecture $(uname -m) for automatic JuiceFS CE download" ;;
	esac
	url="https://github.com/juicedata/juicefs/releases/download/v${VOLUME_STORE_JFS_VERSION}/juicefs-${VOLUME_STORE_JFS_VERSION}-linux-${arch}.tar.gz"
	log "downloading JuiceFS CE v${VOLUME_STORE_JFS_VERSION} (${arch}) -> $cached"
	mkdir -p "$WORK/tools/bin"
	tmp_dir="$(mktemp -d)"
	curl -fL --retry 3 -o "$tmp_dir/jfs.tgz" "$url" \
		|| { rm -rf "$tmp_dir"; die "failed to download JuiceFS CE from $url (pre-install juicefs or set VOLUME_STORE_JFS_BIN)"; }
	tar -xzf "$tmp_dir/jfs.tgz" -C "$tmp_dir" juicefs \
		|| { rm -rf "$tmp_dir"; die "failed to extract juicefs from $url"; }
	install -m 0755 "$tmp_dir/juicefs" "$cached"
	rm -rf "$tmp_dir"
	VOLUME_STORE_JFS_BIN="$cached"
	log "juicefs ready: $("$VOLUME_STORE_JFS_BIN" --version 2>&1 | head -n1)"
}

volume_store_juicefs_ensure_fuse() {
	sudo_ modprobe fuse 2>/dev/null || true
	[[ -c /dev/fuse ]] || die "/dev/fuse is unavailable on the host (required for JuiceFS FUSE)"
	if command -v fusermount >/dev/null 2>&1 || command -v fusermount3 >/dev/null 2>&1; then
		return 0
	fi
	if [[ "$SKIP_TOOL_INSTALL" == "1" ]]; then
		return 0
	fi
	log "installing FUSE userspace utilities for self-hosted Tier 3 JuiceFS"
	if command -v apt-get >/dev/null 2>&1; then
		sudo_ apt-get update -qq >/dev/null 2>&1 || true
		sudo_ env DEBIAN_FRONTEND=noninteractive apt-get install -y -qq fuse3 >/dev/null 2>&1 \
			|| sudo_ env DEBIAN_FRONTEND=noninteractive apt-get install -y -qq fuse >/dev/null 2>&1 || true
	elif command -v dnf >/dev/null 2>&1; then
		sudo_ dnf install -y -q fuse3 >/dev/null 2>&1 || sudo_ dnf install -y -q fuse >/dev/null 2>&1 || true
	elif command -v yum >/dev/null 2>&1; then
		sudo_ yum install -y -q fuse >/dev/null 2>&1 || true
	fi
}

volume_store_juicefs_prepare_roots() {
	[[ "$VOLUME_STORE" == "1" && -z "$VOLUME_STORE_EXISTING_CLAIM" ]] || return 0
	if volume_store_has_external_juicefs_mount; then
		log "volumeStore external juicefs mount already active at $VOLUME_STORE_HOST_PATH"
		return 0
	fi
	volume_store_juicefs_ensure_bin
	volume_store_juicefs_ensure_fuse
	local role mp
	while IFS= read -r role; do
		volume_store_nfs4_ensure_rshared_root "$role"
		mp="$(volume_store_nfs4_node_mountpoint "$role")"
		sudo_ mkdir -p "$mp"
	done < <(volume_store_nfs4_roles)
	log "volumeStore per-node rshared roots prepared for self-hosted JuiceFS (will mount after RustFS)"
}

volume_store_juicefs_unmount_node() { # <role>
	local role="$1" mp attempt=0
	mp="$(volume_store_nfs4_node_mountpoint "$role")"
	if findmnt --mountpoint "$mp" >/dev/null 2>&1; then
		while findmnt --mountpoint "$mp" >/dev/null 2>&1 && (( attempt < 5 )); do
			sudo_ umount "$mp" 2>/dev/null || sudo_ umount -l "$mp" 2>/dev/null || true
			sleep 0.2
			attempt=$((attempt + 1))
		done
	fi
	sudo_ pkill -f "juicefs mount.*${mp}" 2>/dev/null || true
}

volume_store_juicefs_mount_node() { # <role> [open_cache=0] [writeback=0]
	local role="$1" open_cache="${2:-0}" writeback="${3:-0}" mp cache_dir log_file
	local -a args=()
	volume_store_juicefs_ensure_bin
	volume_store_nfs4_ensure_rshared_root "$role"
	volume_store_juicefs_unmount_node "$role"
	mp="$(volume_store_nfs4_node_mountpoint "$role")"
	cache_dir="${VOLUME_STORE_JFS_CACHE_ROOT%/}/${role}"
	log_file="$LOGS_DIR/juicefs-${role}.log"
	mkdir -p "$LOGS_DIR" "$cache_dir"
	sudo_ mkdir -p "$mp"
	mapfile -t args < <(volume_store_juicefs_mount_args "$cache_dir" "$open_cache" "$writeback" "$log_file")
	sudo_ env HTTP_PROXY= HTTPS_PROXY= ALL_PROXY= http_proxy= https_proxy= all_proxy= \
		"$VOLUME_STORE_JFS_BIN" mount -d "${args[@]}" "$VOLUME_STORE_JFS_META_URL" "$mp" \
		|| die "juicefs mount ($role, open_cache=$open_cache, writeback=$writeback) failed at $mp (see $log_file)"
	local attempt got_fs=""
	for attempt in $(seq 1 30); do
		got_fs="$(findmnt -no FSTYPE --mountpoint "$mp" 2>/dev/null | tail -n 1 || true)"
		if [[ "$got_fs" == fuse.juicefs* && -r "$mp/.config" ]]; then
			break
		fi
		sleep 0.2
	done
	[[ "$got_fs" == fuse.juicefs* && -r "$mp/.config" ]] \
		|| die "juicefs mount ($role) at $mp did not become ready (fstype='$got_fs', see $log_file)"
	log "juicefs mount ($role): $mp fstype=$got_fs cache=$cache_dir open_cache=$open_cache writeback=$writeback"
}

volume_store_juicefs_bootstrap_up() {
	volume_store_juicefs_ensure_bin
	volume_store_juicefs_ensure_fuse

	ensure_image "$REDIS_IMAGE"
	docker rm -f "$VOLUME_STORE_JFS_REDIS_CONTAINER" >/dev/null 2>&1 || true
	docker run -d --name "$VOLUME_STORE_JFS_REDIS_CONTAINER" \
		-p "127.0.0.1:${VOLUME_STORE_JFS_REDIS_PORT}:6379" \
		"$REDIS_IMAGE" redis-server --appendonly yes --save "" >/dev/null \
		|| die "failed to start JuiceFS Redis on 127.0.0.1:${VOLUME_STORE_JFS_REDIS_PORT}"
	local attempt
	for attempt in $(seq 1 30); do
		if docker exec "$VOLUME_STORE_JFS_REDIS_CONTAINER" redis-cli ping 2>/dev/null | grep -qx PONG; then
			break
		fi
		sleep 0.2
	done
	docker exec "$VOLUME_STORE_JFS_REDIS_CONTAINER" redis-cli ping 2>/dev/null | grep -qx PONG \
		|| die "JuiceFS Redis did not become ready"

	rc mb --ignore-existing "chain/$VOLUME_STORE_JFS_BUCKET" >/dev/null \
		|| rc mb "chain/$VOLUME_STORE_JFS_BUCKET" >/dev/null \
		|| die "failed to create RustFS bucket $VOLUME_STORE_JFS_BUCKET for JuiceFS"

	local s3_bucket="http://127.0.0.1:${RUSTFS_PORT}/${VOLUME_STORE_JFS_BUCKET}"
	env HTTP_PROXY= HTTPS_PROXY= ALL_PROXY= http_proxy= https_proxy= all_proxy= \
		ACCESS_KEY="$RUSTFS_AK" SECRET_KEY="$RUSTFS_SK" \
		"$VOLUME_STORE_JFS_BIN" format \
		--storage minio \
		--bucket "$s3_bucket" \
		--access-key "$RUSTFS_AK" \
		--secret-key "$RUSTFS_SK" \
		--block-size "$VOLUME_STORE_JFS_BLOCK_SIZE_KIB" \
		--compress lz4 \
		"$VOLUME_STORE_JFS_META_URL" "$VOLUME_STORE_JFS_VOL_NAME" >/dev/null 2>&1 \
		|| die "juicefs format failed against $VOLUME_STORE_JFS_META_URL and $s3_bucket"
	log "formatted JuiceFS CE ($VOLUME_STORE_JFS_VOL_NAME, block-size=${VOLUME_STORE_JFS_BLOCK_SIZE_KIB}KiB, meta=$VOLUME_STORE_JFS_META_URL, s3=$s3_bucket)"

	sudo_ rm -rf "$VOLUME_STORE_JFS_CACHE_ROOT"
	local role
	while IFS= read -r role; do
		volume_store_juicefs_mount_node "$role" "0" "0"
	done < <(volume_store_nfs4_roles)

	if [[ "$KIND_SINGLE" != "1" ]]; then
		local cp_dev worker_dev
		cp_dev="$(stat -c %d "$(volume_store_nfs4_node_mountpoint control-plane)")"
		worker_dev="$(stat -c %d "$(volume_store_nfs4_node_mountpoint worker)")"
		[[ "$cp_dev" != "$worker_dev" ]] \
			|| die "expected distinct st_dev across control-plane ($cp_dev) and worker ($worker_dev) JuiceFS mounts"
		log "juicefs dual-instance isolation verified: control-plane st_dev=$cp_dev != worker st_dev=$worker_dev"
	fi
	pass "volumeStore self-hosted dual-instance JuiceFS CE ready (writeback=false, open-cache=0)"
}

volume_store_juicefs_up() {
	volume_store_juicefs_is_self_hosted || return 0
	volume_store_juicefs_bootstrap_up
}

volume_store_juicefs_down() {
	local role host_root
	for role in control-plane worker; do
		volume_store_juicefs_unmount_node "$role"
		host_root="$(volume_store_nfs4_node_host_root "$role")"
		if findmnt --mountpoint "$host_root" >/dev/null 2>&1; then
			log "unmounting volumeStore per-node root $host_root"
			sudo_ umount "$host_root" 2>/dev/null || sudo_ umount -l "$host_root" 2>/dev/null || true
		fi
	done
	if docker ps -a --format '{{.Names}}' 2>/dev/null | grep -Fxq "$VOLUME_STORE_JFS_REDIS_CONTAINER"; then
		log "removing self-hosted JuiceFS Redis container $VOLUME_STORE_JFS_REDIS_CONTAINER"
		docker rm -f "$VOLUME_STORE_JFS_REDIS_CONTAINER" >/dev/null 2>&1 || true
	fi
	sudo_ rm -rf "$VOLUME_STORE_JFS_CACHE_ROOT"
}

# --- unified up / down entrypoints --------------------------------------------

volume_store_up() {
	[[ "$VOLUME_STORE" == "1" && -z "$VOLUME_STORE_EXISTING_CLAIM" ]] || return 0
	if volume_store_is_all_matrix; then
		volume_store_posix_per_node_up
	elif volume_store_nfs4_is_self_hosted; then
		volume_store_nfs4_up
	elif volume_store_juicefs_is_self_hosted; then
		volume_store_juicefs_prepare_roots
	else
		volume_store_posix_up
	fi
}

volume_store_down() {
	volume_store_juicefs_down
	volume_store_nfs4_down
	volume_store_posix_down
}

# --- in-place hot-switch & E2E matrix / negative admission --------------------

volume_store_nfs4_pool_teardown_for_remount() {
	if kubectl -n "$RESOURCE_NS" get sandboxpool "$POOL_NAME" >/dev/null 2>&1; then
		kubectl -n "$RESOURCE_NS" delete sandboxpool "$POOL_NAME" --wait=true --timeout=180s >/dev/null
	fi
	wait_for "fastlet pods terminated before remount" 120 bash -c \
		"[[ -z \"\$(kubectl -n '$RESOURCE_NS' get pods -l 'app=sandbox-fastlet,fast-sandbox.io/pool=$POOL_NAME' -o name 2>/dev/null)\" ]]"
}

volume_store_nfs4_restart_runtime_node() { # <node>
	local node="$1" old_pod new_pod
	old_pod="$(kubectl -n "$NS" get pods -l component=firecracker-runtime \
		--field-selector "spec.nodeName=$node" -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)"
	if [[ -n "$old_pod" ]]; then
		kubectl -n "$NS" delete pod "$old_pod" --wait=true --timeout=120s >/dev/null
	fi
	wait_for "new firecracker-runtime pod scheduled on $node" 90 bash -c \
		"p=\$(kubectl -n '$NS' get pods -l component=firecracker-runtime --field-selector 'spec.nodeName=$node' -o jsonpath='{.items[0].metadata.name}' 2>/dev/null); [[ -n \"\$p\" && \"\$p\" != '$old_pod' ]]"
	new_pod="$(kubectl -n "$NS" get pods -l component=firecracker-runtime \
		--field-selector "spec.nodeName=$node" -o jsonpath='{.items[0].metadata.name}')"
	wait_for "firecracker-runtime pod $new_pod Ready" 120 \
		kubectl -n "$NS" wait --for=condition=Ready "pod/$new_pod" --timeout=10s
}

# Switches the live cluster's firecracker-runtime (agent.yaml + janitor
# --volume-driver) and SandboxPool (FAST_SANDBOX_VOLUME_DRIVER) in-place without
# rebuilding Kind, images, or templates. Clears the old volume-store-ready label
# first so runtime_up deterministically waits for the new driver's admission and
# EnsureSeeds pass to complete on every node.
volume_store_switch_runtime_driver() { # <driver: posix|nfs4|juicefs>
	local target_driver="$1" node
	VOLUME_STORE_ACTIVE_DRIVER="$target_driver"
	if [[ -z "$RUSTFS_ENDPOINT" && -f "$WORK/rustfs-endpoint" ]]; then
		RUSTFS_ENDPOINT="$(cat "$WORK/rustfs-endpoint")"
	fi
	[[ -n "$RUSTFS_ENDPOINT" ]] || resolve_rustfs_endpoint

	log "volumeStore: switching live runtime + janitor + pool driver -> $target_driver"
	for node in $(kubectl get nodes -o jsonpath='{.items[*].metadata.name}'); do
		kubectl label node "$node" "${VOLUME_STORE_READY_LABEL}-" >/dev/null 2>&1 || true
	done
	apply_fast_sandbox_chart
	wait_for "firecracker-runtime DaemonSet rolled out for driver=$target_driver" 180 \
		kubectl -n "$NS" rollout status daemonset/firecracker-runtime --timeout=15s
	runtime_up
	pool_up
	pass "volumeStore switched in-place to driver=$target_driver and all nodes ready"
}

volume_store_nfs4_switch_version() { # <vers>
	local vers="$1" role node
	log "nfs4: switching self-hosted mounts to vers=$vers across all nodes"
	volume_store_nfs4_pool_teardown_for_remount
	if [[ -d "$VOLUME_STORE_NFS_EXPORT_PATH/claims" ]]; then
		log "nfs4: clearing previous version claims under $VOLUME_STORE_NFS_EXPORT_PATH/claims"
		sudo_ find "$VOLUME_STORE_NFS_EXPORT_PATH/claims" -mindepth 1 -maxdepth 1 -exec rm -rf {} +
		sudo_ fstrim "$VOLUME_STORE_NFS_EXPORT_PATH" 2>/dev/null || true
	fi
	while IFS= read -r role; do
		volume_store_nfs4_mount_node "$role" "$vers"
	done < <(volume_store_nfs4_roles)
	if [[ "$KIND_SINGLE" != "1" ]]; then
		volume_store_nfs4_verify_multinode_isolation "$vers"
	fi
	for node in $(kubectl get nodes -o jsonpath='{.items[*].metadata.name}'); do
		volume_store_nfs4_restart_runtime_node "$node"
	done
	runtime_up
	pool_up
	pass "nfs4 mounts switched to vers=$vers and all nodes volume-store-ready=true"
}

volume_store_nfs4_negative_case() { # <role> <node> <label> <vers> <extra_opts> <expected_reason>
	local role="$1" node="$2" label="$3" vers="$4" extra="$5" expected_reason="$6"
	log "nfs4 negative admission check ($label): mounting on $role ($node) expecting $expected_reason"
	volume_store_nfs4_mount_node "$role" "$vers" "$extra"
	volume_store_nfs4_restart_runtime_node "$node"
	local pod logs
	pod="$(kubectl -n "$NS" get pods -l component=firecracker-runtime \
		--field-selector "spec.nodeName=$node" -o jsonpath='{.items[0].metadata.name}')"
	wait_for "firecracker-agent degraded log ($expected_reason) on $node" 90 bash -c \
		"kubectl -n '$NS' exec '$pod' -c firecracker-agent -- sh -c 'cat /var/log/fast-sandbox/* 2>/dev/null' | grep -Fq 'reason=$expected_reason'"
	logs="$(kubectl -n "$NS" exec "$pod" -c firecracker-agent -- sh -c 'cat /var/log/fast-sandbox/* 2>/dev/null' | grep -F 'volume store readiness check degraded' | tail -n 3 || true)"
	log "nfs4 negative admission ($label) agent log: $logs"
	wait_for "node $node withdraws $VOLUME_STORE_READY_LABEL" 30 bash -c \
		"! kubectl get node '$node' -o json 2>/dev/null | jq -e --arg vs '$VOLUME_STORE_READY_LABEL' '(.metadata.labels[\$vs] == \"true\")' >/dev/null"
	pass "nfs4 negative admission ($label): rejected fail-closed ($expected_reason) and $VOLUME_STORE_READY_LABEL not published"
}

verify_volume_store_nfs4_negative_admission() {
	local target_role="worker" target_node=""
	if [[ "$KIND_SINGLE" == "1" ]]; then
		target_role="control-plane"
		target_node="${KIND_CLUSTER}-control-plane"
	else
		target_node="${KIND_CLUSTER}-worker"
	fi
	log "nfs4 negative admission suite on $target_node (role=$target_role)"
	volume_store_nfs4_pool_teardown_for_remount
	volume_store_nfs4_negative_case "$target_role" "$target_node" "vers=3" "3" "" "NFSVersionUnsupported"
	volume_store_nfs4_negative_case "$target_role" "$target_node" "nocto" "4.0" "nocto" "NFSNoctoRejected"

	# Linux NFSv4 kernels (including 6.6+) may coerce local_lock=all to
	# local_lock=none at mount time because NFSv4 enforces native protocol locks.
	# Probe the actual mountinfo options: verify NFSLocalLockRejected when the
	# kernel honors local_lock=all, or record kernel-enforced local_lock=none.
	local probe_mp probe_opts
	probe_mp="$(volume_store_nfs4_node_mountpoint "$target_role")"
	volume_store_nfs4_mount_node "$target_role" "4.0" "local_lock=all"
	probe_opts="$(findmnt -no OPTIONS --mountpoint "$probe_mp" 2>/dev/null | tail -n 1 || true)"
	if [[ ",$probe_opts," == *",local_lock=none,"* ]]; then
		log "nfs4 negative admission (local_lock=all): host kernel coerced local_lock=all to local_lock=none on nfs4 (remote locking enforced by kernel); skipping runtime NFSLocalLockRejected check"
	else
		volume_store_nfs4_negative_case "$target_role" "$target_node" "local_lock=all" "4.0" "local_lock=all" "NFSLocalLockRejected"
	fi

	if [[ "${VOLUME_STORE_SKIP_RESTORE_POOL:-0}" == "1" ]]; then
		pass "nfs4 negative admission suite passed (vers=3, nocto, local_lock=all)"
		return 0
	fi

	# Restore healthy NFSv4 mount + pool so downstream workflow steps see a healthy stack.
	log "nfs4 negative admission: restoring valid vers=$VOLUME_STORE_NFS_VERS mount on $target_node"
	volume_store_nfs4_mount_node "$target_role" "$VOLUME_STORE_NFS_VERS"
	volume_store_nfs4_restart_runtime_node "$target_node"
	wait_for "node $target_node recovers $VOLUME_STORE_READY_LABEL=true" 120 \
		runtime_node_volume_store_ready "$target_node"
	pool_up
	pass "nfs4 negative admission suite passed (vers=3, nocto, local_lock=all) and cluster restored"
}

run_volumes_e2e_nfs4_matrix() { # <native_tpl> <oci_tpl> <multinode>
	local native_template_id="$1" oci_template_id="$2" multinode="$3"
	local -a versions=()
	local raw v current_opts
	IFS=',' read -ra raw <<<"$VOLUME_STORE_NFS_VERSIONS"
	for v in "${raw[@]}"; do
		v="$(printf '%s' "$v" | tr -d '[:space:]')"
		[[ -n "$v" ]] && versions+=("$v")
	done
	if [[ "$VOLUME_STORE_NFS_TRY_42" == "1" && -r /proc/fs/nfsd/versions ]] \
		&& grep -Fq '+4.2' /proc/fs/nfsd/versions; then
		if [[ " ${versions[*]} " != *" 4.2 "* ]]; then
			versions+=("4.2")
		fi
	fi
	log "nfs4 E2E version matrix: ${versions[*]} (native=$native_template_id overlaybd=${oci_template_id:-disabled} legacy=$LEGACY_MMIO_TEMPLATE_ID multinode=$multinode)"

	for v in "${versions[@]}"; do
		current_opts="$(findmnt -no OPTIONS --mountpoint "$(volume_store_nfs4_node_mountpoint control-plane)" 2>/dev/null | tail -n 1 || true)"
		if [[ ",$current_opts," != *",vers=${v},"* ]]; then
			volume_store_nfs4_switch_version "$v"
		fi
		log "sdk e2e (volumes, nfs4 vers=$v): -> tests/python/tests/test_fsb_volumes_e2e.py"
		(
			cd "$OSB_ROOT/tests/python" || die "tests/python not found under $OSB_ROOT"
			uv run pytest tests/test_fsb_volumes_e2e.py
		)
		pass "nfs4 vers=$v full volumes E2E passed"
	done

	verify_volume_store_nfs4_negative_admission
}

volume_store_juicefs_negative_mount_case() { # <role> <node> <label> <open_cache> <writeback> <expected_reason>
	local role="$1" node="$2" label="$3" open_cache="$4" writeback="$5" expected_reason="$6"
	log "juicefs negative admission check ($label): mounting on $role ($node) expecting $expected_reason"
	volume_store_juicefs_mount_node "$role" "$open_cache" "$writeback"
	volume_store_nfs4_restart_runtime_node "$node"
	local pod logs
	pod="$(kubectl -n "$NS" get pods -l component=firecracker-runtime \
		--field-selector "spec.nodeName=$node" -o jsonpath='{.items[0].metadata.name}')"
	wait_for "firecracker-agent degraded log ($expected_reason) on $node" 90 bash -c \
		"kubectl -n '$NS' exec '$pod' -c firecracker-agent -- sh -c 'cat /var/log/fast-sandbox/* 2>/dev/null' | grep -Fq 'reason=$expected_reason'"
	logs="$(kubectl -n "$NS" exec "$pod" -c firecracker-agent -- sh -c 'cat /var/log/fast-sandbox/* 2>/dev/null' | grep -F 'volume store readiness check degraded' | tail -n 3 || true)"
	log "juicefs negative admission ($label) agent log: $logs"
	wait_for "node $node withdraws $VOLUME_STORE_READY_LABEL" 30 bash -c \
		"! kubectl get node '$node' -o json 2>/dev/null | jq -e --arg vs '$VOLUME_STORE_READY_LABEL' '(.metadata.labels[\$vs] == \"true\")' >/dev/null"
	pass "juicefs negative admission ($label): rejected fail-closed ($expected_reason) and $VOLUME_STORE_READY_LABEL not published"
}

verify_volume_store_juicefs_negative_admission() {
	local target_role="worker" target_node=""
	if [[ "$KIND_SINGLE" == "1" ]]; then
		target_role="control-plane"
		target_node="${KIND_CLUSTER}-control-plane"
	else
		target_node="${KIND_CLUSTER}-worker"
	fi
	log "juicefs negative admission suite on $target_node (role=$target_role)"
	volume_store_nfs4_pool_teardown_for_remount

	volume_store_juicefs_negative_mount_case "$target_role" "$target_node" "writeback=true" "0" "1" "JuiceFSWritebackEnabled"
	volume_store_juicefs_negative_mount_case "$target_role" "$target_node" "open-cache=5" "5" "0" "JuiceFSOpenCacheEnabled"

	# Restore valid JuiceFS mount before testing deliveryMode=csi-pvc on FUSE_SUPER_MAGIC.
	log "juicefs negative admission (csi-pvc): restoring valid mount on $target_role and setting FAST_SANDBOX_VOLUME_DELIVERY_MODE=csi-pvc"
	volume_store_juicefs_mount_node "$target_role" "0" "0"
	kubectl -n "$NS" set env daemonset/firecracker-runtime -c firecracker-agent \
		FAST_SANDBOX_VOLUME_DELIVERY_MODE=csi-pvc >/dev/null
	wait_for "firecracker-runtime DaemonSet rolled out with csi-pvc" 180 \
		kubectl -n "$NS" rollout status daemonset/firecracker-runtime --timeout=15s
	local pod logs
	pod="$(kubectl -n "$NS" get pods -l component=firecracker-runtime \
		--field-selector "spec.nodeName=$target_node" -o jsonpath='{.items[0].metadata.name}')"
	wait_for "firecracker-agent degraded log (FUSEOverCSIPVCRejected) on $target_node" 90 bash -c \
		"kubectl -n '$NS' exec '$pod' -c firecracker-agent -- sh -c 'cat /var/log/fast-sandbox/* 2>/dev/null' | grep -Fq 'reason=FUSEOverCSIPVCRejected'"
	logs="$(kubectl -n "$NS" exec "$pod" -c firecracker-agent -- sh -c 'cat /var/log/fast-sandbox/* 2>/dev/null' | grep -F 'volume store readiness check degraded' | tail -n 3 || true)"
	log "juicefs negative admission (csi-pvc) agent log: $logs"
	wait_for "node $target_node withdraws $VOLUME_STORE_READY_LABEL" 30 bash -c \
		"! kubectl get node '$target_node' -o json 2>/dev/null | jq -e --arg vs '$VOLUME_STORE_READY_LABEL' '(.metadata.labels[\$vs] == \"true\")' >/dev/null"
	pass "juicefs negative admission (csi-pvc): rejected fail-closed (FUSEOverCSIPVCRejected) and $VOLUME_STORE_READY_LABEL not published"

	# Restore deliveryMode=hostpath + pool so downstream workflow steps see a healthy stack.
	log "juicefs negative admission: restoring FAST_SANDBOX_VOLUME_DELIVERY_MODE=hostpath on firecracker-runtime"
	kubectl -n "$NS" set env daemonset/firecracker-runtime -c firecracker-agent \
		FAST_SANDBOX_VOLUME_DELIVERY_MODE=hostpath >/dev/null
	wait_for "firecracker-runtime DaemonSet restored to hostpath" 180 \
		kubectl -n "$NS" rollout status daemonset/firecracker-runtime --timeout=15s
	runtime_up
	pool_up
	pass "juicefs negative admission suite passed (writeback, open-cache>0, csi-pvc) and cluster restored"
}

run_volumes_e2e_juicefs() { # <native_tpl> <oci_tpl> <multinode>
	local native_template_id="$1" oci_template_id="$2" multinode="$3"
	log "sdk e2e (volumes, juicefs dual-instance): native=$native_template_id overlaybd=${oci_template_id:-disabled} legacy=$LEGACY_MMIO_TEMPLATE_ID multinode=$multinode -> tests/python/tests/test_fsb_volumes_e2e.py"
	(
		cd "$OSB_ROOT/tests/python" || die "tests/python not found under $OSB_ROOT"
		uv run pytest tests/test_fsb_volumes_e2e.py
	)
	pass "juicefs dual-instance full volumes E2E passed"

	verify_volume_store_juicefs_negative_admission
}

# Runs all three volumeStore backends (Tier 1 posix -> Tier 2 nfs4 4.0/4.1/4.2
# -> Tier 3 dual-instance juicefs) in-place on a single Kind cluster using
# per-node HostToContainer mount propagation.
run_volumes_e2e_all_matrix() { # <native_tpl> <oci_tpl> <shared_multinode>
	local native_template_id="$1" oci_template_id="$2" shared_multinode="$3" role

	# --- Leg 1/3: Tier 1 posix (already mounted at cluster up) ---
	log "volumes all-matrix [1/3]: Tier 1 posix (full suite)"
	export OPENSANDBOX_TEST_FSB_VOLUME_BACKEND="posix"
	export OPENSANDBOX_TEST_FSB_VOLUME_MULTINODE="0"
	(
		cd "$OSB_ROOT/tests/python" || die "tests/python not found under $OSB_ROOT"
		uv run pytest tests/test_fsb_volumes_e2e.py
	)
	pass "volumes all-matrix [1/3]: posix full volumes E2E passed"

	# --- Hot-switch posix -> nfs4 ---
	log "volumes all-matrix: hot-switching posix -> self-hosted nfs4"
	volume_store_nfs4_pool_teardown_for_remount
	while IFS= read -r role; do
		volume_store_nfs4_unmount_node "$role"
	done < <(volume_store_nfs4_roles)
	if [[ -d "$VOLUME_STORE_NFS_EXPORT_PATH" ]]; then
		sudo_ find "$VOLUME_STORE_NFS_EXPORT_PATH" -mindepth 1 -maxdepth 1 -exec rm -rf {} +
		sudo_ fstrim "$VOLUME_STORE_NFS_EXPORT_PATH" 2>/dev/null || true
	fi
	volume_store_nfs4_up
	volume_store_switch_runtime_driver "nfs4"

	# --- Leg 2/3: Tier 2 nfs4 (4.0 / 4.1 / 4.2 + negative admission) ---
	log "volumes all-matrix [2/3]: Tier 2 self-hosted nfs4 (full matrix + negative admission)"
	export OPENSANDBOX_TEST_FSB_VOLUME_BACKEND="nfs4"
	export OPENSANDBOX_TEST_FSB_VOLUME_MULTINODE="$shared_multinode"
	VOLUME_STORE_SKIP_RESTORE_POOL=1 \
		run_volumes_e2e_nfs4_matrix "$native_template_id" "$oci_template_id" "$shared_multinode"
	pass "volumes all-matrix [2/3]: nfs4 full volumes E2E + negative admission passed"

	# --- Hot-switch nfs4 -> juicefs ---
	log "volumes all-matrix: hot-switching self-hosted nfs4 -> dual-instance juicefs"
	volume_store_nfs4_pool_teardown_for_remount
	volume_store_nfs4_teardown_mounts_and_server
	volume_store_juicefs_bootstrap_up
	volume_store_switch_runtime_driver "juicefs"

	# --- Leg 3/3: Tier 3 dual-instance juicefs (+ negative admission + restore) ---
	log "volumes all-matrix [3/3]: Tier 3 dual-instance juicefs (full suite + negative admission)"
	export OPENSANDBOX_TEST_FSB_VOLUME_BACKEND="juicefs"
	export OPENSANDBOX_TEST_FSB_VOLUME_MULTINODE="$shared_multinode"
	run_volumes_e2e_juicefs "$native_template_id" "$oci_template_id" "$shared_multinode"
	pass "volumes all-matrix [3/3]: juicefs dual-instance full volumes E2E + negative admission passed"
}
