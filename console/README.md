# OpenSandbox Developer Console

Standalone **React SPA + FastAPI BFF** for sandbox operations. Aligns with [OSEP-0006](../oseps/0006-developer-console.md) as a **BFF adjunct** (httpOnly session; API keys stay on the server). The **upstream MVP** targets Lifecycle proxy + UI only; PostgreSQL history and server-side audit are deferred.

Long-form docs for the published site: [Developer Console guide](../docs/guides/developer-console.md).

## Layout

| Path | Description |
|------|-------------|
| [docs/PR-STACK-upstream.md](./docs/PR-STACK-upstream.md) | Plan for splitting extended console work into upstream PRs |
| [bff/](./bff/) | FastAPI BFF |
| [web/](./web/) | Vite + React + Ant Design |
| [k8s/](./k8s/) | Example manifests (adjust for your cluster) |

## Run BFF locally

```bash
cd console/bff
python -m venv .venv && source .venv/bin/activate
pip install -r requirements.txt
export LIFECYCLE_API_BASE=http://127.0.0.1:8090/v1
../scripts/extract-tenants-toml.sh
export TENANTS_TOML_PATH=$(pwd)/tenants.local.toml
export BFF_SESSION_SECRET=dev-change-me-use-at-least-32-chars
export BFF_ADMIN_TOKEN=dev-admin-token
uvicorn app.main:app --reload --port 8091
```

For production, mount the same `tenants.toml` as the lifecycle server.

## Run Web locally

```bash
# With BFF running:
cd console/web
npm install
npm run dev
```

Open the Vite URL (default `http://localhost:5173`) and sign in at `/login` (tenant API key or admin token). See [web/README.md](./web/README.md).

## Deployment notes

- Multi-tenant: ConfigMap **`opensandbox-tenants`** (same `tenants.toml` as the server). Example shape: [k8s/tenants-configmap.example.yaml](./k8s/tenants-configmap.example.yaml).
- Lifecycle: in-cluster `http://opensandbox-server.<namespace>.svc:8090/v1`, or HTTPS via ingress.
- **Pools:** Select a tenant in the Console to manage pools in its namespace. Key rotation retries only that tenant's configured keys.
