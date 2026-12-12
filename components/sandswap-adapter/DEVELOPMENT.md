# Development Guide - sandswap-adapter

## Prerequisites

- **Go 1.26+** — match `go.mod`
- **A Sandswap deployment** — for end-to-end runs; unit tests need nothing but Go

## Setup

```bash
cd components/sandswap-adapter
go mod download
make build        # -> bin/sandswap-adapter
make test         # go vet + go test
```

## Project Structure

```
sandswap-adapter/
├── main.go                 # Entry point: flags, clients, HTTP server, retention sweeper
├── pkg/
│   ├── config/             # Flags and their validation
│   ├── sandswap/           # Client for the gateway agent API (execute, exec status/kill, file)
│   ├── auth/               # Sandbox-id validation, execd token verification, sandbox env records
│   ├── commandlog/         # Per-command output buffers and status behind /command/* reads
│   ├── execd/              # The execd contract: models, SSE writer, command/file handlers
│   └── server/             # Route table and the auth middleware
```

## How commands run

Two strategies, chosen per request in `pkg/execd/command.go`:

- **Sync exec** (foreground commands with a timeout within `--sync-exec-cap-seconds`, and every untimed foreground command, which requests the whole cap because Sandswap has no unbounded sync exec): one `/agent/execute` call, separate stdout/stderr and the real exit code, output delivered when the command finishes. Sandswap truncates each stream at 1 MiB and cannot interrupt the process; the adapter reports both explicitly.
- **File-redirected background exec** (background commands, or timeouts above the cap): the command is wrapped so stdout, stderr and the exit status land under `/workspace/.opensandbox-data/commands/<id>/`, started as a Sandswap background exec, and polled through the file API at the fixed `--poll-interval-ms` interval (500 ms by default), with one check right after the start. Output streams as it lands, the exit code is real, and interrupts kill the exec. The parked files are removed once collected.

Every command records where its time went: Sandswap's `exec/sandlot/gateway_duration_ns` and lease hit, the adapter's round trip and total. It is logged per command and returned in the `X-Sandswap-Timing` header of the status and log endpoints.

Both Sandswap limits are configurable on the gateway; `--sync-exec-cap-seconds` and `--max-background-lease-seconds` on the adapter have to match it.

## End-to-end

Follow the [Sandswap guide](../../docs/guides/sandswap) and run `scripts/sandswap-env/verify.py`; it drives the Python SDK against the lifecycle server and this adapter.
