// Copyright 2026 The OpenSandbox Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package provisioner

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/collector"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/report"
)

// RunnerServiceAccountName is the ServiceAccount provisioned in benchNamespace for the Runner Pod.
const RunnerServiceAccountName = "opensandbox-bench-runner"

// Options configures provisioner calls.
type Options struct {
	Kubeconfig   string
	KubeContext  string
	PrepareNodes bool
	// Only runs just the named `env up` steps, in definition order. Mutually exclusive with Skip.
	Only []string
	// Skip removes the named `env up` steps from the default selection.
	Skip []string
	// ValuesFiles lists Helm values YAML files merged on top of stack.helmValues; later files win.
	ValuesFiles []string
	// ShowSecrets disables the credential redaction Plan applies to the resolved Helm values.
	ShowSecrets bool
	// SkipAudit skips the post-teardown leak audit in Down.
	SkipAudit bool
	// LeakAuditBaseline is the pre-run counter snapshot `env audit` diffs against while the
	// stack is running (captured by `worker leak-audit baseline`). Without one, `env audit`
	// captures it immediately before measuring and reports the delta-based gates as not_evaluated.
	LeakAuditBaseline *collector.LeakAuditBaseline
	// LeakAuditGrace bounds how long `env audit` waits for CR finalizers before judging
	// (defaults to collector.DefaultLeakAuditGracePeriod).
	LeakAuditGrace time.Duration
	Client         kubernetes.Interface
	RestConfig     *rest.Config
	Logger         *slog.Logger
}

// StepResult is the outcome of one named provisioning step.
type StepResult struct {
	Name       string   `json:"name"`
	Status     string   `json:"status"` // passed | failed | skipped
	DurationMS int64    `json:"duration_ms"`
	Error      string   `json:"error,omitempty"`
	Warnings   []string `json:"warnings,omitempty"` // non-fatal problems a best-effort step reported
}

// StepPlan describes one `env up` step without touching the cluster.
type StepPlan struct {
	Name string `json:"name"`
	// Enabled reports whether the step runs by default for this profile and flags.
	Enabled bool `json:"enabled"`
	// Selected reports whether the step runs in this invocation after applying Only/Skip.
	Selected bool `json:"selected"`
}

// UpPlan is the dry-run view of `env up`.
type UpPlan struct {
	Profile     string            `json:"profile"`
	Runtime     string            `json:"runtime"`
	Namespaces  map[string]string `json:"namespaces"`
	ChartPath   string            `json:"chart_path"`
	ChartExists bool              `json:"chart_path_exists"`
	// HelmValues is the fully resolved values; credential-like keys are redacted unless
	// Options.ShowSecrets is set.
	HelmValues map[string]any `json:"helm_values"`
	Steps      []StepPlan     `json:"steps"`
}

// UpResult reports which `env up` steps ran.
type UpResult struct {
	Steps  []StepResult `json:"steps"`
	Passed bool         `json:"passed"`
}

// DownResult reports which `env down` steps ran and the post-teardown leak audit.
type DownResult struct {
	Steps        []StepResult      `json:"steps"`
	AuditSkipped bool              `json:"audit_skipped"`
	LeakAudit    *report.LeakAudit `json:"leak_audit,omitempty"`
	// Warnings aggregates every best-effort step's Warnings in step order.
	Warnings []string `json:"warnings"`
}

// PreflightResult is the complete outcome of a cluster preflight check.
type PreflightResult struct {
	Passed      bool                           `json:"passed"`
	Environment *report.EnvironmentFingerprint `json:"environment"`
	Fatal       []string                       `json:"fatal,omitempty"`
	Warnings    []string                       `json:"warnings,omitempty"`
}

// Provisioner abstracts runtime-specific cluster preflight, full-stack bring-up,
// inspection, teardown, and leak auditing so Phase 2 runtimes (Native S3/DART,
// classic K8s, Docker) can plug in cleanly.
type Provisioner interface {
	Name() string
	Preflight(ctx context.Context, prof *profile.BenchmarkProfile, opts Options) (*PreflightResult, error)
	Plan(prof *profile.BenchmarkProfile, opts Options) (*UpPlan, error)
	Up(ctx context.Context, prof *profile.BenchmarkProfile, opts Options) (*UpResult, error)
	Status(ctx context.Context, prof *profile.BenchmarkProfile, opts Options) (*StackStatus, error)
	WaitReady(ctx context.Context, prof *profile.BenchmarkProfile, opts Options, timeout time.Duration) (*StackStatus, error)
	Audit(ctx context.Context, prof *profile.BenchmarkProfile, opts Options) (*report.LeakAudit, error)
	Down(ctx context.Context, prof *profile.BenchmarkProfile, opts Options) (*DownResult, error)
}

type Registry struct {
	mu           sync.RWMutex
	provisioners map[string]Provisioner
}

func NewRegistry() *Registry {
	return &Registry{provisioners: make(map[string]Provisioner)}
}

func (r *Registry) Register(p Provisioner) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p == nil || p.Name() == "" {
		return fmt.Errorf("provisioner must have a non-empty name")
	}
	if _, exists := r.provisioners[p.Name()]; exists {
		return fmt.Errorf("provisioner %q already registered", p.Name())
	}
	r.provisioners[p.Name()] = p
	return nil
}

func (r *Registry) MustRegister(p Provisioner) {
	if err := r.Register(p); err != nil {
		panic(err)
	}
}

func (r *Registry) Get(name string) (Provisioner, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.provisioners[name]
	if !ok {
		return nil, fmt.Errorf("unknown runtime provisioner %q (available: %v)", name, r.Names())
	}
	return p, nil
}

func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.provisioners))
	for name := range r.provisioners {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// DefaultRegistry registers the Phase 1 fast-sandbox OverlayBD provisioner.
func DefaultRegistry() *Registry {
	reg := NewRegistry()
	reg.MustRegister(NewOverlayBDProvisioner())
	return reg
}

// OverlayBDProvisioner implements Phase 1 full-stack provisioning, preflight,
// and teardown for the fast-sandbox OverlayBD (OCI) + ResourceAware stack.
type OverlayBDProvisioner struct {
	DynamicClient  dynamic.Interface
	CmdRunner      CommandRunner
	PodExecer      PodExecer
	LogReader      PodLogReader
	TemplateClient TemplateCatalogClient
	PollInterval   time.Duration
	ReadyTimeout   time.Duration
	HelmRelease    string
}

// NewOverlayBDProvisioner constructs a default OverlayBDProvisioner.
func NewOverlayBDProvisioner() *OverlayBDProvisioner {
	return &OverlayBDProvisioner{
		CmdRunner:    execCommandRunner{},
		PollInterval: defaultPollInterval,
		ReadyTimeout: defaultReadyTimeout,
		HelmRelease:  defaultHelmReleaseName,
	}
}

func (p *OverlayBDProvisioner) Name() string {
	return profile.RuntimeFastSandboxOverlayBD
}
