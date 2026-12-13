---
title: Developer Console
description: Optional React console and FastAPI BFF for sandbox lifecycle operations, deployed beside the lifecycle server.
---

# Developer Console

OpenSandbox includes an **optional** developer console under [`console/`](https://github.com/opensandbox-group/OpenSandbox/tree/main/console) in the monorepo. It provides a web UI for common lifecycle tasks (list, create, renew, delete, endpoints, diagnostics) without putting API keys in the browser.

This guide is the **published entry point**. Local setup, frontend notes, and Kubernetes examples live next to the code:

| Topic | Location |
|-------|----------|
| Quick start | [console/README.md](https://github.com/opensandbox-group/OpenSandbox/blob/main/console/README.md) |
| Web UI | [console/web/README.md](https://github.com/opensandbox-group/OpenSandbox/blob/main/console/web/README.md) |
| Kubernetes manifests | [console/k8s/README.md](https://github.com/opensandbox-group/OpenSandbox/blob/main/console/k8s/README.md) |

## Relation to OSEP-0006

[OSEP-0006](https://github.com/opensandbox-group/OpenSandbox/blob/main/oseps/0006-developer-console.md) describes a phased console and server-side auth. The in-tree implementation is a **BFF adjunct**:

- Tenant **API keys** and **`BFF_ADMIN_TOKEN`** stay on the server/BFF; the SPA uses **httpOnly cookies**.
- **Sandbox history / usage analytics** (PostgreSQL) are planned for a later release; the MVP console uses the Lifecycle API only.

## High-level layout

```text
Browser → Console Web (static) → Console BFF (/api) → Lifecycle API (/v1)
                                      ↓
                              tenants.toml (same as server)
```

## Minimum deployment

1. Deploy the lifecycle server (see [Kubernetes deployment](../deployment/)).
2. Provide **`opensandbox-tenants`** ConfigMap (multi-tenant) or equivalent `tenants.toml` for the BFF.
3. Build and apply manifests under [`console/k8s/`](https://github.com/opensandbox-group/OpenSandbox/tree/main/console/k8s).

The console is **not** yet bundled in the umbrella Helm chart; run it as separate Deployments.

Console sessions are bound to the tenant API key or admin token used to sign in. Removing that key from `tenants.toml`, or restarting the BFF with a new `BFF_ADMIN_TOKEN`, ends those sessions on their next request. Logging out only clears the browser's cookie; rotate `BFF_SESSION_SECRET` to end every session at once.

## CI

Pull requests touching `console/` run the **Console Tests** workflow (`console/web` build and BFF compile).
