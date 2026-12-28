# Build and deploy

Source lives under [`console/`](../). Deploy **in the same cluster** as the lifecycle server; prefer an in-cluster Lifecycle Service URL.

Commands assume **repository root**. Kubernetes examples live in [`console/k8s/`](../k8s/README.md).

## Prerequisites

- OpenSandbox server running (Helm `manifests/charts/opensandbox` or equivalent) with `opensandbox-server` Service.
- ConfigMap **`opensandbox-tenants`** with the same `tenants.toml` as the server ([`tenants-configmap.example.yaml`](../k8s/tenants-configmap.example.yaml)).
- Container registry (e.g. `YOUR_REGISTRY.example.com`).

## 1. Build images (linux/amd64)

Production nodes are usually **amd64**. On Apple Silicon, pass **`--platform linux/amd64`** to avoid `exec format error`.

```bash
export REGISTRY=YOUR_REGISTRY.example.com
export TAG=0.1.0
export PLATFORM=linux/amd64

docker buildx use default
export DOCKER_BUILDKIT=1
docker login "${REGISTRY}"
```

### Base image `--build-arg`

Defaults match the repository Dockerfiles: `python:3.12-slim` (`console/bff/Dockerfile`), `node:22-slim`, and `nginxinc/nginx-unprivileged:1.27` (`console/web/Dockerfile`). Override with a private mirror if needed:

```bash
export BASE=YOUR_REGISTRY.example.com/mirror
export PYTHON_IMAGE="${BASE}/python:3.12-slim"
export NODE_IMAGE="${BASE}/node:22-slim"
export NGINX_IMAGE="${BASE}/nginxinc/nginx-unprivileged:1.27"
```

**BFF**

```bash
docker buildx build --platform "${PLATFORM}" \
  --build-arg PYTHON_IMAGE="${PYTHON_IMAGE:-python:3.12-slim}" \
  -t "${REGISTRY}/opensandbox-console-bff:${TAG}" \
  -f console/bff/Dockerfile \
  --push \
  console/bff
```

**Web** (check [`console/web/nginx.conf`](../web/nginx.conf) BFF upstream name)

```bash
docker buildx build --platform "${PLATFORM}" \
  --build-arg NODE_IMAGE="${NODE_IMAGE:-node:22-slim}" \
  --build-arg NGINX_IMAGE="${NGINX_IMAGE:-nginxinc/nginx-unprivileged:1.27}" \
  -t "${REGISTRY}/opensandbox-console-web:${TAG}" \
  -f console/web/Dockerfile \
  --push \
  console/web
```

Local web check:

```bash
cd console/web && npm ci && npm test && npm run build
```

## 2. Secrets and RBAC

```bash
kubectl apply -f console/k8s/console-bff-secret.example.yaml
kubectl apply -f console/k8s/console-bff-rbac.example.yaml
```

The secret must provide `BFF_SESSION_SECRET` (at least 32 characters) and `BFF_ADMIN_TOKEN`. Uncomment the optional node/pod rules in [`console-bff-rbac.example.yaml`](../k8s/console-bff-rbac.example.yaml) only if enabling node image preheat.

## 3. Deploy BFF and Web

1. Edit [`console-bff-deployment.example.yaml`](../k8s/console-bff-deployment.example.yaml): image, `LIFECYCLE_API_BASE`, `BFF_CORS_ORIGINS`, and optional feature flags (`BFF_HISTORY_*`, `BFF_PROMETHEUS_URL`, `BFF_GRAFANA_*`, `BFF_IMAGE_BUILD_*`). See [07-sandbox-history.md](./07-sandbox-history.md) for PostgreSQL history and recommendation configuration.
2. Edit [`console-web-deployment.example.yaml`](../k8s/console-web-deployment.example.yaml) and [`console-ingress.example.yaml`](../k8s/console-ingress.example.yaml) for your image tag and host.
3. Apply in order: `bff-deployment` → `web-deployment` → `ingress`.
