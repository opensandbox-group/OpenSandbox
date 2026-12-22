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
	"sync"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/report"
)

const (
	runtimeInitExtensionKey = "bootstrap.execd.runtime-init"
	runtimeInitExtensionVal = "enable"

	defaultRISerialCount     = 20
	defaultRIEnvCount        = 16
	defaultRIEnvValBytes     = 64
	defaultRILargeEnvCount   = 64
	defaultRILargeEnvValByte = 512
	defaultRIChurnRPS        = 10.0
	defaultRIChurnDurSec     = 30
	defaultRIPauseCount      = 10
	defaultRISnapshotCount   = 5
	defaultRICooldownSec     = 10
	defaultRIProbeCmd        = "echo opensandbox-ri-ok"
)

var defaultRIBurstConcurrencies = []int{32, 64, 128, 256}

// RuntimeInitOverheadSuite measures matched A/B latency and throughput overhead of
// opt-in extensions["bootstrap.execd.runtime-init"]="enable" across serial creates,
// env payload sizes, burst concurrency, steady churn, pause/resume, and snapshot restores.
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
	return "Matched A/B overhead benchmark for extensions[\"bootstrap.execd.runtime-init\"]=\"enable\" across serial, env sizes, burst, churn, pause/resume, and snapshot restores"
}

func (s *RuntimeInitOverheadSuite) SupportedRuntimes() []string {
	return []string{profile.RuntimeFastSandboxOverlayBD}
}

// OptIn excludes runtime-init-overhead from `--suite all` because it requires a
// SandboxPool configured with a runtime-init action handler.
func (s *RuntimeInitOverheadSuite) OptIn() bool { return true }

type riCaseResult struct {
	Label         string                        `json:"label"`
	Scenario      string                        `json:"scenario"`
	EnableRI      bool                          `json:"enable_ri"`
	EnvCount      int                           `json:"env_count,omitempty"`
	EnvValBytes   int                           `json:"env_val_bytes,omitempty"`
	Total         int                           `json:"total"`
	OK            int                           `json:"ok"`
	Failed        int                           `json:"failed"`
	WallSeconds   float64                       `json:"wall_seconds"`
	ThroughputRPS float64                       `json:"throughput_rps,omitempty"`
	Metrics       map[string]report.LatencyDist `json:"metrics,omitempty"`
	Errors        map[string]int                `json:"errors,omitempty"`
}

type riComparison struct {
	Scenario         string   `json:"scenario"`
	OffFirstPingP50  *float64 `json:"off_first_ping_p50_ms,omitempty"`
	OnFirstPingP50   *float64 `json:"on_first_ping_p50_ms,omitempty"`
	DeltaFirstPingMs *float64 `json:"delta_first_ping_ms,omitempty"`
	DeltaFirstPingPc *float64 `json:"delta_first_ping_pct,omitempty"`
	OffAckToPingP50  *float64 `json:"off_ack_to_ping_p50_ms,omitempty"`
	OnAckToPingP50   *float64 `json:"on_ack_to_ping_p50_ms,omitempty"`
	OffAPIAckP50     *float64 `json:"off_api_ack_p50_ms,omitempty"`
	OnAPIAckP50      *float64 `json:"on_api_ack_p50_ms,omitempty"`
	DeltaAPIAckMs    *float64 `json:"delta_api_ack_ms,omitempty"`
	DeltaFirstCmdMs  *float64 `json:"delta_first_cmd_ms,omitempty"`
	OffRPS           float64  `json:"off_rps,omitempty"`
	OnRPS            float64  `json:"on_rps,omitempty"`
	DeltaRPSPct      *float64 `json:"delta_rps_pct,omitempty"`
}

type riSample struct {
	ok           bool
	errKey       string
	apiAckMs     float64
	ackToPingMs  float64
	firstPingMs  float64
	firstCmdMs   float64
	execMs       float64
	endpointMs   float64
	pauseTotalMs float64
	resumePingMs float64
	resumeCmdMs  float64
}

func (s *RuntimeInitOverheadSuite) Run(ctx context.Context, rc RunContext) (*report.SuiteResult, []OperationSample, error) {
	log := loggerFromRunContext(rc)
	hooks := resolveHooks(ctx, s.cfg)
	client := NewBenchClient(rc.SDKConfig, WithClientHooks(hooks), WithClientLogger(log))

	templateID, err := client.ResolveTemplateID(ctx, rc.Profile)
	if err != nil {
		return nil, nil, fmt.Errorf("runtime-init-overhead: resolve template: %w", err)
	}
	limits := templateResourceLimits(rc.Profile)

	cfg := resolveRuntimeInitSpec(rc.Profile)
	warmup := rc.WarmupRuns
	if warmup <= 0 {
		warmup = 2
	}
	poll := time.Duration(cfg.ReadinessPollMs) * time.Millisecond
	cooldown := time.Duration(cfg.CooldownSeconds) * time.Second

	startedAt := time.Now().UTC()
	var (
		cases   []riCaseResult
		samples []OperationSample
		allErrs = make(map[string]int)
	)

	// Fail fast with a clear message if the target pool lacks the runtime-init action handler.
	probeRes, probeErr := client.CreateSandbox(ctx, CreateOptions{
		TemplateID:            templateID,
		TimeoutSeconds:        120,
		Extensions:            riExtensions(true),
		ReadinessPollInterval: poll,
		SkipFirstExec:         true,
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

	recordCase := func(res riCaseResult) {
		cases = append(cases, res)
		for k, v := range res.Errors {
			allErrs[k] += v
		}
	}

	// 1. Serial microbench: OFF vs ON (empty, medium env, large env)
	serialOff, serOffOps := runRISerialCase(ctx, client, templateID, "serial-off", "serial", false, nil, warmup, cfg.SerialCount, poll)
	samples = append(samples, serOffOps...)
	recordCase(serialOff)
	if err := sleepWithContext(ctx, cooldown/2); err != nil {
		return nil, samples, err
	}

	serialOn, serOnOps := runRISerialCase(ctx, client, templateID, "serial-on-empty", "serial-empty", true, nil, warmup, cfg.SerialCount, poll)
	samples = append(samples, serOnOps...)
	recordCase(serialOn)
	if err := sleepWithContext(ctx, cooldown/2); err != nil {
		return nil, samples, err
	}

	var serialEnv, serialLargeEnv riCaseResult
	if cfg.EnvCount > 0 {
		envs := buildRIEnvs(cfg.EnvCount, cfg.EnvValBytes, "ri-env")
		var ops []OperationSample
		serialEnv, ops = runRISerialCase(ctx, client, templateID, "serial-on-env", "serial-env", true, envs, warmup, cfg.SerialCount, poll)
		serialEnv.EnvCount, serialEnv.EnvValBytes = cfg.EnvCount, cfg.EnvValBytes
		samples = append(samples, ops...)
		recordCase(serialEnv)
		if err := sleepWithContext(ctx, cooldown/2); err != nil {
			return nil, samples, err
		}
	}
	if cfg.LargeEnvCount > 0 {
		envs := buildRIEnvs(cfg.LargeEnvCount, cfg.LargeEnvValBytes, "ri-large-env")
		var ops []OperationSample
		serialLargeEnv, ops = runRISerialCase(ctx, client, templateID, "serial-on-large-env", "serial-large-env", true, envs, warmup, cfg.SerialCount, poll)
		serialLargeEnv.EnvCount, serialLargeEnv.EnvValBytes = cfg.LargeEnvCount, cfg.LargeEnvValBytes
		samples = append(samples, ops...)
		recordCase(serialLargeEnv)
		if err := sleepWithContext(ctx, cooldown); err != nil {
			return nil, samples, err
		}
	}

	// 2. Burst concurrency: OFF vs ON (empty)
	var comparisons []riComparison
	comparisons = append(comparisons, compareRICases("serial-empty", serialOff, serialOn))
	if cfg.EnvCount > 0 {
		comparisons = append(comparisons, compareRICases("serial-env", serialOff, serialEnv))
	}
	if cfg.LargeEnvCount > 0 {
		comparisons = append(comparisons, compareRICases("serial-large-env", serialOff, serialLargeEnv))
	}

	for _, c := range cfg.BurstConcurrencies {
		if c <= 0 {
			continue
		}
		bOff, bOffOps := runRIBurstCase(ctx, client, templateID, fmt.Sprintf("burst-c%d-off", c), false, c, min(warmup, 2), poll)
		samples = append(samples, bOffOps...)
		recordCase(bOff)
		if err := sleepWithContext(ctx, cooldown); err != nil {
			return nil, samples, err
		}
		bOn, bOnOps := runRIBurstCase(ctx, client, templateID, fmt.Sprintf("burst-c%d-on-empty", c), true, c, min(warmup, 2), poll)
		samples = append(samples, bOnOps...)
		recordCase(bOn)
		comparisons = append(comparisons, compareRICases(fmt.Sprintf("burst-c%d", c), bOff, bOn))
		if err := sleepWithContext(ctx, cooldown); err != nil {
			return nil, samples, err
		}
	}

	// 3. Steady churn: OFF vs ON (empty)
	if cfg.ChurnRPS > 0 && cfg.ChurnDurationSeconds > 0 {
		chOff, chOffOps := runRIChurnCase(ctx, client, templateID, "churn-off", false, cfg.ChurnRPS, cfg.ChurnDurationSeconds, min(warmup, 2), poll)
		samples = append(samples, chOffOps...)
		recordCase(chOff)
		if err := sleepWithContext(ctx, cooldown); err != nil {
			return nil, samples, err
		}
		chOn, chOnOps := runRIChurnCase(ctx, client, templateID, "churn-on-empty", true, cfg.ChurnRPS, cfg.ChurnDurationSeconds, min(warmup, 2), poll)
		samples = append(samples, chOnOps...)
		recordCase(chOn)
		comparisons = append(comparisons, compareRICases("churn", chOff, chOn))
		if err := sleepWithContext(ctx, cooldown); err != nil {
			return nil, samples, err
		}
	}

	// 4. Pause / Resume: OFF vs ON (env=2)
	if cfg.PauseResumeCount > 0 {
		prOff, prOffOps := runRIPauseResumeCase(ctx, client, templateID, "pause-resume-off", false, nil, 1, cfg.PauseResumeCount, poll)
		samples = append(samples, prOffOps...)
		recordCase(prOff)
		if err := sleepWithContext(ctx, cooldown/2); err != nil {
			return nil, samples, err
		}
		prEnvs := buildRIEnvs(2, 16, "ri-pr")
		prOn, prOnOps := runRIPauseResumeCase(ctx, client, templateID, "pause-resume-on", true, prEnvs, 1, cfg.PauseResumeCount, poll)
		samples = append(samples, prOnOps...)
		recordCase(prOn)
		comparisons = append(comparisons, compareRICases("pause-resume", prOff, prOn))
		if err := sleepWithContext(ctx, cooldown/2); err != nil {
			return nil, samples, err
		}
	}

	// 5. Snapshot restore (Full & RootfsOnly): OFF vs ON (env=2)
	if cfg.SnapshotCount > 0 {
		snapEnvs := buildRIEnvs(2, 16, "ri-snap")
		for _, mode := range []opensandbox.SnapshotMode{opensandbox.SnapshotModeFull, opensandbox.SnapshotModeRootfsOnly} {
			modeName := "full"
			if mode == opensandbox.SnapshotModeRootfsOnly {
				modeName = "rootfs-only"
			}
			sOff, sOffOps := runRISnapshotCase(ctx, client, templateID, limits, fmt.Sprintf("snapshot-%s-off", modeName), mode, false, nil, 1, cfg.SnapshotCount, poll)
			samples = append(samples, sOffOps...)
			recordCase(sOff)
			if err := sleepWithContext(ctx, cooldown/2); err != nil {
				return nil, samples, err
			}
			sOn, sOnOps := runRISnapshotCase(ctx, client, templateID, limits, fmt.Sprintf("snapshot-%s-on", modeName), mode, true, snapEnvs, 1, cfg.SnapshotCount, poll)
			samples = append(samples, sOnOps...)
			recordCase(sOn)
			comparisons = append(comparisons, compareRICases(fmt.Sprintf("snapshot-%s", modeName), sOff, sOn))
			if err := sleepWithContext(ctx, cooldown/2); err != nil {
				return nil, samples, err
			}
		}
	}

	totalOps, okOps, failedOps := 0, 0, 0
	for _, c := range cases {
		totalOps += c.Total
		okOps += c.OK
		failedOps += c.Failed
	}

	latencies := make(map[string]report.LatencyDist)
	for k, v := range serialOff.Metrics {
		latencies["serial_off_"+k] = v
	}
	for k, v := range serialOn.Metrics {
		latencies["serial_on_empty_"+k] = v
	}

	status := "passed"
	if failedOps > 0 {
		status = "failed"
	}

	result := &report.SuiteResult{
		Name:            s.Name(),
		Status:          status,
		StartedAt:       startedAt,
		DurationSeconds: time.Since(startedAt).Seconds(),
		TotalOps:        totalOps,
		SucceededOps:    okOps,
		FailedOps:       failedOps,
		Errors:          nonEmptyMap(allErrs),
		Latencies:       latencies,
		Extra: map[string]any{
			"template_id": templateID,
			"cases":       cases,
			"comparisons": comparisons,
		},
	}
	return result, samples, nil
}

func resolveRuntimeInitSpec(prof *profile.BenchmarkProfile) profile.RuntimeInitOverheadSuiteSpec {
	cfg := profile.RuntimeInitOverheadSuiteSpec{
		SerialCount:          defaultRISerialCount,
		EnvCount:             defaultRIEnvCount,
		EnvValBytes:          defaultRIEnvValBytes,
		LargeEnvCount:        defaultRILargeEnvCount,
		LargeEnvValBytes:     defaultRILargeEnvValByte,
		BurstConcurrencies:   append([]int(nil), defaultRIBurstConcurrencies...),
		ChurnRPS:             defaultRIChurnRPS,
		ChurnDurationSeconds: defaultRIChurnDurSec,
		PauseResumeCount:     defaultRIPauseCount,
		SnapshotCount:        defaultRISnapshotCount,
		ReadinessPollMs:      10,
		CooldownSeconds:      defaultRICooldownSec,
	}
	if prof == nil || prof.Suites.RuntimeInitOverhead == nil {
		return cfg
	}
	in := prof.Suites.RuntimeInitOverhead
	if in.SerialCount > 0 {
		cfg.SerialCount = in.SerialCount
	}
	if in.EnvCount > 0 {
		cfg.EnvCount = in.EnvCount
	}
	if in.EnvValBytes > 0 {
		cfg.EnvValBytes = in.EnvValBytes
	}
	if in.LargeEnvCount > 0 {
		cfg.LargeEnvCount = in.LargeEnvCount
	}
	if in.LargeEnvValBytes > 0 {
		cfg.LargeEnvValBytes = in.LargeEnvValBytes
	}
	if len(in.BurstConcurrencies) > 0 {
		cfg.BurstConcurrencies = append([]int(nil), in.BurstConcurrencies...)
	}
	if in.ChurnRPS > 0 {
		cfg.ChurnRPS = in.ChurnRPS
	}
	if in.ChurnDurationSeconds > 0 {
		cfg.ChurnDurationSeconds = in.ChurnDurationSeconds
	}
	if in.PauseResumeCount > 0 {
		cfg.PauseResumeCount = in.PauseResumeCount
	}
	if in.SnapshotCount > 0 {
		cfg.SnapshotCount = in.SnapshotCount
	}
	if in.ReadinessPollMs > 0 {
		cfg.ReadinessPollMs = in.ReadinessPollMs
	}
	if in.CooldownSeconds > 0 {
		cfg.CooldownSeconds = in.CooldownSeconds
	}
	return cfg
}

func riExtensions(enable bool) map[string]string {
	if !enable {
		return nil
	}
	return map[string]string{runtimeInitExtensionKey: runtimeInitExtensionVal}
}

func buildRIEnvs(count, valBytes int, marker string) map[string]string {
	if count <= 0 {
		return nil
	}
	envs := make(map[string]string, count)
	val := strings.Repeat("x", max(valBytes, 1))
	for i := range count {
		if i == 0 {
			envs["RI_CHECK"] = marker
		} else {
			envs[fmt.Sprintf("RI_ENV_%03d", i)] = val
		}
	}
	return envs
}

func runRICreateOnce(
	ctx context.Context,
	client *BenchClient,
	opts CreateOptions,
	measureEndpoint bool,
) (riSample, string, error) {
	res, err := client.CreateSandbox(ctx, opts)
	if res == nil {
		res = &CreateResult{}
	}
	sm := riSample{
		apiAckMs:    res.APIAckMs,
		firstPingMs: res.FirstPingMs,
		firstCmdMs:  res.FirstExecMs,
		execMs:      res.ExecMs,
	}
	if res.FirstPingMs > 0 && res.APIAckMs > 0 {
		sm.ackToPingMs = math.Max(0, res.FirstPingMs-res.APIAckMs)
	}
	if err != nil {
		sm.errKey = err.Error()
		if len(sm.errKey) > 96 {
			sm.errKey = sm.errKey[:96]
		}
		return sm, res.SandboxID, err
	}
	if measureEndpoint && res.SandboxID != "" {
		useProxy := false
		t0 := time.Now()
		_, epErr := client.lifecycle.GetEndpoint(ctx, res.SandboxID, opensandbox.DefaultExecdPort, &useProxy)
		if epErr == nil {
			sm.endpointMs = msSince(t0)
		}
	}
	sm.ok = true
	return sm, res.SandboxID, nil
}

func runRISerialCase(
	ctx context.Context,
	client *BenchClient,
	templateID, label, scenario string,
	enableRI bool,
	envs map[string]string,
	warmup, count int,
	poll time.Duration,
) (riCaseResult, []OperationSample) {
	opts := CreateOptions{
		TemplateID:            templateID,
		TimeoutSeconds:        300,
		Env:                   envs,
		Extensions:            riExtensions(enableRI),
		ReadinessPollInterval: poll,
		FirstExecCommand:      defaultRIProbeCmd,
	}
	for range warmup {
		_, id, _ := runRICreateOnce(ctx, client, opts, false)
		if id != "" {
			client.BestEffortDelete(id)
		}
	}
	t0 := time.Now()
	samples := make([]riSample, 0, count)
	ops := make([]OperationSample, 0, count)
	for range count {
		sm, id, err := runRICreateOnce(ctx, client, opts, true)
		if id != "" {
			client.BestEffortDelete(id)
		}
		samples = append(samples, sm)
		ops = append(ops, newOperationSample(label, id, sm.firstPingMs, "", err))
	}
	return buildRICaseResult(label, scenario, enableRI, time.Since(t0).Seconds(), samples), ops
}

func runRIBurstCase(
	ctx context.Context,
	client *BenchClient,
	templateID, label string,
	enableRI bool,
	concurrency, warmup int,
	poll time.Duration,
) (riCaseResult, []OperationSample) {
	opts := CreateOptions{
		TemplateID:            templateID,
		TimeoutSeconds:        300,
		Extensions:            riExtensions(enableRI),
		ReadinessPollInterval: poll,
		FirstExecCommand:      defaultRIProbeCmd,
	}
	for range warmup {
		_, id, _ := runRICreateOnce(ctx, client, opts, false)
		if id != "" {
			client.BestEffortDelete(id)
		}
	}
	_ = sleepWithContext(ctx, time.Second)

	samples := make([]riSample, concurrency)
	ids := make([]string, concurrency)
	ops := make([]OperationSample, concurrency)
	gate := make(chan struct{})
	var wg sync.WaitGroup
	for i := range concurrency {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-gate
			sm, id, err := runRICreateOnce(ctx, client, opts, false)
			samples[idx] = sm
			ids[idx] = id
			ops[idx] = newOperationSample(label, id, sm.firstPingMs, "", err)
		}(i)
	}
	t0 := time.Now()
	close(gate)
	wg.Wait()
	wall := time.Since(t0).Seconds()

	var delWG sync.WaitGroup
	sem := make(chan struct{}, 32)
	for _, id := range ids {
		if id == "" {
			continue
		}
		delWG.Add(1)
		sem <- struct{}{}
		go func(sid string) {
			defer delWG.Done()
			defer func() { <-sem }()
			client.BestEffortDelete(sid)
		}(id)
	}
	delWG.Wait()

	return buildRICaseResult(label, fmt.Sprintf("burst-c%d", concurrency), enableRI, wall, samples), ops
}

func runRIChurnCase(
	ctx context.Context,
	client *BenchClient,
	templateID, label string,
	enableRI bool,
	targetRPS float64,
	durationSec, warmup int,
	poll time.Duration,
) (riCaseResult, []OperationSample) {
	opts := CreateOptions{
		TemplateID:            templateID,
		TimeoutSeconds:        300,
		Extensions:            riExtensions(enableRI),
		ReadinessPollInterval: poll,
		FirstExecCommand:      defaultRIProbeCmd,
	}
	for range warmup {
		_, id, _ := runRICreateOnce(ctx, client, opts, false)
		if id != "" {
			client.BestEffortDelete(id)
		}
	}
	_ = sleepWithContext(ctx, time.Second)

	total := max(1, int(math.Round(targetRPS*float64(durationSec))))
	interval := time.Duration(float64(time.Second) / targetRPS)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var (
		mu      sync.Mutex
		wg      sync.WaitGroup
		samples = make([]riSample, 0, total)
		ops     = make([]OperationSample, 0, total)
	)
	t0 := time.Now()
loop:
	for i := range total {
		if i > 0 {
			select {
			case <-ticker.C:
			case <-ctx.Done():
				break loop
			}
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sm, id, err := runRICreateOnce(ctx, client, opts, false)
			if id != "" {
				client.BestEffortDelete(id)
			}
			mu.Lock()
			samples = append(samples, sm)
			ops = append(ops, newOperationSample(label, id, sm.firstPingMs, "", err))
			mu.Unlock()
		}()
	}
	wg.Wait()
	return buildRICaseResult(label, "churn", enableRI, time.Since(t0).Seconds(), samples), ops
}

func runRIPauseResumeCase(
	ctx context.Context,
	client *BenchClient,
	templateID, label string,
	enableRI bool,
	envs map[string]string,
	warmup, count int,
	poll time.Duration,
) (riCaseResult, []OperationSample) {
	opts := CreateOptions{
		TemplateID:            templateID,
		TimeoutSeconds:        300,
		Env:                   envs,
		Extensions:            riExtensions(enableRI),
		ReadinessPollInterval: poll,
		FirstExecCommand:      defaultRIProbeCmd,
	}
	t0 := time.Now()
	samples := make([]riSample, 0, count)
	ops := make([]OperationSample, 0, count)
	for i := range warmup + count {
		sm, id, err := runRICreateOnce(ctx, client, opts, false)
		if err != nil {
			if id != "" {
				client.BestEffortDelete(id)
			}
			if i >= warmup {
				samples = append(samples, sm)
				ops = append(ops, newOperationSample(label, id, 0, "", err))
			}
			continue
		}
		pRes, pErr := client.Pause(ctx, id, poll, defaultPauseTimeout)
		if pErr != nil {
			sm.ok = false
			sm.errKey = fmt.Sprintf("pause: %v", pErr)
			client.BestEffortDelete(id)
			if i >= warmup {
				samples = append(samples, sm)
				ops = append(ops, newOperationSample(label, id, 0, "", pErr))
			}
			continue
		}
		sm.pauseTotalMs = pRes.TotalMs
		rStart := time.Now()
		rRes, rErr := client.Resume(ctx, id, poll, defaultReadyTimeout)
		if rErr != nil {
			sm.ok = false
			sm.errKey = fmt.Sprintf("resume: %v", rErr)
			client.BestEffortDelete(id)
			if i >= warmup {
				samples = append(samples, sm)
				ops = append(ops, newOperationSample(label, id, 0, "", rErr))
			}
			continue
		}
		sm.resumePingMs = rRes.FirstPingMs
		if _, cErr := client.ExecCommand(ctx, rRes.Execd, defaultRIProbeCmd); cErr != nil {
			sm.ok = false
			sm.errKey = fmt.Sprintf("resume cmd: %v", cErr)
		} else {
			sm.resumeCmdMs = msSince(rStart)
		}
		client.BestEffortDelete(id)
		if i >= warmup {
			samples = append(samples, sm)
			var opErr error
			if !sm.ok {
				opErr = fmt.Errorf("%s", sm.errKey)
			}
			ops = append(ops, newOperationSample(label, id, sm.resumePingMs, "", opErr))
		}
	}
	return buildRICaseResult(label, "pause-resume", enableRI, time.Since(t0).Seconds(), samples), ops
}

func runRISnapshotCase(
	ctx context.Context,
	client *BenchClient,
	templateID string,
	limits opensandbox.ResourceLimits,
	label string,
	mode opensandbox.SnapshotMode,
	enableRI bool,
	envs map[string]string,
	warmup, count int,
	poll time.Duration,
) (riCaseResult, []OperationSample) {
	srcOpts := CreateOptions{
		TemplateID:            templateID,
		TimeoutSeconds:        300,
		Env:                   envs,
		Extensions:            riExtensions(enableRI),
		ReadinessPollInterval: poll,
		FirstExecCommand:      defaultRIProbeCmd,
	}
	src, err := client.CreateSandbox(ctx, srcOpts)
	if err != nil {
		if src != nil && src.SandboxID != "" {
			client.BestEffortDelete(src.SandboxID)
		}
		return riCaseResult{
			Label:    label,
			Scenario: fmt.Sprintf("snapshot-%s", mode),
			EnableRI: enableRI,
			Total:    count,
			Failed:   count,
			Errors:   map[string]int{fmt.Sprintf("create source: %v", err): count},
		}, nil
	}
	if wErr := waitRISandboxRunning(ctx, client, src.SandboxID, poll, 30*time.Second); wErr != nil {
		client.BestEffortDelete(src.SandboxID)
		return riCaseResult{
			Label:    label,
			Scenario: fmt.Sprintf("snapshot-%s", mode),
			EnableRI: enableRI,
			Total:    count,
			Failed:   count,
			Errors:   map[string]int{fmt.Sprintf("source not Running: %v", wErr): count},
		}, nil
	}
	snapInfo, sErr := client.lifecycle.CreateSnapshot(ctx, src.SandboxID, opensandbox.CreateSnapshotRequest{
		Name: fmt.Sprintf("bench-ri-%s-%d", mode, time.Now().UnixNano()),
		Mode: mode,
	})
	if sErr != nil {
		client.BestEffortDelete(src.SandboxID)
		return riCaseResult{
			Label:    label,
			Scenario: fmt.Sprintf("snapshot-%s", mode),
			EnableRI: enableRI,
			Total:    count,
			Failed:   count,
			Errors:   map[string]int{fmt.Sprintf("create snapshot: %v", sErr): count},
		}, nil
	}
	defer client.BestEffortDeleteSnapshot(snapInfo.ID)
	if _, wErr := client.WaitSnapshotConsumable(ctx, snapInfo.ID, 250*time.Millisecond); wErr != nil {
		client.BestEffortDelete(src.SandboxID)
		return riCaseResult{
			Label:    label,
			Scenario: fmt.Sprintf("snapshot-%s", mode),
			EnableRI: enableRI,
			Total:    count,
			Failed:   count,
			Errors:   map[string]int{fmt.Sprintf("wait snapshot: %v", wErr): count},
		}, nil
	}
	client.BestEffortDelete(src.SandboxID)

	restoreOpts := CreateOptions{
		SnapshotID:            snapInfo.ID,
		TimeoutSeconds:        300,
		Env:                   envs,
		Extensions:            riExtensions(enableRI),
		ReadinessPollInterval: poll,
		FirstExecCommand:      defaultRIProbeCmd,
	}
	if mode == opensandbox.SnapshotModeFull {
		restoreOpts.ResourceLimits = limits
	}
	for range warmup {
		_, id, _ := runRICreateOnce(ctx, client, restoreOpts, false)
		if id != "" {
			client.BestEffortDelete(id)
		}
	}
	t0 := time.Now()
	samples := make([]riSample, 0, count)
	ops := make([]OperationSample, 0, count)
	for range count {
		sm, id, rErr := runRICreateOnce(ctx, client, restoreOpts, true)
		if id != "" {
			client.BestEffortDelete(id)
		}
		samples = append(samples, sm)
		ops = append(ops, newOperationSample(label, id, sm.firstPingMs, "", rErr))
	}
	return buildRICaseResult(label, fmt.Sprintf("snapshot-%s", mode), enableRI, time.Since(t0).Seconds(), samples), ops
}

func buildRICaseResult(label, scenario string, enableRI bool, wallSec float64, samples []riSample) riCaseResult {
	res := riCaseResult{
		Label:       label,
		Scenario:    scenario,
		EnableRI:    enableRI,
		Total:       len(samples),
		WallSeconds: math.Round(wallSec*1000) / 1000,
		Metrics:     make(map[string]report.LatencyDist),
	}
	cols := make(map[string][]float64)
	errs := make(map[string]int)
	add := func(name string, v float64) {
		if v > 0 {
			cols[name] = append(cols[name], v)
		}
	}
	for _, s := range samples {
		if s.ok {
			res.OK++
			add("api_ack_ms", s.apiAckMs)
			add("ack_to_ping_ms", s.ackToPingMs)
			add("first_ping_ms", s.firstPingMs)
			add("first_cmd_ms", s.firstCmdMs)
			add("exec_ms", s.execMs)
			add("get_endpoint_ms", s.endpointMs)
			add("pause_total_ms", s.pauseTotalMs)
			add("resume_ping_ms", s.resumePingMs)
			add("resume_cmd_ms", s.resumeCmdMs)
		} else {
			res.Failed++
			key := s.errKey
			if key == "" {
				key = "unknown error"
			}
			errs[key]++
		}
	}
	for k, vals := range cols {
		res.Metrics[k] = report.ComputeLatencyDist(vals)
	}
	if len(errs) > 0 {
		res.Errors = errs
	}
	if wallSec > 0 && res.OK > 0 {
		res.ThroughputRPS = math.Round((float64(res.OK)/wallSec)*100) / 100
	}
	return res
}

func compareRICases(scenario string, off, on riCaseResult) riComparison {
	cmp := riComparison{
		Scenario: scenario,
		OffRPS:   off.ThroughputRPS,
		OnRPS:    on.ThroughputRPS,
	}
	p50Ptr := func(c riCaseResult, key string) *float64 {
		d, ok := c.Metrics[key]
		if !ok || d.Count == 0 {
			return nil
		}
		v := d.P50Ms
		return &v
	}
	diff := func(a, b *float64) *float64 {
		if a == nil || b == nil {
			return nil
		}
		v := math.Round((*b-*a)*1000) / 1000
		return &v
	}
	pct := func(a, b *float64) *float64 {
		if a == nil || b == nil || *a == 0 {
			return nil
		}
		v := math.Round(((*b-*a)/(*a))*10000) / 100
		return &v
	}
	cmp.OffFirstPingP50 = p50Ptr(off, "first_ping_ms")
	cmp.OnFirstPingP50 = p50Ptr(on, "first_ping_ms")
	cmp.DeltaFirstPingMs = diff(cmp.OffFirstPingP50, cmp.OnFirstPingP50)
	cmp.DeltaFirstPingPc = pct(cmp.OffFirstPingP50, cmp.OnFirstPingP50)
	cmp.OffAckToPingP50 = p50Ptr(off, "ack_to_ping_ms")
	cmp.OnAckToPingP50 = p50Ptr(on, "ack_to_ping_ms")
	cmp.OffAPIAckP50 = p50Ptr(off, "api_ack_ms")
	cmp.OnAPIAckP50 = p50Ptr(on, "api_ack_ms")
	cmp.DeltaAPIAckMs = diff(cmp.OffAPIAckP50, cmp.OnAPIAckP50)
	cmp.DeltaFirstCmdMs = diff(p50Ptr(off, "first_cmd_ms"), p50Ptr(on, "first_cmd_ms"))
	if off.ThroughputRPS > 0 && on.ThroughputRPS > 0 {
		v := math.Round(((on.ThroughputRPS-off.ThroughputRPS)/off.ThroughputRPS)*10000) / 100
		cmp.DeltaRPSPct = &v
	}
	return cmp
}

func waitRISandboxRunning(ctx context.Context, client *BenchClient, sandboxID string, poll, timeout time.Duration) error {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		info, err := client.lifecycle.GetSandbox(waitCtx, sandboxID)
		if err == nil {
			switch info.Status.State {
			case opensandbox.StateRunning:
				return nil
			case opensandbox.StateFailed, opensandbox.StateTerminated:
				return fmt.Errorf("sandbox %s entered %s (%s)", sandboxID, info.Status.State, info.Status.Reason)
			}
		}
		if err := sleepWithContext(waitCtx, poll); err != nil {
			return err
		}
	}
}

func nonEmptyMap(m map[string]int) map[string]int {
	if len(m) == 0 {
		return nil
	}
	return m
}
