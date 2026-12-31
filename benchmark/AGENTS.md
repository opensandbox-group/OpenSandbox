# Benchmark AGENTS

You are maintaining `opensandbox-bench`, the measurement harness behind the OpenSandbox performance baselines. Its numbers are trusted because they come from real clusters, so correctness here is established by running the tool, not by unit tests.

## Scope

- `tools/`: Go module with the local `opensandbox-bench` CLI and the in-cluster `worker` subcommands
- `tools/profiles/`: embedded reference `BenchmarkProfile`s
- `reports/`: archived, commit-stamped run bundles that later runs are compared against
- `README.md`: the user-facing CLI contract (JSON output, exit codes, `env up` step names) and the reference environment

## No unit tests or mocks

Do not add `*_test.go` files under `benchmark/`, and do not add fake Kubernetes clientsets, in-memory servers, stubbed exec, or mock Helm/registry layers to exercise the code. A passing fake only proves the fake.

- Verify offline commands by running them against the archived bundles in `reports/`; repeated runs on the same input must produce byte-identical output.
- Verify cluster commands by running them on a real cluster and reading the resulting `--json` output or `report.json`. When no cluster is available, say so in the handoff and list the exact commands that still need a real run; do not substitute a mock for the missing run.
- When a change is hard to verify by running it, make it observable (`--json`, `env plan`, `env up --dry-run`, a narrower step) rather than mockable.

## Commands

Build and static checks (CI compiles the module and the static Linux worker):

```bash
cd benchmark/tools
go build ./...
go vet ./...
make build
```

Offline behavior, checked against archived bundles:

```bash
./bin/opensandbox-bench profile validate
./bin/opensandbox-bench suites --json
./bin/opensandbox-bench compare ../reports/<base>/report.json ../reports/<cand>/report.json
./bin/opensandbox-bench plot ../reports/<run>/report.json --output /tmp/report.html
./bin/opensandbox-bench env plan
```

Real-cluster behavior: run from the repository root (`stack.chartPath` resolves relative to the working directory) and use the narrowest invocation that covers the change.

```bash
./benchmark/tools/bin/opensandbox-bench preflight --kubeconfig ~/.kube/config --json
./benchmark/tools/bin/opensandbox-bench env plan --kubeconfig ~/.kube/config
./benchmark/tools/bin/opensandbox-bench env status --kubeconfig ~/.kube/config --json
./benchmark/tools/bin/opensandbox-bench env up --kubeconfig ~/.kube/config --only <step> --json
./benchmark/tools/bin/opensandbox-bench trace probe --kubeconfig ~/.kube/config --output /tmp/probe-traces --json
./benchmark/tools/bin/opensandbox-bench trace pull --kubeconfig ~/.kube/config --output /tmp/jaeger-traces --limit 20 --json
./benchmark/tools/bin/opensandbox-bench run --kubeconfig ~/.kube/config --suite <name> --output <dir> --json
./benchmark/tools/bin/opensandbox-bench env down --kubeconfig ~/.kube/config
```

## Conventions

- Keep `run` and `worker run` thin compositions over the named `env up` steps and `worker` subcommands; expose a new capability as its own step before folding it into a composite.
- Reports are compared across releases. Treat profile defaults, pinned image tags, and the `report.json` schema as compatibility surfaces: change them deliberately, record effective configuration in the report, and note the change in `README.md`.
- Update `README.md` first for any new flag, subcommand, step name, exit code, or JSON field.
