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
	softReclaimDefaultBudgetMiB = 12288
	softReclaimOvercommitMem    = 4.0
	softReclaimTargetUtilRatio  = 0.96
	softReclaimBaseOverheadMiB  = 80
	softReclaimCreateBatchSize  = 4
	softReclaimBatchSize        = 2
	softReclaimColdCacheMiB     = 1024
	softReclaimMaxColdCacheMiB  = 1536
	softReclaimResidentAnonMiB  = 200
	softReclaimQuietHoldS       = 25
	softReclaimAdmissionProbes  = 4
	softReclaimWakeSamples      = 4
	softReclaimWakeRegrowthMiB  = 256
	softReclaimSandboxTimeoutS  = 1800
	softReclaimWorkloadDir      = "/var/tmp/reclaim-bench"
)

// SoftReclaimCohortResult captures A/B measurements for one cohort ("baseline" or "reclaim").
type SoftReclaimCohortResult struct {
	Mode                     string              `json:"mode"`
	NodeName                 string              `json:"node_name"`
	KernelVersion            string              `json:"kernel_version,omitempty"`
	FastletImage             string              `json:"fastlet_image,omitempty"`
	MemoryBasis              string              `json:"memory_basis,omitempty"`
	BudgetMiB                int                 `json:"budget_mib"`
	FleetPrepared            int                 `json:"fleet_prepared"`
	FleetTarget              int                 `json:"fleet_target"`
	MetricsPresent           bool                `json:"metrics_present"`
	AdmissionBlockedAtSettle bool                `json:"admission_blocked_at_settle"`
	PeakMemMiB               float64             `json:"peak_mem_mib"`
	PeakUtilPct              float64             `json:"peak_util_pct"`
	SettledMemMiB            float64             `json:"settled_mem_mib"`
	SettledUtilPct           float64             `json:"settled_util_pct"`
	PeakBalloonMiB           float64             `json:"peak_balloon_mib"`
	ReclaimedBalloonMiB      float64             `json:"reclaimed_balloon_mib"`
	ReclaimedCgroupMiB       float64             `json:"reclaimed_cgroup_mib"`
	AdmissionAttempted       int                 `json:"admission_attempted"`
	AdmissionSucceeded       int                 `json:"admission_succeeded"`
	Admission429             int                 `json:"admission_429"`
	WakeFirstPing            *report.LatencyDist `json:"wake_first_ping,omitempty"`
	WakeFirstExec            *report.LatencyDist `json:"wake_first_exec,omitempty"`
	DeflateConvergenceMs     *float64            `json:"deflate_convergence_ms,omitempty"`
	RegrowthFailed           int                 `json:"regrowth_failed"`
	PauseSucceeded           bool                `json:"pause_succeeded"`
	PauseTotalMs             float64             `json:"pause_total_ms,omitempty"`
	FullSnapSucceeded        bool                `json:"full_snapshot_succeeded"`
	FullSnapAPIAckMs         float64             `json:"full_snapshot_api_ack_ms,omitempty"`
	GuestOOMDelta            int64               `json:"guest_oom_delta"`
	HostOOMDelta             int64               `json:"host_oom_delta"`
	WaitDeflateTimeouts      int64               `json:"wait_deflate_timeouts"`
	Warnings                 []string            `json:"warnings,omitempty"`
	FailureReasons           []string            `json:"failure_reasons,omitempty"`
}

// SoftReclaimABDelta summarizes reclaim vs. baseline deltas when both cohorts run.
type SoftReclaimABDelta struct {
	SettledMemSavedMiB     float64 `json:"settled_mem_saved_mib"`
	SettledMemReductionPct float64 `json:"settled_mem_reduction_pct"`
	Admission429Delta      int     `json:"admission_429_delta"`
	WakePingP99DeltaMs     float64 `json:"wake_ping_p99_delta_ms,omitempty"`
	WakeExecP99DeltaMs     float64 `json:"wake_exec_p99_delta_ms,omitempty"`
	PauseTotalDeltaMs      float64 `json:"pause_total_delta_ms,omitempty"`
	FullSnapAckDeltaMs     float64 `json:"full_snapshot_ack_delta_ms,omitempty"`
}

// SoftMemoryReclaimSuite benchmarks experimental L1 soft memory reclamation (fast-sandbox#341/#344/#458)
// using temporary bounded-budget ResourceAware SandboxPools pinned to the same Firecracker node.
type SoftMemoryReclaimSuite struct{ cfg suiteConfig }

func NewSoftMemoryReclaimSuite(opts ...SuiteOption) *SoftMemoryReclaimSuite {
	s := &SoftMemoryReclaimSuite{}
	for _, opt := range opts {
		opt(&s.cfg)
	}
	return s
}

func (s *SoftMemoryReclaimSuite) Name() string { return "soft-memory-reclaim" }
func (s *SoftMemoryReclaimSuite) Description() string {
	return "Opt-in A/B benchmark for experimental L1 soft memory reclamation on ResourceAware Firecracker pools (cold page-cache shaving, 429 avoidance, wake latency, inflated pause/snapshot)"
}
func (s *SoftMemoryReclaimSuite) SupportedRuntimes() []string {
	return []string{profile.RuntimeFastSandboxOverlayBD}
}
func (s *SoftMemoryReclaimSuite) OptIn() bool { return true }

type reclaimSandbox struct {
	id, marker string
	execd      *opensandbox.ExecdClient
}

func (s *SoftMemoryReclaimSuite) Run(ctx context.Context, rc RunContext) (*report.SuiteResult, []OperationSample, error) {
	startedAt := time.Now().UTC()
	hooks := resolveHooks(ctx, s.cfg)
	if hooks.SoftReclaimOps == nil {
		return nil, nil, fmt.Errorf("soft-memory-reclaim requires in-cluster Kubernetes access (SoftReclaimOps hook unavailable)")
	}
	client := NewBenchClient(rc.SDKConfig, WithClientHooks(hooks), WithClientLogger(rc.Logger))
	templateID, err := client.ResolveTemplateID(ctx, rc.Profile)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve template id: %w", err)
	}

	modes, budgetMiB, fleetOverride, quietHoldS := []string{"baseline", "reclaim"}, softReclaimDefaultBudgetMiB, 0, softReclaimQuietHoldS
	vcpus, memMiB, baseImage, fastletImage := 2, 4096, "python:3.12-bookworm", ""
	if rc.Profile != nil {
		if rc.Profile.Stack.Template.VCPUs > 0 {
			vcpus = rc.Profile.Stack.Template.VCPUs
		}
		if rc.Profile.Stack.Template.MemoryMiB > 0 {
			memMiB = rc.Profile.Stack.Template.MemoryMiB
		}
		if strings.TrimSpace(rc.Profile.Stack.Template.BaseImage) != "" {
			baseImage = rc.Profile.Stack.Template.BaseImage
		}
		if sr := rc.Profile.Suites.SoftMemoryReclaim; sr != nil {
			if len(sr.Modes) > 0 {
				modes = sr.Modes
			}
			if sr.TargetBudgetMiB > 0 {
				budgetMiB = sr.TargetBudgetMiB
			}
			fleetOverride = sr.FleetSize
			if sr.QuietHoldSeconds > 0 {
				quietHoldS = sr.QuietHoldSeconds
			}
			fastletImage = strings.TrimSpace(sr.FastletImage)
		}
	}

	if hooks.MetricsSnapshotter != nil {
		_ = hooks.MetricsSnapshotter.BeforeSuite(ctx, s.Name())
	}

	// Isolate one Firecracker node once for the entire A/B run so baseline and reclaim share the
	// same clean node without evicting and rebuilding the primary Fastlet twice.
	pinnedNode, restoreNode, err := hooks.SoftReclaimOps.PrepareNode(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("prepare target node for soft-memory-reclaim: %w", err)
	}
	restored := false
	restoreTarget := func() error {
		if restored || restoreNode == nil {
			return nil
		}
		if rErr := restoreNode(context.Background()); rErr != nil {
			return rErr
		}
		restored = true
		return nil
	}
	defer func() { _ = restoreTarget() }()

	rec := newScaleRecorder()
	var (
		cohorts               []SoftReclaimCohortResult
		effectiveFastletImage string
		memoryBasis           string
		hasFailure            bool
		reclaimPromDeltas     map[string]float64
	)
	for _, mode := range modes {
		if ctx.Err() != nil {
			break
		}
		cr, cohortPromDeltas, runErr := s.runCohort(
			ctx, rc, client, hooks, mode, templateID, baseImage, fastletImage,
			vcpus, memMiB, budgetMiB, fleetOverride, quietHoldS, pinnedNode, rec,
		)
		if effectiveFastletImage == "" && cr.FastletImage != "" {
			effectiveFastletImage = cr.FastletImage
		}
		if memoryBasis == "" && cr.MemoryBasis != "" {
			memoryBasis = cr.MemoryBasis
		}
		if len(cohortPromDeltas) > 0 {
			if reclaimPromDeltas == nil {
				reclaimPromDeltas = make(map[string]float64, len(cohortPromDeltas))
			}
			for k, v := range cohortPromDeltas {
				reclaimPromDeltas[k] = v
			}
		}
		if runErr != nil {
			cr.FailureReasons = append(cr.FailureReasons, runErr.Error())
		}
		if len(cr.FailureReasons) > 0 {
			hasFailure = true
		}
		cohorts = append(cohorts, cr)
	}
	// Restore the primary Fastlet before AfterSuite so post-suite telemetry scrapes a 2/2 pool.
	// Retry once on transient errors and fail the suite if restoration still fails.
	var restoreErr error
	if rErr := restoreTarget(); rErr != nil {
		if retryErr := restoreTarget(); retryErr != nil {
			restoreErr = retryErr
			hasFailure = true
			rec.recordOp(newOperationSample("soft_reclaim_restore_node", pinnedNode, 0, "", retryErr))
		}
	}

	status := "passed"
	if len(cohorts) == 0 || hasFailure || ctx.Err() != nil {
		status = "failed"
	}
	latencies := make(map[string]report.LatencyDist, len(rec.latencies))
	for k, vals := range rec.latencies {
		if len(vals) > 0 {
			latencies[k] = report.ComputeLatencyDist(vals)
		}
	}
	dur := time.Since(startedAt).Seconds()
	rps := 0.0
	if dur > 0 && rec.totalOps > 0 {
		rps = float64(rec.totalOps) / dur
	}

	extra := map[string]any{
		"template_id":   templateID,
		"pinned_node":   pinnedNode,
		"cohorts":       cohorts,
		"ab_comparison": buildABDelta(cohorts),
	}
	if restoreErr != nil {
		extra["restore_error"] = restoreErr.Error()
	}
	if effectiveFastletImage != "" {
		extra["fastlet_image"] = effectiveFastletImage
	}
	if memoryBasis != "" {
		extra["memory_basis"] = memoryBasis
	}
	res := &report.SuiteResult{
		Name: s.Name(), Status: status, StartedAt: startedAt, DurationSeconds: dur, ThroughputRPS: rps,
		TotalOps: rec.totalOps, SucceededOps: rec.succeededOps, FailedOps: rec.failedOps,
		PendingFallbackOps: rec.pendingFallback, Errors: rec.errors, ErrorsByOperation: rec.errorsByOp,
		ErrorSamples: rec.errorSamples, Latencies: latencies,
		PromMetricDeltas: reclaimPromDeltas,
		Extra:            extra,
	}
	if hooks.MetricsSnapshotter != nil {
		if obd, prom, err := hooks.MetricsSnapshotter.AfterSuite(ctx, s.Name()); err == nil {
			res.OverlayBDMetrics = obd
			if len(prom) > 0 {
				if res.PromMetricDeltas == nil {
					res.PromMetricDeltas = prom
				} else {
					for k, v := range prom {
						if _, exists := res.PromMetricDeltas[k]; !exists {
							res.PromMetricDeltas[k] = v
						}
					}
				}
			}
		}
	}
	return res, rec.samples, nil
}

func (s *SoftMemoryReclaimSuite) runCohort(
	ctx context.Context, rc RunContext, client *BenchClient, hooks BenchHooks,
	mode, templateID, baseImage, fastletImage string,
	vcpus, memMiB, budgetMiB, fleetOverride, quietHoldS int,
	pinnedNode string, rec *scaleRecorder,
) (res SoftReclaimCohortResult, promDeltas map[string]float64, retErr error) {
	enableReclaim := mode == "reclaim"
	res = SoftReclaimCohortResult{Mode: mode}

	minSlots := 4 + softReclaimAdmissionProbes
	if fleetOverride > 0 {
		minSlots = max(minSlots, fleetOverride+softReclaimAdmissionProbes)
	}
	poolInfo, cleanupPool, err := hooks.SoftReclaimOps.CreateTempPool(ctx, SoftReclaimPoolConfig{
		Mode: mode, EnableSoftReclaim: enableReclaim, TargetBudgetMiB: budgetMiB, MinSlots: minSlots,
		TemplateVCPUs: vcpus, TemplateMemoryMiB: memMiB, OvercommitMemoryRatio: softReclaimOvercommitMem,
		FastletImage: fastletImage, TargetNode: pinnedNode,
	})
	if err != nil {
		return res, nil, err
	}
	res.NodeName, res.KernelVersion, res.FastletImage, res.BudgetMiB = poolInfo.NodeName, poolInfo.KernelVersion, poolInfo.FastletImage, poolInfo.BudgetMiB

	actualMemMiB := memMiB
	if poolInfo.SandboxMemoryMiB > 0 {
		actualMemMiB = poolInfo.SandboxMemoryMiB
	}
	actualBudgetMiB := budgetMiB
	if poolInfo.BudgetMiB > 0 {
		actualBudgetMiB = poolInfo.BudgetMiB
	}
	maxColdMiB := min(softReclaimMaxColdCacheMiB, max(128, int(float64(actualMemMiB)*0.45)))
	anonMiB := min(softReclaimResidentAnonMiB, int(float64(actualMemMiB)*0.20))
	regrowthMiB := min(softReclaimWakeRegrowthMiB, int(float64(actualMemMiB)*0.20))
	fleetSize := fleetOverride
	if fleetSize <= 0 {
		initCold := min(softReclaimColdCacheMiB, maxColdMiB)
		fleetSize = max(4, int(math.Ceil((softReclaimTargetUtilRatio*float64(actualBudgetMiB))/float64(max(256, initCold+anonMiB+softReclaimBaseOverheadMiB)))))
		if capFleet := poolInfo.MaxSlots - softReclaimAdmissionProbes; capFleet >= 4 && fleetSize > capFleet {
			fleetSize = capFleet
		}
	}
	targetPerVM := int(math.Round((softReclaimTargetUtilRatio * float64(actualBudgetMiB)) / float64(fleetSize)))
	coldMiB := min(maxColdMiB, max(128, targetPerVM-anonMiB-softReclaimBaseOverheadMiB))
	res.FleetTarget = fleetSize

	var (
		createdMu  sync.Mutex
		createdIDs []string
	)
	defer func() {
		createdMu.Lock()
		ids := append([]string(nil), createdIDs...)
		createdMu.Unlock()
		if len(ids) > 0 {
			deleteSandboxesBestEffort(client, ids, 8)
		}
		if cleanupPool != nil {
			if cleanErr := cleanupPool(context.Background()); cleanErr != nil {
				rec.recordOp(newOperationSample("soft_reclaim_cleanup_pool_"+mode, poolInfo.PoolName, 0, "", cleanErr))
				if retErr == nil {
					retErr = fmt.Errorf("cleanup temp pool %s: %w", poolInfo.PoolName, cleanErr)
				} else {
					res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("cleanup temp pool %s: %v", poolInfo.PoolName, cleanErr))
				}
			}
		}
		if hooks.ActiveSandboxReporter != nil {
			hooks.ActiveSandboxReporter(0)
		}
	}()

	scrape := func(c context.Context, includeEffectiveMem bool) *SoftReclaimMetrics {
		sCtx, cancel := context.WithTimeout(c, 5*time.Second)
		defer cancel()
		snap, err := hooks.SoftReclaimOps.ScrapeFastlet(sCtx, poolInfo.Namespace, poolInfo.FastletPodName, includeEffectiveMem)
		if err != nil {
			return nil
		}
		return snap
	}
	scrapeFull := func(c context.Context) *SoftReclaimMetrics { return scrape(c, true) }
	scrapeProm := func(c context.Context) *SoftReclaimMetrics { return scrape(c, false) }

	var startSnap *SoftReclaimMetrics
	for dl := time.Now().Add(15 * time.Second); time.Now().Before(dl) && ctx.Err() == nil; {
		if startSnap = scrapeFull(ctx); startSnap != nil {
			break
		}
		_ = sleepWithContext(ctx, 500*time.Millisecond)
	}
	_ = sleepWithContext(ctx, 2*time.Second) // allow initial FastPath heartbeat ingestion

	var (
		tsMu   sync.Mutex
		series []SoftReclaimMetrics
	)
	if startSnap != nil {
		series = append(series, *startSnap)
	}
	samplerCtx, stopSampler := context.WithCancel(ctx)
	var samplerWG sync.WaitGroup
	samplerWG.Add(1)
	go func() {
		defer samplerWG.Done()
		tk := time.NewTicker(2 * time.Second)
		defer tk.Stop()
		for {
			select {
			case <-samplerCtx.Done():
				return
			case <-tk.C:
				if snap := scrapeFull(samplerCtx); snap != nil {
					tsMu.Lock()
					series = append(series, *snap)
					tsMu.Unlock()
				}
			}
		}
	}()

	// Phase 1a: Create all idle fleet sandboxes first so baseline never hits 429 mid-creation
	// and both cohorts start with identical fleet counts.
	createdSlots := make([]*reclaimSandbox, fleetSize)
	for startIdx := 0; startIdx < fleetSize && ctx.Err() == nil; startIdx += softReclaimCreateBatchSize {
		var wg sync.WaitGroup
		for i := startIdx; i < min(startIdx+softReclaimCreateBatchSize, fleetSize); i++ {
			idx := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				opts := CreateOptions{
					TemplateID: templateID, Image: baseImage, TimeoutSeconds: softReclaimSandboxTimeoutS,
					Extensions: map[string]string{"poolRef": poolInfo.PoolName}, SkipFirstExec: true,
				}
				var (
					cr   *CreateResult
					cErr error
				)
				attempts := 1
				if idx < softReclaimCreateBatchSize {
					attempts = 4 // tolerate first-heartbeat propagation on brand-new temp pool
				}
				for a := 0; a < attempts; a++ {
					cr, cErr = client.CreateSandbox(ctx, opts)
					// Always register any created SandboxID so partial failures (e.g. CR created
					// but /ping timed out) are cleaned up before deleting the temp pool.
					if cr != nil && cr.SandboxID != "" {
						createdMu.Lock()
						createdIDs = append(createdIDs, cr.SandboxID)
						createdMu.Unlock()
					}
					if cErr == nil || a+1 == attempts || sleepWithContext(ctx, 2*time.Second) != nil {
						break
					}
				}
				sbID, ackMs, ackState := "", 0.0, ""
				if cr != nil {
					sbID, ackMs, ackState = cr.SandboxID, cr.APIAckMs, cr.AckState
				}
				rec.recordOp(newOperationSample("soft_reclaim_create_"+mode, sbID, ackMs, ackState, cErr))
				if cErr != nil {
					return
				}
				rec.addLatency("t_api_ack", cr.APIAckMs)
				rec.addLatency("t_first_ping", cr.FirstPingMs)

				marker := fmt.Sprintf("reclaim-%s-%d-%d", mode, idx, time.Now().UnixNano())
				createdMu.Lock()
				createdSlots[idx] = &reclaimSandbox{id: cr.SandboxID, marker: marker, execd: cr.Execd}
				createdMu.Unlock()
			}()
		}
		wg.Wait()
	}

	var orderedCreated []reclaimSandbox
	for _, sb := range createdSlots {
		if sb != nil {
			orderedCreated = append(orderedCreated, *sb)
		}
	}
	if hooks.ActiveSandboxReporter != nil {
		hooks.ActiveSandboxReporter(len(orderedCreated))
	}

	// Phase 1b: Populate cold ext4 page cache + resident anon in deterministic batch order;
	// keep unprepared sandboxes out of preparedFleet so Phase 3/4 never fail on missing markers.
	preparedOK := make([]bool, len(orderedCreated))
	for startIdx := 0; startIdx < len(orderedCreated) && ctx.Err() == nil; startIdx += softReclaimBatchSize {
		var wg sync.WaitGroup
		for i := startIdx; i < min(startIdx+softReclaimBatchSize, len(orderedCreated)); i++ {
			idx := i
			sb := orderedCreated[idx]
			wg.Add(1)
			go func() {
				defer wg.Done()
				if prepErr := populateColdCache(ctx, client, sb.execd, sb.marker, coldMiB, anonMiB); prepErr != nil {
					if rc.Logger != nil {
						rc.Logger.Warn("soft-memory-reclaim prepare failed", "mode", mode, "sandboxId", sb.id, "error", prepErr)
					}
					return
				}
				preparedOK[idx] = true
			}()
		}
		wg.Wait()
	}
	preparedFleet := make([]reclaimSandbox, 0, len(orderedCreated))
	for i, sb := range orderedCreated {
		if preparedOK[i] {
			preparedFleet = append(preparedFleet, sb)
		}
	}
	res.FleetPrepared = len(preparedFleet)

	// Quiet hold: zero inbound traffic so L1 reclaimer activates and settles, and baseline crosses HighSamples.
	_ = sleepWithContext(ctx, time.Duration(quietHoldS)*time.Second)
	postSettle := scrapeFull(ctx)
	// When reclaim has lowered effective memory below the 80% low watermark (or is still settling),
	// allow up to 45s for active balloon ticks plus resourceadmission's 5x2s recovery hysteresis
	// and one FastPath heartbeat to transition from BLOCKED back to OPEN before Phase 2 admission.
	if enableReclaim && postSettle != nil && postSettle.AdmissionBlocked {
		for dl := time.Now().Add(45 * time.Second); time.Now().Before(dl) && ctx.Err() == nil; {
			_ = sleepWithContext(ctx, 2*time.Second)
			if snap := scrapeFull(ctx); snap != nil {
				postSettle = snap
				if !snap.AdmissionBlocked {
					_ = sleepWithContext(ctx, 2*time.Second)
					break
				}
			}
		}
		if postSettle.AdmissionBlocked && rc.Logger != nil {
			utilPct := 0.0
			if postSettle.AggregateLimitMiB > 0 {
				utilPct = (postSettle.AggregateMemoryMiB / postSettle.AggregateLimitMiB) * 100.0
			}
			rc.Logger.Warn("soft-memory-reclaim still BLOCKED after settle recovery wait",
				"mode", mode,
				"effectiveUtilPct", utilPct,
				"effectiveMemMiB", postSettle.AggregateMemoryMiB,
				"balloonInflatedMiB", postSettle.BalloonInflatedMiB,
			)
		}
	}
	if postSettle != nil {
		res.SettledMemMiB = postSettle.AggregateMemoryMiB
		res.AdmissionBlockedAtSettle = postSettle.AdmissionBlocked
		if postSettle.EffectiveMemory {
			res.MemoryBasis = "effective"
		} else {
			res.MemoryBasis = "raw"
		}
		if postSettle.AggregateLimitMiB > 0 {
			res.SettledUtilPct = (postSettle.AggregateMemoryMiB / postSettle.AggregateLimitMiB) * 100.0
		}
	}
	// Freeze Phase 1 + Quiet Hold samples so Peak -> Settled is not skewed by Phase 4 post-wake regrowth.
	tsMu.Lock()
	if postSettle != nil {
		series = append(series, *postSettle)
	}
	preSettleSeries := append([]SoftReclaimMetrics(nil), series...)
	tsMu.Unlock()

	// Phase 2: Admission pressure probe (+4 creates) to measure 429 avoidance.
	var probeIDs []string
	for i := 0; i < softReclaimAdmissionProbes && ctx.Err() == nil; i++ {
		res.AdmissionAttempted++
		cr, pErr := client.CreateSandbox(ctx, CreateOptions{
			TemplateID: templateID, Image: baseImage, TimeoutSeconds: softReclaimSandboxTimeoutS,
			Extensions: map[string]string{"poolRef": poolInfo.PoolName}, SkipFirstExec: true,
		})
		if cr != nil && cr.SandboxID != "" {
			probeIDs = append(probeIDs, cr.SandboxID)
		}
		if pErr != nil {
			if cr != nil && cr.Is429 {
				res.Admission429++
			} else {
				sbID, ackMs, ackState := "", 0.0, ""
				if cr != nil {
					sbID, ackMs, ackState = cr.SandboxID, cr.APIAckMs, cr.AckState
				}
				rec.recordOp(newOperationSample("soft_reclaim_admission_"+mode, sbID, ackMs, ackState, pErr))
				res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("admission probe %d failed (non-429): %v", i+1, pErr))
			}
			continue
		}
		res.AdmissionSucceeded++
		rec.recordOp(newOperationSample("soft_reclaim_admission_"+mode, cr.SandboxID, cr.APIAckMs, cr.AckState, nil))
	}
	if len(probeIDs) > 0 {
		deleteSandboxesBestEffort(client, probeIDs, 4)
	}

	// When baseline crosses admission pressure watermarks (BLOCKED or >=80%), relieve pressure by
	// deleting up to 2 tail sandboxes and waiting for admission to recover to OPEN before Phase 3/4,
	// so baseline Resume is not rejected by single-fastlet BLOCKED state and 4x256 MiB regrowth
	// does not breach 100% memory.max and trigger host OOM.
	if !enableReclaim && len(preparedFleet) > 4 && (res.Admission429 > 0 || res.AdmissionBlockedAtSettle || res.SettledUtilPct >= 80.0) {
		relieveN := min(2, len(preparedFleet)-4)
		relieveIDs := make([]string, 0, relieveN)
		relieveSet := make(map[string]struct{}, relieveN)
		for _, sb := range preparedFleet[len(preparedFleet)-relieveN:] {
			relieveIDs = append(relieveIDs, sb.id)
			relieveSet[sb.id] = struct{}{}
		}
		preparedFleet = preparedFleet[:len(preparedFleet)-relieveN]
		deleteSandboxesBestEffort(client, relieveIDs, relieveN)
		createdMu.Lock()
		keptIDs := createdIDs[:0]
		for _, id := range createdIDs {
			if _, ok := relieveSet[id]; !ok {
				keptIDs = append(keptIDs, id)
			}
		}
		createdIDs = keptIDs
		createdMu.Unlock()
		for dl := time.Now().Add(25 * time.Second); time.Now().Before(dl) && ctx.Err() == nil; {
			if snap := scrapeFull(ctx); snap != nil && !snap.AdmissionBlocked && (snap.AggregateLimitMiB <= 0 || snap.AggregateMemoryMiB/snap.AggregateLimitMiB < 0.80) {
				_ = sleepWithContext(ctx, 2*time.Second)
				break
			}
			_ = sleepWithContext(ctx, 2*time.Second)
		}
	}

	// Phase 3: Inflated-state Pause/Resume and Full Snapshot on the earliest-prepared (longest-idle)
	// sandboxes BEFORE wake testing, since L1 reclaimer prioritizes longest-idle sandboxes first.
	lifecycleCount := 0
	if len(preparedFleet) > 0 && ctx.Err() == nil {
		pauseIdx, snapIdx := 0, min(1, len(preparedFleet)-1)
		lifecycleCount = min(2, len(preparedFleet))
		if enableReclaim {
			if preLC := scrapeProm(ctx); preLC != nil && preLC.BalloonInflatedMiB == 0 {
				res.Warnings = append(res.Warnings, "balloon_inflated_mib was 0 before Phase 3 lifecycle checks")
			}
		}
		runInflatedLifecycle(ctx, client, mode, preparedFleet[pauseIdx], preparedFleet[snapIdx], &res, rec)
	}

	// Phase 4: Wake latency, deflate convergence, and post-wake regrowth safety on untouched sandboxes.
	wakeStart := 0
	if len(preparedFleet) > lifecycleCount {
		wakeStart = lifecycleCount
	}
	wakeTargets := preparedFleet[wakeStart:min(len(preparedFleet), wakeStart+softReclaimWakeSamples)]
	var pingVals, execVals []float64
	for _, sb := range wakeTargets {
		if ctx.Err() != nil {
			break
		}
		if sb.execd == nil {
			continue
		}
		var preWake *SoftReclaimMetrics
		if res.DeflateConvergenceMs == nil {
			preWake = scrapeProm(ctx)
		}
		tWake := time.Now()
		var waitDeflate func() (float64, bool)
		if res.DeflateConvergenceMs == nil && preWake != nil && preWake.BalloonInflatedMiB > 0 {
			waitDeflate = startDeflatePoller(ctx, tWake, preWake.BalloonInflatedMiB, scrapeProm)
		}

		if sb.execd.Ping(ctx) == nil {
			pMs := msSince(tWake)
			pingVals = append(pingVals, pMs)
			rec.addLatency("t_wake_first_ping_"+mode, pMs)
		}
		eRes, eErr := client.ExecCommandWithRetry(ctx, sb.execd, "echo wake-ok", 3, 100*time.Millisecond)
		eMs := 0.0
		if eRes != nil {
			eMs = eRes.DurationMs
		}
		rec.recordOp(newOperationSample("soft_reclaim_wake_exec_"+mode, sb.id, eMs, "", eErr))
		if eErr == nil {
			execVals = append(execVals, eMs)
			rec.addLatency("t_wake_first_exec_"+mode, eMs)
		}
		if waitDeflate != nil {
			if ms, ok := waitDeflate(); ok {
				res.DeflateConvergenceMs = &ms
			}
		}
		if verifyMarkerAndRegrowth(ctx, client, sb.execd, sb.marker, regrowthMiB) != nil {
			res.RegrowthFailed++
		}
	}
	if len(pingVals) > 0 {
		d := report.ComputeLatencyDist(pingVals)
		res.WakeFirstPing = &d
	}
	if len(execVals) > 0 {
		d := report.ComputeLatencyDist(execVals)
		res.WakeFirstExec = &d
	}

	// Capture temp reclaim Fastlet Prometheus deltas before defer deletes the temporary pool.
	if enableReclaim && poolInfo.CollectPromDeltas != nil {
		dCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		if raw, dErr := poolInfo.CollectPromDeltas(dCtx); dErr == nil && len(raw) > 0 {
			promDeltas = make(map[string]float64)
			for k, v := range raw {
				if strings.HasPrefix(k, "fast_sandbox_soft_memory_") {
					promDeltas[k] = v
				}
			}
		}
		cancel()
	}

	endSnap := scrapeProm(ctx)
	stopSampler()
	samplerWG.Wait()
	tsMu.Lock()
	if endSnap != nil {
		series = append(series, *endSnap)
	}
	fullSeries := append([]SoftReclaimMetrics(nil), series...)
	tsMu.Unlock()

	summarizeCohort(&res, startSnap, endSnap, preSettleSeries, fullSeries, enableReclaim)
	return res, promDeltas, nil
}

func startDeflatePoller(ctx context.Context, tWake time.Time, preInflated float64, scrape func(context.Context) *SoftReclaimMetrics) func() (float64, bool) {
	pollCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	ch := make(chan float64, 1)
	go func() {
		defer cancel()
		defer close(ch)
		tk := time.NewTicker(150 * time.Millisecond)
		defer tk.Stop()
		for {
			if cur := scrape(pollCtx); cur != nil && (cur.BalloonInflatedMiB == 0 || preInflated-cur.BalloonInflatedMiB >= 16) {
				ch <- msSince(tWake)
				return
			}
			select {
			case <-pollCtx.Done():
				return
			case <-tk.C:
			}
		}
	}()
	return func() (float64, bool) {
		ms, ok := <-ch
		return ms, ok
	}
}

func runInflatedLifecycle(ctx context.Context, client *BenchClient, mode string, pauseTarget, snapTarget reclaimSandbox, res *SoftReclaimCohortResult, rec *scaleRecorder) {
	pRes, pErr := client.Pause(ctx, pauseTarget.id, defaultReadinessPollInterval, defaultPauseTimeout)
	if pRes != nil {
		res.PauseTotalMs = pRes.TotalMs
	}
	if pErr != nil {
		rec.recordOp(newOperationSample("soft_reclaim_pause_"+mode, pauseTarget.id, res.PauseTotalMs, "", pErr))
		res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("pause failed: %v", pErr))
	} else if rRes, rErr := client.Resume(ctx, pauseTarget.id, defaultReadinessPollInterval, defaultReadyTimeout); rErr != nil {
		rec.recordOp(newOperationSample("soft_reclaim_resume_"+mode, pauseTarget.id, 0, "", rErr))
		res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("resume failed: %v", rErr))
	} else if mErr := verifyMarkerAndRegrowth(ctx, client, rRes.Execd, pauseTarget.marker, 0); mErr != nil {
		rec.recordOp(newOperationSample("soft_reclaim_resume_verify_"+mode, pauseTarget.id, 0, "", mErr))
		res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("resume marker failed: %v", mErr))
	} else {
		res.PauseSucceeded = true
		rec.recordOp(newOperationSample("soft_reclaim_resume_"+mode, pauseTarget.id, rRes.FirstPingMs, "", nil))
	}

	tSnap := time.Now()
	snapInfo, sErr := client.lifecycle.CreateSnapshot(ctx, snapTarget.id, opensandbox.CreateSnapshotRequest{
		Name: fmt.Sprintf("bench-l1-%s-%d", mode, time.Now().UnixNano()),
		Mode: opensandbox.SnapshotModeFull,
	})
	res.FullSnapAPIAckMs = msSince(tSnap)
	if sErr != nil {
		rec.recordOp(newOperationSample("soft_reclaim_full_snapshot_"+mode, snapTarget.id, res.FullSnapAPIAckMs, "", sErr))
		res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("full snapshot failed: %v", sErr))
		return
	}
	defer client.BestEffortDeleteSnapshot(snapInfo.ID)

	wCtx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()
	if _, pubErr := client.WaitSnapshotPublished(wCtx, snapInfo.ID, 100*time.Millisecond); pubErr != nil {
		rec.recordOp(newOperationSample("soft_reclaim_full_snapshot_wait_"+mode, snapTarget.id, msSince(tSnap), "", pubErr))
		res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("full snapshot publish failed: %v", pubErr))
		return
	}
	res.FullSnapSucceeded = true
	rec.recordOp(newOperationSample("soft_reclaim_full_snapshot_"+mode, snapTarget.id, res.FullSnapAPIAckMs, "", nil))
}

func populateColdCache(ctx context.Context, client *BenchClient, execd *opensandbox.ExecdClient, marker string, coldMiB, anonMiB int) error {
	if anonMiB > 0 {
		bgCmd := fmt.Sprintf(`python3 -c "import time; b=bytearray(%d*1024*1024); b[::4096]=bytes([1]*((len(b)+4095)//4096)); open('/tmp/bench-anon.ready','w').write('ok'); time.sleep(%d)"`, anonMiB, softReclaimSandboxTimeoutS)
		if _, err := client.ExecBackground(ctx, execd, bgCmd); err != nil {
			return err
		}
		if _, err := client.ExecCommandWithRetry(ctx, execd, "i=0; while [ ! -s /tmp/bench-anon.ready ] && [ $i -lt 150 ]; do sleep 0.1; i=$((i+1)); done; test -s /tmp/bench-anon.ready", 3, 150*time.Millisecond); err != nil {
			return err
		}
	}
	// Write incompressible cold data to ext4 (/var/tmp, NOT /tmp tmpfs) so it lands in reclaimable Guest Page Cache.
	cmd := fmt.Sprintf(
		"mkdir -p %s && printf '%%s' %q > %s/marker.txt && dd if=/dev/urandom of=%s/cold.bin bs=1M count=%d status=none && sync && cat %s/cold.bin >/dev/null && echo CACHE_READY",
		softReclaimWorkloadDir, marker, softReclaimWorkloadDir, softReclaimWorkloadDir, coldMiB, softReclaimWorkloadDir,
	)
	out, err := client.ExecCommandWithRetry(ctx, execd, cmd, 2, 200*time.Millisecond)
	if err != nil || !strings.Contains(out.Stdout, "CACHE_READY") {
		return fmt.Errorf("populate cold cache failed: %v", err)
	}
	return nil
}

func verifyMarkerAndRegrowth(ctx context.Context, client *BenchClient, execd *opensandbox.ExecdClient, expected string, regrowthMiB int) error {
	out, err := client.ExecCommandWithRetry(ctx, execd, fmt.Sprintf("cat %s/marker.txt", softReclaimWorkloadDir), postResumeExecMaxAttempts, postResumeExecRetryBackoff)
	if err != nil {
		return err
	}
	if strings.TrimSpace(out.Stdout) != expected {
		return fmt.Errorf("marker mismatch: got %q want %q", strings.TrimSpace(out.Stdout), expected)
	}
	if regrowthMiB <= 0 {
		return nil
	}
	cmd := fmt.Sprintf(`python3 -c "b=bytearray(%d*1024*1024); b[::4096]=bytes([42]*((len(b)+4095)//4096)); assert b[0]==42 and b[-4096]==42; print('REGROWTH_OK')"`, regrowthMiB)
	out, err = client.ExecCommandWithRetry(ctx, execd, cmd, 3, 150*time.Millisecond)
	if err != nil || !strings.Contains(out.Stdout, "REGROWTH_OK") {
		return fmt.Errorf("regrowth failed: %v", err)
	}
	return nil
}

func summarizeCohort(res *SoftReclaimCohortResult, startSnap, endSnap *SoftReclaimMetrics, preSettleSeries, fullSeries []SoftReclaimMetrics, enableReclaim bool) {
	for _, s := range preSettleSeries {
		if s.AggregateMemoryMiB > res.PeakMemMiB {
			res.PeakMemMiB = s.AggregateMemoryMiB
			if s.AggregateLimitMiB > 0 {
				res.PeakUtilPct = (s.AggregateMemoryMiB / s.AggregateLimitMiB) * 100.0
			}
		}
	}
	for _, s := range fullSeries {
		if s.MetricsPresent {
			res.MetricsPresent = true
		}
		if s.BalloonInflatedMiB > res.PeakBalloonMiB {
			res.PeakBalloonMiB = s.BalloonInflatedMiB
		}
	}
	var s0 SoftReclaimMetrics
	if startSnap != nil {
		s0 = *startSnap
	}
	if endSnap != nil {
		const mib = 1024.0 * 1024.0
		res.ReclaimedBalloonMiB = max(0, endSnap.ReclaimedBytesBalloon-s0.ReclaimedBytesBalloon) / mib
		res.ReclaimedCgroupMiB = max(0, endSnap.ReclaimedBytesCgroup-s0.ReclaimedBytesCgroup) / mib
		res.GuestOOMDelta = max(0, endSnap.GuestOOMEvents-s0.GuestOOMEvents)
		res.HostOOMDelta = max(0, endSnap.HostOOMEvents-s0.HostOOMEvents)
		res.WaitDeflateTimeouts = max(0, endSnap.WaitDeflateTimeouts-s0.WaitDeflateTimeouts)
	}

	if res.FleetPrepared == 0 {
		res.FailureReasons = append(res.FailureReasons, "no fleet sandboxes prepared")
	} else if res.FleetTarget > 0 && res.FleetPrepared < res.FleetTarget {
		res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("incomplete fleet prepared (%d/%d)", res.FleetPrepared, res.FleetTarget))
	}
	if res.RegrowthFailed > 0 {
		res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("%d post-wake regrowth failure(s)", res.RegrowthFailed))
	}
	if !enableReclaim {
		if res.MetricsPresent {
			res.FailureReasons = append(res.FailureReasons, "soft reclaim metrics exported while disabled")
		}
		return
	}
	if !res.MetricsPresent {
		res.FailureReasons = append(res.FailureReasons, "soft reclaim metrics missing on Fastlet /metrics (check Fastlet image version)")
	}
	if res.GuestOOMDelta > 0 || res.HostOOMDelta > 0 {
		res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("OOM observed (guest=%d host=%d)", res.GuestOOMDelta, res.HostOOMDelta))
	}
	if res.WaitDeflateTimeouts > 0 {
		res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("%d wait_deflate timeout(s)", res.WaitDeflateTimeouts))
	}
	if res.PeakUtilPct >= 75.0 && res.PeakBalloonMiB == 0 && res.ReclaimedCgroupMiB == 0 {
		res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("peak util %.1f%% >= 75%% with zero reclamation (check template stats_polling_interval_s=65535)", res.PeakUtilPct))
	} else if res.PeakUtilPct > 0 && res.PeakUtilPct < 75.0 {
		res.Warnings = append(res.Warnings, fmt.Sprintf("peak util %.1f%% stayed below 75%% soft watermark", res.PeakUtilPct))
	}
}

func buildABDelta(cohorts []SoftReclaimCohortResult) *SoftReclaimABDelta {
	var base, recl *SoftReclaimCohortResult
	for i := range cohorts {
		if cohorts[i].Mode == "baseline" {
			base = &cohorts[i]
		} else if cohorts[i].Mode == "reclaim" {
			recl = &cohorts[i]
		}
	}
	if base == nil || recl == nil {
		return nil
	}
	if base.FleetPrepared == 0 || recl.FleetPrepared == 0 ||
		(base.FleetTarget > 0 && base.FleetPrepared < base.FleetTarget) ||
		(recl.FleetTarget > 0 && recl.FleetPrepared < recl.FleetTarget) {
		return nil
	}
	saved := base.SettledMemMiB - recl.SettledMemMiB
	redPct := 0.0
	if base.SettledMemMiB > 0 {
		redPct = (saved / base.SettledMemMiB) * 100.0
	}
	d := &SoftReclaimABDelta{SettledMemSavedMiB: saved, SettledMemReductionPct: redPct, Admission429Delta: recl.Admission429 - base.Admission429}
	if base.WakeFirstPing != nil && recl.WakeFirstPing != nil {
		d.WakePingP99DeltaMs = recl.WakeFirstPing.P99Ms - base.WakeFirstPing.P99Ms
	}
	if base.WakeFirstExec != nil && recl.WakeFirstExec != nil {
		d.WakeExecP99DeltaMs = recl.WakeFirstExec.P99Ms - base.WakeFirstExec.P99Ms
	}
	if base.PauseSucceeded && recl.PauseSucceeded {
		d.PauseTotalDeltaMs = recl.PauseTotalMs - base.PauseTotalMs
	}
	if base.FullSnapSucceeded && recl.FullSnapSucceeded {
		d.FullSnapAckDeltaMs = recl.FullSnapAPIAckMs - base.FullSnapAPIAckMs
	}
	return d
}
