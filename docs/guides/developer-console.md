---
title: Developer Console
description: Web UI and FastAPI BFF for managing sandboxes, endpoints, and diagnostics without exposing API keys to the browser.
---

# Developer Console

OpenSandbox ships an optional web console under [`console/`](https://github.com/opensandbox-group/OpenSandbox/tree/main/console) (React SPA + FastAPI BFF) for day-to-day sandbox management:

- **Sign in safely**: Authenticate with a tenant API key or platform `BFF_ADMIN_TOKEN`. The BFF holds credentials server-side and issues `httpOnly` session cookies so API keys never enter browser storage.
- **Lifecycle operations**: List, create, renew, and terminate sandboxes, open an interactive browser shell (`/sandboxes/:id/shell` bridged through BFF WebSocket to `execd` PTY), inspect exposed endpoints, and view workload diagnostics (note that `/pools` views are platform-scoped rather than tenant-isolated).
- **Optional extended capabilities**: When configured with shared PostgreSQL (`[store.lifecycle_history]`), Prometheus, Grafana, or OSS, the console also supports sandbox apply history, tenant usage allocation, label statistics, async CPU/memory resource recommendations, embedded Grafana monitoring with Admin platform settings, an image catalog with node preheat, and remote image build contexts. See [`console/docs/07-sandbox-history.md`](https://github.com/opensandbox-group/OpenSandbox/blob/main/console/docs/07-sandbox-history.md) and [`console/docs/06-build-and-deploy.md`](https://github.com/opensandbox-group/OpenSandbox/blob/main/console/docs/06-build-and-deploy.md).

```text
Browser ──(httpOnly cookie)──► Console Web (SPA) ──► Console BFF (/api) ──► Lifecycle Server (/v1)
                                                           │
                                                    tenants.toml (shared with Server)
```

## Run Locally

Start the FastAPI BFF pointed at a running Lifecycle Server, then launch the Vite web frontend:

```bash
# 1. Start the BFF (port 8091)
cd console/bff
python -m venv .venv && source .venv/bin/activate
pip install -r requirements.txt
export LIFECYCLE_API_BASE=http://127.0.0.1:8080/v1
export TENANTS_TOML_PATH=/path/to/tenants.toml
export BFF_SESSION_SECRET="replace-with-at-least-32-random-chars"
export BFF_ADMIN_TOKEN="replace-with-admin-token"
uvicorn app.main:app --port 8091

# 2. Start the Web UI (default http://localhost:5173)
cd ../web
npm install && npm run dev
```

## Deploy on Kubernetes

The console runs as standalone `web` and `bff` Deployments alongside `opensandbox-server` (not bundled in the umbrella Helm chart):

1. Ensure the Lifecycle Server is running (see [Kubernetes Deployment](/deployment/)) and prepare the shared `opensandbox-tenants` ConfigMap (`tenants.toml`) if using [Multi-Tenancy](/guides/multi-tenancy).
2. Customize image tags, `LIFECYCLE_API_BASE`, `BFF_SESSION_SECRET`, `BFF_ADMIN_TOKEN`, `BFF_CORS_ORIGINS`, and Ingress `host` in [`console/k8s/*.example.yaml`](https://github.com/opensandbox-group/OpenSandbox/tree/main/console/k8s).
3. Apply the manifests in order (`secret` → `rbac` → `bff-deployment` → `web-deployment` → `ingress`); see [`console/k8s/README.md`](https://github.com/opensandbox-group/OpenSandbox/blob/main/console/k8s/README.md) for verification commands.
