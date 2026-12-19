---
title: ACK Deployment
description: Deploy OpenSandbox on Alibaba Cloud Container Service for Kubernetes (ACK) with Terway networking, bare-metal KVM node pools, OSS storage, and GitOps rendering.
---

# ACK Deployment

OpenSandbox runs on any conformant Kubernetes 1.22+ cluster, including Alibaba Cloud Container Service for Kubernetes (**ACK**). Start with [Kubernetes Deployment](/deployment/) for standard Helm architecture and chart values; this guide covers ACK-specific cluster networking, bare-metal Firecracker node pools, VPC-internal OSS configuration, and GitOps Server-Side Apply workflows.

## 1. Cluster and Networking Recommendations

Provision an **ACK Managed Pro** cluster with the following settings:

| Setting | Recommendation |
|---------|----------------|
| Kubernetes version | 1.22 or later |
| CNI plugin | **Terway** (assigns VPC-routable IPs directly to sandbox Pods; if using Flannel overlay IPs, verify routing before exposing sandboxes) |
| Control-plane node pool | 2–3 general-purpose ECS instances for `opensandbox-controller`, `ingress-gateway`, and `opensandbox-server` |
| Security groups | Allow intra-VPC traffic across worker nodes and between control-plane and sandbox node pools |

## 2. Sandbox Workload Node Pools

Isolate sandbox workloads from control-plane components using dedicated ACK node pools (with cluster autoscaling enabled as needed):

- **Taint isolation**: If you taint sandbox node pools, add matching `tolerations` to your `BatchSandbox` or `Pool` Pod templates so workloads can schedule onto them.
- **Fast Sandbox (Firecracker) requirements**:
  1. **Bare-metal instances (`ecs.ebm*`)**: Firecracker requires `/dev/kvm` hardware virtualization.
  2. **Homogeneous CPU model**: Every node in a `SandboxPool` must share the same CPU identity (`fast-sandbox.io/cpu-identity`, vendor-family-model) so microVM memory snapshots can resume across nodes. Pin a single bare-metal instance type per node pool.
  3. **Load `kvm` kernel modules at boot**: ACK bare-metal OS images often do not load `kvm` automatically, causing `firecracker-runtime` readiness to fail with `/dev/kvm unusable`. Add `modprobe kvm && (modprobe kvm_intel || modprobe kvm_amd)` to the node pool's **bootstrap / user-data script** (or custom image) so it persists across reboots. If enabling manually on running nodes, restart the DaemonSet afterward (`kubectl rollout restart daemonset/firecracker-runtime -n opensandbox-system`).
  4. **Raise kubelet `podPidsLimit` for high-density nodes**: All nested Firecracker MicroVM sub-cgroups (`<pod-slice>/fast-sandbox/fsb-*`) share the parent Fastlet Pod slice's cgroup v2 `pids.max`, which kubelet caps across `fastlet`, `egress` (`supervisor` + `egress` + `mitmdump`), `fastlet-proxy`, and every MicroVM. ACK managed bare-metal nodes default to `podPidsLimit: 16384` in `/var/lib/kubelet/ack-managed-config.yaml`; on nodes hosting `500–1,000` MicroVMs per Fastlet Pod (`maxSandboxesPerPod`), set it to `>= 65536` (or `-1` for unlimited) in the node bootstrap / custom image and restart kubelet. With the default `16384` ceiling, burst create or teardown can exhaust the parent Pod slice and reject forks with `cgroup: fork rejected by pids controller`, aborting `fastlet-proxy` with `fatal error: newosproc`.

Verify the effective ceilings on each worker node (a finite parent slice `pids.max` must be at least `65536`; `max` indicates `-1` / unlimited):

```bash
# Inspect kubelet's configured pod PID ceiling (ACK managed nodes default to 16384)
sudo grep -E '^[[:space:]]*podPidsLimit:' /var/lib/kubelet/ack-managed-config.yaml /var/lib/kubelet/config.yaml 2>/dev/null

# Inspect the parent Pod slice pids.max on a cgroup v2 node
for slice in /sys/fs/cgroup/kubepods.slice/kubepods-*.slice/kubepods-*-pod*.slice; do
  [ -r "$slice/pids.max" ] && echo "$(basename "$slice"): $(cat "$slice/pids.max")"
done
```

## 3. Fast Sandbox Artifact Store on OSS

When deploying `fast-sandbox`, store golden images and microVM snapshots in an **OSS bucket in the same region** as your ACK cluster and use the **VPC internal endpoint** (`https://oss-<region>.internal.aliyuncs.com`) to avoid public bandwidth charges and latency:

1. Create a same-region OSS bucket (for example `my-sandbox-images`) and a RAM AccessKey pair restricted to that bucket.
2. Create the `fast-sandbox-agent-registry` Secret in `opensandbox-system` (populate `registry.json` using the schema produced by the Fast Sandbox build tooling, and delete the temporary file immediately so credentials never touch Git):

```bash
kubectl create secret generic fast-sandbox-agent-registry \
  -n opensandbox-system \
  --from-file=registry.json=/path/to/registry.json \
  --dry-run=client -o yaml | kubectl apply --server-side -f -
```

3. Pass matching `artifactStore.store` (`s3://<bucket>/publish`) and `artifactStore.endpoint` (`https://oss-<region>.internal.aliyuncs.com`) values when rendering `manifests/charts/fast-sandbox`.

## 4. GitOps Deployment (`helm template` + Server-Side Apply)

For audited production clusters on ACK, you can render charts with `helm template`, review changes with `kubectl diff`, and apply manifests with `kubectl apply --server-side`:

- **Always pass `--server-side`**: OpenSandbox CRD schemas exceed client-side `kubectl apply` last-applied annotation size limits.
- **Do not mix with `helm install` / `helm upgrade`**: Manage a cluster either entirely via Helm releases or entirely via rendered Server-Side Apply manifests.
- **Follow the [Deployment Order](/deployment/#deployment-order)**: `base → controller → fast-sandbox* → ingress-gateway → server`.

```bash
git clone https://github.com/opensandbox-group/OpenSandbox.git
cd OpenSandbox
git checkout release-1.3.0   # replace with your target release-X.Y.Z tag
mkdir -p out

# Create namespaces upfront (helm template does not create --create-namespace)
kubectl create namespace opensandbox-system --dry-run=client -o yaml | kubectl apply --server-side -f -
kubectl create namespace opensandbox --dry-run=client -o yaml | kubectl apply --server-side -f -

# 1. Base CRDs & RBAC
helm template base manifests/charts/base > out/base.yaml
kubectl apply --server-side -f out/base.yaml

# 2. Controller
helm template opensandbox-controller manifests/charts/controller \
  -n opensandbox-system --set controller.replicaCount=2 > out/controller.yaml
kubectl apply --server-side -f out/controller.yaml
kubectl rollout status deployment/opensandbox-controller-manager -n opensandbox-system --timeout=180s

# 3. Optional: Fast Sandbox (requires KVM bare-metal nodes + OSS Secret above)
helm template fast-sandbox manifests/charts/fast-sandbox \
  -n opensandbox-system \
  --set artifactStore.store=s3://my-sandbox-images/publish \
  --set artifactStore.endpoint=https://oss-ap-southeast-1.internal.aliyuncs.com \
  > out/fast-sandbox.yaml
kubectl apply --server-side -f out/fast-sandbox.yaml

# 4. Ingress Gateway (share secureAccess signing key with values-server.yaml when using fast-sandbox)
helm template ingress-gateway manifests/charts/ingress-gateway \
  -n opensandbox-system -f values-gateway.yaml > out/ingress-gateway.yaml
kubectl apply --server-side -f out/ingress-gateway.yaml
kubectl rollout status deployment/opensandbox-ingress-gateway -n opensandbox-system --timeout=180s

# 5. Lifecycle Server (create opensandbox-api-key Secret first; see Kubernetes Deployment)
helm template opensandbox-server manifests/charts/server \
  -n opensandbox-system -f values-server.yaml > out/server.yaml
kubectl apply --server-side -f out/server.yaml
kubectl rollout status deployment/opensandbox-server -n opensandbox-system --timeout=180s
```

::: tip Upgrades with `kubectl diff`
To upgrade, check out the new `release-X.Y.Z` tag, re-render `out/*.yaml`, inspect `kubectl diff -f out/<component>.yaml` (note that `kubectl diff` exits with status `1` whenever differences exist), and apply in the same order.
:::

## 5. ACK Production Checklist

| Area | ACK Best Practice |
|------|-------------------|
| **Image registry (ACR)** | Mirror Docker Hub images (`opensandbox/*`) into Alibaba Cloud Container Registry (ACR) in the same region, then override `image.repository` in chart values and `configToml`. |
| **Internal SLB exposure** | When setting `service.type: LoadBalancer` on `opensandbox-server` or `ingress-gateway`, add the ACK annotation `service.beta.kubernetes.io/alibaba-cloud-loadbalancer-address-type: "intranet"` unless public internet exposure is intended. |
| **Database persistence** | Use **ApsaraDB RDS for PostgreSQL** in the same VPC for `[store]` persistence ([setup instructions](/deployment/#use-postgresql-for-server-persistence)). |
| **Observability** | Scrape [Operator Metrics](/deployment/#operator-metrics) with Alibaba Cloud Managed Service for Prometheus (ARMS), or export OTLP metrics and traces ([Telemetry](/guides/telemetry)). |

## Uninstall (Rendered Manifests)

Delete rendered manifests in **reverse** deployment order.

::: danger CRD Deletion Behavior
Unlike `helm uninstall`, `kubectl delete -f out/base.yaml` ignores `helm.sh/resource-policy: keep` and **immediately deletes all OpenSandbox CRDs and custom resources**. Omit `out/base.yaml` if you want to retain CRDs and workload objects.
:::

```bash
kubectl delete -f out/server.yaml
kubectl delete -f out/ingress-gateway.yaml
kubectl delete -f out/fast-sandbox.yaml   # if deployed
kubectl delete -f out/controller.yaml
# Only run the next line to permanently delete CRDs and all sandbox resources:
# kubectl delete -f out/base.yaml
```

## Related

- [Kubernetes Deployment](/deployment/) — Full Helm chart values, Secrets, PostgreSQL, and cache scoping
- [Secure Access](/guides/secure-access) — Signed route tokens shared between `ingress-gateway` and `opensandbox-server`
- [Fast Sandbox System Authentication](/guides/fast-sandbox-system-auth) — TLS and ServiceAccount authentication for FastPath gRPC
- [ACKPeerPods Example](/examples/ack-peerpods) — Running Kata PeerPods on ACK
