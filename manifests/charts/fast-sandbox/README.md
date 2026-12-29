# fast-sandbox Helm Chart

A Helm chart for deploying the fast-sandbox Firecracker chain on a Kubernetes cluster: the `sandbox.fast.io` all-in-one control plane (reconcilers + FastPath gRPC) and the node-side firecracker runtime (UDS management API, DART peer discovery, node readiness loop, janitor sidecar).

## Introduction

The chart deploys:

- **fast-sandbox-controller** (Deployment + `fast-sandbox-fastpath` Service): one process running the `sandbox.fast.io` reconcilers and the FastPath gRPC API (development topology, no leader election)
- **firecracker-runtime** (DaemonSet + `dart` headless Service): the node-level firecracker agent (UDS management API used by fastlet Firecracker drivers, node-local DART child for P2P artifact delivery, janitor sidecar sweeping orphaned fastlet resources) running the node readiness loop — host checks, Firecracker asset install, the `sandbox.fast.io/kvm` + `fast-sandbox.io/firecracker-node` scheduling labels and the `FirecrackerReady` condition (the kata-deploy pattern; no manual node labeling)

The controller topology is intentionally single-replica: the chart always passes `--role=all`, which does not use leader election, so `controller.replicaCount` must be `1`. The Deployment uses the `Recreate` strategy to stop the old Pod before starting its replacement, preventing overlapping reconcilers during upgrades at the cost of a brief FastPath interruption.

boxlite, containerd-based runtimes and the upstream central sandbox-proxy are out of scope for this chart (the standalone containerd janitor DaemonSet is therefore not deployed): OpenSandbox deployments reach fastlets through the ingress gateway's direct route resolution (see `manifests/release/build-fast-sandbox.sh`).

## Prerequisites

- Kubernetes 1.22+ (control authentication requires the TokenRequest API and OIDC discovery; 1.24+ is the practical floor)
- Helm 3.0+
- The `sandbox.fast.io` CRDs and shared namespaces, installed by the [base chart](../base) (`helm install base manifests/charts/base` from the repository root). Keep the namespace values in sync: `fastSandbox.namespaces.*` in base vs `systemNamespace` / `resourceNamespace` here. Control-plane ServiceAccounts and RBAC are installed by this chart (`rbac.create`, default `true`).
- Install this chart **before the lifecycle server** when the server will serve sandboxes through this runtime: the server's `[runtime]`/fsb configuration points at the FastPath gRPC endpoint (`fast-sandbox-fastpath` Service) created here.
- The companion images built from the source pinned in [`manifests/third-party/fast-sandbox.commit`](../third-party/fast-sandbox.commit):

  ```bash
  manifests/release/build-fast-sandbox.sh --load-kind <kind-cluster>
  ```

- Nodes that should serve Firecracker sandboxes need bare-metal KVM (`/dev/kvm`). There is NO manual labeling step: the firecracker-runtime readiness loop verifies each host, installs the Firecracker assets, and applies the `sandbox.fast.io/kvm` + `fast-sandbox.io/firecracker-node` labels plus the `FirecrackerReady` condition itself (rechecking every 5 minutes).
- OverlayBD on-demand block loading (`runtime.overlaybd.enabled=true`) additionally needs kernel ublk support on every runtime node (`CONFIG_BLK_DEV_UBLK`, `/dev/ublkc*`; `modprobe ublk_drv` when built as a module) and a container registry reachable from the cluster: SandboxTemplates publish OverlayBD artifacts there and nodes read blocks on demand. The SandboxPool's fastlet containers must set `FAST_SANDBOX_OCI_ENABLED=true` separately — pools are not managed by this chart. See the fast-sandbox [OverlayBD deployment guide](https://github.com/opensandbox-group/fast-sandbox/blob/main/docs/guides/overlaybd-oci-sandboxes.md) for the credential (registry Secret + `fast-sandbox-registry` ConfigMap) and StateRoot-sharing requirements.
- With `runtime.overlaybd.enabled=true`, this chart enables the ublk warm pool at low/high watermarks of 4/8 with 2 GiB devices, matching the OpenSandbox template API's default disk capacity. Configure `runtime.overlaybd.poolSizeGB` for templates built at another capacity; see the matching requirements below. Standalone fast-sandbox keeps pooling disabled by default.

- The agent registry Secret with artifact-store pull credentials (compiled `registry.json`):

  ```bash
  kubectl -n opensandbox-system create secret generic fast-sandbox-agent-registry \
    --from-file=registry.json=<compiled-registry.json>
  ```

## Installing the Chart

```bash
helm install fast-sandbox manifests/charts/fast-sandbox
```

Or as part of the umbrella chart:

```bash
helm install opensandbox manifests/charts/opensandbox \
  --set fast-sandbox.enabled=true
```

## OverlayBD warm pool and template capacity

The warm pool holds idle writable ublk devices on each node. `poolLow=4` is the target idle reserve; `poolHigh=8` is the maximum retained on release, not a limit on running Sandboxes. Setting `runtime.overlaybd.poolLow=0` disables pooling. The pool is separate from SandboxPool fastlet capacity, template prewarming, and the OverlayBD block cache.

**`runtime.overlaybd.poolSizeGB` must exactly match the built template's rootfs virtual capacity.** Despite the parameter name, the unit is GiB (1 GiB = 2^30 bytes). It is not the compressed image size, used disk space, or `runtime.overlaybd.cacheSizeGB`. A larger pool device cannot serve a smaller template; mismatches fall back to cold device creation. Writable mode and block size must also match.

For OpenSandbox template builds, `resourceLimits.disk` is projected to `SandboxTemplate.spec.output.rootfsSize` and passed to `fsb-vm build --disk-size-gb`. When disk is omitted, the OpenSandbox API explicitly chooses `2Gi`, so this chart defaults to `poolSizeGB: 2`. This differs from the standalone fast-sandbox CRD's `30Gi` default and the standalone `fsb-vm build` default of 20 GiB. The integration CI explicitly builds `disk=2Gi` templates and sets the pool to 2 GiB as well.

Check `machine.rootfsSizeMiB` in the built snapfiles artifact's `manifest.json`, since the pool matches the actual built rootfs. For whole-GiB capacities, `poolSizeGB = rootfsSizeMiB / 1024`; for example, 61440 MiB requires `60` and 204800 MiB requires `200`. Update the pool configuration whenever template capacity changes. Helm does not discover templates or derive this value automatically.

For a template built with `resourceLimits.disk: 60Gi`, use:

```yaml
runtime:
  overlaybd:
    enabled: true
    poolLow: 4
    poolHigh: 8
    poolSizeGB: 60
```

For a `200Gi` template, set `poolSizeGB: 200`. These are values for the standalone fast-sandbox chart; under the OpenSandbox umbrella chart, nest them beneath `fast-sandbox` (for example, `fast-sandbox.runtime.overlaybd.poolSizeGB`).

Each upstream daemon supports only one pool capacity. A single daemon cannot accelerate both 60 GiB and 200 GiB templates with one setting. To accelerate both, use separate node groups with matching daemon configurations, or implement separate daemons and capacity-based routing for the same node; the current chart/runtime does not provide that routing. After deployment, inspect `/v1/pool` through the node daemon's Unix socket and check `enabled`, `size_gb`, `idle`, and the changes in `hits`/`misses` during creates.

## Shared-filesystem volumeStore (opt-in)

Set `runtime.volumeStore.enabled=true` to wire Firecracker virtio-blk persistent volume storage ([OSEP-0037](../../../oseps/0037-shared-filesystem-virtio-blk-volumes-for-fast-sandbox.md)) into `firecracker-agent` (`CheckVolumeStoreMount`) and the `janitor` sidecar (`VolumeOrphanReconciler`) with zero ClusterRole RBAC expansion:

- **`hostPath` delivery (`existingClaim: ""`, default)**: mounts the dedicated parent directory `dir(runtime.volumeStore.mountPath)` (default `/var/lib/fast-sandbox-volumes`, outside `runtime.stateRoot`) as `hostPath` (`type: DirectoryOrCreate`) with `mountPropagation: HostToContainer` while configuring `firecracker-agent` and `janitor` to consume `runtime.volumeStore.mountPath` (default `/var/lib/fast-sandbox-volumes/store`), and sets `FAST_SANDBOX_VOLUME_DELIVERY_MODE=hostpath`. Mounting the parent directory rather than the leaf mountpoint itself ensures Linux `rslave` propagation delivers host FUSE remounts into already-running Pods instead of trapping them on a stale `ENOTCONN` superblock. Required for host-mounted FUSE backends such as JuiceFS (`systemd` `Before=kubelet.service`), and also supported for `/etc/fstab` NFSv4.0+, CephFS, or local `posix` dev/CI mounts. When `driver: juicefs` with `existingClaim: ""`, the chart raises the default `nodeReadiness.minMemory` in `agent.yaml` from `2GiB` to `6GiB` (leaving `nfs4`, `cephfs`, `posix`, and `auto` defaults unchanged; if running host JuiceFS under `driver: auto`, raise `nodeReadiness.minMemory` to `6GiB` via `runtime.config` as needed).
- **Kernel-CSI RWX PVC delivery (`existingClaim: "<pvc-name>"`)**: mounts a pre-created `ReadWriteMany` PVC directly at `runtime.volumeStore.mountPath` for kernel-client CSI drivers (such as Cloud NAS NFSv4.0+ CSI or kernel CephFS CSI) and sets `FAST_SANDBOX_VOLUME_DELIVERY_MODE=csi-pvc`. FUSE CSI drivers are unsupported (`CheckVolumeStoreMount` fails closed on `FUSE_SUPER_MAGIC`, and the chart rejects `driver: juicefs` combined with `existingClaim`). When `systemNamespace` and `resourceNamespace` differ, bind a static `PV`/`PVC` pair with the same claim name in both namespaces pointing to the same export root.
- **Volume-enabled `SandboxPool` wiring**: pools are not managed by this chart. Add `fast-sandbox.io/volume-store-ready: "true"` to `spec.fastletTemplate.spec.nodeSelector`, mount the same parent directory (`hostPath` `HostToContainer`) or matching `existingClaim` in `resourceNamespace`, and set `FAST_SANDBOX_VOLUME_MOUNT_PATH`, `FAST_SANDBOX_VOLUME_DRIVER`, and `FAST_SANDBOX_VOLUME_DELIVERY_MODE` on the `fastlet` container (`opensandbox-server` checks `FAST_SANDBOX_VOLUME_MOUNT_PATH` via `PoolCRReader` to advertise `volumes_enabled`). See [sandboxpool-fast-sandbox-volumes.yaml](../../examples/sandboxpool-fast-sandbox-volumes.yaml).

## Parameters

The following table lists the configurable parameters of the chart and their default values.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| artifactStore.endpoint | string | `""` | S3-compatible endpoint (empty = AWS default) |
| artifactStore.store | string | `"s3://sandbox-images/publish"` | Store URI root for published artifacts (golden images, snapshots) |
| controller.affinity | object | `{}` | Affinity for the controller pod. |
| controller.enabled | bool | `true` | Whether the control plane Deployment + FastPath Service are installed |
| controller.fastletProxy.resources | object | `{"limits":{"cpu":"2","memory":"1Gi"},"requests":{"cpu":"1","memory":"512Mi"}}` | Resource requests and limits for the platform-owned Fastlet Proxy sidecar injected into every fastlet Pod (1:2 overcommit ratio). |
| controller.fastletProxyImage | string | `"opensandbox/fsb-fastlet-proxy:release-1.3.2-rc.3"` | Image injected as the platform-owned Fastlet Proxy sidecar into fastlet Pods. Defaults to the released companion image published by the umbrella release (build-fast-sandbox.sh); override for clusters that cannot pull from docker.io. |
| controller.fastpathHTTPPort | int | `0` | Port for the optional FastPath gRPC-Web listener (HTTP/1.1, serving the same RPC methods as the gRPC listener for HTTP/1.1 clients such as Java Armeria stubs). 0 (default) disables the listener. When set, the port is also exposed on the fast-sandbox-fastpath Service. |
| controller.image.pullPolicy | string | `"IfNotPresent"` | Image pull policy |
| controller.image.repository | string | `"opensandbox/fsb-controller"` | Controller image repository (built by manifests/release/build-fast-sandbox.sh) |
| controller.image.tag | string | `""` | Image tag. Empty uses the release-<appVersion> companion image tag. |
| controller.kubeClientBurst | int | `200` | API-server client burst budget for the rate limiter (upstream "--kube-client-burst" flag). Must be set together with kubeClientQPS; 0 keeps the client-go default (10). |
| controller.kubeClientQPS | int | `100` | API-server client rate limit in queries per second for the shared controller client (upstream "--kube-client-qps" flag; speeds up the initial cache-sync LISTs and high-density status updates; watches are exempt). Must be set together with kubeClientBurst; 0 keeps the client-go default (5 QPS). |
| controller.namespaces | list | `[]` | Namespaces the controller informer cache watches; empty watches the whole cluster (upstream "--namespaces" flag, introduced at the f44561a pin). When set, the list must cover every namespace holding SandboxPool/Sandbox/SandboxTemplate objects plus systemNamespace (the runtime environment ConfigMap); the controller refuses to start otherwise. Keep empty for multi-tenant deployments where sandboxes span many namespaces (the OpenSandbox default); scope it only when this control plane shares a large cluster with unrelated workloads and the cluster-wide initial cache sync is too heavy. |
| controller.nodeSelector | object | `{}` | Node selector for the controller pod. |
| controller.podAnnotations | object | `{}` | Extra annotations merged into the controller pod template annotations. |
| controller.podLabels | object | `{}` | Extra labels merged into the controller pod template labels. |
| controller.replicaCount | int | `1` | Controller replica count. Only 1 is supported because the all-in-one controller does not use leader election. |
| controller.resources | object | `{"limits":{"cpu":"4","memory":"4Gi"},"requests":{"cpu":"2","memory":"2Gi"}}` | Resource requests and limits for the controller (1:2 overcommit ratio). |
| controller.sandboxReconcileWorkers | int | `32` | Concurrent Sandbox reconciler workers (upstream "--sandbox-reconcile-workers" flag; per-key serialization is guaranteed by the workqueue). |
| controller.sandboxtemplateBuilderImage | string | `""` | Image that executes SandboxTemplate golden-image builds (builder Pods are created by the controller; build it with manifests/release/build-fast-sandbox.sh). Empty uses the release-<appVersion> companion image tag. |
| controller.sandboxtemplateBuilderPodSpec | string | `""` | Raw PodSpec fragment (YAML) merged into every SandboxTemplate build Pod by the controller: whitelisted scheduling fields only (tolerations appended; affinity and topologySpreadConstraints replaced). Rendered as the fast-sandbox-builder-pod-template ConfigMap; editing the live ConfigMap applies to the next build without a rollout. |
| controller.terminationGracePeriodSeconds | int | `60` | Pod termination grace period in seconds for the controller pod. Null keeps the Kubernetes default; zero is honored. |
| controller.tolerations | list | `[]` | Tolerations for the controller pod |
| fastpath.callerAuth.enabled | bool | `false` | Enable FastPath caller authentication and TLS (default false; set true to enforce caller authentication over TLS). |
| fastpath.callerAuth.namespaces | list | `[]` | Authorized workload namespaces. Empty uses resourceNamespace; use ["*"] only for intentionally cluster-wide access. |
| fastpath.tls.dnsNames | list | `[]` | Additional serving DNS names for external Server access. |
| fastpath.tls.existingSecret | string | `""` | Use an existing TLS Secret (tls.crt / tls.key) instead of rendering a cert-manager Certificate resource. |
| fastpath.tls.issuerRef.kind | string | `"ClusterIssuer"` | Issuer or ClusterIssuer. |
| fastpath.tls.issuerRef.name | string | `"fast-sandbox-serving"` | Required existing cert-manager Issuer/ClusterIssuer when existingSecret is empty. The chart does not install cert-manager or create a CA. |
| fullnameOverride | string | `""` | Override the full name of the chart |
| imagePullSecrets | list | `[]` | Image pull secrets for every workload in this chart |
| janitor.image.pullPolicy | string | `"IfNotPresent"` | Image pull policy |
| janitor.image.repository | string | `"opensandbox/fsb-janitor"` | Janitor image repository (built by manifests/release/build-fast-sandbox.sh) |
| janitor.image.tag | string | `""` | Image tag. Empty uses the release-<appVersion> companion image tag. |
| janitor.orphanTimeout | string | `"30s"` | Orphan timeout before cleanup |
| janitor.scanInterval | string | `"2m"` | Orphan scan interval |
| nameOverride | string | `""` | Override the name of the chart |
| rbac.create | bool | `true` | Specifies whether the fast-sandbox control-plane ServiceAccounts, ClusterRoles, ClusterRoleBindings, and token-minter Roles/RoleBindings should be installed. |
| resourceNamespace | string | `"opensandbox-dataplane"` | Namespace for fast-sandbox resource objects (SandboxPools, Templates, Sandboxes and the fastlet/builder Pods they spawn). Must match base.fastSandbox.namespaces.resources. |
| routeKeys.create | bool | `true` | Specifies whether the fast-sandbox-route-keys Secret is created here |
| routeKeys.developmentOnly | bool | `true` | Mark the Secret with fast-sandbox.io/development-only (set false when provisioning real keys via privateKey/publicKey) |
| routeKeys.existingSecret | string | `""` | Use an existing Secret instead of creating one (its keys must be private-key / public-key) |
| routeKeys.privateKey | string | `"nWGxne/9WmC6hEr0kuwsxERJxWl7MmkZcDusAxyuf2A="` | Ed25519 private key (base64) used by the controller's route signer |
| routeKeys.publicKey | string | `"11qYAYKxCrfVS/7TyWQHOg7hcvPapiMlrwIaaPcHURo="` | Ed25519 public key (base64) used by the controller's route verifier |
| runtime.affinity | object | `{}` | Affinity for the firecracker-runtime DaemonSet pod. |
| runtime.config | string | `""` | Agent config (agent.yaml). Empty = the chart default (upstream config/dev/agent-config.yaml with the dart discover URL pointing at this chart's namespace). socket/stateRoot/registryConfig/p2p are startup-only; the nodeReadiness section (fcVersion, interval, minFree, minMemory) hot-reloads on every readiness pass. |
| runtime.dartPeerPort | int | `9000` | DART P2P peer listen port (also the headless dart Service port; rendered only when runtime.p2p.enabled=true) |
| runtime.enabled | bool | `true` | Whether the firecracker-runtime DaemonSet, its RBAC, the agent config ConfigMap and the dart headless Service are installed |
| runtime.image.pullPolicy | string | `"IfNotPresent"` | Image pull policy |
| runtime.image.repository | string | `"opensandbox/fsb-firecracker-runtime"` | Runtime image repository (built by manifests/release/build-fast-sandbox.sh) |
| runtime.image.tag | string | `""` | Image tag. Empty uses the release-<appVersion> companion image tag. |
| runtime.nodeSelector | object | `{}` | Node selector. Empty by default: the runtime applies the firecracker scheduling labels itself, so it must run on every candidate node. Pin it with your own coarse selector only if the cluster hosts unrelated node pools. |
| runtime.overlaybd | object | `{"cacheSizeGB":16,"enabled":false,"poolHigh":8,"poolLow":4,"poolSizeGB":2,"recoveryMode":"auto"}` | OverlayBD on-demand block loading: installs the fsb-vm + OverlayBD tools bundle (init container), enables OverlayBD mode on the agent, and runs one overlaybd-ublkd sidecar per node. Nodes need KVM plus kernel ublk support. Pool fastlets enable OverlayBD separately (pools are not managed by this chart). |
| runtime.overlaybd.cacheSizeGB | int | `16` | Shared overlaybd block cache capacity (OVERLAYBD_CACHE_SIZE_GB). |
| runtime.overlaybd.enabled | bool | `false` | Whether the node OverlayBD stack (tools init + overlaybd-ublkd sidecar + agent flag + janitor state-root cleanup) is installed |
| runtime.overlaybd.poolHigh | int | `8` | Maximum idle ublk devices retained on release; not a Sandbox count limit. Must be >= poolLow. |
| runtime.overlaybd.poolLow | int | `4` | Target idle ublk device count when OverlayBD is enabled. Set to 0 to disable pooling. |
| runtime.overlaybd.poolSizeGB | int | `2` | Pool device capacity in GiB (OVERLAYBD_POOL_SIZE_GB). Default 2 matches the OpenSandbox template API's default resourceLimits.disk=2Gi. Must exactly match the built template rootfs capacity; a mismatch falls back to cold device creation. For 60Gi/200Gi templates set 60/200, respectively; a 200Gi pool cannot serve a 60Gi template. One daemon supports one capacity. The standalone fast-sandbox CRD default (30Gi) and fsb-vm build default (20Gi) differ. Check machine.rootfsSizeMiB in the snapfiles artifact's manifest.json: for whole-GiB templates, poolSizeGB = rootfsSizeMiB / 1024. This is unrelated to image layer size, disk usage or runtime.overlaybd.cacheSizeGB, and is not inferred by Helm. |
| runtime.overlaybd.recoveryMode | string | `"auto"` | OverlayBD ublk user-recovery mode (OVERLAYBD_RECOVERY_MODE). "auto" preserves live /dev/ublkbN devices across overlaybd-ublkd restarts/crashes and requires Linux >= 6.6 with UBLK_F_USER_RECOVERY and UBLK_F_USER_RECOVERY_REISSUE (fails fast on unsupported kernels; set "off" on pre-6.6 nodes). Allowed values: "off", "auto". |
| runtime.p2p | object | `{"enabled":true}` | DART P2P artifact delivery: when true (default) the chart renders the dart headless Service, the DaemonSet peer port, and the default agent.yaml p2p block (each node runs a node-local DART child and peers fetch blocks from each other). When false the agent pulls artifacts directly from the origin store (upstream semantics: an empty p2p config section means direct header-signed pulls) and none of the DART resources are rendered. Ignored when runtime.config overrides the whole agent.yaml. |
| runtime.podAnnotations | object | `{}` | Extra annotations merged into the firecracker-runtime pod template annotations (on top of the built-in prometheus.io/* ones). |
| runtime.podLabels | object | `{}` | Extra labels merged into the firecracker-runtime pod template labels. |
| runtime.priorityClassName | string | `"system-node-critical"` | PriorityClassName for the firecracker-runtime DaemonSet pod. Defaults to the built-in system-node-critical class so node runtime and block-storage daemons are not evicted ahead of tenant workloads under node pressure. Set to "" to omit priorityClassName (for example on clusters whose ResourceQuota restricts system-node-critical outside kube-system). |
| runtime.registrySecret | string | `"fast-sandbox-agent-registry"` | Secret carrying the compiled agent registry configuration (registry.json key with artifact-store pull credentials); must be provisioned by the operator. |
| runtime.resources | object | `{"agent":{"requests":{"cpu":"1","memory":"1Gi"}},"janitor":{"requests":{"cpu":"200m","memory":"256Mi"}},"ublkd":{"requests":{"cpu":"2","memory":"4Gi"}}}` | Container resources for the DaemonSet. Defaults are sized for high-density production nodes (200-1,000 sandboxes/node, ublk warm pool 64-80); lower them for small dev/Kind clusters. Setting requests matters more than limits here: without them the pod is BestEffort and is evicted first under node pressure, taking down the management API and block data path for every fastlet on the node. Limits stay off by default so artifact pulls, ublk block IO, and the readiness loop are not throttled or OOM-killed at their spikes. |
| runtime.resources.agent | object | `{"requests":{"cpu":"1","memory":"1Gi"}}` | Resources for the firecracker-runtime agent container. |
| runtime.resources.janitor | object | `{"requests":{"cpu":"200m","memory":"256Mi"}}` | Resources for the janitor sidecar container. |
| runtime.resources.ublkd | object | `{"requests":{"cpu":"2","memory":"4Gi"}}` | Resources for the overlaybd-ublkd sidecar container (runtime.overlaybd.enabled only). |
| runtime.socketDir | string | `"/run/fast-sandbox/firecracker"` | Node hostPath sharing the agent UDS socket with fastlet Pods |
| runtime.stateRoot | string | `"/var/lib/fast-sandbox/firecracker"` | Node hostPath holding per-node Firecracker state (rootfs, snapshots). Each node needs its own directory; do not share across nodes. |
| runtime.tolerations | list | `[]` | Additional tolerations for the firecracker-runtime DaemonSet pod, appended to the built-in control-plane toleration. Needed when target nodes carry infra taints (e.g. sigma.ali resource-pool taints). |
| runtime.volumeStore | object | `{"driver":"auto","enabled":false,"existingClaim":"","mountPath":"/var/lib/fast-sandbox-volumes/store","seedSizes":["1Gi","10Gi","20Gi","50Gi"]}` | Opt-in shared-filesystem volumeStore backing Firecracker virtio-blk persistent volumes (OSEP-0037). Disabled by default so non-volume clusters render identically. Supports hostPath (HostToContainer, mandatory for host systemd FUSE backends such as JuiceFS) and pre-created Kernel-CSI RWX PVCs via existingClaim (Cloud NAS NFSv4.0+ CSI, kernel CephFS CSI). Volume-enabled SandboxPools configure matching fastlet mounts, nodeSelector, and env vars separately (pools are not managed by this chart). |
| runtime.volumeStore.driver | string | `"auto"` | VolumeDriver profile: "auto", "nfs4", "juicefs", "cephfs", or "posix". |
| runtime.volumeStore.enabled | bool | `false` | Whether the node volumeStore mount, firecracker-agent admission (CheckVolumeStoreMount), and janitor VolumeOrphanReconciler are enabled. |
| runtime.volumeStore.existingClaim | string | `""` | Optional pre-created RWX PVC for KERNEL-CLIENT CSI drivers only (e.g. Cloud NAS NFSv4.0+ CSI, kernel CephFS CSI). Must remain empty for FUSE backends (JuiceFS requires host systemd + hostPath; FUSE + existingClaim is rejected fail-closed). |
| runtime.volumeStore.mountPath | string | `"/var/lib/fast-sandbox-volumes/store"` | Shared filesystem mount path inside the node and containers. In hostPath mode (existingClaim == ""), the chart mounts the dedicated parent directory (dir(mountPath), e.g. /var/lib/fast-sandbox-volumes) with HostToContainer propagation instead of bind-mounting the leaf mountpoint itself so host FUSE remounts propagate to running Pods without stale ENOTCONN. Must use a dedicated parent outside runtime.stateRoot. In csi-pvc mode (existingClaim != ""), the RWX PVC is mounted directly at mountPath. |
| runtime.volumeStore.seedSizes | list | `["1Gi","10Gi","20Gi","50Gi"]` | Pre-formatted sparse ext4 seed sizes initialized by firecracker-agent. |
| runtimeEnvironments | string | `"version: v1alpha2\nenvironments:\n  default:\n    containerd:\n      socket: /run/containerd/containerd.sock\n      namespace: k8s.io\n      defaultSnapshotter: overlayfs\n      root: /var/lib/containerd\n    kubelet:\n      root: /var/lib/kubelet\n    runtimes:\n      container: {}\n      gvisor: {}\n      kata-qemu: {}\n      kata-clh: {}\n      kata-fc:\n        snapshotter: blockfile\n        configPath: /opt/kata/share/defaults/kata-containers/configuration-fc-fast-sandbox.toml\n      kata-dragonball:\n        configPath: /opt/kata/share/defaults/kata-containers/runtime-rs/configuration-dragonball-fast-sandbox.toml\n      boxlite: {}\n      firecracker:\n        firecracker:\n          binaryPath: /opt/fast-sandbox/firecracker/firecracker\n          vmmDir: /opt/fast-sandbox/firecracker\n          jailerPath: /opt/fast-sandbox/firecracker/jailer\n          kernelPath: /opt/fast-sandbox/firecracker/kernels\n          rootfsPath: /var/lib/fast-sandbox/firecracker/rootfs\n          stateRoot: /var/lib/fast-sandbox/firecracker"` |  |
| systemNamespace | string | `"opensandbox-system"` | Namespace for the fast-sandbox control plane workloads and ServiceAccounts (the shared OpenSandbox system namespace). Should match base.fastSandbox.namespaces.system when base creates the namespace. |

## Signing keys: two independent systems

There are two distinct key systems in a fast-sandbox-on-OpenSandbox deployment; do not mix them:

1. **fast-sandbox controller route keys (Ed25519)** — the `fast-sandbox-route-keys` Secret this chart creates (consumed by the controller as `FAST_SANDBOX_ROUTE_SIGNING_PRIVATE_KEY` / `FAST_SANDBOX_ROUTE_VERIFY_PUBLIC_KEY`). By default it holds the published development-only test keys (labeled `fast-sandbox.io/development-only: "true"`). For production, either provision the Secret yourself and set `routeKeys.existingSecret`, or set `routeKeys.privateKey` / `routeKeys.publicKey` with `routeKeys.developmentOnly=false`.
2. **OpenSandbox f1.* route-scope key ring (HMAC-SHA256)** — the server signs sandbox endpoint scopes with its `[ingress.secure_access]` key (`server.gateway.secureAccess` in charts/server) and the ingress gateway verifies them with the same symmetric ring (`--secure-access-keys`, `gateway.secureAccess` in charts/ingress-gateway). An operator must configure this ring on both charts with matching key material; the controller's Ed25519 public key must NOT be used here.

## Uninstalling the Chart

```bash
helm delete fast-sandbox
```

The CRDs and shared namespaces are owned by the base release and are not affected (they carry the `helm.sh/resource-policy: keep` annotation, so they must be deleted manually afterwards). Control-plane RBAC created by this chart is removed with the release.

## Upgrading from pre-1.3.0-rc.3 (RBAC Ownership Migration)

Before `1.3.0-rc.3`, the `base` chart owned the fast-sandbox control-plane ServiceAccounts, ClusterRoles, ClusterRoleBindings, and token-minter Roles/RoleBindings (`fast-sandbox-controller`, `fast-sandbox-fastpath`, `fast-sandbox-fastlet-issuer-discovery`). Ownership now lives in this chart (`rbac.create`, default `true`).

- **Single umbrella release (`base.enabled=true`, `fast-sandbox.enabled=true`)**: All objects stay within the same Helm release; run a normal `helm upgrade`.
- **Per-component releases (standalone `base` + standalone `fast-sandbox`) or standalone `base` + umbrella (`base.enabled=false`, `fast-sandbox.enabled=true`)**: Upgrading `fast-sandbox` first fails Helm's ownership check because the existing objects are annotated as owned by `base`. Perform the upgrade in a short maintenance window:
  1. Upgrade `base` first so it releases the old control-plane RBAC objects (`helm upgrade base manifests/charts/base ...`). Note that the live fast-sandbox control-plane ServiceAccounts and roles are temporarily removed until step 2 completes.
  2. Immediately upgrade `fast-sandbox` (or the `base.enabled=false` umbrella release) so this chart recreates and owns the control-plane RBAC (`helm upgrade fast-sandbox manifests/charts/fast-sandbox ...`).
  3. **Recovery**: If step 2 fails and cannot be completed immediately, roll back `base` (`helm rollback base`) to restore the previous RBAC objects before retrying.
- **Previously opted-out RBAC (`fastSandbox.rbac.create=false`)**: The legacy `base` flag now fails fast so an upgrade cannot silently re-enable cluster-wide RBAC. Remove `fastSandbox.rbac.create=false` if `fast-sandbox` is not installed, or switch to `rbac.create=false` (`fast-sandbox.rbac.create=false` in the umbrella chart) when managing RBAC externally.

## License

Apache 2.0 License
