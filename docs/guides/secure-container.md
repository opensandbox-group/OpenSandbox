---
title: Secure Container Runtime
description: Isolate untrusted Docker and Kubernetes sandbox workloads using gVisor or Kata Containers.
---

# Secure Container Runtime

Standard `runc` containers share the host Linux kernel. For untrusted or AI-generated code on **Docker** and **Kubernetes (`BatchSandbox` / `agent-sandbox`)**, OpenSandbox can run sandboxes inside a stronger OCI runtime such as **gVisor** (user-space syscall kernel) or **Kata Containers** (hardware-virtualized lightweight VMs).

::: tip Looking for Native Firecracker MicroVMs?
If you want sub-second Firecracker microVM startup, memory+disk pause/resume, and Golden Image templates on Kubernetes, use the dedicated **[Fast Sandbox](/architecture/fast-sandbox/)** backend rather than `kata-fc`. Use `[secure_runtime]` below when you want drop-in OCI `RuntimeClass` isolation for standard Docker or Kubernetes Pod sandboxes.
:::

## How It Affects Sandbox Users

`[secure_runtime]` is configured **on the Lifecycle Server by administrators** — sandbox creation requests, SDK calls, and `osb` CLI commands require **no code changes**.

- If your platform deploys multiple Server endpoints for different security tiers (for example, `opensandbox-runc` vs. `opensandbox-kata`), select the runtime by pointing `ConnectionConfig(domain=...)` at the corresponding Server endpoint and keep all lifecycle calls for that sandbox on the same endpoint.
- Check the [Compatibility Matrix](#compatibility-matrix) before combining gVisor with outbound `networkPolicy` or Kubernetes pause/resume snapshots, and before combining Kata with `networkPolicy` on Docker.

### Compatibility Matrix

| Capability | `runc` (default) | `gVisor` (`runsc`) | `Kata (QEMU / CLH)` | `Kata (Firecracker)` |
|---|---|---|---|---|
| **Isolation boundary** | Host kernel namespaces + cgroups | User-space kernel | Dedicated guest Linux VM | Dedicated microVM |
| **Syscall compatibility** | Full | Partial (user-space netstack/VFS) | Full | Limited |
| **Egress Sidecar (`networkPolicy` / [Credential Vault](/guides/credential-vault))** | Yes | **No** (rejected with `400`; gVisor lacks iptables/nft `nat` table) | Kubernetes only (rejected with `400` on Docker, where VM traffic bypasses the sidecar) | Yes |
| **Kubernetes [Pause & Resume](/guides/pause-resume) (rootfs OCI commit)** | Yes | **No** (rejected with `409`) | Yes | Yes |
| **Docker snapshot (`docker commit`)** | Yes | Requires `--overlay2=none` on `runsc` | Yes | Not supported on Docker |
| **GPU passthrough** | Yes | Yes (with `nvproxy`) | Yes | No |

## Server Configuration (Administrators)

Install the target OCI runtime on your Docker host or Kubernetes nodes first. At startup, `opensandbox-server` verifies that the configured Docker runtime or Kubernetes `RuntimeClass` exists and refuses to start if it is missing.

Add `[secure_runtime]` to the server's `config.toml`:

::: code-group

```toml [Kubernetes + Kata (Recommended with Egress)]
[runtime]
type = "kubernetes"
execd_image = "opensandbox/execd:latest"

[secure_runtime]
type = "kata"                     # "", "gvisor", "kata", or "firecracker"
k8s_runtime_class = "kata-qemu"   # Must match an installed Kubernetes RuntimeClass
```

```toml [Kubernetes + gVisor]
[runtime]
type = "kubernetes"
execd_image = "opensandbox/execd:latest"

[secure_runtime]
type = "gvisor"
k8s_runtime_class = "gvisor"
```

```toml [Docker + gVisor]
[runtime]
type = "docker"
execd_image = "opensandbox/execd:latest"

[secure_runtime]
type = "gvisor"
docker_runtime = "runsc"          # Must be registered in /etc/docker/daemon.json
```

```toml [Docker + Kata]
[runtime]
type = "docker"
execd_image = "opensandbox/execd:latest"

[secure_runtime]
type = "kata"
docker_runtime = "kata"
```

:::

## Host and Node Runtime Prerequisites

### Docker hosts

- **gVisor (`runsc`)**: Follow the [gVisor Docker installation guide](https://gvisor.dev/docs/user_guide/install/). Register `runsc` with `--overlay2=none` so Docker's storage driver sees writable-layer changes during snapshot/commit workflows:

```bash
sudo runsc install -- --overlay2=none
sudo systemctl restart docker
```

- **Kata Containers**: Requires hardware virtualization (`/dev/kvm`). Install `kata-runtime` / `containerd-shim-kata-v2` per the [Kata installation guide](https://github.com/kata-containers/kata-containers/releases), register `"runtimeType": "io.containerd.kata.v2"` under `/etc/docker/daemon.json` `runtimes.kata`, and restart Docker.

### Kubernetes clusters

1. Install the runtime and containerd shim on worker nodes (see [gVisor containerd setup](https://gvisor.dev/docs/user_guide/containerd/configuration/) or the `kata-deploy` Helm chart from [Kata Containers](https://github.com/kata-containers/kata-containers/tree/main/tools/packaging/kata-deploy/helm-chart)).
2. Create the matching `RuntimeClass` (if not already created by `kata-deploy` or your cloud provider; see also [AKS Kata](/examples/aks-kata) and [ACK PeerPods](/examples/ack-peerpods)):

```yaml
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata:
  name: gvisor
handler: runsc
```

3. **Pre-warmed Kubernetes `Pool` note**: Pooled sandboxes reuse pre-created Pods, so `[secure_runtime]` does not rewrite them. Set `spec.template.spec.runtimeClassName` directly on each `Pool` CR instead.

## Offering Multiple Runtime Profiles on Kubernetes

Because `[secure_runtime]` applies per Lifecycle Server deployment, expose multiple runtimes (for example, `runc` and `kata-qemu`) in one cluster by deploying one `manifests/charts/server` release per profile against the shared controller:

1. **Set unique `fullnameOverride` values**: Both the `server` chart (`opensandbox-server`) and standalone `ingress-gateway` chart (`opensandbox-ingress-gateway`) default to fixed resource names (including cluster-scoped RBAC). Always override `fullnameOverride` (and `namespaceOverride` when using separate control-plane namespaces) per profile:

```yaml
# values-kata.yaml (pair with an analogous values-runc.yaml using fullnameOverride: opensandbox-runc)
fullnameOverride: opensandbox-kata
namespaceOverride: opensandbox-kata-system

server:
  gateway:
    enabled: true
    host: kata-gateway.example.com
    gatewayRouteMode: header
  env:
    - name: OPENSANDBOX_SERVER_API_KEY
      valueFrom:
        secretKeyRef:
          name: opensandbox-kata-api-key
          key: api-key

configToml: |
  [server]
  host = "0.0.0.0"
  port = 80

  [runtime]
  type = "kubernetes"
  execd_image = "opensandbox/execd:latest"

  [kubernetes]
  namespace = "opensandbox"
  workload_provider = "batchsandbox"

  [egress]
  image = "opensandbox/egress:latest"
  mode = "dns+nft"

  [secure_runtime]
  type = "kata"
  k8s_runtime_class = "kata-qemu"
```

2. **Deploy matching Ingress Gateways (when external gateway access is enabled)**: Install one `manifests/charts/ingress-gateway` release per profile with distinct `fullnameOverride` (e.g., `opensandbox-runc-gateway`, `opensandbox-kata-gateway`) and matching `gateway.dataplaneNamespace`.
3. **Isolation boundary**: Multiple Server profiles sharing one `kubernetes.namespace` provide runtime selection, not tenant isolation. Use separate workload namespaces (or [Multi-Tenancy](/guides/multi-tenancy)) when security tiers must not share a Kubernetes namespace.

## Verify and Troubleshoot

Verify the active runtime on a created sandbox:

```bash
# Docker
docker inspect <container_id> --format '{{.HostConfig.Runtime}}'

# Kubernetes
kubectl get pod <pod-name> -n <namespace> -o jsonpath='{.spec.runtimeClassName}'
```

| Symptom | Common Cause | Resolution |
|---|---|---|
| Server fails to start (`runtime ... is not available` / `RuntimeClass ... does not exist`) | Docker `daemon.json` missing runtime or Kubernetes `RuntimeClass` not created | Register the runtime and restart Docker, or `kubectl apply` the `RuntimeClass`. |
| Sandbox creation fails with `400` when `networkPolicy` is set | `secure_runtime.type = "gvisor"` does not support the `nat` table required by the Egress sidecar; on Docker, no secure runtime (gVisor or Kata) shares the sidecar's network stack | On Kubernetes, switch to `secure_runtime.type = "kata"` or enforce FQDN policies at the CNI layer (e.g. Cilium); on Docker, use the default `runc` runtime; otherwise omit `networkPolicy`. |
| Pod stuck in `ContainerCreating` | Node lacks the containerd shim or Pod landed on a node without `/dev/kvm` | Add `scheduling.nodeSelector` to the `RuntimeClass` targeting nodes with the shim and KVM installed. |
| Workload exits immediately under gVisor | Application invokes an unimplemented Linux syscall | Enable `runsc` `--strace` debug logging to identify the syscall, or run the workload on Kata Containers (full Linux guest kernel). |
