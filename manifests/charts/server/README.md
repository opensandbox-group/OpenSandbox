# opensandbox-server Helm Chart

OpenSandbox Lifecycle API server: provides sandbox create/delete and other lifecycle APIs, typically used with BatchSandbox/Pool on Kubernetes.

> **Single-active default**: The chart deploys one active Lifecycle Server by
> default. Multi-replica Server HA is not supported yet, including with a shared
> PostgreSQL database. PostgreSQL-backed Kubernetes HA will be delivered in a
> separate change. The Server Deployment uses the `Recreate` strategy so an
> upgrade stops the active Server before starting its replacement; expect a
> brief API interruption during upgrades.

## Prerequisites

- Kubernetes 1.22+
- Helm 3.0+
- OpenSandbox CRDs installed (deploy opensandbox-controller first)
- A sandbox workload namespace matching `[kubernetes].namespace` in `configToml` (default: `opensandbox`)

## Install

Charts are installed from a checkout of this repository — check out the
version you want (a `release-X.Y.Z` tag, or `main`); standalone chart `.tgz`
packages are not published.

```bash
CHART_REF=release-1.1.0   # or main for development
```

By default, the server requires an API key for non-interactive startup. Create a Kubernetes Secret and reference it from a values file:

```bash
kubectl create namespace opensandbox-system --dry-run=client -o yaml | kubectl apply -f -
kubectl create namespace opensandbox --dry-run=client -o yaml | kubectl apply -f -

read -s OPENSANDBOX_API_KEY
kubectl create secret generic opensandbox-api-key \
  --namespace opensandbox-system \
  --from-literal=api-key="${OPENSANDBOX_API_KEY}" \
  --dry-run=client -o yaml | kubectl apply -f -
unset OPENSANDBOX_API_KEY
```

```yaml
# values-server.yaml
server:
  env:
    - name: OPENSANDBOX_SERVER_API_KEY
      valueFrom:
        secretKeyRef:
          name: opensandbox-api-key
          key: api-key
```

Install:

```bash
helm install opensandbox-server manifests/charts/server \
  --namespace opensandbox-system \
  --create-namespace \
  --values values-server.yaml
```

See the [Kubernetes deployment guide](../../../docs/deployment/index.md) for production configuration, verification, and upgrades.

## Install from local source

```bash
# Create the default sandbox workload namespace
kubectl create namespace opensandbox --dry-run=client -o yaml | kubectl apply -f -

# Server only (default namespace opensandbox-system)
helm install opensandbox-server ./manifests/charts/server \
  --namespace opensandbox-system \
  --create-namespace

# With custom image and config
helm install opensandbox-server ./manifests/charts/server \
  --set server.image.repository=your-registry/opensandbox/server \
  --set server.image.tag=v0.1.0 \
  --namespace opensandbox-system \
  --create-namespace
```

### Ingress gateway announcement

The ingress gateway (components/ingress) is deployed by its own
[`ingress-gateway` chart](../ingress-gateway). This chart
only announces the gateway to clients: set `server.gateway.enabled=true` to
write server config `[ingress] mode = "gateway"` so the server returns the
correct gateway address to clients.

```bash
helm install ingress-gateway manifests/charts/ingress-gateway \
  --namespace opensandbox-system \
  --create-namespace

helm install opensandbox-server ./manifests/charts/server \
  --namespace opensandbox-system \
  --create-namespace \
  --set server.gateway.enabled=true \
  --set server.gateway.host=gateway.example.com
```

Use ingress `gateway.gatewayRouteMode=header` for server `server.gateway.gatewayRouteMode=header` or `wildcard`; use `uri` on both charts for URI routing.

For unsigned Fast Sandbox wildcard endpoints, set `server.gateway.gatewayRouteMode=wildcard` and `server.gateway.host=*.sandbox.example.com`. Configure ingress with `gateway.gatewayRouteMode=header`, `gateway.fastpathEndpoint`, and a single `gateway.fastSandboxNamespace` matching the server's sandbox namespace. No signing keys are required. Protect unsigned access with network isolation or an authenticating front proxy. See the [Helm deployment guide](../../HELM-DEPLOYMENT.md#fast-sandbox-unsigned-wildcard-routing).

### OSEP-0011 secure-access keys

To enable signed, expiring sandbox routes and stateless `secureAccess` on Kubernetes pod (`BatchSandbox` / `agent-sandbox`) and Fast Sandbox backends, provide the signing keys either inline (plaintext in values — fine for local dev only):

```bash
--set server.gateway.secureAccess.activeKey=a \
--set 'server.gateway.secureAccess.keys[0].key_id=a' \
--set 'server.gateway.secureAccess.keys[0].key=<base64-secret>'
```

or from an existing Secret (`server.gateway.secureAccess.existingSecret`) with
two data entries: `keys` (`a=<base64-secret>[,b=...]`) and `active-key` (`a`).
The chart delivers the Secret to the server container as environment variables,
so key material stays out of values, the server ConfigMap, and pod args. Point
the ingress-gateway chart at the same Secret via `gateway.secureAccess.existingSecret`
for verification. The two forms are mutually exclusive.

## Configuration

The following table lists the configurable parameters of the chart and their default values.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| configToml | string | `"[server]\nhost = \"0.0.0.0\"\nport = 80\napi_key = \"\"\ntimeout_graceful_shutdown = 30\n\n[log]\nlevel = \"INFO\"\n\n[runtime]\ntype = \"kubernetes\"\nexecd_image = \"sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/execd:release-1.3.2\"\n\n[kubernetes]\nkubeconfig_path = \"\"\nnamespace = \"opensandbox\"\ninformer_resync_seconds = 300\ninformer_watch_timeout_seconds = 60\nworkload_provider = \"batchsandbox\"\nbatchsandbox_template_file = \"/etc/opensandbox/example.batchsandbox-template.yaml\"\n\n[egress]\nimage = \"sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/egress:release-1.3.2\"\nmode = \"dns+nft\"\n"` | Server config (TOML). Mounted at /etc/opensandbox/config.toml. [kubernetes].namespace below is the sandbox workload namespace: the chart does not create it, so create it before submitting workloads (see README). |
| extraFiles | object | `{}` | Additional non-secret text files mounted read-only at /etc/opensandbox/<name>. Contents are literal strings; config.toml and path names are forbidden. fastpath-ca is reserved when server.fastpath.caConfigMap is set. Changes trigger a server rollout. |
| fullnameOverride | string | `"opensandbox-server"` | Resource names and app.kubernetes.io/name are fixed to this value, independent of release name |
| imagePullSecrets | list | `[]` | Image pull secrets for the server deployment. Each entry: {name: <secret-name>}. |
| nameOverride | string | `""` | Override the name of the chart |
| namespaceOverride | string | `""` | Override the namespace (default: opensandbox-system) |
| rbac.clusterScoped | bool | `true` | Create a ClusterRole/ClusterRoleBinding (required for multi-tenant mode, cross-namespace workloads, or RuntimeClass validation). Set false to render namespace-scoped Role/RoleBinding resources instead. |
| rbac.create | bool | `true` | Specifies whether RBAC resources should be created for the server ServiceAccount. |
| rbac.tokenMinter.enabled | bool | `true` | Grant the server ServiceAccount permission to mint audience-scoped tokens for itself (serviceaccounts/token, resourceNames-fenced) when FastPath caller authentication is enabled. |
| rbac.tokenMinter.serviceAccountName | string | `""` | Target ServiceAccount name fenced in resourceNames for FastPath TokenRequest minting. Empty defaults to the server's own ServiceAccount name. |
| rbac.workloadNamespaces | list | `[]` | Target workload namespaces when rbac.clusterScoped is false. Empty defaults to [kubernetes].namespace in configToml (or "default" when unset, matching server runtime resolution). |
| server.affinity | object | `{}` | Affinity for the server pod. |
| server.containerSecurityContext | object | `{}` | Container-level security context for the server container. |
| server.env | list | `[]` | Additional environment variables for the server container. |
| server.execdAuth.existingSecret | string | `""` | Name of an existing Secret holding versioned HMAC master keys (keys.json). Mounted read-only (mode 0440) at /var/run/secrets/opensandbox/execd-signing/keys.json. For non-root server.containerSecurityContext.runAsUser, set a matching server.podSecurityContext.fsGroup. Set [execd].auth_signing_key_file in configToml to this path to enable sha256:<kid>:<nonce>:<verifier> execd access token derivation. Rollout order: upgrade runtime.execd_image to a version supporting sha256:<kid>:<nonce>:<verifier> and replace existing prewarmed pool pods before enabling [execd].auth_signing_key_file. |
| server.fastpath.caConfigMap | string | `""` | Public serving CA ConfigMap (ca.crt); mounted at /etc/opensandbox/fastpath-ca/ca.crt. Set kubernetes.fastpath_tls_ca_file in configToml to this path. |
| server.gateway.enabled | bool | `false` | Whether the server announces an ingress gateway (config [ingress] mode = "gateway"). |
| server.gateway.gatewayRouteMode | string | `"header"` | Route mode: header, wildcard, or uri. Ingress uses header for header/wildcard, uri otherwise. |
| server.gateway.host | string | `"opensandbox.example.com"` | Gateway host/address returned to clients when the gateway is enabled. |
| server.gateway.secureAccess.activeKey | string | `""` | Active signing key id, one character in [0-9a-z]. |
| server.gateway.secureAccess.existingSecret | string | `""` | Name of an existing Secret holding the signing keys (keys + active-key), as an alternative to plaintext `keys` above (mutually exclusive). The Secret must carry two entries:   keys:       the key ring, "a=<base64-secret>[,b=<base64-secret>...]"   active-key: the active signing key id, one character in [0-9a-z] The chart wires it into the server as environment variables (OPENSANDBOX_SECURE_ACCESS_*), so key material never appears in values, the server ConfigMap, or pod args. The ingress-gateway chart consumes the same Secret for verification. Env-sourced Secrets are read once at container start: after updating the Secret in place, `kubectl rollout restart` the server Deployment (or version the Secret name to get a spec-driven rollout). |
| server.gateway.secureAccess.keys | list | `[]` | List of signing keys. Each entry: { key_id: "a", key: "<base64-secret>" }. key_id must be exactly one character in [0-9a-z]. |
| server.image | object | `{"pullPolicy":"IfNotPresent","repository":"sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/server","tag":""}` | Server image configuration |
| server.image.pullPolicy | string | `"IfNotPresent"` | Server image pull policy. |
| server.image.repository | string | `"sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/server"` | Server image repository. |
| server.image.tag | string | `""` | Server image tag. Empty uses the release-<appVersion> image tag published for this chart version. |
| server.lifecycle | object | `{}` | Container lifecycle hooks. Empty (`{}`) uses a default 5s preStop exec sleep so Service endpoints drain before uvicorn receives SIGTERM; supply a custom lifecycle map to override without merging into the default hook, or set to null to omit lifecycle hooks. Hook commands must exist in the server image. |
| server.nodeSelector | object | `{}` | Node selector for the server pod. |
| server.openKruiseAgentsRBAC | bool | `false` | Grant access to native OpenKruise Agents Sandboxes. |
| server.podAnnotations | object | `{}` | Extra annotations for the server pod. |
| server.podLabels | object | `{}` | Extra labels for the server pod. |
| server.podSecurityContext | object | `{}` | Pod-level security context for the server pod. |
| server.priorityClassName | string | `""` | Priority class name for the server pod. |
| server.replicaCount | int | `1` | Number of server replicas. Keep one active server; multi-replica HA is not supported yet. |
| server.resources | object | `{"limits":{"cpu":"4","memory":"8Gi"},"requests":{"cpu":"2","memory":"4Gi"}}` | Resource requests and limits (1:2 overcommit ratio). |
| server.service.nodePort | string | `""` | Node port to bind when type is not ClusterIP. Empty lets Kubernetes allocate one from the cluster node-port range. |
| server.service.type | string | `"ClusterIP"` | Service type for the server. Set to NodePort or LoadBalancer to reach the server from outside the cluster. |
| server.strategy | object | `{"type":"Recreate"}` | Deployment update strategy. Recreate keeps one active server; changing this does not enable general multi-replica HA. |
| server.terminationGracePeriodSeconds | int | `45` | Pod termination grace period in seconds. Covers the 5s preStop endpoint-drain delay plus uvicorn's 30s graceful shutdown window. Null keeps the Kubernetes default; zero is honored. |
| server.tolerations | list | `[]` | Tolerations for the server pod. |
| server.topologySpreadConstraints | list | `[]` | Topology spread constraints for the server pod. |
| server.volumeMounts | list | `[]` | Additional volume mounts for the server container. |
| server.volumes | list | `[]` | Additional volumes for the server pod. |

Versioning note:

- The chart deploys the image tagged `release-<appVersion>` by default; that
  tag is published together with the chart version by the umbrella release, so
  a checked-out chart version always has a matching default image.
- To deploy a specific image build, override `server.image.tag` explicitly
  (for example `--set server.image.tag=v0.1.13`).

**Gateway**: When `server.gateway.enabled=true`, the chart writes `[ingress] mode = "gateway"` in config.toml so the server returns the gateway address to clients. The gateway workload itself runs from the separate `ingress-gateway` chart (`manifests/charts/ingress-gateway`); its `--mode` is `header` for server `header`/`wildcard` routing, or `uri` for server `uri` routing. External access must be configured separately.

Set `[kubernetes].namespace` in config for the sandbox workload namespace and create that namespace before submitting workloads. Configure `OPENSANDBOX_SERVER_API_KEY` from a Secret in production. The container and its Service use port `80`; keep `[server].port = 80` when replacing `configToml`. The Service is `ClusterIP` unless `server.service.type` says otherwise.

## Upgrade and uninstall

```bash
helm upgrade opensandbox-server manifests/charts/server \
  --namespace opensandbox-system \
  --values values-server.yaml
helm uninstall opensandbox-server -n opensandbox-system
```

## References

- [OpenSandbox](https://github.com/opensandbox-group/OpenSandbox)
- [Helm deployment docs](../../HELM-DEPLOYMENT.md)
