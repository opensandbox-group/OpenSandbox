# Development Guide (Quick)

## Prerequisites

- Go 1.26+

## Build & Run

```bash
make build          # binary at bin/e2b-shim with ldflags version info
./bin/e2b-shim --help
./bin/e2b-shim adapter --config ./e2b-shim.json
./build.sh          # same local build without make
```

## Tests & Lint

```bash
make test           # go vet && go test ./...
make race           # go test -race ./...
go vet ./...
make golint         # golangci-lint (install-golint target included)
```

## Run the Python SDK against envd

From this directory, run the following command with Bash, Git, Go, `sha256sum` and a local Linux Docker engine. Use an amd64 engine for native execution. An arm64 engine needs amd64 emulation for envd.

```bash
./tests/real-envd/run.sh
```

The script fetches [the pinned runtime source](https://github.com/e2b-dev/runtime/tree/f32ee8a2a50052f32e3632ceb451111a98dd5104/packages/envd) and builds envd 0.8.0 for Linux/amd64 with Go 1.26.11. To reuse that build, pass its path as the only argument. The script checks [the SHA-256 digest](tests/real-envd/envd.sha256) before building the image. The test checks it again before starting envd. A different build of the same version will fail this check.

The build needs network access. The [Dockerfile](tests/real-envd/Dockerfile) pins the Python 3.12.16 image by digest. pip checks the [pinned wheel hashes](tests/real-envd/requirements.txt) for the SDK and its dependencies on Linux amd64 and arm64. The test prints the Python and SDK versions and the SHA-256 digest of the requirements file.

The test runs in a disposable container with only loopback networking, no host mounts and no published ports. Keep envd inside this container because it accepts unauthenticated requests before initialization.

The unmodified Python SDK (`e2b==2.62.1`) uses HTTP/1.1 with `retries=0` and `E2B_CONNECTION_RETRIES=0`. Two separate loopback servers check these settings. One returns a retryable `503` and must receive exactly one create request. The other fails TLS negotiation and must see exactly one handshake attempt. Neither probe reaches the adapter.

One sandbox goes through the adapter, native client, initializer and router. The test checks command output, default user, exit codes, text and binary files in the user's home directory, missing files, kill and route revocation. It measures how long the SDK waits for a one-second command timeout. It does not establish when the command stops.

The native lifecycle API runs in memory. The test verifies the simulated deletion and checks that the router denies access while envd is still alive. Fast Sandbox allocation and physical cleanup require separate Gate 1a tests. The shim CLI remains unchanged.

Regular Go tests skip this loop. Once the manual workflow is on the default branch, select **E2B Shim Real envd** in GitHub Actions and run it on a reviewed ref that contains the workflow and test.

## Dependencies

The scaffold uses only the standard library because it serves a single liveness route. When the E2B routes land, prefer maintained community packages over hand-rolled equivalents, and justify each new dependency in its PR:

- Routing: `net/http.ServeMux` while it is enough; otherwise a maintained router such as `chi`, or `gin`, which `execd` already uses.
- Request validation for the pinned SDK models: `go-playground/validator` or an equivalent, not hand-written field checks.
- envd passthrough in `router`: `httputil.ReverseProxy`, as in `ingress`, so streaming responses keep working. envd has no WebSocket route, and the router does not forward upgrades.
- Error envelopes and middleware: existing packages where they fit, with tests against the error shapes of the pinned SDK.
