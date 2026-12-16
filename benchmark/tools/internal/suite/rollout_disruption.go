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
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/report"
)

const (
	rolloutMarkerPath           = "/var/tmp/bench-rollout-marker"
	rolloutPauseMarkerPath      = "/var/tmp/bench-rollout-pause-marker"
	rolloutPauseDirtyPath       = "/var/tmp/bench-rollout-pause-dirty.bin"
	rolloutIOProbeDataPath      = "/var/tmp/bench-io-probe.dat"
	rolloutIOProbeLogPath       = "/dev/shm/bench-io-probe.log"
	rolloutIOProbePIDPath       = "/dev/shm/bench-io-probe.pid"
	maxRolloutErrorSamples      = 30
	defaultRolloutCreateTimeout = 30 * time.Second
)

// RolloutPauseMigrationResult captures survivor Pause -> async checkpoint publish ->
// old Fastlet Pod garbage collection -> Resume onto a new-revision Fastlet verification
// during a ResourceAware SandboxPool rollout.
type RolloutPauseMigrationResult struct {
	Attempted                    int                `json:"attempted"`
	PauseSucceeded               int                `json:"pause_succeeded"`
	PublishSucceeded             int                `json:"publish_succeeded"`
	ResumeSucceeded              int                `json:"resume_succeeded"`
	MarkerIntact                 int                `json:"marker_intact"`
	ResumedOnNewFastlet          int                `json:"resumed_on_new_fastlet"`
	OldPodPreservedUntilPublish  *bool              `json:"old_pod_preserved_until_publish,omitempty"`
	OldPodDeletedAfterDrain      bool               `json:"old_pod_deleted_after_drain"`
	PauseAckMs                   report.LatencyDist `json:"pause_ack_ms"`
	PublishMs                    report.LatencyDist `json:"publish_ms"`
	ResumeFirstPingMs            report.LatencyDist `json:"resume_first_ping_ms"`
}

// RolloutPhaseResult captures black-box availability, outage duration, latency,
// survivor data-plane/block-I/O/process continuity, upgrade state machine transitions,
// and Pause-drain migration verification for a single rollout-disruption phase.
type RolloutPhaseResult struct {
	Phase                       string                       `json:"phase"`
	Kind                        string                       `json:"kind"` // baseline | disruption | recovery
	Scenario                    string                       `json:"scenario,omitempty"`
	Target                      string                       `json:"target,omitempty"`
	TargetNode                  string                       `json:"target_node,omitempty"`
	AffectedPods                []string                     `json:"affected_pods,omitempty"`
	OldFastletPods              []string                     `json:"old_fastlet_pods,omitempty"`
	NewFastletPods              []string                     `json:"new_fastlet_pods,omitempty"`
	RolloutDurationS            float64                      `json:"rollout_duration_s"`
	RolloutCompleted            bool                         `json:"rollout_completed"`
	UpgradePhases               []string                     `json:"upgrade_phases,omitempty"`
	FinalUpgradePhase           string                       `json:"final_upgrade_phase,omitempty"`
	SurgeReadySeconds           float64                      `json:"surge_ready_seconds,omitempty"`
	DrainCompleteSeconds        float64                      `json:"drain_complete_seconds,omitempty"`
	PoolFastletPodsUnchanged    *bool                        `json:"pool_fastlet_pods_unchanged,omitempty"`
	PoolRevisionUnchanged       *bool                        `json:"pool_revision_unchanged,omitempty"`
	UnexpectedFastletPodChanges int                          `json:"unexpected_fastlet_pod_changes,omitempty"`
	OldPodsDraining             int                          `json:"old_pods_draining,omitempty"`
	BlockedLivelockDetected     bool                         `json:"blocked_livelock_detected,omitempty"`
	TriggerDetail               string                       `json:"trigger_detail,omitempty"`
	TriggerError                string                       `json:"trigger_error,omitempty"`
	TotalCreates                int                          `json:"total_creates"`
	SucceededCreates            int                          `json:"succeeded_creates"`
	FailedCreates               int                          `json:"failed_creates"`
	CreateSuccessPct            float64                      `json:"create_success_pct"`
	PostReadyCreateFailures     int                          `json:"post_ready_create_failures,omitempty"`
	PostReconnectCreateFailures int                          `json:"post_reconnect_create_failures,omitempty"`
	PostReadyRecovered          *bool                        `json:"post_ready_recovered,omitempty"`
	CreatesCheckedPlacement     int                          `json:"creates_checked_placement,omitempty"`
	CreatesOnOldPods            int                          `json:"creates_on_old_pods,omitempty"`
	MaxOutageWindowMs           float64                      `json:"max_outage_window_ms"`
	APIAck                      report.LatencyDist           `json:"t_api_ack"`
	FirstPing                   report.LatencyDist           `json:"t_first_ping"`
	SurvivorTotal               int                          `json:"survivor_total"`
	SurvivorAliveAfter          int                          `json:"survivor_alive_after"`
	SurvivorLongProcAlive       int                          `json:"survivor_long_proc_alive"`
	SurvivorPingTotal           int                          `json:"survivor_ping_total"`
	SurvivorPingOK              int                          `json:"survivor_ping_ok"`
	SurvivorPingOKPct           float64                      `json:"survivor_ping_ok_pct"`
	SurvivorDiskIOOps           int                          `json:"survivor_disk_io_ops"`
	SurvivorDiskIOErrors        int                          `json:"survivor_disk_io_errors"`
	SurvivorDiskIOMs            report.LatencyDist           `json:"survivor_disk_io_ms"`
	PauseMigration              *RolloutPauseMigrationResult `json:"pause_migration,omitempty"`
	Errors                      map[string]int               `json:"errors,omitempty"`
}

type rolloutCreateAttempt struct {
	StartTime time.Time
	EndTime   time.Time
	OK        bool
}

type rolloutSurvivor struct {
	mu             sync.Mutex
	ID             string
	Marker         string
	Execd          *opensandbox.ExecdClient
	FastletPodName string
	FastletPodUID  string
	NodeName       string
	Alive          bool
	IOProbeStarted bool
}

type rolloutDisruptionSuite struct {
	cfg suiteConfig
}

// NewRolloutDisruptionSuite returns the rollout-disruption benchmark suite measuring
// availability, outage windows, survivor data-plane/block-I/O/process continuity,
// controller-only rollout pool stability, ResourceAware pool surge/drain/Pause migration,
// full-node anti-affinity Blocked detection, and firecracker-runtime DaemonSet upgrades.
func NewRolloutDisruptionSuite(opts ...SuiteOption) Suite {
	var cfg suiteConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	return &rolloutDisruptionSuite{cfg: cfg}
}

func (s *rolloutDisruptionSuite) Name() string { return "rollout-disruption" }

func (s *rolloutDisruptionSuite) Description() string {
	return "Measures survivor continuity (ping, fsync IO stall, long-lived process), Pause-drain migration, controller-only pool stability, anti-affinity Blocked livelock, and create outage windows across fast-sandbox rollouts"
}

func (s *rolloutDisruptionSuite) SupportedRuntimes() []string {
	return []string{profile.RuntimeFastSandboxOverlayBD}
}

// OptIn excludes rollout-disruption from `--suite all` because it mutates cluster
// Deployments, SandboxPools, and restarts the firecracker-runtime DaemonSet.
func (s *rolloutDisruptionSuite) OptIn() bool { return true }

func (s *rolloutDisruptionSuite) Run(ctx context.Context, rc RunContext) (*report.SuiteResult, []OperationSample, error) {
	log := loggerFromRunContext(rc)
	hooks := resolveHooks(ctx, s.cfg)
	client := NewBenchClient(rc.SDKConfig, WithClientHooks(hooks), WithClientLogger(log))

	spec := defaultRolloutDisruptionSpec()
	if rc.Profile != nil && rc.Profile.Suites.RolloutDisruption != nil {
		mergeRolloutDisruptionSpec(spec, rc.Profile.Suites.RolloutDisruption)
	}

	suiteStart := time.Now().UTC()
	if hooks.RolloutTrigger == nil {
		return &report.SuiteResult{
			Name:            s.Name(),
			Status:          "failed",
			StartedAt:       suiteStart,
			DurationSeconds: time.Since(suiteStart).Seconds(),
			Errors:          map[string]int{"rollout_hook_unavailable": 1},
			ErrorsByOperation: map[string]map[string]int{
				"preflight": {"rollout_hook_unavailable": 1},
			},
			ErrorSamples: []report.ErrorSample{
				{
					Operation:  "preflight",
					Code:       "rollout_hook_unavailable",
					StderrHead: "cluster RolloutTrigger hook is required for rollout-disruption suite",
				},
			},
			Extra: map[string]any{
				"error":     "cluster RolloutTrigger hook unavailable",
				"scenarios": spec.Scenarios,
			},
		}, nil, nil
	}

	stagedTrigger, _ := hooks.RolloutTrigger.(StagedPoolRolloutTrigger)

	pollInterval := time.Duration(spec.ReadinessPollMs) * time.Millisecond
	templateID, err := client.ResolveTemplateID(ctx, rc.Profile)
	if err != nil {
		return nil, nil, fmt.Errorf("rollout-disruption: resolve template: %w", err)
	}
	baseImage := ""
	if rc.Profile != nil {
		baseImage = rc.Profile.Stack.Template.BaseImage
	}
	limits := templateResourceLimits(rc.Profile)

	// Warmup runs (excluded from stats).
	for i := 0; i < rc.WarmupRuns; i++ {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		wRes, wErr := client.CreateSandbox(ctx, CreateOptions{
			TemplateID:            templateID,
			Image:                 baseImage,
			ResourceLimits:        limits,
			ReadinessPollInterval: pollInterval,
			ReadyTimeout:          defaultRolloutCreateTimeout,
			SkipFirstExec:         true,
			Metadata: map[string]string{
				"bench-suite":  s.Name(),
				"bench-run-id": rc.RunID,
				"bench-warmup": "true",
			},
		})
		if wRes != nil && wRes.SandboxID != "" {
			client.BestEffortDelete(wRes.SandboxID)
		}
		if wErr != nil {
			log.Warn("rollout-disruption warmup attempt failed", "attempt", i+1, "error", wErr)
		}
	}

	if hooks.MetricsSnapshotter != nil {
		if err := hooks.MetricsSnapshotter.BeforeSuite(ctx, s.Name()); err != nil {
			log.Warn("metrics snapshotter BeforeSuite failed", "suite", s.Name(), "error", err)
		}
	}

	var (
		allCreatedSurvivors   []string
		survivors             []*rolloutSurvivor
		survivorSeq           int
		survivorSetupFailures int
		samples               []OperationSample
		allAPIAck             []float64
		allFirstPing          []float64
		baseAPIAck            []float64
		baseFirstPing         []float64
		disruptAPIAck         []float64
		disruptFirstPing      []float64
		recoverAPIAck         []float64
		recoverFirstPing      []float64
		errCounts             = make(map[string]int)
		errByOp               = make(map[string]map[string]int)
		errSamples            []report.ErrorSample
		errMu                 sync.Mutex
		totalOps              int
		succeededOps          int
		failedOps             int
		pendingAckOps         int
	)

	defer func() {
		seen := make(map[string]struct{}, len(allCreatedSurvivors))
		for _, id := range allCreatedSurvivors {
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			client.BestEffortDelete(id)
		}
	}()

	recordError := func(op, code, sbxID, detail string) {
		if code == "" {
			code = "client_error"
		}
		errMu.Lock()
		defer errMu.Unlock()
		errCounts[code]++
		if errByOp[op] == nil {
			errByOp[op] = make(map[string]int)
		}
		errByOp[op][code]++
		if len(errSamples) < maxRolloutErrorSamples {
			errSamples = append(errSamples, report.ErrorSample{
				Operation:  op,
				SandboxID:  sbxID,
				Code:       code,
				StderrHead: truncateString(detail, 240),
			})
		}
	}

	ioIntervalS := float64(spec.DiskIOProbeIntervalMs) / 1000.0
	if ioIntervalS < 0.05 {
		ioIntervalS = 0.05
	}

	startSurvivorIOProbe := func(sv *rolloutSurvivor) {
		if sv == nil || sv.Execd == nil || sv.IOProbeStarted {
			return
		}
		cmd := buildInVMDiskIOProbeCommand(ioIntervalS)
		pCtx, pCancel := context.WithTimeout(ctx, 10*time.Second)
		_, err := client.ExecBackground(pCtx, sv.Execd, cmd)
		pCancel()
		if err != nil {
			log.Warn("failed to start in-VM disk IO probe", "sandbox", sv.ID, "error", err)
			recordError("survivor_io_probe_start", "io_probe_start_error", sv.ID, err.Error())
			return
		}
		// Give the background probe a brief moment to write its PID file and first log line.
		_ = sleepWithContext(ctx, 250*time.Millisecond)
		sv.IOProbeStarted = true
	}

	// createCohortSurvivors provisions count live survivor sandboxes, optionally pinned to
	// a specific SandboxPool via extensions.poolRef.
	createCohortSurvivors := func(phaseLabel string, count int, poolRef string) []*rolloutSurvivor {
		var cohort []*rolloutSurvivor
		var exts map[string]string
		if poolRef != "" {
			exts = map[string]string{"poolRef": poolRef}
		}
		for len(cohort) < count {
			if ctx.Err() != nil {
				break
			}
			survivorSeq++
			marker := fmt.Sprintf("rollout-survivor-%s-%d", rc.RunID, survivorSeq)
			cRes, cErr := client.CreateSandbox(ctx, CreateOptions{
				TemplateID:            templateID,
				Image:                 baseImage,
				ResourceLimits:        limits,
				Extensions:            exts,
				ReadinessPollInterval: pollInterval,
				ReadyTimeout:          defaultReadyTimeout,
				FirstExecCommand:      fmt.Sprintf("printf '%%s' %s > %s && cat %s", shellSingleQuote(marker), rolloutMarkerPath, rolloutMarkerPath),
				Metadata: map[string]string{
					"bench-suite":  s.Name(),
					"bench-run-id": rc.RunID,
					"bench-role":   "rollout-survivor",
					"bench-phase":  phaseLabel,
				},
			})
			if cRes != nil && cRes.SandboxID != "" {
				allCreatedSurvivors = append(allCreatedSurvivors, cRes.SandboxID)
			}
			if cErr != nil || cRes == nil || cRes.Execd == nil {
				survivorSetupFailures++
				code := "survivor_create_error"
				sbxID := ""
				if cRes != nil {
					if cRes.ErrorCode != "" {
						code = cRes.ErrorCode
					}
					sbxID = cRes.SandboxID
				}
				detail := ""
				if cErr != nil {
					detail = cErr.Error()
				}
				recordError("survivor_setup_"+phaseLabel, code, sbxID, detail)
				log.Warn("failed to provision rollout survivor sandbox", "phase", phaseLabel, "poolRef", poolRef, "error", cErr)
				break
			}
			sv := &rolloutSurvivor{
				ID:     cRes.SandboxID,
				Marker: marker,
				Execd:  cRes.Execd,
				Alive:  true,
			}
			if stagedTrigger != nil {
				pCtx, pCancel := context.WithTimeout(ctx, 5*time.Second)
				if pl, pErr := stagedTrigger.SandboxPlacement(pCtx, sv.ID); pErr == nil && pl != nil {
					sv.FastletPodName = pl.FastletPodName
					sv.FastletPodUID = pl.FastletPodUID
					sv.NodeName = pl.NodeName
				}
				pCancel()
			}
			startSurvivorIOProbe(sv)
			cohort = append(cohort, sv)
		}
		return cohort
	}

	// Ensure a full cohort of live survivor sandboxes before baseline and before each disruption scenario.
	replenishSurvivors := func(phaseLabel string) {
		var alive []*rolloutSurvivor
		for _, sv := range survivors {
			if sv.Alive {
				alive = append(alive, sv)
			} else if sv.ID != "" {
				client.BestEffortDelete(sv.ID)
			}
		}
		survivors = alive
		if needed := spec.SurvivorCount - len(survivors); needed > 0 {
			survivors = append(survivors, createCohortSurvivors(phaseLabel, needed, "")...)
		}
	}

	// snapshotSurvivorIOOffsets records the current line count of each survivor's in-VM
	// disk IO probe log before a phase starts so we slice strictly per-phase samples
	// without relying on guest/host clock synchronization.
	snapshotSurvivorIOOffsets := func(cohort []*rolloutSurvivor) map[string]int {
		offsets := make(map[string]int, len(cohort))
		for _, sv := range cohort {
			if !sv.IOProbeStarted || sv.Execd == nil {
				continue
			}
			oCtx, oCancel := context.WithTimeout(ctx, 5*time.Second)
			res, err := client.ExecCommandWithRetry(oCtx, sv.Execd,
				fmt.Sprintf("wc -l < %s 2>/dev/null || echo 0", rolloutIOProbeLogPath), 2, 100*time.Millisecond)
			oCancel()
			if err == nil && res != nil {
				if n, pErr := strconv.Atoi(strings.TrimSpace(res.Stdout)); pErr == nil && n >= 0 {
					offsets[sv.ID] = n
				}
			}
		}
		return offsets
	}

	type phaseHooks struct {
		// oldPodSet, when non-empty and placementActive is true, causes incremental
		// create workers to resolve the created sandbox's Fastlet Pod before deletion
		// and count any placements landing on watched old/draining Pods.
		oldPodSet       map[string]struct{}
		oldPodMu        *sync.RWMutex
		placementActive *atomic.Bool
		// poolRef routes incremental creates in this phase to a specific SandboxPool
		// (used when pool_rollout runs against a temporary lightweight rollout pool).
		poolRef string
		// cohortOverride replaces the shared survivor slice for this phase only.
		cohortOverride []*rolloutSurvivor
	}

	runPhase := func(
		phaseName, kind, scenario string,
		pHooks *phaseHooks,
		runWindow func(phaseCtx context.Context) (*RolloutTriggerResult, error),
	) RolloutPhaseResult {
		phaseStart := time.Now()
		phaseCtx, phaseCancel := context.WithCancel(ctx)
		defer phaseCancel()

		var activeCohort []*rolloutSurvivor
		if pHooks != nil && pHooks.cohortOverride != nil {
			activeCohort = append([]*rolloutSurvivor(nil), pHooks.cohortOverride...)
		} else {
			activeCohort = append([]*rolloutSurvivor(nil), survivors...)
		}
		ioStartOffsets := snapshotSurvivorIOOffsets(activeCohort)
		var phaseExts map[string]string
		if pHooks != nil && pHooks.poolRef != "" {
			phaseExts = map[string]string{"poolRef": pHooks.poolRef}
		}

		interval := time.Duration(float64(time.Second) / spec.TargetRPS)
		if interval < 10*time.Millisecond {
			interval = 10 * time.Millisecond
		}
		workerCount := int(math.Ceil(spec.TargetRPS * 6))
		if workerCount < 2 {
			workerCount = 2
		}
		if workerCount > 64 {
			workerCount = 64
		}

		jobs := make(chan int, workerCount)
		var (
			pMu              sync.Mutex
			attempts         []rolloutCreateAttempt
			pAPIAck          []float64
			pFirstPing       []float64
			pSamples         []OperationSample
			pErrCounts       = make(map[string]int)
			pTotal           int
			pSucceeded       int
			pFailed          int
			pPending         int
			pPingTotal       int
			pPingOK          int
			pCheckedPlace    int
			pOnOldPods       int
		)

		var churnWG sync.WaitGroup
		for w := 0; w < workerCount; w++ {
			churnWG.Add(1)
			go func() {
				defer churnWG.Done()
				for seq := range jobs {
					if phaseCtx.Err() != nil {
						return
					}
					opStart := time.Now()
					// Snapshot placementActive BEFORE issuing CreateSandbox so in-flight creates
					// admitted to an old Pod prior to drainingActive flipping true do not false-fail.
					checkPlacement := stagedTrigger != nil && pHooks != nil &&
						(pHooks.placementActive == nil || pHooks.placementActive.Load())
					createCtx, createCancel := context.WithTimeout(ctx, defaultRolloutCreateTimeout)
					cRes, cErr := client.CreateSandbox(createCtx, CreateOptions{
						TemplateID:            templateID,
						Image:                 baseImage,
						ResourceLimits:        limits,
						Extensions:            phaseExts,
						ReadinessPollInterval: pollInterval,
						ReadyTimeout:          defaultRolloutCreateTimeout,
						SkipFirstExec:         true,
						Metadata: map[string]string{
							"bench-suite":  s.Name(),
							"bench-run-id": rc.RunID,
							"bench-phase":  phaseName,
							"bench-seq":    fmt.Sprintf("%d", seq),
						},
					})
					createCancel()
					opEnd := time.Now()

					checkedOld := false
					landedOnOld := false
					if cErr == nil && cRes != nil && cRes.SandboxID != "" && checkPlacement {
						hasWatchedPods := false
						if pHooks.oldPodMu != nil {
							pHooks.oldPodMu.RLock()
							hasWatchedPods = len(pHooks.oldPodSet) > 0
							pHooks.oldPodMu.RUnlock()
						} else {
							hasWatchedPods = len(pHooks.oldPodSet) > 0
						}
						if hasWatchedPods {
							plCtx, plCancel := context.WithTimeout(ctx, 3*time.Second)
							if pl, plErr := stagedTrigger.SandboxPlacement(plCtx, cRes.SandboxID); plErr == nil && pl != nil && pl.FastletPodName != "" {
								checkedOld = true
								if pHooks.oldPodMu != nil {
									pHooks.oldPodMu.RLock()
									_, landedOnOld = pHooks.oldPodSet[pl.FastletPodName]
									pHooks.oldPodMu.RUnlock()
								} else {
									_, landedOnOld = pHooks.oldPodSet[pl.FastletPodName]
								}
							}
							plCancel()
						}
					}

					if cRes != nil && cRes.SandboxID != "" {
						client.BestEffortDelete(cRes.SandboxID)
					}

					pMu.Lock()
					pTotal++
					if checkedOld {
						pCheckedPlace++
						if landedOnOld {
							pOnOldPods++
						}
					}
					if cErr != nil {
						pFailed++
						attempts = append(attempts, rolloutCreateAttempt{StartTime: opStart, EndTime: opEnd, OK: false})
						errCode := "client_error"
						sbxID := ""
						ackState := ""
						latMs := float64(opEnd.Sub(opStart).Microseconds()) / 1000.0
						if cRes != nil {
							if cRes.ErrorCode != "" {
								errCode = cRes.ErrorCode
							}
							if cRes.APIAckMs > 0 {
								latMs = cRes.APIAckMs
							}
							sbxID = cRes.SandboxID
							ackState = cRes.AckState
							if ackState == string(opensandbox.StatePending) {
								pPending++
							}
						}
						pErrCounts[errCode]++
						recordError("create_"+phaseName, errCode, sbxID, cErr.Error())
						pSamples = append(pSamples, newOperationSample("rollout_create_"+phaseName, sbxID, latMs, ackState, cErr))
					} else {
						pSucceeded++
						attempts = append(attempts, rolloutCreateAttempt{StartTime: opStart, EndTime: opEnd, OK: true})
						if cRes.AckState == string(opensandbox.StatePending) {
							pPending++
						}
						pAPIAck = append(pAPIAck, cRes.APIAckMs)
						pFirstPing = append(pFirstPing, cRes.FirstPingMs)
						pSamples = append(pSamples, newOperationSample("rollout_create_"+phaseName, cRes.SandboxID, cRes.FirstPingMs, cRes.AckState, nil))
					}
					pMu.Unlock()
				}
			}()
		}

		// Background rate-limited churn dispatcher.
		var dispatchWG sync.WaitGroup
		dispatchWG.Add(1)
		go func() {
			defer dispatchWG.Done()
			defer close(jobs)
			ticker := time.NewTicker(interval)
			defer ticker.Stop()

			seq := 0
			sendJob := func() bool {
				if phaseCtx.Err() != nil {
					return false
				}
				select {
				case jobs <- seq:
					seq++
					return true
				case <-phaseCtx.Done():
					return false
				default:
					return true
				}
			}

			if !sendJob() {
				return
			}
			for {
				select {
				case <-phaseCtx.Done():
					return
				case <-ticker.C:
					if !sendJob() {
						return
					}
				}
			}
		}()

		// Background survivor /ping probe loop.
		var probeWG sync.WaitGroup
		if len(activeCohort) > 0 {
			probeInterval := time.Duration(spec.SurvivorProbeIntervalMs) * time.Millisecond
			if probeInterval < 50*time.Millisecond {
				probeInterval = 50 * time.Millisecond
			}
			probeWG.Add(1)
			go func() {
				defer probeWG.Done()
				ticker := time.NewTicker(probeInterval)
				defer ticker.Stop()

				probeOnce := func() {
					for _, sv := range activeCohort {
						if phaseCtx.Err() != nil {
							return
						}
						pCtx, pCancel := context.WithTimeout(phaseCtx, 3*time.Second)
						sv.mu.Lock()
						execd := sv.Execd
						sv.mu.Unlock()
						err := error(nil)
						if execd != nil {
							err = execd.Ping(pCtx)
						} else {
							err = fmt.Errorf("execd client nil")
						}
						if err != nil && phaseCtx.Err() == nil {
							// Re-resolve endpoint once in case ingress/fastlet route changed during rollout.
							if fresh, rErr := client.ResolveExecd(pCtx, sv.ID); rErr == nil && fresh != nil {
								if retryErr := fresh.Ping(pCtx); retryErr == nil {
									sv.mu.Lock()
									sv.Execd = fresh
									sv.mu.Unlock()
									err = nil
								}
							}
						}
						pCancel()
						// Exclude in-flight pings canceled solely because the phase window ended.
						if err != nil && phaseCtx.Err() != nil {
							return
						}

						pMu.Lock()
						pPingTotal++
						if err == nil {
							pPingOK++
						}
						pMu.Unlock()
					}
				}

				probeOnce()
				for {
					select {
					case <-phaseCtx.Done():
						return
					case <-ticker.C:
						probeOnce()
					}
				}
			}()
		}

		// Execute the phase window (sleep for baseline/recovery, or rollout trigger for disruption).
		trigRes, trigErr := runWindow(phaseCtx)
		// Cancel phaseCtx before recording phaseEnd so buffered churn jobs stop immediately.
		phaseCancel()
		phaseEnd := time.Now()

		// Drain dispatcher, survivor probe loop, and any already-in-flight churn workers cleanly.
		dispatchWG.Wait()
		probeWG.Wait()
		churnWG.Wait()

		// Post-phase survivor liveness, filesystem marker, long-lived process, and disk IO stall collection.
		aliveAfter := 0
		longProcAlive := 0
		var (
			diskIOOps    int
			diskIOErrors int
			diskIOLats   []float64
		)
		for _, sv := range activeCohort {
			if ctx.Err() != nil {
				break
			}
			vCtx, vCancel := context.WithTimeout(ctx, 15*time.Second)
			sv.mu.Lock()
			execd := sv.Execd
			sv.mu.Unlock()

			startLine := ioStartOffsets[sv.ID] + 1
			verifyCmd := fmt.Sprintf(
				"printf 'MARKER='; cat %s; printf '\\nPROC='; if [ -f %s ] && kill -0 $(cat %s) 2>/dev/null; then echo ALIVE; else echo DEAD; fi; echo '---IOLOG---'; tail -n +%d %s 2>/dev/null || true",
				rolloutMarkerPath, rolloutIOProbePIDPath, rolloutIOProbePIDPath, startLine, rolloutIOProbeLogPath,
			)
			execRes, execErr := client.ExecCommandWithRetry(vCtx, execd, verifyCmd, 2, 150*time.Millisecond)
			if execErr != nil {
				if fresh, rErr := client.ResolveExecd(vCtx, sv.ID); rErr == nil && fresh != nil {
					execRes, execErr = client.ExecCommandWithRetry(vCtx, fresh, verifyCmd, 2, 150*time.Millisecond)
					if execErr == nil {
						sv.mu.Lock()
						sv.Execd = fresh
						sv.mu.Unlock()
					}
				}
			}
			vCancel()

			if execErr == nil && execRes != nil {
				gotMarker, procAlive, lats, ioErrs := parseSurvivorVerifyOutput(execRes.Stdout)
				if gotMarker == sv.Marker {
					aliveAfter++
					sv.Alive = true
				} else {
					sv.Alive = false
					recordError("survivor_verify_"+phaseName, "survivor_marker_mismatch", sv.ID,
						fmt.Sprintf("expected=%q got=%q", sv.Marker, gotMarker))
				}
				if sv.IOProbeStarted && procAlive {
					longProcAlive++
				} else if !sv.IOProbeStarted {
					recordError("survivor_proc_"+phaseName, "survivor_io_probe_not_started", sv.ID, "background in-VM IO probe failed to start")
				} else {
					recordError("survivor_proc_"+phaseName, "survivor_long_proc_dead", sv.ID, "background in-VM IO probe process exited unexpectedly")
				}
				diskIOOps += len(lats) + len(ioErrs)
				diskIOLats = append(diskIOLats, lats...)
				for _, eStr := range ioErrs {
					diskIOErrors++
					recordError("survivor_disk_io_"+phaseName, "survivor_disk_io_error", sv.ID, eStr)
				}
			} else {
				sv.Alive = false
				detail := "exec failed"
				code := "survivor_lost"
				if execErr != nil {
					code, _, _, _ = ClassifyError(execErr)
					if code == "" {
						code = "survivor_lost"
					}
					detail = execErr.Error()
				}
				recordError("survivor_verify_"+phaseName, code, sv.ID, detail)
			}
		}

		// Compute post-readyz create failures and post-reconnect stability for controller_rollout.
		postReadyFailures := 0
		postReconnectFailures := 0
		var postReadyRecovered *bool
		if trigRes != nil && !trigRes.ControllerReadyAt.IsZero() {
			var firstPostReadyOK time.Time
			for _, a := range attempts {
				if a.StartTime.After(trigRes.ControllerReadyAt) {
					if a.OK {
						if firstPostReadyOK.IsZero() || a.EndTime.Before(firstPostReadyOK) {
							firstPostReadyOK = a.EndTime
						}
					} else {
						postReadyFailures++
					}
				}
			}
			recovered := !firstPostReadyOK.IsZero()
			postReadyRecovered = &recovered
			if recovered {
				for _, a := range attempts {
					if !a.OK && a.StartTime.After(firstPostReadyOK) {
						postReconnectFailures++
					}
				}
			}
		}

		pMu.Lock()
		totalOps += pTotal
		succeededOps += pSucceeded
		failedOps += pFailed
		pendingAckOps += pPending
		samples = append(samples, pSamples...)
		allAPIAck = append(allAPIAck, pAPIAck...)
		allFirstPing = append(allFirstPing, pFirstPing...)
		switch kind {
		case "baseline":
			baseAPIAck = append(baseAPIAck, pAPIAck...)
			baseFirstPing = append(baseFirstPing, pFirstPing...)
		case "disruption":
			disruptAPIAck = append(disruptAPIAck, pAPIAck...)
			disruptFirstPing = append(disruptFirstPing, pFirstPing...)
		case "recovery":
			recoverAPIAck = append(recoverAPIAck, pAPIAck...)
			recoverFirstPing = append(recoverFirstPing, pFirstPing...)
		}

		createSuccPct := 0.0
		if pTotal > 0 {
			createSuccPct = float64(pSucceeded) * 100.0 / float64(pTotal)
		}
		pingOKPct := 100.0
		if pPingTotal > 0 {
			pingOKPct = float64(pPingOK) * 100.0 / float64(pPingTotal)
		} else if len(activeCohort) == 0 {
			pingOKPct = 0.0
		}

		pr := RolloutPhaseResult{
			Phase:                   phaseName,
			Kind:                    kind,
			Scenario:                scenario,
			RolloutDurationS:        phaseEnd.Sub(phaseStart).Seconds(),
			RolloutCompleted:        trigErr == nil,
			TotalCreates:                pTotal,
			SucceededCreates:            pSucceeded,
			FailedCreates:               pFailed,
			CreateSuccessPct:            createSuccPct,
			PostReadyCreateFailures:     postReadyFailures,
			PostReconnectCreateFailures: postReconnectFailures,
			PostReadyRecovered:          postReadyRecovered,
			CreatesCheckedPlacement:     pCheckedPlace,
			CreatesOnOldPods:            pOnOldPods,
			MaxOutageWindowMs:       computeMaxOutageWindowMs(attempts, phaseEnd),
			APIAck:                  report.ComputeLatencyDist(pAPIAck),
			FirstPing:               report.ComputeLatencyDist(pFirstPing),
			SurvivorTotal:           len(activeCohort),
			SurvivorAliveAfter:      aliveAfter,
			SurvivorLongProcAlive:   longProcAlive,
			SurvivorPingTotal:       pPingTotal,
			SurvivorPingOK:          pPingOK,
			SurvivorPingOKPct:       pingOKPct,
			SurvivorDiskIOOps:       diskIOOps,
			SurvivorDiskIOErrors:    diskIOErrors,
			SurvivorDiskIOMs:        report.ComputeLatencyDist(diskIOLats),
		}
		if len(pErrCounts) > 0 {
			pr.Errors = pErrCounts
		}
		pMu.Unlock()

		if trigRes != nil {
			pr.Target = trigRes.Target
			pr.TargetNode = trigRes.TargetNode
			pr.AffectedPods = trigRes.AffectedPods
			pr.OldFastletPods = trigRes.OldFastletPods
			pr.NewFastletPods = trigRes.NewFastletPods
			pr.UpgradePhases = trigRes.UpgradePhases
			pr.FinalUpgradePhase = trigRes.FinalUpgradePhase
			pr.SurgeReadySeconds = trigRes.SurgeReadySeconds
			pr.DrainCompleteSeconds = trigRes.DrainCompleteSeconds
			pr.PoolFastletPodsUnchanged = trigRes.PoolFastletPodsUnchanged
			pr.PoolRevisionUnchanged = trigRes.PoolRevisionUnchanged
			pr.UnexpectedFastletPodChanges = trigRes.UnexpectedFastletPodChanges
			pr.OldPodsDraining = trigRes.OldPodsDraining
			pr.BlockedLivelockDetected = trigRes.BlockedLivelockDetected
			if trigRes.DurationSeconds > 0 {
				pr.RolloutDurationS = trigRes.DurationSeconds
			}
			pr.RolloutCompleted = trigRes.RolloutCompleted && trigErr == nil
			pr.TriggerDetail = trigRes.Detail
		}
		if trigErr != nil {
			pr.RolloutCompleted = false
			pr.TriggerError = trigErr.Error()
			code, _, _, _ := ClassifyError(trigErr)
			if code == "" {
				code = "rollout_trigger_error"
			}
			recordError("trigger_"+phaseName, code, pr.Target, trigErr.Error())
		}

		return pr
	}

	// runStagedPoolRollout exercises the full ResourceAware SandboxPool upgrade lifecycle:
	// Stage A (inside runPhase): Surge Pods Ready -> old Pods marked Draining -> hold while
	//   verifying 0 survivor disruption and 0 new creates landing on Draining old Pods.
	// Stage B (after runPhase verifies live survivors): Pause half of old-pod survivors (writing
	//   dirty data, verifying old Pod is NOT deleted before async checkpoint publish completes),
	//   delete the remaining old-pod survivors, wait for old Pod GC + Completed, then Resume the
	//   paused cohort onto new-revision Fastlets and verify filesystem marker integrity.
	runStagedPoolRollout := func(trigOpts RolloutTriggerOptions) RolloutPhaseResult {
		targetPoolName, isTempPool, cleanupPool, prepErr := stagedTrigger.PreparePoolRolloutTarget(ctx, trigOpts)
		if prepErr != nil {
			code, _, _, _ := ClassifyError(prepErr)
			if code == "" {
				code = "rollout_trigger_error"
			}
			recordError("trigger_pool_rollout", code, trigOpts.PoolName, prepErr.Error())
			return RolloutPhaseResult{
				Phase:            "pool_rollout",
				Kind:             "disruption",
				Scenario:         "pool_rollout",
				Target:           trigOpts.PoolName,
				RolloutCompleted: false,
				TriggerError:     prepErr.Error(),
			}
		}
		defer func() {
			if cleanupPool != nil {
				if cErr := cleanupPool(); cErr != nil {
					log.Warn("temporary rollout pool cleanup failed", "pool", targetPoolName, "error", cErr)
				}
			}
		}()

		var poolSurvivors []*rolloutSurvivor
		var poolRef string
		if isTempPool {
			poolRef = targetPoolName
			poolSurvivors = createCohortSurvivors("pool_rollout", spec.SurvivorCount, targetPoolName)
			defer func() {
				for _, sv := range poolSurvivors {
					if sv != nil && sv.ID != "" {
						client.BestEffortDelete(sv.ID)
					}
				}
			}()
		}

		beginOpts := trigOpts
		beginOpts.PoolName = targetPoolName
		if isTempPool {
			beginOpts.RelaxAntiAffinity = false
		}
		session, bErr := stagedTrigger.BeginPoolRollout(ctx, beginOpts)
		if bErr != nil {
			code, _, _, _ := ClassifyError(bErr)
			if code == "" {
				code = "rollout_trigger_error"
			}
			recordError("trigger_pool_rollout", code, targetPoolName, bErr.Error())
			return RolloutPhaseResult{
				Phase:            "pool_rollout",
				Kind:             "disruption",
				Scenario:         "pool_rollout",
				Target:           targetPoolName,
				RolloutCompleted: false,
				TriggerError:     bErr.Error(),
			}
		}

		rollback := true
		defer func() {
			if fErr := session.Finish(rollback); fErr != nil {
				log.Warn("staged pool rollout cleanup failed", "target", session.Target(), "error", fErr)
			}
		}()

		oldPodSet := make(map[string]struct{}, len(session.OldFastletPods()))
		for _, p := range session.OldFastletPods() {
			oldPodSet[p] = struct{}{}
		}
		drainingPodSet := make(map[string]struct{})
		var drainingPodMu sync.RWMutex
		var drainingActive atomic.Bool
		var firstWaveDraining []string
		pHooks := &phaseHooks{
			oldPodSet:       drainingPodSet,
			oldPodMu:        &drainingPodMu,
			placementActive: &drainingActive,
			poolRef:         poolRef,
			cohortOverride:  poolSurvivors,
		}

		drainHold := time.Duration(spec.DrainHoldSeconds) * time.Second
		if drainHold <= 0 {
			drainHold = 10 * time.Second
		}

		stageAStart := time.Now()
		pr := runPhase("pool_rollout", "disruption", "pool_rollout", pHooks, func(pCtx context.Context) (*RolloutTriggerResult, error) {
			drainRes, dErr := session.WaitDraining(pCtx, trigOpts.Timeout)
			if dErr != nil {
				return drainRes, dErr
			}
			drainingPodMu.Lock()
			if drainRes != nil && len(drainRes.DrainingOldPods) > 0 {
				firstWaveDraining = append([]string(nil), drainRes.DrainingOldPods...)
				for _, p := range drainRes.DrainingOldPods {
					drainingPodSet[p] = struct{}{}
				}
			} else {
				for p := range oldPodSet {
					drainingPodSet[p] = struct{}{}
				}
			}
			drainingPodMu.Unlock()
			// From this point on, every new incremental create must avoid Draining old Pods.
			drainingActive.Store(true)
			if sErr := sleepWithContext(pCtx, drainHold); sErr != nil {
				return drainRes, sErr
			}
			return drainRes, nil
		})
		if !pr.RolloutCompleted || ctx.Err() != nil {
			return pr
		}

		// Stage B: release survivors hosted on draining old Fastlet Pods wave-by-wave
		// (supporting both maxSurge=1 sequential waves and maxSurge>=N parallel waves),
		// via natural delete (half) and Pause-migration (half), waiting for each wave's
		// draining old Pod(s) to be garbage-collected until Completed, then Resume.
		sourceCohort := survivors
		if isTempPool {
			sourceCohort = poolSurvivors
		}
		survivorsByPod := make(map[string][]*rolloutSurvivor)
		var unassignedOld []*rolloutSurvivor
		var remainingSurvivors []*rolloutSurvivor
		for _, sv := range sourceCohort {
			if !sv.Alive {
				continue
			}
			podName := sv.FastletPodName
			if podName == "" {
				plCtx, plCancel := context.WithTimeout(ctx, 5*time.Second)
				if pl, err := stagedTrigger.SandboxPlacement(plCtx, sv.ID); err == nil && pl != nil {
					podName = pl.FastletPodName
					sv.FastletPodName = pl.FastletPodName
					sv.FastletPodUID = pl.FastletPodUID
					sv.NodeName = pl.NodeName
				}
				plCancel()
			}
			if _, isOld := oldPodSet[podName]; isOld {
				survivorsByPod[podName] = append(survivorsByPod[podName], sv)
			} else if podName == "" {
				unassignedOld = append(unassignedOld, sv)
			} else {
				remainingSurvivors = append(remainingSurvivors, sv)
			}
		}
		if !isTempPool {
			survivors = remainingSurvivors
		}

		pm := &RolloutPauseMigrationResult{}
		var (
			pauseAckLats []float64
			publishLats  []float64
			resumeLats   []float64
			pausedIDs    []*rolloutSurvivor
			pauseMarkers = make(map[string]string)
			pauseSeq     int
			preservedAll = true
			checkedPres  = false
		)

		releaseCohort := func(cohort []*rolloutSurvivor) {
			if len(cohort) == 0 {
				return
			}
			pauseCount := len(cohort) / 2
			if pauseCount == 0 {
				pauseCount = 1
			}
			pauseCohort := cohort[:pauseCount]
			deleteCohort := cohort[pauseCount:]
			pm.Attempted += len(pauseCohort)

			// Delete the non-paused half first so the paused survivor(s) become the sole
			// remaining work on the draining old Pod, genuinely exercising Publishing
			// retention rather than masking premature Pod deletion behind running peers.
			for _, sv := range deleteCohort {
				client.BestEffortDelete(sv.ID)
			}

			for _, sv := range pauseCohort {
				if ctx.Err() != nil {
					break
				}
				pauseSeq++
				pMarker := fmt.Sprintf("rollout-pause-%s-%d", rc.RunID, pauseSeq)
				pauseMarkers[sv.ID] = pMarker
				prepCmd := fmt.Sprintf("printf '%%s' %s > %s", shellSingleQuote(pMarker), rolloutPauseMarkerPath)
				if spec.PauseDirtyMiB > 0 {
					prepCmd += fmt.Sprintf(" && dd if=/dev/urandom of=%s bs=1M count=%d status=none && sync", rolloutPauseDirtyPath, spec.PauseDirtyMiB)
				}
				prepCtx, prepCancel := context.WithTimeout(ctx, 30*time.Second)
				_, prepErr := client.ExecCommandWithRetry(prepCtx, sv.Execd, prepCmd, 2, 150*time.Millisecond)
				prepCancel()
				if prepErr != nil {
					recordError("pool_pause_prep", "pause_prep_error", sv.ID, prepErr.Error())
					client.BestEffortDelete(sv.ID)
					continue
				}

				pCtx, pCancel := context.WithTimeout(ctx, defaultPauseTimeout)
				var (
					pRes *PauseResult
					pErr error
				)
				if hooks.PublishWaiter != nil {
					pRes, pErr = client.PauseImmediate(pCtx, sv.ID)
				} else {
					pRes, pErr = client.Pause(pCtx, sv.ID, pollInterval, defaultPauseTimeout)
				}
				pCancel()
				if pErr != nil {
					code, _, _, _ := ClassifyError(pErr)
					recordError("pool_pause", code, sv.ID, pErr.Error())
					client.BestEffortDelete(sv.ID)
					continue
				}
				pm.PauseSucceeded++
				if pRes != nil {
					pauseAckLats = append(pauseAckLats, pRes.APIAckMs)
				}

				// Verify the survivor's own draining old Pod stays alive throughout the entire
				// async checkpoint publish window (not just a single snapshot right after POST).
				pubStart := time.Now()
				if hooks.PublishWaiter != nil {
					pubCtx, pubCancel := context.WithTimeout(ctx, defaultPauseTimeout)
					var pubErr error
					if obs, ok := hooks.PublishWaiter.(PublishingPodObserver); ok && sv.FastletPodName != "" {
						podPreserved, podChecked, err := obs.WaitSandboxPublishedWithObserver(pubCtx, sv.ID, 250*time.Millisecond, func(probeCtx context.Context) (bool, bool) {
							alive, aErr := session.PodAlive(probeCtx, sv.FastletPodName)
							if aErr != nil {
								return false, false
							}
							return alive, true
						})
						if podChecked {
							checkedPres = true
							if !podPreserved {
								preservedAll = false
							}
						}
						pubErr = err
					} else {
						if sv.FastletPodName != "" {
							if alive, aErr := session.PodAlive(ctx, sv.FastletPodName); aErr == nil {
								checkedPres = true
								if !alive {
									preservedAll = false
								}
							}
						}
						pubErr = hooks.PublishWaiter.WaitSandboxPublished(pubCtx, sv.ID, 250*time.Millisecond)
					}
					pubCancel()
					if pubErr != nil {
						code, _, _, _ := ClassifyError(pubErr)
						recordError("pool_pause_publish", code, sv.ID, pubErr.Error())
						client.BestEffortDelete(sv.ID)
						continue
					}
				} else if sv.FastletPodName != "" {
					if alive, aErr := session.PodAlive(ctx, sv.FastletPodName); aErr == nil {
						checkedPres = true
						if !alive {
							preservedAll = false
						}
					}
				}
				pm.PublishSucceeded++
				publishLats = append(publishLats, float64(time.Since(pubStart).Microseconds())/1000.0)
				pausedIDs = append(pausedIDs, sv)
			}
		}

		curDraining := firstWaveDraining
		maxWaves := len(oldPodSet) + 2
		var waveErr error
		for wave := 0; wave < maxWaves && ctx.Err() == nil; wave++ {
			var waveCohort []*rolloutSurvivor
			for _, podName := range curDraining {
				if list := survivorsByPod[podName]; len(list) > 0 {
					waveCohort = append(waveCohort, list...)
					delete(survivorsByPod, podName)
				}
			}
			if len(unassignedOld) > 0 {
				waveCohort = append(waveCohort, unassignedOld...)
				unassignedOld = nil
			}
			releaseCohort(waveCohort)

			if len(curDraining) > 0 {
				if wErr := session.WaitPodsDeleted(ctx, curDraining, trigOpts.Timeout); wErr != nil {
					waveErr = wErr
					break
				}
			}

			aliveOld, aErr := session.OldPodsAlive(ctx)
			if aErr == nil && aliveOld == 0 {
				break
			}

			nextDrain, nErr := session.WaitDraining(ctx, trigOpts.Timeout)
			if nErr != nil {
				waveErr = nErr
				break
			}
			if nextDrain == nil || len(nextDrain.DrainingOldPods) == 0 {
				break
			}
			curDraining = nextDrain.DrainingOldPods
		}
		for podName, list := range survivorsByPod {
			for _, sv := range list {
				client.BestEffortDelete(sv.ID)
			}
			delete(survivorsByPod, podName)
		}
		for _, sv := range unassignedOld {
			client.BestEffortDelete(sv.ID)
		}
		if checkedPres {
			pm.OldPodPreservedUntilPublish = &preservedAll
		}

		// 3. Wait for all draining old Fastlet Pods to be deleted and SandboxPool to reach Completed.
		var compRes *RolloutTriggerResult
		var compErr error
		if waveErr != nil {
			compErr = waveErr
		} else {
			compRes, compErr = session.WaitCompleted(ctx, trigOpts.Timeout)
		}
		if compRes != nil {
			pr.UpgradePhases = compRes.UpgradePhases
			pr.FinalUpgradePhase = compRes.FinalUpgradePhase
			pr.DrainCompleteSeconds = compRes.DrainCompleteSeconds
			if len(compRes.NewFastletPods) > 0 {
				pr.NewFastletPods = compRes.NewFastletPods
			}
			if compRes.Detail != "" {
				pr.TriggerDetail = compRes.Detail
			}
		}
		if compErr != nil {
			pr.RolloutCompleted = false
			pr.TriggerError = compErr.Error()
			code, _, _, _ := ClassifyError(compErr)
			if code == "" {
				code = "rollout_drain_timeout"
			}
			recordError("pool_drain_complete", code, session.Target(), compErr.Error())
		} else {
			pm.OldPodDeletedAfterDrain = true
			rollback = false
		}

		// 4. Resume the paused cohort onto new-revision Fastlets and verify marker integrity.
		for _, sv := range pausedIDs {
			if ctx.Err() != nil {
				break
			}
			rCtx, rCancel := context.WithTimeout(ctx, defaultReadyTimeout)
			rRes, rErr := client.Resume(rCtx, sv.ID, pollInterval, defaultReadyTimeout)
			rCancel()
			if rErr != nil || rRes == nil || rRes.Execd == nil {
				code := "resume_error"
				detail := "nil execd after resume"
				if rErr != nil {
					code, _, _, _ = ClassifyError(rErr)
					detail = rErr.Error()
				}
				recordError("pool_resume", code, sv.ID, detail)
				client.BestEffortDelete(sv.ID)
				continue
			}
			pm.ResumeSucceeded++
			resumeLats = append(resumeLats, rRes.FirstPingMs)

			// Confirm resumed sandbox landed on a NEW-revision Fastlet Pod.
			plCtx, plCancel := context.WithTimeout(ctx, 5*time.Second)
			if pl, plErr := stagedTrigger.SandboxPlacement(plCtx, sv.ID); plErr == nil && pl != nil && pl.FastletPodName != "" {
				if _, isOld := oldPodSet[pl.FastletPodName]; !isOld {
					pm.ResumedOnNewFastlet++
				} else {
					recordError("pool_resume_placement", "resumed_on_old_fastlet", sv.ID,
						fmt.Sprintf("resumed sandbox still placed on old pod %s", pl.FastletPodName))
				}
			}
			plCancel()

			// Confirm pre-pause disk marker survived Pause -> Publish -> Old Pod GC -> Resume.
			vCtx, vCancel := context.WithTimeout(ctx, 10*time.Second)
			vRes, vErr := client.ExecCommandWithRetry(vCtx, rRes.Execd, "cat "+rolloutPauseMarkerPath, 2, 150*time.Millisecond)
			vCancel()
			if vErr == nil && vRes != nil && strings.TrimSpace(vRes.Stdout) == pauseMarkers[sv.ID] {
				pm.MarkerIntact++
			} else {
				detail := "pause marker mismatch"
				if vErr != nil {
					detail = vErr.Error()
				}
				recordError("pool_resume_marker", "pause_marker_mismatch", sv.ID, detail)
			}

			// Clean up resumed sandbox so the pool is idle before Finish restores podAntiAffinity.
			client.BestEffortDelete(sv.ID)
		}

		pm.PauseAckMs = report.ComputeLatencyDist(pauseAckLats)
		pm.PublishMs = report.ComputeLatencyDist(publishLats)
		pm.ResumeFirstPingMs = report.ComputeLatencyDist(resumeLats)
		pr.PauseMigration = pm
		pr.RolloutDurationS = time.Since(stageAStart).Seconds()
		return pr
	}

	var phases []RolloutPhaseResult

	// 1. Baseline phase (steady create/delete churn + survivor probing without disruption).
	replenishSurvivors("baseline")
	if spec.BaselineSeconds > 0 && ctx.Err() == nil {
		baseDur := time.Duration(spec.BaselineSeconds) * time.Second
		phases = append(phases, runPhase("baseline", "baseline", "", nil, func(pCtx context.Context) (*RolloutTriggerResult, error) {
			if err := sleepWithContext(pCtx, baseDur); err != nil {
				return nil, err
			}
			return &RolloutTriggerResult{
				DurationSeconds:  baseDur.Seconds(),
				RolloutCompleted: true,
				Detail:           fmt.Sprintf("steady baseline window (%s)", baseDur),
			}, nil
		}))
	}

	// 2. Disruption scenarios.
	for _, scenario := range spec.Scenarios {
		if ctx.Err() != nil {
			break
		}
		replenishSurvivors(scenario)

		sc := scenario
		relaxAA := true
		if spec.RelaxAntiAffinityForPoolRollout != nil {
			relaxAA = *spec.RelaxAntiAffinityForPoolRollout
		}
		trigOpts := RolloutTriggerOptions{
			PoolName:          spec.PoolName,
			DaemonSetName:     spec.DaemonSetName,
			DeploymentName:    spec.ControllerDeploymentName,
			Timeout:           time.Duration(spec.RolloutTimeoutSeconds) * time.Second,
			ColocationHold:    time.Duration(spec.ColocationHoldSeconds) * time.Second,
			BlockedObserve:    time.Duration(spec.BlockedObserveSeconds) * time.Second,
			RelaxAntiAffinity: relaxAA,
		}

		if sc == "pool_rollout" && stagedTrigger != nil {
			// Clear shared primary-pool survivors on the node we may temporarily isolate so
			// primary-pool isolation never kills an active survivor; pool_rollout provisions
			// its own survivors on the rollout pool and replenishSurvivors restores shared
			// survivors for subsequent scenarios.
			if len(survivors) > 0 {
				var targetNode string
				nodeCounts := make(map[string]int)
				for _, sv := range survivors {
					if sv.Alive && sv.NodeName != "" {
						nodeCounts[sv.NodeName]++
					}
				}
				minCnt := math.MaxInt
				for n, cnt := range nodeCounts {
					if cnt < minCnt || (cnt == minCnt && n < targetNode) {
						minCnt = cnt
						targetNode = n
					}
				}
				if targetNode != "" {
					trigOpts.NodeName = targetNode
					var kept []*rolloutSurvivor
					for _, sv := range survivors {
						if sv.NodeName == targetNode {
							client.BestEffortDelete(sv.ID)
						} else {
							kept = append(kept, sv)
						}
					}
					survivors = kept
				}
			}
			phases = append(phases, runStagedPoolRollout(trigOpts))
			continue
		}

		var restoreColocNode func() error
		if sc == "multi_fastlet_colocation" && len(survivors) > 0 {
			// Pick the node with the fewest shared survivors, release only survivors on that
			// node, and pre-isolate it (when primary pool uses symmetric podAntiAffinity)
			// BEFORE runPhase starts background churn so primary Fastlet deletion never
			// disrupts an in-flight churn sandbox or leaves orphaned ublk devices.
			var targetNode string
			nodeCounts := make(map[string]int)
			for _, sv := range survivors {
				if sv.Alive && sv.NodeName != "" {
					nodeCounts[sv.NodeName]++
				}
			}
			if len(nodeCounts) >= 2 {
				minCnt := math.MaxInt
				for n, cnt := range nodeCounts {
					if cnt < minCnt || (cnt == minCnt && n < targetNode) {
						minCnt = cnt
						targetNode = n
					}
				}
				if targetNode != "" {
					trigOpts.NodeName = targetNode
					var kept []*rolloutSurvivor
					for _, sv := range survivors {
						if sv.NodeName == targetNode {
							client.BestEffortDelete(sv.ID)
						} else {
							kept = append(kept, sv)
						}
					}
					survivors = kept
					if stagedTrigger != nil {
						restoreFn, prepErr := stagedTrigger.PrepareColocationNode(ctx, trigOpts.PoolName, targetNode)
						if prepErr != nil {
							code, _, _, _ := ClassifyError(prepErr)
							if code == "" {
								code = "rollout_trigger_error"
							}
							recordError("trigger_multi_fastlet_colocation", code, targetNode, prepErr.Error())
							phases = append(phases, RolloutPhaseResult{
								Phase:            sc,
								Kind:             "disruption",
								Scenario:         sc,
								TargetNode:       targetNode,
								RolloutCompleted: false,
								TriggerError:     prepErr.Error(),
							})
							continue
						}
						restoreColocNode = restoreFn
					}
				}
			}
		}

		var pHooks *phaseHooks
		if sc == "pool_rollout_blocked" && stagedTrigger != nil {
			oldPodSet := make(map[string]struct{})
			if names, lErr := stagedTrigger.PoolFastletPods(ctx, trigOpts.PoolName); lErr == nil {
				for _, n := range names {
					if n != "" {
						oldPodSet[n] = struct{}{}
					}
				}
			}
			for _, sv := range survivors {
				if sv.FastletPodName != "" {
					oldPodSet[sv.FastletPodName] = struct{}{}
				}
			}
			if len(oldPodSet) > 0 {
				var active atomic.Bool
				active.Store(true)
				pHooks = &phaseHooks{
					oldPodSet:       oldPodSet,
					placementActive: &active,
				}
			}
		}

		phases = append(phases, runPhase(sc, "disruption", sc, pHooks, func(pCtx context.Context) (*RolloutTriggerResult, error) {
			return hooks.RolloutTrigger.TriggerRollout(pCtx, sc, trigOpts)
		}))
		if restoreColocNode != nil {
			if rErr := restoreColocNode(); rErr != nil {
				log.Warn("restore node after multi_fastlet_colocation failed", "node", trigOpts.NodeName, "error", rErr)
			}
		}
	}

	// 3. Post-rollout steady-state recovery phase.
	if spec.PostRolloutSeconds > 0 && ctx.Err() == nil {
		replenishSurvivors("post_rollout")
		postDur := time.Duration(spec.PostRolloutSeconds) * time.Second
		phases = append(phases, runPhase("post_rollout", "recovery", "", nil, func(pCtx context.Context) (*RolloutTriggerResult, error) {
			if err := sleepWithContext(pCtx, postDur); err != nil {
				return nil, err
			}
			return &RolloutTriggerResult{
				DurationSeconds:  postDur.Seconds(),
				RolloutCompleted: true,
				Detail:           fmt.Sprintf("post-rollout recovery window (%s)", postDur),
			}, nil
		}))
	}

	durationSec := time.Since(suiteStart).Seconds()
	achievedRPS := 0.0
	if durationSec > 0 {
		achievedRPS = float64(succeededOps) / durationSec
	}

	worstOutageMs := 0.0
	worstDiskIOStallMs := 0.0
	minCreateSuccessPct := 100.0
	hasDisruptionPhase := false
	totalSurvivorDrops := 0
	totalLongProcDrops := 0
	totalDiskIOErrors := 0
	postRolloutSuccessPct := 0.0
	var failureReasons []string

	for _, ph := range phases {
		if !ph.RolloutCompleted || ph.TriggerError != "" {
			failureReasons = append(failureReasons, fmt.Sprintf("%s: rollout did not complete (%s)", ph.Phase, ph.TriggerError))
		}
		if ph.SurvivorDiskIOMs.MaxMs > worstDiskIOStallMs {
			worstDiskIOStallMs = ph.SurvivorDiskIOMs.MaxMs
		}
		if ph.SurvivorDiskIOErrors > 0 {
			totalDiskIOErrors += ph.SurvivorDiskIOErrors
			failureReasons = append(failureReasons, fmt.Sprintf("%s: %d survivor disk IO error(s)", ph.Phase, ph.SurvivorDiskIOErrors))
		}
		if ph.SurvivorTotal > ph.SurvivorAliveAfter {
			drops := ph.SurvivorTotal - ph.SurvivorAliveAfter
			totalSurvivorDrops += drops
			failureReasons = append(failureReasons, fmt.Sprintf("%s: %d/%d survivor(s) lost", ph.Phase, drops, ph.SurvivorTotal))
		}
		if ph.SurvivorTotal > ph.SurvivorLongProcAlive {
			drops := ph.SurvivorTotal - ph.SurvivorLongProcAlive
			totalLongProcDrops += drops
			failureReasons = append(failureReasons, fmt.Sprintf("%s: %d/%d survivor background process(es) died", ph.Phase, drops, ph.SurvivorTotal))
		}

		if ph.Kind == "disruption" {
			hasDisruptionPhase = true
			if ph.MaxOutageWindowMs > worstOutageMs {
				worstOutageMs = ph.MaxOutageWindowMs
			}
			if ph.TotalCreates > 0 && ph.Scenario != "controller_rollout" && ph.CreateSuccessPct < minCreateSuccessPct {
				minCreateSuccessPct = ph.CreateSuccessPct
			}
		}
		if ph.Kind == "recovery" {
			postRolloutSuccessPct = ph.CreateSuccessPct
		}

		switch ph.Scenario {
		case "controller_rollout":
			// Single-replica Recreate in-window create errors (and client gRPC reconnect
			// backoff immediately after Ready) are reported in failed_creates /
			// post_ready_create_failures; hard-fail on pool churn, survivor disruption,
			// failure to recover within the post-ready hold, or post-reconnect errors.
			if ph.PoolFastletPodsUnchanged != nil && !*ph.PoolFastletPodsUnchanged {
				failureReasons = append(failureReasons, fmt.Sprintf("controller_rollout: unexpected SandboxPool Fastlet Pod churn (%d pod diff)", ph.UnexpectedFastletPodChanges))
			}
			if ph.PoolRevisionUnchanged != nil && !*ph.PoolRevisionUnchanged {
				failureReasons = append(failureReasons, "controller_rollout: unexpected SandboxPool fastletRevision change")
			}
			if ph.SurvivorPingTotal > 0 && ph.SurvivorPingOK < ph.SurvivorPingTotal {
				failureReasons = append(failureReasons, fmt.Sprintf("controller_rollout: survivor ping disrupted (%d/%d ok)", ph.SurvivorPingOK, ph.SurvivorPingTotal))
			}
			if ph.PostReadyRecovered != nil && !*ph.PostReadyRecovered {
				failureReasons = append(failureReasons, "controller_rollout: creates did not recover within post-ready settle hold")
			}
			if ph.PostReconnectCreateFailures > 0 {
				failureReasons = append(failureReasons, fmt.Sprintf("controller_rollout: %d create(s) failed after FastPath reconnected", ph.PostReconnectCreateFailures))
			}
		case "pool_rollout":
			if ph.FailedCreates > 0 {
				failureReasons = append(failureReasons, fmt.Sprintf("pool_rollout: %d incremental create(s) failed", ph.FailedCreates))
			}
			if ph.CreatesOnOldPods > 0 {
				failureReasons = append(failureReasons, fmt.Sprintf("pool_rollout: %d create(s) landed on Draining old Fastlet Pod(s)", ph.CreatesOnOldPods))
			}
			if ph.SurvivorPingTotal > 0 && ph.SurvivorPingOK < ph.SurvivorPingTotal {
				failureReasons = append(failureReasons, fmt.Sprintf("pool_rollout: survivor ping disrupted while Draining (%d/%d ok)", ph.SurvivorPingOK, ph.SurvivorPingTotal))
			}
			if pm := ph.PauseMigration; pm != nil && pm.Attempted > 0 {
				if pm.OldPodPreservedUntilPublish != nil && !*pm.OldPodPreservedUntilPublish {
					failureReasons = append(failureReasons, "pool_rollout: old Fastlet Pod disappeared before Pause checkpoint publish completed")
				}
				if !pm.OldPodDeletedAfterDrain {
					failureReasons = append(failureReasons, "pool_rollout: draining old Fastlet Pods were not deleted after survivors released")
				}
				if pm.PauseSucceeded < pm.Attempted || pm.PublishSucceeded < pm.Attempted ||
					pm.ResumeSucceeded < pm.Attempted || pm.MarkerIntact < pm.Attempted ||
					pm.ResumedOnNewFastlet < pm.Attempted {
					failureReasons = append(failureReasons, fmt.Sprintf(
						"pool_rollout: pause-migration incomplete (attempted=%d pause=%d publish=%d resume=%d marker=%d new_fastlet=%d)",
						pm.Attempted, pm.PauseSucceeded, pm.PublishSucceeded, pm.ResumeSucceeded, pm.MarkerIntact, pm.ResumedOnNewFastlet))
				}
			}
		case "pool_rollout_blocked":
			if ph.BlockedLivelockDetected {
				failureReasons = append(failureReasons, fmt.Sprintf(
					"pool_rollout_blocked: full-node podAntiAffinity livelock detected (phase=Blocked, old_pods_draining=0, creates_on_old_pods=%d)",
					ph.CreatesOnOldPods))
			}
			if ph.FailedCreates > 0 {
				failureReasons = append(failureReasons, fmt.Sprintf("pool_rollout_blocked: %d incremental create(s) failed", ph.FailedCreates))
			}
		default:
			if ph.FailedCreates > 0 {
				failureReasons = append(failureReasons, fmt.Sprintf("%s: %d create(s) failed", ph.Phase, ph.FailedCreates))
			}
		}
	}
	if !hasDisruptionPhase {
		minCreateSuccessPct = 0.0
	}

	status := "passed"
	if totalOps == 0 || survivorSetupFailures > 0 || len(failureReasons) > 0 || ctx.Err() != nil {
		status = "failed"
	}

	baseAckDist := report.ComputeLatencyDist(baseAPIAck)
	basePingDist := report.ComputeLatencyDist(baseFirstPing)

	res := &report.SuiteResult{
		Name:               s.Name(),
		Status:             status,
		StartedAt:          suiteStart,
		DurationSeconds:    durationSec,
		ThroughputRPS:      achievedRPS,
		TotalOps:           totalOps,
		SucceededOps:       succeededOps,
		FailedOps:          failedOps,
		PendingFallbackOps: pendingAckOps,
		Latencies: map[string]report.LatencyDist{
			"t_api_ack":               report.ComputeLatencyDist(allAPIAck),
			"t_first_ping":            report.ComputeLatencyDist(allFirstPing),
			"baseline_t_api_ack":      baseAckDist,
			"baseline_t_first_ping":   basePingDist,
			"disruption_t_api_ack":    report.ComputeLatencyDist(disruptAPIAck),
			"disruption_t_first_ping": report.ComputeLatencyDist(disruptFirstPing),
			"recovery_t_api_ack":      report.ComputeLatencyDist(recoverAPIAck),
			"recovery_t_first_ping":   report.ComputeLatencyDist(recoverFirstPing),
		},
		Extra: map[string]any{
			"scenarios":                       spec.Scenarios,
			"target_rps":                      spec.TargetRPS,
			"survivor_count":                  spec.SurvivorCount,
			"disk_io_probe_interval_ms":       spec.DiskIOProbeIntervalMs,
			"pause_dirty_mib":                 spec.PauseDirtyMiB,
			"pool_name":                       spec.PoolName,
			"daemonset_name":                  spec.DaemonSetName,
			"controller_deployment_name":      spec.ControllerDeploymentName,
			"phases":                          phases,
			"worst_max_outage_window_ms":      worstOutageMs,
			"worst_survivor_disk_io_stall_ms": worstDiskIOStallMs,
			"min_create_success_pct":          minCreateSuccessPct,
			"total_survivor_drops":            totalSurvivorDrops,
			"total_long_proc_drops":           totalLongProcDrops,
			"total_survivor_disk_io_errors":   totalDiskIOErrors,
			"survivor_setup_failures":         survivorSetupFailures,
			"baseline_api_ack_p99_ms":         baseAckDist.P99Ms,
			"baseline_first_ping_p99_ms":      basePingDist.P99Ms,
			"post_rollout_create_success_pct": postRolloutSuccessPct,
			"failure_reasons":                 failureReasons,
		},
	}
	errMu.Lock()
	if len(errCounts) > 0 {
		res.Errors = errCounts
	}
	if len(errByOp) > 0 {
		res.ErrorsByOperation = errByOp
	}
	if len(errSamples) > 0 {
		res.ErrorSamples = errSamples
	}
	errMu.Unlock()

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

// buildInVMDiskIOProbeCommand constructs a lightweight background probe that performs
// periodic 4 KiB write+fsync operations directly against the sandbox rootfs inside the VM,
// logging per-operation wall-clock latency (capturing ublk user-recovery I/O quiesce stalls
// and EIO errors) while also acting as a long-lived in-VM process continuity canary.
func buildInVMDiskIOProbeCommand(intervalSec float64) string {
	py := fmt.Sprintf(`import os, time
p, logp, pidp = %q, %q, %q
with open(pidp, "w") as f:
    f.write(str(os.getpid()))
buf = b"x" * 4096
while True:
    t0 = time.monotonic()
    ts = int(time.time() * 1000)
    err = ""
    try:
        fd = os.open(p, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o644)
        try:
            os.write(fd, buf)
            os.fsync(fd)
        finally:
            os.close(fd)
    except Exception as e:
        err = (type(e).__name__ + ":" + str(e).replace("\n", " "))[:80]
    dt = (time.monotonic() - t0) * 1000.0
    try:
        with open(logp, "a") as lf:
            lf.write(f"{ts} {dt:.3f} {err}\n")
    except Exception:
        pass
    time.sleep(%.3f)
`, rolloutIOProbeDataPath, rolloutIOProbeLogPath, rolloutIOProbePIDPath, intervalSec)
	return fmt.Sprintf("python3 -c %s >/dev/null 2>&1", shellSingleQuote(py))
}

func parseSurvivorVerifyOutput(stdout string) (marker string, procAlive bool, ioLats []float64, ioErrs []string) {
	inLog := false
	for _, rawLine := range strings.Split(stdout, "\n") {
		line := strings.TrimSpace(rawLine)
		if !inLog {
			if line == "---IOLOG---" {
				inLog = true
				continue
			}
			if strings.HasPrefix(line, "MARKER=") {
				marker = strings.TrimPrefix(line, "MARKER=")
			} else if strings.HasPrefix(line, "PROC=") {
				procAlive = strings.TrimPrefix(line, "PROC=") == "ALIVE"
			}
			continue
		}
		if line == "" {
			continue
		}
		fields := strings.SplitN(line, " ", 3)
		if len(fields) < 2 {
			continue
		}
		if len(fields) >= 3 && strings.TrimSpace(fields[2]) != "" {
			ioErrs = append(ioErrs, strings.TrimSpace(fields[2]))
			continue
		}
		if lat, err := strconv.ParseFloat(fields[1], 64); err == nil && lat >= 0 {
			ioLats = append(ioLats, lat)
		}
	}
	return marker, procAlive, ioLats, ioErrs
}

// computeMaxOutageWindowMs calculates the longest contiguous wall-clock failure streak
// (in milliseconds) across create attempts. Recovery boundaries are derived from the
// earliest completed successful outcome at or after the outage began so slow, still-in-flight
// failures cannot inflate the outage past a proven recovery.
func computeMaxOutageWindowMs(attempts []rolloutCreateAttempt, phaseEnd time.Time) float64 {
	if len(attempts) == 0 {
		return 0
	}
	ordered := make([]rolloutCreateAttempt, len(attempts))
	copy(ordered, attempts)
	sort.Slice(ordered, func(i, j int) bool {
		if !ordered[i].StartTime.Equal(ordered[j].StartTime) {
			return ordered[i].StartTime.Before(ordered[j].StartTime)
		}
		if !ordered[i].EndTime.Equal(ordered[j].EndTime) {
			return ordered[i].EndTime.Before(ordered[j].EndTime)
		}
		return !ordered[i].OK && ordered[j].OK
	})

	// minOKEnd[i] stores the earliest completion time among all successful attempts at index >= i.
	minOKEnd := make([]time.Time, len(ordered))
	var earliest time.Time
	for i := len(ordered) - 1; i >= 0; i-- {
		if ordered[i].OK {
			if earliest.IsZero() || ordered[i].EndTime.Before(earliest) {
				earliest = ordered[i].EndTime
			}
		}
		minOKEnd[i] = earliest
	}

	var (
		inOutage    bool
		streakStart time.Time
		lastFailEnd time.Time
		maxOutageMs float64
	)

	recordStreak := func(endT time.Time) {
		if !inOutage {
			return
		}
		if endT.Before(streakStart) {
			endT = streakStart
		}
		durMs := float64(endT.Sub(streakStart).Microseconds()) / 1000.0
		if durMs > maxOutageMs {
			maxOutageMs = durMs
		}
		inOutage = false
	}

	for i, a := range ordered {
		if !a.OK {
			if !inOutage {
				inOutage = true
				streakStart = a.StartTime
				lastFailEnd = a.EndTime
			} else if a.EndTime.After(lastFailEnd) {
				lastFailEnd = a.EndTime
			}
		} else if inOutage {
			recoveryEnd := minOKEnd[i]
			if recoveryEnd.IsZero() {
				recoveryEnd = a.EndTime
			}
			recordStreak(recoveryEnd)
		}
	}
	if inOutage {
		endT := phaseEnd
		if endT.IsZero() || endT.Before(streakStart) {
			endT = lastFailEnd
		}
		recordStreak(endT)
	}
	return maxOutageMs
}

// shellSingleQuote wraps s in POSIX single quotes so characters like $(), backticks,
// and variable expansions are treated literally by sh.
func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func defaultRolloutDisruptionSpec() *profile.RolloutDisruptionSuiteSpec {
	relax := true
	return &profile.RolloutDisruptionSuiteSpec{
		Scenarios: []string{
			"controller_rollout",
			"pool_rollout_blocked",
			"pool_rollout",
			"multi_fastlet_colocation",
			"daemonset_rollout",
		},
		TargetRPS:                       2.0,
		BaselineSeconds:                 10,
		PostRolloutSeconds:              10,
		RolloutTimeoutSeconds:           180,
		ColocationHoldSeconds:           10,
		DrainHoldSeconds:                10,
		BlockedObserveSeconds:           45,
		SurvivorCount:                   6,
		SurvivorProbeIntervalMs:         500,
		DiskIOProbeIntervalMs:           200,
		PauseDirtyMiB:                   16,
		DaemonSetName:                   "firecracker-runtime",
		ControllerDeploymentName:        "fast-sandbox-controller",
		RelaxAntiAffinityForPoolRollout: &relax,
		ReadinessPollMs:                 10,
	}
}

func mergeRolloutDisruptionSpec(dst, src *profile.RolloutDisruptionSuiteSpec) {
	if len(src.Scenarios) > 0 {
		dst.Scenarios = append([]string(nil), src.Scenarios...)
	}
	if src.TargetRPS > 0 {
		dst.TargetRPS = src.TargetRPS
	}
	if src.BaselineSeconds > 0 {
		dst.BaselineSeconds = src.BaselineSeconds
	}
	if src.PostRolloutSeconds > 0 {
		dst.PostRolloutSeconds = src.PostRolloutSeconds
	}
	if src.RolloutTimeoutSeconds > 0 {
		dst.RolloutTimeoutSeconds = src.RolloutTimeoutSeconds
	}
	if src.ColocationHoldSeconds > 0 {
		dst.ColocationHoldSeconds = src.ColocationHoldSeconds
	}
	if src.DrainHoldSeconds > 0 {
		dst.DrainHoldSeconds = src.DrainHoldSeconds
	}
	if src.BlockedObserveSeconds > 0 {
		dst.BlockedObserveSeconds = src.BlockedObserveSeconds
	}
	if src.SurvivorCount > 0 {
		dst.SurvivorCount = src.SurvivorCount
	}
	if src.SurvivorProbeIntervalMs > 0 {
		dst.SurvivorProbeIntervalMs = src.SurvivorProbeIntervalMs
	}
	if src.DiskIOProbeIntervalMs > 0 {
		dst.DiskIOProbeIntervalMs = src.DiskIOProbeIntervalMs
	}
	if src.PauseDirtyMiB > 0 {
		dst.PauseDirtyMiB = src.PauseDirtyMiB
	}
	if strings.TrimSpace(src.PoolName) != "" {
		dst.PoolName = strings.TrimSpace(src.PoolName)
	}
	if strings.TrimSpace(src.DaemonSetName) != "" {
		dst.DaemonSetName = strings.TrimSpace(src.DaemonSetName)
	}
	if strings.TrimSpace(src.ControllerDeploymentName) != "" {
		dst.ControllerDeploymentName = strings.TrimSpace(src.ControllerDeploymentName)
	}
	if src.RelaxAntiAffinityForPoolRollout != nil {
		v := *src.RelaxAntiAffinityForPoolRollout
		dst.RelaxAntiAffinityForPoolRollout = &v
	}
	if src.ReadinessPollMs > 0 {
		dst.ReadinessPollMs = src.ReadinessPollMs
	}
}

func truncateString(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxLen || maxLen <= 0 {
		return s
	}
	return s[:maxLen] + "..."
}
