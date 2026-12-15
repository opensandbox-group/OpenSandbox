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

# Standalone Phase 0 PoC functional & small-file I/O benchmark probe for
# host-mounted JuiceFS (CE/EE) + Firecracker virtio-blk volumes (extends #2941
# verify/disk-hotplug.sh). Run as root after `integration-env.sh up` on a
# PCI-enabled fast-sandbox build (`--enable-pci`, guest kernel without `pci=off`).
#
# Modes:
#   1. Auto-bootstrap CE (default, JFS_EXTERNAL_MOUNT=""): launches an ephemeral
#      Redis container on loopback, formats a dedicated JuiceFS CE volume backed
#      by the environment's live RustFS S3 bucket (`--storage minio` for
#      path-style loopback addressing), and mounts isolated JuiceFS client
#      instances (distinct local caches) inside the target Fastlet mount
#      namespaces to exercise both single-node small-file I/O and zero-cache
#      cross-node handoff.
#   2. External / systemd host mount (JFS_EXTERNAL_MOUNT="/var/lib/fast-sandbox/juicefs"):
#      consumes an operator-managed CE or EE mount visible inside Fastlet
#      containers via HostToContainer mount propagation.

usage() {
	cat <<'EOF'
Usage: sudo -E ./scripts/fast-sandbox-env/verify/juicefs-virtioblk-poc.sh [-h|--help]

Standalone functional and small-file I/O benchmark probe for host-mounted
JuiceFS (CE/EE) + Firecracker virtio-blk volumes. Run as root after
`./scripts/fast-sandbox-env/integration-env.sh up` on a PCI-capable
fast-sandbox build (template without `pci=off`, launcher with `--enable-pci`).

Environment overrides:
  JFS_EXTERNAL_MOUNT      Consume an operator-mounted JuiceFS path inside Fastlet
                          instead of auto-bootstrapping CE against Redis + RustFS
  JFS_VERSION             JuiceFS CE release to download when absent (default: 1.3.0)
  JFS_BIN                 Path to a preinstalled `juicefs` binary
  JFS_BLOCK_SIZE_KIB      JuiceFS `--block-size` in KiB for auto-bootstrap (default: 4096)
  JFS_BUFFER_SIZE_MIB     JuiceFS `--buffer-size` in MiB (default: 512)
  JFS_CACHE_SIZE_MIB      JuiceFS `--cache-size` in MiB (default: 4096)
  JFS_ALLOW_UNSAFE_FLAGS  Set to 1 to bypass preflight rejection of Writeback/OpenCache
  POC_VOL_SIZE            Sparse ext4 volume image size (default: 4G)
  POC_SMALL_FILES         Number of small files per benchmark leg (default: 5000)
  POC_FILE_BYTES          Bytes per small file (default: 4096)
  POC_FSYNC_OPS           Explicit per-file fsync count per benchmark leg (default: 200)
  POC_HOT_UPGRADE_SECONDS Guest live-I/O duration across smooth remount (default: 6)
EOF
}

if (( $# > 0 )); then
	case "$1" in
		-h|--help)
			usage
			exit 0
			;;
		*)
			printf 'Unknown argument: %s\n\n' "$1" >&2
			usage >&2
			exit 2
			;;
	esac
fi

source "$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/lib.sh"

JFS_VERSION="${JFS_VERSION:-1.3.0}"
JFS_BIN="${JFS_BIN:-}"
JFS_EXTERNAL_MOUNT="${JFS_EXTERNAL_MOUNT:-}"
JFS_REDIS_PORT="${JFS_REDIS_PORT:-16379}"
JFS_REDIS_CONTAINER="${JFS_REDIS_CONTAINER:-fast-sandbox-poc-jfs-redis}"
JFS_BLOCK_SIZE_KIB="${JFS_BLOCK_SIZE_KIB:-4096}"
JFS_BUFFER_SIZE_MIB="${JFS_BUFFER_SIZE_MIB:-512}"
JFS_CACHE_SIZE_MIB="${JFS_CACHE_SIZE_MIB:-4096}"
JFS_STORAGE="${JFS_STORAGE:-minio}"
JFS_VOL_NAME="${JFS_VOL_NAME:-fsb-poc-vol}"
JFS_ALLOW_UNSAFE_FLAGS="${JFS_ALLOW_UNSAFE_FLAGS:-0}"

POC_VOL_SIZE="${POC_VOL_SIZE:-4G}"
POC_SMALL_FILES="${POC_SMALL_FILES:-5000}"
POC_FILE_BYTES="${POC_FILE_BYTES:-4096}"
POC_FSYNC_OPS="${POC_FSYNC_OPS:-200}"
POC_HOT_UPGRADE_SECONDS="${POC_HOT_UPGRADE_SECONDS:-6}"

POC_RUN_ID="$(date +%s)-$$"
POC_TMP="$(mktemp -d)"
POC_REPORT_JSON="$LOGS_DIR/juicefs-virtioblk-poc-${POC_RUN_ID}.json"
POC_REPORT_MD="$LOGS_DIR/juicefs-virtioblk-poc-${POC_RUN_ID}.md"

declare -a POC_SANDBOX_IDS=()
declare -a POC_NSENTER_JFS=()     # entries: "<pid>:<mount_path>"
declare -a POC_HOST_STAGE_DIRS=() # entries: "<host_stage_dir>"
declare -a POC_EXTRA_PIDS=()      # standalone Firecracker PIDs spawned in lifecycle probe
declare -a POC_NETNS_LIST=()      # temporary ip netns names created in lifecycle probe
POC_REDIS_STARTED=0
UPGRADE_IO_JSON="{}"
LIFECYCLE_JSON="{}"

cleanup() {
	local rc=$? idx entry pid path sid stage_dir xp ns_name
	trap - EXIT
	if (( rc != 0 )) && [[ -f "$POC_TMP/live-stream" ]]; then
		tail -n 12 "$POC_TMP/live-stream" >&2 || true
	fi
	if [[ -n "${LIVE_STREAM_PID:-}" ]]; then
		kill "$LIVE_STREAM_PID" 2>/dev/null || true
		wait "$LIVE_STREAM_PID" 2>/dev/null || true
	fi
	for xp in "${POC_EXTRA_PIDS[@]:-}"; do
		[[ -n "$xp" ]] || continue
		kill -9 "$xp" 2>/dev/null || true
		wait "$xp" 2>/dev/null || true
	done
	for ns_name in "${POC_NETNS_LIST[@]:-}"; do
		[[ -n "$ns_name" ]] || continue
		ip netns delete "$ns_name" 2>/dev/null || true
	done
	for sid in "${POC_SANDBOX_IDS[@]:-}"; do
		[[ -n "$sid" ]] || continue
		server_api DELETE "/sandboxes/$sid" >/dev/null 2>&1 || true
	done
	for sid in "${POC_SANDBOX_IDS[@]:-}"; do
		[[ -n "$sid" ]] || continue
		VERIFY_ID="$sid"
		for _ in $(seq 1 30); do
			verify_sandbox_gone && break
			sleep 1
		done
	done
	for (( idx=${#POC_NSENTER_JFS[@]}-1; idx>=0; idx-- )); do
		entry="${POC_NSENTER_JFS[$idx]}"
		pid="${entry%%:*}"
		path="${entry#*:}"
		if [[ -d "/proc/$pid" ]]; then
			nsenter -t "$pid" -m -p -- umount "$path" 2>/dev/null \
				|| nsenter -t "$pid" -m -p -- umount -l "$path" 2>/dev/null || true
		fi
	done
	pkill -f "poc-jfs-${POC_RUN_ID}" 2>/dev/null || true
	for stage_dir in "${POC_HOST_STAGE_DIRS[@]:-}"; do
		[[ -n "$stage_dir" ]] || continue
		umount -R -l "$stage_dir" 2>/dev/null || true
		rm -rf -- "$stage_dir" 2>/dev/null || true
	done
	if (( POC_REDIS_STARTED == 1 )); then
		docker rm -f "$JFS_REDIS_CONTAINER" >/dev/null 2>&1 || true
	fi
	rm -rf -- "$POC_TMP"
	exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

require_root_and_tools() {
	[[ "$(id -u)" == "0" ]] || die "run as root (sudo -E $0): nsenter and bind-mounts require CAP_SYS_ADMIN"
	require_live_stack
	require_template_id
	local tool
	for tool in mkfs.ext4 tune2fs e2fsck debugfs python3 nsenter flock jq curl; do
		command -v "$tool" >/dev/null 2>&1 || die "missing host tool '$tool' (install e2fsprogs, util-linux, python3, jq)"
	done
}

ensure_juicefs_cli() {
	if [[ -n "$JFS_EXTERNAL_MOUNT" ]]; then
		return 0
	fi
	if [[ -n "$JFS_BIN" ]]; then
		[[ -x "$JFS_BIN" ]] || die "JFS_BIN=$JFS_BIN is not executable"
		return 0
	fi
	if command -v juicefs >/dev/null 2>&1; then
		JFS_BIN="$(command -v juicefs)"
		return 0
	fi
	local cached="$WORK/tools/bin/juicefs"
	if [[ -x "$cached" ]]; then
		JFS_BIN="$cached"
		return 0
	fi
	[[ "$SKIP_TOOL_INSTALL" != "1" ]] || die "juicefs binary missing and SKIP_TOOL_INSTALL=1; set JFS_BIN"
	local arch
	case "$(uname -m)" in
		x86_64|amd64) arch="amd64" ;;
		aarch64|arm64) arch="arm64" ;;
		*) die "unsupported host architecture $(uname -m) for automatic juicefs download" ;;
	esac
	local url="https://github.com/juicedata/juicefs/releases/download/v${JFS_VERSION}/juicefs-${JFS_VERSION}-linux-${arch}.tar.gz"
	log "downloading JuiceFS CE v${JFS_VERSION} (${arch}) -> $cached"
	mkdir -p "$WORK/tools/bin"
	curl -fL --retry 3 -o "$POC_TMP/jfs.tgz" "$url" \
		|| die "failed to download JuiceFS CE from $url (pre-install juicefs or set JFS_BIN)"
	tar -xzf "$POC_TMP/jfs.tgz" -C "$POC_TMP" juicefs
	install -m 0755 "$POC_TMP/juicefs" "$cached"
	JFS_BIN="$cached"
	log "juicefs ready: $("$JFS_BIN" --version 2>&1 | head -n1)"
}

bootstrap_poc_backend() {
	[[ -z "$JFS_EXTERNAL_MOUNT" ]] || return 0
	ensure_image "$REDIS_IMAGE"
	docker rm -f "$JFS_REDIS_CONTAINER" >/dev/null 2>&1 || true
	docker run -d --name "$JFS_REDIS_CONTAINER" \
		-p "127.0.0.1:${JFS_REDIS_PORT}:6379" \
		"$REDIS_IMAGE" redis-server --appendonly yes --save "" >/dev/null \
		|| die "failed to start PoC Redis on 127.0.0.1:${JFS_REDIS_PORT}"
	POC_REDIS_STARTED=1
	local attempt
	for attempt in $(seq 1 25); do
		if docker exec "$JFS_REDIS_CONTAINER" redis-cli ping 2>/dev/null | grep -qx PONG; then
			break
		fi
		sleep 0.2
	done
	docker exec "$JFS_REDIS_CONTAINER" redis-cli ping 2>/dev/null | grep -qx PONG \
		|| die "PoC Redis did not become ready"

	JFS_META_URL="redis://127.0.0.1:${JFS_REDIS_PORT}/1"
	# --storage minio forces path-style S3 addressing against loopback RustFS so
	# virtual-hosted bucket DNS (<bucket>.127.0.0.1) is never attempted.
	local s3_bucket="http://127.0.0.1:${RUSTFS_PORT}/${RUSTFS_BUCKET}"
	ACCESS_KEY="$RUSTFS_AK" SECRET_KEY="$RUSTFS_SK" \
		"$JFS_BIN" format \
		--storage "$JFS_STORAGE" \
		--bucket "$s3_bucket" \
		--access-key "$RUSTFS_AK" \
		--secret-key "$RUSTFS_SK" \
		--block-size "$JFS_BLOCK_SIZE_KIB" \
		--compress lz4 \
		"$JFS_META_URL" "$JFS_VOL_NAME" >/dev/null 2>&1 \
		|| die "juicefs format failed against $JFS_META_URL and $s3_bucket"
	pass "formatted JuiceFS CE ($JFS_VOL_NAME, block-size=${JFS_BLOCK_SIZE_KIB}KiB, meta=$JFS_META_URL, s3=$s3_bucket)"
}

# Resolve a running sandbox's host jail path, its owning fastlet host PID, and
# its jailed Firecracker VMM host PID. Kind's default extraMounts are rprivate,
# so post-boot mounts performed on the host would not reach Fastlet or the VMM;
# entering Fastlet's mount+PID namespaces (`nsenter -t $fastlet_pid -m -p`) and
# injecting volume fds into the VMM's mount namespace works identically on Kind
# and bare-metal clusters.
resolve_sandbox_runtime_context() { # <sandbox_id> -> sets CTX_UID CTX_ROLE CTX_HOST_JAIL CTX_FASTLET_PID CTX_FC_PID
	local sid="$1" uid role cand p found_pid="" ns_jail
	uid="$(kubectl -n "$RESOURCE_NS" get sandbox "$sid" -o jsonpath='{.metadata.uid}')"
	[[ "$uid" =~ ^[0-9a-f-]{36}$ ]] || die "unexpected Kubernetes sandbox UID for $sid: $uid"

	local -a host_jails=() roles=()
	for role in control-plane worker ""; do
		if [[ -n "$role" ]]; then
			cand="${XFS_MOUNT_POINT:-/var/lib/fast-sandbox}/$role/firecracker/jails/firecracker/${uid:0:32}/root"
		else
			cand="${XFS_MOUNT_POINT:-/var/lib/fast-sandbox}/firecracker/jails/firecracker/${uid:0:32}/root"
		fi
		if [[ -S "$cand/api.sock" ]] && [[ -f "$cand/fast-sandbox.json" ]] \
			&& jq -e --arg uid "$uid" --arg id "$sid" --arg ns "$RESOURCE_NS" \
				'.uid == $uid and .name == $id and .namespace == $ns' "$cand/fast-sandbox.json" >/dev/null 2>&1; then
			host_jails+=("$cand")
			roles+=("$role")
		fi
	done
	(( ${#host_jails[@]} == 1 )) || die "expected 1 live jail for $RESOURCE_NS/$sid ($uid), found ${#host_jails[@]}"

	CTX_UID="$uid"
	CTX_ROLE="${roles[0]}"
	CTX_HOST_JAIL="${host_jails[0]}"
	ns_jail="/var/lib/fast-sandbox/firecracker/jails/firecracker/${uid:0:32}/root"

	for p in /proc/[0-9]*; do
		p="${p#/proc/}"
		[[ "$(cat "/proc/$p/comm" 2>/dev/null || true)" == "fastlet" ]] || continue
		if [[ -f "/proc/$p/root${ns_jail}/fast-sandbox.json" ]] \
			&& jq -e --arg uid "$uid" '.uid == $uid' "/proc/$p/root${ns_jail}/fast-sandbox.json" >/dev/null 2>&1; then
			found_pid="$p"
			break
		fi
	done
	[[ -n "$found_pid" ]] || die "could not locate host PID of fastlet owning $sid ($uid)"
	CTX_FASTLET_PID="$found_pid"

	local jail_dev_ino found_fc="" cmdline
	jail_dev_ino="$(stat -Lc '%d:%i' "$CTX_HOST_JAIL")"
	for p in /proc/[0-9]*; do
		p="${p#/proc/}"
		cmdline="$( (tr '\0' ' ' < "/proc/$p/cmdline") 2>/dev/null || true )"
		[[ "$cmdline" == *"--id ${uid:0:32}"* && "$cmdline" == *"--api-sock"* ]] || continue
		if [[ "$(stat -Lc '%d:%i' "/proc/$p/root" 2>/dev/null || true)" == "$jail_dev_ino" ]]; then
			found_fc="$p"
			break
		fi
	done
	[[ -n "$found_fc" ]] || die "could not locate host PID of jailed firecracker owning $sid ($uid)"
	CTX_FC_PID="$found_fc"
}

# Mount an isolated JuiceFS client instance inside a fastlet's mount+PID
# namespaces while retaining the host network namespace (so 127.0.0.1
# Redis/RustFS stay reachable without container DNS).
# Must be called directly in the parent shell (never inside `$(...)`) so
# cleanup tracking arrays (`POC_HOST_STAGE_DIRS`, `POC_NSENTER_JFS`) persist;
# writes the resolved in-namespace mountpoint to `ENSURED_JFS_MNT`.
ENSURED_JFS_MNT=""
ensure_jfs_mounted_in_fastlet() { # <fastlet_pid> <host_stateroot_base> <instance_tag> -> sets ENSURED_JFS_MNT
	local fpid="$1" host_base="$2" tag="$3"
	if [[ -n "$JFS_EXTERNAL_MOUNT" ]]; then
		ENSURED_JFS_MNT="$JFS_EXTERNAL_MOUNT"
		return 0
	fi
	local ns_base="/var/lib/fast-sandbox/firecracker/poc-jfs-${POC_RUN_ID}-${tag}"
	local host_stage="${host_base}/poc-jfs-${POC_RUN_ID}-${tag}"
	POC_HOST_STAGE_DIRS+=("$host_stage")
	mkdir -p "$host_stage/bin" "$host_stage/mnt" "$host_stage/cache"
	install -m 0755 "$JFS_BIN" "$host_stage/bin/juicefs"

	# Native-lane Fastlets (OCI_STACK=0) do not bind host /dev; create /dev/fuse
	# idempotently inside the privileged Fastlet namespace before mounting FUSE.
	nsenter -t "$fpid" -m -p -- sh -ec '
		[ -c /dev/fuse ] || mknod -m 0666 /dev/fuse c 10 229
	'
	if ! nsenter -t "$fpid" -m -p -- findmnt -rn -M "$ns_base/mnt" >/dev/null 2>&1; then
		# Enter both mount (-m) and PID (-p) namespaces (keeping host netns so
		# 127.0.0.1 Redis/RustFS stay reachable): Fastlet's /proc belongs to its
		# container PID namespace, and `juicefs mount -d` resolves /proc/self/exe.
		nsenter -t "$fpid" -m -p -- "$ns_base/bin/juicefs" mount -d \
			--cache-dir="$ns_base/cache" \
			--cache-size="$JFS_CACHE_SIZE_MIB" \
			--free-space-ratio=0.15 \
			--buffer-size="$JFS_BUFFER_SIZE_MIB" \
			--max-uploads=32 \
			--prefetch=1 \
			--open-cache=0 \
			--attr-cache=1 \
			--entry-cache=1 \
			--heartbeat=12 \
			--no-usage-report \
			-o allow_other \
			"$JFS_META_URL" "$ns_base/mnt" >/dev/null \
			|| die "juicefs mount ($tag) failed inside fastlet pid=$fpid"
		POC_NSENTER_JFS+=("${fpid}:${ns_base}/mnt")
	fi
	ENSURED_JFS_MNT="$ns_base/mnt"
}

# Consumer contract preflight check (mirrors proposed hostready CheckJuiceFSMount):
# verifies FUSE magic, distinct st_dev from parent (never writing to root disk),
# and inspects JuiceFS virtual `.config` for dangerous cross-node flags.
# Runs on host python3 via /proc/<fastlet_pid>/root (fastlet image omits python3).
verify_jfs_consumer_contract() { # <fastlet_pid> <ns_mount_path>
	local fpid="$1" mp="$2"
	python3 - "$fpid" "$mp" "$JFS_ALLOW_UNSAFE_FLAGS" <<'PY'
import json, os, sys

fpid, mp, allow_unsafe = sys.argv[1], sys.argv[2], sys.argv[3] == "1"
host_mp = f"/proc/{fpid}/root{mp}"
parent_ns = os.path.dirname(mp.rstrip("/")) or "/"
host_parent = f"/proc/{fpid}/root{parent_ns}"

st_mp = os.stat(host_mp)
st_parent = os.stat(host_parent)
if st_mp.st_dev == st_parent.st_dev:
    raise SystemExit(f"FATAL: {mp} shares st_dev with parent (not an active mountpoint)")

with open(f"/proc/{fpid}/mountinfo", "r", encoding="utf-8") as f:
    entries = [line.split() for line in f if f" {mp} " in line]
if not entries:
    raise SystemExit(f"FATAL: {mp} absent from /proc/{fpid}/mountinfo")
fstype = entries[0][entries[0].index("-") + 1]
if not fstype.startswith("fuse"):
    raise SystemExit(f"FATAL: expected fuse fstype on {mp}, got {fstype}")

cfg_path = None
for cand in (".jfs.config", ".config"):
    p = os.path.join(host_mp, cand)
    if os.path.exists(p):
        cfg_path = p
        break
if cfg_path:
    with open(cfg_path, "r", encoding="utf-8") as f:
        raw = f.read()
    cfg = json.loads(raw)

    def parse_duration_seconds(val):
        if val is None or val is False:
            return 0.0
        if isinstance(val, (int, float)):
            return float(val)
        s = str(val).strip()
        if not s or s in ("0", "0s", "0ms", "0us", "0ns"):
            return 0.0
        for suffix, mult in (("ns", 1e-9), ("us", 1e-6), ("µs", 1e-6), ("ms", 1e-3), ("s", 1.0), ("m", 60.0), ("h", 3600.0)):
            if s.endswith(suffix):
                return float(s[:-len(suffix)]) * mult
        return float(s)

    # JuiceFS CE serializes `vfs.Config` with nested `Chunk.Writeback` and
    # `Meta.OpenCache` fields; check nested paths first with top-level fallback.
    chunk_cfg = cfg.get("Chunk") if isinstance(cfg.get("Chunk"), dict) else {}
    meta_cfg = cfg.get("Meta") if isinstance(cfg.get("Meta"), dict) else {}
    wb_raw = chunk_cfg["Writeback"] if "Writeback" in chunk_cfg else cfg.get("Writeback")
    oc_raw = meta_cfg["OpenCache"] if "OpenCache" in meta_cfg else cfg.get("OpenCache")
    wb = bool(wb_raw)
    open_cache = parse_duration_seconds(oc_raw)
    if (wb or open_cache > 0) and not allow_unsafe:
        raise SystemExit(
            f"FATAL: JuiceFS consumer contract violated on {mp}: "
            f"Writeback={wb} (must be false), OpenCache={open_cache} (must be 0 on CE)"
        )
print(f"contract_ok fstype={fstype} st_dev={st_mp.st_dev} cfg={os.path.basename(cfg_path or 'none')}")
PY
}

# Resolve the serving JuiceFS daemon PID for a mountpoint (reads `.jfs.config` /
# `.config` `Pid`, with host `/proc/*/exe` fallback matching `<ns_base>/bin/juicefs`).
resolve_jfs_daemon_pid() { # <fastlet_pid> <ns_base_dir>
	local fpid="$1" ns_base="$2"
	python3 - "$fpid" "$ns_base" <<'PY'
import glob, json, os, sys

fpid, ns_base = sys.argv[1], sys.argv[2]
host_mp = f"/proc/{fpid}/root{ns_base}/mnt"
for cand in (".jfs.config", ".config"):
    p = os.path.join(host_mp, cand)
    if os.path.exists(p):
        try:
            cfg = json.loads(open(p, "r", encoding="utf-8").read())
            pid = cfg.get("Pid") or cfg.get("PID")
            if pid:
                print(int(pid))
                raise SystemExit(0)
        except Exception:
            pass

target_exe = os.path.basename(ns_base) + "/bin/juicefs"
matches = []
for entry in glob.glob("/proc/[0-9]*/exe"):
    try:
        link = os.readlink(entry)
    except OSError:
        continue
    if target_exe in link:
        matches.append(int(entry.split("/")[2]))
if matches:
    print(max(matches))
PY
}

# Snapshot JuiceFS `.jfs.stats` / `.stats` counters so each stage reports exact
# FUSE ops, Metadata Engine transactions, and Object Storage PUT deltas across
# CE v1.1, CE v1.2+/v1.3+ (`--prefix-internal` default), and EE.
read_jfs_stats_json() { # <fastlet_pid> <ns_mount_path>
	local fpid="$1" mp="$2"
	python3 - "/proc/${fpid}/root${mp}" <<'PY'
import json, os, sys

out = {}
raw_lines = []
for cand in (".jfs.stats", ".stats"):
    stats_file = os.path.join(sys.argv[1], cand)
    try:
        with open(stats_file, "r", encoding="utf-8") as f:
            raw_lines = f.readlines()
        if raw_lines:
            break
    except OSError:
        continue

fuse_sum = 0.0
meta_txn_sum = 0.0
meta_ops_sum = 0.0
put_sum = 0.0

for line in raw_lines:
    s = line.strip()
    if not s or s.startswith("#"):
        continue
    parts = s.split()
    if len(parts) < 2:
        continue
    k = parts[0].rstrip(":")
    try:
        v = float(parts[-1])
    except ValueError:
        continue
    out[k] = v
    kl = k.lower()
    if k in ("fuse.ops", "fuse_ops") or ("fuse_ops" in kl and (kl.endswith("_total") or kl.endswith("_count") or "}" in kl) and "_sum" not in kl and "_bucket" not in kl):
        fuse_sum += v
    if k in ("meta.txn", "meta_txn") or ("meta_txn" in kl and (kl.endswith("_total") or kl.endswith("_count") or "}" in kl) and "_sum" not in kl and "_bucket" not in kl):
        meta_txn_sum += v
    elif k in ("meta.ops", "meta_ops") or ("meta_ops" in kl and (kl.endswith("_total") or kl.endswith("_count") or "}" in kl) and "_sum" not in kl and "_bucket" not in kl):
        meta_ops_sum += v
    if k in ("object.put_c", "object.req_put", "object_request_put") or (
        "object_request" in kl and "error" not in kl and "data_bytes" not in kl and "put" in kl
        and (kl.endswith("_total") or kl.endswith("_count") or "}" in kl or kl.endswith("_put"))
        and "_sum" not in kl and "_bucket" not in kl
    ):
        put_sum += v

if fuse_sum > 0:
    out["_canon_fuse_ops"] = fuse_sum
if meta_txn_sum > 0 or meta_ops_sum > 0:
    out["_canon_meta_txns"] = meta_txn_sum if meta_txn_sum > 0 else meta_ops_sum
if put_sum > 0:
    out["_canon_s3_puts"] = put_sum

print(json.dumps(out))
PY
}

stats_delta_any() { # <before_json> <after_json> <comma_separated_keys>
	python3 - "$1" "$2" "$3" <<'PY'
import json, sys
b, a = json.loads(sys.argv[1]), json.loads(sys.argv[2])
keys = [k.strip() for k in sys.argv[3].split(",") if k.strip()]
for key in keys:
    if key in a or key in b:
        val = float(a.get(key, 0.0)) - float(b.get(key, 0.0))
        print(int(round(max(val, 0.0))))
        raise SystemExit(0)
print(0)
PY
}

guest_run() { # <sandbox_id> <cmd...>
	local sid="$1"
	shift
	osb_api command run "$sid" -- "$@"
}

# Generic Firecracker Unix-socket API caller (compatible with curl 7.61+).
fc_api_call() { # <host_jail_dir> <method> <path> [json_payload]
	local jail_dir="$1" method="$2" api_path="$3" payload="${4:-}" resp code body
	if [[ -n "$payload" ]]; then
		resp="$(cd "$jail_dir" && curl -sS --max-time 30 --unix-socket api.sock \
			-w $'\n%{http_code}' -X "$method" -H 'Content-Type: application/json' \
			-d "$payload" "http://localhost${api_path}")" \
			|| die "Firecracker API socket request $method $api_path failed"
	else
		resp="$(cd "$jail_dir" && curl -sS --max-time 30 --unix-socket api.sock \
			-w $'\n%{http_code}' -X "$method" "http://localhost${api_path}")" \
			|| die "Firecracker API socket request $method $api_path failed"
	fi
	code="${resp##*$'\n'}"
	body="${resp%$'\n'*}"
	if [[ ! "$code" =~ ^2[0-9][0-9]$ ]]; then
		[[ -f "$jail_dir/fc-resume.log" ]] && tail -n 30 "$jail_dir/fc-resume.log" >&2 || true
		die "Firecracker $method $api_path failed (HTTP $code): $body"
	fi
	printf '%s' "$body"
}

# Portable Firecracker Unix-socket PUT /drives/<id> helper (compatible with
# RHEL8 / Alibaba Cloud Linux curl 7.61 which predates --fail-with-body).
fc_put_drive() { # <host_jail_dir> <drive_id> <json_payload>
	local jail_dir="$1" drive_id="$2" payload="$3"
	fc_api_call "$jail_dir" PUT "/drives/$drive_id" "$payload" >/dev/null
}

# Pure byte-level ext4 primary superblock UUIDv5 + CRC32C stamper (mirrors
# OSEP-0037 Go stamper: verifies 0xEF53 at +0x38 and INCOMPAT_CSUM_SEED 0x2000
# at +0x60 so s_checksum_seed at +0x270 anchors group descriptors, overwrites
# 16-byte s_uuid at +0x68, and recomputes raw Linux ext4 Castagnoli CRC-32C at
# +0x3FC without post-XOR inversion). Prints elapsed milliseconds.
stamp_ext4_uuid_raw() { # <host_img_path> <uuid_str>
	python3 - "$1" "$2" <<'PY'
import os, sys, time, uuid

img_path, uuid_str = sys.argv[1], sys.argv[2]
u_bytes = uuid.UUID(uuid_str).bytes

# Reflected Castagnoli CRC-32C polynomial 0x82F63B78 (Linux ext4 uses seed ~0
# and NO final bitwise inversion, equivalent to ^crc32.Checksum in Go).
tbl = []
for i in range(256):
    c = i
    for _ in range(8):
        c = (c >> 1) ^ 0x82F63B78 if (c & 1) else (c >> 1)
    tbl.append(c)

def ext4_crc32c(buf):
    crc = 0xFFFFFFFF
    for b in buf:
        crc = tbl[(crc ^ b) & 0xFF] ^ (crc >> 8)
    return crc & 0xFFFFFFFF

t0 = time.perf_counter()
fd = os.open(img_path, os.O_RDWR)
try:
    sb = bytearray(os.pread(fd, 1024, 1024))
    if len(sb) != 1024:
        raise SystemExit(f"short superblock read ({len(sb)}B)")
    magic = int.from_bytes(sb[0x38:0x3A], "little")
    if magic != 0xEF53:
        raise SystemExit(f"bad ext4 magic 0x{magic:04x}")
    incompat = int.from_bytes(sb[0x60:0x64], "little")
    ro_compat = int.from_bytes(sb[0x64:0x68], "little")
    if not (incompat & 0x2000):
        raise SystemExit("EXT4_FEATURE_INCOMPAT_CSUM_SEED (0x2000) missing on seed image")
    sb[0x68:0x78] = u_bytes
    if ro_compat & 0x0400:
        csum = ext4_crc32c(memoryview(sb)[:0x3FC])
        sb[0x3FC:0x400] = csum.to_bytes(4, "little")
    os.pwrite(fd, bytes(sb), 1024)
    os.fdatasync(fd)
finally:
    os.close(fd)
print(f"{(time.perf_counter() - t0) * 1000.0:.2f}")
PY
}

# Zero-copy JuiceFS ROW clone via Linux copy_file_range(2) (stdlib on Python
# 3.8+, glibc ctypes fallback on RHEL8 / Alibaba Cloud Linux Python 3.6).
jfs_clone_file() { # <fastlet_pid> <ns_src_path> <ns_dst_path>
	local fpid="$1" src="$2" dst="$3"
	python3 - "/proc/${fpid}/root${src}" "/proc/${fpid}/root${dst}" <<'PY'
import ctypes, os, sys

if hasattr(os, "copy_file_range"):
    def cfr(sfd, dfd, count):
        return os.copy_file_range(sfd, dfd, count)
else:
    libc = ctypes.CDLL("libc.so.6", use_errno=True)
    _cfr = libc.copy_file_range
    _cfr.argtypes = [ctypes.c_int, ctypes.c_void_p, ctypes.c_int, ctypes.c_void_p, ctypes.c_size_t, ctypes.c_uint]
    _cfr.restype = ctypes.c_ssize_t
    def cfr(sfd, dfd, count):
        n = _cfr(sfd, None, dfd, None, count, 0)
        if n < 0:
            err = ctypes.get_errno()
            raise OSError(err, os.strerror(err))
        return int(n)

src, dst = sys.argv[1], sys.argv[2]
size = os.stat(src).st_size
sfd = os.open(src, os.O_RDONLY)
dfd = os.open(dst, os.O_CREAT | os.O_WRONLY | os.O_TRUNC, 0o640)
try:
    off = 0
    while off < size:
        copied = cfr(sfd, dfd, min(size - off, 1 << 30))
        if copied == 0:
            raise RuntimeError(f"copy_file_range returned 0 at offset {off}")
        off += copied
    os.fdatasync(dfd)
finally:
    os.close(dfd)
    os.close(sfd)
PY
}

# Inject a file bind-mount from Fastlet's JuiceFS mount directly into a running
# jailed Firecracker VMM's private mount namespace via Linux 5.2+ open_tree(2)
# + setns(CLONE_NEWNS) + move_mount(2). Firecracker's jailer calls
# unshare(CLONE_NEWNS) + pivot_root at VM launch, so post-launch mounts inside
# Fastlet's rprivate mount namespace do not propagate into an already-running
# jail; attaching directly into the jail mount namespace also guarantees kernel
# auto-unmount as soon as the VMM process exits (zero EBUSY on removeJailRootDir).
bind_into_fc_jail() { # <fastlet_pid> <fc_pid> <ns_src_path> <host_jail_dir> <target_filename> <read_only:0|1>
	local fpid="$1" fc_pid="$2" ns_src="$3" host_jail="$4" target_name="$5" ro="$6"
	python3 - "$fpid" "$fc_pid" "$ns_src" "$host_jail" "$target_name" "$ro" <<'PY'
import ctypes, os, sys

fpid, fc_pid, ns_src, host_jail, target_name, ro = (
    sys.argv[1], sys.argv[2], sys.argv[3], sys.argv[4], sys.argv[5], sys.argv[6] == "1"
)
os.makedirs(os.path.join(host_jail, "volumes"), exist_ok=True)
dst_host_stub = os.path.join(host_jail, "volumes", target_name)
if not os.path.exists(dst_host_stub):
    open(dst_host_stub, "wb").close()

libc = ctypes.CDLL("libc.so.6", use_errno=True)
syscall = libc.syscall
syscall.restype = ctypes.c_long
libc.setns.argtypes = [ctypes.c_int, ctypes.c_int]
libc.setns.restype = ctypes.c_int
libc.mount.argtypes = [ctypes.c_char_p, ctypes.c_char_p, ctypes.c_char_p, ctypes.c_ulong, ctypes.c_void_p]
libc.mount.restype = ctypes.c_int

SYS_open_tree = 428
SYS_move_mount = 429
AT_FDCWD = -100
OPEN_TREE_CLONE = 1
O_CLOEXEC = 0o2000000
MOVE_MOUNT_F_EMPTY_PATH = 0x4
CLONE_NEWNS = 0x00020000
MS_RDONLY, MS_REMOUNT, MS_BIND = 1, 32, 4096

pid = os.fork()
if pid == 0:
    try:
        fastlet_ns_fd = os.open(f"/proc/{fpid}/ns/mnt", os.O_RDONLY)
        fc_ns_fd = os.open(f"/proc/{fc_pid}/ns/mnt", os.O_RDONLY)
        fc_root_fd = os.open(f"/proc/{fc_pid}/root", os.O_RDONLY | os.O_DIRECTORY)

        # Enter Fastlet's mount namespace first so check_mnt() in do_open_tree()
        # sees path.mnt->mnt_ns == current->nsproxy->mnt_ns.
        if libc.setns(fastlet_ns_fd, CLONE_NEWNS) != 0:
            err = ctypes.get_errno()
            raise OSError(err, f"setns(/proc/{fpid}/ns/mnt): {os.strerror(err)}")
        os.close(fastlet_ns_fd)

        tree_fd = syscall(
            ctypes.c_long(SYS_open_tree),
            ctypes.c_int(AT_FDCWD),
            ctypes.c_char_p(ns_src.encode()),
            ctypes.c_uint(OPEN_TREE_CLONE | O_CLOEXEC),
        )
        if tree_fd < 0:
            err = ctypes.get_errno()
            raise OSError(err, f"open_tree({ns_src}): {os.strerror(err)}")

        # Hop into the jailed Firecracker VMM's mount namespace and attach the
        # detached mount tree relative to fc_root_fd (works for both pivot_root
        # and chroot jailers).
        if libc.setns(fc_ns_fd, CLONE_NEWNS) != 0:
            err = ctypes.get_errno()
            raise OSError(err, f"setns(/proc/{fc_pid}/ns/mnt): {os.strerror(err)}")
        os.close(fc_ns_fd)

        rel_dst = f"volumes/{target_name}".encode()
        rc = syscall(
            ctypes.c_long(SYS_move_mount),
            ctypes.c_int(tree_fd),
            ctypes.c_char_p(b""),
            ctypes.c_int(fc_root_fd),
            ctypes.c_char_p(rel_dst),
            ctypes.c_uint(MOVE_MOUNT_F_EMPTY_PATH),
        )
        if rc != 0:
            err = ctypes.get_errno()
            raise OSError(err, f"move_mount({rel_dst!r}): {os.strerror(err)}")
        os.close(tree_fd)

        if ro:
            os.fchdir(fc_root_fd)
            if libc.mount(None, rel_dst, None, MS_BIND | MS_REMOUNT | MS_RDONLY, None) != 0:
                err = ctypes.get_errno()
                raise OSError(err, f"remount MS_RDONLY({rel_dst!r}): {os.strerror(err)}")
        os.close(fc_root_fd)
        os._exit(0)
    except Exception as exc:
        sys.stderr.write(f"bind_into_fc_jail error: {exc}\n")
        sys.stderr.flush()
        os._exit(1)

_, status = os.waitpid(pid, 0)
if status != 0:
    raise SystemExit(f"bind_into_fc_jail failed (wait status={status})")

st = os.stat(f"/proc/{fc_pid}/root/volumes/{target_name}")
if st.st_size <= 0:
    raise SystemExit(f"expected non-zero volume inside firecracker pid={fc_pid}, got size={st.st_size}")
PY
}

assert_guest_pci_capable() { # <sandbox_id>
	guest_run "$1" sh -ceu '
		case " $(cat /proc/cmdline) " in
			*" pci=off "*)
				echo "Template disabled guest PCI (pci=off). Build template & run launcher with --enable-pci (#2941)." >&2
				exit 1
				;;
		esac
		test -w /sys/bus/pci/rescan || { echo "guest /sys/bus/pci/rescan unavailable" >&2; exit 1; }
		command -v python3 >/dev/null || { echo "python3 missing in guest image" >&2; exit 1; }
	'
}

# Pure-Python in-guest PCI rescan + raw ext4 superblock UUID matcher (offset
# 0x438 magic 0xEF53, offset 0x468 16-byte s_uuid). Proves execd can match
# multi-volume /dev/vd[b-z] deterministically without requiring `blkid`.
GUEST_MOUNT_BY_UUID_PY='
import glob, os, stat, subprocess, sys, time, uuid

expected_uuid, mount_path, sub_path, ro = sys.argv[1].lower(), sys.argv[2], sys.argv[3], sys.argv[4] == "1"
t0 = time.perf_counter()

with open("/sys/bus/pci/rescan", "w", encoding="utf-8") as f:
    f.write("1\n")

matched_dev = None
seen_diag = []
for _ in range(80):
    for sys_bd in sorted(glob.glob("/sys/block/vd[b-z]")):
        dev_path = "/dev/" + os.path.basename(sys_bd)
        if not os.path.exists(dev_path):
            maj, min_ = map(int, open(os.path.join(sys_bd, "dev")).read().strip().split(":"))
            os.mknod(dev_path, 0o660 | stat.S_IFBLK, os.makedev(maj, min_))
    seen_diag = []
    for dev in sorted(glob.glob("/dev/vd[b-z]")):
        try:
            with open(dev, "rb") as bf:
                bf.seek(1024)
                sb = bf.read(256)
            if len(sb) < 0x78:
                seen_diag.append(f"{dev}:short({len(sb)}B)")
                continue
            magic = int.from_bytes(sb[0x38:0x3A], "little")
            if magic != 0xEF53:
                seen_diag.append(f"{dev}:magic({hex(magic)})")
                continue
            dev_uuid = str(uuid.UUID(bytes=sb[0x68:0x78])).lower()
            seen_diag.append(f"{dev}:uuid({dev_uuid})")
            if dev_uuid == expected_uuid:
                matched_dev = dev
                break
        except OSError as exc:
            seen_diag.append(f"{dev}:err({exc})")
            continue
    if matched_dev:
        break
    time.sleep(0.025)

if not matched_dev:
    raise SystemExit(f"volume UUID {expected_uuid} not found on /dev/vd[b-z] after PCI rescan (seen={seen_diag})")

staging = f"/.opensandbox/volumes/{expected_uuid}"
os.makedirs(staging, exist_ok=True)
opts = "ro,noload,noatime,nodiratime" if ro else "rw,noatime,nodiratime,commit=30"
subprocess.run(["mount", "-t", "ext4", "-o", opts, matched_dev, staging], check=True)

os.makedirs(mount_path, exist_ok=True)
if sub_path:
    clean_sub = os.path.normpath("/" + sub_path).lstrip("/")
    target_sub = os.path.realpath(os.path.join(staging, clean_sub))
    staging_real = os.path.realpath(staging)
    if target_sub != staging_real and not target_sub.startswith(staging_real + "/"):
        subprocess.run(["umount", staging], check=False)
        raise SystemExit(f"subPath symlink escape rejected: {sub_path}")
    if not ro:
        os.makedirs(target_sub, exist_ok=True)
    subprocess.run(["mount", "--bind", target_sub, mount_path], check=True)
else:
    subprocess.run(["mount", "--bind", staging, mount_path], check=True)

if ro:
    subprocess.run(["mount", "-o", "remount,bind,ro", mount_path], check=True)
else:
    with open(os.path.join(mount_path, ".volume-ready"), "wb") as rf:
        rf.write(expected_uuid.encode() + b"\n")

elapsed_ms = (time.perf_counter() - t0) * 1000.0
print(f"dev={matched_dev} guest_mount_ms={elapsed_ms:.2f}")
'

mount_guest_volume_by_uuid() { # <sandbox_id> <expected_uuid> <mount_path> <sub_path> <read_only:0|1>
	local sid="$1" expected_uuid="$2" mount_path="$3" sub_path="$4" ro="$5"
	guest_run "$sid" python3 -c "$GUEST_MOUNT_BY_UUID_PY" "$expected_uuid" "$mount_path" "$sub_path" "$ro"
}

# Run the identical small-file micro-benchmark inside either a host POSIX path
# or a guest virtio-blk mount path. Outputs single-line JSON metrics.
SMALL_FILE_BENCH_PY='
import hashlib, json, os, sys, time

root, n_files, file_bytes, n_fsync = sys.argv[1], int(sys.argv[2]), int(sys.argv[3]), int(sys.argv[4])
bench_dir = os.path.join(root, "bench-small")
fsync_dir = os.path.join(root, "bench-fsync")
os.makedirs(bench_dir, exist_ok=True)
os.makedirs(fsync_dir, exist_ok=True)

payload_tail = b"x" * max(file_bytes - 32, 0)

# 1. Bulk small-file create + write
t0 = time.perf_counter()
for i in range(n_files):
    sub = os.path.join(bench_dir, f"b{i & 63:02d}")
    if i < 64:
        os.makedirs(sub, exist_ok=True)
    p = os.path.join(sub, f"f-{i:06d}.dat")
    header = f"id={i:06d}\n".encode().ljust(32, b"_")
    with open(p, "wb") as f:
        f.write(header + payload_tail)
t_create_ms = (time.perf_counter() - t0) * 1000.0

# 2. Metadata stat traversal across all N files
t0 = time.perf_counter()
stat_count = 0
total_bytes = 0
for i in range(64):
    sub = os.path.join(bench_dir, f"b{i:02d}")
    if not os.path.isdir(sub):
        continue
    for entry in os.scandir(sub):
        st = entry.stat()
        stat_count += 1
        total_bytes += st.st_size
t_stat_ms = (time.perf_counter() - t0) * 1000.0
if stat_count != n_files:
    raise SystemExit(f"expected {n_files} files during stat scan, found {stat_count}")

# 3. Small-file sequential/scattered full read + digest verification
t0 = time.perf_counter()
digest = hashlib.sha256()
for i in range(n_files):
    p = os.path.join(bench_dir, f"b{i & 63:02d}", f"f-{i:06d}.dat")
    with open(p, "rb") as f:
        data = f.read()
    if len(data) != file_bytes:
        raise SystemExit(f"expected {file_bytes} bytes in {p}, read {len(data)}")
    digest.update(data)
t_read_ms = (time.perf_counter() - t0) * 1000.0
manifest_sha = digest.hexdigest()

# 4. Explicit per-file fsync loop (simulates git/pip/SQLite transactional commits)
t0 = time.perf_counter()
for i in range(n_fsync):
    p = os.path.join(fsync_dir, f"tx-{i:05d}.wal")
    fd = os.open(p, os.O_CREAT | os.O_WRONLY | os.O_TRUNC, 0o644)
    try:
        os.write(fd, f"tx={i:05d}\n".encode().ljust(4096, b"z"))
        os.fsync(fd)
    finally:
        os.close(fd)
t_fsync_loop_ms = (time.perf_counter() - t0) * 1000.0

print(json.dumps({
    "files": n_files,
    "file_bytes": file_bytes,
    "fsync_ops": n_fsync,
    "create_ms": round(t_create_ms, 2),
    "create_files_per_sec": round(n_files / (t_create_ms / 1000.0), 1),
    "stat_ms": round(t_stat_ms, 2),
    "stat_ops_per_sec": round(n_files / (t_stat_ms / 1000.0), 1),
    "read_ms": round(t_read_ms, 2),
    "read_files_per_sec": round(n_files / (t_read_ms / 1000.0), 1),
    "fsync_loop_ms": round(t_fsync_loop_ms, 2),
    "fsync_avg_ms": round(t_fsync_loop_ms / max(n_fsync, 1), 3),
    "manifest_sha256": manifest_sha,
    "total_bytes": total_bytes,
}))
'

# --- Stage implementations ---

stage_prepare_env() {
	require_root_and_tools
	ensure_juicefs_cli
	bootstrap_poc_backend

	local created
	created="$(osb_api sandbox create --template "$TEMPLATE_ID" --timeout 30m -o json)"
	SBX1_ID="$(jq -er '.id | strings | select(length > 0)' <<<"$created")"
	POC_SANDBOX_IDS+=("$SBX1_ID")
	VERIFY_ID="$SBX1_ID"
	wait_for "sandbox #1 ($SBX1_ID) serving execd" 60 execd_ping_ok
	assert_guest_pci_capable "$SBX1_ID"

	resolve_sandbox_runtime_context "$SBX1_ID"
	SBX1_JAIL="$CTX_HOST_JAIL"
	SBX1_FPID="$CTX_FASTLET_PID"
	SBX1_FCPID="$CTX_FC_PID"
	if [[ -n "$CTX_ROLE" ]]; then
		SBX1_HOST_SR="${XFS_MOUNT_POINT:-/var/lib/fast-sandbox}/$CTX_ROLE/firecracker"
	else
		SBX1_HOST_SR="${XFS_MOUNT_POINT:-/var/lib/fast-sandbox}/firecracker"
	fi

	ensure_jfs_mounted_in_fastlet "$SBX1_FPID" "$SBX1_HOST_SR" "node-a"
	JFS_MNT_A="$ENSURED_JFS_MNT"
	verify_jfs_consumer_contract "$SBX1_FPID" "$JFS_MNT_A" >/dev/null
	pass "JuiceFS mount-a ready & passed consumer contract preflight ($JFS_MNT_A in fastlet pid=$SBX1_FPID)"
}

stage_seed_and_clone() {
	local seed_dir="$JFS_MNT_A/.seeds"
	local seed_img="$seed_dir/ext4-${POC_VOL_SIZE}.seed"
	local claim_dir="$JFS_MNT_A/volumes/${RESOURCE_NS}/poc-claim-${POC_RUN_ID}"
	CLAIM_DIR_REL="volumes/${RESOURCE_NS}/poc-claim-${POC_RUN_ID}"
	CLAIM_IMG_A="$claim_dir/disk.ext4"

	# Deterministic UUIDv5 derived from "<namespace>/<claimName>" without RPC.
	VOL_UUID="$(python3 -c 'import sys, uuid; print(uuid.uuid5(uuid.NAMESPACE_URL, f"opensandbox-volume/{sys.argv[1]}/{sys.argv[2]}"))' "$RESOURCE_NS" "poc-claim-${POC_RUN_ID}")"

	local t0
	t0="$(now_ms)"
	nsenter -t "$SBX1_FPID" -m -p -- sh -ceu "
		mkdir -p '$seed_dir' '$claim_dir'
		if [ ! -f '$seed_img' ]; then
			truncate -s '$POC_VOL_SIZE' '$seed_img.tmp'
			mkfs.ext4 -q -F -m 0 -O metadata_csum,metadata_csum_seed -E lazy_itable_init=1,lazy_journal_init=1 '$seed_img.tmp'
			mv '$seed_img.tmp' '$seed_img'
		fi
	"
	T_SEED_MKFS_MS=$(( ($(now_ms) - t0) / 1000000 ))

	local s_before s_after_clone
	s_before="$(read_jfs_stats_json "$SBX1_FPID" "$JFS_MNT_A")"
	t0="$(now_ms)"
	jfs_clone_file "$SBX1_FPID" "$seed_img" "$CLAIM_IMG_A"
	T_CLONE_MS=$(( ($(now_ms) - t0) / 1000000 ))
	s_after_clone="$(read_jfs_stats_json "$SBX1_FPID" "$JFS_MNT_A")"
	CLONE_OBJ_PUTS="$(stats_delta_any "$s_before" "$s_after_clone" "_canon_s3_puts,object.put_c,object.req_put,object_request_put")"

	T_UUID_STAMP_MS="$(stamp_ext4_uuid_raw "/proc/${SBX1_FPID}/root${CLAIM_IMG_A}" "$VOL_UUID")"
	nsenter -t "$SBX1_FPID" -m -p -- e2fsck -fn "$CLAIM_IMG_A" >/dev/null \
		|| die "e2fsck -fn failed after raw superblock UUIDv5 + ^CRC32C stamp"

	pass "seed mkfs=${T_SEED_MKFS_MS}ms vs copy_file_range clone=${T_CLONE_MS}ms (clone S3 PUTs: ${CLONE_OBJ_PUTS}) + raw superblock UUIDv5/^CRC32C stamp=${T_UUID_STAMP_MS}ms"
}

stage_hotplug_and_session_continuity() {
	local session
	session="$(osb_api command session create "$SBX1_ID" -o json | jq -er '.session_id | strings | select(length > 0)')"
	osb_api command session run "$SBX1_ID" "$session" --timeout 2m -- sh -ceu '
		n=0
		while :; do
			printf "tick %s %s\n" "$$" "$n"
			if [ -f /mnt/work/.volume-ready ]; then
				printf "%s\n" "$1" > /mnt/work/session-probe.txt
				printf "mounted %s %s\n" "$$" "$n"
				exit 0
			fi
			n=$((n + 1))
			sleep 0.1
		done
	' sh "$VOL_UUID" > "$POC_TMP/live-stream" &
	LIVE_STREAM_PID=$!
	wait_for "live foreground session ticks before hotplug" 15 grep -Eq '^tick [0-9]+ 1$' "$POC_TMP/live-stream"

	local t0
	t0="$(now_ms)"
	bind_into_fc_jail "$SBX1_FPID" "$SBX1_FCPID" "$CLAIM_IMG_A" "$SBX1_JAIL" "vol-0.img" "0"
	T_BIND_MS=$(( ($(now_ms) - t0) / 1000000 ))

	local payload
	payload="$(jq -n '{drive_id:"vol_0",path_on_host:"/volumes/vol-0.img",is_root_device:false,is_read_only:false,io_engine:"Sync",cache_type:"Unsafe"}')"
	t0="$(now_ms)"
	fc_put_drive "$SBX1_JAIL" "vol_0" "$payload"
	T_PUT_DRIVE_MS=$(( ($(now_ms) - t0) / 1000000 ))

	local mount_out
	t0="$(now_ms)"
	mount_out="$(mount_guest_volume_by_uuid "$SBX1_ID" "$VOL_UUID" "/mnt/work" "sub-workspace" "0" | tail -n1)"
	T_HOST_CLI_MOUNT_MS=$(( ($(now_ms) - t0) / 1000000 ))
	T_GUEST_MOUNT_MS="$(sed -n 's/.*guest_mount_ms=\([0-9.]*\).*/\1/p' <<<"$mount_out")"
	[[ -n "$T_GUEST_MOUNT_MS" ]] || die "failed to parse guest_mount_ms from '$mount_out'"

	wait "$LIVE_STREAM_PID"
	LIVE_STREAM_PID=""
	awk '
		$1 == "tick" && NF == 3 && $2 ~ /^[0-9]+$/ && $3 ~ /^[0-9]+$/ {
			if (ticks == 0) pid=$2
			if (done || $2 != pid || $3 != ticks) exit 1
			ticks++; next
		}
		$1 == "mounted" && NF == 3 && !done && $2 == pid && $3 == ticks-1 { done=1; next }
		{ exit 1 }
		END { if (!done || ticks < 2) exit 1 }
	' "$POC_TMP/live-stream" || die "PID, tick sequence, or completion mismatch in live execd session $session"
	[[ "$(guest_run "$SBX1_ID" cat /mnt/work/session-probe.txt | tail -n1)" == "$VOL_UUID" ]] \
		|| die "pre-existing execd session write did not land on hotplugged volume"

	pass "hotplug breakdown: bind=${T_BIND_MS}ms, PUT /drives=${T_PUT_DRIVE_MS}ms, in-guest PCI rescan+UUID mount+subPath=${T_GUEST_MOUNT_MS}ms (host CLI round-trip=${T_HOST_CLI_MOUNT_MS}ms; $mount_out)"
}

stage_small_file_benchmarks() {
	local s_before s_after

	# 1. Baseline: Host Direct JuiceFS POSIX FUSE (same N_FILES x 4KiB)
	local host_posix_dir="$JFS_MNT_A/posix-baseline-${POC_RUN_ID}"
	s_before="$(read_jfs_stats_json "$SBX1_FPID" "$JFS_MNT_A")"
	BENCH_HOST_POSIX_JSON="$(python3 -c "$SMALL_FILE_BENCH_PY" \
		"/proc/${SBX1_FPID}/root${host_posix_dir}" "$POC_SMALL_FILES" "$POC_FILE_BYTES" "$POC_FSYNC_OPS")"
	s_after="$(read_jfs_stats_json "$SBX1_FPID" "$JFS_MNT_A")"
	POSIX_META_TXNS="$(stats_delta_any "$s_before" "$s_after" "_canon_meta_txns,meta.txn,meta.ops,meta_txn")"
	POSIX_FUSE_OPS="$(stats_delta_any "$s_before" "$s_after" "_canon_fuse_ops,fuse.ops,fuse_ops")"
	POSIX_OBJ_PUTS="$(stats_delta_any "$s_before" "$s_after" "_canon_s3_puts,object.put_c,object.req_put,object_request_put")"
	nsenter -t "$SBX1_FPID" -m -p -- rm -rf "$host_posix_dir"
	log "baseline [host direct JuiceFS POSIX]: $BENCH_HOST_POSIX_JSON (fuse_ops=$POSIX_FUSE_OPS, meta_txn=$POSIX_META_TXNS, s3_put_reqs=$POSIX_OBJ_PUTS)"

	# 2. Candidate A (default `juicefs-blk`): virtio-blk cache_type=Unsafe + boundary fdatasync
	s_before="$(read_jfs_stats_json "$SBX1_FPID" "$JFS_MNT_A")"
	BENCH_VIRTIO_UNSAFE_JSON="$(guest_run "$SBX1_ID" python3 -c "$SMALL_FILE_BENCH_PY" \
		"/mnt/work" "$POC_SMALL_FILES" "$POC_FILE_BYTES" "$POC_FSYNC_OPS" | tail -n1)"
	EXPECTED_MANIFEST_SHA="$(jq -er '.manifest_sha256' <<<"$BENCH_VIRTIO_UNSAFE_JSON")"

	# Test fstrim -> FALLOC_FL_PUNCH_HOLE path & clean guest unmount before boundary fdatasync
	guest_run "$SBX1_ID" sh -ceu '
		fstrim /mnt/work 2>/dev/null || true
		sync
		umount /mnt/work
		umount "/.opensandbox/volumes/$1"
	' sh "$VOL_UUID"

	local t0
	t0="$(now_ms)"
	python3 - "/proc/${SBX1_FPID}/root${CLAIM_IMG_A}" <<'PY'
import os, sys
fd = os.open(sys.argv[1], os.O_RDWR)
try:
    os.fdatasync(fd)
    if hasattr(os, "POSIX_FADV_DONTNEED"):
        os.posix_fadvise(fd, 0, 0, os.POSIX_FADV_DONTNEED)
finally:
    os.close(fd)
PY
	T_BOUNDARY_FSYNC_MS=$(( ($(now_ms) - t0) / 1000000 ))
	s_after="$(read_jfs_stats_json "$SBX1_FPID" "$JFS_MNT_A")"
	UNSAFE_META_TXNS="$(stats_delta_any "$s_before" "$s_after" "_canon_meta_txns,meta.txn,meta.ops,meta_txn")"
	UNSAFE_FUSE_OPS="$(stats_delta_any "$s_before" "$s_after" "_canon_fuse_ops,fuse.ops,fuse_ops")"
	UNSAFE_OBJ_PUTS="$(stats_delta_any "$s_before" "$s_after" "_canon_s3_puts,object.put_c,object.req_put,object_request_put")"
	log "candidate [juicefs-blk Unsafe + boundary fdatasync=${T_BOUNDARY_FSYNC_MS}ms]: $BENCH_VIRTIO_UNSAFE_JSON (fuse_ops=$UNSAFE_FUSE_OPS, meta_txn=$UNSAFE_META_TXNS, s3_put_reqs=$UNSAFE_OBJ_PUTS)"

	# 3. Candidate B (`juicefs-blk-sync`): virtio-blk cache_type=Writeback (strict fsync passthrough)
	local sync_img="$JFS_MNT_A/volumes/${RESOURCE_NS}/poc-sync-${POC_RUN_ID}.ext4"
	local sync_uuid
	sync_uuid="$(python3 -c 'import uuid; print(uuid.uuid4())')"
	jfs_clone_file "$SBX1_FPID" "$JFS_MNT_A/.seeds/ext4-${POC_VOL_SIZE}.seed" "$sync_img"
	nsenter -t "$SBX1_FPID" -m -p -- tune2fs -U "$sync_uuid" "$sync_img" >/dev/null
	bind_into_fc_jail "$SBX1_FPID" "$SBX1_FCPID" "$sync_img" "$SBX1_JAIL" "vol-sync.img" "0"
	local sync_payload
	sync_payload="$(jq -n '{drive_id:"vol_sync",path_on_host:"/volumes/vol-sync.img",is_root_device:false,is_read_only:false,io_engine:"Sync",cache_type:"Writeback"}')"
	fc_put_drive "$SBX1_JAIL" "vol_sync" "$sync_payload"
	mount_guest_volume_by_uuid "$SBX1_ID" "$sync_uuid" "/mnt/work-sync" "" "0" >/dev/null

	s_before="$(read_jfs_stats_json "$SBX1_FPID" "$JFS_MNT_A")"
	BENCH_VIRTIO_SYNC_JSON="$(guest_run "$SBX1_ID" python3 -c "$SMALL_FILE_BENCH_PY" \
		"/mnt/work-sync" "$POC_SMALL_FILES" "$POC_FILE_BYTES" "$POC_FSYNC_OPS" | tail -n1)"
	s_after="$(read_jfs_stats_json "$SBX1_FPID" "$JFS_MNT_A")"
	SYNC_META_TXNS="$(stats_delta_any "$s_before" "$s_after" "_canon_meta_txns,meta.txn,meta.ops,meta_txn")"
	SYNC_FUSE_OPS="$(stats_delta_any "$s_before" "$s_after" "_canon_fuse_ops,fuse.ops,fuse_ops")"
	SYNC_OBJ_PUTS="$(stats_delta_any "$s_before" "$s_after" "_canon_s3_puts,object.put_c,object.req_put,object_request_put")"
	guest_run "$SBX1_ID" sh -ceu '
		umount /mnt/work-sync
		umount "/.opensandbox/volumes/$1"
	' sh "$sync_uuid"
	log "candidate [juicefs-blk-sync Writeback]: $BENCH_VIRTIO_SYNC_JSON (fuse_ops=$SYNC_FUSE_OPS, meta_txn=$SYNC_META_TXNS, s3_put_reqs=$SYNC_OBJ_PUTS)"
	pass "small-file benchmark matrix completed (${POC_SMALL_FILES} x ${POC_FILE_BYTES}B + ${POC_FSYNC_OPS} fsyncs)"
}

stage_cross_node_coherence_and_locking() {
	# Verify RWO/ROX distributed flock state-transition matrix:
	#   1. Exclusive RWO (`flock -x`) blocks both a second RWO and any ROX (`flock -s`).
	#   2. Shared ROX (`flock -s`) allows N concurrent ROX readers while blocking RWO (`flock -x`).
	local lock_file="$JFS_MNT_A/${CLAIM_DIR_REL}/lock"
	nsenter -t "$SBX1_FPID" -m -p -- sh -ceu "
		: > '$lock_file'
		flock -x '$lock_file' -c '
			if flock -n -x \"$lock_file\" -c true 2>/dev/null; then
				echo \"ERROR: second concurrent RWO flock unexpectedly succeeded\" >&2
				exit 1
			fi
			if flock -n -s \"$lock_file\" -c true 2>/dev/null; then
				echo \"ERROR: ROX shared flock unexpectedly succeeded while RWO active\" >&2
				exit 1
			fi
		'
		flock -s '$lock_file' -c '
			flock -n -s \"$lock_file\" -c true \
				|| { echo \"ERROR: second concurrent ROX shared flock failed\" >&2; exit 1; }
			if flock -n -x \"$lock_file\" -c true 2>/dev/null; then
				echo \"ERROR: RWO exclusive flock unexpectedly succeeded while ROX active\" >&2
				exit 1
			fi
		'
	"
	pass "RWO/ROX distributed flock matrix verified (RWO exclusive; ROX multi-reader shared & blocks RWO)"

	server_api DELETE "/sandboxes/$SBX1_ID" >/dev/null
	VERIFY_ID="$SBX1_ID"
	wait_for "sandbox #1 deleted after boundary fdatasync" 60 verify_sandbox_gone

	local created2
	created2="$(osb_api sandbox create --template "$TEMPLATE_ID" --timeout 30m -o json)"
	SBX2_ID="$(jq -er '.id | strings | select(length > 0)' <<<"$created2")"
	POC_SANDBOX_IDS+=("$SBX2_ID")
	VERIFY_ID="$SBX2_ID"
	wait_for "sandbox #2 ($SBX2_ID) serving execd" 60 execd_ping_ok

	resolve_sandbox_runtime_context "$SBX2_ID"
	SBX2_JAIL="$CTX_HOST_JAIL"
	SBX2_FPID="$CTX_FASTLET_PID"
	SBX2_FCPID="$CTX_FC_PID"
	if [[ -n "$CTX_ROLE" ]]; then
		SBX2_HOST_SR="${XFS_MOUNT_POINT:-/var/lib/fast-sandbox}/$CTX_ROLE/firecracker"
	else
		SBX2_HOST_SR="${XFS_MOUNT_POINT:-/var/lib/fast-sandbox}/firecracker"
	fi

	# Mount-b uses a brand-new empty `--cache-dir`, forcing 100% of blocks to be
	# fetched fresh from Redis + RustFS S3 (authentic cross-node handoff).
	ensure_jfs_mounted_in_fastlet "$SBX2_FPID" "$SBX2_HOST_SR" "node-b"
	JFS_MNT_B="$ENSURED_JFS_MNT"
	local claim_img_b="$JFS_MNT_B/${CLAIM_DIR_REL}/disk.ext4"

	# Also verify distributed BSD flock across TWO distinct JuiceFS client
	# sessions (mount-a vs mount-b, coordinated via Redis metadata engine) when
	# mount-a's fastlet namespace is still live.
	if [[ -z "$JFS_EXTERNAL_MOUNT" ]] && [[ -d "/proc/$SBX1_FPID" ]]; then
		python3 - "/proc/${SBX1_FPID}/root${JFS_MNT_A}/${CLAIM_DIR_REL}/lock" \
			"/proc/${SBX2_FPID}/root${JFS_MNT_B}/${CLAIM_DIR_REL}/lock" <<'PY'
import errno, fcntl, os, sys

la, lb = sys.argv[1], sys.argv[2]
fa = os.open(la, os.O_CREAT | os.O_RDWR, 0o640)
fb = os.open(lb, os.O_CREAT | os.O_RDWR, 0o640)
try:
    fcntl.flock(fa, fcntl.LOCK_EX | fcntl.LOCK_NB)
    for bad_mode, label in ((fcntl.LOCK_EX, "RWO-vs-RWO"), (fcntl.LOCK_SH, "RWO-vs-ROX")):
        try:
            fcntl.flock(fb, bad_mode | fcntl.LOCK_NB)
            raise SystemExit(f"ERROR: cross-mount {label} unexpectedly succeeded")
        except OSError as exc:
            if exc.errno not in (errno.EACCES, errno.EAGAIN):
                raise
    fcntl.flock(fa, fcntl.LOCK_UN)

    fcntl.flock(fa, fcntl.LOCK_SH | fcntl.LOCK_NB)
    fcntl.flock(fb, fcntl.LOCK_SH | fcntl.LOCK_NB)
    fcntl.flock(fb, fcntl.LOCK_UN)
    fcntl.flock(fa, fcntl.LOCK_UN)
finally:
    os.close(fb)
    os.close(fa)
PY
		pass "cross-daemon Redis-backed distributed flock verified across mount-a & mount-b"
	fi

	# Strict read-only e2fsck on the cold second mount BEFORE Guest mount proves
	# zero uncommitted journal/superblock corruption across nodes.
	nsenter -t "$SBX2_FPID" -m -p -- e2fsck -fn "$claim_img_b" >/dev/null \
		|| die "e2fsck -fn failed on cold second JuiceFS mount ($claim_img_b)"

	bind_into_fc_jail "$SBX2_FPID" "$SBX2_FCPID" "$claim_img_b" "$SBX2_JAIL" "vol-0.img" "0"
	local payload2
	payload2="$(jq -n '{drive_id:"vol_0",path_on_host:"/volumes/vol-0.img",is_root_device:false,is_read_only:false,io_engine:"Sync",cache_type:"Unsafe"}')"
	fc_put_drive "$SBX2_JAIL" "vol_0" "$payload2"
	mount_guest_volume_by_uuid "$SBX2_ID" "$VOL_UUID" "/mnt/work" "sub-workspace" "0" >/dev/null

	local verify_py='
import hashlib, os, sys
root, n_files, expected_bytes = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
digest = hashlib.sha256()
for i in range(n_files):
    p = os.path.join(root, "bench-small", f"b{i & 63:02d}", f"f-{i:06d}.dat")
    with open(p, "rb") as f:
        data = f.read()
    if len(data) != expected_bytes:
        raise SystemExit(f"expected {expected_bytes} bytes in {p} on cold mount-b, read {len(data)}")
    digest.update(data)
print(digest.hexdigest())
'
	local verify_sha
	verify_sha="$(guest_run "$SBX2_ID" python3 -c "$verify_py" "/mnt/work" "$POC_SMALL_FILES" "$POC_FILE_BYTES" | tail -n1)"
	[[ "$verify_sha" == "$EXPECTED_MANIFEST_SHA" ]] \
		|| die "cross-node SHA-256 mismatch: wrote $EXPECTED_MANIFEST_SHA on mount-a, read $verify_sha on cold mount-b"
	pass "cross-node zero-cache handoff verified: e2fsck clean & all ${POC_SMALL_FILES} small-file digests matched ($verify_sha)"
}

stage_rox_multi_sandbox_concurrency() {
	# Prepare a clean ROX dataset volume image (populated once via RWO, synced,
	# then attached simultaneously to TWO live sandboxes with triple-layer RO:
	# host MS_RDONLY bind-mount + Firecracker is_read_only=true + guest ext4 -o ro,noload).
	local rox_rel="volumes/${RESOURCE_NS}/poc-rox-${POC_RUN_ID}.ext4"
	local rox_img_b="$JFS_MNT_B/$rox_rel"
	local rox_uuid
	rox_uuid="$(python3 -c 'import sys, uuid; print(uuid.uuid5(uuid.NAMESPACE_URL, f"opensandbox-rox/{sys.argv[1]}"))' "$POC_RUN_ID")"

	jfs_clone_file "$SBX2_FPID" "$JFS_MNT_B/.seeds/ext4-${POC_VOL_SIZE}.seed" "$rox_img_b"
	nsenter -t "$SBX2_FPID" -m -p -- sh -ceu "
		tune2fs -U '$rox_uuid' '$rox_img_b' >/dev/null
		debugfs -w -R 'mkdir shared-sub' '$rox_img_b' >/dev/null 2>&1
	"
	python3 - "/proc/${SBX2_FPID}/root${rox_img_b}" <<'PY'
import os, sys
fd = os.open(sys.argv[1], os.O_RDWR)
try:
    os.fdatasync(fd)
finally:
    os.close(fd)
PY

	local created3
	created3="$(osb_api sandbox create --template "$TEMPLATE_ID" --timeout 30m -o json)"
	SBX3_ID="$(jq -er '.id | strings | select(length > 0)' <<<"$created3")"
	POC_SANDBOX_IDS+=("$SBX3_ID")
	VERIFY_ID="$SBX3_ID"
	wait_for "sandbox #3 ($SBX3_ID) serving execd for concurrent ROX test" 60 execd_ping_ok

	resolve_sandbox_runtime_context "$SBX3_ID"
	local sbx3_jail="$CTX_HOST_JAIL" sbx3_fpid="$CTX_FASTLET_PID" sbx3_fcpid="$CTX_FC_PID" sbx3_host_sr
	if [[ -n "$CTX_ROLE" ]]; then
		sbx3_host_sr="${XFS_MOUNT_POINT:-/var/lib/fast-sandbox}/$CTX_ROLE/firecracker"
	else
		sbx3_host_sr="${XFS_MOUNT_POINT:-/var/lib/fast-sandbox}/firecracker"
	fi
	local jfs_mnt_c
	ensure_jfs_mounted_in_fastlet "$sbx3_fpid" "$sbx3_host_sr" "node-c"
	jfs_mnt_c="$ENSURED_JFS_MNT"
	local rox_img_c="$jfs_mnt_c/$rox_rel"

	# Attach the EXACT SAME disk.ext4 simultaneously to Sandbox #2 and Sandbox #3 as ROX
	local ro_payload
	ro_payload="$(jq -n '{drive_id:"vol_rox",path_on_host:"/volumes/vol-rox.img",is_root_device:false,is_read_only:true,io_engine:"Sync",cache_type:"Unsafe"}')"

	bind_into_fc_jail "$SBX2_FPID" "$SBX2_FCPID" "$rox_img_b" "$SBX2_JAIL" "vol-rox.img" "1"
	fc_put_drive "$SBX2_JAIL" "vol_rox" "$ro_payload"

	bind_into_fc_jail "$sbx3_fpid" "$sbx3_fcpid" "$rox_img_c" "$sbx3_jail" "vol-rox.img" "1"
	fc_put_drive "$sbx3_jail" "vol_rox" "$ro_payload"

	mount_guest_volume_by_uuid "$SBX2_ID" "$rox_uuid" "/mnt/rox" "shared-sub" "1" >/dev/null
	mount_guest_volume_by_uuid "$SBX3_ID" "$rox_uuid" "/mnt/rox" "shared-sub" "1" >/dev/null

	# Both live VMs must read `/mnt/rox` concurrently AND reject writes with EROFS.
	local rox_check_py='
import errno, os
assert os.path.isdir("/mnt/rox"), "/mnt/rox missing"
try:
    with open("/mnt/rox/illegal-write.txt", "wb") as f:
        f.write(b"must-fail")
    raise SystemExit("ERROR: write to ROX volume unexpectedly succeeded")
except OSError as exc:
    if exc.errno != errno.EROFS:
        raise SystemExit(f"expected EROFS on ROX write, got errno={exc.errno} ({exc})")
'
	local sid
	for sid in "$SBX2_ID" "$SBX3_ID"; do
		guest_run "$sid" python3 -c "$rox_check_py"
	done

	server_api DELETE "/sandboxes/$SBX3_ID" >/dev/null
	VERIFY_ID="$SBX3_ID"
	wait_for "ROX reader sandbox #3 deleted cleanly" 60 verify_sandbox_gone
	VERIFY_ID="$SBX2_ID"
	pass "concurrent multi-sandbox ROX verified: simultaneous mount (-o ro,noload) across 2 VMs & EROFS write-protection enforced"
}

stage_live_smooth_upgrade() {
	if [[ -n "$JFS_EXTERNAL_MOUNT" ]]; then
		stage_unverified "NOT_RUN" "smooth upgrade skipped on external JFS_EXTERNAL_MOUNT=$JFS_EXTERNAL_MOUNT"
		return 0
	fi
	local ns_base="/var/lib/fast-sandbox/firecracker/poc-jfs-${POC_RUN_ID}-node-b"
	local old_jfs_pid new_jfs_pid
	old_jfs_pid="$(resolve_jfs_daemon_pid "$SBX2_FPID" "$ns_base")"

	# Stream continuous small-file writes + uncached readbacks inside Sandbox #2
	# while the host JuiceFS CE v1.2+/v1.3+ daemon performs a live smooth upgrade
	# (re-executing `juicefs mount -d` on the active mountpoint hands off the
	# open `/dev/fuse` mount fd to a brand-new daemon process without unmounting).
	# `os.fdatasync()` forces every write out of the guest page cache through
	# virtio-blk -> Firecracker pwrite -> `/dev/fuse` (`FUSE_WRITE`, synchronous
	# on Linux FUSE when `writeback_cache` is disabled), and `POSIX_FADV_DONTNEED`
	# evicts guest file cache before readback.
	local upgrade_io_py='
import hashlib, json, os, sys, time
root, duration = os.path.join(sys.argv[1], "hot-upgrade"), float(sys.argv[2])
os.makedirs(root, exist_ok=True)
fadv_dontneed = getattr(os, "POSIX_FADV_DONTNEED", 4)
deadline = time.perf_counter() + duration
ops = 0
max_lat_ms = 0.0
while time.perf_counter() < deadline:
    t0 = time.perf_counter()
    payload = f"seq={ops}-ts={t0:.6f}\n".encode().ljust(4096, b"u")
    expected = hashlib.sha256(payload).digest()
    p = os.path.join(root, f"live-{ops % 256:03d}.bin")
    with open(p, "wb") as f:
        f.write(payload)
        f.flush()
        os.fdatasync(f.fileno())
    with open(p, "rb") as rf:
        if hasattr(os, "posix_fadvise"):
            os.posix_fadvise(rf.fileno(), 0, 0, fadv_dontneed)
        actual = hashlib.sha256(rf.read()).digest()
    if actual != expected:
        raise SystemExit(f"corrupted readback during smooth upgrade at op {ops}")
    lat = (time.perf_counter() - t0) * 1000.0
    if lat > max_lat_ms:
        max_lat_ms = lat
    ops += 1
    time.sleep(0.01)
print(json.dumps({"live_ops": ops, "max_op_latency_ms": round(max_lat_ms, 2)}))
'
	guest_run "$SBX2_ID" python3 -c "$upgrade_io_py" "/mnt/work" "$POC_HOT_UPGRADE_SECONDS" > "$POC_TMP/upgrade-io.json" &
	local io_pid=$!
	sleep 1.5

	nsenter -t "$SBX2_FPID" -m -p -- "$ns_base/bin/juicefs" mount -d \
		--cache-dir="$ns_base/cache" \
		--cache-size="$JFS_CACHE_SIZE_MIB" \
		--free-space-ratio=0.15 \
		--buffer-size="$JFS_BUFFER_SIZE_MIB" \
		--max-uploads=32 \
		--prefetch=1 \
		--open-cache=0 \
		--attr-cache=1 \
		--entry-cache=1 \
		--heartbeat=12 \
		--no-usage-report \
		-o allow_other \
		"$JFS_META_URL" "$ns_base/mnt" >/dev/null \
		|| die "juicefs smooth remount (-d fd handoff) failed under live Firecracker I/O"

	wait "$io_pid" || die "guest I/O failed during host JuiceFS smooth hot-upgrade"
	new_jfs_pid="$(resolve_jfs_daemon_pid "$SBX2_FPID" "$ns_base")"
	[[ -n "$old_jfs_pid" && -n "$new_jfs_pid" && "$old_jfs_pid" != "$new_jfs_pid" ]] \
		|| die "expected JuiceFS daemon PID takeover during smooth upgrade (old=$old_jfs_pid, new=$new_jfs_pid)"
	local new_daemon_stats new_daemon_fuse_ops
	new_daemon_stats="$(read_jfs_stats_json "$SBX2_FPID" "$ns_base/mnt")"
	new_daemon_fuse_ops="$(stats_delta_any '{}' "$new_daemon_stats" "_canon_fuse_ops,fuse.ops,fuse_ops")"
	(( new_daemon_fuse_ops > 0 )) \
		|| die "expected live FUSE operations served by replacement JuiceFS daemon PID $new_jfs_pid after fd handoff, got 0"
	UPGRADE_IO_JSON="$(jq -c --argjson old "$old_jfs_pid" --argjson new "$new_jfs_pid" --argjson fuse_ops "$new_daemon_fuse_ops" \
		'. + {old_daemon_pid: $old, new_daemon_pid: $new, new_daemon_fuse_ops: $fuse_ops}' < <(tail -n1 "$POC_TMP/upgrade-io.json"))"
	pass "host JuiceFS smooth hot-upgrade (/dev/fuse fd handoff PID $old_jfs_pid -> $new_jfs_pid) zero-error under live VM I/O: $UPGRADE_IO_JSON"
}

# In-guest JSON-RPC daemon listening on AF_VSOCK:19444 (matching fsb-guest-control
# virtio-vsock framing) + AF_INET:19444 fallback. Exercises Create mount_volumes,
# pre-Pause FIFREEZE with an open un-fsynced fd, post-Resume FITHAW + same-fd
# append, and pre-Delete syncfs + umount quiescing.
GUEST_LIFECYCLE_AGENT_PY='
import ctypes, glob, hashlib, json, os, select, socket, stat, subprocess, sys, threading, time, uuid

PORT = 19444
FS_FREEZE = 0xC0045877
FS_THAW = 0xC0045878

libc = ctypes.CDLL("libc.so.6", use_errno=True)
libc.ioctl.argtypes = [ctypes.c_int, ctypes.c_ulong, ctypes.c_int]
libc.ioctl.restype = ctypes.c_int
libc.syncfs.argtypes = [ctypes.c_int]
libc.syncfs.restype = ctypes.c_int

STATE = {"open_fd": None, "freeze_fd": None, "freeze_timer": None}

def do_mount(req):
    t0 = time.perf_counter()
    exp_uuid = req["uuid"].lower()
    mount_path = req["mount_path"]
    sub_path = req.get("sub_path") or ""
    ro = bool(req.get("ro", False))
    with open("/sys/bus/pci/rescan", "w", encoding="utf-8") as f:
        f.write("1\n")
    matched_dev = None
    for _ in range(120):
        for sys_bd in sorted(glob.glob("/sys/block/vd[b-z]")):
            dev_path = "/dev/" + os.path.basename(sys_bd)
            if not os.path.exists(dev_path):
                maj, min_ = map(int, open(os.path.join(sys_bd, "dev")).read().strip().split(":"))
                os.mknod(dev_path, 0o660 | stat.S_IFBLK, os.makedev(maj, min_))
        for dev in sorted(glob.glob("/dev/vd[b-z]")):
            try:
                with open(dev, "rb") as bf:
                    bf.seek(1024)
                    sb = bf.read(256)
                if len(sb) >= 0x78 and int.from_bytes(sb[0x38:0x3A], "little") == 0xEF53:
                    if str(uuid.UUID(bytes=sb[0x68:0x78])).lower() == exp_uuid:
                        matched_dev = dev
                        break
            except OSError:
                continue
        if matched_dev:
            break
        time.sleep(0.01)
    if not matched_dev:
        raise RuntimeError(f"UUID {exp_uuid} not found on /dev/vd[b-z]")
    staging = f"/.opensandbox/volumes/{exp_uuid}"
    os.makedirs(staging, exist_ok=True)
    opts = "ro,noload,noatime,nodiratime" if ro else "rw,noatime,nodiratime,commit=30"
    subprocess.run(["mount", "-t", "ext4", "-o", opts, matched_dev, staging], check=True)
    os.makedirs(mount_path, exist_ok=True)
    if sub_path:
        clean_sub = os.path.normpath("/" + sub_path).lstrip("/")
        target_sub = os.path.join(staging, clean_sub)
        if not ro:
            os.makedirs(target_sub, exist_ok=True)
        subprocess.run(["mount", "--bind", target_sub, mount_path], check=True)
    else:
        subprocess.run(["mount", "--bind", staging, mount_path], check=True)
    if ro:
        subprocess.run(["mount", "-o", "remount,bind,ro", mount_path], check=True)
    return {"ok": True, "dev": matched_dev, "guest_ms": round((time.perf_counter() - t0) * 1000.0, 2)}

def do_stage_dirty(req):
    mp = req["mount_path"]
    n_files = int(req.get("n_files", 500))
    fdir = os.path.join(mp, "lc-files")
    os.makedirs(fdir, exist_ok=True)
    digest = hashlib.sha256()
    tail = b"p" * (4096 - 32)
    for i in range(n_files):
        data = f"lc-pre-pause-{i:05d}\n".encode().ljust(32, b"_") + tail
        with open(os.path.join(fdir, f"p-{i:05d}.dat"), "wb") as f:
            f.write(data)
        digest.update(data)
    if STATE["open_fd"] is not None:
        os.close(STATE["open_fd"])
    # Keep fd open WITHOUT fsync so dirty data sits in guest kernel page cache
    # until FIFREEZE flushes it prior to Pause, then survives Resume for append.
    ofd = os.open(os.path.join(mp, "inflight-open-fd.txt"), os.O_CREAT | os.O_RDWR | os.O_TRUNC, 0o644)
    os.write(ofd, b"pre-pause-unflushed-line\n")
    STATE["open_fd"] = ofd
    return {"ok": True, "expected_sha": digest.hexdigest()}

def auto_thaw():
    ffd = STATE.get("freeze_fd")
    if ffd is not None:
        libc.ioctl(ctypes.c_int(ffd), ctypes.c_ulong(FS_THAW), ctypes.c_int(0))

def do_freeze(req):
    staging = "/.opensandbox/volumes/" + req["uuid"].lower()
    t0 = time.perf_counter()
    ffd = os.open(staging, os.O_RDONLY | os.O_DIRECTORY)
    rc = libc.ioctl(ctypes.c_int(ffd), ctypes.c_ulong(FS_FREEZE), ctypes.c_int(0))
    if rc != 0:
        err = ctypes.get_errno()
        os.close(ffd)
        raise OSError(err, f"FIFREEZE({staging}): {os.strerror(err)}")
    ms = round((time.perf_counter() - t0) * 1000.0, 2)
    STATE["freeze_fd"] = ffd
    tmr = threading.Timer(45.0, auto_thaw)
    tmr.daemon = True
    tmr.start()
    STATE["freeze_timer"] = tmr
    return {"ok": True, "guest_ms": ms}

def do_thaw_and_verify(req):
    staging = "/.opensandbox/volumes/" + req["uuid"].lower()
    t0 = time.perf_counter()
    ffd = STATE.get("freeze_fd")
    opened_temp = False
    if ffd is None:
        ffd = os.open(staging, os.O_RDONLY | os.O_DIRECTORY)
        opened_temp = True
    rc = libc.ioctl(ctypes.c_int(ffd), ctypes.c_ulong(FS_THAW), ctypes.c_int(0))
    err = ctypes.get_errno()
    fithaw_ms = round((time.perf_counter() - t0) * 1000.0, 2)
    if STATE.get("freeze_timer") is not None:
        STATE["freeze_timer"].cancel()
        STATE["freeze_timer"] = None
    os.close(ffd)
    STATE["freeze_fd"] = None
    # EINVAL (22) means lease watchdog already thawed cleanly.
    if rc != 0 and err != 22:
        raise OSError(err, f"FITHAW({staging}): {os.strerror(err)}")

    ofd = STATE.get("open_fd")
    if ofd is None:
        raise RuntimeError("expected pre-pause open_fd to survive across Pause -> Resume")
    os.write(ofd, b"post-resume-same-open-fd-line\n")
    os.close(ofd)
    STATE["open_fd"] = None

    mp = req["mount_path"]
    with open(os.path.join(mp, "inflight-open-fd.txt"), "rb") as f:
        inflight = f.read()
    expected_inflight = b"pre-pause-unflushed-line\npost-resume-same-open-fd-line\n"
    if inflight != expected_inflight:
        raise RuntimeError(f"open-fd content mismatch after Resume: {inflight!r}")

    n_files = int(req.get("n_files", 500))
    digest = hashlib.sha256()
    for i in range(n_files):
        with open(os.path.join(mp, "lc-files", f"p-{i:05d}.dat"), "rb") as f:
            data = f.read()
        if len(data) != 4096:
            raise RuntimeError(f"short read ({len(data)}B) on p-{i:05d}.dat after cold Resume")
        digest.update(data)
    exp_sha = req["expected_sha"]
    if digest.hexdigest() != exp_sha:
        raise RuntimeError(f"digest mismatch after cold Resume: {digest.hexdigest()} != {exp_sha}")
    return {"ok": True, "guest_ms": fithaw_ms, "already_thawed": opened_temp}

def do_quiesce_unmount(req):
    mp = req["mount_path"]
    staging = "/.opensandbox/volumes/" + req["uuid"].lower()
    if req.get("write_dirty_marker"):
        # Dirty guest page cache WITHOUT fsync right before Delete to prove
        # pre-teardown quiesce_volumes(unmount) prevents 30s commit data loss.
        with open(os.path.join(mp, "pre-delete-dirty.txt"), "wb") as f:
            f.write(b"unflushed-guest-page-cache-survived-delete\n")
        for i in range(100):
            with open(os.path.join(mp, "lc-files", f"del-{i:04d}.dat"), "wb") as f:
                f.write(f"del-{i:04d}\n".encode().ljust(4096, b"d"))
    if STATE.get("open_fd") is not None:
        os.close(STATE["open_fd"])
        STATE["open_fd"] = None
    t0 = time.perf_counter()
    subprocess.run(["umount", mp], check=True)
    sfd = os.open(staging, os.O_RDONLY | os.O_DIRECTORY)
    try:
        if libc.syncfs(ctypes.c_int(sfd)) != 0:
            err = ctypes.get_errno()
            raise OSError(err, f"syncfs({staging}): {os.strerror(err)}")
    finally:
        os.close(sfd)
    subprocess.run(["umount", staging], check=True)
    return {"ok": True, "guest_ms": round((time.perf_counter() - t0) * 1000.0, 2)}

listeners = []
if hasattr(socket, "AF_VSOCK"):
    try:
        vs = socket.socket(socket.AF_VSOCK, socket.SOCK_STREAM)
        vs.bind((getattr(socket, "VMADDR_CID_ANY", 0xFFFFFFFF), PORT))
        vs.listen(16)
        listeners.append(vs)
    except OSError:
        pass
ts = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
ts.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
ts.bind(("0.0.0.0", PORT))
ts.listen(16)
listeners.append(ts)

with open("/tmp/lc-agent.ready", "w", encoding="utf-8") as rf:
    rf.write("ready\n")

handlers = {
    "ping": lambda r: {"ok": True},
    "mount": do_mount,
    "stage_dirty": do_stage_dirty,
    "freeze": do_freeze,
    "thaw_and_verify": do_thaw_and_verify,
    "quiesce_unmount": do_quiesce_unmount,
}

while True:
    readable, _, _ = select.select(listeners, [], [])
    for srv in readable:
        conn, _ = srv.accept()
        try:
            buf = b""
            while b"\n" not in buf and len(buf) < 65536:
                chunk = conn.recv(4096)
                if not chunk:
                    break
                buf += chunk
            req = json.loads(buf.decode("utf-8").strip())
            resp = handlers[req["cmd"]](req)
        except Exception as exc:
            resp = {"ok": False, "error": str(exc)}
        try:
            conn.sendall((json.dumps(resp) + "\n").encode("utf-8"))
        except OSError:
            pass
        finally:
            conn.close()
'

start_guest_lifecycle_agent() { # <sandbox_id> -> prints "<guest_ip>|<prefix>|<gw_ip>|<gw_mac>"
	local sid="$1"
	guest_run "$sid" python3 -c '
import fcntl, os, socket, struct, subprocess, sys, time

code = sys.argv[1]
with open("/tmp/lc-agent.py", "w", encoding="utf-8") as f:
    f.write(code)
try:
    os.unlink("/tmp/lc-agent.ready")
except OSError:
    pass
devnull = open("/dev/null", "rb")
logf = open("/tmp/lc-agent.log", "wb")
subprocess.Popen(
    [sys.executable, "-u", "/tmp/lc-agent.py"],
    stdin=devnull, stdout=logf, stderr=logf, start_new_session=True, close_fds=True,
)
for _ in range(100):
    if os.path.exists("/tmp/lc-agent.ready"):
        break
    time.sleep(0.05)
else:
    raise SystemExit("lc-agent failed to start")

# Discover guest eth0 IPv4 CIDR, gateway IP, and learned gateway MAC directly
# via Linux SIOCGIFADDR/SIOCGIFNETMASK + /proc/net/{route,arp} (slim python
# guest images omit iproute2 `ip`).
guest_ip, prefix, gw_ip, mac = "", "", "", ""
try:
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    ifr = struct.pack("256s", b"eth0")
    guest_ip = socket.inet_ntoa(fcntl.ioctl(s.fileno(), 0x8915, ifr)[20:24])
    mask_bytes = fcntl.ioctl(s.fileno(), 0x891B, ifr)[20:24]
    prefix = str(bin(int.from_bytes(mask_bytes, "big")).count("1"))
    s.close()
except Exception:
    pass
try:
    with open("/proc/net/route", "r", encoding="utf-8") as rf:
        for line in rf.readlines()[1:]:
            cols = line.split()
            if len(cols) >= 3 and cols[0] == "eth0" and cols[1] == "00000000":
                gw_ip = socket.inet_ntoa(struct.pack("<I", int(cols[2], 16)))
                break
except Exception:
    pass
if gw_ip:
    try:
        with open("/proc/net/arp", "r", encoding="utf-8") as af:
            for line in af.readlines()[1:]:
                cols = line.split()
                if len(cols) >= 4 and cols[0] == gw_ip and ":" in cols[3] and cols[3] != "00:00:00:00:00:00":
                    mac = cols[3]
                    break
    except Exception:
        pass
print(f"{guest_ip}|{prefix}|{gw_ip}|{mac}")
' "$GUEST_LIFECYCLE_AGENT_PY" | tail -n1
}

# Invoke GUEST_LIFECYCLE_AGENT_PY over Firecracker virtio-vsock (`CONNECT 19444`,
# exact same UDS framing as fsb-guest-control:1234) with automatic netns-TCP
# fallback. Outputs JSON augmented with `rpc_ms` and `transport`.
lc_guest_rpc() { # <host_jail_dir> <vsock_uds_rel> <netns_file_or_empty> <guest_ip> <json_req>
	python3 - "$1" "$2" "$3" "$4" "$5" <<'PY'
import ctypes, json, os, socket, sys, time

jail_dir, vsock_rel, netns_path, guest_ip, req_raw = sys.argv[1:6]
payload = (req_raw.strip() + "\n").encode("utf-8")

def recv_line(sock):
    buf = b""
    while b"\n" not in buf:
        chunk = sock.recv(4096)
        if not chunk:
            raise RuntimeError("EOF waiting for guest RPC reply")
        buf += chunk
    return buf.split(b"\n", 1)[0]

if vsock_rel:
    uds_path = os.path.join(jail_dir, vsock_rel.lstrip("/"))
    if os.path.exists(uds_path):
        last_exc = None
        for attempt in range(8):
            try:
                t0 = time.perf_counter()
                # Jail root paths exceed Linux UNIX_PATH_MAX (108 bytes); open
                # the parent directory fd and connect via /proc/self/fd/<fd>/...
                # (mirrors fast-sandbox internal/guestcontrol/client.go).
                dir_fd = os.open(os.path.dirname(uds_path), os.O_RDONLY | os.O_DIRECTORY)
                short_uds = f"/proc/self/fd/{dir_fd}/{os.path.basename(uds_path)}"
                s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
                s.settimeout(15.0)
                try:
                    s.connect(short_uds)
                    s.sendall(b"CONNECT 19444\n")
                    ack = recv_line(s).decode("utf-8", "replace")
                    if not ack.startswith("OK "):
                        raise RuntimeError(f"bad vsock ack: {ack!r}")
                    s.sendall(payload)
                    raw_resp = recv_line(s)
                finally:
                    s.close()
                    os.close(dir_fd)
                rpc_ms = round((time.perf_counter() - t0) * 1000.0, 2)
                resp = json.loads(raw_resp.decode("utf-8"))
                if not resp.get("ok"):
                    raise SystemExit(f"guest vsock RPC error: {resp}")
                resp["rpc_ms"] = rpc_ms
                resp["transport"] = "vsock"
                print(json.dumps(resp))
                raise SystemExit(0)
            except SystemExit:
                raise
            except Exception as exc:
                last_exc = exc
                time.sleep(0.025)
        sys.stderr.write(f"[lc_guest_rpc] vsock fallback triggered on {uds_path}: {last_exc}\n")
        if not netns_path or not guest_ip:
            raise SystemExit(f"vsock RPC failed on {uds_path}: {last_exc}")

if not netns_path or not guest_ip:
    raise SystemExit("neither vsock socket nor fallback netns+guest_ip available")

r_fd, w_fd = os.pipe()
pid = os.fork()
if pid == 0:
    os.close(r_fd)
    try:
        libc = ctypes.CDLL("libc.so.6", use_errno=True)
        ns_fd = os.open(netns_path, os.O_RDONLY)
        if libc.setns(ctypes.c_int(ns_fd), ctypes.c_int(0x40000000)) != 0:
            err = ctypes.get_errno()
            raise OSError(err, f"setns({netns_path}): {os.strerror(err)}")
        os.close(ns_fd)
        t0 = time.perf_counter()
        s = socket.create_connection((guest_ip, 19444), timeout=15.0)
        try:
            s.sendall(payload)
            raw_resp = recv_line(s)
        finally:
            s.close()
        rpc_ms = round((time.perf_counter() - t0) * 1000.0, 2)
        resp = json.loads(raw_resp.decode("utf-8"))
        resp["rpc_ms"] = rpc_ms
        resp["transport"] = "tcp-netns"
        os.write(w_fd, (json.dumps(resp) + "\n").encode("utf-8"))
        os.close(w_fd)
        os._exit(0)
    except Exception as exc:
        os.write(w_fd, (json.dumps({"ok": False, "error": str(exc)}) + "\n").encode("utf-8"))
        os.close(w_fd)
        os._exit(1)

os.close(w_fd)
data = os.fdopen(r_fd, "rb").read()
_, st = os.waitpid(pid, 0)
resp = json.loads(data.decode("utf-8"))
if st != 0 or not resp.get("ok"):
    raise SystemExit(f"guest netns-TCP RPC failed: {resp}")
print(json.dumps(resp))
PY
}

# Measure lease acquisition / update / release + boundary fdatasync on host JuiceFS.
jfs_lease_op() { # <host_claim_dir> <op:acquire_new|pause_update|resume_verify|delete_release> <sandbox_uid> <fs_uuid> [expected_epoch]
	python3 - "$1" "$2" "$3" "$4" "${5:-1}" <<'PY'
import errno, fcntl, json, os, sys, time

claim_dir, op, sbx_uid, fs_uuid, exp_epoch = sys.argv[1], sys.argv[2], sys.argv[3], sys.argv[4], int(sys.argv[5])
t0 = time.perf_counter()
os.makedirs(os.path.join(claim_dir, "leases"), exist_ok=True)
lock_path = os.path.join(claim_dir, "lock")
meta_path = os.path.join(claim_dir, "meta.json")
rw_path = os.path.join(claim_dir, "leases", "rw.json")
img_path = os.path.join(claim_dir, "disk.ext4")

def sync_write_json(path, obj):
    tmp = path + ".tmp"
    fd = os.open(tmp, os.O_CREAT | os.O_WRONLY | os.O_TRUNC, 0o640)
    try:
        os.write(fd, json.dumps(obj).encode("utf-8"))
        os.fdatasync(fd)
    finally:
        os.close(fd)
    os.replace(tmp, path)

if op == "acquire_new":
    lfd = os.open(lock_path, os.O_CREAT | os.O_RDWR, 0o640)
    try:
        fcntl.flock(lfd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        epoch = 1
        if os.path.exists(meta_path):
            meta = json.loads(open(meta_path, "r", encoding="utf-8").read())
            epoch = int(meta.get("volumeEpoch", 0)) + 1
        sync_write_json(meta_path, {"fsUuid": fs_uuid, "volumeEpoch": epoch, "createdBySandboxUID": sbx_uid, "needsRecovery": False})
        sync_write_json(rw_path, {"sandboxUID": sbx_uid, "state": "Running", "epoch": epoch})
    finally:
        os.close(lfd)
elif op == "pause_update":
    vfd = os.open(img_path, os.O_RDWR)
    try:
        os.fdatasync(vfd)
        if hasattr(os, "posix_fadvise"):
            os.posix_fadvise(vfd, 0, 0, getattr(os, "POSIX_FADV_DONTNEED", 4))
    finally:
        os.close(vfd)
    meta = json.loads(open(meta_path, "r", encoding="utf-8").read())
    sync_write_json(rw_path, {"sandboxUID": sbx_uid, "state": "Paused", "epoch": meta["volumeEpoch"]})
elif op == "resume_verify":
    lfd = os.open(lock_path, os.O_CREAT | os.O_RDWR, 0o640)
    try:
        fcntl.flock(lfd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        meta = json.loads(open(meta_path, "r", encoding="utf-8").read())
        got_epoch = int(meta["volumeEpoch"])
        if got_epoch != exp_epoch:
            raise SystemExit(f"volumeEpoch mismatch on Resume: {got_epoch} != {exp_epoch}")
        sync_write_json(rw_path, {"sandboxUID": sbx_uid, "state": "Running", "epoch": exp_epoch})
    finally:
        os.close(lfd)
elif op == "delete_release":
    vfd = os.open(img_path, os.O_RDWR)
    try:
        os.fdatasync(vfd)
        if hasattr(os, "posix_fadvise"):
            os.posix_fadvise(vfd, 0, 0, getattr(os, "POSIX_FADV_DONTNEED", 4))
    finally:
        os.close(vfd)
    if os.path.exists(rw_path):
        os.unlink(rw_path)
else:
    raise SystemExit(f"unknown op {op}")

print(f"{(time.perf_counter() - t0) * 1000.0:.2f}")
PY
}

stage_lifecycle_overhead_and_pause_resume() {
	# Measure end-to-end overhead across all 4 sandbox lifecycle chains:
	#   1. Create (New Volume vs Warm Existing Attach vs Cross-Node Cold Attach)
	#   2. Pause  (vsock FIFREEZE -> Firecracker snapshot/create -> host fdatasync -> immediate cold e2fsck -fn)
	#   3. Resume (Cross-Mount zero-cache Firecracker snapshot/load WITHOUT PUT /drives or mount -> vsock FITHAW -> pre-pause open fd & 500-file verify)
	#   4. Delete (vsock syncfs+umount flushing un-fsynced commit=30 guest page cache -> VMM stop -> host fdatasync & lease release -> cold debugfs verify)
	local t_sbx0 created_lc sbx_lc_id
	t_sbx0="$(now_ms)"
	created_lc="$(osb_api sandbox create --template "$TEMPLATE_ID" --timeout 30m -o json)"
	sbx_lc_id="$(jq -er '.id | strings | select(length > 0)' <<<"$created_lc")"
	POC_SANDBOX_IDS+=("$sbx_lc_id")
	VERIFY_ID="$sbx_lc_id"
	wait_for "lifecycle sandbox ($sbx_lc_id) serving execd" 60 execd_ping_ok
	local baseline_sandbox_create_ms=$(( ($(now_ms) - t_sbx0) / 1000000 ))

	resolve_sandbox_runtime_context "$sbx_lc_id"
	local lc_uid="$CTX_UID" lc_jail="$CTX_HOST_JAIL" lc_fpid="$CTX_FASTLET_PID" lc_fcpid="$CTX_FC_PID" lc_host_sr
	if [[ -n "$CTX_ROLE" ]]; then
		lc_host_sr="${XFS_MOUNT_POINT:-/var/lib/fast-sandbox}/$CTX_ROLE/firecracker"
	else
		lc_host_sr="${XFS_MOUNT_POINT:-/var/lib/fast-sandbox}/firecracker"
	fi

	local net_info guest_ip prefix_len gw_ip gw_mac
	net_info="$(start_guest_lifecycle_agent "$sbx_lc_id")"
	IFS='|' read -r guest_ip prefix_len gw_ip gw_mac <<<"$net_info"

	local vm_cfg iface_id vsock_uds root_rel
	vm_cfg="$(fc_api_call "$lc_jail" GET "/vm/config")"
	iface_id="$(jq -r '.["network-interfaces"][0].iface_id // "eth0"' <<<"$vm_cfg")"
	vsock_uds="$(jq -r '.vsock.uds_path // empty' <<<"$vm_cfg")"
	root_rel="$(jq -r '.drives[0].path_on_host // "rootfs.img"' <<<"$vm_cfg")"
	root_rel="${root_rel#/}"

	# Verify low-latency vsock/netns RPC channel before starting timed Create path.
	lc_guest_rpc "$lc_jail" "$vsock_uds" "/proc/${lc_fcpid}/ns/net" "$guest_ip" '{"cmd":"ping"}' >/dev/null

	# --- 1. CREATE CHAIN (First-time New Volume) ---
	local lc_claim_rel="volumes/${RESOURCE_NS}/poc-lc-${POC_RUN_ID}"
	local lc_claim_ns_a="${JFS_MNT_A}/${lc_claim_rel}"
	local lc_claim_host_a="/proc/${SBX1_FPID}/root${lc_claim_ns_a}"
	local lc_uuid
	lc_uuid="$(python3 -c 'import sys, uuid; print(uuid.uuid5(uuid.NAMESPACE_URL, f"opensandbox-lc/{sys.argv[1]}"))' "$POC_RUN_ID")"

	local c_lease_ms c_clone_ms c_stamp_ms c_bind_ms c_put_ms c_mount_json c_vsock_mount_ms c_guest_mount_ms c_transport
	c_lease_ms="$(jfs_lease_op "$lc_claim_host_a" "acquire_new" "$lc_uid" "$lc_uuid")"

	local t0
	t0="$(now_ms)"
	jfs_clone_file "$SBX1_FPID" "$JFS_MNT_A/.seeds/ext4-${POC_VOL_SIZE}.seed" "${lc_claim_ns_a}/disk.ext4.tmp"
	c_clone_ms="$(awk "BEGIN {printf \"%.2f\", ($(now_ms) - $t0) / 1000000.0}")"

	c_stamp_ms="$(stamp_ext4_uuid_raw "${lc_claim_host_a}/disk.ext4.tmp" "$lc_uuid")"
	mv "${lc_claim_host_a}/disk.ext4.tmp" "${lc_claim_host_a}/disk.ext4"

	# Ensure lifecycle sandbox's fastlet also mounts JuiceFS when placed on the other Kind node.
	local lc_jfs_mnt
	if [[ "$lc_fpid" == "$SBX1_FPID" ]]; then
		lc_jfs_mnt="$JFS_MNT_A"
	elif [[ "$lc_fpid" == "$SBX2_FPID" ]]; then
		lc_jfs_mnt="$JFS_MNT_B"
	else
		ensure_jfs_mounted_in_fastlet "$lc_fpid" "$lc_host_sr" "node-lc-src"
		lc_jfs_mnt="$ENSURED_JFS_MNT"
	fi

	t0="$(now_ms)"
	bind_into_fc_jail "$lc_fpid" "$lc_fcpid" "${lc_jfs_mnt}/${lc_claim_rel}/disk.ext4" "$lc_jail" "vol-lc.img" "0"
	c_bind_ms="$(awk "BEGIN {printf \"%.2f\", ($(now_ms) - $t0) / 1000000.0}")"

	local lc_drive_payload
	lc_drive_payload="$(jq -n '{drive_id:"vol_lc",path_on_host:"/volumes/vol-lc.img",is_root_device:false,is_read_only:false,io_engine:"Sync",cache_type:"Unsafe"}')"
	t0="$(now_ms)"
	fc_put_drive "$lc_jail" "vol_lc" "$lc_drive_payload"
	c_put_ms="$(awk "BEGIN {printf \"%.2f\", ($(now_ms) - $t0) / 1000000.0}")"

	c_mount_json="$(lc_guest_rpc "$lc_jail" "$vsock_uds" "/proc/${lc_fcpid}/ns/net" "$guest_ip" \
		"$(jq -cn --arg u "$lc_uuid" '{cmd:"mount",uuid:$u,mount_path:"/mnt/lc-work",sub_path:"sub-lc",ro:false}')")"
	c_vsock_mount_ms="$(jq -r '.rpc_ms' <<<"$c_mount_json")"
	c_guest_mount_ms="$(jq -r '.guest_ms' <<<"$c_mount_json")"
	c_transport="$(jq -r '.transport' <<<"$c_mount_json")"

	# --- 2. PAUSE CHAIN (FIFREEZE -> Firecracker Checkpoint -> Host fdatasync -> Cold e2fsck -fn) ---
	local stage_dirty_json pre_pause_sha
	stage_dirty_json="$(lc_guest_rpc "$lc_jail" "$vsock_uds" "/proc/${lc_fcpid}/ns/net" "$guest_ip" \
		'{"cmd":"stage_dirty","mount_path":"/mnt/lc-work","n_files":500}')"
	pre_pause_sha="$(jq -r '.expected_sha' <<<"$stage_dirty_json")"

	local p_freeze_json p_freeze_rpc_ms p_freeze_guest_ms p_fc_vcpu_ms p_fc_snap_ms p_host_sync_ms
	p_freeze_json="$(lc_guest_rpc "$lc_jail" "$vsock_uds" "/proc/${lc_fcpid}/ns/net" "$guest_ip" \
		"$(jq -cn --arg u "$lc_uuid" '{cmd:"freeze",uuid:$u}')")"
	p_freeze_rpc_ms="$(jq -r '.rpc_ms' <<<"$p_freeze_json")"
	p_freeze_guest_ms="$(jq -r '.guest_ms' <<<"$p_freeze_json")"

	t0="$(now_ms)"
	fc_api_call "$lc_jail" PATCH "/vm" '{"state":"Paused"}' >/dev/null
	p_fc_vcpu_ms="$(awk "BEGIN {printf \"%.2f\", ($(now_ms) - $t0) / 1000000.0}")"

	t0="$(now_ms)"
	fc_api_call "$lc_jail" PUT "/snapshot/create" \
		'{"snapshot_type":"Full","snapshot_path":"/lc-vmstate.snap","mem_file_path":"/lc-mem.snap"}' >/dev/null
	p_fc_snap_ms="$(awk "BEGIN {printf \"%.2f\", ($(now_ms) - $t0) / 1000000.0}")"

	p_host_sync_ms="$(jfs_lease_op "/proc/${lc_fpid}/root${lc_jfs_mnt}/${lc_claim_rel}" "pause_update" "$lc_uid" "$lc_uuid")"

	# Stage restore chroot on same XFS filesystem (O(1) rename + reflink) BEFORE deleting source sandbox.
	local restore_jail="${lc_host_sr}/poc-restore-jail-${POC_RUN_ID}"
	POC_HOST_STAGE_DIRS+=("$restore_jail")
	mkdir -p "$restore_jail/dev" "$restore_jail/volumes" "$restore_jail/snapshots"
	if [[ -d "$lc_jail/dev" ]]; then
		cp -a "$lc_jail/dev/." "$restore_jail/dev/" 2>/dev/null || true
	fi
	for dnode in kvm urandom null zero; do
		[[ -e "$restore_jail/dev/$dnode" ]] || cp -a "/dev/$dnode" "$restore_jail/dev/$dnode"
	done
	if [[ ! -e "$restore_jail/dev/net/tun" ]]; then
		mkdir -p "$restore_jail/dev/net"
		cp -a /dev/net/tun "$restore_jail/dev/net/tun"
	fi
	if [[ -n "$vsock_uds" ]]; then
		mkdir -p "$restore_jail/$(dirname "${vsock_uds#/}")"
		rm -f "$restore_jail/${vsock_uds#/}"
	fi
	cp -L "/proc/${lc_fcpid}/exe" "$restore_jail/firecracker"
	chmod 0755 "$restore_jail/firecracker"
	mkdir -p "$restore_jail/$(dirname "$root_rel")"
	cp --reflink=auto "$lc_jail/$root_rel" "$restore_jail/$root_rel"
	mv "$lc_jail/lc-vmstate.snap" "$restore_jail/lc-vmstate.snap"
	mv "$lc_jail/lc-mem.snap" "$restore_jail/lc-mem.snap"

	server_api DELETE "/sandboxes/$sbx_lc_id" >/dev/null
	VERIFY_ID="$sbx_lc_id"
	wait_for "paused source sandbox ($sbx_lc_id) reaped before cross-mount Resume" 60 verify_sandbox_gone

	# Verify OSEP-0037 Requirement 1: right after Pause (FIFREEZE + fdatasync),
	# a fresh cold JuiceFS client passes `e2fsck -fn` cleanly with zero journal errors.
	ensure_jfs_mounted_in_fastlet "$SBX2_FPID" "$SBX2_HOST_SR" "node-lc-fsck"
	local jfs_mnt_fsck="$ENSURED_JFS_MNT"
	nsenter -t "$SBX2_FPID" -m -p -- e2fsck -fn "${jfs_mnt_fsck}/${lc_claim_rel}/disk.ext4" >/dev/null \
		|| die "e2fsck -fn failed immediately after Pause (FIFREEZE + host fdatasync)"

	# --- 3. RESUME CHAIN (Brand-new cold JuiceFS mount, ZERO PUT /drives, ZERO mount!) ---
	ensure_jfs_mounted_in_fastlet "$SBX2_FPID" "$SBX2_HOST_SR" "node-lc-resume"
	local jfs_mnt_resume="$ENSURED_JFS_MNT"
	local lc_claim_host_resume="/proc/${SBX2_FPID}/root${jfs_mnt_resume}/${lc_claim_rel}"

	local r_lease_ms r_prebind_ms r_fc_load_ms r_fc_vcpu_ms r_thaw_json r_thaw_rpc_ms r_thaw_guest_ms r_transport
	r_lease_ms="$(jfs_lease_op "$lc_claim_host_resume" "resume_verify" "$lc_uid" "$lc_uuid" "1")"

	local lc_netns="poc-lc-ns-${POC_RUN_ID}"
	POC_NETNS_LIST+=("$lc_netns")
	ip netns add "$lc_netns"
	ip -n "$lc_netns" link set lo up
	ip -n "$lc_netns" tuntap add dev poc-tap0 mode tap
	ip -n "$lc_netns" link set dev poc-tap0 address "${gw_mac:-02:00:00:00:00:02}"
	ip -n "$lc_netns" link set dev poc-tap0 up
	ip netns exec "$lc_netns" sysctl -qw net.ipv4.conf.poc-tap0.proxy_arp=1 net.ipv4.ip_forward=1 >/dev/null 2>&1 || true
	if [[ -n "$gw_ip" ]]; then
		ip -n "$lc_netns" addr add "${gw_ip}/32" dev poc-tap0 2>/dev/null || true
	fi
	if [[ -n "$guest_ip" ]]; then
		ip -n "$lc_netns" route replace "${guest_ip}/32" dev poc-tap0 2>/dev/null || true
	fi

	# Spawn restored Firecracker VMM in private CLONE_NEWNS + isolated CLONE_NEWNET + chroot,
	# pre-binding cold-cache disk.ext4 at /volumes/vol-lc.img (exact PrepareRestoreJail flow).
	local launch_info resumed_fc_pid
	launch_info="$(python3 - "$SBX2_FPID" "${jfs_mnt_resume}/${lc_claim_rel}/disk.ext4" "$restore_jail" "/var/run/netns/${lc_netns}" "poc-lc-${POC_RUN_ID:0:12}" <<'PY'
import ctypes, os, sys, time

fpid, ns_img, restore_jail, netns_file, vm_id = sys.argv[1:6]
stub = os.path.join(restore_jail, "volumes", "vol-lc.img")
open(stub, "wb").close()

libc = ctypes.CDLL("libc.so.6", use_errno=True)
syscall = libc.syscall
syscall.restype = ctypes.c_long
libc.setns.argtypes = [ctypes.c_int, ctypes.c_int]
libc.setns.restype = ctypes.c_int
libc.unshare.argtypes = [ctypes.c_int]
libc.unshare.restype = ctypes.c_int

SYS_open_tree, SYS_move_mount = 428, 429
AT_FDCWD, OPEN_TREE_CLONE, O_CLOEXEC, MOVE_MOUNT_F_EMPTY_PATH = -100, 1, 0o2000000, 0x4
CLONE_NEWNS, CLONE_NEWNET = 0x00020000, 0x40000000

host_mnt_fd = os.open("/proc/self/ns/mnt", os.O_RDONLY)
fastlet_mnt_fd = os.open(f"/proc/{fpid}/ns/mnt", os.O_RDONLY)
netns_fd = os.open(netns_file, os.O_RDONLY)
r_fd, w_fd = os.pipe()

pid = os.fork()
if pid == 0:
    os.close(r_fd)
    try:
        t0 = time.perf_counter()
        if libc.setns(fastlet_mnt_fd, CLONE_NEWNS) != 0:
            raise OSError(ctypes.get_errno(), "setns fastlet mnt")
        tree_fd = syscall(ctypes.c_long(SYS_open_tree), ctypes.c_int(AT_FDCWD), ctypes.c_char_p(ns_img.encode()), ctypes.c_uint(OPEN_TREE_CLONE | O_CLOEXEC))
        if tree_fd < 0:
            raise OSError(ctypes.get_errno(), "open_tree")
        if libc.setns(host_mnt_fd, CLONE_NEWNS) != 0:
            raise OSError(ctypes.get_errno(), "setns host mnt")
        if libc.unshare(CLONE_NEWNS) != 0:
            raise OSError(ctypes.get_errno(), "unshare CLONE_NEWNS")
        # Make root rprivate so the bind-mount stays private to this VMM mntns.
        libc.mount.argtypes = [ctypes.c_char_p, ctypes.c_char_p, ctypes.c_char_p, ctypes.c_ulong, ctypes.c_void_p]
        libc.mount(None, b"/", None, ctypes.c_ulong(0x4000 | 0x40000), None)  # MS_REC | MS_PRIVATE
        rc = syscall(ctypes.c_long(SYS_move_mount), ctypes.c_int(tree_fd), ctypes.c_char_p(b""), ctypes.c_int(AT_FDCWD), ctypes.c_char_p(stub.encode()), ctypes.c_uint(MOVE_MOUNT_F_EMPTY_PATH))
        if rc != 0:
            raise OSError(ctypes.get_errno(), "move_mount")
        os.close(tree_fd)
        prebind_ms = (time.perf_counter() - t0) * 1000.0

        if libc.setns(netns_fd, CLONE_NEWNET) != 0:
            raise OSError(ctypes.get_errno(), "setns netns")
        for fd in (host_mnt_fd, fastlet_mnt_fd, netns_fd):
            os.close(fd)

        os.write(w_fd, f"{prebind_ms:.2f}\n".encode("utf-8"))
        os.close(w_fd)

        log_fd = os.open(os.path.join(restore_jail, "fc-resume.log"), os.O_CREAT | os.O_WRONLY | os.O_TRUNC, 0o640)
        null_fd = os.open("/dev/null", os.O_RDONLY)
        os.dup2(null_fd, 0)
        os.dup2(log_fd, 1)
        os.dup2(log_fd, 2)
        os.close(null_fd)
        os.close(log_fd)

        os.chroot(restore_jail)
        os.chdir("/")
        os.execv("/firecracker", ["firecracker", "--id", vm_id, "--api-sock", "/api.sock", "--enable-pci"])
    except Exception as exc:
        try:
            os.write(w_fd, f"ERR:{exc}\n".encode("utf-8"))
            os.close(w_fd)
        except OSError:
            pass
        os._exit(1)

for fd in (w_fd, host_mnt_fd, fastlet_mnt_fd, netns_fd):
    os.close(fd)
msg = os.fdopen(r_fd, "r", encoding="utf-8").readline().strip()
if msg.startswith("ERR:") or not msg:
    os.waitpid(pid, 0)
    raise SystemExit(f"failed to launch resumed Firecracker: {msg}")
for _ in range(200):
    if os.path.exists(os.path.join(restore_jail, "api.sock")):
        break
    time.sleep(0.01)
else:
    raise SystemExit("resumed Firecracker api.sock did not appear")
print(f"{pid}|{msg}")
PY
)"
	IFS='|' read -r resumed_fc_pid r_prebind_ms <<<"$launch_info"
	POC_EXTRA_PIDS+=("$resumed_fc_pid")

	local load_payload
	load_payload="$(jq -cn --arg iface "$iface_id" '{
		snapshot_path: "/lc-vmstate.snap",
		mem_backend: {backend_type: "File", backend_path: "/lc-mem.snap"},
		resume_vm: false,
		network_overrides: [{iface_id: $iface, host_dev_name: "poc-tap0"}]
	}')"
	t0="$(now_ms)"
	if ! fc_api_call "$restore_jail" PUT "/snapshot/load" "$load_payload" >/dev/null; then
		cat "$restore_jail/fc-resume.log" >&2 || true
		die "PUT /snapshot/load failed on restored Firecracker VM"
	fi
	r_fc_load_ms="$(awk "BEGIN {printf \"%.2f\", ($(now_ms) - $t0) / 1000000.0}")"

	t0="$(now_ms)"
	fc_api_call "$restore_jail" PATCH "/vm" '{"state":"Resumed"}' >/dev/null
	r_fc_vcpu_ms="$(awk "BEGIN {printf \"%.2f\", ($(now_ms) - $t0) / 1000000.0}")"

	r_thaw_json="$(lc_guest_rpc "$restore_jail" "$vsock_uds" "/var/run/netns/${lc_netns}" "$guest_ip" \
		"$(jq -cn --arg u "$lc_uuid" --arg sha "$pre_pause_sha" '{cmd:"thaw_and_verify",uuid:$u,mount_path:"/mnt/lc-work",n_files:500,expected_sha:$sha}')")"
	r_thaw_rpc_ms="$(jq -r '.rpc_ms' <<<"$r_thaw_json")"
	r_thaw_guest_ms="$(jq -r '.guest_ms' <<<"$r_thaw_json")"
	r_transport="$(jq -r '.transport' <<<"$r_thaw_json")"

	# --- 4. DELETE CHAIN (Guest dirty page-cache quiesce_unmount -> VMM stop -> Host fdatasync + lease release) ---
	local d_quiesce_json d_quiesce_rpc_ms d_quiesce_guest_ms d_vmm_stop_ms d_host_cleanup_ms
	d_quiesce_json="$(lc_guest_rpc "$restore_jail" "$vsock_uds" "/var/run/netns/${lc_netns}" "$guest_ip" \
		"$(jq -cn --arg u "$lc_uuid" '{cmd:"quiesce_unmount",uuid:$u,mount_path:"/mnt/lc-work",write_dirty_marker:true}')")"
	d_quiesce_rpc_ms="$(jq -r '.rpc_ms' <<<"$d_quiesce_json")"
	d_quiesce_guest_ms="$(jq -r '.guest_ms' <<<"$d_quiesce_json")"

	t0="$(now_ms)"
	kill -TERM "$resumed_fc_pid" 2>/dev/null || kill -9 "$resumed_fc_pid" 2>/dev/null || true
	while [[ -d "/proc/$resumed_fc_pid" ]]; do
		sleep 0.005
	done
	d_vmm_stop_ms="$(awk "BEGIN {printf \"%.2f\", ($(now_ms) - $t0) / 1000000.0}")"

	d_host_cleanup_ms="$(jfs_lease_op "$lc_claim_host_resume" "delete_release" "$lc_uid" "$lc_uuid")"
	ip netns delete "$lc_netns" 2>/dev/null || true
	rm -rf -- "$restore_jail"

	# Verify post-Delete durability on a brand-new cold JuiceFS mount: both the
	# pre-Pause/post-Resume open-fd file AND the un-fsynced pre-Delete file must exist!
	ensure_jfs_mounted_in_fastlet "$SBX2_FPID" "$SBX2_HOST_SR" "node-lc-verify"
	local jfs_mnt_verify="$ENSURED_JFS_MNT"
	nsenter -t "$SBX2_FPID" -m -p -- sh -ceu "
		e2fsck -fn '${jfs_mnt_verify}/${lc_claim_rel}/disk.ext4' >/dev/null
		rm -f /tmp/lc-inflight.out /tmp/lc-predel.out
		debugfs -R 'dump sub-lc/inflight-open-fd.txt /tmp/lc-inflight.out' '${jfs_mnt_verify}/${lc_claim_rel}/disk.ext4' >/dev/null 2>&1
		debugfs -R 'dump sub-lc/pre-delete-dirty.txt /tmp/lc-predel.out' '${jfs_mnt_verify}/${lc_claim_rel}/disk.ext4' >/dev/null 2>&1
		grep -qx 'pre-pause-unflushed-line' /tmp/lc-inflight.out
		grep -qx 'post-resume-same-open-fd-line' /tmp/lc-inflight.out
		grep -qx 'unflushed-guest-page-cache-survived-delete' /tmp/lc-predel.out
		rm -f /tmp/lc-inflight.out /tmp/lc-predel.out
	" || die "post-Delete cold durability verification failed"

	# --- 5. CREATE EXISTING-VOLUME COMPARISON (Cold Attach vs Warm Attach on SBX2_ID over vsock) ---
	local net2 guest_ip2 vm_cfg2 vsock_uds2
	net2="$(start_guest_lifecycle_agent "$SBX2_ID")"
	IFS='|' read -r guest_ip2 _ _ _ <<<"$net2"
	vm_cfg2="$(fc_api_call "$SBX2_JAIL" GET "/vm/config")"
	vsock_uds2="$(jq -r '.vsock.uds_path // empty' <<<"$vm_cfg2")"

	# Cold existing attach: use fresh `jfs_mnt_verify` (never mounted this ext4 in a VM yet).
	local cold_lease_ms cold_bind_ms cold_put_ms cold_mnt_json cold_vsock_mnt_ms warm_lease_ms warm_mnt_json warm_vsock_mnt_ms
	cold_lease_ms="$(jfs_lease_op "/proc/${SBX2_FPID}/root${jfs_mnt_verify}/${lc_claim_rel}" "acquire_new" "sbx2-cold" "$lc_uuid")"
	t0="$(now_ms)"
	bind_into_fc_jail "$SBX2_FPID" "$SBX2_FCPID" "${jfs_mnt_verify}/${lc_claim_rel}/disk.ext4" "$SBX2_JAIL" "vol-lc-exist.img" "0"
	cold_bind_ms="$(awk "BEGIN {printf \"%.2f\", ($(now_ms) - $t0) / 1000000.0}")"
	t0="$(now_ms)"
	fc_put_drive "$SBX2_JAIL" "vol_lc_exist" "$(jq -n '{drive_id:"vol_lc_exist",path_on_host:"/volumes/vol-lc-exist.img",is_root_device:false,is_read_only:false,io_engine:"Sync",cache_type:"Unsafe"}')"
	cold_put_ms="$(awk "BEGIN {printf \"%.2f\", ($(now_ms) - $t0) / 1000000.0}")"
	cold_mnt_json="$(lc_guest_rpc "$SBX2_JAIL" "$vsock_uds2" "/proc/${SBX2_FCPID}/ns/net" "$guest_ip2" \
		"$(jq -cn --arg u "$lc_uuid" '{cmd:"mount",uuid:$u,mount_path:"/mnt/lc-exist",sub_path:"sub-lc",ro:false}')")"
	cold_vsock_mnt_ms="$(jq -r '.rpc_ms' <<<"$cold_mnt_json")"

	# Unmount inside guest, then re-acquire & re-mount on the now-warm local JuiceFS cache.
	lc_guest_rpc "$SBX2_JAIL" "$vsock_uds2" "/proc/${SBX2_FCPID}/ns/net" "$guest_ip2" \
		"$(jq -cn --arg u "$lc_uuid" '{cmd:"quiesce_unmount",uuid:$u,mount_path:"/mnt/lc-exist",write_dirty_marker:false}')" >/dev/null
	jfs_lease_op "/proc/${SBX2_FPID}/root${jfs_mnt_verify}/${lc_claim_rel}" "delete_release" "sbx2-cold" "$lc_uuid" >/dev/null

	warm_lease_ms="$(jfs_lease_op "/proc/${SBX2_FPID}/root${jfs_mnt_verify}/${lc_claim_rel}" "acquire_new" "sbx2-warm" "$lc_uuid")"
	warm_mnt_json="$(lc_guest_rpc "$SBX2_JAIL" "$vsock_uds2" "/proc/${SBX2_FCPID}/ns/net" "$guest_ip2" \
		"$(jq -cn --arg u "$lc_uuid" '{cmd:"mount",uuid:$u,mount_path:"/mnt/lc-exist",sub_path:"sub-lc",ro:false}')")"
	warm_vsock_mnt_ms="$(jq -r '.rpc_ms' <<<"$warm_mnt_json")"
	lc_guest_rpc "$SBX2_JAIL" "$vsock_uds2" "/proc/${SBX2_FCPID}/ns/net" "$guest_ip2" \
		"$(jq -cn --arg u "$lc_uuid" '{cmd:"quiesce_unmount",uuid:$u,mount_path:"/mnt/lc-exist",write_dirty_marker:false}')" >/dev/null
	jfs_lease_op "/proc/${SBX2_FPID}/root${jfs_mnt_verify}/${lc_claim_rel}" "delete_release" "sbx2-warm" "$lc_uuid" >/dev/null

	LIFECYCLE_JSON="$(python3 - \
		"$baseline_sandbox_create_ms" "$c_transport" "$r_transport" \
		"$c_lease_ms" "$c_clone_ms" "$c_stamp_ms" "$r_prebind_ms" "$c_put_ms" "$c_vsock_mount_ms" "$c_guest_mount_ms" \
		"$cold_lease_ms" "$cold_put_ms" "$cold_vsock_mnt_ms" \
		"$warm_lease_ms" "$warm_vsock_mnt_ms" \
		"$p_freeze_rpc_ms" "$p_freeze_guest_ms" "$p_fc_vcpu_ms" "$p_fc_snap_ms" "$p_host_sync_ms" \
		"$r_lease_ms" "$r_fc_load_ms" "$r_fc_vcpu_ms" "$r_thaw_rpc_ms" "$r_thaw_guest_ms" \
		"$d_quiesce_rpc_ms" "$d_quiesce_guest_ms" "$d_vmm_stop_ms" "$d_host_cleanup_ms" <<'PY'
import json, sys

(
    base_create, c_tr, r_tr,
    c_lease, c_clone, c_stamp, prebind, c_put, c_vmnt, c_gmnt,
    cold_lease, cold_put, cold_vmnt,
    warm_lease, warm_vmnt,
    p_frz_rpc, p_frz_g, p_vcpu, p_snap, p_hsync,
    r_lease, r_load, r_vcpu, r_thaw_rpc, r_thaw_g,
    d_q_rpc, d_q_g, d_stop, d_hclean,
) = sys.argv[1:]

f = lambda x: round(float(x), 2)
create_new_total = round(f(c_lease) + f(c_clone) + f(c_stamp) + f(prebind) + f(c_put) + f(c_vmnt), 2)
create_cold_total = round(f(cold_lease) + f(prebind) + f(cold_put) + f(cold_vmnt), 2)
create_warm_total = round(f(warm_lease) + f(prebind) + f(c_put) + f(warm_vmnt), 2)
pause_vol_delta = round(f(p_frz_rpc) + f(p_hsync), 2)
resume_vol_delta = round(f(r_lease) + f(prebind) + f(r_thaw_rpc), 2)
delete_vol_delta = round(f(d_q_rpc) + f(d_hclean), 2)

out = {
    "rpc_transport": {"create": c_tr, "resume": r_tr},
    "baseline_no_volume_ms": {
        "sandbox_create_e2e_ms": int(base_create),
        "fc_pause_and_snapshot_dump_ms": round(f(p_vcpu) + f(p_snap), 2),
        "fc_snapshot_load_and_resume_ms": round(f(r_load) + f(r_vcpu), 2),
        "fc_vmm_stop_ms": f(d_stop),
    },
    "create_new_volume_delta_ms": {
        "total_ms": create_new_total,
        "lease_acquire_ms": f(c_lease),
        "copy_file_range_clone_ms": f(c_clone),
        "raw_superblock_uuid_crc32c_stamp_ms": f(c_stamp),
        "pre_jail_bind_ms": f(prebind),
        "fc_put_drive_ms": f(c_put),
        "vsock_mount_rpc_ms": f(c_vmnt),
        "in_guest_pci_rescan_and_mount_ms": f(c_gmnt),
    },
    "create_existing_warm_delta_ms": {
        "total_ms": create_warm_total,
        "lease_acquire_ms": f(warm_lease),
        "pre_jail_bind_ms": f(prebind),
        "fc_put_drive_ms": f(c_put),
        "vsock_mount_rpc_ms": f(warm_vmnt),
    },
    "create_existing_cold_delta_ms": {
        "total_ms": create_cold_total,
        "lease_acquire_ms": f(cold_lease),
        "pre_jail_bind_ms": f(prebind),
        "fc_put_drive_ms": f(cold_put),
        "vsock_mount_rpc_ms": f(cold_vmnt),
    },
    "pause_volume_delta_ms": {
        "total_ms": pause_vol_delta,
        "vsock_fifreeze_rpc_ms": f(p_frz_rpc),
        "in_guest_fifreeze_ms": f(p_frz_g),
        "host_fdatasync_and_paused_lease_ms": f(p_hsync),
        "dirty_payload": "500 x 4KiB files (2MiB) + open un-fsynced fd",
    },
    "resume_cross_node_cold_delta_ms": {
        "total_ms": resume_vol_delta,
        "lease_and_epoch_verify_ms": f(r_lease),
        "pre_jail_bind_ms": f(prebind),
        "vsock_fithaw_rpc_ms": f(r_thaw_rpc),
        "in_guest_fithaw_ms": f(r_thaw_g),
    },
    "delete_volume_delta_ms": {
        "total_ms": delete_vol_delta,
        "vsock_quiesce_unmount_rpc_ms": f(d_q_rpc),
        "in_guest_syncfs_unmount_ms": f(d_q_g),
        "host_fdatasync_and_lease_release_ms": f(d_hclean),
        "dirty_payload": "100 x 4KiB un-fsynced files (400KiB) + marker",
    },
}
print(json.dumps(out))
PY
)"
	pass "4-chain lifecycle deltas verified (transport=${c_transport}/${r_transport}): ΔCreate(new/warm/cold)=$(jq -r '[.create_new_volume_delta_ms.total_ms, .create_existing_warm_delta_ms.total_ms, .create_existing_cold_delta_ms.total_ms] | map(tostring + "ms") | join(" / ")' <<<"$LIFECYCLE_JSON"), ΔPause=$(jq -r '.pause_volume_delta_ms.total_ms' <<<"$LIFECYCLE_JSON")ms, ΔResume=$(jq -r '.resume_cross_node_cold_delta_ms.total_ms' <<<"$LIFECYCLE_JSON")ms, ΔDelete=$(jq -r '.delete_volume_delta_ms.total_ms' <<<"$LIFECYCLE_JSON")ms"
}

stage_emit_report() {
	mkdir -p "$LOGS_DIR"
	JFS_VERSION="$JFS_VERSION" \
	JFS_BLOCK_SIZE_KIB="$JFS_BLOCK_SIZE_KIB" \
	POC_VOL_SIZE="$POC_VOL_SIZE" \
	POC_SMALL_FILES="$POC_SMALL_FILES" \
	POC_FILE_BYTES="$POC_FILE_BYTES" \
	POC_FSYNC_OPS="$POC_FSYNC_OPS" \
	T_SEED_MKFS_MS="$T_SEED_MKFS_MS" \
	T_CLONE_MS="$T_CLONE_MS" \
	T_UUID_STAMP_MS="$T_UUID_STAMP_MS" \
	CLONE_OBJ_PUTS="$CLONE_OBJ_PUTS" \
	T_BIND_MS="$T_BIND_MS" \
	T_PUT_DRIVE_MS="$T_PUT_DRIVE_MS" \
	T_GUEST_MOUNT_MS="$T_GUEST_MOUNT_MS" \
	T_HOST_CLI_MOUNT_MS="$T_HOST_CLI_MOUNT_MS" \
	T_BOUNDARY_FSYNC_MS="$T_BOUNDARY_FSYNC_MS" \
	POSIX_FUSE_OPS="$POSIX_FUSE_OPS" \
	POSIX_META_TXNS="$POSIX_META_TXNS" \
	POSIX_OBJ_PUTS="$POSIX_OBJ_PUTS" \
	UNSAFE_FUSE_OPS="$UNSAFE_FUSE_OPS" \
	UNSAFE_META_TXNS="$UNSAFE_META_TXNS" \
	UNSAFE_OBJ_PUTS="$UNSAFE_OBJ_PUTS" \
	SYNC_FUSE_OPS="$SYNC_FUSE_OPS" \
	SYNC_META_TXNS="$SYNC_META_TXNS" \
	SYNC_OBJ_PUTS="$SYNC_OBJ_PUTS" \
	python3 - "$POC_REPORT_JSON" "$POC_REPORT_MD" \
		"$BENCH_HOST_POSIX_JSON" "$BENCH_VIRTIO_UNSAFE_JSON" "$BENCH_VIRTIO_SYNC_JSON" \
		"$UPGRADE_IO_JSON" "$LIFECYCLE_JSON" <<'PY'
import json, os, sys

json_path, md_path = sys.argv[1], sys.argv[2]
posix = json.loads(sys.argv[3])
unsafe = json.loads(sys.argv[4])
sync_b = json.loads(sys.argv[5])
upg = json.loads(sys.argv[6])
lc = json.loads(sys.argv[7])
env = os.environ

report = {
    "config": {
        "jfs_version": env["JFS_VERSION"],
        "block_size_kib": int(env["JFS_BLOCK_SIZE_KIB"]),
        "vol_size": env["POC_VOL_SIZE"],
        "small_files": int(env["POC_SMALL_FILES"]),
        "file_bytes": int(env["POC_FILE_BYTES"]),
        "fsync_ops": int(env["POC_FSYNC_OPS"]),
    },
    "provisioning_ms": {
        "cold_seed_mkfs_ms": int(env["T_SEED_MKFS_MS"]),
        "copy_file_range_clone_ms": int(env["T_CLONE_MS"]),
        "uuid_stamp_ms": float(env["T_UUID_STAMP_MS"]),
        "clone_s3_puts": int(env["CLONE_OBJ_PUTS"]),
        "jail_bind_ms": int(env["T_BIND_MS"]),
        "firecracker_put_drive_ms": int(env["T_PUT_DRIVE_MS"]),
        "guest_pci_rescan_mount_ms": float(env["T_GUEST_MOUNT_MS"]),
        "host_cli_mount_roundtrip_ms": int(env["T_HOST_CLI_MOUNT_MS"]),
        "boundary_fdatasync_ms": int(env["T_BOUNDARY_FSYNC_MS"]),
    },
    "benchmarks": {
        "host_direct_juicefs_posix": {**posix, "fuse_ops": int(env["POSIX_FUSE_OPS"]), "meta_txns": int(env["POSIX_META_TXNS"]), "s3_put_reqs": int(env["POSIX_OBJ_PUTS"])},
        "virtio_blk_juicefs_unsafe_default": {**unsafe, "fuse_ops": int(env["UNSAFE_FUSE_OPS"]), "meta_txns": int(env["UNSAFE_META_TXNS"]), "s3_put_reqs": int(env["UNSAFE_OBJ_PUTS"]), "boundary_fdatasync_ms": int(env["T_BOUNDARY_FSYNC_MS"])},
        "virtio_blk_juicefs_sync_writeback": {**sync_b, "fuse_ops": int(env["SYNC_FUSE_OPS"]), "meta_txns": int(env["SYNC_META_TXNS"]), "s3_put_reqs": int(env["SYNC_OBJ_PUTS"])},
    },
    "smooth_upgrade": upg,
    "lifecycle_impact": lc,
}
with open(json_path, "w", encoding="utf-8") as f:
    json.dump(report, f, indent=2)

lc_md = ""
if lc:
    cn = lc["create_new_volume_delta_ms"]
    cw = lc["create_existing_warm_delta_ms"]
    cc = lc["create_existing_cold_delta_ms"]
    pv = lc["pause_volume_delta_ms"]
    rv = lc["resume_cross_node_cold_delta_ms"]
    dv = lc["delete_volume_delta_ms"]
    bs = lc["baseline_no_volume_ms"]
    tr = lc["rpc_transport"]
    lc_md = f"""
## 4. End-to-End Sandbox Lifecycle Impact (`Create` / `Pause` / `Resume` / `Delete`, RPC: `{tr['create']}` -> `{tr['resume']}`)
| Lifecycle Chain | Volume Overhead Delta (`Δ`) | Per-Step Breakdown | Baseline VMM / Sandbox Reference |
| :--- | :--- | :--- | :--- |
| **`Create` (First-Time New Volume)** | **`+{cn['total_ms']} ms`** | `lease={cn['lease_acquire_ms']}ms` + `copy_file_range={cn['copy_file_range_clone_ms']}ms` + `raw_sb_uuid_crc32c={cn['raw_superblock_uuid_crc32c_stamp_ms']}ms` + `prebind={cn['pre_jail_bind_ms']}ms` + `PUT /drives={cn['fc_put_drive_ms']}ms` + `mount_rpc={cn['vsock_mount_rpc_ms']}ms` (`in_guest={cn['in_guest_pci_rescan_and_mount_ms']}ms`) | Sandbox E2E Create (no volume): `{bs['sandbox_create_e2e_ms']} ms` |
| **`Create` (Existing Volume — Warm Cache)** | **`+{cw['total_ms']} ms`** | `lease={cw['lease_acquire_ms']}ms` + `prebind={cw['pre_jail_bind_ms']}ms` + `PUT /drives={cw['fc_put_drive_ms']}ms` + `mount_rpc={cw['vsock_mount_rpc_ms']}ms` | — |
| **`Create` (Existing Volume — Cross-Node Cold Cache)** | **`+{cc['total_ms']} ms`** | `lease={cc['lease_acquire_ms']}ms` + `prebind={cc['pre_jail_bind_ms']}ms` + `PUT /drives={cc['fc_put_drive_ms']}ms` + `mount_rpc={cc['vsock_mount_rpc_ms']}ms` | — |
| **`Pause` (`FIFREEZE` + Host `fdatasync`, 2MiB dirty + open fd)** | **`+{pv['total_ms']} ms`** | `fifreeze_rpc={pv['vsock_fifreeze_rpc_ms']}ms` (`in_guest={pv['in_guest_fifreeze_ms']}ms`) + `host_fdatasync_lease={pv['host_fdatasync_and_paused_lease_ms']}ms` | Firecracker `Paused` + `snapshot/create`: `{bs['fc_pause_and_snapshot_dump_ms']} ms` |
| **`Resume` (Cross-Node Cold Cache, zero `PUT /drives` / `mount`)** | **`+{rv['total_ms']} ms`** | `lease_epoch={rv['lease_and_epoch_verify_ms']}ms` + `prebind={rv['pre_jail_bind_ms']}ms` + `fithaw_rpc={rv['vsock_fithaw_rpc_ms']}ms` (`in_guest={rv['in_guest_fithaw_ms']}ms`) | Firecracker `snapshot/load` + `Resumed`: `{bs['fc_snapshot_load_and_resume_ms']} ms` |
| **`Delete` (Pre-Stop `syncfs+umount` + Host `fdatasync`, 400KiB dirty)** | **`+{dv['total_ms']} ms`** | `quiesce_unmount_rpc={dv['vsock_quiesce_unmount_rpc_ms']}ms` (`in_guest={dv['in_guest_syncfs_unmount_ms']}ms`) + `host_fdatasync_cleanup={dv['host_fdatasync_and_lease_release_ms']}ms` | Firecracker VMM `SIGTERM` exit: `{bs['fc_vmm_stop_ms']} ms` |
"""

md = f"""# Phase 0 PoC Report: Host JuiceFS + Firecracker virtio-blk

## 1. Volume Provisioning & Hotplug Latency Breakdown
| Stage | Latency / Value |
| :--- | :--- |
| Cold Seed `mkfs.ext4` ({report['config']['vol_size']}) | `{report['provisioning_ms']['cold_seed_mkfs_ms']} ms` |
| **`copy_file_range` Zero-Copy Clone** | **`{report['provisioning_ms']['copy_file_range_clone_ms']} ms`** (S3 PUTs: `{report['provisioning_ms']['clone_s3_puts']}`) |
| Raw Superblock `UUIDv5` + `^CRC32C` Stamp | `{report['provisioning_ms']['uuid_stamp_ms']} ms` |
| Jail Mount-NS Injection (`open_tree` + `move_mount`) | `{report['provisioning_ms']['jail_bind_ms']} ms` |
| Firecracker `PUT /drives` | `{report['provisioning_ms']['firecracker_put_drive_ms']} ms` |
| Guest PCI Rescan + Raw UUID Match + `subPath` Mount | `{report['provisioning_ms']['guest_pci_rescan_mount_ms']} ms` (host `osb` CLI round-trip: `{report['provisioning_ms']['host_cli_mount_roundtrip_ms']} ms`) |
| Lifecycle Boundary `fdatasync` + `FADV_DONTNEED` | `{report['provisioning_ms']['boundary_fdatasync_ms']} ms` |

## 2. Small-File I/O Matrix ({posix['files']} x {posix['file_bytes']}B files + {posix['fsync_ops']} explicit fsyncs)
| Metric | Host Direct JuiceFS POSIX (FUSE) | **Firecracker `virtio-blk` (`juicefs-blk` Default)** | Firecracker `virtio-blk` (`juicefs-blk-sync`) |
| :--- | :--- | :--- | :--- |
| Bulk Create Latency (`ms`) | `{posix['create_ms']}` (`{posix['create_files_per_sec']} files/s`) | **`{unsafe['create_ms']}` (`{unsafe['create_files_per_sec']} files/s`)** | `{sync_b['create_ms']}` (`{sync_b['create_files_per_sec']} files/s`) |
| Warm `stat` Scan (`ms`) | `{posix['stat_ms']}` (`{posix['stat_ops_per_sec']} ops/s`) | **`{unsafe['stat_ms']}` (`{unsafe['stat_ops_per_sec']} ops/s`)** | `{sync_b['stat_ms']}` (`{sync_b['stat_ops_per_sec']} ops/s`) |
| Small-File Read (`ms`) | `{posix['read_ms']}` (`{posix['read_files_per_sec']} files/s`) | **`{unsafe['read_ms']}` (`{unsafe['read_files_per_sec']} files/s`)** | `{sync_b['read_ms']}` (`{sync_b['read_files_per_sec']} files/s`) |
| Explicit `fsync` Avg (`ms/op`) | `{posix['fsync_avg_ms']}` | **`{unsafe['fsync_avg_ms']}`** | `{sync_b['fsync_avg_ms']}` |
| FUSE Operation Count (`fuse.ops`) | `{report['benchmarks']['host_direct_juicefs_posix']['fuse_ops']}` | **`{report['benchmarks']['virtio_blk_juicefs_unsafe_default']['fuse_ops']}`** | `{report['benchmarks']['virtio_blk_juicefs_sync_writeback']['fuse_ops']}` |
| Metadata Engine Ops (`meta.ops` / `meta.txn`) | `{report['benchmarks']['host_direct_juicefs_posix']['meta_txns']}` | **`{report['benchmarks']['virtio_blk_juicefs_unsafe_default']['meta_txns']}`** | `{report['benchmarks']['virtio_blk_juicefs_sync_writeback']['meta_txns']}` |
| Object Storage PUT Reqs | `{report['benchmarks']['host_direct_juicefs_posix']['s3_put_reqs']}` | **`{report['benchmarks']['virtio_blk_juicefs_unsafe_default']['s3_put_reqs']}`** | `{report['benchmarks']['virtio_blk_juicefs_sync_writeback']['s3_put_reqs']}` |

## 3. Correctness & Operations Gates
- Consumer Preflight (`fuse` fstype, `st_dev`, `.jfs.config`/`.config` `Writeback=false` & `OpenCache=0`): **PASS**
- Live `execd` Session Continuity Across PCI Hotplug: **PASS**
- `RWO` / `ROX` Distributed `flock` Mutual-Exclusion Matrix: **PASS**
- Cross-Node Cold-Cache Handoff (`e2fsck -fn` + {posix['files']}-file Full SHA-256 Match): **PASS**
- Concurrent Multi-Sandbox `ROX` Mount (`MS_RDONLY` + `is_read_only` + `ext4 -o ro,noload` + `EROFS`): **PASS**
- Host JuiceFS Smooth Hot-Upgrade (`juicefs mount -d` `/dev/fuse` fd handoff): **{upg if upg else 'SKIPPED (external mount)'}**
- VMM Checkpoint `Pause -> Cross-Node Cold Resume -> Delete` (Open-FD Continuity & Pre-Delete Unflushed Cache Durability): **PASS**
{lc_md}"""
with open(md_path, "w", encoding="utf-8") as f:
    f.write(md)
print(md)
PY
	pass "PoC reports written to $POC_REPORT_JSON and $POC_REPORT_MD"
}

run_stage "prepare live sandbox & bootstrap host JuiceFS CE" stage_prepare_env
run_stage "benchmark seed mkfs vs copy_file_range zero-copy clone" stage_seed_and_clone
run_stage "verify live virtio-blk PCI hotplug & UUID subPath mount" stage_hotplug_and_session_continuity
run_stage "run small-file I/O benchmark matrix (POSIX vs Unsafe vs Writeback)" stage_small_file_benchmarks
run_stage "verify RWO/ROX lock matrix & zero-cache cross-node e2fsck coherence" stage_cross_node_coherence_and_locking
run_stage "verify concurrent multi-sandbox ROX mount & EROFS enforcement" stage_rox_multi_sandbox_concurrency
run_stage "verify host JuiceFS smooth remount hot-upgrade under live VM I/O" stage_live_smooth_upgrade
run_stage "benchmark Create/Pause/Resume/Delete lifecycle impact & cross-node checkpoint restore" stage_lifecycle_overhead_and_pause_resume
run_stage "emit JSON & Markdown PoC benchmark report" stage_emit_report
stage_summary
