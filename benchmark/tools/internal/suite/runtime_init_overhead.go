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

package suite

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/report"
)

const (
	runtimeInitExtensionKey  = "bootstrap.execd.runtime-init"
	runtimeInitExtensionVal  = "enable"
	defaultRICooldownSeconds = 15
)

var defaultRuntimeInitChildSuites = []string{
	"schedule-burst",
	"steady-churn",
	"pause-resume",
	"full-snapshot",
	"rootfs-only-restore",
}

// RuntimeInitOverheadSuite runs existing benchmark suites in matched OFF vs ON pairs,
// injecting extensions["bootstrap.execd.runtime-init"]="enable" (and optional env)
// via BenchHooks rather than duplicating suite logic.
type RuntimeInitOverheadSuite struct {
	cfg suiteConfig
}

// NewRuntimeInitOverheadSuite constructs the opt-in runtime-init-overhead suite.
func NewRuntimeInitOverheadSuite(opts ...SuiteOption) *RuntimeInitOverheadSuite {
	cfg := suiteConfig{}
	for _, opt := range opts {
		opt(&cfg)
	}
	return &RuntimeInitOverheadSuite{cfg: cfg}
}

func (s *RuntimeInitOverheadSuite) Name() string { return "runtime-init-overhead" }

func (s *RuntimeInitOverheadSuite) Description() string {
	return "Matched A/B wrapper that reuses existing suites (schedule-burst, steady-churn, pause-resume, full-snapshot, rootfs-only-restore) with and without bootstrap.execd.runtime-init=enable"
}

func (s *RuntimeInitOverheadSuite) SupportedRuntimes() []string {
	return []string{profile.RuntimeFastSandboxOverlayBD}
}

// OptIn excludes runtime-init-overhead from `--suite all` because it requires a
// SandboxPool configured with a runtime-init action handler.
func (s *RuntimeInitOverheadSuite) OptIn() bool { return true }

type riSuiteComparison struct {
	Suite             string                         `json:"suite"`
	OffStatus         string                         `json:"off_status"`
	OnStatus          string                         `json:"on_status"`
	OffRPS            float64                        `json:"off_rps,omitempty"`
	OnRPS             float64                        `json:"on_rps,omitempty"`
	DeltaRPSPct       *float64                       `json:"delta_rps_pct,omitempty"`
	LatencyDeltasP50  map[string]riLatencyDeltaP50   `json:"latency_deltas_p50,omitempty"`
}

type riLatencyDeltaP50 struct {
	OffMs    float64 `json:"off_ms"`
	OnMs     float64 `json:"on_ms"`
	DeltaMs  float64 `json:"delta_ms"`
	DeltaPct float64 `json:"delta_pct,omitempty"`
}

type riResolvedConfig struct {
	ExtensionKey    string         `json:"extension_key"`
	ExtensionValue  string         `json:"extension_value"`
	EnvCount        int            `json:"env_count"`
	EnvValBytes     int            `json:"env_val_bytes"`
	CooldownSeconds int            `json:"cooldown_seconds"`
	WarmupRuns      int            `json:"warmup_runs"`
	TraceSamplerArg *float64       `json:"trace_sampler_arg,omitempty"`
	ChildSpecs      map[string]any `json:"child_specs,omitempty"`
}

func (s *RuntimeInitOverheadSuite) Run(ctx context.Context, rc RunContext) (*report.SuiteResult, []OperationSample, error) {
	log := loggerFromRunContext(rc)
	baseHooks := resolveHooks(ctx, s.cfg)
	// Clear defaults on the base hooks so OFF and ON cohorts are strictly isolated.
	baseHooks.DefaultCreateExtensions = nil
	baseHooks.DefaultCreateEnv = nil

	onHooks := baseHooks
	onHooks.DefaultCreateExtensions = map[string]string{runtimeInitExtensionKey: runtimeInitExtensionVal}
	childNames, cooldown := resolveRuntimeInitSuiteConfig(rc.Profile)
	resolvedCfg := resolveRuntimeInitReportConfig(s.Name(), rc, childNames, cooldown)
	if resolvedCfg.EnvCount > 0 {
		onHooks.DefaultCreateEnv = buildRIEnvs(resolvedCfg.EnvCount, resolvedCfg.EnvValBytes)
	}

	client := NewBenchClient(rc.SDKConfig, WithClientHooks(baseHooks), WithClientLogger(log))
	templateID, err := client.ResolveTemplateID(ctx, rc.Profile)
	if err != nil {
		return nil, nil, fmt.Errorf("runtime-init-overhead: resolve template: %w", err)
	}

	// Fail fast if the target SandboxPool does not declare a runtime-init action handler.
	probeRes, probeErr := client.CreateSandbox(ctx, CreateOptions{
		TemplateID:     templateID,
		TimeoutSeconds: 120,
		Extensions:     onHooks.DefaultCreateExtensions,
		Env:            onHooks.DefaultCreateEnv,
		SkipFirstExec:  true,
	})
	if probeRes != nil && probeRes.SandboxID != "" {
		client.BestEffortDelete(probeRes.SandboxID)
	}
	if probeErr != nil {
		if strings.Contains(probeErr.Error(), "runtime-init") {
			return nil, nil, fmt.Errorf("runtime-init-overhead requires a SandboxPool declaring the 'runtime-init' action handler (enable stack.fastSandbox.pool.runtimeInitEnabled: true and re-run env up --only pool): %w", probeErr)
		}
		return nil, nil, fmt.Errorf("runtime-init-overhead capability probe failed: %w", probeErr)
	}

	startedAt := time.Now().UTC()
	var (
		allSamples  []OperationSample
		allErrors   = make(map[string]int)
		comparisons []riSuiteComparison
		cohorts     = make(map[string]*report.SuiteResult, len(childNames)*2)
		totalOps    int
		okOps       int
		failedOps   int
	)

	for _, name := range childNames {
		child, err := buildRuntimeInitChildSuite(name, baseHooks)
		if err != nil {
			return nil, allSamples, err
		}

		log.Info("runtime-init-overhead running OFF cohort", "suite", name)
		offRes, offOps, offErr := child.Run(WithBenchHooks(ctx, baseHooks), rc)
		if offErr != nil && offRes == nil {
			return nil, allSamples, fmt.Errorf("runtime-init-overhead: %s (OFF): %w", name, offErr)
		}
		cohorts[name+":off"] = offRes
		allSamples = append(allSamples, tagRISamples(offOps, "off:")...)
		totalOps, okOps, failedOps = accumulateRICounts(offRes, totalOps, okOps, failedOps, allErrors)

		if err := sleepWithContext(ctx, cooldown); err != nil {
			return nil, allSamples, err
		}

		log.Info("runtime-init-overhead running ON cohort", "suite", name)
		onRes, onOps, onErr := child.Run(WithBenchHooks(ctx, onHooks), rc)
		if onErr != nil && onRes == nil {
			return nil, allSamples, fmt.Errorf("runtime-init-overhead: %s (ON): %w", name, onErr)
		}
		cohorts[name+":on"] = onRes
		allSamples = append(allSamples, tagRISamples(onOps, "on:")...)
		totalOps, okOps, failedOps = accumulateRICounts(onRes, totalOps, okOps, failedOps, allErrors)

		comparisons = append(comparisons, compareRISuiteResults(name, offRes, onRes))

		if err := sleepWithContext(ctx, cooldown); err != nil {
			return nil, allSamples, err
		}
	}

	status := "passed"
	if failedOps > 0 {
		status = "failed"
	}
	if len(allErrors) == 0 {
		allErrors = nil
	}

	return &report.SuiteResult{
		Name:            s.Name(),
		Status:          status,
		StartedAt:       startedAt,
		DurationSeconds: time.Since(startedAt).Seconds(),
		TotalOps:        totalOps,
		SucceededOps:    okOps,
		FailedOps:       failedOps,
		Errors:          allErrors,
		Extra: map[string]any{
			"template_id": templateID,
			"suites":      childNames,
			"config":      resolvedCfg,
			"comparisons": comparisons,
			"cohorts":     cohorts,
		},
	}, allSamples, nil
}

func resolveRuntimeInitSuiteConfig(prof *profile.BenchmarkProfile) ([]string, time.Duration) {
	suites := append([]string(nil), defaultRuntimeInitChildSuites...)
	cooldown := defaultRICooldownSeconds * time.Second
	if prof != nil && prof.Suites.RuntimeInitOverhead != nil {
		spec := prof.Suites.RuntimeInitOverhead
		if len(spec.Suites) > 0 {
			suites = append([]string(nil), spec.Suites...)
		}
		if spec.CooldownSeconds > 0 {
			cooldown = time.Duration(spec.CooldownSeconds) * time.Second
		}
	}
	return suites, cooldown
}

func resolveRuntimeInitReportConfig(suiteName string, rc RunContext, childNames []string, cooldown time.Duration) riResolvedConfig {
	cfg := riResolvedConfig{
		ExtensionKey:    runtimeInitExtensionKey,
		ExtensionValue:  runtimeInitExtensionVal,
		CooldownSeconds: int(cooldown / time.Second),
		WarmupRuns:      rc.WarmupRuns,
	}
	if rc.Profile == nil {
		return cfg
	}
	sampler := rc.Profile.EffectiveSamplerArg(suiteName)
	cfg.TraceSamplerArg = &sampler
	if spec := rc.Profile.Suites.RuntimeInitOverhead; spec != nil && spec.EnvCount > 0 {
		cfg.EnvCount = spec.EnvCount
		cfg.EnvValBytes = max(spec.EnvValBytes, 1)
	}
	childSpecs := make(map[string]any, len(childNames))
	for _, name := range childNames {
		switch name {
		case "schedule-burst":
			if rc.Profile.Suites.ScheduleBurst != nil {
				childSpecs[name] = rc.Profile.Suites.ScheduleBurst
			}
		case "steady-churn":
			if rc.Profile.Suites.SteadyChurn != nil {
				childSpecs[name] = rc.Profile.Suites.SteadyChurn
			}
		case "pause-resume":
			if rc.Profile.Suites.PauseResume != nil {
				childSpecs[name] = rc.Profile.Suites.PauseResume
			}
		case "full-snapshot":
			if rc.Profile.Suites.FullSnapshot != nil {
				childSpecs[name] = rc.Profile.Suites.FullSnapshot
			}
		case "rootfs-only-restore":
			if rc.Profile.Suites.RootfsOnlyRestore != nil {
				childSpecs[name] = rc.Profile.Suites.RootfsOnlyRestore
			}
		}
	}
	if len(childSpecs) > 0 {
		cfg.ChildSpecs = childSpecs
	}
	return cfg
}

func buildRuntimeInitChildSuite(name string, hooks BenchHooks) (Suite, error) {
	// Pass baseHooks without DefaultCreateExtensions/Env so WithBenchHooks(ctx, ...) controls OFF vs ON.
	opts := []SuiteOption{WithSuiteHooks(hooks)}
	switch name {
	case "schedule-burst":
		return NewScheduleBurstSuite(opts...), nil
	case "steady-churn":
		return NewSteadyChurnSuite(opts...), nil
	case "pause-resume":
		return NewPauseResumeSuite(opts...), nil
	case "full-snapshot":
		return NewFullSnapshotSuite(opts...), nil
	case "rootfs-only-restore":
		var rOpts []RootfsOnlyRestoreOption
		if hooks.NodeIsolator != nil {
			rOpts = append(rOpts, WithRootfsNodeIsolator(hooks.NodeIsolator.IsolateNodeFastlets))
		}
		if hooks.CacheEvictor != nil {
			rOpts = append(rOpts, WithRootfsCacheEvictor(hooks.CacheEvictor.EvictOverlayBDCaches))
		}
		return NewRootfsOnlyRestoreSuite(rOpts...), nil
	default:
		return nil, fmt.Errorf("runtime-init-overhead: unsupported child suite %q (allowed: %s)", name, strings.Join(defaultRuntimeInitChildSuites, ", "))
	}
}

func buildRIEnvs(count, valBytes int) map[string]string {
	envs := make(map[string]string, count)
	val := strings.Repeat("x", max(valBytes, 1))
	for i := range count {
		if i == 0 {
			envs["RI_CHECK"] = "ri-ok"
		} else {
			envs[fmt.Sprintf("RI_ENV_%03d", i)] = val
		}
	}
	return envs
}

func tagRISamples(ops []OperationSample, prefix string) []OperationSample {
	out := make([]OperationSample, len(ops))
	for i, op := range ops {
		op.Operation = prefix + op.Operation
		out[i] = op
	}
	return out
}

func accumulateRICounts(res *report.SuiteResult, total, ok, failed int, errs map[string]int) (int, int, int) {
	if res == nil {
		return total, ok, failed
	}
	total += res.TotalOps
	ok += res.SucceededOps
	failed += res.FailedOps
	for k, v := range res.Errors {
		errs[k] += v
	}
	return total, ok, failed
}

func compareRISuiteResults(name string, off, on *report.SuiteResult) riSuiteComparison {
	cmp := riSuiteComparison{Suite: name}
	if off != nil {
		cmp.OffStatus = off.Status
		cmp.OffRPS = off.ThroughputRPS
	}
	if on != nil {
		cmp.OnStatus = on.Status
		cmp.OnRPS = on.ThroughputRPS
	}
	if cmp.OffRPS > 0 && cmp.OnRPS > 0 {
		v := math.Round(((cmp.OnRPS-cmp.OffRPS)/cmp.OffRPS)*10000) / 100
		cmp.DeltaRPSPct = &v
	}
	if off != nil && on != nil {
		deltas := make(map[string]riLatencyDeltaP50)
		for k, offDist := range off.Latencies {
			onDist, ok := on.Latencies[k]
			if !ok || offDist.Count == 0 || onDist.Count == 0 {
				continue
			}
			d := riLatencyDeltaP50{
				OffMs:   offDist.P50Ms,
				OnMs:    onDist.P50Ms,
				DeltaMs: math.Round((onDist.P50Ms-offDist.P50Ms)*1000) / 1000,
			}
			if offDist.P50Ms > 0 {
				d.DeltaPct = math.Round(((onDist.P50Ms-offDist.P50Ms)/offDist.P50Ms)*10000) / 100
			}
			deltas[k] = d
		}
		if len(deltas) > 0 {
			cmp.LatencyDeltasP50 = deltas
		}
	}
	return cmp
}
