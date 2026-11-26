# opensandbox-server Helm Chart

OpenSandbox Lifecycle API server: provides sandbox create/delete and other lifecycle APIs, typically used with BatchSandbox/Pool on Kubernetes.

## Prerequisites

- Kubernetes 1.21.1+
- Helm 3.0+
- OpenSandbox CRDs installed (deploy opensandbox-controller first)

## Install

```bash
# Server only (default namespace opensandbox-system)
helm install opensandbox-server ./kubernetes/charts/opensandbox-server \
  --namespace opensandbox-system \
  --create-namespace

# With custom image and config
helm install opensandbox-server ./kubernetes/charts/opensandbox-server \
  --set server.image.repository=your-registry/opensandbox/server \
  --set server.image.tag=v0.1.0 \
  --namespace opensandbox-system \
  --create-namespace
```

### Deploy server and ingress-gateway together

To run both the Lifecycle API server and the ingress gateway (components/ingress) in one release, set `server.gateway.enabled=true`. The chart will deploy the server and the gateway (Deployment, Service, RBAC), and write server config `[ingress] mode = "gateway"` so the server returns the correct gateway address to clients.

```bash
helm install opensandbox-server ./kubernetes/charts/opensandbox-server \
  --namespace opensandbox-system \
  --create-namespace \
  --set server.gateway.enabled=true \
  --set server.gateway.host=gateway.example.com
```

Optional: override gateway image, replicas, or resources (see `server.gateway.*` in Configuration).

## Configuration

| Parameter | Description | Default |
|-----------|-------------|---------|
| `server.image.repository` | Server image repository | `sandbox-registry.../opensandbox/server` |
| `server.image.tag` | Server image tag | Chart `appVersion` |
| `server.replicaCount` | Server replicas. Flux deployments with more than one replica require shared PostgreSQL. | `2` |
| `server.strategy` | Deployment strategy override; single SQLite writer: `{type: Recreate}` | `{}` (Kubernetes default) |
| `server.resources` | CPU/memory requests and limits | See values.yaml |
| `namespaceOverride` | Deployment namespace | `opensandbox-system` |
| `configToml` | config.toml content ([ingress] block generated from server.gateway) | See values.yaml |
| `server.gateway.enabled` | When true: set server config to gateway and deploy components/ingress gateway | `false` |
| `server.gateway.host` | config `gateway.address` (address returned to clients) | `opensandbox.example.com` |
| `server.gateway.gatewayRouteMode` | server config and gateway route mode (header/uri) | `header` |
| `server.gateway.*` | Gateway image, replicas, port, dataplaneNamespace, providerType, resources | See values.yaml |

Versioning note:

- `server.image.tag` defaults to the chart `appVersion`.
- The chart package `version` and the image/app `appVersion` are intentionally
  separate. A server release branch or tag does not automatically imply a new
  Helm chart package version.
- If you want the chart to deploy a specific server release, override
  `server.image.tag` explicitly or consume a Helm package release whose chart
  version was published for that purpose.

**Gateway**: When `server.gateway.enabled=true`, the chart writes `[ingress] mode = "gateway"` in config.toml and deploys **components/ingress** Deployment/Service/RBAC; gateway `--mode` matches config. External access must be configured separately.

Set `[kubernetes].namespace` in config for the sandbox workload namespace. Override `api_key` via Secret or values in production.

### Flux + SandboxSched multi-instance

Use `server/opensandbox_server/examples/example.config.flux.ha.toml` as the starting point for `configToml`. Set `store.type = "postgresql"` and use the same PostgreSQL database and SandboxSched endpoint for every replica. Omit the example's `[ingress]` block because this chart renders it automatically. Inject the DSN through a Secret rather than writing it into `configToml`:

```yaml
server:
  replicaCount: 2
  autoMigrate: false
  postgresDSNSecret:
    name: opensandbox-postgresql
    key: dsn
  migrate:
    enabled: true
    postgresDSNSecret:
      name: opensandbox-postgresql-migration
      key: dsn
```

- `server.autoMigrate=false` makes the server verify the schema at startup instead of running DDL.
- `server.migrate.enabled=true` adds an init container that runs `opensandbox-server --config /etc/opensandbox/config.toml migrate-db`. It needs a DDL-capable DSN; `server.migrate.postgresDSNSecret` is used when set, otherwise it falls back to `server.postgresDSNSecret`.
- The database itself must be created by the customer DBA. The application never runs `CREATE DATABASE`.
- The migration records `opensandbox_schema_migrations` with a checksum; repeated runs are no-ops and an edited migration fails fast.

The local SQLite backend is supported only for a single OpenSandbox replica. Before switching an existing deployment, migrate the old catalog with `opensandbox-server migrate-snapshots` as described in `server/configuration.md`.

## Upgrade and uninstall

```bash
helm upgrade opensandbox-server ./kubernetes/charts/opensandbox-server -n opensandbox-system
helm uninstall opensandbox-server -n opensandbox-system
```

## References

- [Single-writer metadata persistence](../../../docs/guides/vm-snapshot.md#persisting-metadata-with-one-server-pod)

- [OpenSandbox](https://github.com/alibaba/OpenSandbox)
- [Helm deployment docs](../../docs/HELM-DEPLOYMENT.md)
