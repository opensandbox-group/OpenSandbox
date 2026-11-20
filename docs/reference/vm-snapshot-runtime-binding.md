---
title: VM snapshot runtime binding
description: Verified runtime inventory and evidence boundary for OSEP-0015 VM snapshots.
---

# VM snapshot runtime binding

## November 17 revalidation

The Server is now `2/2` Ready with the optional Kubernetes SnapshotRecord
metadata backend. The single-writer/shared-repository restriction recorded
below describes the November 16 inventory, not the current metadata deployment.

The correctly addressed Pod checkpoint request still returns
`snapshot is not supported with vsock filesystem sharing`. The separate
standalone-task checkpoint/import experiment is runtime evidence only; it does
not establish CRI-managed Pod restore or execd continuity.

On node-221, a candidate copied from the effective Firecracker configuration
changes only `vsock_fs_daemon` to an empty string. Explicit `kata-runtime
--config <candidate> env` and `check --no-network-checks` both exited zero.
These commands validate parsing and host prerequisites; they create no Pod and
do not establish snapshot/restore support. Candidate SHA-256:
`d282cf9447cf5ebd0c47f684a71ff2e48720e31bc07ec2ba584d03af3f869fad`.

A temporary default-config switch was attempted on November 17 to create a
canary, but node-221 has no `kubectl`, so no canary Pod was created. The default
file was restored and its SHA-256 again matches
`68225a37f0f794aacfe8fb7a894306d47b1926e7ac476f82eae14d4a4c13c7f8`.
Do not use a temporary shared-default switch for future probes: a concurrently
created business Pod could read the candidate. The follow-up inventory found
no new node-221 CRI sandbox or Pod container start/finish since 15:35 CST;
containerd PID/restart count remained unchanged. This is observed evidence,
not a guarantee about unobserved historical events.

Existing RuntimeClasses still select the shared `kata-fc` handler. Under the
user-authorized node-221 deployment, the independent
`kata-fc-restore-canary` handler was loaded with the no-share configuration;
the shared handler and its configuration remained unchanged. A RuntimeClass
object alone cannot create a CRI handler; the handler must be loaded by
containerd.

The strict checkpoint-agent v3 was tested only in an isolated namespace and
allow-list. A real SandboxSnapshot was rejected before shim access with
`RUNTIME_INCOMPATIBLE` because the installed bundle lacks measured patch-set
and guest-agent digests. This verifies the fail-closed gate, not production
checkpoint acceptance. The temporary agent and test namespace were removed
after the check.

Master-219 currently reports only `runc` and `richrunc` through CRI and has no
Kata executable in the checked `/opt/kata` or PATH locations. It can continue
to host the Server; VM probes must stay pinned to a verified Kata node. A
future cross-node acceptance that includes master-219 also needs a compatible
runtime there.

The deployed binary contains restore-intent protocol strings, but that does
not prove a connected restore consumer. Standard Pod restore, complete measured
runtime fingerprints, portable archive content closure, execd continuity,
object-store integration, WarmMapping/leases, and artifact GC remain unaccepted.
The VM feature gates stay disabled.

## November 16 historical inventory

This page records the read-only inventory collected on **November 16, 2026**
from the existing `node-221` deployment. It is a binding record for the
OpenSandbox control-plane gate, not an approval to enable VM snapshots.

The subsequent live checkpoint probe at **18:33:47 Asia/Shanghai** failed in
the containerd protobuf decoder and caused a daemon crash followed by systemd
recovery. No archive was produced. The matching source binding has field 3
defined as `options Any` in its descriptor and `criu_state string` in its Go
struct. Do not repeat checkpoint requests on shared node 221. See the
[dated incident and validation record](/reference/osep-0015-validation-20261116)
for cleanup, impact observations and remaining work. The OpenSandbox offline
preflight detects this source inconsistency; it does not repair the runtime.

## Observed deployment

| Item | Observed value |
| --- | --- |
| Node | `node-221` (`172.28.8.221`) |
| containerd server | `60eef96af088d1da13a637d12ef4b09bade798da` (`github.com/containerd/containerd/v2`) |
| Kata runtime | `4.1.0`, commit `2450dcac1e2856f508c57c77a3eb90ea28f26269` |
| Firecracker | `1.12.1` |
| snapshotter | `devmapper` |
| CRI namespace | `k8s.io` |
| runtime handler | `kata-fc` (`io.containerd.kata.v2`) |
| Kata runtime config | `/opt/kata/share/defaults/kata-containers/configuration.toml` |
| checkpoint-specific handler | **Not configured** (`kata-fc-restore-canary` absent) |

The effective RuntimeClasses observed on the node point at `kata-fc`. The
existing Server Deployment has two replicas and no snapshot database volume;
VM capability therefore remains closed for this deployment until a reviewed
shared repository or isolated single-writer canary is provided.

## Measured BOM digests

The following SHA-256 values were collected read-only. The guest agent digest
and a complete archive content closure were not available.

| File | SHA-256 |
| --- | --- |
| `/usr/bin/containerd` | `627e4feda46592df384a2040cf4776ea0011036df7512eb272f932b8197c7b18` |
| `/opt/kata/bin/containerd-shim-kata-v2` | `e66a28eefbcfa58de8943f24f3ff16ab591948a60f909f0ae23a12daa94ec636` |
| `/opt/kata/bin/kata-runtime` | `bcd6800f6dbb538590c2b23559404941a9bba96c1b2b913ef16b85be995721ac` |
| `/opt/kata/bin/firecracker` | `b99ea49b8d8b7bfa307d3845585d6a97f7642aa17a985749900370070d8ca930` |
| `/opt/kata/share/kata-containers/vmlinux.container` | `4bc7ccef7dd4487cb7bef9692caebcdb374dc9a0af687dd1c3bfacffb4e4336b` |
| `/opt/kata/share/kata-containers/kata-containers.img` | `62fec7225ebe863ab97c43d7876fd816a95d186490557320011fb6272a54c154` |
| `/opt/kata/share/defaults/kata-containers/configuration.toml` | `68225a37f0f794aacfe8fb7a894306d47b1926e7ac476f82eae14d4a4c13c7f8` |

`kata-containers.img` is a DOS/MBR-partitioned guest image; its file digest
must not be treated as an ext4 filesystem digest. No image was mounted or
modified during collection.

## Binding decision

The OpenSandbox implementation may use only the configured CRI/Kata handler
after a real canary proves checkpoint-and-continue, export/import, restore
through a CRI-managed Pod, source cleanup, independent identities, and
reconciliation after a disposable-agent restart. The current inventory does
not prove any of those data-plane properties. In particular, no production
adapter may infer support from a normal Kata boot or from the presence of a
Kata image.

The local capability gate and evidence model intentionally fail closed. The
six canary entries must be live, PASS, and backed by a complete archive URI,
digest, positive size, memory nonce/continuity evidence, independent Pod
identities, healthy execd, and disposable restart evidence. Mock tests validate
the control-plane shape only.

## Explicitly unverified

- checkpoint API success and source process/memory continuity;
- archive format, content closure, upload/download and digest verification;
- CRI-managed restore/import and Task identity binding;
- execd health after restore;
- multiple restores, source removal, cross-node compatibility and WarmMapping;
- restart recovery in a disposable environment;
- complete runtime BOM including guest agent;
- a shared repository for the existing two-replica Server deployment.

Do not enable `enable_vm_snapshot` or `enable_vm_snapshot_restore` globally
until these items have live evidence. No containerd, Kata, Firecracker or GPU
component was changed for this record.
