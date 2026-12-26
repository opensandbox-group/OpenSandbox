# ingress-gateway

![Version: 1.3.2-rc.2](https://img.shields.io/badge/Version-1.3.2--rc.2-informational?style=flat-square) ![AppVersion: 1.3.2-rc.2](https://img.shields.io/badge/AppVersion-1.3.2--rc.2-informational?style=flat-square)

Helm chart for deploying the OpenSandbox ingress gateway (components/ingress)

**Homepage:** <https://github.com/opensandbox-group/OpenSandbox>

## Maintainers

| Name | Email | Url |
| ---- | ------ | --- |
| OpenSandbox Team |  |  |

## Source Code

* <https://github.com/opensandbox-group/OpenSandbox/tree/main/manifests/charts/ingress-gateway>
* <https://github.com/opensandbox-group/OpenSandbox/tree/main/components/ingress>

## Requirements

Kubernetes: `>=1.22.0-0`

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| fullnameOverride | string | `"opensandbox-ingress-gateway"` | Resource names and app.kubernetes.io/name are fixed to this value, independent of release name (keeps names stable across releases). |
| gateway.activity.enabled | bool | `false` | Enable activity recording. |
| gateway.activity.minInterval | string | `"5s"` | Min interval between activity writes for the same sandbox. |
| gateway.activity.redisDsn | string | `"redis://127.0.0.1:6379/0"` | Redis DSN; must match the server's [automation.idle_pause] redis.dsn. |
| gateway.activity.ttlSeconds | int | `1800` | TTL for activity keys; keep equal to the server's activity_ttl_seconds. |
| gateway.affinity | object | `{}` | Affinity for the gateway pod. Empty (`{}`) uses soft pod anti-affinity on kubernetes.io/hostname so multi-replica gateways spread across nodes without blocking single-node clusters; supply a custom affinity map to override without merging, or set to null to omit. |
| gateway.containerSecurityContext | object | `{}` | Container-level security context for the gateway container. |
| gateway.dataplaneNamespace | string | `"opensandbox"` | Deprecated and ignored; the gateway watches sandboxes across all namespaces (use gateway.fastSandboxNamespace to scope unsigned Fast Sandbox routing). |
| gateway.env | list | `[]` | Additional environment variables for the gateway container (e.g. OTEL_EXPORTER_OTLP_ENDPOINT / OTEL_SERVICE_NAME for OTLP metrics and traces; set OTEL_TRACES_EXPORTER=none for metrics-only, OTEL_TRACES_SAMPLER for ratio sampling, and OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE=cumulative when exporting to Prometheus / OTel Collector prometheusexporter). |
| gateway.fastSandboxNamespace | string | `""` | Restricts Fast Sandbox to one namespace and enables unsigned wildcard routing. Empty requires signed scopes; unsigned access needs external protection. |
| gateway.fastpathAuth.caConfigMap | string | `""` | Public serving CA ConfigMap (ca.crt). Empty uses system trust roots. |
| gateway.fastpathAuth.enabled | bool | `false` | Enable FastPath caller authentication and TLS (default false; set true to enforce caller authentication over TLS). |
| gateway.fastpathAuth.serverName | string | `""` | Expected FastPath certificate DNS name. Empty uses the endpoint hostname. |
| gateway.fastpathEndpoint | string | `""` | FastPath gRPC endpoint; required for fast-sandbox, enables mixed routing otherwise. |
| gateway.gatewayRouteMode | string | `"header"` | Routing mode: header (including wildcard hosts) or uri. |
| gateway.h2cEnabled | bool | `false` | Accept cleartext HTTP/2 (h2c) on the gateway port so native gRPC clients can reach sandboxes. Requires an ingress image that supports the h2c-enabled flag. |
| gateway.httpConnectionPool.idleConnTimeout | string | `"90s"` | Maximum HTTP connection idle time (Go duration). Zero disables idle expiration; must be nonnegative. |
| gateway.httpConnectionPool.maxIdleConns | int | `1024` | Maximum idle HTTP connections across all upstream hosts. Zero means no total limit; must be nonnegative. |
| gateway.httpConnectionPool.maxIdleConnsPerHost | int | `128` | Maximum idle HTTP connections per upstream host. Zero uses Go's default of 2; must be nonnegative. |
| gateway.image | object | `{"pullPolicy":"IfNotPresent","repository":"sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/ingress","tag":""}` | Gateway image configuration. |
| gateway.image.pullPolicy | string | `"IfNotPresent"` | Gateway image pull policy. |
| gateway.image.repository | string | `"sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/ingress"` | Gateway image repository. |
| gateway.image.tag | string | `""` | Gateway image tag. Empty uses the release-<appVersion> image tag published for this chart version. Custom gateway.shutdownTimeout values require an ingress image that supports the --shutdown-timeout flag. |
| gateway.lifecycle | object | `{}` | Container lifecycle hooks. Empty (`{}`) uses a default 5s preStop exec sleep so Service endpoints drain before the gateway receives SIGTERM; supply a custom lifecycle map to override without merging into the default hook, or set to null to omit lifecycle hooks. Hook commands must exist in the gateway image. |
| gateway.logLevel | string | `"info"` | Gateway log level. |
| gateway.nodeSelector | object | `{}` | Node selector for the gateway pod. |
| gateway.podAnnotations | object | `{}` | Extra annotations for the gateway pod. |
| gateway.podDisruptionBudget | object | `{"enabled":true,"maxUnavailable":null,"minAvailable":null}` | PodDisruptionBudget for multi-replica gateways. Rendered only when enabled is true and gateway.replicaCount > 1 so single-replica dev/CI installs never block node drains. |
| gateway.podDisruptionBudget.enabled | bool | `true` | Enable PodDisruptionBudget rendering when gateway.replicaCount > 1. |
| gateway.podDisruptionBudget.maxUnavailable | string | `nil` | Maximum unavailable pods during voluntary disruptions. Mutually exclusive with minAvailable. |
| gateway.podDisruptionBudget.minAvailable | string | `nil` | Minimum available pods during voluntary disruptions. Defaults to 1 when neither minAvailable nor maxUnavailable is set; mutually exclusive with maxUnavailable. |
| gateway.podLabels | object | `{}` | Extra labels for the gateway pod. |
| gateway.podSecurityContext | object | `{}` | Pod-level security context for the gateway pod. |
| gateway.port | int | `28888` | Gateway container port. |
| gateway.priorityClassName | string | `""` | Priority class name for the gateway pod. |
| gateway.providerType | string | `"batchsandbox"` | Gateway provider type (batchsandbox, agent-sandbox, or fast-sandbox). |
| gateway.renewIntent.enabled | bool | `false` | Enable renew-intent publishing. |
| gateway.renewIntent.minIntervalSeconds | int | `60` | Min seconds between intents for the same sandbox (integer seconds, not a duration). |
| gateway.renewIntent.queueKey | string | `"opensandbox:renew:intent"` | Redis list key; must match the server's [renew_intent] redis.queue_key. |
| gateway.renewIntent.queueMaxLen | int | `0` | Max queue length (0 = no cap). |
| gateway.renewIntent.redisDsn | string | `"redis://127.0.0.1:6379/0"` | Redis DSN; must match the server's [renew_intent] redis.dsn. |
| gateway.replicaCount | int | `2` | Number of gateway replicas. |
| gateway.resources | object | `{"limits":{"cpu":"4","memory":"8Gi"},"requests":{"cpu":"2","memory":"4Gi"}}` | Resource requests and limits for the gateway (1:2 overcommit ratio). |
| gateway.secureAccess.existingSecret | string | `""` | Name of an existing Secret holding the signing key ring. Mutually exclusive with keys. The Secret must carry a `keys` entry containing the ring, "a=<base64-secret>[,b=<base64-secret>...]". The chart wires it into the `--secure-access-keys` arg via $(...) env expansion, so key material never appears in values or pod args. |
| gateway.secureAccess.keys | list | `[]` | List of signing keys. Each entry: { key_id: "a", key: "<base64-secret>" }. key_id must be exactly one character in [0-9a-z]. Mutually exclusive with existingSecret. |
| gateway.service | object | `{"nodePort":"","port":80,"type":"ClusterIP"}` | Service settings for the gateway. |
| gateway.service.nodePort | string | `""` | Static nodePort (used when the service type is NodePort or LoadBalancer). |
| gateway.service.port | int | `80` | Service port. The targetPort always points to gateway.port. |
| gateway.service.type | string | `"ClusterIP"` | Service type for the gateway. |
| gateway.shutdownTimeout | string | `""` | Graceful HTTP and WebSocket shutdown timeout (Go duration, e.g. "45s"). Empty uses the ingress binary default (45s) without passing the `--shutdown-timeout` flag so released images remain compatible. |
| gateway.startupProbe | object | `{}` | Optional startup probe to allow informer-cache sync before liveness/readiness probes run. |
| gateway.strategy | object | `{}` | Deployment update strategy. Empty (`{}`) uses RollingUpdate with maxUnavailable 0 and maxSurge 1; supply a custom strategy map (e.g. `{type: Recreate}`) to override without merging rollingUpdate, or set to null to omit and use the Kubernetes default. |
| gateway.terminationGracePeriodSeconds | int | `60` | Pod termination grace period in seconds. Covers the 5s preStop endpoint-drain delay, the 45s graceful shutdown window, and post-shutdown worker cleanup. Null keeps the Kubernetes default; zero is honored. |
| gateway.tolerations | list | `[]` | Tolerations for the gateway pod. |
| gateway.topologySpreadConstraints | list | `[]` | Topology spread constraints for the gateway pod. |
| gateway.wake.enabled | bool | `false` | Enable wake-on-access. |
| gateway.wake.maxFlightLifetime | string | `"5m"` | Max lifetime of one wake flight; expiry releases the restore permit while the resume converges server-side. Must exceed parkBudget. |
| gateway.wake.parkBudget | string | `"5s"` | Park budget per wake flight (must exceed the FastPath wait timeout plus one GetSandbox RPC). |
| gateway.wake.parkMax | int | `1024` | Parking lot capacity: max concurrently parked requests per replica. |
| gateway.wake.restoreMax | int | `256` | Concurrent restore permits per replica (must be <= parkMax); a flight holds its permit until the restore reaches a terminal outcome. |
| gateway.wake.retryFactor | string | `"1.3"` | Exponential growth factor of the wake poll interval. |
| gateway.wake.retryInterval | string | `"50ms"` | First readiness-poll interval of a wake flight. |
| gateway.wake.retryJitter | string | `"0.1"` | Relative jitter applied to the wake poll interval. |
| imagePullSecrets | list | `[]` | Image pull secrets for the gateway deployment. Each entry: {name: <secret-name>}. |
| nameOverride | string | `""` | Override the name of the chart |
| namespaceOverride | string | `""` | Override the namespace (default: opensandbox-system) |
| rbac.create | bool | `true` | Specifies whether the gateway RBAC resources (ClusterRole + binding for reading configured sandbox CRDs) should be created. |

----------------------------------------------
Autogenerated from chart metadata using [helm-docs v1.14.2](https://github.com/norwoodj/helm-docs/releases/v1.14.2)
