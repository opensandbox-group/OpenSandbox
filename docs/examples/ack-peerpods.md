---
title: ACK + PeerPods
description: Run OpenSandbox workloads inside Intel TDX Confidential Containers PeerPods (kata-remote) on Alibaba Cloud ACK.
---

# ACK + PeerPods Example

Provision a sandbox backed by an Intel TDX Confidential VM (`kata-remote` PeerPod via Cloud API Adaptor) on Alibaba Cloud **ACK**, run commands and file operations through the standard Python SDK, and verify TDX guest exposure.

::: info Trust Scope
This example demonstrates runtime integration over the standard OpenSandbox control plane (`BatchSandbox` + `kata-remote` RuntimeClass). It does not configure remote-attestation secret brokers (Trustee) or end-to-end guest-encrypted channels.
:::

## Prerequisites

- An ACK Pro cluster (using **Flannel** CNI) already configured with Cloud API Adaptor (CAA) and `kata-remote` PeerPods per Alibaba Cloud's [Deploy confidential containers with CAA](https://help.aliyun.com/en/ack/ack-managed-and-ack-dedicated/user-guide/implement-caa-confidential-container-solution-using-confidential-vms/) guide (verified on TDX-capable `ecs.g8i.xlarge` PodVMs).
- `kubectl`, Helm 3, and Python 3.10+.

## 1. Label Worker, Install OpenSandbox & Port-Forward

From the repository root:

```bash
export PEERPODS_NODE=<peerpods-worker-node>
kubectl get runtimeclass kata-remote
kubectl label node "$PEERPODS_NODE" example.opensandbox.io/peerpods=true --overwrite

kubectl create namespace opensandbox-system --dry-run=client -o yaml | kubectl apply -f -
kubectl create namespace opensandbox-peerpods --dry-run=client -o yaml | kubectl apply -f -
kubectl create configmap ack-peerpods-template -n opensandbox-system \
  --from-file=batchsandbox-template.yaml=examples/ack-peerpods/batchsandbox-template.yaml \
  --dry-run=client -o yaml | kubectl apply -f -

export SANDBOX_API_KEY="$(python3 -c 'import secrets; print(secrets.token_urlsafe(32))')"
printf %s "$SANDBOX_API_KEY" | kubectl create secret generic opensandbox-api-key \
  -n opensandbox-system --from-file=api-key=/dev/stdin --dry-run=client -o yaml | kubectl apply -f -

helm upgrade --install base ./manifests/charts/base \
  --set fastSandbox.namespaces.createSystem=false \
  --set fastSandbox.namespaces.create=false \
  --set fastSandbox.crds.install=false
helm upgrade --install opensandbox-controller ./manifests/charts/controller -n opensandbox-system
helm upgrade --install opensandbox-server ./manifests/charts/server \
  -n opensandbox-system -f examples/ack-peerpods/server-values.yaml

kubectl rollout status deployment/opensandbox-controller-manager -n opensandbox-system --timeout=180s
kubectl rollout status deployment/opensandbox-server -n opensandbox-system --timeout=180s
```

Keep a port-forward running in a second terminal:

```bash
kubectl port-forward -n opensandbox-system service/opensandbox-server 18080:80
```

## 2. Run & Verify the TDX PodVM

PodVM boot includes ECS VM provisioning and guest-side image pulls (budget several minutes):

```bash
uv pip install opensandbox
export SANDBOX_DOMAIN=127.0.0.1:18080
export SANDBOX_IMAGE=alibaba-cloud-linux-3-registry.cn-hangzhou.cr.aliyuncs.com/alinux3/alinux3:latest

# Pass --keep if you want to inspect the live PodVM before cleanup
uv run python examples/ack-peerpods/main.py --keep
```

Inspect the created `PeerPod` and TDX guest device:

```bash
kubectl get pods,peerpods -n opensandbox-peerpods -o wide
kubectl exec -n opensandbox-peerpods <pod-name> -- \
  sh -ec 'test -d /sys/devices/virtual/misc/tdx_guest && echo "TDX guest interface: present"'
```

## Cleanup

Delete any retained `BatchSandbox` (and confirm `kubectl get peerpods -n opensandbox-peerpods` drains so CAA releases the backing ECS VM), then remove the test deployment if no longer needed:

```bash
kubectl delete batchsandbox --all -n opensandbox-peerpods
helm uninstall opensandbox-server opensandbox-controller -n opensandbox-system
helm uninstall base
kubectl delete configmap ack-peerpods-template -n opensandbox-system --ignore-not-found
kubectl delete secret opensandbox-api-key -n opensandbox-system --ignore-not-found
kubectl delete namespace opensandbox-peerpods
kubectl label node "$PEERPODS_NODE" example.opensandbox.io/peerpods-
```

## References

- [Secure Container Guide](/guides/secure-container)
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/ack-peerpods)
