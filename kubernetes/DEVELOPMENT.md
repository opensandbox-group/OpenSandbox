# Development Guide - OpenSandbox Kubernetes Operator

This guide covers environment setup, project structure, architecture, coding standards, testing, and deployment workflows for the OpenSandbox Kubernetes operator.

## Development Workflow

Follow this workflow for every feature or significant change:

1. **Write a design proposal** — For any new feature or significant change, create a proposal document following the [template](./docs/proposals/YYYYMMDD-template.md) in `docs/proposals/`. Name it `YYYYMMDD-title.md` where `YYYYMMDD` is the date the proposal was first drafted. The proposal should cover motivation, API changes, annotation/label contract changes, implementation details, risks, and test plan. Submit the proposal as a PR for review before proceeding with implementation.

2. **Define API and interfaces** — Determine CRD spec changes, annotation contract changes, and Go interface definitions first. Review with the team before proceeding. Run `make manifests generate` after changing `apis/` types.

3. **Write E2E test cases** — Write end-to-end test cases in black-box style before implementing the feature. E2E tests exercise the full controller stack against a real cluster and validate user-visible behavior, not internals. Add test data YAML to `test/e2e/testdata/` and test cases to `test/e2e/e2e_test.go` (or `test/e2e_task/` for task-executor features).

4. **Implement with TDD** — Write unit tests first, then implement the logic to make them pass. Unit tests use envtest and Ginkgo/Gomega. Run `make test` frequently during development.

5. **Run UT and E2E to verify** — Run the full unit test suite (`make test`) and the E2E suite (`make test-e2e`) to confirm the feature works end-to-end. Both must pass before submitting.

6. **Troubleshoot E2E failures** — If E2E tests fail, refer to [docs/E2E-TROUBLESHOOTING.md](./docs/E2E-TROUBLESHOOTING.md) for diagnosis and resolution steps.

Repeat steps 2–6 until the feature is complete and all tests pass.

## Prerequisites

- **Go 1.26+** — match the version in `go.mod`
- **Docker** — for building images and running e2e tests
- **Kind** — for e2e test clusters (`go install sigs.k8s.io/kind@v0.20.0`)
- **kubectl** — for manual cluster interaction
- **Helm 3+** — for chart-based deployment
- Access to a Kubernetes cluster (Kind, minikube, or remote)

## Quick Start

```bash
cd kubernetes

# Install tools and download envtest binaries
make setup-envtest

# Verify build
make build

# Run unit tests
make test

# Run locally against the current kubeconfig
make run
```

## Project Structure

```
kubernetes/
├── apis/sandbox/v1alpha1/         # CRD type definitions (source of truth for API shapes)
│   ├── batchsandbox_types.go
│   ├── pool_types.go
│   └── sandboxsnapshot_types.go
├── cmd/
│   ├── controller/main.go         # Controller manager entry point
│   ├── task-executor/main.go      # Task-executor entry point
│   ├── image-committer/           # Snapshot commit Job binary
│   ├── qemu-checkpoint-helper/    # QEMU VM-state export and resume helper
│   └── vmstate-loader/            # QEMU VM-state restore helper
├── internal/
│   ├── controller/                # Core reconcilers and allocator
│   │   ├── batchsandbox_controller.go   # BatchSandbox reconciler
│   │   ├── batchsandbox_pause_resume.go # Pause and resume handling
│   │   ├── pool_controller.go          # Pool reconciler
│   │   ├── sandboxsnapshot_controller.go # SandboxSnapshot reconciler
│   │   ├── allocator.go               # In-memory allocation store + annotation syncer
│   │   ├── allocator_mock_test.go     # gomock-generated mocks
│   │   ├── apis.go                    # Annotation/label constants, parse helpers
│   │   ├── pool_update.go            # Rolling update strategy
│   │   ├── algorithm/                 # Pod allocation algorithm
│   │   ├── eviction/                  # Pod eviction interface + factory + default
│   │   ├── poolassign/                # Automatic pool assignment
│   │   ├── recycle/                   # Recycling of pods returned to a pool
│   │   └── strategy/                  # Strategy interfaces + factories + defaults
│   │       ├── pool_strategy.go
│   │       └── task_scheduling_strategy.go
│   ├── scheduler/                 # In-process task scheduler
│   │   ├── interface.go           # TaskScheduler interface
│   │   ├── types.go               # Task, TaskState types
│   │   └── default_scheduler.go
│   ├── snapshot/                  # Snapshot contracts, image building, QEMU VM state
│   ├── task-executor/             # Task execution runtime (runs inside sandbox pods)
│   │   ├── config/                # CLI flags, env vars, klog setup
│   │   ├── manager/               # TaskManager interface + in-memory implementation
│   │   ├── runtime/               # Executor interface + process/container impls
│   │   ├── server/                # HTTP handler + router
│   │   ├── storage/               # File-based task persistence
│   │   ├── types/                 # Internal task and status types
│   │   └── utils/
│   ├── telemetry/                 # OpenTelemetry setup
│   └── utils/
│       ├── expectations/          # Scale expectation tracking
│       ├── fieldindex/            # Cache field index registration
│       ├── controller/            # Controller key helpers
│       ├── logging/               # Zap + lumberjack file rotation
│       └── requeueduration/       # Per-key requeue duration store
├── pkg/
│   ├── client/                    # Generated clientset, informer, lister
│   ├── imagecommitter/            # Shared image-committer code
│   ├── task-executor/             # Public task types (Task, Process) consumed by scheduler
│   └── utils/                     # Shared utilities (AnnotationEndpoints, etc.)
├── config/                        # Kustomize overlays
│   ├── crd/bases/                 # Generated CRD YAML
│   ├── default/                   # Default deployment overlay
│   ├── manager/                   # Controller manager deployment
│   ├── network-policy/            # NetworkPolicy for the metrics endpoint
│   ├── prometheus/                # ServiceMonitor
│   ├── rbac/                      # ClusterRole bindings
│   └── samples/                   # Example resources
├── ../manifests/charts/           # Helm charts (base, controller, server,
│                                  #  ingress-gateway, node-agent, fast-sandbox,
│                                  #  opensandbox umbrella)
├── test/
│   ├── e2e/                       # Core e2e tests (Kind-based)
│   ├── e2e_task/                  # Task-executor e2e tests
│   ├── e2e_runtime/               # RuntimeClass e2e (gVisor)
│   ├── e2e_qemu/                  # QEMU VM-state pause/resume e2e
│   └── utils/                     # Shared e2e helpers
└── docs/                          # Design documents
    ├── proposals/                 # Design proposals for new features and significant changes
    │   ├── YYYYMMDD-template.md   # Proposal template
    │   └── ...                    # Named as YYYYMMDD-title.md
    └── ...
```

## Architecture

### Controller Manager

Three controllers run inside the controller manager (`cmd/controller/main.go`):

1. **BatchSandboxReconciler** — owns Pod and SandboxSnapshot objects
   - Scales pods in non-pooled mode
   - Parses pool allocation from annotations
   - Drives in-process task scheduling
   - Updates status (replicas, allocated, ready, task counts)
   - Handles expiry and finalizer cleanup
   - Handles pause and resume, creating a SandboxSnapshot on pause

2. **PoolReconciler** — owns Pod objects, watches BatchSandbox objects
   - Schedules sandbox allocation (compute, then apply allocations and releases)
   - Manages pool scaling (buffer min/max, pool min/max)
   - Handles rolling updates when pool template changes
   - Handles pod eviction
   - Updates pool status (total, allocated, available, updated)

3. **SandboxSnapshotReconciler** — owns Job objects
   - Runs a commit Job that saves the sandbox's containers as images
   - Records the resulting images and phase in the snapshot status
   - Runs an unpause Job to recover the source sandbox if the commit fails

### Allocation Flow

```
PoolReconciler.Reconcile
  └─ reconcilePool
       ├─ computeSchedule
       │    └─ Allocator.Schedule (decide which pods to allocate and release)
       └─ applySchedule
            ├─ doAllocate
            │    └─ Allocator.SyncSandboxAllocation (update in-memory store, then write alloc-status, concurrent)
            └─ doRelease
                 ├─ doRecycle (recycle pods being returned to the pool)
                 └─ Allocator.SyncSandboxReleased (write alloc-released, then update in-memory store, concurrent)
```

Allocation state is stored in memory (`inMemoryAllocationStore`) and persisted to BatchSandbox annotations:
- `sandbox.opensandbox.io/alloc-status`: current pool allocation. Legacy `{"pods":["pod-1","pod-2"]}` remains accepted and readable. Current controller writes include additive `poolRef` and `generation` fields, for example `{"pods":["pod-1","pod-2"],"poolRef":"pool-a","generation":42}`. `generation` records the BatchSandbox generation associated with the write; it is not an evidence-freshness predicate.
- `sandbox.opensandbox.io/alloc-release`: pods the BatchSandboxReconciler asks to return to the pool, for example `{"pods":["pod-3"]}`.
- `sandbox.opensandbox.io/alloc-released`: pods the PoolReconciler has finished returning, in the same shape.

When the allocator is first used after startup, `inMemoryAllocationStore.Recover` rebuilds the in-memory state from the `alloc-status` and `alloc-released` annotations of every BatchSandbox that has a `poolRef`.

### Task Execution

The BatchSandboxReconciler drives task scheduling through the in-process `TaskScheduler`:

```
BatchSandboxReconciler.Reconcile
  └─ reconcileTasks
       └─ TaskScheduler.Schedule
            └─ assigns tasks to pods via task-executor HTTP API
```

The `task-executor` binary runs as a sidecar inside sandbox pods. It exposes an HTTP API on port 5758 for task lifecycle management (create, list, stop). It has two executors, but only the process executor works today:
- **Process executor**: runs commands in the task-executor container, or in the main container through `nsenter` when sidecar mode is on. A task's `execMode` (`Local` or `Remote`) overrides this.
- **Container executor**: a placeholder that returns a "not implemented" error

The `compositeExecutor` dispatches to the appropriate runtime based on the task type (tasks with a `Process` field use the process executor; all others go to the container executor and fail).

### Strategy Pattern

Extensible strategy interfaces with factory functions:

| Interface | Factory | Default | Location |
|-----------|---------|---------|----------|
| `PoolStrategy` | `NewPoolStrategy()` | `defaultPoolStrategy` | `strategy/` |
| `taskSchedulingStrategy` | `NewTaskSchedulingStrategy()` | `defaultTaskSchedulingStrategy` | `strategy/` |
| `evictionHandler` | `NewEvictionHandler()` | `defaultEvictionHandler` | `eviction/` |
| `poolUpdateStrategy` | `newPoolUpdateStrategy()` | `recreateUpdateStrategy` | `pool_update.go` |
| `Allocator` | `NewDefaultAllocator()` | `defaultAllocator` | `allocator.go` |

To add a custom strategy implementation:
1. Implement the interface
2. Add a case to the factory function (typically dispatching based on a label or annotation)

### Cache Field Indexes

The shared field indexes are registered at startup in `internal/utils/fieldindex/register.go`. The BatchSandbox reconciler also registers its pooled Pod event index in `SetupWithManager`.

| Index Name | Resource | Purpose |
|------------|----------|---------|
| `ownerRefUID` | Pod | List pods by owner UID (used by both reconcilers) |
| `poolRef` | BatchSandbox | List BatchSandboxes by pool name (used by PoolReconciler) |
| `allocatedPoolPod` | BatchSandbox | Find allocation candidates by pool and Pod name for a Pod event |

## Coding Standards

### Go Style

- Run `make fmt` before committing (runs `go fmt ./...`)
- Run `make vet` (runs `go vet ./...`)
- Run `make lint` (runs `golangci-lint`)

### Import Organization

Three groups separated by blank lines:

```go
import (
    // Standard library
    "context"
    "fmt"

    // Third-party
    corev1 "k8s.io/api/core/v1"
    "sigs.k8s.io/controller-runtime/pkg/client"

    // Internal
    sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
    "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/utils"
)
```

### Error Handling

Always handle errors explicitly. Wrap with context using `fmt.Errorf("...: %w", err)`:

```go
// Good
result, err := someOperation()
if err != nil {
    return fmt.Errorf("failed to do something: %w", err)
}

// Bad — silent failure
result, _ := someOperation()
```

Aggregate errors with `errors.Join()` when collecting multiple non-fatal errors (see `pool_controller.go` and `batchsandbox_controller.go`).

### Logging

Use structured logging via `logf.FromContext(ctx)` from controller-runtime:

```go
log := logf.FromContext(ctx)
log.Info("Schedule result", "pool", pool.Name, "allocated", len(allocStatus.PodAllocation))
log.Error(err, "Failed to get pool allocation")
log.V(1).Info("debug-level message", "key", value)
```

The task-executor uses `klog/v2` with structured logging:

```go
klog.InfoS("task created", "name", task.Name)
klog.ErrorS(err, "failed to inspect task", "name", name)
```

### Reconciler Idempotency

A controller never runs two reconciles of the same object at once, but different controllers can write to the same object concurrently (PoolReconciler and BatchSandboxReconciler both update BatchSandbox), and any reconcile can be retried. Reconcilers must be idempotent:
- Always re-fetch the latest state before mutating
- Use `retry.RetryOnConflict` for status updates (see `pool_controller.go`)
- Use expectation tracking (`expectations.NewScaleExpectations()`) to avoid duplicate creates

### Interface + Factory + Default Pattern

Follow the existing pattern for extensible subsystems:

```go
// 1. Define interface
type evictionHandler interface {
    NeedsEviction(pod *corev1.Pod) bool
    Evict(ctx context.Context, pod *corev1.Pod) error
}

// 2. Factory function dispatches based on object labels
func NewEvictionHandler(_ context.Context, c client.Client, pool *sandboxv1alpha1.Pool) evictionHandler {
    switch pool.Labels[labelEvictionHandler] {
    default:
        return newDefaultEvictionHandler(c)
    }
}

// 3. Default implementation (unexported struct and constructor)
type defaultEvictionHandler struct { client client.Client }
func newDefaultEvictionHandler(c client.Client) evictionHandler { ... }
```

### Generated Code

Do not manually edit generated code. Regenerate with:

```bash
make manifests   # CRD YAML, RBAC, webhook configs
make generate    # DeepCopy methods
```

Generated paths:
- `config/crd/bases/` — CRD YAML from `apis/` type annotations
- `pkg/client/` — clientset, informer, lister (regenerate with `./hack/update-codegen.sh`)
- `internal/controller/allocator_mock_test.go` — gomock mocks (regenerate with `mockgen`)

## Testing

### Unit Tests (envtest + Ginkgo/Gomega)

Unit tests use `envtest` (local API server + etcd) with Ginkgo BDD framework. Test files live alongside source code.

```bash
# Full unit test suite
make test

# Focused test (standard testing functions)
go test ./internal/controller/ -run TestSchedule -v
go test ./internal/controller/eviction/ -run TestDefaultEvictionHandler -v
go test ./internal/scheduler/ -run Test_defaultTaskScheduler -v

# Focused test (Ginkgo suite — entrypoint is TestControllers, use -ginkgo.focus)
go test ./internal/controller/ -run TestControllers -v -ginkgo.focus='Pool allocate'

# With coverage
go test -coverprofile=cover.out ./internal/controller/
go tool cover -html=cover.out -o cover.html
```

Test setup is in `internal/controller/suite_test.go`:
- Starts envtest environment with CRDs from `config/crd/bases/`
- Creates a controller-runtime Manager
- Registers both BatchSandboxReconciler and PoolReconciler
- Starts the manager in a goroutine

### E2E Tests (Kind-based)

E2E tests require Docker and Kind. They deploy the controller to a Kind cluster and test real reconciliation:

```bash
# Full e2e suite (core + task-executor + gVisor)
make test-e2e

# Core e2e only (test/e2e/)
make test-e2e-main

# Task-executor e2e only
go test ./test/e2e_task/ -v -ginkgo.v -timeout 30m

# With custom ginkgo filter
make test-e2e GINKGO_ARGS="-ginkgo.focus='Pool'"
```

E2E test data is in `test/e2e/testdata/`. Tests use Go templates for parameterized resource creation.

### Writing Tests

For controller tests, use the envtest-based approach:

```go
It("should allocate pods from pool", func() {
    // Create pool and sandbox
    pool := &sandboxv1alpha1.Pool{...}
    Expect(k8sClient.Create(ctx, pool)).Should(Succeed())
    
    sbx := &sandboxv1alpha1.BatchSandbox{...}
    Expect(k8sClient.Create(ctx, sbx)).Should(Succeed())
    
    // Assert eventual state
    Eventually(func() int32 {
        _ = k8sClient.Get(ctx, client.ObjectKeyFromObject(pool), pool)
        return pool.Status.Allocated
    }).Should(Equal(int32(1)))
})
```

For allocator tests, use gomock mocks:

```go
ctrl := gomock.NewController(t)
mockStore := NewMockallocationStore(ctrl)
mockStore.EXPECT().GetAllocation(gomock.Any(), gomock.Any()).Return(&poolAllocation{...}, nil)
```

## Common Development Tasks

### Adding a New CRD Field

1. Edit the type in `apis/sandbox/v1alpha1/` (add `+kubebuilder` annotations)
2. Regenerate manifests and DeepCopy:
   ```bash
   make manifests generate
   ```
3. Implement controller logic to handle the new field
4. Add unit tests
5. Sync CRDs into the base Helm chart (`make -C ../manifests helm-gen-crds` updates `../manifests/charts/base/files/crds.yaml`; `make manifests` runs it automatically)

### Adding a New Strategy Implementation

1. Implement the existing interface (e.g., `PoolStrategy`, `evictionHandler`)
2. Add a case to the factory function based on a label key
3. Add unit tests for the new implementation
4. Update the factory test

### Adding a New E2E Test

1. Add test data YAML to `test/e2e/testdata/`
2. Add test case in `test/e2e/e2e_test.go`
3. Run with `make test-e2e-main`

### Changing Annotation Contracts

The controller communicates allocation state through annotations on BatchSandbox objects. These are stability-sensitive:

| Annotation Key | JSON Shape | Writer | Reader |
|---|---|---|---|
| `sandbox.opensandbox.io/alloc-status` | Legacy: `{"pods":["pod-1"]}`; current writer: `{"pods":["pod-1"],"poolRef":"pool-a","generation":42}` | `allocator.go`, `pool_controller.go` | `allocator.go`, `pool_controller.go`, `batchsandbox_controller.go`, `batchsandbox_pause_resume.go`, `sandboxsnapshot_lifecycle.go`, server `workload_mapper.py` |
| `sandbox.opensandbox.io/alloc-release` | `{"pods":["pod-3"]}` | `batchsandbox_controller.go`; cleared by `batchsandbox_pause_resume.go` | `allocator.go`, `pool_controller.go`, `batchsandbox_controller.go`, server `workload_mapper.py` |
| `sandbox.opensandbox.io/alloc-released` | `{"pods":["pod-3"]}` | `allocator.go` | `allocator.go`, `pool_controller.go`, server `workload_mapper.py` |

The `poolRef` and `generation` fields in `alloc-status` are additive. Continue to accept and read the legacy pods-only shape. `generation` traces the BatchSandbox generation for the annotation write; do not use it as an evidence-freshness predicate. When changing annotation shapes, update all readers and writers, and add migration logic if the change is not backward-compatible.

## Build and Deploy

### Building Binaries

```bash
make build                    # Controller manager binary at bin/manager
make task-executor-build     # Task-executor binary at bin/task-executor
```

### Building Docker Images

```bash
# Controller image
make docker-build-controller CONTROLLER_IMG=opensandbox/controller:dev

# Task-executor image
make docker-build-task-executor TASK_EXECUTOR_IMG=opensandbox/task-executor:dev

# Or use the build script (recommended, supports multi-arch)
COMPONENT=controller TAG=v0.1.0 PUSH=false ./build.sh
COMPONENT=task-executor TAG=v0.1.0 PUSH=false ./build.sh
```

### Deploying with Kustomize

```bash
make install     # Install CRDs
make deploy      # Deploy controller to current cluster
make undeploy    # Remove controller
```

### Deploying with Helm

```bash
make -C ../manifests helm-install
# Or with custom values (the base chart provides the CRDs)
helm upgrade --install base ../manifests/charts/base
helm install opensandbox-controller ../manifests/charts/controller \
  --set controller.image.repository=myregistry/controller \
  --set controller.image.tag=v0.1.0 \
  --namespace opensandbox-system --create-namespace
```

See `../manifests/HELM-DEPLOYMENT.md` for full Helm documentation.

### Controller Configuration

Key flags (see `cmd/controller/main.go`):

| Flag | Default | Description |
|------|---------|-------------|
| `--metrics-bind-address` | `0` | Metrics endpoint address |
| `--health-probe-bind-address` | `:8081` | Health probe address |
| `--leader-elect` | `false` | Enable leader election |
| `--leader-elect-lease-duration` | `15s` | How long standby replicas wait before taking over the lease |
| `--leader-elect-renew-deadline` | `10s` | How long the leader retries renewing before giving up leadership; must be less than the lease duration |
| `--leader-elect-retry-period` | `2s` | Interval between lease acquire and renew attempts; the renew deadline must be more than 1.2 times this value |
| `--kube-client-qps` | `100` | K8s client QPS |
| `--kube-client-burst` | `200` | K8s client burst |
| `--namespaces` | — | Comma-separated namespaces scoping the informer cache; empty watches the whole cluster |
| `--concurrency` | — | Per-controller concurrency, e.g. `batchsandbox=32;pool=128` |
| `--enable-file-log` | `false` | Enable file log rotation |

### Task-Executor Configuration

Key flags (see `internal/task-executor/config/config.go`):

| Flag / Env | Default | Description |
|------------|---------|-------------|
| `--data-dir` / `DATA_DIR` | `/var/lib/sandbox/tasks` | Task data directory |
| `--listen-addr` / `LISTEN_ADDR` | `0.0.0.0:5758` | HTTP listen address |
| `--enable-sidecar-mode` / `ENABLE_SIDECAR_MODE` | `false` | Sidecar runner mode |
| `--main-container-name` / `MAIN_CONTAINER_NAME` | `main` | Main container name (sidecar mode) |

## Debugging

### Local Controller Debugging

Run against the current kubeconfig:

```bash
make run
```

Or with custom flags:

```bash
go run ./cmd/controller/main.go \
  --leader-elect=false \
  --concurrency='batchsandbox=1;pool=1' \
  --zap-log-level=debug
```

### Task-Executor Debugging

Port-forward to the task-executor in a sandbox pod:

```bash
kubectl port-forward <sandbox-pod> 5758:5758

# List tasks
curl http://localhost:5758/getTasks

# Create task
curl -X POST http://localhost:5758/tasks -d '{"name":"test","process":{"command":["echo","hello"]}}'
```

To step through the task-executor with Delve, run it in a local container (requires Docker):

```bash
./hack/debug-task.sh
```

The script builds `Dockerfile.debug`, runs the task-executor under Delve, and rebuilds it when a `.go` file changes. Connect a debugger to `localhost:2345` and continue; the API on port 5758 does not respond until you do. Neither port requires authentication, so the script publishes both on `127.0.0.1` only.

### Common Issues

**Controller not receiving BatchSandbox events for pool scheduling**: Check that `spec.poolRef` is set. The PoolReconciler's watch predicate filters BatchSandboxes where `poolRef` is empty.

**Controller exits during allocation recovery**: `inMemoryAllocationStore.Recover` reads the annotations of every BatchSandbox that has a `poolRef`, and the controller exits if one is malformed. Check the format of the `sandbox.opensandbox.io/alloc-status` and `sandbox.opensandbox.io/alloc-released` annotations.

**Scale expectations blocking creates**: If the controller never observes a pod it created or deleted, scaling of that object waits until the expectation times out (`--expectation-timeout`, default 5m). Expectations are kept in memory, so a controller restart clears them.

## Telemetry

The controller emits OpenTelemetry metrics for the pool allocation path and capacity gauges, with OTLP export configured through standard `OTEL_*` environment variables (e.g. `OTEL_EXPORTER_OTLP_ENDPOINT`). See [docs/telemetry.md](./docs/telemetry.md) for the signal specification and configuration guide.

## Contributing

1. Fork the repository
2. Create a feature branch from `main`
3. Implement changes following coding standards
4. Run `make manifests generate fmt vet lint test`
5. Add tests for new functionality
6. Submit PR with clear description

### Code Review Focus Areas

- CRD type changes: ensure manifests are regenerated
- Annotation contract changes: ensure all readers/writers are updated
- Reconciler changes: verify idempotency and conflict handling
- Allocator changes: verify recovery (restart) path
- Breaking changes to CRD spec or annotation shapes
