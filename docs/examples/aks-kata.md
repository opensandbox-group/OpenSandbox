---
title: AKS + Kata
description: Deploy OpenSandbox on Azure AKS with Kata VM isolation, Ingress Secure Access, Egress policies, Credential Vault, and ACR snapshots.
---

# AKS + Kata Example

Deploy OpenSandbox onto an Azure Kubernetes Service (**AKS**) cluster with `kata-vm-isolation`, combining Kata hardware VM isolation, Ingress Gateway [Secure Access](/guides/secure-access), default-deny Egress, [Credential Vault](/guides/credential-vault) secret injection for Azure OpenAI, and optional ACR-backed [Pause & Resume](/guides/pause-resume).

::: warning Demo Credentials
The manifests in [`examples/aks-kata/`](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/aks-kata) ship demo keys (`aks-kata-demo-key` and a fixed `secureAccess` key) for `127.0.0.1` port-forward walkthroughs. Replace both with fresh secrets (`openssl rand -base64 32`) before exposing services externally.
:::

## Prerequisites

- AKS cluster with Kata node pool (`kubectl get runtimeclass` lists `kata-vm-isolation`)
- Helm 3, `kubectl`, Python 3.10+ (`pip install opensandbox requests`), and an Azure OpenAI deployment

## 1. Deploy OpenSandbox on AKS

From the repository root, install the CRDs, controller, ingress gateway (sharing the demo `secureAccess` signing key with `server-values.yaml`), and lifecycle server:

```bash
kubectl create namespace opensandbox-system --dry-run=client -o yaml | kubectl apply -f -
kubectl create namespace opensandbox --dry-run=client -o yaml | kubectl apply -f -
kubectl apply -f examples/aks-kata/batchsandbox-template-configmap.yaml

helm upgrade --install base ./manifests/charts/base
helm upgrade --install opensandbox-controller ./manifests/charts/controller \
  --namespace opensandbox-system -f examples/aks-kata/controller-values.yaml

helm upgrade --install ingress-gateway ./manifests/charts/ingress-gateway \
  --namespace opensandbox-system \
  --set "gateway.secureAccess.keys[0].key_id=a" \
  --set "gateway.secureAccess.keys[0].key=b3BlbnNhbmRib3gtYWtzLWthdGEtc2VjdXJlLWFjY2Vzcy1rZXk="

helm upgrade --install opensandbox-server ./manifests/charts/server \
  --namespace opensandbox-system -f examples/aks-kata/server-values.yaml

kubectl rollout status deploy/opensandbox-controller-manager -n opensandbox-system --timeout=180s
kubectl rollout status deploy/opensandbox-ingress-gateway -n opensandbox-system --timeout=180s
kubectl rollout status deploy/opensandbox-server -n opensandbox-system --timeout=180s
```

Start local port-forwards in two separate terminals:

```bash
kubectl port-forward -n opensandbox-system svc/opensandbox-server 18080:80
kubectl port-forward -n opensandbox-system svc/opensandbox-ingress-gateway 28080:80
```

## 2. Optional: Configure ACR for Pause / Resume

Grant `AcrPush` to the AKS kubelet identity, create a registry Secret in `opensandbox`, and configure snapshot settings on `opensandbox-controller`:

```bash
KUBELET_ID=$(az aks show -g <resource-group> -n <cluster-name> --query "identityProfile.kubeletidentity.clientId" -o tsv)
ACR_ID=$(az acr show --name <acr-name> --query id -o tsv)
az role assignment create --assignee "$KUBELET_ID" --role AcrPush --scope "$ACR_ID"

ACR_PASSWORD=$(az acr credential show --name <acr-name> --query "passwords[0].value" -o tsv)
kubectl create secret docker-registry acr-snapshot-push-secret \
  --docker-server=<acr-name>.azurecr.io --docker-username=<acr-name> --docker-password="$ACR_PASSWORD" \
  --namespace=opensandbox

helm upgrade opensandbox-controller ./manifests/charts/controller -n opensandbox-system --reuse-values \
  --set controller.snapshot.registry=<acr-name>.azurecr.io/opensandbox-snapshots \
  --set controller.snapshot.snapshotPushSecret=acr-snapshot-push-secret \
  --set controller.snapshot.resumePullSecret=acr-snapshot-push-secret
```

## Optional: Persistent Shared Storage with Azure Files

To persist agent workspaces or share datasets across Kata microVM sandboxes (`runtimeClassName: kata-vm-isolation`), standard pods, and warm `Pool` pods on AKS, mount a `ReadWriteMany` PVC backed by the built-in Azure Files CSI driver (`file.csi.azure.com`) over NFS 4.1.

- **Mode 1 (bring-your-own PVC) & warm `Pool` mounts**: Pre-create a single `ReadWriteMany` Azure Files PVC and mount it directly in `Pool.spec.template.spec.volumes` or per sandbox (optionally with `subPath` per tenant/session). Because warm `Pool` pods bypass server `[secure_runtime]` injection, set `runtimeClassName: kata-vm-isolation` and Kata `nodeSelector`/`tolerations` directly in `Pool.spec.template.spec` to preserve Kata VM isolation.
- **Mode 2 (server-managed PVCs, `createIfNotExists=True`)**: Note that `examples/aks-kata/server-values.yaml` sets `[storage].volume_default_size = "1Gi"`. Azure Files `PremiumV2_LRS` rounds smaller requests up to `32Gi` and `Premium_LRS` requires at least `100Gi`, so set `volume_default_size` (for example, `"100Gi"`) or pass `storage` explicitly when provisioning Azure Files PVCs through the server.

See [Kubernetes PVC Volume Mount — AKS with Azure Files](/examples/kubernetes-pvc-volume-mount#example-aks-with-azure-files) for the full `StorageClass`, `PersistentVolumeClaim`, and pre-mounted `Pool` YAML manifests.

## 3. Run the Walkthrough (`main.py`)

```bash
export SANDBOX_DOMAIN=http://127.0.0.1:18080
export SANDBOX_API_KEY=aks-kata-demo-key
export AZURE_OPENAI_ENDPOINT=https://your-resource.openai.azure.com
export AZURE_OPENAI_API_KEY=your-real-key

cd examples/aks-kata

# Run all stages automatically (create -> credentials -> llm -> exec -> http -> pause/resume -> delete)
python3 main.py all

# Or step through interactively:
python3 main.py create
export SANDBOX_ID=<printed-id>
python3 main.py exec --sandbox-id "$SANDBOX_ID" -c "uname -r"          # confirms Kata *.mshv* guest kernel
python3 main.py credentials --sandbox-id "$SANDBOX_ID"                 # binds real key in Credential Vault
python3 main.py llm --sandbox-id "$SANDBOX_ID" -q "Capital of France?" # real key injected at egress; sandbox sees placeholder
python3 main.py http --sandbox-id "$SANDBOX_ID" -p /                   # routed via ingress-gateway with Secure Access
python3 main.py pause --sandbox-id "$SANDBOX_ID"                       # requires ACR step above
python3 main.py resume --sandbox-id "$SANDBOX_ID"
python3 main.py delete --sandbox-id "$SANDBOX_ID"
```

## Security Model

- **Kata VM kernel isolation**: Pods run under `runtimeClassName: kata-vm-isolation` on dedicated AKS Kata nodes with a separate Microsoft Hypervisor guest kernel.
- **Default-deny egress + Credential Vault**: Only Azure OpenAI and PyPI domains are permitted outbound; the sandbox environment holds only a dummy placeholder while the egress sidecar injects `api-key` onto matching `https://<resource>.openai.azure.com/openai/*` calls.
- **Authenticated inbound & service ports**: External HTTP requests require `OpenSandbox-Secure-Access` + `OpenSandbox-Ingress-To` at the gateway, while `execd` (`44772`) and `egress` (`18080`) enforce their own per-sandbox tokens.

## Cleanup

```bash
kubectl delete batchsandbox --all -n opensandbox
helm uninstall opensandbox-server ingress-gateway opensandbox-controller -n opensandbox-system
kubectl delete configmap aks-kata-batchsandbox-template -n opensandbox-system --ignore-not-found
kubectl delete secret acr-snapshot-push-secret -n opensandbox --ignore-not-found
kubectl delete namespace opensandbox opensandbox-system
```
