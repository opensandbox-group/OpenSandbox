# OpenSandbox Console Web

React + Vite + Ant Design SPA. Talks to the BFF at `/api` with cookie sessions; **no Lifecycle API key in the browser**.

## Development

Terminal 1 — BFF ([../README.md](../README.md)):

```bash
cd ../bff && source .venv/bin/activate
uvicorn app.main:app --reload --port 8091
```

Terminal 2 — Web:

```bash
npm install
npm run dev
```

Open the Vite URL (default `http://localhost:5173`). Sign in at `/login` (tenant API key or admin token).

## Build

```bash
npm run build
```

Output in `dist/`; serve via nginx or ingress (same origin as BFF recommended).

## Snapshot creation regression checks

Run these commands in `console/web` with a Python virtual environment. The script serves the built page through Playwright's request interception and mocks the BFF. It needs no cluster or credentials.

```bash
npm ci
npm run build
python -m pip install playwright==1.62.0
python -m playwright install chromium
python tests/snapshot_progress.py -v
```

Set `CHROMIUM_PATH` to use an existing Chromium executable instead of downloading a browser.

## Routes (summary)

| Path | Notes |
|------|--------|
| `/` | Overview KPIs |
| `/sandboxes`, `/sandboxes/new`, `/sandboxes/:id` | Tenant lifecycle |
| `/history/*`, `/images/*` | History and image tooling |
| `/admin/sandboxes` | Admin global list |
| `/snapshots`, `/pools`, `/diagnostics` | Phase 2 ops |
| `/platform/*` | Health, version, K8s, settings |

Full matrix: [../docs/05-feature-matrix.md](../docs/05-feature-matrix.md).
