---
title: Fast Sandbox System Authentication
description: Enable verified TLS and Kubernetes TokenRequest authentication between Server, Ingress Gateway, and FastPath.
---

# Fast Sandbox System Authentication

Fast Sandbox System Authentication secures control-plane gRPC calls from `opensandbox-server` and `opensandbox-ingress-gateway` to `fast-sandbox-fastpath` using:

1. **Verified TLS** signed by a `cert-manager` Issuer/ClusterIssuer or pre-created TLS Secret.
2. **Short-lived Kubernetes `TokenRequest` credentials** (audience `fast-sandbox-fastpath`, max 3600s TTL) verified via cluster OIDC/JWKS and authorized per caller profile (`server` vs. `gateway`) and allowed workload namespaces.

Disabled by default (`enabled: false`) for zero-dependency local setups; once enabled, FastPath is strictly fail-closed with no plaintext or anonymous fallback.

## Prerequisites

- Kubernetes `1.22+` with `TokenRequest` and ServiceAccount OIDC discovery enabled.
- A TLS serving certificate for `fast-sandbox-fastpath` (via `cert-manager` `fastpath.tls.issuerRef` or `fastpath.tls.existingSecret`) and its **public CA certificate file (`ca.crt`)**.

## Scenario 1: In-Cluster Server and Ingress Gateway

When `opensandbox-server` and `opensandbox-ingress-gateway` run in `opensandbox-system`:

### 1. Publish the public CA and enable caller RBAC

```bash
# Publish ONLY the public ca.crt (never the private key)
kubectl create configmap fastpath-serving-ca \
  --namespace opensandbox-system \
  --from-file=ca.crt=/path/to/serving-ca.crt \
  --dry-run=client -o yaml | kubectl apply -f -

# Install ServiceAccount token-minting Roles in the base chart
helm upgrade --install base manifests/charts/base \
  --set fastSandbox.callerAuth.enabled=true
```

Verify both ServiceAccounts (`opensandbox-server` and `opensandbox-ingress-gateway`) return `yes` for `kubectl auth can-i create serviceaccounts/<sa> -n opensandbox-system --subresource=token --as=system:serviceaccount:opensandbox-system:<sa>`.

### 2. Enable TLS and caller auth across the three components

::: code-group

```yaml [1. fast-sandbox values.yaml]
fastpath:
  callerAuth:
    enabled: true
    namespaces:
      - opensandbox-dataplane   # Or ["*"] for all tenant namespaces
  tls:
    issuerRef:
      name: fast-sandbox-serving
      kind: ClusterIssuer       # Or omit issuerRef and set existingSecret: "<secret-name>"
```

```yaml [2. ingress-gateway values.yaml]
gateway:
  fastpathEndpoint: fast-sandbox-fastpath.opensandbox-system.svc:9090
  fastpathAuth:
    enabled: true
    caConfigMap: fastpath-serving-ca
```

```yaml [3. server values.yaml]
server:
  fastpath:
    caConfigMap: fastpath-serving-ca

configToml: |
  [kubernetes]
  namespace = "opensandbox-dataplane"
  fastpath_endpoint = "fast-sandbox-fastpath.opensandbox-system.svc:9090"
  fastpath_auth_enabled = true
  fastpath_tls_ca_file = "/etc/opensandbox/fastpath-ca/ca.crt"
```

:::

Upgrade `fast-sandbox` first (wait for `certificate/fast-sandbox-fastpath` Ready and `deploy/fast-sandbox-controller` rollout), followed by `ingress-gateway` and `opensandbox-server`.

## Scenario 2: External Server Using `kubeconfig`

When `opensandbox-server` runs outside the cluster via `[kubernetes].kubeconfig_path`:

1. **Grant token-minting RBAC to your `kubeconfig` identity in `base`**:

```yaml
fastSandbox:
  callerAuth:
    enabled: true
    createServerServiceAccount: true   # Needed when the in-cluster server chart is not installed
    externalServerSubjects:
      - kind: User                     # Or Group / ServiceAccount matching your kubeconfig
        apiGroup: rbac.authorization.k8s.io
        name: external-opensandbox-server
```

2. **Add the external hostname to `fastpath.tls.dnsNames`** on the `fast-sandbox` chart (e.g., `dnsNames: ["fastpath.example.com"]`).
3. **Configure the external Server's `config.toml`** (if your cluster uses a custom system namespace instead of `opensandbox-system`, also export `POD_NAMESPACE=<system-namespace>`):

```toml
[kubernetes]
kubeconfig_path = "/etc/opensandbox/kubeconfig"
namespace = "opensandbox-dataplane"
fastpath_endpoint = "fastpath.example.com:9090"
fastpath_auth_enabled = true
fastpath_tls_ca_file = "/etc/opensandbox/fastpath-ca/ca.crt"
# Optional override when connecting via localhost port-forward:
# fastpath_tls_server_name = "fast-sandbox-fastpath.opensandbox-system.svc"
```

## Upgrading Existing Clusters from Plaintext

Because `fast-sandbox-controller` and `opensandbox-server` use `Recreate` strategy and fail closed once enabled, switch during a short maintenance window:

1. Upgrade `fast-sandbox`, `ingress-gateway`, and `opensandbox-server` binaries first with `callerAuth.enabled: false`.
2. Create the `fastpath-serving-ca` ConfigMap and upgrade `base` with `fastSandbox.callerAuth.enabled=true`.
3. Enable `fastpath.callerAuth.enabled`, `gateway.fastpathAuth.enabled`, and `[kubernetes].fastpath_auth_enabled` across the three releases.

## Configuration Reference

| Component | Key | Default | Purpose |
|---|---|---|---|
| `base` chart | `fastSandbox.callerAuth.enabled` | `false` | Create token-minter Roles/RoleBindings in the system namespace. |
| `base` chart | `fastSandbox.callerAuth.createServerServiceAccount` | `false` | Create `opensandbox-server` ServiceAccount for external servers. |
| `base` chart | `fastSandbox.callerAuth.externalServerSubjects` | `[]` | Extra RBAC subjects permitted to mint `opensandbox-server` tokens. |
| `fast-sandbox` chart | `fastpath.callerAuth.enabled` | `false` | Enforce TLS + TokenRequest verification on FastPath gRPC. |
| `fast-sandbox` chart | `fastpath.callerAuth.namespaces` | `[]` (`[resourceNamespace]`) | Allowed workload namespaces (`["*"]` allows all). |
| `fast-sandbox` chart | `fastpath.tls.existingSecret` / `issuerRef.*` / `dnsNames` | `""` / `fast-sandbox-serving` / `[]` | FastPath serving TLS certificate configuration. |
| `ingress-gateway` chart | `gateway.fastpathAuth.enabled` / `caConfigMap` / `serverName` | `false` / `""` / `""` | Gateway FastPath TLS + TokenRequest auth settings. |
| `server` chart & `config.toml` | `server.fastpath.caConfigMap` & `fastpath_auth_enabled` / `fastpath_tls_ca_file` / `fastpath_tls_server_name` | `""` & `false` / `null` / `null` | Server FastPath TLS + TokenRequest auth settings. |
