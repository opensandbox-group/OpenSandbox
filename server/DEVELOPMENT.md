# Development Guide

## Setup

```bash
cd OpenSandbox/server
uv sync --all-groups
cp opensandbox_server/examples/example.config.toml ~/.sandbox.toml
# Edit ~/.sandbox.toml as needed
uv run opensandbox-server
```

Example dev config:

```toml
[server]
host = "0.0.0.0"
port = 8080
api_key = "your-secret-api-key-change-this"

[log]
level = "DEBUG"

[runtime]
type = "docker"
execd_image = "opensandbox/execd:release-1.3.1"

[docker]
network_mode = "bridge"
```

## Testing

Docker daemon required for integration tests.

```bash
uv run pytest                                    # full suite
uv run pytest tests/test_docker_service.py       # single file
uv run pytest tests/k8s                          # k8s tests
uv run ruff check                                # lint
uv run pyright                                   # type check
uv run pytest --cov=opensandbox_server --cov-report=term  # with coverage
```

### FastPath stub regeneration

The gRPC stubs under `opensandbox_server/services/fast_sandbox/generated/` are generated from the fast-sandbox repo's `api/proto/v2/fastpath.proto`. Regenerate them after fast-sandbox proto changes (version must match `grpcio-tools` in `pyproject.toml` — currently protobuf Python 7.35.x / grpcio 1.83.x):

```bash
# from the server/ directory; <proto-dir> holds fastpath.proto
uv run python -m grpc_tools.protoc \
  -I <proto-dir> \
  --python_out=opensandbox_server/services/fast_sandbox/generated \
  --grpc_python_out=opensandbox_server/services/fast_sandbox/generated \
  <proto-dir>/fastpath.proto
```

Then post-process both files to match the checked-in style: prepend the pyright banner (`# pyright: reportAttributeAccessIssue=false` + "protobuf-generated modules expose dynamic attributes.") and rewrite the grpc module's `import fastpath_pb2 as fastpath__pb2` to `from . import fastpath_pb2 as fastpath__pb2` (relative import).

## Architecture

Layered architecture:

1. **HTTP Layer** — FastAPI routes, request validation, response serialization
2. **Middleware Layer** — authentication, cross-cutting concerns
3. **Service Layer** — business logic abstraction (`sandbox_service.py`, `snapshot_service.py`, etc.)
4. **Runtime Layer** — Docker (`services/docker/`) and Kubernetes (`services/k8s/`) implementations

### Request Flow: Create Sandbox

```
Client → POST /sandboxes
  → Auth Middleware validates API key
  → lifecycle.create_sandbox() receives CreateSandboxRequest
  → await sandbox_service.create_sandbox(request)
  → Runtime provisions the sandbox and waits for readiness
  → Returns 202 Accepted with Running status
```

Creation is synchronous from the client's perspective: the request remains open while the runtime provisions the sandbox. Docker moves blocking provisioning work to a worker thread but awaits its result; Kubernetes waits for the workload to be Running with an IP address. Provisioning failures are returned by the create request rather than a background Pending-to-Running flow.

### Expiration System

In-memory timer tracking per sandbox. On timeout, sandbox is cleaned up automatically. Timers synchronized via lock for thread safety.

## Docker Runtime

### Network Modes

**Bridge (recommended):** isolated per-container networking with host-mapped ports (or deprecated server reverse-proxy via `/v1/sandboxes/{sandbox_id}/proxy/{port}`).
- Direct endpoint (`GET /v1/sandboxes/{sandbox_id}/endpoints/{port}`): `{host}:{mapped_port}`

**Host:** sandboxes share the host network namespace and bind ports directly on the host. Not recommended — no network isolation.
- Direct endpoint (`GET /v1/sandboxes/{sandbox_id}/endpoints/{port}`): `{host}:{port}`

```bash
# Local Docker
export DOCKER_HOST="unix:///var/run/docker.sock"

# Remote Docker
export DOCKER_HOST="ssh://user@remote-host"
```

### Egress Sidecar (bridge + `networkPolicy`)

- Config: set `[egress].image`; sidecar starts only when request carries `networkPolicy`. Requires `network_mode="bridge"`.
- Network: main container shares sidecar netns (`network_mode=container:<sidecar>`); main drops `NET_ADMIN`; sidecar keeps `NET_ADMIN` for iptables/DNS redirect.
- Ports: host port bindings on sidecar; main container labels record mapped ports for endpoint resolution.
- Lifecycle: sidecar cleaned up on create failure / delete / expiration / abnormal recovery; startup removes orphaned sidecars.
- Injection: `OPENSANDBOX_EGRESS_RULES` env passes `networkPolicy` JSON; sidecar image pulled before start.
