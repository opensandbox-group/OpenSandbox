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
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/collector"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/report"
)

// `env up` step names, in execution order.
const (
	StepNamespaces     = "namespaces"
	StepRunnerRBAC     = "runner-rbac"
	StepLoggingConfig  = "logging-config"
	StepSecureAccess   = "secure-access-secret"
	StepPrepareNodes   = "prepare-nodes"
	StepRegistry       = "registry"
	StepRegistryConfig = "registry-config"
	StepRedis          = "redis"
	StepOTel           = "otel"
	StepKernel         = "kernel"
	StepHelm           = "helm"
	StepControllerCIDR = "controller-cidr"
	StepOTelWiring     = "otel-wiring"
	StepWaitReady      = "wait-ready"
	StepPullSecrets    = "pull-secrets"
	StepOverlayBDCreds = "overlaybd-creds"
	StepTemplate       = "template"
	StepPool           = "pool"
)

// `env down` step names, in execution order.
const (
	StepServerTemplates = "server-templates"
	StepCRDs            = "crds"
	StepHelmUninstall   = "helm"
	StepResources       = "resources"
	StepNodeTaints      = "node-taints"
	StepAudit           = "audit"
)

// upEnv carries the resolved dependencies shared by the `env up` step closures.
type upEnv struct {
	rc          *resolvedClients
	prof        *profile.BenchmarkProfile
	opts        Options
	systemNS    string
	resourceNS  string
	benchNS     string
	pullSecrets []string
}

type upStepDef struct {
	name    string
	enabled func(prof *profile.BenchmarkProfile, opts Options) bool
	run     func(p *OverlayBDProvisioner, ctx context.Context, e *upEnv) error
}

func alwaysEnabled(*profile.BenchmarkProfile, Options) bool { return true }

// upSteps is the ordered, idempotent `env up` pipeline. Every entry is independently
// runnable through `env up --only <name>` so callers can provision or repair one stage at a time.
var upSteps = []upStepDef{
	{StepNamespaces, alwaysEnabled, func(p *OverlayBDProvisioner, ctx context.Context, e *upEnv) error {
		for _, ns := range uniqueStrings(e.systemNS, e.resourceNS, e.benchNS) {
			if err := ensureNamespace(ctx, e.rc.kube, ns); err != nil {
				return err
			}
		}
		return nil
	}},
	{StepRunnerRBAC, alwaysEnabled, func(p *OverlayBDProvisioner, ctx context.Context, e *upEnv) error {
		return p.ensureRunnerRBAC(ctx, e.rc.kube, e.benchNS)
	}},
	{StepLoggingConfig, alwaysEnabled, func(p *OverlayBDProvisioner, ctx context.Context, e *upEnv) error {
		return p.ensureFastSandboxLoggingConfig(ctx, e.rc.kube, e.systemNS, e.resourceNS)
	}},
	{StepSecureAccess, alwaysEnabled, func(p *OverlayBDProvisioner, ctx context.Context, e *upEnv) error {
		return p.ensureSecureAccessSecret(ctx, e.rc.kube, e.systemNS)
	}},
	{StepPrepareNodes, func(prof *profile.BenchmarkProfile, opts Options) bool {
		return opts.PrepareNodes || prof.Environment.PrepareNodes
	}, func(p *OverlayBDProvisioner, ctx context.Context, e *upEnv) error {
		return p.prepareNodes(ctx, e.rc, e.prof, e.benchNS)
	}},
	{StepRegistry, alwaysEnabled, func(p *OverlayBDProvisioner, ctx context.Context, e *upEnv) error {
		if e.prof.Environment.Registry.EphemeralInCluster {
			return p.deployEphemeralRegistry(ctx, e.rc, e.prof, e.systemNS, e.resourceNS, e.benchNS)
		}
		return p.ensureAgentRegistrySecretIfMissing(ctx, e.rc.kube, e.systemNS)
	}},
	{StepRegistryConfig, alwaysEnabled, func(p *OverlayBDProvisioner, ctx context.Context, e *upEnv) error {
		return p.ensureFastSandboxRegistryConfig(ctx, e.rc.kube, e.prof, e.resourceNS, e.benchNS)
	}},
	{StepRedis, func(prof *profile.BenchmarkProfile, _ Options) bool {
		return prof.Environment.Redis.Enabled
	}, func(p *OverlayBDProvisioner, ctx context.Context, e *upEnv) error {
		return p.deployRedis(ctx, e.rc, e.prof, e.benchNS)
	}},
	{StepOTel, func(prof *profile.BenchmarkProfile, _ Options) bool {
		return prof.Environment.Tracing.InCluster
	}, func(p *OverlayBDProvisioner, ctx context.Context, e *upEnv) error {
		return p.deployOTelStack(ctx, e.rc, e.prof)
	}},
	{StepKernel, alwaysEnabled, func(p *OverlayBDProvisioner, ctx context.Context, e *upEnv) error {
		return p.ensureFirecrackerKernel(ctx, e.rc, e.prof, e.benchNS)
	}},
	{StepHelm, alwaysEnabled, func(p *OverlayBDProvisioner, ctx context.Context, e *upEnv) error {
		return p.installHelmStack(ctx, e.rc, e.prof, e.opts, e.systemNS)
	}},
	{StepControllerCIDR, alwaysEnabled, func(p *OverlayBDProvisioner, ctx context.Context, e *upEnv) error {
		return p.ensureControllerNetworkCIDR(ctx, e.rc, e.prof, e.systemNS)
	}},
	{StepOTelWiring, func(prof *profile.BenchmarkProfile, _ Options) bool {
		return tracingEnabled(prof)
	}, func(p *OverlayBDProvisioner, ctx context.Context, e *upEnv) error {
		return p.ensureFastSandboxOTelEnv(ctx, e.rc, e.prof, e.systemNS)
	}},
	{StepWaitReady, alwaysEnabled, func(p *OverlayBDProvisioner, ctx context.Context, e *upEnv) error {
		return p.waitForStackReady(ctx, e.rc, e.prof, e.systemNS)
	}},
	{StepPullSecrets, alwaysEnabled, func(p *OverlayBDProvisioner, ctx context.Context, e *upEnv) error {
		pullSecrets, err := p.ensureDataplaneImagePullSecrets(ctx, e.rc, e.prof, e.resourceNS, e.benchNS)
		if err != nil {
			return err
		}
		e.pullSecrets = pullSecrets
		return nil
	}},
	{StepOverlayBDCreds, alwaysEnabled, func(p *OverlayBDProvisioner, ctx context.Context, e *upEnv) error {
		return p.cleanStaleOverlayBDCredentials(ctx, e.rc, e.systemNS, e.resourceNS)
	}},
	{StepTemplate, alwaysEnabled, func(p *OverlayBDProvisioner, ctx context.Context, e *upEnv) error {
		return p.ensureGoldenTemplate(ctx, e.rc, e.prof, e.systemNS, e.resourceNS, e.benchNS)
	}},
	{StepPool, alwaysEnabled, func(p *OverlayBDProvisioner, ctx context.Context, e *upEnv) error {
		pullSecrets := e.pullSecrets
		if pullSecrets == nil {
			// `--only pool` / `--skip pull-secrets` must not upsert the pool without the
			// dataplane pull secrets the full pipeline would have attached.
			var err error
			pullSecrets, err = p.resolveDataplaneImagePullSecrets(ctx, e.rc.kube, e.prof, e.resourceNS, e.benchNS)
			if err != nil {
				return err
			}
		}
		return p.ensureResourceAwarePool(ctx, e.rc, e.prof, e.resourceNS, pullSecrets)
	}},
}

// Plan resolves which `env up` steps would run and the exact Helm values they would
// install, without touching the cluster.
func (p *OverlayBDProvisioner) Plan(prof *profile.BenchmarkProfile, opts Options) (*UpPlan, error) {
	if prof == nil {
		return nil, fmt.Errorf("benchmark profile must not be nil")
	}
	if err := prof.Validate(); err != nil {
		return nil, fmt.Errorf("invalid benchmark profile: %w", err)
	}
	enabled := make(map[string]bool, len(upSteps))
	names := make([]string, 0, len(upSteps))
	for _, def := range upSteps {
		names = append(names, def.name)
		enabled[def.name] = def.enabled(prof, opts)
	}
	steps, err := planSteps(names, func(name string) bool { return enabled[name] }, opts)
	if err != nil {
		return nil, err
	}
	values, err := resolveHelmValues(prof, opts.ValuesFiles)
	if err != nil {
		return nil, err
	}
	if !opts.ShowSecrets {
		values = redactSecrets(values)
	}
	systemNS, resourceNS, benchNS := resolveNamespaces(prof)
	chartPath := resolveChartPath(prof)
	_, statErr := os.Stat(chartPath)
	return &UpPlan{
		Profile:     prof.Metadata.Name,
		Runtime:     prof.Runtime,
		Namespaces:  map[string]string{"system": systemNS, "resource": resourceNS, "bench": benchNS},
		ChartPath:   chartPath,
		ChartExists: statErr == nil,
		HelmValues:  values,
		Steps:       steps,
	}, nil
}

// Up provisions the benchmark stack by running the selected entries of upSteps in order.
// It stops at the first failure; UpResult lists every step that ran plus the ones skipped.
func (p *OverlayBDProvisioner) Up(ctx context.Context, prof *profile.BenchmarkProfile, opts Options) (*UpResult, error) {
	plan, err := p.Plan(prof, opts)
	if err != nil {
		return nil, err
	}
	selected := selectedStepNames(plan.Steps)
	result := &UpResult{Passed: true, Steps: []StepResult{}}
	if len(selected) == 0 {
		return result, nil
	}

	rc, err := p.resolveClients(opts)
	if err != nil {
		return nil, err
	}
	systemNS, resourceNS, benchNS := resolveNamespaces(prof)
	e := &upEnv{rc: rc, prof: prof, opts: opts, systemNS: systemNS, resourceNS: resourceNS, benchNS: benchNS}

	steps := make([]namedStep, 0, len(upSteps))
	for _, def := range upSteps {
		steps = append(steps, namedStep{name: def.name, run: func(ctx context.Context) error {
			return def.run(p, ctx, e)
		}})
	}
	result.Steps, err = runSteps(ctx, steps, selected)
	result.Passed = err == nil
	return result, err
}

// Audit checks the cluster for leaks. While the stack is running it behaves like the
// in-cluster `worker leak-audit check`: warm-pool ublk devices and the pre-run OOM counters
// recorded in Options.LeakAuditBaseline are subtracted instead of being reported as leaks.
// Without a baseline on a running stack one is captured immediately before the audit, which
// keeps the command usable but leaves every delta-based gate (OOM kills, ublk devices,
// clean slots) comparing the cluster with itself; those gates are then reported as
// "not_evaluated" with incomplete=true. Once the stack is gone it runs the post-teardown
// audit, where any ublk device or Firecracker PID is a leak.
func (p *OverlayBDProvisioner) Audit(ctx context.Context, prof *profile.BenchmarkProfile, opts Options) (*report.LeakAudit, error) {
	if prof == nil {
		return nil, fmt.Errorf("benchmark profile must not be nil")
	}
	rc, err := p.resolveClients(opts)
	if err != nil {
		return nil, err
	}
	_, resourceNS, benchNS := resolveNamespaces(prof)

	running := false
	if rc.restCfg != nil {
		if running, err = p.stackRunning(ctx, rc, prof); err != nil {
			return nil, err
		}
	}
	if !running {
		return p.runPostTeardownLeakAudit(ctx, rc, prof, resourceNS, benchNS)
	}

	clients, err := collector.NewClientsFromConfig(rc.restCfg, rc.logger)
	if err != nil {
		return nil, err
	}
	auditor := collector.NewLeakAuditor(collector.ConfigFromProfile(prof), clients)
	autoBaseline := opts.LeakAuditBaseline == nil
	var base collector.LeakAuditBaseline
	if autoBaseline {
		rc.logger.Warn("env audit without --baseline on a running stack: counters are captured immediately before the audit, so the OOM-kill, ublk-device, and clean-slot gates are not evaluated; capture one with `worker leak-audit baseline` before the runs to evaluate them")
		base = auditor.CaptureFullBaseline(ctx)
	} else {
		base = *opts.LeakAuditBaseline
	}
	grace := opts.LeakAuditGrace
	if grace <= 0 {
		grace = collector.DefaultLeakAuditGracePeriod
	}
	audit, err := auditor.Audit(ctx, collector.LeakAuditOptions{
		MinStateRootFreeGiB:    highDensityMinStateRootFreeGiB(prof),
		BaselineHostOOMKills:   base.HostOOMKills,
		BaselineCgroupOOMKills: base.CgroupOOMKills,
		BaselineCleanSlots:     base.CleanSlots,
		BaselineNonIdleUblk:    base.BaselineNonIdleUblk,
		GracePeriod:            grace,
		PollInterval:           p.pollInterval(),
	})
	if autoBaseline {
		markSelfComparedGates(audit)
	}
	return audit, err
}

// markSelfComparedGates relabels the gates whose baseline was taken in the same breath as
// the measurement: whatever they computed is a comparison of the cluster with itself, not a
// verdict, so they must not read as "pass".
func markSelfComparedGates(audit *report.LeakAudit) {
	if audit == nil {
		return
	}
	if audit.Checks == nil {
		audit.Checks = make(map[string]string)
	}
	audit.Incomplete = true
	audit.Warnings = append(audit.Warnings, "no --baseline given: counters were captured immediately before this audit, so the OOM-kill, ublk-device, and clean-slot gates were not evaluated")
	for _, gate := range []string{"host_oom", "pod_cgroup_oom", "ublk_devices"} {
		if status := audit.Checks[gate]; status == "" || status == "pass" {
			audit.Checks[gate] = "not_evaluated"
		}
	}
}

// stackRunning reports whether any firecracker-runtime pod is still up, i.e. whether the
// data plane that owns the warm ublk pool exists.
func (p *OverlayBDProvisioner) stackRunning(ctx context.Context, rc *resolvedClients, prof *profile.BenchmarkProfile) (bool, error) {
	systemNS, resourceNS, _ := resolveNamespaces(prof)
	for _, ns := range uniqueStrings(systemNS, resourceNS) {
		pods, err := rc.kube.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: "app=fast-sandbox,component=firecracker-runtime"})
		if err != nil {
			return false, fmt.Errorf("list firecracker-runtime pods in %q: %w", ns, err)
		}
		for i := range pods.Items {
			if pods.Items[i].Status.Phase == corev1.PodRunning && pods.Items[i].DeletionTimestamp == nil {
				return true, nil
			}
		}
	}
	return false, nil
}

func highDensityMinStateRootFreeGiB(prof *profile.BenchmarkProfile) float64 {
	if prof != nil && prof.Suites.HighDensitySoak != nil && prof.Suites.HighDensitySoak.MinStateRootFreeGiB > 0 {
		return float64(prof.Suites.HighDensitySoak.MinStateRootFreeGiB)
	}
	return 0
}

// Down tears the stack down by running the teardown steps in order and finishes with the
// post-teardown leak audit unless Options.SkipAudit is set. Every step before the audit is
// best-effort (problems are logged and recorded as step warnings) except the Helm uninstall,
// whose failure aborts the teardown; isolation taints are therefore cleared before it.
func (p *OverlayBDProvisioner) Down(ctx context.Context, prof *profile.BenchmarkProfile, opts Options) (*DownResult, error) {
	if prof == nil {
		return nil, fmt.Errorf("benchmark profile must not be nil")
	}
	rc, err := p.resolveClients(opts)
	if err != nil {
		return nil, err
	}
	systemNS, resourceNS, benchNS := resolveNamespaces(prof)
	result := &DownResult{AuditSkipped: opts.SkipAudit, Warnings: []string{}}

	steps := []namedStep{
		bestEffortStep(StepServerTemplates, rc, func(ctx context.Context, warn warningSink) {
			p.deleteServerTemplates(ctx, rc, systemNS, warn)
		}),
		bestEffortStep(StepCRDs, rc, func(ctx context.Context, warn warningSink) {
			if rc.dyn == nil {
				return
			}
			for _, gvr := range []schema.GroupVersionResource{sandboxGVR, sandboxSnapshotGVR, sandboxPoolGVR, sandboxTemplateGVR} {
				if err := deleteAllCRs(ctx, rc, gvr, resourceNS); err != nil {
					warn("failed deleting %s CRs in %s: %v", gvr.Resource, resourceNS, err)
				}
			}
		}),
		bestEffortStep(StepNodeTaints, rc, func(ctx context.Context, warn warningSink) {
			if err := p.removeBenchIsolationTaints(ctx, rc, warn); err != nil {
				warn("%v", err)
			}
		}),
		bestEffortStep(StepOverlayBDCreds, rc, func(ctx context.Context, warn warningSink) {
			if err := p.cleanStaleOverlayBDCredentials(ctx, rc, systemNS, resourceNS); err != nil {
				warn("stale overlaybd cred.json cleanup: %v", err)
			}
		}),
		{name: StepHelmUninstall, run: func(ctx context.Context) error {
			return p.uninstallHelmStack(ctx, rc, opts, systemNS)
		}},
		bestEffortStep(StepResources, rc, func(ctx context.Context, warn warningSink) {
			p.deleteBenchResources(ctx, rc, prof, systemNS, resourceNS, benchNS, warn)
		}),
		{name: StepAudit, run: func(ctx context.Context) error {
			audit, err := p.runPostTeardownLeakAudit(ctx, rc, prof, resourceNS, benchNS)
			result.LeakAudit = audit
			return err
		}},
	}
	selected := make(map[string]bool, len(steps))
	for _, s := range steps {
		selected[s.name] = !(s.name == StepAudit && opts.SkipAudit)
	}
	result.Steps, err = runSteps(ctx, steps, selected)
	for _, sr := range result.Steps {
		result.Warnings = append(result.Warnings, sr.Warnings...)
	}
	return result, err
}

// deleteServerTemplates removes benchmark-managed templates from the opensandbox-server catalog.
func (p *OverlayBDProvisioner) deleteServerTemplates(ctx context.Context, rc *resolvedClients, systemNS string, warn warningSink) {
	tplClient := rc.templateCatalogClient(systemNS)
	if tplClient == nil {
		return
	}
	listResp, err := tplClient.ListTemplates(ctx, opensandbox.ListTemplatesOptions{PageSize: 200})
	if err != nil || listResp == nil {
		if err != nil && !isUnsupportedTemplateAPIError(err) {
			warn("listing server templates before deleting benchmark templates: %v", err)
		}
		return
	}
	for _, tpl := range listResp.Items {
		if tpl.Metadata[managedByLabelKey] != managedByLabelValue && tpl.Metadata[goldenTemplateRoleKey] != goldenTemplateRoleValue {
			continue
		}
		if delErr := tplClient.DeleteTemplate(ctx, tpl.TemplateID); delErr != nil && !isUnsupportedTemplateAPIError(delErr) {
			warn("deleting benchmark template %q from the server catalog: %v", tpl.TemplateID, delErr)
		}
	}
}

// removeBenchIsolationTaints restores every node still carrying the bench isolation taint,
// which cross-node suites leave behind when they are killed before their cleanup runs.
func (p *OverlayBDProvisioner) removeBenchIsolationTaints(ctx context.Context, rc *resolvedClients, warn warningSink) error {
	nodes, err := rc.kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list nodes for isolation taint cleanup: %w", err)
	}
	ops := collector.NewClusterOps(collector.Config{}, &collector.Clients{Clientset: rc.kube})
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if !hasIsolationTaint(node) {
			continue
		}
		if err := ops.RestoreFastletNode(ctx, node.Name); err != nil {
			warn("removing bench isolation taint from node %q: %v", node.Name, err)
			continue
		}
		rc.logger.Info("removed bench isolation taint", "node", node.Name)
	}
	return nil
}

// warningSink records a non-fatal problem: it is logged and attached to the step result.
type warningSink func(format string, args ...any)

// bestEffortStep wraps a teardown action that must never abort the pipeline. Anything the
// action reports through its sink is logged and returned as the step's Warnings; the step
// itself still counts as passed.
func bestEffortStep(name string, rc *resolvedClients, action func(ctx context.Context, warn warningSink)) namedStep {
	var warnings []string
	return namedStep{name: name, warnings: &warnings, run: func(ctx context.Context) error {
		action(ctx, func(format string, args ...any) {
			msg := fmt.Sprintf(format, args...)
			warnings = append(warnings, msg)
			rc.logger.Warn("best-effort teardown step reported a problem", "step", name, "error", msg)
		})
		return nil
	}}
}

type namedStep struct {
	name string
	run  func(ctx context.Context) error
	// warnings, when set, collects the non-fatal problems the step reported.
	warnings *[]string
}

// runSteps executes the selected steps in order, stopping at the first failure and
// marking every remaining selected step as skipped.
func runSteps(ctx context.Context, steps []namedStep, selected map[string]bool) ([]StepResult, error) {
	results := make([]StepResult, 0, len(steps))
	for i, s := range steps {
		if !selected[s.name] {
			continue
		}
		start := time.Now()
		err := s.run(ctx)
		sr := StepResult{Name: s.name, DurationMS: time.Since(start).Milliseconds(), Status: "passed"}
		if s.warnings != nil {
			sr.Warnings = *s.warnings
		}
		if err != nil {
			sr.Status, sr.Error = "failed", err.Error()
			results = append(results, sr)
			for _, rest := range steps[i+1:] {
				if selected[rest.name] {
					results = append(results, StepResult{Name: rest.name, Status: "skipped"})
				}
			}
			return results, fmt.Errorf("step %q: %w", s.name, err)
		}
		results = append(results, sr)
	}
	return results, nil
}

// planSteps applies Only/Skip to an ordered step list. enabled reports whether a step runs
// by default; when Only is set it replaces the default selection entirely, but it can never
// select a step that enabled reports as disabled.
func planSteps(names []string, enabled func(name string) bool, opts Options) ([]StepPlan, error) {
	if len(opts.Only) > 0 && len(opts.Skip) > 0 {
		return nil, fmt.Errorf("--only and --skip are mutually exclusive")
	}
	for _, name := range append(slices.Clone(opts.Only), opts.Skip...) {
		if !slices.Contains(names, name) {
			return nil, fmt.Errorf("unknown step %q (available: %s)", name, strings.Join(names, ", "))
		}
	}
	// Steps gated by a flag or by the profile stay gated: --only cannot opt into them.
	for _, name := range opts.Only {
		if !enabled(name) {
			return nil, fmt.Errorf("--only selects step %q, which is disabled for this profile and flags (enable it explicitly, e.g. --prepare-nodes)", name)
		}
	}
	plans := make([]StepPlan, 0, len(names))
	for _, name := range names {
		isEnabled := enabled(name)
		selected := isEnabled
		if len(opts.Only) > 0 {
			selected = slices.Contains(opts.Only, name)
		}
		if slices.Contains(opts.Skip, name) {
			selected = false
		}
		plans = append(plans, StepPlan{Name: name, Enabled: isEnabled, Selected: selected})
	}
	return plans, nil
}

func selectedStepNames(plans []StepPlan) map[string]bool {
	selected := make(map[string]bool, len(plans))
	for _, plan := range plans {
		if plan.Selected {
			selected[plan.Name] = true
		}
	}
	return selected
}

func resolveChartPath(prof *profile.BenchmarkProfile) string {
	if chartPath := strings.TrimSpace(prof.Stack.ChartPath); chartPath != "" {
		return chartPath
	}
	return defaultChartPath
}

// redactedValue replaces a credential-like string in the Plan output.
const redactedValue = "***redacted***"

// secretKeySuffixes lists key endings (lower-cased, punctuation removed) whose string values
// are credentials rather than configuration: `password`, `apiKey`, `redisDSN`, `clientSecret`.
// Keys that merely name a Secret (existingSecret, publishSecretRef) are redacted too when they
// end in "secret"; over-redacting a name is harmless, under-redacting a credential is not.
var secretKeySuffixes = []string{"password", "passwd", "token", "apikey", "privatekey", "secretkey", "clientsecret", "credentials", "dsn", "secret"}

func isSecretKey(key string) bool {
	normalized := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			return r
		}
		return -1
	}, strings.ToLower(key))
	if normalized == "secret" {
		return true
	}
	for _, suffix := range secretKeySuffixes {
		if strings.HasSuffix(normalized, suffix) {
			return true
		}
	}
	return false
}

// redactSecrets returns a deep copy of values in which every non-empty string leaf under a
// credential-like key is replaced, and every `key = value` assignment inside multi-line
// strings (such as opensandbox-server.configToml) is redacted the same way. It is a
// best-effort, key-name based filter for the Plan output only.
func redactSecrets(values map[string]any) map[string]any {
	out := make(map[string]any, len(values))
	// Helm-style {name, value} pairs (env vars, headers) keep the credential in `value`
	// while only `name` hints at it, e.g. {name: ADMIN_PASSWORD, value: ...}.
	namedSecret := false
	if name, ok := values["name"].(string); ok && isSecretKey(name) {
		namedSecret = true
	}
	for key, value := range values {
		if key == "value" && namedSecret {
			if str, ok := value.(string); ok && str != "" {
				out[key] = redactedValue
				continue
			}
		}
		out[key] = redactValue(key, value)
	}
	return out
}

func redactValue(key string, value any) any {
	switch v := value.(type) {
	case map[string]any:
		return redactSecrets(v)
	case []any:
		items := make([]any, len(v))
		for i, item := range v {
			items[i] = redactValue(key, item)
		}
		return items
	case string:
		if isSecretKey(key) && v != "" {
			return redactedValue
		}
		if strings.Contains(v, "\n") {
			return redactInlineSecrets(v)
		}
	}
	return value
}

// inlineAssignment matches one `key = value` (TOML), `key: value` (YAML-like) or `KEY=value`
// (environment style) line inside a free-form string such as opensandbox-server.configToml.
var inlineAssignment = regexp.MustCompile(`^(\s*)([A-Za-z0-9_.-]+)(\s*(?:=|:)\s*)(.*?)(\s*,?)$`)

// redactInlineSecrets applies the key-name redaction to each assignment line of a multi-line
// string, leaving section headers, comments, and non-empty non-secret values untouched.
func redactInlineSecrets(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		m := inlineAssignment.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		val := strings.TrimSpace(m[4])
		if val == "" || val == `""` || val == "''" {
			continue
		}
		if isSecretKey(m[2]) {
			quote := `"`
			if strings.HasPrefix(val, "'") {
				quote = "'"
			}
			lines[i] = m[1] + m[2] + m[3] + quote + redactedValue + quote + m[5]
		}
	}
	return strings.Join(lines, "\n")
}

// resolveHelmValues returns BuildHelmValues merged with any --values files (later files win).
func resolveHelmValues(prof *profile.BenchmarkProfile, valuesFiles []string) (map[string]any, error) {
	values := BuildHelmValues(prof)
	if len(valuesFiles) == 0 {
		return values, nil
	}
	extra, err := loadValuesFiles(valuesFiles)
	if err != nil {
		return nil, err
	}
	mergeMaps(values, extra)
	return values, nil
}

func loadValuesFiles(paths []string) (map[string]any, error) {
	merged := make(map[string]any)
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read Helm values %q: %w", path, err)
		}
		var values map[string]any
		if err := yaml.Unmarshal(raw, &values); err != nil {
			return nil, fmt.Errorf("parse Helm values %q: %w", path, err)
		}
		mergeMaps(merged, values)
	}
	return merged, nil
}
