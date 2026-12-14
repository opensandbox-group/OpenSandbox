---
title: Fast Sandbox Firecracker
description: Firecracker microVM node architecture — Fastlet pod topology, autonomous node readiness, per-VM network isolation, and hardware virtualization boundaries.
---

# Firecracker Architecture

Every Fast Sandbox instance executes inside a dedicated **Firecracker KVM microVM** with its own guest Linux kernel, virtualized block devices, and isolated network namespace, hosted inside a pre-warmed Fastlet pod.

## Fastlet Pod Topology

```text
Worker Node (KVM + XFS reflink state root)
├── runtime-agent & DART DaemonSet (manages VM lifecycle via /run/fast-sandbox/.../runtime.sock)
└── Fastlet Pod network namespace
    ├── fastlet container (manages network slots & lifecycle hooks)
    ├── shared egress container (multi-subject DNS, nftables, and Credential Vault proxy)
    ├── Firecracker microVM 1 ── tap/veth slot (10.30.0.5 / gw 10.30.0.1)
    └── Firecracker microVM N ── tap/veth slot (10.30.0.6 / gw 10.30.0.2)
```

## Autonomous Node Delegation

The cluster control plane never talks to Firecracker sockets over the network. Instead, each worker node runs a **`firecracker-runtime` DaemonSet** pairing the local **runtime-agent** with **[DART](/architecture/fast-sandbox/storage)**:

![Firecracker node architecture](../../public/images/fast-sandbox-firecracker-node.svg)

Before a node can receive any `SandboxPool` Fastlets, the runtime-agent validates host prerequisites and self-labels the Kubernetes node (`sandbox.fast.io/kvm=true`, `fast-sandbox.io/firecracker-node=true`, plus CPU model identity `fast-sandbox.io/cpu-identity` for live memory-checkpoint compatibility):

- **Hardware virtualization**: Linux kernel ≥ 5.10 with `/dev/kvm` and `/dev/net/tun` exposed (bare-metal nodes or nested-virtualization hosts; homogeneous CPU models per pool for `full` memory pause/resume).
- **Host hierarchy & storage**: Unified `cgroup v2`, raised `inotify` instance limits, an XFS `reflink=1` state root, and minimum free disk/memory headroom (optional fast tmpfs/NVMe spill staging for memory checkpoint dumps).

## Per-VM Networking and Isolation Guarantees

- **Hardware kernel boundary**: Workload code executes on a separate guest kernel inside KVM rather than sharing the host Linux kernel syscall surface.
- **Dedicated per-VM gateway & L3/L4 isolation**: Each microVM attaches to its own TAP/veth pair and dedicated gateway IP inside the Fastlet pod network namespace (avoiding multi-VM ARP ambiguity). Sibling microVMs are isolated from one another by `privateCidr` rules and DNS policy.
- **Tamper-proof pod-netns enforcement**: MicroVM traffic traverses the Fastlet pod network namespace's `forward` and `prerouting` chains outside the guest VM. Because the guest holds zero privileges in the host or pod network namespace, egress `nftables` rules and Credential Vault secrets are completely invisible and immutable from inside the sandbox.

For real-cluster Firecracker performance methodology and release baselines, see [`benchmark/`](https://github.com/opensandbox-group/OpenSandbox/tree/main/benchmark).
