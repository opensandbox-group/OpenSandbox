---
title: Agentgateway Egress
description: Enforce centralized outbound sandbox policies using agentgateway and OpenSandbox Egress Forward Mode on Docker and Kubernetes.
---

# Agentgateway Egress Example

Connect OpenSandbox [Egress Forward Mode](/guides/egress-forward-mode) (`[egress] mode = "forward"`) to [`agentgateway`](https://github.com/agentgateway/agentgateway) (`v1.8.1+`) so all outbound TCP connections from sandboxes are transparently tunneled via HTTP(S) `CONNECT`, tagged with sandbox/namespace identity headers, and filtered centrally by TLS SNI or HTTP `Host`.

```text
sandbox workload (no proxy env vars, no NET_ADMIN/NET_RAW)
   │  nftables transparent redirect
   ▼
opensandbox/egress (mode = "forward")
   │  CONNECT <original-ip>:<port> + Proxy-Authorization + OpenSandbox-Sandbox-Id
   ▼
agentgateway v1.8.1+ (Tunnel mode)
   │  networkAuthorization + TLS SNI / HTTP Host routing + structured audit logs
   ▼
upstream origin (dialed via gateway DNS on the authorized hostname)
```

::: warning Demo Credentials
Sample files under `examples/agentgateway-egress/` use demo tokens (`opensandbox-demo-key` and `Bearer opensandbox-demo-token`) for local walkthroughs. Replace them before exposing services outside `127.0.0.1`.
:::

## Option A: Docker (Standalone `agentgateway`)

```shell
# 1. Start agentgateway
docker run -d --name agentgateway-egress \
  -p 3128:3128 \
  -v "$(pwd)/examples/agentgateway-egress/docker/agentgateway.yaml:/etc/agentgateway/config.yaml:ro" \
  cr.agentgateway.dev/agentgateway:v1.8.1 \
  -f /etc/agentgateway/config.yaml

# 2. Start opensandbox-server (on Linux Docker Engine, set upstream_proxy.url to the bridge/host gateway IP)
opensandbox-server --config examples/agentgateway-egress/docker/server.toml

# 3. Run verification checks
SANDBOX_DOMAIN=127.0.0.1:8080 SANDBOX_API_KEY=opensandbox-demo-key \
  uv run python examples/agentgateway-egress/main.py
```

## Option B: Kubernetes (Gateway API)

Requires Kubernetes **1.30+** and Gateway API `v1.7.0` standard CRDs (`TLSRoute` `v1`):

::: info Older Kubernetes Clusters
If your cluster runs Kubernetes `< 1.30` without Gateway API `v1` `TLSRoute`, use [Option C](#option-c-kubernetes-standalone-with-outer-https) instead.
:::

```shell
# 1. Install Gateway API CRDs and agentgateway
kubectl apply --server-side --force-conflicts \
  -f https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.7.0/standard-install.yaml
helm upgrade -i agentgateway-crds oci://cr.agentgateway.dev/charts/agentgateway-crds \
  --create-namespace -n agentgateway-system --version v1.8.1
helm upgrade -i agentgateway oci://cr.agentgateway.dev/charts/agentgateway \
  -n agentgateway-system --version v1.8.1 --wait

# 2. Apply egress Gateway manifests
kubectl create namespace opensandbox --dry-run=client -o yaml | kubectl apply -f -
kubectl apply -f examples/agentgateway-egress/kubernetes/gateway-api.yaml
kubectl wait --for=condition=Programmed gateway/opensandbox-egress -n opensandbox --timeout=60s

# 3. Port-forward an in-cluster opensandbox-server configured with examples/agentgateway-egress/kubernetes/server.toml
kubectl port-forward -n opensandbox-system svc/opensandbox-server 8080:80

# 4. Run verification checks
SANDBOX_DOMAIN=127.0.0.1:8080 SANDBOX_API_KEY=opensandbox-demo-key \
SANDBOX_USE_SERVER_PROXY=true EXPECTED_NAMESPACE=opensandbox \
  uv run python examples/agentgateway-egress/main.py
```

## Option C: Kubernetes (Standalone with Outer HTTPS)

Secures the hop between sandbox egress sidecars and `agentgateway` with TLS (`ca_secret_name = "gateway-ca"`) without requiring Gateway API CRDs:

```shell
# 1. Mint a CA + server TLS certificate and store them as Kubernetes Secrets
mkdir -p /tmp/ag-k8s-certs
openssl req -x509 -newkey rsa:2048 -nodes -keyout /tmp/ag-k8s-certs/ca.key -out /tmp/ag-k8s-certs/ca.crt \
  -days 30 -subj "/CN=opensandbox-agentgateway-ca"
openssl req -newkey rsa:2048 -nodes -keyout /tmp/ag-k8s-certs/tls.key -out /tmp/ag-k8s-certs/tls.csr \
  -subj "/CN=agentgateway-standalone.opensandbox.svc.cluster.local"
printf "subjectAltName=DNS:agentgateway-standalone,DNS:agentgateway-standalone.opensandbox,DNS:agentgateway-standalone.opensandbox.svc,DNS:agentgateway-standalone.opensandbox.svc.cluster.local\n" \
  > /tmp/ag-k8s-certs/ext.cnf
openssl x509 -req -in /tmp/ag-k8s-certs/tls.csr -CA /tmp/ag-k8s-certs/ca.crt -CAkey /tmp/ag-k8s-certs/ca.key \
  -CAcreateserial -out /tmp/ag-k8s-certs/tls.crt -days 30 -extfile /tmp/ag-k8s-certs/ext.cnf

kubectl create namespace opensandbox --dry-run=client -o yaml | kubectl apply -f -
kubectl create secret generic gateway-ca -n opensandbox --from-file=ca.crt=/tmp/ag-k8s-certs/ca.crt \
  --dry-run=client -o yaml | kubectl apply -f -
kubectl create secret tls gateway-tls -n opensandbox --cert=/tmp/ag-k8s-certs/tls.crt --key=/tmp/ag-k8s-certs/tls.key \
  --dry-run=client -o yaml | kubectl apply -f -

# 2. Deploy standalone agentgateway
kubectl apply -f examples/agentgateway-egress/kubernetes/standalone-https.yaml
kubectl rollout status deployment/agentgateway-standalone -n opensandbox --timeout=60s
```

Then switch `[egress.upstream_proxy]` in `kubernetes/server.toml` to Option 2 (`url = "https://agentgateway-standalone.opensandbox.svc.cluster.local:3128"`, `ca_secret_name = "gateway-ca"`, commenting out Option 1's keys) and re-run `examples/agentgateway-egress/main.py`.

## Option D: Scoped HTTPS Credential Injection (`dynamicCa`)

To inject an upstream API key for specific HTTPS requests without exposing it to the sandbox—for example, allowing only one sandbox to read `GET /v1/builds/42/status` while withholding the key from `/v1/builds/43/status`, `POST` requests, and other sandboxes—terminate inner TLS on `agentgateway` with `tls.mode: dynamicCa` and gate `transformations.request.set` on `source.connectHeaders["opensandbox-sandbox-id"]`.

This pattern uses three separate TLS trust boundaries:

1. **Outer `CONNECT` tunnel (`outer-ca`)**: `opensandbox/egress` verifies `agentgateway`'s `:3128` listener certificate (`OPENSANDBOX_EGRESS_MITMPROXY_UPSTREAM_EXTRA_CA`).
2. **Inner `dynamicCa` (`dynamic-ca`)**: the sandbox workload trusts the gateway's dynamic signing CA (`dynamic-ca.crt`) instead of the upstream CA.
3. **Upstream origin (`upstream-ca`)**: `agentgateway` verifies the build service certificate via `backendTLS.root`.

Run the self-contained Docker verification with `opensandbox/egress:release-1.3.0` and `cr.agentgateway.dev/agentgateway:v1.8.1`:

```shell
./examples/agentgateway-egress/dynamic-ca/verify.sh
```

See [dynamic-ca/agentgateway.yaml](https://github.com/opensandbox-group/OpenSandbox/blob/main/examples/agentgateway-egress/dynamic-ca/agentgateway.yaml) for the complete `v1.8.1` configuration. Returning `null` from `transformations.request.set` (or listing `x-api-key` under `transformations.request.remove` on fallback routes) ensures a sandbox cannot supply or retain its own `X-API-Key` header on unauthorized requests.

Note that `verify.sh` launches `opensandbox/egress` sidecars directly with fixed fixture IDs (`sbx-authorized` and `sbx-other`) for a self-contained test; in real `opensandbox-server` deployments, match the platform-assigned sandbox ID (or namespace/tenant headers on Kubernetes) and bake or mount the `dynamicCa` root certificate into the workload image.

## Key Configuration Rules

- **Use Tunnel mode (`tunnelProtocol: connect` / `connect.mode: Tunnel`)**: OpenSandbox forward mode dials numeric `CONNECT <IP>:<port>` authorities; Tunnel mode re-parses TLS SNI and HTTP `Host` headers so domain allowlists work without relying on raw destination IPs.
- **Require `agentgateway >= v1.8.0`** when pairing outer HTTPS `CONNECT` with inner plaintext HTTP (port `80`).

## References

- [Egress Forward Mode Guide](/guides/egress-forward-mode)
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/agentgateway-egress)
