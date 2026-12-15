---
title: In-Sandbox Privilege Reduction
description: Drop capabilities, enforce seccomp and Landlock allowlists, and isolate workload cgroups inside Linux sandboxes.
---

# In-Sandbox Privilege Reduction

Container runtimes ([Secure Container](/guides/secure-container), capability drops, container seccomp) define the outer ceiling of a sandbox, while every process inside the container normally inherits that full ceiling. **In-sandbox privilege reduction** adds a second layer inside Linux sandboxes: `execd` runs as PID 1 (`runtime.execd_run_as_init = true`, enabled by default) and launches user workloads (the image `ENTRYPOINT`, commands, shell sessions, and PTYs) through `opensandbox-launcher` with dropped capabilities, `no_new_privs`, a seccomp syscall denylist, and optional Landlock filesystem confinement.

Missing kernel features fail open per layer (`degraded` or `unsupported` on the capabilities endpoint) without blocking sandbox startup, whereas malformed TOML syntax or invalid capability names fail fast at startup.

## Quick Start

### 1. Create an isolation TOML file

Use the two-line baseline from [`components/execd/configs/isolation.hardened.toml`](https://github.com/opensandbox-group/OpenSandbox/blob/main/components/execd/configs/isolation.hardened.toml) (see [`isolation.example.toml`](https://github.com/opensandbox-group/OpenSandbox/blob/main/components/execd/configs/isolation.example.toml) for all defaults):

```toml
[hardening]
enabled = true   # Drop capabilities, set no_new_privs, apply seccomp denylist, strip execd tokens

[landlock]
enabled = true   # Enforce filesystem allowlist (requires Linux >= 5.13)
```

### 2. Deliver the config to sandboxes

Pick either image-baked delivery (self-service) or server-enforced delivery (operator-controlled):

::: code-group

```dockerfile [Bake into Image (Recommended)]
COPY isolation.toml /etc/opensandbox/isolation.toml
ENV EXECD_ISOLATION_CONFIG=/etc/opensandbox/isolation.toml
```

```toml [Server Config (Docker)]
[runtime]
execd_run_as_init = true
execd_isolation_config = "/etc/opensandbox/isolation.toml"

[docker]
sandbox_binds = [
  "/etc/opensandbox/isolation.toml:/etc/opensandbox/isolation.toml:ro",
]
```

:::

- **Kubernetes**: Mount the TOML read-only from a `ConfigMap` in your `BatchSandbox` or `Pool` Pod template and set `runtime.execd_isolation_config` on the server (setting `runtime.execd_isolation_config` overrides any caller-supplied `EXECD_ISOLATION_CONFIG`). Note: the `agent-sandbox` workload provider replaces Pod volumes, so bake the TOML into the image there. Always mount operator policy files **read-only**.

### 3. Verify active enforcement

```python
from opensandbox import SandboxSync

sbx = SandboxSync.create("your-hardened-image:latest", connection_config=config)
try:
    h = sbx.isolation.capabilities().hardening
    print(h.init_mode, h.signal_shield)                     # "pid1", True
    print(h.cap_drop.state, h.seccomp.state, h.landlock.state)  # "active" / "unsupported"
finally:
    sbx.destroy()
```

## Built-In Defaults and Configuration Reference

When `[hardening] enabled = true`:

- **Capabilities & `no_new_privs`**: Drops all effective capabilities, trims the bounding set (requires `CAP_SETPCAP` in the container ceiling), and sets `no_new_privs = 1`. The workload retains the image's UID/GID.
- **Credential scrubbing**: Strips `EXECD_ACCESS_TOKEN` and internal `execd` bootstrap variables before running user commands (`JUPYTER_TOKEN` and `EXECD_ENVS` remain available to the image `ENTRYPOINT` only).
- **Seccomp denylist**: Blocks `mount`, `umount2`, `chroot`, `pivot_root`, `ptrace`, `process_vm_readv`, `process_vm_writev`, `kcmp`, `init_module`, `finit_module`, `delete_module`, `bpf`, `seccomp`, `personality`, `add_key`, `request_key`, `keyctl`, `iopl`, `ioperm`, `reboot`, `syslog`, `swapon`, `swapoff`, `setns`, `unshare`, `name_to_handle_at`, `open_by_handle_at`, `userfaultfd`, `kexec_load`, `kexec_file_load`, and `acct`.
- **Landlock allowlist** (when `[landlock] enabled = true` on Linux >= 5.13): Grants read+exec to `/usr`, `/bin`, `/lib`, `/lib64`, `/etc`, `/opt`, `/proc/self`, `/proc/sys`; read+write to `/tmp`, `/run`, standard `/dev` devices, and `allowed_writable` (`/workspace`, `/mnt`, `/media`, `/data`).

::: warning Landlock and Forked `/proc/self` Tools
Landlock binds `/proc/self` to the initial process inode across `execve`. Forked child processes resolve `/proc/self` to a new PID directory outside the ruleset, so tools like `ps` will receive `EACCES`. Omit `[landlock]` if your workload depends on `ps`-style procfs inspection.
:::

| Section & Key | Default | Description |
|---|---|---|
| `allowed_writable` | `["/workspace", "/mnt", "/media", "/data"]` | Writable base paths for Landlock and [Isolation Sessions](/guides/isolation-sessions). **Replaces** the default list (no merging). |
| `[hardening] enabled` | `false` | Enable capability drop, `no_new_privs`, env scrubbing, and seccomp floor. Keep `runtime.execd_run_as_init = true` so `ENTRYPOINT` is also wrapped (otherwise layers report `degraded`). |
| `[hardening] keep_capabilities` | `[]` | Ambient `CAP_*` names retained across `execve` (for example, `["CAP_NET_RAW"]`; must still exist in the outer container ceiling). |
| `[seccomp] deny` | Built-in denylist | Custom syscall denylist (**replaces** the built-in list completely; `execve` is reserved and rejected when hardening is enabled). |
| `[landlock] enabled` | `false` | Enable Landlock filesystem confinement. |
| `[landlock] extra_writable` / `extra_readable` | `[]` | Extra paths granted read-write or read-exec. Every listed path **must exist** in the image or Landlock degrades off. |

## Optional process QoS

Add `[qos]` and/or `[qos.cgroup]` to the same TOML file to protect `execd` responsiveness when user workloads saturate CPU, memory, or PIDs:

```toml
[qos]
enabled = true
entrypoint = "standard"          # "standard" applies QoS to ENTRYPOINT; "high" keeps execd baseline
nice = 19                        # 1..19 (used when scheduler = "other")
scheduler = "other"              # "other" or "idle" (SCHED_IDLE)
oom_score_adj = 500              # 0..1000 (makes user workloads preferred OOM victims over execd)

[qos.cgroup]
enabled = true                   # Split execd (opensandbox-system) vs workloads (opensandbox-workload) on cgroup v2
auto_mount = true                # Auto-mount cgroup2 at /sys/fs/cgroup when unmounted (e.g. Firecracker guests)
workload_cpu_max_percent = 0     # 0 = 10:1 cpu.weight split (1000 vs 100); 1..99 also caps cpu.max
memory_reserve_bytes = 0         # 0 = auto reserve clamp(total/8, 32 MiB, 128 MiB) for opensandbox-system
workload_pids_max = 0            # 0 = reserve 128 PIDs when parent pids.max is finite
```

- `[qos]` alone requires no cgroup access and deprioritizes workload scheduling/OOM score on a best-effort basis.
- `[qos.cgroup]` enforces hard memory/PID headroom on delegated cgroup v2 containers and Fast Sandbox microVMs (`capabilities().hardening.cgroup_qos`). For untrusted workloads, combine `[qos.cgroup]` with a non-root user, `[hardening]`, and `[landlock]` so a `UID 0` process cannot modify `/sys/fs/cgroup` directly.
