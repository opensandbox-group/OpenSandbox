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
	Attempted                   int                `json:"attempted"`
	PauseSucceeded              int                `json:"pause_succeeded"`
	PublishSucceeded            int                `json:"publish_succeeded"`
	ResumeSucceeded             int                `json:"resume_succeeded"`
	MarkerIntact                int                `json:"marker_intact"`
	MemProcessIntact            int                `json:"mem_process_intact,omitempty"`
	EgressPolicyIntact          int                `json:"egress_policy_intact,omitempty"`
	VaultIntact                 int                `json:"vault_intact,omitempty"`
	ResumedOnNewFastlet         int                `json:"resumed_on_new_fastlet"`
	ResumedOnNewNode            int                `json:"resumed_on_new_node,omitempty"`
	OldPodPreservedUntilPublish *bool              `json:"old_pod_preserved_until_publish,omitempty"`
	OldPodDeletedAfterDrain     bool               `json:"old_pod_deleted_after_drain"`
	PauseAckMs                  report.LatencyDist `json:"pause_ack_ms"`
	PublishMs                   report.LatencyDist `json:"publish_ms"`
	ResumeFirstPingMs           report.LatencyDist `json:"resume_first_ping_ms"`
}

// RolloutPhaseResult captures black-box availability, outage duration, latency,
// survivor data-plane/block-I/O/process continuity, upgrade state machine transitions,
// and Pause-drain migration verification for a single rollout-disruption phase.
type RolloutPhaseResult struct {
	Phase                       string                           `json:"phase"`
	Kind                        string                           `json:"kind"` // baseline | disruption | recovery
	Scenario                    string                           `json:"scenario,omitempty"`
	Target                      string                           `json:"target,omitempty"`
	TargetNode                  string                           `json:"target_node,omitempty"`
	AffectedPods                []string                         `json:"affected_pods,omitempty"`
	OldFastletPods              []string                         `json:"old_fastlet_pods,omitempty"`
	NewFastletPods              []string                         `json:"new_fastlet_pods,omitempty"`
	RolloutDurationS            float64                          `json:"rollout_duration_s"`
	RolloutCompleted            bool                             `json:"rollout_completed"`
	UpgradePhases               []string                         `json:"upgrade_phases,omitempty"`
	FinalUpgradePhase           string                           `json:"final_upgrade_phase,omitempty"`
	SurgeReadySeconds           float64                          `json:"surge_ready_seconds,omitempty"`
	DrainCompleteSeconds        float64                          `json:"drain_complete_seconds,omitempty"`
	PoolFastletPodsUnchanged    *bool                            `json:"pool_fastlet_pods_unchanged,omitempty"`
	PoolRevisionUnchanged       *bool                            `json:"pool_revision_unchanged,omitempty"`
	UnexpectedFastletPodChanges int                              `json:"unexpected_fastlet_pod_changes,omitempty"`
	OldPodsDraining             int                              `json:"old_pods_draining,omitempty"`
	BlockedLivelockDetected     bool                             `json:"blocked_livelock_detected,omitempty"`
	TriggerDetail               string                           `json:"trigger_detail,omitempty"`
	TriggerError                string                           `json:"trigger_error,omitempty"`
	TotalCreates                int                              `json:"total_creates"`
	SucceededCreates            int                              `json:"succeeded_creates"`
	FailedCreates               int                              `json:"failed_creates"`
	CreateSuccessPct            float64                          `json:"create_success_pct"`
	PostReadyCreateFailures     int                              `json:"post_ready_create_failures,omitempty"`
	PostReconnectCreateFailures int                              `json:"post_reconnect_create_failures,omitempty"`
	PostReadyRecovered          *bool                            `json:"post_ready_recovered,omitempty"`
	CreatesCheckedPlacement     int                              `json:"creates_checked_placement,omitempty"`
	CreatesOnOldPods            int                              `json:"creates_on_old_pods,omitempty"`
	MaxOutageWindowMs           float64                          `json:"max_outage_window_ms"`
	APIAck                      report.LatencyDist               `json:"t_api_ack"`
	FirstPing                   report.LatencyDist               `json:"t_first_ping"`
	SurvivorTotal               int                              `json:"survivor_total"`
	SurvivorAliveAfter          int                              `json:"survivor_alive_after"`
	SurvivorLongProcAlive       int                              `json:"survivor_long_proc_alive"`
	SurvivorPingTotal           int                              `json:"survivor_ping_total"`
	SurvivorPingOK              int                              `json:"survivor_ping_ok"`
	SurvivorPingOKPct           float64                          `json:"survivor_ping_ok_pct"`
	SurvivorDiskIOOps           int                              `json:"survivor_disk_io_ops"`
	SurvivorDiskIOErrors        int                              `json:"survivor_disk_io_errors"`
	SurvivorDiskIOMs            report.LatencyDist               `json:"survivor_disk_io_ms"`
	EgressContinuity            *RolloutEgressContinuityResult   `json:"egress_continuity,omitempty"`
	ControllerInflight          *RolloutControllerInflightResult `json:"controller_inflight,omitempty"`
	PauseMigration              *RolloutPauseMigrationResult     `json:"pause_migration,omitempty"`
	Errors                      map[string]int                   `json:"errors,omitempty"`
}

type rolloutCreateAttempt struct {
	StartTime time.Time
	EndTime   time.Time
	OK        bool
}

type rolloutSurvivor struct {
	mu              sync.Mutex
	ID              string
	Marker          string
	Execd           *opensandbox.ExecdClient
	FastletPodName  string
	FastletPodUID   string
	NodeName        string
	VaultSecret     string
	HasEgressPolicy bool
	HasVault        bool
	Alive           bool
	IOProbeStarted  bool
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
		allCreatedMu          sync.Mutex
		survivors             []*rolloutSurvivor
		survivorSeq           atomic.Int64
		survivorSetupFailures atomic.Int64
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

	addCreatedSandbox := func(id string) {
		if id == "" {
			return
		}
		allCreatedMu.Lock()
		allCreatedSurvivors = append(allCreatedSurvivors, id)
		allCreatedMu.Unlock()
	}

	defer func() {
		allCreatedMu.Lock()
		ids := append([]string(nil), allCreatedSurvivors...)
		allCreatedMu.Unlock()
		seen := make(map[string]struct{}, len(ids))
		for _, id := range ids {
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

	// Optional in-process HTTP echo server for Egress NetworkPolicy + Credential Vault
	// continuity probes (allow target = ClusterIP echoHost:80 with Bearer Vault injection;
	// deny canary = Runner Pod direct IP:<echoPort> which must stay blocked by default-deny).
	egressVerifyEnabled := spec.EgressVerify == nil || *spec.EgressVerify
	echoHost := strings.TrimSpace(spec.EchoServiceHost)
	if echoHost == "" {
		echoHost = strings.TrimSpace(hooks.EgressEchoHost)
	}
	echoListenPort := spec.EchoListenPort
	if echoListenPort <= 0 {
		echoListenPort = defaultEgressScaleEchoListenPort
	}
	var (
		echoSrv      *egressEchoServer
		egressActive bool
		allowEchoURL string
		denyEchoURL  string
	)
	if egressVerifyEnabled && echoHost != "" {
		srv, srvErr := startEgressEchoServer(echoListenPort)
		if srvErr != nil {
			log.Warn("rollout-disruption failed to start local egress echo server; skipping egress/vault probes", "port", echoListenPort, "error", srvErr)
		} else {
			echoSrv = srv
			defer echoSrv.Close()
			egressActive = true
			allowEchoURL = fmt.Sprintf("http://%s/echo?suite=rollout", echoHost)
			if podIP := detectLocalIPv4(); podIP != "" {
				denyEchoURL = fmt.Sprintf("http://%s:%d/echo?suite=rollout-deny", podIP, echoListenPort)
			}
			log.Info("rollout-disruption egress/vault continuity verification enabled", "echoHost", echoHost, "denyURL", denyEchoURL)
		}
	}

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
	ioWriteKiB := spec.DiskIOWriteKiB
	if ioWriteKiB <= 0 {
		ioWriteKiB = 4
	}

	startSurvivorIOProbe := func(sv *rolloutSurvivor) {
		if sv == nil || sv.Execd == nil || sv.IOProbeStarted {
			return
		}
		cmd := buildInVMDiskIOProbeCommand(ioIntervalS, ioWriteKiB)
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

	// createCohortSurvivors provisions count live survivor sandboxes concurrently, optionally
	// pinned to a specific SandboxPool via extensions.poolRef, and configures Egress
	// NetworkPolicy + Credential Vault when egressActive is true.
	createCohortSurvivors := func(phaseLabel string, count int, poolRef string) []*rolloutSurvivor {
		if count <= 0 {
			return nil
		}
		createConc := spec.SurvivorCreateConcurrency
		if createConc <= 0 {
			createConc = 8
		}
		if createConc > count {
			createConc = count
		}
		var (
			cohort   = make([]*rolloutSurvivor, 0, count)
			cohortMu sync.Mutex
			sem      = make(chan struct{}, createConc)
			wg       sync.WaitGroup
		)
		for i := 0; i < count; i++ {
			if ctx.Err() != nil {
				break
			}
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				if ctx.Err() != nil {
					return
				}
				seq := survivorSeq.Add(1)
				marker := fmt.Sprintf("rollout-survivor-%s-%d", rc.RunID, seq)
				var exts map[string]string
				if poolRef != "" {
					exts = map[string]string{"poolRef": poolRef}
				}
				cOpts := CreateOptions{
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
				}
				if egressActive {
					cOpts.NetworkPolicy = buildRolloutSurvivorNetworkPolicy(echoHost)
					// On template-based fast-sandbox pools, egress transparent MITM proxy is
					// configured at the pool level and opensandbox-server rejects combining
					// credentialProxy with templateId.
					if templateID == "" {
						cOpts.CredentialProxy = &opensandbox.CredentialProxyConfig{Enabled: true}
					}
				}
				cRes, cErr := client.CreateSandbox(ctx, cOpts)
				if cRes != nil && cRes.SandboxID != "" {
					addCreatedSandbox(cRes.SandboxID)
				}
				if cErr != nil || cRes == nil || cRes.Execd == nil {
					survivorSetupFailures.Add(1)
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
					return
				}
				sv := &rolloutSurvivor{
					ID:              cRes.SandboxID,
					Marker:          marker,
					Execd:           cRes.Execd,
					HasEgressPolicy: egressActive,
					Alive:           true,
				}
				if egressActive {
					secret := fmt.Sprintf("bench-rollout-secret-%s-%d", rc.RunID, seq)
					vCtx, vCancel := context.WithTimeout(ctx, 15*time.Second)
					vErr := setupSurvivorCredentialVault(vCtx, client.Lifecycle(), sv.ID, echoHost, secret)
					vCancel()
					if vErr != nil {
						survivorSetupFailures.Add(1)
						code, _, _, _ := ClassifyError(vErr)
						if code == "" {
							code = "survivor_vault_setup_error"
						}
						recordError("survivor_vault_setup_"+phaseLabel, code, sv.ID, vErr.Error())
						log.Warn("failed to configure Credential Vault on rollout survivor", "sandbox", sv.ID, "error", vErr)
					} else {
						sv.VaultSecret = secret
						sv.HasVault = true
					}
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
				cohortMu.Lock()
				cohort = append(cohort, sv)
				cohortMu.Unlock()
			}()
		}
		wg.Wait()
		sort.Slice(cohort, func(i, j int) bool { return cohort[i].ID < cohort[j].ID })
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
		var (
			mu  sync.Mutex
			sem = make(chan struct{}, 16)
			wg  sync.WaitGroup
		)
		for _, sv := range cohort {
			if !sv.IOProbeStarted || sv.Execd == nil {
				continue
			}
			wg.Add(1)
			sem <- struct{}{}
			go func(s *rolloutSurvivor) {
				defer wg.Done()
				defer func() { <-sem }()
				oCtx, oCancel := context.WithTimeout(ctx, 5*time.Second)
				s.mu.Lock()
				execd := s.Execd
				s.mu.Unlock()
				res, err := client.ExecCommandWithRetry(oCtx, execd,
					fmt.Sprintf("wc -l < %s 2>/dev/null || echo 0", rolloutIOProbeLogPath), 2, 100*time.Millisecond)
				oCancel()
				if err == nil && res != nil {
					if n, pErr := strconv.Atoi(strings.TrimSpace(res.Stdout)); pErr == nil && n >= 0 {
						mu.Lock()
						offsets[s.ID] = n
						mu.Unlock()
					}
				}
			}(sv)
		}
		wg.Wait()
		return offsets
	}

	type phaseHooks struct {
		// oldPodSet, when non-empty and placementActive is true, causes incremental
		// create workers to resolve the created sandbox's Fastlet Pod before deletion
		// and count any placements landing on watched old/draining Pods (or drainingNode).
		oldPodSet       map[string]struct{}
		oldPodMu        *sync.RWMutex
		drainingNode    string
		placementActive *atomic.Bool
		// poolRef routes incremental creates in this phase to a specific SandboxPool
		// (used when pool_rollout runs against a temporary lightweight rollout pool).
		poolRef string
		// cohortOverride replaces the shared survivor slice for this phase only.
		cohortOverride []*rolloutSurvivor
		// Optional capture slices populated by runPhase for callers that stitch
		// consecutive sub-windows (such as multi-wave pool rollouts) into one phase.
		outAttempts  *[]rolloutCreateAttempt
		outAPIAck    *[]float64
		outFirstPing *[]float64
		outPhaseEnd  *time.Time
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
			pMu           sync.Mutex
			attempts      []rolloutCreateAttempt
			pAPIAck       []float64
			pFirstPing    []float64
			pSamples      []OperationSample
			pErrCounts    = make(map[string]int)
			pTotal        int
			pSucceeded    int
			pFailed       int
			pPending      int
			pPingTotal    int
			pPingOK       int
			pCheckedPlace int
			pOnOldPods    int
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
						if hasWatchedPods || pHooks.drainingNode != "" {
							plCtx, plCancel := context.WithTimeout(ctx, 3*time.Second)
							if pl, plErr := stagedTrigger.SandboxPlacement(plCtx, cRes.SandboxID); plErr == nil && pl != nil && (pl.FastletPodName != "" || pl.NodeName != "") {
								checkedOld = true
								if pl.FastletPodName != "" {
									if pHooks.oldPodMu != nil {
										pHooks.oldPodMu.RLock()
										_, landedOnOld = pHooks.oldPodSet[pl.FastletPodName]
										pHooks.oldPodMu.RUnlock()
									} else {
										_, landedOnOld = pHooks.oldPodSet[pl.FastletPodName]
									}
								}
								if !landedOnOld && pHooks.drainingNode != "" && pl.NodeName == pHooks.drainingNode {
									landedOnOld = true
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
					var tickWG sync.WaitGroup
					tickSem := make(chan struct{}, 16)
					for _, sv := range activeCohort {
						if phaseCtx.Err() != nil {
							break
						}
						tickWG.Add(1)
						tickSem <- struct{}{}
						go func(s *rolloutSurvivor) {
							defer tickWG.Done()
							defer func() { <-tickSem }()
							if phaseCtx.Err() != nil {
								return
							}
							pCtx, pCancel := context.WithTimeout(phaseCtx, 3*time.Second)
							s.mu.Lock()
							execd := s.Execd
							s.mu.Unlock()
							err := error(nil)
							if execd != nil {
								err = execd.Ping(pCtx)
							} else {
								err = fmt.Errorf("execd client nil")
							}
							if err != nil && phaseCtx.Err() == nil {
								// Re-resolve endpoint once in case ingress/fastlet route changed during rollout.
								if fresh, rErr := client.ResolveExecd(pCtx, s.ID); rErr == nil && fresh != nil {
									if retryErr := fresh.Ping(pCtx); retryErr == nil {
										s.mu.Lock()
										s.Execd = fresh
										s.mu.Unlock()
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
						}(sv)
					}
					tickWG.Wait()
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

		// Post-phase survivor liveness, filesystem marker, long-lived process, disk IO stall,
		// and Egress NetworkPolicy + Credential Vault continuity verification (bounded parallel).
		aliveAfter := 0
		longProcAlive := 0
		var (
			diskIOOps    int
			diskIOErrors int
			diskIOLats   []float64
			verifyMu     sync.Mutex
			verifySem    = make(chan struct{}, 16)
			verifyWG     sync.WaitGroup
			phaseEgress  *RolloutEgressContinuityResult
		)
		if egressActive && len(activeCohort) > 0 {
			phaseEgress = &RolloutEgressContinuityResult{Enabled: true}
		}
		for _, sv := range activeCohort {
			if ctx.Err() != nil {
				break
			}
			verifyWG.Add(1)
			verifySem <- struct{}{}
			go func(s *rolloutSurvivor) {
				defer verifyWG.Done()
				defer func() { <-verifySem }()
				if ctx.Err() != nil {
					return
				}
				vCtx, vCancel := context.WithTimeout(ctx, 20*time.Second)
				s.mu.Lock()
				execd := s.Execd
				s.mu.Unlock()

				startLine := ioStartOffsets[s.ID] + 1
				verifyCmd := fmt.Sprintf(
					"printf 'MARKER='; cat %s; printf '\\nPROC='; if [ -f %s ] && kill -0 $(cat %s) 2>/dev/null; then echo ALIVE; else echo DEAD; fi; echo '---IOLOG---'; tail -n +%d %s 2>/dev/null || true",
					rolloutMarkerPath, rolloutIOProbePIDPath, rolloutIOProbePIDPath, startLine, rolloutIOProbeLogPath,
				)
				execRes, execErr := client.ExecCommandWithRetry(vCtx, execd, verifyCmd, 2, 150*time.Millisecond)
				if execErr != nil {
					if fresh, rErr := client.ResolveExecd(vCtx, s.ID); rErr == nil && fresh != nil {
						execRes, execErr = client.ExecCommandWithRetry(vCtx, fresh, verifyCmd, 2, 150*time.Millisecond)
						if execErr == nil {
							s.mu.Lock()
							s.Execd = fresh
							execd = fresh
							s.mu.Unlock()
						}
					}
				}
				vCancel()

				if execErr == nil && execRes != nil {
					gotMarker, procAlive, lats, ioErrs := parseSurvivorVerifyOutput(execRes.Stdout)
					verifyMu.Lock()
					if gotMarker == s.Marker {
						aliveAfter++
						s.Alive = true
					} else {
						s.Alive = false
						recordError("survivor_verify_"+phaseName, "survivor_marker_mismatch", s.ID,
							fmt.Sprintf("expected=%q got=%q", s.Marker, gotMarker))
					}
					if s.IOProbeStarted && procAlive {
						longProcAlive++
					} else if !s.IOProbeStarted {
						recordError("survivor_proc_"+phaseName, "survivor_io_probe_not_started", s.ID, "background in-VM IO probe failed to start")
					} else {
						recordError("survivor_proc_"+phaseName, "survivor_long_proc_dead", s.ID, "background in-VM IO probe process exited unexpectedly")
					}
					diskIOOps += len(lats) + len(ioErrs)
					diskIOLats = append(diskIOLats, lats...)
					for _, eStr := range ioErrs {
						diskIOErrors++
						recordError("survivor_disk_io_"+phaseName, "survivor_disk_io_error", s.ID, eStr)
					}
					// If the background IO probe stayed alive across a multi-second window
					// without emitting a single completion or error line, os.fsync likely hung.
					stallMinWindow := time.Duration(ioIntervalS * 3.0 * float64(time.Second))
					if stallMinWindow < 3*time.Second {
						stallMinWindow = 3 * time.Second
					}
					if s.IOProbeStarted && procAlive && len(lats) == 0 && len(ioErrs) == 0 && phaseEnd.Sub(phaseStart) >= stallMinWindow {
						diskIOErrors++
						recordError("survivor_disk_io_"+phaseName, "survivor_disk_io_stalled", s.ID,
							fmt.Sprintf("background disk IO probe produced 0 ops over %.1fs", phaseEnd.Sub(phaseStart).Seconds()))
					}
					verifyMu.Unlock()

					if phaseEgress != nil && s.HasEgressPolicy && execd != nil {
						egCmd := buildInVMEgressProbeCommand(allowEchoURL, denyEchoURL)
						egCtx, egCancel := context.WithTimeout(ctx, 12*time.Second)
						egRes, egErr := client.ExecCommandWithRetry(egCtx, execd, egCmd, 1, 150*time.Millisecond)
						egCancel()

						var vaultErr error
						if s.HasVault {
							vCtx, vCancel := context.WithTimeout(ctx, 12*time.Second)
							rotated := fmt.Sprintf("%s-%s-%d", s.VaultSecret, phaseName, time.Now().UnixNano())
							vaultErr = verifySurvivorCredentialVault(vCtx, client.Lifecycle(), s.ID, rotated)
							vCancel()
						}

						verifyMu.Lock()
						phaseEgress.AllowTotal++
						if s.HasVault {
							phaseEgress.VaultTotal++
						}
						if denyEchoURL != "" {
							phaseEgress.DenyTotal++
						}
						if egErr != nil || egRes == nil {
							detail := "egress probe exec failed"
							if egErr != nil {
								detail = egErr.Error()
							}
							recordError("survivor_egress_"+phaseName, "survivor_egress_probe_error", s.ID, detail)
						} else {
							out := parseEgressProbeOutput(egRes.Stdout)
							if out.AllowOK {
								phaseEgress.AllowOK++
							} else {
								recordError("survivor_egress_allow_"+phaseName, "egress_allow_failed", s.ID, out.ErrDetail)
							}
							if out.DenyChecked {
								if out.DenyBlocked {
									phaseEgress.DenyBlocked++
								}
								if out.Escaped {
									phaseEgress.PolicyEscapes++
									recordError("survivor_egress_escape_"+phaseName, "egress_policy_escape", s.ID,
										fmt.Sprintf("denied target %s returned HTTP 200", denyEchoURL))
								}
							}
						}
						if s.HasVault {
							if vaultErr == nil {
								phaseEgress.VaultOK++
							} else {
								code, _, _, _ := ClassifyError(vaultErr)
								if code == "" {
									code = "vault_continuity_error"
								}
								recordError("survivor_vault_"+phaseName, code, s.ID, vaultErr.Error())
							}
						}
						verifyMu.Unlock()
					}
				} else {
					verifyMu.Lock()
					s.Alive = false
					verifyMu.Unlock()
					detail := "exec failed"
					code := "survivor_lost"
					if execErr != nil {
						code, _, _, _ = ClassifyError(execErr)
						if code == "" {
							code = "survivor_lost"
						}
						detail = execErr.Error()
					}
					recordError("survivor_verify_"+phaseName, code, s.ID, detail)
				}
			}(sv)
		}
		verifyWG.Wait()

		// Compute post-readyz create failures, post-reconnect stability, and clean downtime
		// rejection latencies for controller_rollout.
		postReadyFailures := 0
		postReconnectFailures := 0
		var postReadyRecovered *bool
		var downtimeRejectLats []float64
		if trigRes != nil && !trigRes.ControllerReadyAt.IsZero() {
			var firstPostReadyOK time.Time
			for _, a := range attempts {
				if !a.OK && !trigRes.ControllerPatchAt.IsZero() &&
					!a.StartTime.Before(trigRes.ControllerPatchAt) &&
					a.StartTime.Before(trigRes.ControllerReadyAt) {
					downtimeRejectLats = append(downtimeRejectLats, float64(a.EndTime.Sub(a.StartTime).Microseconds())/1000.0)
				}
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
			Phase:                       phaseName,
			Kind:                        kind,
			Scenario:                    scenario,
			RolloutDurationS:            phaseEnd.Sub(phaseStart).Seconds(),
			RolloutCompleted:            trigErr == nil,
			TotalCreates:                pTotal,
			SucceededCreates:            pSucceeded,
			FailedCreates:               pFailed,
			CreateSuccessPct:            createSuccPct,
			PostReadyCreateFailures:     postReadyFailures,
			PostReconnectCreateFailures: postReconnectFailures,
			PostReadyRecovered:          postReadyRecovered,
			CreatesCheckedPlacement:     pCheckedPlace,
			CreatesOnOldPods:            pOnOldPods,
			MaxOutageWindowMs:           computeMaxOutageWindowMs(attempts, phaseEnd),
			APIAck:                      report.ComputeLatencyDist(pAPIAck),
			FirstPing:                   report.ComputeLatencyDist(pFirstPing),
			SurvivorTotal:               len(activeCohort),
			SurvivorAliveAfter:          aliveAfter,
			SurvivorLongProcAlive:       longProcAlive,
			SurvivorPingTotal:           pPingTotal,
			SurvivorPingOK:              pPingOK,
			SurvivorPingOKPct:           pingOKPct,
			SurvivorDiskIOOps:           diskIOOps,
			SurvivorDiskIOErrors:        diskIOErrors,
			SurvivorDiskIOMs:            report.ComputeLatencyDist(diskIOLats),
			EgressContinuity:            phaseEgress,
		}
		if len(downtimeRejectLats) > 0 {
			pr.ControllerInflight = &RolloutControllerInflightResult{
				DowntimeRejects:  len(downtimeRejectLats),
				DowntimeRejectMs: report.ComputeLatencyDist(downtimeRejectLats),
			}
		}
		if len(pErrCounts) > 0 {
			pr.Errors = pErrCounts
		}
		if pHooks != nil {
			if pHooks.outAttempts != nil {
				*pHooks.outAttempts = append(*pHooks.outAttempts, attempts...)
			}
			if pHooks.outAPIAck != nil {
				*pHooks.outAPIAck = append(*pHooks.outAPIAck, pAPIAck...)
			}
			if pHooks.outFirstPing != nil {
				*pHooks.outFirstPing = append(*pHooks.outFirstPing, pFirstPing...)
			}
			if pHooks.outPhaseEnd != nil {
				*pHooks.outPhaseEnd = phaseEnd
			}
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

	// Shared concurrent Pause-Drain migration helpers used by pool_rollout,
	// pool_rollout_inplace, and node_drain (supporting heavy dirty disk + dirty guest RAM,
	// continuous Publishing Pod liveness observation, and post-Resume Egress/Vault checks).
	type pauseMigrationState struct {
		mu           sync.Mutex
		pm           *RolloutPauseMigrationResult
		pauseAckLats []float64
		publishLats  []float64
		resumeLats   []float64
		pausedIDs    []*rolloutSurvivor
		pauseMarkers map[string]string
		pauseSeq     atomic.Int64
		preservedAll bool
		checkedPres  bool
	}
	newPauseMigrationState := func() *pauseMigrationState {
		return &pauseMigrationState{
			pm:           &RolloutPauseMigrationResult{},
			pauseMarkers: make(map[string]string),
			preservedAll: true,
		}
	}

	pauseAndPublishCohort := func(
		opPrefix string,
		st *pauseMigrationState,
		cohort []*rolloutSurvivor,
		podAliveFn func(context.Context, string) (bool, error),
	) []string {
		if len(cohort) == 0 {
			return nil
		}
		pauseCount := len(cohort) / 2
		if pauseCount == 0 {
			pauseCount = 1
		}
		pauseCohort := cohort[:pauseCount]
		deleteCohort := cohort[pauseCount:]

		var deletedIDs []string
		recordDeleted := func(id string) {
			if id == "" {
				return
			}
			st.mu.Lock()
			deletedIDs = append(deletedIDs, id)
			st.mu.Unlock()
		}

		st.mu.Lock()
		st.pm.Attempted += len(pauseCohort)
		st.mu.Unlock()

		// Delete the non-paused half synchronously before pausing so paused survivor(s)
		// become the sole remaining work on the draining old Pod and callers (e.g. node_drain)
		// can wait for their teardown before evicting the Fastlet Pod.
		if len(deleteCohort) > 0 {
			var delWG sync.WaitGroup
			for _, sv := range deleteCohort {
				if sv == nil || sv.ID == "" {
					continue
				}
				recordDeleted(sv.ID)
				delWG.Add(1)
				go func(id string) {
					defer delWG.Done()
					dCtx, dCancel := context.WithTimeout(context.Background(), defaultCleanupTimeout)
					defer dCancel()
					if dErr := client.Delete(dCtx, id); dErr != nil {
						log.Warn("cohort sandbox delete failed", "op", opPrefix, "sandbox_id", id, "error", dErr)
					}
				}(sv.ID)
			}
			delWG.Wait()
		}

		pauseConc := spec.PauseConcurrency
		if pauseConc <= 0 {
			pauseConc = 2
		}
		if pauseConc > len(pauseCohort) {
			pauseConc = len(pauseCohort)
		}
		sem := make(chan struct{}, pauseConc)
		var wg sync.WaitGroup
		for _, sv := range pauseCohort {
			if ctx.Err() != nil {
				break
			}
			wg.Add(1)
			sem <- struct{}{}
			go func(target *rolloutSurvivor) {
				defer wg.Done()
				defer func() { <-sem }()
				if ctx.Err() != nil {
					return
				}
				seq := st.pauseSeq.Add(1)
				pMarker := fmt.Sprintf("rollout-pause-%s-%d", rc.RunID, seq)
				st.mu.Lock()
				st.pauseMarkers[target.ID] = pMarker
				st.mu.Unlock()

				prepCmd := fmt.Sprintf("printf '%%s' %s > %s", shellSingleQuote(pMarker), rolloutPauseMarkerPath)
				if spec.PauseDirtyMiB > 0 {
					prepCmd += fmt.Sprintf(" && dd if=/dev/urandom of=%s bs=1M count=%d status=none && sync", rolloutPauseDirtyPath, spec.PauseDirtyMiB)
				}
				prepTimeout := 30 * time.Second
				if spec.PauseDirtyMiB >= 128 {
					prepTimeout = 90 * time.Second
				}
				prepCtx, prepCancel := context.WithTimeout(ctx, prepTimeout)
				target.mu.Lock()
				execd := target.Execd
				target.mu.Unlock()
				_, prepErr := client.ExecCommandWithRetry(prepCtx, execd, prepCmd, 2, 150*time.Millisecond)
				prepCancel()
				if prepErr != nil {
					recordError(opPrefix+"_pause_prep", "pause_prep_error", target.ID, prepErr.Error())
					recordDeleted(target.ID)
					client.BestEffortDelete(target.ID)
					return
				}

				// Optionally allocate incompressible dirty guest RAM held by a background
				// Python process so Pause -> Resume verifies live memory continuity.
				if spec.PauseDirtyMemoryMiB > 0 {
					memCmd := buildInVMPauseMemCommand(spec.PauseDirtyMemoryMiB, pMarker)
					mCtx, mCancel := context.WithTimeout(ctx, 15*time.Second)
					_, mErr := client.ExecBackground(mCtx, execd, memCmd)
					mCancel()
					if mErr != nil {
						recordError(opPrefix+"_pause_mem_prep", "pause_mem_prep_error", target.ID, mErr.Error())
						recordDeleted(target.ID)
						client.BestEffortDelete(target.ID)
						return
					}
					memReady := false
					readyDeadline := time.Now().Add(30 * time.Second)
					for time.Now().Before(readyDeadline) && ctx.Err() == nil {
						rCtx, rCancel := context.WithTimeout(ctx, 3*time.Second)
						rOut, rErr := client.ExecCommand(rCtx, execd, fmt.Sprintf("cat %s 2>/dev/null || true", rolloutPauseMemReadyPath))
						rCancel()
						if rErr == nil && rOut != nil && strings.TrimSpace(rOut.Stdout) == pMarker {
							memReady = true
							break
						}
						_ = sleepWithContext(ctx, 250*time.Millisecond)
					}
					if !memReady {
						recordError(opPrefix+"_pause_mem_prep", "pause_mem_ready_timeout", target.ID,
							fmt.Sprintf("dirty guest memory (%d MiB) did not become ready before pause", spec.PauseDirtyMemoryMiB))
						recordDeleted(target.ID)
						client.BestEffortDelete(target.ID)
						return
					}
				}

				pCtx, pCancel := context.WithTimeout(ctx, defaultPauseTimeout)
				var (
					pRes *PauseResult
					pErr error
				)
				if hooks.PublishWaiter != nil {
					pRes, pErr = client.PauseImmediate(pCtx, target.ID)
				} else {
					pRes, pErr = client.Pause(pCtx, target.ID, pollInterval, defaultPauseTimeout)
				}
				pCancel()
				if pErr != nil {
					code, _, _, _ := ClassifyError(pErr)
					recordError(opPrefix+"_pause", code, target.ID, pErr.Error())
					recordDeleted(target.ID)
					client.BestEffortDelete(target.ID)
					return
				}
				st.mu.Lock()
				st.pm.PauseSucceeded++
				if pRes != nil {
					st.pauseAckLats = append(st.pauseAckLats, pRes.APIAckMs)
				}
				st.mu.Unlock()

				pubStart := time.Now()
				if hooks.PublishWaiter != nil {
					pubCtx, pubCancel := context.WithTimeout(ctx, defaultPauseTimeout)
					var pubErr error
					if obs, ok := hooks.PublishWaiter.(PublishingPodObserver); ok && target.FastletPodName != "" && podAliveFn != nil {
						podPreserved, podChecked, err := obs.WaitSandboxPublishedWithObserver(pubCtx, target.ID, 250*time.Millisecond, func(probeCtx context.Context) (bool, bool) {
							alive, aErr := podAliveFn(probeCtx, target.FastletPodName)
							if aErr != nil {
								return false, false
							}
							return alive, true
						})
						if podChecked {
							st.mu.Lock()
							st.checkedPres = true
							if !podPreserved {
								st.preservedAll = false
							}
							st.mu.Unlock()
						}
						pubErr = err
					} else {
						if target.FastletPodName != "" && podAliveFn != nil {
							if alive, aErr := podAliveFn(ctx, target.FastletPodName); aErr == nil {
								st.mu.Lock()
								st.checkedPres = true
								if !alive {
									st.preservedAll = false
								}
								st.mu.Unlock()
							}
						}
						pubErr = hooks.PublishWaiter.WaitSandboxPublished(pubCtx, target.ID, 250*time.Millisecond)
					}
					pubCancel()
					if pubErr != nil {
						code, _, _, _ := ClassifyError(pubErr)
						recordError(opPrefix+"_pause_publish", code, target.ID, pubErr.Error())
						recordDeleted(target.ID)
						client.BestEffortDelete(target.ID)
						return
					}
				} else if target.FastletPodName != "" && podAliveFn != nil {
					if alive, aErr := podAliveFn(ctx, target.FastletPodName); aErr == nil {
						st.mu.Lock()
						st.checkedPres = true
						if !alive {
							st.preservedAll = false
						}
						st.mu.Unlock()
					}
				}
				st.mu.Lock()
				st.pm.PublishSucceeded++
				st.publishLats = append(st.publishLats, float64(time.Since(pubStart).Microseconds())/1000.0)
				st.pausedIDs = append(st.pausedIDs, target)
				st.mu.Unlock()
			}(sv)
		}
		wg.Wait()
		return deletedIDs
	}

	resumeAndVerifyCohort := func(
		opPrefix string,
		st *pauseMigrationState,
		oldPodSet map[string]struct{},
		drainedNode string,
	) {
		st.mu.Lock()
		pausedList := append([]*rolloutSurvivor(nil), st.pausedIDs...)
		st.mu.Unlock()
		if len(pausedList) == 0 {
			return
		}
		resumeConc := spec.PauseConcurrency
		if resumeConc <= 0 {
			resumeConc = 2
		}
		if resumeConc > len(pausedList) {
			resumeConc = len(pausedList)
		}
		sem := make(chan struct{}, resumeConc)
		var wg sync.WaitGroup
		for _, sv := range pausedList {
			if ctx.Err() != nil {
				break
			}
			wg.Add(1)
			sem <- struct{}{}
			go func(target *rolloutSurvivor) {
				defer wg.Done()
				defer func() { <-sem }()
				if ctx.Err() != nil {
					return
				}
				rCtx, rCancel := context.WithTimeout(ctx, defaultReadyTimeout)
				rRes, rErr := client.Resume(rCtx, target.ID, pollInterval, defaultReadyTimeout)
				rCancel()
				if rErr != nil || rRes == nil || rRes.Execd == nil {
					code := "resume_error"
					detail := "nil execd after resume"
					if rErr != nil {
						code, _, _, _ = ClassifyError(rErr)
						detail = rErr.Error()
					}
					recordError(opPrefix+"_resume", code, target.ID, detail)
					client.BestEffortDelete(target.ID)
					return
				}
				st.mu.Lock()
				st.pm.ResumeSucceeded++
				st.resumeLats = append(st.resumeLats, rRes.FirstPingMs)
				wantMarker := st.pauseMarkers[target.ID]
				st.mu.Unlock()

				plCtx, plCancel := context.WithTimeout(ctx, 5*time.Second)
				if pl, plErr := stagedTrigger.SandboxPlacement(plCtx, target.ID); plErr == nil && pl != nil {
					if pl.FastletPodName != "" {
						if _, isOld := oldPodSet[pl.FastletPodName]; !isOld {
							st.mu.Lock()
							st.pm.ResumedOnNewFastlet++
							st.mu.Unlock()
						} else {
							recordError(opPrefix+"_resume_placement", "resumed_on_old_fastlet", target.ID,
								fmt.Sprintf("resumed sandbox still placed on old pod %s", pl.FastletPodName))
						}
					}
					if drainedNode != "" && pl.NodeName != "" {
						if pl.NodeName != drainedNode {
							st.mu.Lock()
							st.pm.ResumedOnNewNode++
							st.mu.Unlock()
						} else {
							recordError(opPrefix+"_resume_node", "resumed_on_drained_node", target.ID,
								fmt.Sprintf("resumed sandbox landed back on drained node %s", pl.NodeName))
						}
					}
				}
				plCancel()

				// Confirm pre-pause disk marker survived Pause -> Publish -> Drain -> Resume.
				// Use 3 attempts so multi-replica HA ingress gateways can invalidate a stale
				// pre-migration FastPath route cache entry on an unhit replica without false-failing.
				vCtx, vCancel := context.WithTimeout(ctx, 10*time.Second)
				vRes, vErr := client.ExecCommandWithRetry(vCtx, rRes.Execd, "cat "+rolloutPauseMarkerPath, 3, 150*time.Millisecond)
				vCancel()
				if vErr == nil && vRes != nil && strings.TrimSpace(vRes.Stdout) == wantMarker {
					st.mu.Lock()
					st.pm.MarkerIntact++
					st.mu.Unlock()
				} else {
					detail := "pause marker mismatch"
					if vErr != nil {
						detail = vErr.Error()
					}
					recordError(opPrefix+"_resume_marker", "pause_marker_mismatch", target.ID, detail)
				}

				// Confirm dirty guest memory holder process stayed alive across Pause -> Resume.
				if spec.PauseDirtyMemoryMiB > 0 {
					mCtx, mCancel := context.WithTimeout(ctx, 10*time.Second)
					memVerifyCmd := fmt.Sprintf(
						"if [ -f %s ] && kill -0 $(cat %s) 2>/dev/null; then cat %s; else echo DEAD; fi",
						rolloutPauseMemPIDPath, rolloutPauseMemPIDPath, rolloutPauseMemReadyPath,
					)
					mRes, mErr := client.ExecCommandWithRetry(mCtx, rRes.Execd, memVerifyCmd, 3, 150*time.Millisecond)
					mCancel()
					if mErr == nil && mRes != nil && strings.TrimSpace(mRes.Stdout) == wantMarker {
						st.mu.Lock()
						st.pm.MemProcessIntact++
						st.mu.Unlock()
					} else {
						detail := "dirty memory process did not survive resume"
						if mErr != nil {
							detail = mErr.Error()
						}
						recordError(opPrefix+"_resume_mem", "pause_mem_process_lost", target.ID, detail)
					}
				}

				// Immediately verify Egress NetworkPolicy (allow + deny zero-escape) and
				// Credential Vault continuity + live rotation on the NEW Fastlet after Resume.
				if egressActive && target.HasEgressPolicy {
					egCmd := buildInVMEgressProbeCommand(allowEchoURL, denyEchoURL)
					egCtx, egCancel := context.WithTimeout(ctx, 12*time.Second)
					egRes, egErr := client.ExecCommandWithRetry(egCtx, rRes.Execd, egCmd, 3, 150*time.Millisecond)
					egCancel()
					if egErr == nil && egRes != nil {
						out := parseEgressProbeOutput(egRes.Stdout)
						if out.AllowOK && (!out.DenyChecked || out.DenyBlocked) {
							st.mu.Lock()
							st.pm.EgressPolicyIntact++
							st.mu.Unlock()
						} else if out.Escaped {
							recordError(opPrefix+"_resume_egress_escape", "egress_policy_escape", target.ID,
								fmt.Sprintf("post-resume denied target %s returned HTTP 200", denyEchoURL))
						} else {
							recordError(opPrefix+"_resume_egress", "post_resume_egress_failed", target.ID, out.ErrDetail)
						}
					} else {
						detail := "post-resume egress probe failed"
						if egErr != nil {
							detail = egErr.Error()
						}
						recordError(opPrefix+"_resume_egress", "post_resume_egress_error", target.ID, detail)
					}
					if target.HasVault {
						vCtx, vCancel := context.WithTimeout(ctx, 12*time.Second)
						rotated := fmt.Sprintf("%s-post-resume-%d", target.VaultSecret, time.Now().UnixNano())
						vErr := verifySurvivorCredentialVault(vCtx, client.Lifecycle(), target.ID, rotated)
						vCancel()
						if vErr == nil {
							st.mu.Lock()
							st.pm.VaultIntact++
							st.mu.Unlock()
						} else {
							code, _, _, _ := ClassifyError(vErr)
							if code == "" {
								code = "post_resume_vault_error"
							}
							recordError(opPrefix+"_resume_vault", code, target.ID, vErr.Error())
						}
					}
				}

				client.BestEffortDelete(target.ID)
			}(sv)
		}
		wg.Wait()
	}

	// runStagedPoolRollout exercises the full ResourceAware SandboxPool upgrade lifecycle:
	// - inPlace == false ("pool_rollout"): Surge rollout (optionally via lightweight temp pool
	//   on full-node clusters) -> Draining -> Pause-Drain migration -> Completed -> Resume.
	// - inPlace == true ("pool_rollout_inplace"): Real primary pool with podAntiAffinity intact
	//   and live occupied survivors -> blocked pre-drain waves (#477/#480/#481) -> earlyRemoval
	//   -> new Fastlets Ready -> Completed -> Resume onto new-revision Fastlets.
	runStagedPoolRollout := func(trigOpts RolloutTriggerOptions, inPlace bool) RolloutPhaseResult {
		phaseName := "pool_rollout"
		opPrefix := "pool"
		if inPlace {
			phaseName = "pool_rollout_inplace"
			opPrefix = "pool_inplace"
		}

		var (
			targetPoolName string
			isTempPool     bool
			cleanupPool    func() error
		)
		if !inPlace {
			var prepErr error
			targetPoolName, isTempPool, cleanupPool, prepErr = stagedTrigger.PreparePoolRolloutTarget(ctx, trigOpts)
			if prepErr != nil {
				code, _, _, _ := ClassifyError(prepErr)
				if code == "" {
					code = "rollout_trigger_error"
				}
				recordError("trigger_"+phaseName, code, trigOpts.PoolName, prepErr.Error())
				return RolloutPhaseResult{
					Phase:            phaseName,
					Kind:             "disruption",
					Scenario:         phaseName,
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
		} else {
			targetPoolName = trigOpts.PoolName
		}

		var poolSurvivors []*rolloutSurvivor
		var poolRef string
		if isTempPool {
			poolRef = targetPoolName
			poolSurvivors = createCohortSurvivors(phaseName, spec.SurvivorCount, targetPoolName)
			defer func() {
				for _, sv := range poolSurvivors {
					if sv != nil && sv.ID != "" {
						client.BestEffortDelete(sv.ID)
					}
				}
			}()
		}

		waveTimeout := trigOpts.Timeout
		if inPlace && waveTimeout < 3*time.Minute {
			waveTimeout = 3 * time.Minute
		}
		beginOpts := trigOpts
		beginOpts.PoolName = targetPoolName
		if isTempPool || inPlace {
			beginOpts.RelaxAntiAffinity = false
		}
		if inPlace {
			beginOpts.AllowPreDrain = true
		}
		session, bErr := stagedTrigger.BeginPoolRollout(ctx, beginOpts)
		if bErr != nil {
			code, _, _, _ := ClassifyError(bErr)
			if code == "" {
				code = "rollout_trigger_error"
			}
			recordError("trigger_"+phaseName, code, targetPoolName, bErr.Error())
			return RolloutPhaseResult{
				Phase:            phaseName,
				Kind:             "disruption",
				Scenario:         phaseName,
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
		var (
			combinedAttempts  []rolloutCreateAttempt
			combinedAPIAck    []float64
			combinedFirstPing []float64
			lastPhaseEnd      time.Time
		)
		pHooks := &phaseHooks{
			oldPodSet:       drainingPodSet,
			oldPodMu:        &drainingPodMu,
			placementActive: &drainingActive,
			poolRef:         poolRef,
			cohortOverride:  poolSurvivors,
			outAttempts:     &combinedAttempts,
			outAPIAck:       &combinedAPIAck,
			outFirstPing:    &combinedFirstPing,
			outPhaseEnd:     &lastPhaseEnd,
		}

		drainHold := time.Duration(spec.DrainHoldSeconds) * time.Second
		if drainHold <= 0 {
			drainHold = 10 * time.Second
		}

		stageAStart := time.Now()
		pr := runPhase(phaseName, "disruption", phaseName, pHooks, func(pCtx context.Context) (*RolloutTriggerResult, error) {
			drainRes, dErr := session.WaitDraining(pCtx, waveTimeout)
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
			drainingActive.Store(true)
			if sErr := sleepWithContext(pCtx, drainHold); sErr != nil {
				return drainRes, sErr
			}
			return drainRes, nil
		})
		if !pr.RolloutCompleted || ctx.Err() != nil {
			return pr
		}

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

		migState := newPauseMigrationState()
		curDraining := firstWaveDraining
		maxWaves := len(oldPodSet) + 2
		var compRes *RolloutTriggerResult
		var compErr error

		// Keep incremental create and old-Pod placement probes running continuously
		// across Pause-Drain migration, subsequent drain waves, old-Pod GC, and
		// WaitCompleted (using an empty survivor override so paused survivors are not pinged).
		stageBHooks := &phaseHooks{
			oldPodSet:       drainingPodSet,
			oldPodMu:        &drainingPodMu,
			placementActive: &drainingActive,
			poolRef:         poolRef,
			cohortOverride:  []*rolloutSurvivor{},
			outAttempts:     &combinedAttempts,
			outAPIAck:       &combinedAPIAck,
			outFirstPing:    &combinedFirstPing,
			outPhaseEnd:     &lastPhaseEnd,
		}
		prB := runPhase(phaseName, "disruption", phaseName, stageBHooks, func(pCtx context.Context) (*RolloutTriggerResult, error) {
			var waveErr error
			for wave := 0; wave < maxWaves && pCtx.Err() == nil; wave++ {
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
				_ = pauseAndPublishCohort(opPrefix, migState, waveCohort, session.PodAlive)

				if len(curDraining) > 0 {
					if wErr := session.WaitPodsDeleted(pCtx, curDraining, waveTimeout); wErr != nil {
						waveErr = wErr
						break
					}
				}

				aliveOld, aErr := session.OldPodsAlive(pCtx)
				if aErr == nil && aliveOld == 0 {
					break
				}

				nextDrain, nErr := session.WaitDraining(pCtx, waveTimeout)
				if nErr != nil {
					waveErr = nErr
					break
				}
				if nextDrain == nil || len(nextDrain.DrainingOldPods) == 0 {
					break
				}
				curDraining = nextDrain.DrainingOldPods
				drainingPodMu.Lock()
				for _, p := range curDraining {
					drainingPodSet[p] = struct{}{}
				}
				drainingPodMu.Unlock()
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
			if migState.checkedPres {
				preserved := migState.preservedAll
				migState.pm.OldPodPreservedUntilPublish = &preserved
			}

			if waveErr != nil {
				compErr = waveErr
				return nil, waveErr
			}
			compRes, compErr = session.WaitCompleted(pCtx, waveTimeout)
			return compRes, compErr
		})

		// Merge Stage B incremental create/placement telemetry into Stage A's phase result.
		pr.TotalCreates += prB.TotalCreates
		pr.SucceededCreates += prB.SucceededCreates
		pr.FailedCreates += prB.FailedCreates
		if pr.TotalCreates > 0 {
			pr.CreateSuccessPct = float64(pr.SucceededCreates) * 100.0 / float64(pr.TotalCreates)
		}
		pr.CreatesCheckedPlacement += prB.CreatesCheckedPlacement
		pr.CreatesOnOldPods += prB.CreatesOnOldPods
		if len(combinedAttempts) > 0 {
			pr.MaxOutageWindowMs = computeMaxOutageWindowMs(combinedAttempts, lastPhaseEnd)
		} else if prB.MaxOutageWindowMs > pr.MaxOutageWindowMs {
			pr.MaxOutageWindowMs = prB.MaxOutageWindowMs
		}
		if len(combinedAPIAck) > 0 {
			pr.APIAck = report.ComputeLatencyDist(combinedAPIAck)
		}
		if len(combinedFirstPing) > 0 {
			pr.FirstPing = report.ComputeLatencyDist(combinedFirstPing)
		}
		if len(prB.Errors) > 0 {
			if pr.Errors == nil {
				pr.Errors = make(map[string]int, len(prB.Errors))
			}
			for k, v := range prB.Errors {
				pr.Errors[k] += v
			}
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
			recordError(opPrefix+"_drain_complete", code, session.Target(), compErr.Error())
		} else {
			migState.pm.OldPodDeletedAfterDrain = true
			rollback = false
		}

		resumeAndVerifyCohort(opPrefix, migState, oldPodSet, "")

		migState.pm.PauseAckMs = report.ComputeLatencyDist(migState.pauseAckLats)
		migState.pm.PublishMs = report.ComputeLatencyDist(migState.publishLats)
		migState.pm.ResumeFirstPingMs = report.ComputeLatencyDist(migState.resumeLats)
		pr.PauseMigration = migState.pm
		pr.RolloutDurationS = time.Since(stageAStart).Seconds()
		return pr
	}

	// runNodeDrain exercises a real Kubernetes node maintenance cordon + drain workflow:
	// cordon target Firecracker node hosting live survivors -> Pause/Publish & migrate
	// survivors off that node -> gracefully evict its Fastlet Pod (SIGTERM) -> verify 0
	// creates land on the cordoned node while remaining healthy node serves 100% -> Resume
	// migrated survivors onto the remaining healthy node -> uncordon & wait for restore.
	runNodeDrain := func(trigOpts RolloutTriggerOptions) RolloutPhaseResult {
		stageStart := time.Now()
		// Pick the Firecracker node hosting the most live survivors so real workloads are
		// migrated off the cordoned node during maintenance drain. Lazily resolve any empty
		// placement fields first so drained-node survivors are never misclassified as peers.
		nodeCounts := make(map[string]int)
		for _, sv := range survivors {
			if !sv.Alive {
				continue
			}
			if sv.NodeName == "" || sv.FastletPodName == "" {
				plCtx, plCancel := context.WithTimeout(ctx, 5*time.Second)
				if pl, err := stagedTrigger.SandboxPlacement(plCtx, sv.ID); err == nil && pl != nil {
					if pl.FastletPodName != "" {
						sv.FastletPodName = pl.FastletPodName
					}
					if pl.FastletPodUID != "" {
						sv.FastletPodUID = pl.FastletPodUID
					}
					if pl.NodeName != "" {
						sv.NodeName = pl.NodeName
					}
				}
				plCancel()
			}
			if sv.NodeName != "" {
				nodeCounts[sv.NodeName]++
			}
		}
		targetNode := strings.TrimSpace(trigOpts.NodeName)
		if targetNode == "" {
			maxCnt := -1
			for n, cnt := range nodeCounts {
				if cnt > maxCnt || (cnt == maxCnt && n < targetNode) {
					maxCnt = cnt
					targetNode = n
				}
			}
		}

		drainSess, dErr := stagedTrigger.BeginNodeDrain(ctx, trigOpts.PoolName, targetNode)
		if dErr != nil {
			code, _, _, _ := ClassifyError(dErr)
			if code == "" {
				code = "node_drain_error"
			}
			recordError("trigger_node_drain", code, targetNode, dErr.Error())
			return RolloutPhaseResult{
				Phase:            "node_drain",
				Kind:             "disruption",
				Scenario:         "node_drain",
				TargetNode:       targetNode,
				RolloutCompleted: false,
				TriggerError:     dErr.Error(),
			}
		}
		defer func() {
			if fErr := drainSess.Finish(context.Background()); fErr != nil {
				log.Warn("node_drain uncordon/restore failed", "node", drainSess.TargetNode(), "error", fErr)
			}
		}()

		drainedNode := drainSess.TargetNode()
		oldPodSet := make(map[string]struct{}, len(drainSess.FastletPods()))
		for _, p := range drainSess.FastletPods() {
			oldPodSet[p] = struct{}{}
		}

		var nodeSurvivors, peerSurvivors []*rolloutSurvivor
		for _, sv := range survivors {
			if !sv.Alive {
				continue
			}
			_, onDrainedPod := oldPodSet[sv.FastletPodName]
			if sv.NodeName == drainedNode || onDrainedPod || (sv.NodeName == "" && sv.FastletPodName == "") {
				nodeSurvivors = append(nodeSurvivors, sv)
			} else {
				peerSurvivors = append(peerSurvivors, sv)
			}
		}
		// Remaining shared survivors on the healthy peer node stay live during drain.
		survivors = peerSurvivors

		migState := newPauseMigrationState()
		// 1. Migrate survivors hosted on the cordoned node before graceful eviction.
		deletedIDs := pauseAndPublishCohort("node_drain", migState, nodeSurvivors, drainSess.PodAlive)
		// Wait for any deleted sandboxes on the drained node to finish exiting before
		// sending SIGTERM to the Fastlet Pod so teardown never races Pod eviction.
		if len(deletedIDs) > 0 {
			pending := make(map[string]struct{}, len(deletedIDs))
			for _, id := range deletedIDs {
				pending[id] = struct{}{}
			}
			waitDeadline := time.Now().Add(30 * time.Second)
			for len(pending) > 0 && time.Now().Before(waitDeadline) && ctx.Err() == nil {
				for id := range pending {
					gCtx, gCancel := context.WithTimeout(ctx, 3*time.Second)
					_, gErr := client.Lifecycle().GetSandbox(gCtx, id)
					gCancel()
					if gErr != nil {
						code, _, _, _ := ClassifyError(gErr)
						low := strings.ToLower(gErr.Error())
						if code == "http_404" || strings.Contains(low, "not found") || strings.Contains(low, "404") {
							delete(pending, id)
						}
					}
				}
				if len(pending) > 0 {
					_ = sleepWithContext(ctx, 250*time.Millisecond)
				}
			}
			if len(pending) > 0 {
				log.Warn("node_drain deleted sandboxes still visible before Fastlet eviction", "node", drainedNode, "remaining", len(pending))
			}
		}

		// 2. Gracefully evict Fastlet Pod(s) on the cordoned node (SIGTERM) before starting
		//    post-eviction churn so no unmigrated churn sandbox races Fastlet Pod termination.
		evictStart := time.Now()
		if evictErr := drainSess.EvictFastletPods(ctx, trigOpts.Timeout); evictErr != nil {
			code, _, _, _ := ClassifyError(evictErr)
			if code == "" {
				code = "node_drain_evict_error"
			}
			recordError("node_drain_evict", code, drainedNode, evictErr.Error())
			migState.mu.Lock()
			for _, sv := range migState.pausedIDs {
				client.BestEffortDelete(sv.ID)
			}
			migState.mu.Unlock()
			return RolloutPhaseResult{
				Phase:            "node_drain",
				Kind:             "disruption",
				Scenario:         "node_drain",
				Target:           drainedNode,
				TargetNode:       drainedNode,
				AffectedPods:     drainSess.FastletPods(),
				OldFastletPods:   drainSess.FastletPods(),
				RolloutCompleted: false,
				TriggerError:     evictErr.Error(),
				RolloutDurationS: time.Since(stageStart).Seconds(),
			}
		}
		evictDurSec := time.Since(evictStart).Seconds()
		migState.pm.OldPodDeletedAfterDrain = true

		var drainingActive atomic.Bool
		drainingActive.Store(true)
		pHooks := &phaseHooks{
			oldPodSet:       oldPodSet,
			drainingNode:    drainedNode,
			placementActive: &drainingActive,
			cohortOverride:  peerSurvivors,
		}
		drainHold := time.Duration(spec.DrainHoldSeconds) * time.Second
		if drainHold <= 0 {
			drainHold = 10 * time.Second
		}

		// 3. Hold drained state while verifying 0 creates land on the cordoned node and
		//    remaining healthy node(s) serve 100% of incremental creates & peer survivors.
		pr := runPhase("node_drain", "disruption", "node_drain", pHooks, func(pCtx context.Context) (*RolloutTriggerResult, error) {
			res := &RolloutTriggerResult{
				Scenario:             "node_drain",
				Target:               drainedNode,
				TargetNode:           drainedNode,
				AffectedPods:         drainSess.FastletPods(),
				OldFastletPods:       drainSess.FastletPods(),
				DrainCompleteSeconds: evictDurSec,
			}
			if sErr := sleepWithContext(pCtx, drainHold); sErr != nil {
				return res, sErr
			}
			res.RolloutCompleted = true
			res.DurationSeconds = time.Since(stageStart).Seconds()
			res.Detail = fmt.Sprintf("cordoned node %s, migrated %d survivor(s), evicted %d fastlet pod(s) in %.1fs, held %s",
				drainedNode, len(nodeSurvivors), len(res.OldFastletPods), evictDurSec, drainHold)
			return res, nil
		})

		if migState.checkedPres {
			preserved := migState.preservedAll
			migState.pm.OldPodPreservedUntilPublish = &preserved
		}

		// 4. Resume migrated survivors onto the remaining healthy node(s) and verify state.
		if pr.RolloutCompleted && ctx.Err() == nil {
			resumeAndVerifyCohort("node_drain", migState, oldPodSet, drainedNode)
		} else {
			migState.mu.Lock()
			for _, sv := range migState.pausedIDs {
				client.BestEffortDelete(sv.ID)
			}
			migState.mu.Unlock()
		}

		// 5. Uncordon node and wait for SandboxPool to restore a Ready Fastlet Pod.
		if restoreErr := drainSess.Finish(ctx); restoreErr != nil {
			pr.RolloutCompleted = false
			if pr.TriggerError == "" {
				pr.TriggerError = restoreErr.Error()
			}
			recordError("node_drain_restore", "node_restore_error", drainedNode, restoreErr.Error())
		}

		migState.pm.PauseAckMs = report.ComputeLatencyDist(migState.pauseAckLats)
		migState.pm.PublishMs = report.ComputeLatencyDist(migState.publishLats)
		migState.pm.ResumeFirstPingMs = report.ComputeLatencyDist(migState.resumeLats)
		pr.PauseMigration = migState.pm
		pr.RolloutDurationS = time.Since(stageStart).Seconds()
		return pr
	}

	// runControllerRollout rolls fast-sandbox-controller alone while launching dedicated
	// pre-SIGTERM in-flight FastPath RPCs (Pause, Full Snapshot, Create) right before the
	// Deployment patch to verify GracefulStop() never aborts in-flight RPCs and the new
	// controller seamlessly completes async Publishing -> Published handoffs.
	runControllerRollout := func(trigOpts RolloutTriggerOptions) RolloutPhaseResult {
		inflightN := spec.ControllerInflightOps
		if inflightN <= 0 {
			return runPhase("controller_rollout", "disruption", "controller_rollout", nil, func(pCtx context.Context) (*RolloutTriggerResult, error) {
				return hooks.RolloutTrigger.TriggerRollout(pCtx, "controller_rollout", trigOpts)
			})
		}

		// Pre-create dedicated in-flight target sandboxes with dirty disk state BEFORE
		// controller_rollout starts so their Pause / Full Snapshot FastPath RPCs run for
		// ~200-500ms and deterministically overlap SIGTERM / GracefulStop().
		inflightDirtyMiB := spec.PauseDirtyMiB
		if inflightDirtyMiB < 32 {
			inflightDirtyMiB = 32
		}
		prepInflightSbx := func(role string) *rolloutSurvivor {
			cRes, cErr := client.CreateSandbox(ctx, CreateOptions{
				TemplateID:            templateID,
				Image:                 baseImage,
				ResourceLimits:        limits,
				ReadinessPollInterval: pollInterval,
				ReadyTimeout:          defaultReadyTimeout,
				FirstExecCommand:      fmt.Sprintf("dd if=/dev/urandom of=%s bs=1M count=%d status=none && sync", rolloutPauseDirtyPath, inflightDirtyMiB),
				Metadata: map[string]string{
					"bench-suite":  s.Name(),
					"bench-run-id": rc.RunID,
					"bench-role":   "controller-inflight-" + role,
				},
			})
			if cRes != nil && cRes.SandboxID != "" {
				addCreatedSandbox(cRes.SandboxID)
			}
			if cErr != nil || cRes == nil {
				code := "inflight_prep_error"
				detail := "nil create result"
				sbxID := ""
				if cRes != nil {
					sbxID = cRes.SandboxID
				}
				if cErr != nil {
					code, _, _, _ = ClassifyError(cErr)
					if code == "" {
						code = "inflight_prep_error"
					}
					detail = cErr.Error()
				}
				recordError("controller_inflight_prep_"+role, code, sbxID, detail)
				survivorSetupFailures.Add(1)
				return nil
			}
			// Wait briefly for the Sandbox CR / API status to settle to Running so
			// CreateSnapshot/Pause immediately accepted right before SIGTERM never hits 409.
			settled := false
			waitDeadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(waitDeadline) && ctx.Err() == nil {
				gCtx, gCancel := context.WithTimeout(ctx, 3*time.Second)
				info, gErr := client.Lifecycle().GetSandbox(gCtx, cRes.SandboxID)
				gCancel()
				if gErr == nil && info != nil && info.Status.State == opensandbox.StateRunning {
					settled = true
					break
				}
				_ = sleepWithContext(ctx, 100*time.Millisecond)
			}
			if !settled {
				recordError("controller_inflight_prep_"+role, "inflight_prep_not_running", cRes.SandboxID,
					"sandbox did not settle to Running within 10s before controller_rollout")
				survivorSetupFailures.Add(1)
				client.BestEffortDelete(cRes.SandboxID)
				return nil
			}
			return &rolloutSurvivor{ID: cRes.SandboxID, Execd: cRes.Execd, Alive: true}
		}

		var pauseTarget, snapTarget *rolloutSurvivor
		var prepWG sync.WaitGroup
		prepWG.Add(2)
		go func() { defer prepWG.Done(); pauseTarget = prepInflightSbx("pause") }()
		go func() { defer prepWG.Done(); snapTarget = prepInflightSbx("snapshot") }()
		prepWG.Wait()

		type timedInflightOp struct {
			op    RolloutInflightOpResult
			start time.Time
			end   time.Time
		}
		var (
			infMu           sync.Mutex
			timedOps        []timedInflightOp
			createdInflight []string
			snapInflightID  string
			pauseInflightOK bool
			snapInflightOK  bool
			trigPatchAt     time.Time
			trigTermAt      time.Time
		)

		pr := runPhase("controller_rollout", "disruption", "controller_rollout", nil, func(pCtx context.Context) (*RolloutTriggerResult, error) {
			var (
				infWG      sync.WaitGroup
				launchOnce sync.Once
			)
			recordOp := func(op RolloutInflightOpResult, start, end time.Time) {
				infMu.Lock()
				timedOps = append(timedOps, timedInflightOp{op: op, start: start, end: end})
				infMu.Unlock()
			}

			launchInflight := func() {
				launchOnce.Do(func() {
					if pauseTarget != nil {
						infWG.Add(1)
						go func(id string) {
							defer infWG.Done()
							t0 := time.Now()
							opCtx, opCancel := context.WithTimeout(ctx, defaultPauseTimeout)
							_, pErr := client.PauseImmediate(opCtx, id)
							opCancel()
							t1 := time.Now()
							res := RolloutInflightOpResult{
								Kind:      "pause",
								SandboxID: id,
								LatencyMs: float64(t1.Sub(t0).Microseconds()) / 1000.0,
								OK:        pErr == nil,
							}
							if pErr != nil {
								res.ErrorCode, _, _, _ = ClassifyError(pErr)
								res.ErrorDetail = truncateString(pErr.Error(), 200)
								recordError("controller_inflight_pause", res.ErrorCode, id, pErr.Error())
							} else {
								infMu.Lock()
								pauseInflightOK = true
								infMu.Unlock()
							}
							recordOp(res, t0, t1)
						}(pauseTarget.ID)
					}

					if snapTarget != nil {
						infWG.Add(1)
						go func(id string) {
							defer infWG.Done()
							t0 := time.Now()
							opCtx, opCancel := context.WithTimeout(ctx, defaultPauseTimeout)
							snapName := fmt.Sprintf("bench-ctrl-inflight-%d", time.Now().UnixNano())
							sInfo, sErr := client.Lifecycle().CreateSnapshot(opCtx, id, opensandbox.CreateSnapshotRequest{
								Name: snapName,
								Mode: opensandbox.SnapshotModeFull,
							})
							opCancel()
							t1 := time.Now()
							res := RolloutInflightOpResult{
								Kind:      "snapshot",
								SandboxID: id,
								LatencyMs: float64(t1.Sub(t0).Microseconds()) / 1000.0,
								OK:        sErr == nil && sInfo != nil && sInfo.ID != "",
							}
							if sInfo != nil {
								res.SnapshotID = sInfo.ID
							}
							if sErr != nil {
								res.ErrorCode, _, _, _ = ClassifyError(sErr)
								res.ErrorDetail = truncateString(sErr.Error(), 200)
								recordError("controller_inflight_snapshot", res.ErrorCode, id, sErr.Error())
							} else if sInfo != nil && sInfo.ID != "" {
								infMu.Lock()
								snapInflightID = sInfo.ID
								snapInflightOK = true
								infMu.Unlock()
							}
							recordOp(res, t0, t1)
						}(snapTarget.ID)
					}

					createInflightCount := inflightN - 2
					if createInflightCount < 1 {
						createInflightCount = 1
					}
					for i := 0; i < createInflightCount; i++ {
						infWG.Add(1)
						go func(idx int) {
							defer infWG.Done()
							t0 := time.Now()
							timeoutSec := defaultSandboxTTLSeconds
							req := opensandbox.CreateSandboxRequest{
								Timeout: &timeoutSec,
								Metadata: map[string]string{
									"bench-suite":  s.Name(),
									"bench-run-id": rc.RunID,
									"bench-role":   "controller-inflight-create",
									"bench-idx":    strconv.Itoa(idx),
								},
							}
							if templateID != "" {
								req.TemplateID = templateID
							} else {
								img := baseImage
								if img == "" {
									img = "ubuntu:22.04"
								}
								req.Image = &opensandbox.ImageSpec{URI: img}
								req.Entrypoint = opensandbox.DefaultEntrypoint
								req.ResourceLimits = limits
							}
							opCtx, opCancel := context.WithTimeout(ctx, defaultRolloutCreateTimeout)
							info, cErr := client.Lifecycle().CreateSandbox(opCtx, req)
							opCancel()
							t1 := time.Now()
							res := RolloutInflightOpResult{
								Kind:      "create",
								LatencyMs: float64(t1.Sub(t0).Microseconds()) / 1000.0,
								OK:        cErr == nil && info != nil && info.ID != "",
							}
							if info != nil && info.ID != "" {
								res.SandboxID = info.ID
								addCreatedSandbox(info.ID)
								infMu.Lock()
								createdInflight = append(createdInflight, info.ID)
								infMu.Unlock()
							}
							if cErr != nil {
								res.ErrorCode, _, _, _ = ClassifyError(cErr)
								res.ErrorDetail = truncateString(cErr.Error(), 200)
								recordError("controller_inflight_create", res.ErrorCode, res.SandboxID, cErr.Error())
							}
							recordOp(res, t0, t1)
						}(i)
					}

					// Brief lead right before Deployment.Patch (after pre-patch K8s GET/LIST
					// calls have already completed) so in-flight HTTP/gRPC requests enter
					// FastPath right across the Patch / SIGTERM boundary.
					_ = sleepWithContext(pCtx, 40*time.Millisecond)
				})
			}

			ctrlOpts := trigOpts
			ctrlOpts.OnBeforePatch = launchInflight
			trigRes, trigErr := hooks.RolloutTrigger.TriggerRollout(pCtx, "controller_rollout", ctrlOpts)
			if trigRes != nil {
				trigPatchAt = trigRes.ControllerPatchAt
				trigTermAt = trigRes.ControllerTermAt
			}
			infWG.Wait()
			return trigRes, trigErr
		})

		infOps := make([]RolloutInflightOpResult, 0, len(timedOps))
		overlappedPatchCount := 0
		overlappedTermCount := 0
		for _, to := range timedOps {
			op := to.op
			if !trigPatchAt.IsZero() {
				ov := !to.end.Before(trigPatchAt)
				op.OverlappedPatch = &ov
				if ov {
					overlappedPatchCount++
				}
			}
			if !trigTermAt.IsZero() {
				// K8s Pod DeletionTimestamp has 1-second resolution, so allow a 1s slack on
				// op start to avoid false negatives when the request started in the same second.
				ov := to.start.Before(trigTermAt.Add(time.Second)) && !to.end.Before(trigTermAt)
				op.OverlappedTerm = &ov
				if ov {
					overlappedTermCount++
				}
			}
			infOps = append(infOps, op)
		}

		// Post-restart async handoff verification: confirm in-flight Pause and Full Snapshot
		// accepted right around SIGTERM finish Publishing -> Published under the NEW controller.
		handoffAttempted := 0
		handoffSucceeded := 0
		if pauseTarget != nil && pauseInflightOK && hooks.PublishWaiter != nil {
			handoffAttempted++
			hCtx, hCancel := context.WithTimeout(ctx, defaultPauseTimeout)
			hErr := hooks.PublishWaiter.WaitSandboxPublished(hCtx, pauseTarget.ID, 250*time.Millisecond)
			hCancel()
			ok := hErr == nil
			if ok {
				handoffSucceeded++
			} else {
				code, _, _, _ := ClassifyError(hErr)
				recordError("controller_inflight_pause_handoff", code, pauseTarget.ID, hErr.Error())
			}
			for i := range infOps {
				if infOps[i].Kind == "pause" && infOps[i].SandboxID == pauseTarget.ID {
					v := ok
					infOps[i].AsyncHandoff = &v
				}
			}
		}
		if snapInflightOK && snapInflightID != "" {
			handoffAttempted++
			hCtx, hCancel := context.WithTimeout(ctx, defaultPauseTimeout)
			_, hErr := client.WaitSnapshotPublished(hCtx, snapInflightID, 500*time.Millisecond)
			hCancel()
			ok := hErr == nil
			if ok {
				handoffSucceeded++
			} else {
				code, _, _, _ := ClassifyError(hErr)
				recordError("controller_inflight_snapshot_handoff", code, snapInflightID, hErr.Error())
			}
			for i := range infOps {
				if infOps[i].Kind == "snapshot" && infOps[i].SnapshotID == snapInflightID {
					v := ok
					infOps[i].AsyncHandoff = &v
				}
			}
		}

		// Clean up all dedicated in-flight resources.
		if snapInflightID != "" {
			client.BestEffortDeleteSnapshot(snapInflightID)
		}
		if pauseTarget != nil {
			client.BestEffortDelete(pauseTarget.ID)
		}
		if snapTarget != nil {
			client.BestEffortDelete(snapTarget.ID)
		}
		for _, id := range createdInflight {
			client.BestEffortDelete(id)
		}

		infSummary := pr.ControllerInflight
		if infSummary == nil {
			infSummary = &RolloutControllerInflightResult{}
		}
		infSummary.Attempted = len(infOps)
		infSummary.OverlappedPatchCount = overlappedPatchCount
		infSummary.OverlappedTermCount = overlappedTermCount
		for _, op := range infOps {
			if op.OK {
				infSummary.Succeeded++
			} else {
				infSummary.Aborted++
			}
		}
		infSummary.AsyncHandoffAttempted = handoffAttempted
		infSummary.AsyncHandoffSucceeded = handoffSucceeded
		infSummary.Ops = infOps
		pr.ControllerInflight = infSummary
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

		if sc == "controller_rollout" {
			phases = append(phases, runControllerRollout(trigOpts))
			continue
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
			phases = append(phases, runStagedPoolRollout(trigOpts, false))
			continue
		}

		if sc == "pool_rollout_inplace" && stagedTrigger != nil {
			phases = append(phases, runStagedPoolRollout(trigOpts, true))
			continue
		}

		if sc == "node_drain" && stagedTrigger != nil {
			phases = append(phases, runNodeDrain(trigOpts))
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

		if sc == "multi_fastlet_colocation" {
			holdDur := trigOpts.ColocationHold
			if holdDur <= 0 {
				holdDur = 10 * time.Second
			}
			trigOpts.OnColocationReady = func(cCtx context.Context, colocPoolName string) error {
				// Drive live sandbox create -> write+fsync -> delete workloads directly against
				// the temporary co-located Fastlet pool so shared hostPath cache/GC contention
				// between co-located Fastlets is actively exercised during the hold window.
				holdCtx, holdCancel := context.WithTimeout(cCtx, holdDur)
				defer holdCancel()

				var (
					wWG       sync.WaitGroup
					wErrMu    sync.Mutex
					firstErr  error
					colocOK   atomic.Int32
					colocFail atomic.Int32
				)
				for worker := 0; worker < 2; worker++ {
					wWG.Add(1)
					go func(idx int) {
						defer wWG.Done()
						for iter := 0; holdCtx.Err() == nil; iter++ {
							opCtx, opCancel := context.WithTimeout(cCtx, defaultRolloutCreateTimeout)
							cRes, cErr := client.CreateSandbox(opCtx, CreateOptions{
								TemplateID:            templateID,
								Image:                 baseImage,
								ResourceLimits:        limits,
								Extensions:            map[string]string{"poolRef": colocPoolName},
								ReadinessPollInterval: pollInterval,
								ReadyTimeout:          defaultRolloutCreateTimeout,
								SkipFirstExec:         true,
								Metadata: map[string]string{
									"bench-suite":  s.Name(),
									"bench-run-id": rc.RunID,
									"bench-phase":  "multi_fastlet_colocation_pool",
									"bench-worker": fmt.Sprintf("%d-%d", idx, iter),
								},
							})
							if cErr != nil || cRes == nil || cRes.SandboxID == "" {
								opCancel()
								if cErr == nil {
									cErr = fmt.Errorf("empty create response on co-located pool %s", colocPoolName)
								}
								colocFail.Add(1)
								code, _, _, _ := ClassifyError(cErr)
								if code == "" {
									code = "colocation_create_error"
								}
								recordError("colocation_pool_workload", code, colocPoolName, cErr.Error())
								wErrMu.Lock()
								if firstErr == nil {
									firstErr = cErr
								}
								wErrMu.Unlock()
								return
							}
							sbxID := cRes.SandboxID
							if execd, rErr := client.ResolveExecd(opCtx, sbxID); rErr == nil && execd != nil {
								ioCmd := fmt.Sprintf("dd if=/dev/zero of=/var/tmp/coloc-%d.bin bs=1M count=4 conv=fsync status=none && sync", iter)
								if _, eErr := client.ExecCommandWithRetry(opCtx, execd, ioCmd, 2, 150*time.Millisecond); eErr != nil {
									colocFail.Add(1)
									code, _, _, _ := ClassifyError(eErr)
									if code == "" {
										code = "colocation_exec_error"
									}
									recordError("colocation_pool_workload", code, sbxID, eErr.Error())
									wErrMu.Lock()
									if firstErr == nil {
										firstErr = eErr
									}
									wErrMu.Unlock()
								} else {
									colocOK.Add(1)
								}
							} else {
								colocOK.Add(1)
							}
							opCancel()
							delCtx, delCancel := context.WithTimeout(context.Background(), 20*time.Second)
							_ = client.Delete(delCtx, sbxID)
							delCancel()
						}
					}(worker)
				}
				wWG.Wait()
				if firstErr != nil {
					return fmt.Errorf("co-located pool %s live workload failed (ok=%d fail=%d): %w", colocPoolName, colocOK.Load(), colocFail.Load(), firstErr)
				}
				if colocOK.Load() == 0 {
					return fmt.Errorf("co-located pool %s completed 0 live sandboxes during hold", colocPoolName)
				}
				return nil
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
		if eg := ph.EgressContinuity; eg != nil && eg.Enabled {
			if eg.PolicyEscapes > 0 {
				failureReasons = append(failureReasons, fmt.Sprintf("%s: %d egress policy escape(s) detected (denied target reachable)", ph.Phase, eg.PolicyEscapes))
			}
			if eg.AllowOK < eg.AllowTotal {
				failureReasons = append(failureReasons, fmt.Sprintf("%s: egress allowlist continuity failed (%d/%d ok)", ph.Phase, eg.AllowOK, eg.AllowTotal))
			}
			if eg.VaultOK < eg.VaultTotal {
				failureReasons = append(failureReasons, fmt.Sprintf("%s: credential vault continuity/rotation failed (%d/%d ok)", ph.Phase, eg.VaultOK, eg.VaultTotal))
			}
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

		checkPauseMigration := func(label string, pm *RolloutPauseMigrationResult, requireNewNode bool) {
			if pm == nil || pm.Attempted == 0 {
				return
			}
			if pm.OldPodPreservedUntilPublish != nil && !*pm.OldPodPreservedUntilPublish {
				failureReasons = append(failureReasons, fmt.Sprintf("%s: old Fastlet Pod disappeared before Pause checkpoint publish completed", label))
			}
			if !pm.OldPodDeletedAfterDrain {
				failureReasons = append(failureReasons, fmt.Sprintf("%s: draining old Fastlet Pods were not deleted after survivors released", label))
			}
			incomplete := pm.PauseSucceeded < pm.Attempted || pm.PublishSucceeded < pm.Attempted ||
				pm.ResumeSucceeded < pm.Attempted || pm.MarkerIntact < pm.Attempted ||
				pm.ResumedOnNewFastlet < pm.Attempted
			if spec.PauseDirtyMemoryMiB > 0 && pm.MemProcessIntact < pm.Attempted {
				incomplete = true
			}
			if egressActive && (pm.EgressPolicyIntact < pm.Attempted || pm.VaultIntact < pm.Attempted) {
				incomplete = true
			}
			if requireNewNode && pm.ResumedOnNewNode < pm.Attempted {
				incomplete = true
			}
			if incomplete {
				failureReasons = append(failureReasons, fmt.Sprintf(
					"%s: pause-migration incomplete (attempted=%d pause=%d publish=%d resume=%d marker=%d mem=%d egress=%d vault=%d new_fastlet=%d new_node=%d)",
					label, pm.Attempted, pm.PauseSucceeded, pm.PublishSucceeded, pm.ResumeSucceeded,
					pm.MarkerIntact, pm.MemProcessIntact, pm.EgressPolicyIntact, pm.VaultIntact,
					pm.ResumedOnNewFastlet, pm.ResumedOnNewNode))
			}
		}

		switch ph.Scenario {
		case "controller_rollout":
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
			if inf := ph.ControllerInflight; inf != nil {
				if inf.Attempted > 0 && inf.OverlappedPatchCount == 0 {
					failureReasons = append(failureReasons, fmt.Sprintf("controller_rollout: 0/%d in-flight FastPath RPC(s) overlapped Deployment.Patch", inf.Attempted))
				}
				if inf.Attempted > 0 && inf.OverlappedTermCount == 0 {
					log.Warn("controller_rollout in-flight RPCs overlapped Patch but completed before observed Pod termination start",
						"attempted", inf.Attempted, "overlapped_patch", inf.OverlappedPatchCount)
				}
				if inf.Aborted > 0 {
					failureReasons = append(failureReasons, fmt.Sprintf("controller_rollout: %d/%d pre-SIGTERM in-flight FastPath RPC(s) aborted", inf.Aborted, inf.Attempted))
				}
				if inf.AsyncHandoffSucceeded < inf.AsyncHandoffAttempted {
					failureReasons = append(failureReasons, fmt.Sprintf("controller_rollout: async Publishing handoff incomplete across restart (%d/%d)", inf.AsyncHandoffSucceeded, inf.AsyncHandoffAttempted))
				}
			}
		case "pool_rollout", "pool_rollout_inplace":
			if ph.FailedCreates > 0 {
				failureReasons = append(failureReasons, fmt.Sprintf("%s: %d incremental create(s) failed", ph.Scenario, ph.FailedCreates))
			}
			if ph.CreatesOnOldPods > 0 {
				failureReasons = append(failureReasons, fmt.Sprintf("%s: %d create(s) landed on Draining old Fastlet Pod(s)", ph.Scenario, ph.CreatesOnOldPods))
			}
			if ph.SurvivorPingTotal > 0 && ph.SurvivorPingOK < ph.SurvivorPingTotal {
				failureReasons = append(failureReasons, fmt.Sprintf("%s: survivor ping disrupted while Draining (%d/%d ok)", ph.Scenario, ph.SurvivorPingOK, ph.SurvivorPingTotal))
			}
			checkPauseMigration(ph.Scenario, ph.PauseMigration, false)
		case "node_drain":
			if ph.FailedCreates > 0 {
				failureReasons = append(failureReasons, fmt.Sprintf("node_drain: %d incremental create(s) failed", ph.FailedCreates))
			}
			if ph.CreatesOnOldPods > 0 {
				failureReasons = append(failureReasons, fmt.Sprintf("node_drain: %d create(s) landed on cordoned/drained node", ph.CreatesOnOldPods))
			}
			if ph.SurvivorPingTotal > 0 && ph.SurvivorPingOK < ph.SurvivorPingTotal {
				failureReasons = append(failureReasons, fmt.Sprintf("node_drain: peer survivor ping disrupted (%d/%d ok)", ph.SurvivorPingOK, ph.SurvivorPingTotal))
			}
			checkPauseMigration("node_drain", ph.PauseMigration, true)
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

	setupFailCount := int(survivorSetupFailures.Load())
	status := "passed"
	if totalOps == 0 || setupFailCount > 0 || len(failureReasons) > 0 || ctx.Err() != nil {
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
			"scenarios":                            spec.Scenarios,
			"target_rps":                           spec.TargetRPS,
			"baseline_seconds":                     spec.BaselineSeconds,
			"post_rollout_seconds":                 spec.PostRolloutSeconds,
			"rollout_timeout_seconds":              spec.RolloutTimeoutSeconds,
			"colocation_hold_seconds":              spec.ColocationHoldSeconds,
			"drain_hold_seconds":                   spec.DrainHoldSeconds,
			"blocked_observe_seconds":              spec.BlockedObserveSeconds,
			"survivor_count":                       spec.SurvivorCount,
			"survivor_probe_interval_ms":           spec.SurvivorProbeIntervalMs,
			"survivor_create_concurrency":          spec.SurvivorCreateConcurrency,
			"disk_io_probe_interval_ms":            spec.DiskIOProbeIntervalMs,
			"disk_io_write_kib":                    ioWriteKiB,
			"pause_dirty_mib":                      spec.PauseDirtyMiB,
			"pause_dirty_memory_mib":               spec.PauseDirtyMemoryMiB,
			"pause_concurrency":                    spec.PauseConcurrency,
			"controller_inflight_ops":              spec.ControllerInflightOps,
			"egress_verify_active":                 egressActive,
			"relax_anti_affinity_for_pool_rollout": spec.RelaxAntiAffinityForPoolRollout == nil || *spec.RelaxAntiAffinityForPoolRollout,
			"readiness_poll_ms":                    spec.ReadinessPollMs,
			"pool_name":                            spec.PoolName,
			"daemonset_name":                       spec.DaemonSetName,
			"controller_deployment_name":           spec.ControllerDeploymentName,
			"phases":                               phases,
			"worst_max_outage_window_ms":           worstOutageMs,
			"worst_survivor_disk_io_stall_ms":      worstDiskIOStallMs,
			"min_create_success_pct":               minCreateSuccessPct,
			"total_survivor_drops":                 totalSurvivorDrops,
			"total_long_proc_drops":                totalLongProcDrops,
			"total_survivor_disk_io_errors":        totalDiskIOErrors,
			"survivor_setup_failures":              setupFailCount,
			"baseline_api_ack_p99_ms":              baseAckDist.P99Ms,
			"baseline_first_ping_p99_ms":           basePingDist.P99Ms,
			"post_rollout_create_success_pct":      postRolloutSuccessPct,
			"failure_reasons":                      failureReasons,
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
// periodic write+fsync operations directly against the sandbox rootfs inside the VM,
// logging per-operation wall-clock latency to /dev/shm (capturing ublk user-recovery
// I/O quiesce stalls and EIO errors) while acting as a long-lived process canary.
func buildInVMDiskIOProbeCommand(intervalSec float64, writeKiB int) string {
	if writeKiB <= 0 {
		writeKiB = 4
	}
	py := fmt.Sprintf(`import os, time
p, logp, pidp = %q, %q, %q
with open(pidp, "w") as f:
    f.write(str(os.getpid()))
buf = b"x" * (%d * 1024)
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
`, rolloutIOProbeDataPath, rolloutIOProbeLogPath, rolloutIOProbePIDPath, writeKiB, intervalSec)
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
	egress := true
	return &profile.RolloutDisruptionSuiteSpec{
		Scenarios: []string{
			"controller_rollout",
			"pool_rollout_blocked",
			"pool_rollout",
			"pool_rollout_inplace",
			"multi_fastlet_colocation",
			"daemonset_rollout",
			"node_drain",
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
		DiskIOWriteKiB:                  4,
		PauseDirtyMiB:                   16,
		PauseDirtyMemoryMiB:             0,
		PauseConcurrency:                2,
		SurvivorCreateConcurrency:       8,
		ControllerInflightOps:           4,
		EgressVerify:                    &egress,
		EchoListenPort:                  18088,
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
	if src.DiskIOWriteKiB > 0 {
		dst.DiskIOWriteKiB = src.DiskIOWriteKiB
	}
	if src.PauseDirtyMiB > 0 {
		dst.PauseDirtyMiB = src.PauseDirtyMiB
	}
	if src.PauseDirtyMemoryMiB > 0 {
		dst.PauseDirtyMemoryMiB = src.PauseDirtyMemoryMiB
	}
	if src.PauseConcurrency > 0 {
		dst.PauseConcurrency = src.PauseConcurrency
	}
	if src.SurvivorCreateConcurrency > 0 {
		dst.SurvivorCreateConcurrency = src.SurvivorCreateConcurrency
	}
	if src.ControllerInflightOps > 0 {
		dst.ControllerInflightOps = src.ControllerInflightOps
	}
	if src.EgressVerify != nil {
		v := *src.EgressVerify
		dst.EgressVerify = &v
	}
	if strings.TrimSpace(src.EchoServiceHost) != "" {
		dst.EchoServiceHost = strings.TrimSpace(src.EchoServiceHost)
	}
	if src.EchoListenPort > 0 {
		dst.EchoListenPort = src.EchoListenPort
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
