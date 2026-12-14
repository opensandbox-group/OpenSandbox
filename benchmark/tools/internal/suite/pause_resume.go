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
	"sort"
	"strings"
	"sync"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/report"
)

const defaultMaxRootfsLayers = 24

// PauseResumeCaseResult records the outcome of one (mode, dirtyUpperMiB) matrix cell or heavy case.
type PauseResumeCaseResult struct {
	Name               string  `json:"name,omitempty"`
	Mode               string  `json:"mode"`
	DirtyUpperMiB      int     `json:"dirty_upper_mib"`
	DirtyMemoryMiB     int     `json:"dirty_memory_mib,omitempty"`
	Incompressible     bool    `json:"incompressible,omitempty"`
	ImmediateResume    bool    `json:"immediate_resume,omitempty"`
	SandboxID          string  `json:"sandbox_id,omitempty"`
	BeforeNode         string  `json:"before_node,omitempty"`
	AfterNode          string  `json:"after_node,omitempty"`
	CrossNodeVerified  bool    `json:"cross_node_verified,omitempty"`
	CacheEvicted       bool    `json:"cache_evicted,omitempty"`
	PauseAPIAckMs      float64 `json:"pause_api_ack_ms"`
	PauseTotalMs       float64 `json:"pause_total_ms"`
	ResumeAPIAckMs     float64 `json:"resume_api_ack_ms"`
	ResumeFirstPingMs  float64 `json:"resume_first_ping_ms"`
	ResumeFirstExecMs  float64 `json:"resume_first_exec_ms"`
	DiskMarkerVerified bool    `json:"disk_marker_verified"`
	MemProcessVerified bool    `json:"mem_process_verified"`
	Status             string  `json:"status"` // ok | error
	Error              string  `json:"error,omitempty"`
}

// ConcurrentPauseSandboxResult records one sandbox inside a concurrent same-node pause burst.
type ConcurrentPauseSandboxResult struct {
	SandboxID     string  `json:"sandbox_id"`
	Node          string  `json:"node,omitempty"`
	PauseAPIAckMs float64 `json:"pause_api_ack_ms"`
	PauseTotalMs  float64 `json:"pause_total_ms"`
	Status        string  `json:"status"` // ok | error
	Error         string  `json:"error,omitempty"`
}

// ConcurrentPauseSummary summarizes concurrent same-node pause contention.
type ConcurrentPauseSummary struct {
	Concurrency      int                            `json:"concurrency"`
	TargetNode       string                         `json:"target_node,omitempty"`
	SameNodeFallback bool                           `json:"same_node_fallback,omitempty"`
	DirtyUpperMiB    int                            `json:"dirty_upper_mib"`
	DirtyMemoryMiB  int                            `json:"dirty_memory_mib"`
	Incompressible  bool                           `json:"incompressible"`
	WallMs          float64                        `json:"wall_ms"`
	PauseAckP50Ms   float64                        `json:"pause_ack_p50_ms"`
	PauseAckP99Ms   float64                        `json:"pause_ack_p99_ms"`
	PauseTotalP50Ms float64                        `json:"pause_total_p50_ms"`
	PauseTotalP99Ms float64                        `json:"pause_total_p99_ms"`
	Succeeded       int                            `json:"succeeded"`
	Failed          int                            `json:"failed"`
	Sandboxes       []ConcurrentPauseSandboxResult `json:"sandboxes"`
}

// ChainSquashRoundResult captures per-round latencies across multi-round pause/resume chains
// to expose the defaultMaxRootfsLayers=24 OverlayBD squash cliff (OSEP-0034 §3).
type ChainSquashRoundResult struct {
	Round             int     `json:"round"`
	PauseAPIAckMs     float64 `json:"pause_api_ack_ms"`
	PauseTotalMs      float64 `json:"pause_total_ms"`
	ResumeAPIAckMs    float64 `json:"resume_api_ack_ms"`
	ResumeFirstPingMs float64 `json:"resume_first_ping_ms"`
	ResumeFirstExecMs float64 `json:"resume_first_exec_ms"`
	StateVerified     bool    `json:"state_verified"`
	Status            string  `json:"status"` // ok | error
	Error             string  `json:"error,omitempty"`
}

// RapidImmediateRoundResult captures one round of a rapid same-host pause -> immediate-resume loop
// exercising FSEP-0007 Publishing handoff/cancellation and multi-snapshot memory delta chaining.
type RapidImmediateRoundResult struct {
	Round              int     `json:"round"`
	Node               string  `json:"node,omitempty"`
	SameNode           bool    `json:"same_node"`
	PauseAPIAckMs      float64 `json:"pause_api_ack_ms"`
	PauseTotalMs       float64 `json:"pause_total_ms"`
	ResumeAPIAckMs     float64 `json:"resume_api_ack_ms"`
	ResumeFirstPingMs  float64 `json:"resume_first_ping_ms"`
	ResumeFirstExecMs  float64 `json:"resume_first_exec_ms"`
	DiskMarkerVerified bool    `json:"disk_marker_verified"`
	MemProcessVerified bool    `json:"mem_process_verified"`
	Status             string  `json:"status"` // ok | error
	Error              string  `json:"error,omitempty"`
}

// RapidImmediateLoopSummary summarizes repeated same-host pause -> immediate-resume rounds.
type RapidImmediateLoopSummary struct {
	SandboxID               string                      `json:"sandbox_id,omitempty"`
	InitialNode             string                      `json:"initial_node,omitempty"`
	RoundsConfigured        int                         `json:"rounds_configured"`
	RoundsCompleted         int                         `json:"rounds_completed"`
	SameNodeAllRounds       bool                        `json:"same_node_all_rounds"`
	InitialDirtyUpperMiB    int                         `json:"initial_dirty_upper_mib"`
	DeltaDirtyUpperMiB      int                         `json:"delta_dirty_upper_mib"`
	InitialDirtyMemoryMiB   int                         `json:"initial_dirty_memory_mib"`
	DeltaDirtyMemoryMiB     int                         `json:"delta_dirty_memory_mib"`
	Incompressible          bool                        `json:"incompressible"`
	Round1PauseAckMs        float64                     `json:"round1_pause_ack_ms,omitempty"`
	SubsequentPauseAckP50Ms float64                     `json:"subsequent_pause_ack_p50_ms,omitempty"`
	SubsequentPauseAckMaxMs float64                     `json:"subsequent_pause_ack_max_ms,omitempty"`
	ResumePingP50Ms         float64                     `json:"resume_ping_p50_ms,omitempty"`
	ResumePingP99Ms         float64                     `json:"resume_ping_p99_ms,omitempty"`
	Rounds                  []RapidImmediateRoundResult `json:"rounds"`
}

// ChainSquashSummary summarizes multi-round layer-chain pause/resume behavior.
type ChainSquashSummary struct {
	RoundsConfigured       int                      `json:"rounds_configured"`
	RoundsCompleted        int                      `json:"rounds_completed"`
	DefaultMaxRootfsLayers int                      `json:"default_max_rootfs_layers"`
	MedianPauseMs          float64                  `json:"median_pause_ms"`
	MaxPauseMs             float64                  `json:"max_pause_ms"`
	MaxPauseRound          int                      `json:"max_pause_round"`
	SquashCliffRatio       float64                  `json:"squash_cliff_ratio,omitempty"`
	Rounds                 []ChainSquashRoundResult `json:"rounds"`
}

type pauseResumeSuite struct {
	cfg suiteConfig
}

// NewPauseResumeSuite returns the Phase 1 pause-resume benchmark suite.
func NewPauseResumeSuite(opts ...SuiteOption) Suite {
	var cfg suiteConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	return &pauseResumeSuite{cfg: cfg}
}

func (s *pauseResumeSuite) Name() string { return "pause-resume" }

func (s *pauseResumeSuite) Description() string {
	return "Full checkpoint pause/resume matrix (warm, cache-evicted, cross-node, dirty-upper, incompressible heavy/immediate-resume, concurrent pause, rapid immediate loop, 24-layer squash)"
}

func (s *pauseResumeSuite) SupportedRuntimes() []string {
	return []string{profile.RuntimeFastSandboxOverlayBD}
}

func (s *pauseResumeSuite) Run(ctx context.Context, rc RunContext) (*report.SuiteResult, []OperationSample, error) {
	log := loggerFromRunContext(rc)
	hooks := resolveHooks(ctx, s.cfg)
	client := NewBenchClient(rc.SDKConfig, WithClientHooks(hooks), WithClientLogger(log))

	spec := &profile.PauseResumeSuiteSpec{
		Modes:                        []string{"warm"},
		DirtyUpperMiB:                []int{0},
		ChainSquashRounds:            0,
		ChainSquashTemplateMemoryMiB: 512,
	}
	if rc.Profile != nil && rc.Profile.Suites.PauseResume != nil {
		p := rc.Profile.Suites.PauseResume
		if len(p.Modes) > 0 {
			spec.Modes = p.Modes
		}
		if len(p.DirtyUpperMiB) > 0 {
			spec.DirtyUpperMiB = p.DirtyUpperMiB
		}
		if p.ChainSquashRounds >= 0 {
			spec.ChainSquashRounds = p.ChainSquashRounds
		}
		if p.ChainSquashTemplateMemoryMiB > 0 {
			spec.ChainSquashTemplateMemoryMiB = p.ChainSquashTemplateMemoryMiB
		}
		if len(p.HeavyCases) > 0 {
			spec.HeavyCases = p.HeavyCases
		}
		if p.ConcurrentPause != nil && p.ConcurrentPause.Concurrency > 0 {
			spec.ConcurrentPause = p.ConcurrentPause
		}
		if p.RapidImmediateLoop != nil && p.RapidImmediateLoop.Rounds > 0 {
			spec.RapidImmediateLoop = p.RapidImmediateLoop
		}
	}

	templateID, err := client.ResolveTemplateID(ctx, rc.Profile)
	if err != nil {
		return nil, nil, fmt.Errorf("pause-resume: resolve template: %w", err)
	}
	baseImage := ""
	if rc.Profile != nil {
		baseImage = rc.Profile.Stack.Template.BaseImage
	}
	limits := templateResourceLimits(rc.Profile)
	pollInterval := defaultReadinessPollInterval

	if hooks.MetricsSnapshotter != nil {
		if err := hooks.MetricsSnapshotter.BeforeSuite(ctx, s.Name()); err != nil {
			log.Warn("metrics snapshotter BeforeSuite failed", "suite", s.Name(), "error", err)
		}
	}

	suiteStart := time.Now().UTC()

	var (
		samples                []OperationSample
		pauseAPIAckMs          []float64
		pauseTotalMs           []float64
		resumeAPIAckMs         []float64
		resumeFirstPingMs      []float64
		resumeFirstExecMs      []float64
		heavyPauseAPIAckMs     []float64
		heavyPauseTotalMs      []float64
		heavyResumeFirstPingMs []float64
		concurrentPauseAckMs   []float64
		rapidLoopPauseAckMs    []float64
		rapidLoopResumePingMs  []float64
		errCounts              = make(map[string]int)
		totalOps               int
		succeededOps           int
		failedOps              int
		matrixResults          = make([]PauseResumeCaseResult, 0, len(spec.Modes)*len(spec.DirtyUpperMiB))
		heavyResults           = make([]PauseResumeCaseResult, 0, len(spec.HeavyCases))
	)

	// Part 1: (mode x dirtyUpperMiB) matrix.
	for _, mode := range spec.Modes {
		for _, dirtyMiB := range spec.DirtyUpperMiB {
			if ctx.Err() != nil {
				return nil, samples, ctx.Err()
			}
			caseRes, caseSamples, caseErr := s.runMatrixCase(
				ctx, client, hooks, rc, templateID, baseImage, limits, pollInterval, "", mode, dirtyMiB, 0, false,
			)
			matrixResults = append(matrixResults, caseRes)
			samples = append(samples, caseSamples...)
			totalOps++
			if caseErr != nil {
				failedOps++
				errCode, _, _, _ := ClassifyError(caseErr)
				errCounts[errCode]++
			} else {
				succeededOps++
				pauseAPIAckMs = append(pauseAPIAckMs, caseRes.PauseAPIAckMs)
				pauseTotalMs = append(pauseTotalMs, caseRes.PauseTotalMs)
				resumeAPIAckMs = append(resumeAPIAckMs, caseRes.ResumeAPIAckMs)
				resumeFirstPingMs = append(resumeFirstPingMs, caseRes.ResumeFirstPingMs)
				resumeFirstExecMs = append(resumeFirstExecMs, caseRes.ResumeFirstExecMs)
			}
		}
	}

	// Part 2: Heavy (incompressible dirty upper + non-zero guest RAM + immediate-resume) cases.
	for i, hc := range spec.HeavyCases {
		if ctx.Err() != nil {
			return nil, samples, ctx.Err()
		}
		mode := hc.Mode
		if mode == "" {
			mode = "warm"
		}
		name := hc.Name
		if name == "" {
			name = fmt.Sprintf("heavy-%d-%s-%dm-%dm", i+1, mode, hc.DirtyUpperMiB, hc.DirtyMemoryMiB)
		}
		caseRes, caseSamples, caseErr := s.runMatrixCase(
			ctx, client, hooks, rc, templateID, baseImage, limits, pollInterval, name, mode, hc.DirtyUpperMiB, hc.DirtyMemoryMiB, hc.Incompressible,
		)
		heavyResults = append(heavyResults, caseRes)
		samples = append(samples, caseSamples...)
		totalOps++
		if caseErr != nil {
			failedOps++
			errCode, _, _, _ := ClassifyError(caseErr)
			errCounts[errCode]++
		} else {
			succeededOps++
			heavyPauseAPIAckMs = append(heavyPauseAPIAckMs, caseRes.PauseAPIAckMs)
			heavyPauseTotalMs = append(heavyPauseTotalMs, caseRes.PauseTotalMs)
			heavyResumeFirstPingMs = append(heavyResumeFirstPingMs, caseRes.ResumeFirstPingMs)
		}
	}

	// Part 3: Concurrent same-node pause burst to expose ublkd/disk/CPU pack contention.
	var concurrentSummary *ConcurrentPauseSummary
	if spec.ConcurrentPause != nil && spec.ConcurrentPause.Concurrency > 0 {
		summary, concSamples, concErrs := s.runConcurrentPause(
			ctx, client, rc, templateID, baseImage, limits, pollInterval, *spec.ConcurrentPause,
		)
		concurrentSummary = summary
		samples = append(samples, concSamples...)
		for _, r := range summary.Sandboxes {
			totalOps++
			if r.Status == "ok" {
				succeededOps++
				concurrentPauseAckMs = append(concurrentPauseAckMs, r.PauseAPIAckMs)
			} else {
				failedOps++
			}
		}
		for k, v := range concErrs {
			errCounts[k] += v
		}
	}

	// Part 3b: Rapid same-host pause -> immediate-resume loop exercising FSEP-0007 Publishing
	// handoff/cancellation and repeated-snapshot memory delta behavior.
	var rapidLoopSummary *RapidImmediateLoopSummary
	if spec.RapidImmediateLoop != nil && spec.RapidImmediateLoop.Rounds > 0 {
		summary, loopSamples, loopErrs := s.runRapidImmediateLoop(
			ctx, client, rc, templateID, baseImage, limits, pollInterval, *spec.RapidImmediateLoop,
		)
		rapidLoopSummary = summary
		samples = append(samples, loopSamples...)
		for _, r := range summary.Rounds {
			totalOps++
			if r.Status == "ok" {
				succeededOps++
				rapidLoopPauseAckMs = append(rapidLoopPauseAckMs, r.PauseAPIAckMs)
				rapidLoopResumePingMs = append(rapidLoopResumePingMs, r.ResumeFirstPingMs)
			} else {
				failedOps++
			}
		}
		for k, v := range loopErrs {
			errCounts[k] += v
		}
	}

	// Part 4: Multi-round long-chain pause/resume to expose defaultMaxRootfsLayers=24 squash cliff.
	var chainSummary *ChainSquashSummary
	if spec.ChainSquashRounds > 0 {
		summary, chainSamples, chainErrs := s.runChainSquash(
			ctx, client, rc, templateID, baseImage, limits, pollInterval,
			spec.ChainSquashRounds, spec.ChainSquashTemplateMemoryMiB,
		)
		chainSummary = summary
		samples = append(samples, chainSamples...)
		for _, r := range summary.Rounds {
			totalOps++
			if r.Status == "ok" {
				succeededOps++
				pauseAPIAckMs = append(pauseAPIAckMs, r.PauseAPIAckMs)
				pauseTotalMs = append(pauseTotalMs, r.PauseTotalMs)
				resumeAPIAckMs = append(resumeAPIAckMs, r.ResumeAPIAckMs)
				resumeFirstPingMs = append(resumeFirstPingMs, r.ResumeFirstPingMs)
				resumeFirstExecMs = append(resumeFirstExecMs, r.ResumeFirstExecMs)
			} else {
				failedOps++
			}
		}
		for k, v := range chainErrs {
			errCounts[k] += v
		}
	}

	durationSec := time.Since(suiteStart).Seconds()
	var rps float64
	if durationSec > 0 {
		rps = float64(succeededOps) / durationSec
	}

	status := "passed"
	if totalOps == 0 || failedOps > 0 {
		status = "failed"
	}

	extra := map[string]any{
		"modes":           spec.Modes,
		"dirty_upper_mib": spec.DirtyUpperMiB,
		"matrix":          matrixResults,
	}
	if len(heavyResults) > 0 {
		extra["heavy_cases"] = heavyResults
	}
	if concurrentSummary != nil {
		extra["concurrent_pause"] = concurrentSummary
	}
	if rapidLoopSummary != nil {
		extra["rapid_immediate_loop"] = rapidLoopSummary
	}
	if chainSummary != nil {
		extra["chain_squash"] = chainSummary
	}

	latencies := map[string]report.LatencyDist{
		"t_api_ack":       report.ComputeLatencyDist(resumeAPIAckMs),
		"t_first_ping":    report.ComputeLatencyDist(resumeFirstPingMs),
		"t_first_exec":    report.ComputeLatencyDist(resumeFirstExecMs),
		"t_pause_api_ack": report.ComputeLatencyDist(pauseAPIAckMs),
		"t_pause_total":   report.ComputeLatencyDist(pauseTotalMs),
	}
	if len(heavyPauseAPIAckMs) > 0 {
		latencies["t_heavy_pause_api_ack"] = report.ComputeLatencyDist(heavyPauseAPIAckMs)
		latencies["t_heavy_pause_total"] = report.ComputeLatencyDist(heavyPauseTotalMs)
		latencies["t_heavy_resume_first_ping"] = report.ComputeLatencyDist(heavyResumeFirstPingMs)
	}
	if len(concurrentPauseAckMs) > 0 {
		latencies["t_concurrent_pause_api_ack"] = report.ComputeLatencyDist(concurrentPauseAckMs)
	}
	if len(rapidLoopPauseAckMs) > 0 {
		latencies["t_rapid_loop_pause_api_ack"] = report.ComputeLatencyDist(rapidLoopPauseAckMs)
		latencies["t_rapid_loop_resume_first_ping"] = report.ComputeLatencyDist(rapidLoopResumePingMs)
	}

	res := &report.SuiteResult{
		Name:            s.Name(),
		Status:          status,
		StartedAt:       suiteStart,
		DurationSeconds: durationSec,
		ThroughputRPS:   rps,
		TotalOps:        totalOps,
		SucceededOps:    succeededOps,
		FailedOps:       failedOps,
		Latencies:       latencies,
		Extra:           extra,
	}
	if len(errCounts) > 0 {
		res.Errors = errCounts
	}

	if hooks.MetricsSnapshotter != nil {
		ov, prom, err := hooks.MetricsSnapshotter.AfterSuite(ctx, s.Name())
		if err != nil {
			log.Warn("metrics snapshotter AfterSuite failed", "suite", s.Name(), "error", err)
		} else {
			res.OverlayBDMetrics = ov
			res.PromMetricDeltas = prom
		}
	}

	return res, samples, nil
}

func (s *pauseResumeSuite) runMatrixCase(
	ctx context.Context,
	client *BenchClient,
	hooks BenchHooks,
	rc RunContext,
	templateID, baseImage string,
	limits opensandbox.ResourceLimits,
	pollInterval time.Duration,
	caseName string,
	mode string,
	dirtyMiB int,
	dirtyMemMiB int,
	incompressible bool,
) (PauseResumeCaseResult, []OperationSample, error) {
	caseRes := PauseResumeCaseResult{
		Name:            caseName,
		Mode:            mode,
		DirtyUpperMiB:   dirtyMiB,
		DirtyMemoryMiB:  dirtyMemMiB,
		Incompressible:  incompressible,
		ImmediateResume: mode == "immediate-resume",
		Status:          "error",
	}
	var samples []OperationSample

	cRes, err := client.CreateSandbox(ctx, CreateOptions{
		TemplateID:            templateID,
		Image:                 baseImage,
		ResourceLimits:        limits,
		ReadinessPollInterval: pollInterval,
		SkipFirstExec:         true,
		Metadata: map[string]string{
			"bench-suite":     s.Name(),
			"bench-run-id":    rc.RunID,
			"bench-mode":      mode,
			"bench-dirty-mib": fmt.Sprintf("%d", dirtyMiB),
		},
	})
	if cRes != nil && cRes.SandboxID != "" {
		caseRes.SandboxID = cRes.SandboxID
		defer client.BestEffortDelete(cRes.SandboxID)
	}
	if err != nil {
		caseRes.Error = err.Error()
		samples = append(samples, newOperationSample("pause_resume_create_"+mode, caseRes.SandboxID, 0, "", err))
		return caseRes, samples, err
	}

	beforeNode, _ := client.GetSandboxNode(ctx, cRes.SandboxID)
	caseRes.BeforeNode = beforeNode

	// Write disk marker, dirty upper payload, and start a live in-memory marker process (optionally allocating dirtyMemMiB).
	marker := fmt.Sprintf("osb-pr-%s-%d-%d-%d", mode, dirtyMiB, dirtyMemMiB, time.Now().UnixNano())
	if err := preparePauseState(ctx, client, cRes.Execd, marker, dirtyMiB, dirtyMemMiB, incompressible); err != nil {
		caseRes.Error = fmt.Sprintf("prepare state: %v", err)
		samples = append(samples, newOperationSample("pause_resume_prepare_"+mode, cRes.SandboxID, 0, "", err))
		return caseRes, samples, err
	}

	// Pause sandbox (Full checkpoint). In immediate-resume mode, do not wait for background OCI upload (Published).
	var pRes *PauseResult
	if mode == "immediate-resume" {
		pRes, err = client.PauseImmediate(ctx, cRes.SandboxID)
	} else {
		pRes, err = client.Pause(ctx, cRes.SandboxID, pollInterval, defaultPauseTimeout)
	}
	if pRes != nil {
		caseRes.PauseAPIAckMs = pRes.APIAckMs
		caseRes.PauseTotalMs = pRes.TotalMs
	}
	samples = append(samples, newOperationSample("pause_"+mode, cRes.SandboxID, caseRes.PauseTotalMs, "", err))
	if err != nil {
		caseRes.Error = fmt.Sprintf("pause: %v", err)
		return caseRes, samples, err
	}

	// Mode-specific pre-resume action.
	// On FSEP-0007 / provisional checkpoints, Pause returns once the checkpoint is locally consumable
	// (runtime.state=Publishing) while background pack, reaper, and remote OCI upload continue.
	// warm-settled requires PublishWaiter and waits until Published so same-node Resume measures pure
	// warm restore without colliding with background pack/reaper; cache-evicted and cross-node wait
	// because they discard or isolate the source node's local state.
	if mode == "warm-settled" && hooks.PublishWaiter == nil {
		err := fmt.Errorf("warm-settled mode requires PublishWaiter hook (in-cluster collector unavailable)")
		caseRes.Error = err.Error()
		samples = append(samples, newOperationSample("pause_publish_wait_"+mode, cRes.SandboxID, 0, "", err))
		return caseRes, samples, err
	}
	if (mode == "warm-settled" || mode == "cache-evicted" || mode == "cross-node") && hooks.PublishWaiter != nil {
		pubCtx, pubCancel := context.WithTimeout(ctx, defaultPauseTimeout)
		pubErr := hooks.PublishWaiter.WaitSandboxPublished(pubCtx, cRes.SandboxID, pollInterval)
		pubCancel()
		if pubErr != nil {
			caseRes.Error = fmt.Sprintf("wait published before %s: %v", mode, pubErr)
			samples = append(samples, newOperationSample("pause_publish_wait_"+mode, cRes.SandboxID, 0, "", pubErr))
			return caseRes, samples, pubErr
		}
	}

	switch mode {
	case "cache-evicted":
		if hooks.CacheEvictor == nil {
			err := fmt.Errorf("cache-evicted mode requires CacheEvictor hook (in-cluster collector unavailable)")
			caseRes.Error = err.Error()
			samples = append(samples, newOperationSample("pause_resume_evict_"+mode, cRes.SandboxID, 0, "", err))
			return caseRes, samples, err
		}
		if err := hooks.CacheEvictor.EvictOverlayBDCaches(ctx, beforeNode); err != nil {
			caseRes.Error = fmt.Sprintf("evict caches: %v", err)
			samples = append(samples, newOperationSample("pause_resume_evict_"+mode, cRes.SandboxID, 0, "", err))
			return caseRes, samples, err
		}
		caseRes.CacheEvicted = true
	case "cross-node":
		if hooks.NodeIsolator != nil && beforeNode != "" {
			restore, err := hooks.NodeIsolator.IsolateNodeFastlets(ctx, beforeNode)
			if err != nil {
				caseRes.Error = fmt.Sprintf("isolate source node %s: %v", beforeNode, err)
				return caseRes, samples, err
			}
			if restore != nil {
				defer func() {
					rCtx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
					defer cancel()
					_ = restore(rCtx)
				}()
			}
		}
	}

	// Resume sandbox.
	rStart := time.Now()
	rRes, err := client.Resume(ctx, cRes.SandboxID, pollInterval, defaultReadyTimeout)
	if rRes != nil {
		caseRes.ResumeAPIAckMs = rRes.APIAckMs
		caseRes.ResumeFirstPingMs = rRes.FirstPingMs
	}
	if err != nil {
		caseRes.Error = fmt.Sprintf("resume: %v", err)
		samples = append(samples, newOperationSample("resume_"+mode, cRes.SandboxID, caseRes.ResumeFirstPingMs, "", err))
		return caseRes, samples, err
	}

	// Verify node placement for cross-node and warm-settled modes.
	afterNode, _ := client.GetSandboxNode(ctx, cRes.SandboxID)
	caseRes.AfterNode = afterNode
	switch mode {
	case "cross-node":
		if beforeNode == "" || afterNode == "" || beforeNode == afterNode {
			err := fmt.Errorf("cross-node placement assertion failed: before_node=%q after_node=%q", beforeNode, afterNode)
			caseRes.Error = err.Error()
			samples = append(samples, newOperationSample("resume_"+mode, cRes.SandboxID, caseRes.ResumeFirstPingMs, "", err))
			return caseRes, samples, err
		}
		caseRes.CrossNodeVerified = true
	case "warm-settled":
		// Published checkpoints drop hard source-Fastlet affinity to soft affinity; fail the case if
		// placement is unresolved or drifted to another node so remote restores do not skew warm timings.
		if beforeNode == "" || afterNode == "" || beforeNode != afterNode {
			err := fmt.Errorf("warm-settled same-node placement assertion failed: before_node=%q after_node=%q", beforeNode, afterNode)
			caseRes.Error = err.Error()
			samples = append(samples, newOperationSample("resume_"+mode, cRes.SandboxID, caseRes.ResumeFirstPingMs, "", err))
			return caseRes, samples, err
		}
	}

	// Verify disk marker integrity and live in-memory process continuity.
	diskOK, memOK, verifyErr := verifyRestoredState(ctx, client, rRes.Execd, marker)
	caseRes.ResumeFirstExecMs = msSince(rStart)
	caseRes.DiskMarkerVerified = diskOK
	caseRes.MemProcessVerified = memOK
	if verifyErr != nil {
		caseRes.Error = verifyErr.Error()
		samples = append(samples, newOperationSample("resume_"+mode, cRes.SandboxID, caseRes.ResumeFirstExecMs, "", verifyErr))
		return caseRes, samples, verifyErr
	}

	caseRes.Status = "ok"
	samples = append(samples, newOperationSample("resume_"+mode, cRes.SandboxID, caseRes.ResumeFirstPingMs, "", nil))
	return caseRes, samples, nil
}

func (s *pauseResumeSuite) runChainSquash(
	ctx context.Context,
	client *BenchClient,
	rc RunContext,
	templateID, baseImage string,
	limits opensandbox.ResourceLimits,
	pollInterval time.Duration,
	rounds int,
	chainMemoryMiB int,
) (*ChainSquashSummary, []OperationSample, map[string]int) {
	summary := &ChainSquashSummary{
		RoundsConfigured:       rounds,
		DefaultMaxRootfsLayers: defaultMaxRootfsLayers,
		Rounds:                 make([]ChainSquashRoundResult, 0, rounds),
	}
	var samples []OperationSample
	errCounts := make(map[string]int)

	chainLimits := make(opensandbox.ResourceLimits, len(limits))
	for k, v := range limits {
		chainLimits[k] = v
	}
	if chainMemoryMiB > 0 {
		chainLimits["memory"] = fmt.Sprintf("%dMi", chainMemoryMiB)
	}

	cRes, err := client.CreateSandbox(ctx, CreateOptions{
		TemplateID:            templateID,
		Image:                 baseImage,
		ResourceLimits:        chainLimits,
		ReadinessPollInterval: pollInterval,
		SkipFirstExec:         true,
		Metadata: map[string]string{
			"bench-suite":  s.Name(),
			"bench-run-id": rc.RunID,
			"bench-phase":  "chain-squash",
		},
	})
	if cRes != nil && cRes.SandboxID != "" {
		defer client.BestEffortDelete(cRes.SandboxID)
	}
	if err != nil {
		errCode, _, _, _ := ClassifyError(err)
		errCounts[errCode]++
		summary.Rounds = append(summary.Rounds, ChainSquashRoundResult{
			Round:  1,
			Status: "error",
			Error:  fmt.Sprintf("create chain sandbox: %v", err),
		})
		samples = append(samples, newOperationSample("chain_create", "", 0, "", err))
		return summary, samples, errCounts
	}

	baseMarker := fmt.Sprintf("osb-chain-%d", time.Now().UnixNano())
	if err := preparePauseState(ctx, client, cRes.Execd, baseMarker, 0, 0, false); err != nil {
		errCode, _, _, _ := ClassifyError(err)
		errCounts[errCode]++
		summary.Rounds = append(summary.Rounds, ChainSquashRoundResult{
			Round:  1,
			Status: "error",
			Error:  fmt.Sprintf("prepare chain state: %v", err),
		})
		return summary, samples, errCounts
	}

	execd := cRes.Execd
	var pauseTotals []float64

	for round := 1; round <= rounds; round++ {
		if ctx.Err() != nil {
			truncErr := fmt.Errorf("chain squash truncated at round %d/%d: %w", round, rounds, ctx.Err())
			errCode, _, _, _ := ClassifyError(ctx.Err())
			errCounts[errCode]++
			summary.Rounds = append(summary.Rounds, ChainSquashRoundResult{
				Round:  round,
				Status: "error",
				Error:  truncErr.Error(),
			})
			samples = append(samples, newOperationSample(fmt.Sprintf("chain_round_%d", round), cRes.SandboxID, 0, "", truncErr))
			break
		}
		rr := ChainSquashRoundResult{
			Round:  round,
			Status: "error",
		}

		// Touch a new upper-layer file per round so every pause adds an OverlayBD rootfs layer.
		roundMarker := fmt.Sprintf("%s-r%d", baseMarker, round)
		touchCmd := fmt.Sprintf("printf '%%s' '%s' > /tmp/bench-round-%d.dat && sync", roundMarker, round)
		if _, err := client.ExecCommand(ctx, execd, touchCmd); err != nil {
			rr.Error = fmt.Sprintf("write round layer: %v", err)
			errCode, _, _, _ := ClassifyError(err)
			errCounts[errCode]++
			summary.Rounds = append(summary.Rounds, rr)
			break
		}

		pRes, err := client.Pause(ctx, cRes.SandboxID, pollInterval, defaultPauseTimeout)
		if pRes != nil {
			rr.PauseAPIAckMs = pRes.APIAckMs
			rr.PauseTotalMs = pRes.TotalMs
		}
		samples = append(samples, newOperationSample(fmt.Sprintf("chain_pause_r%d", round), cRes.SandboxID, rr.PauseTotalMs, "", err))
		if err != nil {
			rr.Error = fmt.Sprintf("pause round %d: %v", round, err)
			errCode, _, _, _ := ClassifyError(err)
			errCounts[errCode]++
			summary.Rounds = append(summary.Rounds, rr)
			break
		}

		rStart := time.Now()
		rRes, err := client.Resume(ctx, cRes.SandboxID, pollInterval, defaultReadyTimeout)
		if rRes != nil {
			rr.ResumeAPIAckMs = rRes.APIAckMs
			rr.ResumeFirstPingMs = rRes.FirstPingMs
			execd = rRes.Execd
		}
		if err != nil {
			rr.Error = fmt.Sprintf("resume round %d: %v", round, err)
			errCode, _, _, _ := ClassifyError(err)
			errCounts[errCode]++
			samples = append(samples, newOperationSample(fmt.Sprintf("chain_resume_r%d", round), cRes.SandboxID, rr.ResumeFirstPingMs, "", err))
			summary.Rounds = append(summary.Rounds, rr)
			break
		}

		diskOK, memOK, vErr := verifyRestoredState(ctx, client, execd, baseMarker)
		rr.ResumeFirstExecMs = msSince(rStart)
		if vErr == nil {
			vErr = verifyRoundMarker(ctx, client, execd, round, roundMarker)
		}
		rr.StateVerified = diskOK && memOK && vErr == nil
		if vErr != nil {
			rr.Error = fmt.Sprintf("verify round %d: %v", round, vErr)
			errCode, _, _, _ := ClassifyError(vErr)
			errCounts[errCode]++
			samples = append(samples, newOperationSample(fmt.Sprintf("chain_resume_r%d", round), cRes.SandboxID, rr.ResumeFirstExecMs, "", vErr))
			summary.Rounds = append(summary.Rounds, rr)
			break
		}

		rr.Status = "ok"
		summary.RoundsCompleted++
		pauseTotals = append(pauseTotals, rr.PauseTotalMs)
		if rr.PauseTotalMs > summary.MaxPauseMs {
			summary.MaxPauseMs = rr.PauseTotalMs
			summary.MaxPauseRound = round
		}
		samples = append(samples, newOperationSample(fmt.Sprintf("chain_resume_r%d", round), cRes.SandboxID, rr.ResumeFirstPingMs, "", nil))
		summary.Rounds = append(summary.Rounds, rr)
	}

	if len(pauseTotals) > 0 {
		sorted := make([]float64, len(pauseTotals))
		copy(sorted, pauseTotals)
		sort.Float64s(sorted)
		summary.MedianPauseMs = sorted[len(sorted)/2]
		if summary.MedianPauseMs > 0 {
			summary.SquashCliffRatio = summary.MaxPauseMs / summary.MedianPauseMs
		}
	}

	return summary, samples, errCounts
}

func (s *pauseResumeSuite) runConcurrentPause(
	ctx context.Context,
	client *BenchClient,
	rc RunContext,
	templateID, baseImage string,
	limits opensandbox.ResourceLimits,
	pollInterval time.Duration,
	cfg profile.PauseResumeConcurrentSpec,
) (*ConcurrentPauseSummary, []OperationSample, map[string]int) {
	summary := &ConcurrentPauseSummary{
		Concurrency:    cfg.Concurrency,
		DirtyUpperMiB:  cfg.DirtyUpperMiB,
		DirtyMemoryMiB: cfg.DirtyMemoryMiB,
		Incompressible: cfg.Incompressible,
		Sandboxes:      make([]ConcurrentPauseSandboxResult, 0, cfg.Concurrency),
	}
	var samples []OperationSample
	errCounts := make(map[string]int)

	type preparedSbx struct {
		id   string
		node string
	}
	byNode := make(map[string][]preparedSbx)
	var allCreated []string
	defer func() {
		for _, id := range allCreated {
			client.BestEffortDelete(id)
		}
	}()

	var victims []preparedSbx
	maxAttempts := cfg.Concurrency * 3
	if maxAttempts < 4 {
		maxAttempts = 4
	}
	for i := 0; i < maxAttempts; i++ {
		cRes, err := client.CreateSandbox(ctx, CreateOptions{
			TemplateID:            templateID,
			Image:                 baseImage,
			ResourceLimits:        limits,
			ReadinessPollInterval: pollInterval,
			SkipFirstExec:         true,
			Metadata: map[string]string{
				"bench-suite":  s.Name(),
				"bench-run-id": rc.RunID,
				"bench-phase":  "concurrent-pause",
			},
		})
		if cRes != nil && cRes.SandboxID != "" {
			allCreated = append(allCreated, cRes.SandboxID)
		}
		if err != nil {
			errCode, _, _, _ := ClassifyError(err)
			errCounts[errCode]++
			samples = append(samples, newOperationSample("concurrent_pause_create", "", 0, "", err))
			continue
		}
		var node string
		var nodeErr error
		for r := 0; r < 10; r++ {
			node, nodeErr = client.GetSandboxNode(ctx, cRes.SandboxID)
			if nodeErr == nil && node != "" {
				break
			}
			if err := sleepWithContext(ctx, 100*time.Millisecond); err != nil {
				nodeErr = err
				break
			}
		}
		if node == "" {
			if nodeErr == nil {
				nodeErr = fmt.Errorf("sandbox %s node placement unresolved", cRes.SandboxID)
			}
			errCode, _, _, _ := ClassifyError(nodeErr)
			errCounts[errCode]++
			samples = append(samples, newOperationSample("concurrent_pause_node_resolve", cRes.SandboxID, 0, "", nodeErr))
			continue
		}
		marker := fmt.Sprintf("osb-conc-%d-%d", i, time.Now().UnixNano())
		if err := preparePauseState(ctx, client, cRes.Execd, marker, cfg.DirtyUpperMiB, cfg.DirtyMemoryMiB, cfg.Incompressible); err != nil {
			errCode, _, _, _ := ClassifyError(err)
			errCounts[errCode]++
			samples = append(samples, newOperationSample("concurrent_pause_prepare", cRes.SandboxID, 0, "", err))
			continue
		}
		byNode[node] = append(byNode[node], preparedSbx{id: cRes.SandboxID, node: node})
		if len(byNode[node]) >= cfg.Concurrency {
			summary.TargetNode = node
			victims = byNode[node][:cfg.Concurrency]
			break
		}
	}

	if len(victims) < cfg.Concurrency {
		// Fall back to the fullest resolved node bucket if cluster topology or transient errors prevented exact same-node placement.
		for node, list := range byNode {
			if len(list) > len(victims) {
				summary.TargetNode = node
				victims = list
			}
		}
		if len(victims) == 0 {
			summary.Failed = cfg.Concurrency
			summary.Sandboxes = append(summary.Sandboxes, ConcurrentPauseSandboxResult{
				Status: "error",
				Error:  fmt.Sprintf("failed to prepare any concurrent pause victims across %d attempts", maxAttempts),
			})
			return summary, samples, errCounts
		}
		summary.SameNodeFallback = true
	}

	results := make([]ConcurrentPauseSandboxResult, len(victims))
	concSamples := make([]OperationSample, len(victims))
	var wg sync.WaitGroup
	tWall := time.Now()
	for i, v := range victims {
		wg.Add(1)
		go func(idx int, target preparedSbx) {
			defer wg.Done()
			pRes, err := client.Pause(ctx, target.id, pollInterval, defaultPauseTimeout)
			res := ConcurrentPauseSandboxResult{
				SandboxID: target.id,
				Node:      target.node,
				Status:    "ok",
			}
			if pRes != nil {
				res.PauseAPIAckMs = pRes.APIAckMs
				res.PauseTotalMs = pRes.TotalMs
			}
			if err != nil {
				res.Status = "error"
				res.Error = err.Error()
			}
			results[idx] = res
			concSamples[idx] = newOperationSample("concurrent_pause", target.id, res.PauseAPIAckMs, "", err)
		}(i, v)
	}
	wg.Wait()
	summary.WallMs = msSince(tWall)

	var ackMs, totalMs []float64
	for i, r := range results {
		summary.Sandboxes = append(summary.Sandboxes, r)
		samples = append(samples, concSamples[i])
		if r.Status == "ok" {
			summary.Succeeded++
			ackMs = append(ackMs, r.PauseAPIAckMs)
			totalMs = append(totalMs, r.PauseTotalMs)
		} else {
			summary.Failed++
			errCounts["concurrent_pause_error"]++
		}
	}
	if len(ackMs) > 0 {
		dAck := report.ComputeLatencyDist(ackMs)
		dTot := report.ComputeLatencyDist(totalMs)
		summary.PauseAckP50Ms = dAck.P50Ms
		summary.PauseAckP99Ms = dAck.P99Ms
		summary.PauseTotalP50Ms = dTot.P50Ms
		summary.PauseTotalP99Ms = dTot.P99Ms
	}
	return summary, samples, errCounts
}

func (s *pauseResumeSuite) runRapidImmediateLoop(
	ctx context.Context,
	client *BenchClient,
	rc RunContext,
	templateID, baseImage string,
	limits opensandbox.ResourceLimits,
	pollInterval time.Duration,
	spec profile.PauseResumeRapidLoopSpec,
) (*RapidImmediateLoopSummary, []OperationSample, map[string]int) {
	summary := &RapidImmediateLoopSummary{
		RoundsConfigured:      spec.Rounds,
		SameNodeAllRounds:     true,
		InitialDirtyUpperMiB:  spec.InitialDirtyUpperMiB,
		DeltaDirtyUpperMiB:    spec.DeltaDirtyUpperMiB,
		InitialDirtyMemoryMiB: spec.InitialDirtyMemoryMiB,
		DeltaDirtyMemoryMiB:   spec.DeltaDirtyMemoryMiB,
		Incompressible:        spec.Incompressible,
	}
	var samples []OperationSample
	errCounts := make(map[string]int)

	cRes, err := client.CreateSandbox(ctx, CreateOptions{
		TemplateID:            templateID,
		Image:                 baseImage,
		ResourceLimits:        limits,
		ReadinessPollInterval: pollInterval,
		Metadata: map[string]string{
			"bench-suite": "pause-resume",
			"bench-run":   rc.RunID,
			"bench-mode":  "rapid-immediate-loop",
		},
	})
	// CreateSandbox can return a populated ID together with an error (readiness polling or
	// first-exec failure); register cleanup before the error check so the sandbox is not left
	// alive until its TTL expires, polluting subsequent cases and the leak audit.
	if cRes != nil && cRes.SandboxID != "" {
		summary.SandboxID = cRes.SandboxID
		defer client.BestEffortDelete(cRes.SandboxID)
	}
	if err != nil {
		errCode, _, _, _ := ClassifyError(err)
		errCounts[errCode]++
		summary.SameNodeAllRounds = false
		summary.Rounds = append(summary.Rounds, RapidImmediateRoundResult{
			Round:  1,
			Status: "error",
			Error:  fmt.Sprintf("create sandbox: %v", err),
		})
		return summary, samples, errCounts
	}

	initialNode, _ := client.GetSandboxNode(ctx, cRes.SandboxID)
	summary.InitialNode = initialNode

	baseMarker := fmt.Sprintf("osb-rapid-loop-%d", time.Now().UnixNano())
	if err := preparePauseState(ctx, client, cRes.Execd, baseMarker, spec.InitialDirtyUpperMiB, spec.InitialDirtyMemoryMiB, spec.Incompressible); err != nil {
		errCode, _, _, _ := ClassifyError(err)
		errCounts[errCode]++
		summary.SameNodeAllRounds = false
		summary.Rounds = append(summary.Rounds, RapidImmediateRoundResult{
			Round:  1,
			Status: "error",
			Error:  fmt.Sprintf("prepare initial state: %v", err),
		})
		return summary, samples, errCounts
	}

	execd := cRes.Execd
	var subPauseAckMs, resumePingMs []float64
	// Markers (and live memory processes) written by each completed round; verified
	// cumulatively after every resume so an intermediate-delta loss is detected, not just
	// the newest round's state.
	var completedRounds []struct {
		round  int
		marker string
		hasMem bool
	}

	for round := 1; round <= spec.Rounds; round++ {
		rr := RapidImmediateRoundResult{Round: round, Status: "error"}
		roundMarker := fmt.Sprintf("rapid-r%d-%d", round, time.Now().UnixNano())

		if round > 1 {
			var deltaCmd string
			switch {
			case spec.DeltaDirtyUpperMiB > 0 && spec.Incompressible:
				deltaCmd = fmt.Sprintf(
					"printf '%%s' '%s' > /tmp/bench-round-%d.dat && dd if=/dev/urandom of=/tmp/bench-rapid-delta-%d.bin bs=1M count=%d status=none && sync",
					roundMarker, round, round, spec.DeltaDirtyUpperMiB,
				)
			case spec.DeltaDirtyUpperMiB > 0:
				deltaCmd = fmt.Sprintf(
					"printf '%%s' '%s' > /tmp/bench-round-%d.dat && dd if=/dev/zero bs=1M count=%d 2>/dev/null | tr '\\0' 'X' > /tmp/bench-rapid-delta-%d.bin && sync",
					roundMarker, round, spec.DeltaDirtyUpperMiB, round,
				)
			default:
				deltaCmd = fmt.Sprintf("printf '%%s' '%s' > /tmp/bench-round-%d.dat && sync", roundMarker, round)
			}
			if _, wErr := client.ExecCommandWithRetry(ctx, execd, deltaCmd, postResumeExecMaxAttempts, postResumeExecRetryBackoff); wErr != nil {
				rr.Error = fmt.Sprintf("round %d delta write: %v", round, wErr)
				summary.SameNodeAllRounds = false
				summary.Rounds = append(summary.Rounds, rr)
				errCounts["rapid_loop_write_error"]++
				break
			}
			if spec.DeltaDirtyMemoryMiB > 0 {
				bgCmd := fmt.Sprintf(
					"BENCH_RAPID_ROUND=%s python3 -c 'import os, time; bufs = [os.urandom(1024*1024) for _ in range(%d)]; open(\"/tmp/bench-rapid-mem-%d.pid\", \"w\").write(str(os.getpid())); time.sleep(3600)'",
					roundMarker, spec.DeltaDirtyMemoryMiB, round,
				)
				if _, mErr := client.ExecBackground(ctx, execd, bgCmd); mErr != nil {
					rr.Error = fmt.Sprintf("round %d delta mem start: %v", round, mErr)
					summary.SameNodeAllRounds = false
					summary.Rounds = append(summary.Rounds, rr)
					errCounts["rapid_loop_mem_error"]++
					break
				}
				waitCmd := fmt.Sprintf(
					"i=0; while [ ! -s /tmp/bench-rapid-mem-%d.pid ] && [ $i -lt 300 ]; do sleep 0.1; i=$((i+1)); done; test -s /tmp/bench-rapid-mem-%d.pid",
					round, round,
				)
				if _, wErr := client.ExecCommand(ctx, execd, waitCmd); wErr != nil {
					rr.Error = fmt.Sprintf("round %d delta mem pid wait: %v", round, wErr)
					summary.SameNodeAllRounds = false
					summary.Rounds = append(summary.Rounds, rr)
					errCounts["rapid_loop_mem_error"]++
					break
				}
			}
			completedRounds = append(completedRounds, struct {
				round  int
				marker string
				hasMem bool
			}{round, roundMarker, spec.DeltaDirtyMemoryMiB > 0})
		}

		// PauseImmediate returns as soon as Pause enters Publishing/LocalConsumable without waiting for Published.
		pRes, pErr := client.PauseImmediate(ctx, cRes.SandboxID)
		if pRes != nil {
			rr.PauseAPIAckMs = pRes.APIAckMs
			rr.PauseTotalMs = pRes.TotalMs
		}
		samples = append(samples, newOperationSample("pause_rapid_immediate", cRes.SandboxID, rr.PauseAPIAckMs, "", pErr))
		if pErr != nil {
			rr.Error = fmt.Sprintf("round %d pause: %v", round, pErr)
			summary.SameNodeAllRounds = false
			summary.Rounds = append(summary.Rounds, rr)
			errCode, _, _, _ := ClassifyError(pErr)
			errCounts[errCode]++
			break
		}

		// Immediately resume on the same host while background OCI upload is still in flight.
		rStart := time.Now()
		rRes, rErr := client.Resume(ctx, cRes.SandboxID, pollInterval, defaultReadyTimeout)
		if rRes != nil {
			rr.ResumeAPIAckMs = rRes.APIAckMs
			rr.ResumeFirstPingMs = rRes.FirstPingMs
			execd = rRes.Execd
		}
		samples = append(samples, newOperationSample("resume_rapid_immediate", cRes.SandboxID, rr.ResumeFirstPingMs, "", rErr))
		if rErr != nil {
			rr.Error = fmt.Sprintf("round %d resume: %v", round, rErr)
			summary.SameNodeAllRounds = false
			summary.Rounds = append(summary.Rounds, rr)
			errCode, _, _, _ := ClassifyError(rErr)
			errCounts[errCode]++
			break
		}

		afterNode, _ := client.GetSandboxNode(ctx, cRes.SandboxID)
		rr.Node = afterNode
		rr.SameNode = initialNode != "" && afterNode == initialNode
		if !rr.SameNode {
			// Same-host placement is this scenario's core invariant; an unresolved or
			// mismatched node makes the round's same-host latency numbers untrustworthy.
			summary.SameNodeAllRounds = false
			rr.Error = fmt.Sprintf("round %d same-node check failed: initial node %q, post-resume node %q", round, initialNode, afterNode)
			summary.Rounds = append(summary.Rounds, rr)
			errCounts["rapid_loop_same_node_error"]++
			break
		}

		diskOK, memOK, vErr := verifyRestoredState(ctx, client, execd, baseMarker)
		if vErr == nil {
			for _, e := range completedRounds {
				if mErr := verifyRoundMarker(ctx, client, execd, e.round, e.marker); mErr != nil {
					diskOK = false
					vErr = mErr
					break
				}
			}
		}
		if vErr == nil && spec.DeltaDirtyMemoryMiB > 0 {
			for _, e := range completedRounds {
				if !e.hasMem {
					continue
				}
				checkMemCmd := fmt.Sprintf(
					"PID=$(cat /tmp/bench-rapid-mem-%d.pid 2>/dev/null); test -n \"$PID\" && kill -0 \"$PID\" 2>/dev/null && tr '\\0' '\\n' < /proc/\"$PID\"/environ 2>/dev/null | grep -qx 'BENCH_RAPID_ROUND=%s'",
					e.round, e.marker,
				)
				if _, mErr := client.ExecCommandWithRetry(ctx, execd, checkMemCmd, postResumeExecMaxAttempts, postResumeExecRetryBackoff); mErr != nil {
					memOK = false
					vErr = fmt.Errorf("round %d delta memory process not alive: %w", e.round, mErr)
					break
				}
			}
		}
		rr.ResumeFirstExecMs = msSince(rStart)
		rr.DiskMarkerVerified = diskOK
		rr.MemProcessVerified = memOK
		if vErr != nil {
			rr.Error = fmt.Sprintf("round %d verify: %v", round, vErr)
			summary.Rounds = append(summary.Rounds, rr)
			errCounts["rapid_loop_verify_error"]++
			break
		}

		rr.Status = "ok"
		summary.RoundsCompleted++
		summary.Rounds = append(summary.Rounds, rr)
		if round == 1 {
			summary.Round1PauseAckMs = rr.PauseAPIAckMs
		} else {
			subPauseAckMs = append(subPauseAckMs, rr.PauseAPIAckMs)
		}
		resumePingMs = append(resumePingMs, rr.ResumeFirstPingMs)
	}

	if len(subPauseAckMs) > 0 {
		dSub := report.ComputeLatencyDist(subPauseAckMs)
		summary.SubsequentPauseAckP50Ms = dSub.P50Ms
		summary.SubsequentPauseAckMaxMs = dSub.MaxMs
	}
	if len(resumePingMs) > 0 {
		dRes := report.ComputeLatencyDist(resumePingMs)
		summary.ResumePingP50Ms = dRes.P50Ms
		summary.ResumePingP99Ms = dRes.P99Ms
	}
	return summary, samples, errCounts
}

func preparePauseState(ctx context.Context, client *BenchClient, execd *opensandbox.ExecdClient, marker string, dirtyMiB, dirtyMemMiB int, incompressible bool) error {
	var cmd string
	switch {
	case dirtyMiB > 0 && incompressible:
		cmd = fmt.Sprintf(
			"printf '%%s' '%s' > /tmp/bench-disk-marker && dd if=/dev/urandom of=/tmp/bench-dirty.bin bs=1M count=%d status=none && sync",
			marker, dirtyMiB,
		)
	case dirtyMiB > 0:
		cmd = fmt.Sprintf(
			"printf '%%s' '%s' > /tmp/bench-disk-marker && dd if=/dev/zero bs=1M count=%d 2>/dev/null | tr '\\0' 'X' > /tmp/bench-dirty.bin && sync",
			marker, dirtyMiB,
		)
	default:
		cmd = fmt.Sprintf("printf '%%s' '%s' > /tmp/bench-disk-marker && sync", marker)
	}
	if _, err := client.ExecCommand(ctx, execd, cmd); err != nil {
		return fmt.Errorf("write disk marker: %w", err)
	}

	// Start a live in-memory marker process whose PID and environment survive Full pause/resume.
	// When dirtyMemMiB > 0, allocate fresh per-MiB random guest RAM before writing /tmp/bench-mem.pid so
	// Firecracker's memory snapshot captures full-entropy dirty pages instead of sparse zero holes or
	// periodic copies.
	var bgCmd string
	if dirtyMemMiB > 0 {
		bgCmd = fmt.Sprintf(
			"BENCH_MEM_MARKER=%s python3 -c 'import os, time; bufs = [os.urandom(1024*1024) for _ in range(%d)]; open(\"/tmp/bench-mem.pid\", \"w\").write(str(os.getpid())); time.sleep(3600)'",
			marker, dirtyMemMiB,
		)
	} else {
		bgCmd = fmt.Sprintf("sh -c 'echo $$ > /tmp/bench-mem.pid; export BENCH_MEM_MARKER=%s; exec sleep 3600'", marker)
	}
	if _, err := client.ExecBackground(ctx, execd, bgCmd); err != nil {
		return fmt.Errorf("start memory marker process: %w", err)
	}
	// Wait for the background process to finish allocating and write /tmp/bench-mem.pid before Pause() snapshots the VM.
	waitPidCmd := "i=0; while [ ! -s /tmp/bench-mem.pid ] && [ $i -lt 300 ]; do sleep 0.1; i=$((i+1)); done; test -s /tmp/bench-mem.pid"
	if _, err := client.ExecCommand(ctx, execd, waitPidCmd); err != nil {
		return fmt.Errorf("wait for memory marker pid file: %w", err)
	}
	return nil
}

func verifyRoundMarker(ctx context.Context, client *BenchClient, execd *opensandbox.ExecdClient, round int, expected string) error {
	cmd := fmt.Sprintf("cat /tmp/bench-round-%d.dat", round)
	res, err := client.ExecCommandWithRetry(ctx, execd, cmd, postResumeExecMaxAttempts, postResumeExecRetryBackoff)
	if err != nil {
		return fmt.Errorf("read round %d marker: %w", round, err)
	}
	got := strings.TrimSpace(res.Stdout)
	if got != expected {
		return fmt.Errorf("round %d marker mismatch: got %q, want %q", round, got, expected)
	}
	return nil
}

func verifyRestoredState(ctx context.Context, client *BenchClient, execd *opensandbox.ExecdClient, marker string) (diskOK, memOK bool, err error) {
	verifyCmd := fmt.Sprintf(
		"DISK=$(cat /tmp/bench-disk-marker 2>/dev/null); "+
			"PID=$(cat /tmp/bench-mem.pid 2>/dev/null); "+
			"MEM_ALIVE=no; "+
			"if [ -n \"$PID\" ] && kill -0 \"$PID\" 2>/dev/null; then "+
			"  if tr '\\0' '\\n' < /proc/\"$PID\"/environ 2>/dev/null | grep -qx 'BENCH_MEM_MARKER=%s'; then MEM_ALIVE=yes; fi; "+
			"fi; "+
			"echo \"DISK=$DISK MEM=$MEM_ALIVE\"",
		marker,
	)
	res, execErr := client.ExecCommandWithRetry(ctx, execd, verifyCmd, postResumeExecMaxAttempts, postResumeExecRetryBackoff)
	if execErr != nil {
		return false, false, fmt.Errorf("verify restored state exec: %w", execErr)
	}

	out := strings.TrimSpace(res.Stdout)
	diskOK = strings.Contains(out, "DISK="+marker)
	memOK = strings.Contains(out, "MEM=yes")
	if !diskOK || !memOK {
		return diskOK, memOK, fmt.Errorf("state continuity verification failed (disk_ok=%v mem_ok=%v output=%q)", diskOK, memOK, out)
	}
	return true, true, nil
}
