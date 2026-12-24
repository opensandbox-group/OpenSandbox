# Development Guide - execd

## Getting Started

### Prerequisites

- **Go 1.26+** — match `go.mod`
- **Make** — build automation
- **C compiler and static libc (Linux only)** — build the fail-closed isolated-session workload gate
- **Docker/Podman** — containerized testing (optional)
- **Jupyter Server** — required for integration tests

### Setup

```bash
cd components/execd
go mod download
make build        # → bin/execd (+ bin/opensandbox-session-gate on Linux)
```

The published execd container already installs the isolated-session gate. For a Linux source build that will serve isolated-session APIs, install the gate at its fixed trusted runtime path before starting execd:

```bash
make build-session-gate
sudo make install-session-gate
# installs mode-0555 copies at:
#   /usr/local/libexec/opensandbox-session-gate  (distribution source)
#   /opt/opensandbox/opensandbox-session-gate    (execd runtime)
```

The build and install are deliberately separate so compilation never runs under `sudo`; the install target only copies the previously built helper. The `/opt/opensandbox` directory and gate must remain root-owned and must not be group- or world-writable. Plain execd APIs can run without the gate, but `/v1/isolated/capabilities` reports `available: false` and isolated-session creation fails closed when the gate is absent or untrusted.

## Project Structure

```
execd/
├── main.go                 # Entry point (startup order, HTTP server, shutdown)
├── Makefile                # Build automation
├── Dockerfile              # Container image
├── bootstrap.sh            # Container entrypoint (binary selection, init mode)
├── configs/                # Example isolation config TOMLs
├── native/                 # C sources for Linux helpers (session gate, launcher)
├── pkg/
│   ├── flag/               # CLI flag parsing (env first, flag overrides)
│   ├── log/                # Structured logger wrapper + command/token sanitization
│   ├── web/
│   │   ├── router.go       # Gin route registration
│   │   ├── proxy.go        # Port proxying to sandbox processes
│   │   ├── controller/     # Request handlers
│   │   └── model/          # API request/response models
│   ├── runtime/            # Execution engine
│   │   ├── ctrl.go         # Main controller
│   │   ├── jupyter.go      # Jupyter kernel execution
│   │   ├── command.go      # Shell command execution
│   │   ├── bash_session.go # Pipe-based bash sessions
│   │   ├── pty_session.go  # PTY sessions
│   │   ├── isolated_*.go   # Isolated sessions (bwrap, idle GC, background runs)
│   │   ├── initmode_*.go   # Init mode (PID 1 duties: reap, forward signals)
│   │   └── hardening_*.go  # Pre-exec hardening floor (OSEP-0018)
│   ├── jupyter/            # Jupyter HTTP/WebSocket client
│   ├── isolation/          # bwrap isolator, capability probe, upper-dir GC
│   ├── lifecycle/          # preStart, periodic, and triggered hooks; their status and config
│   ├── sessionresource/    # Session namespace pin management
│   ├── vfs/                # Virtual FS interface for file handlers
│   ├── ebpf/               # eBPF observation layer (execd-ebpf variant)
│   ├── telemetry/          # OTLP metrics
│   ├── clone3compat/       # Linux clone3 seccomp workaround
│   └── util/               # path/glob helpers
└── tests/                  # Integration test scripts
```

### Key Patterns

- **Controller pattern** (`pkg/web/controller`): thin Gin handlers that parse requests, validate, delegate to runtime, and stream responses via SSE.
- **Runtime controller** (`pkg/runtime`): dispatches to Jupyter, Command, or SQL executors; manages session lifecycle.
- **Hook-based streaming**: execution results flow through hooks, decoupling runtime events from SSE serialization.

## Testing

### Unit Tests

```bash
go test ./pkg/...
go test -v -cover ./pkg/...
```

### Process QoS tests (Linux)

The core QoS tests compile the native launcher and a small Linux process probe with `cc`. They exercise the real scheduling, resource-limit and procfs operations, including unsupported operations injected with seccomp, ENTRYPOINT tiers, and command/session routing:

```bash
go test -count=1 ./pkg/isolation -run 'TestLoadConfigQoS'
go test -count=1 ./pkg/runtime -run 'TestQoS|TestHardening'
```

Run the runtime tests both unprivileged and as root in a disposable Linux environment: root exercises launcher-side UID/GID changes, while unprivileged execution verifies that no extra capabilities are required. The isolated-session routing fixture does not replace real bwrap integration tests. QoS tests assert initial settings, not OOM victim selection or latency guarantees; performance claims require separate controlled contention/quota measurements. Build and distribute execd and `opensandbox-launcher` together because their binary policy version must match.

### Integration Tests

Require a running Jupyter server:

```bash
export JUPYTER_URL=http://localhost:8888
export JUPYTER_TOKEN=your-token
go test -v ./pkg/jupyter/...
```

## Common Tasks

### Adding a New API Endpoint

1. Define request/response model in `pkg/web/model/`.

2. Add controller method in `pkg/web/controller/`:

```go
func (c *MyController) NewFeature() {
    var req model.NewFeatureRequest
    if err := c.Ctx.ShouldBindJSON(&req); err != nil {
        c.Ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
        return
    }
    // ...
}
```

3. Register route in `pkg/web/router.go`:

```go
myGroup := r.Group("/my-feature")
{
    myGroup.POST("", withMyController(func(c *controller.MyController) { c.NewFeature() }))
}
```

### Adding a Configuration Flag

1. Declare variable in `pkg/flag/flags.go`.
2. In `pkg/flag/parser.go`, read env var first, then register `flag.*Var` with current value as default — flag overrides env.
3. Update `README.md` CLI Flags and Environment Variables tables.

### Debugging SSE Streams

```bash
curl -N -H "Content-Type: application/json" \
  -d '{"language":"python","code":"print(\"test\")"}' \
  http://localhost:44772/code
```

`-N` disables buffering for real-time events.

## Useful Commands

```bash
make fmt      # gofmt
make golint   # lint
make test     # all tests
make build    # execd + Linux session gate → bin/
make build-session-gate
sudo make install-session-gate  # Linux isolated-session runtime prerequisite
```

`make multi-build` produces execd binaries for compile checks only. Use the multi-architecture Docker build for a complete Linux runtime containing the matching statically linked session gate.
