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
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/report"
)

const (
	defaultMixedDurationSecondsPerTier   = 300
	defaultMixedActiveRatio              = 0.50
	defaultMixedBurstRatio               = 0.30
	defaultMixedActiveCPUCores           = 0.20
	defaultMixedActiveMemoryMiB          = 320
	defaultMixedActiveDiskMiB            = 16
	defaultMixedBurstCPUCores            = 1.25
	defaultMixedBurstMemoryMiB           = 1024
	defaultMixedBurstDiskMiB             = 64
	defaultMixedBurstStressSeconds       = 5
	defaultMixedBurstCooldownSeconds     = 3
	defaultMixedBurstCreateConcurrency   = 64
	defaultMixedBatchCreateConcurrency   = 64
	defaultMixedMaxFailureRate           = 0.05
	defaultMixedProbeSampleSize          = 8
	defaultMixedProbeIntervalSeconds     = 3
	defaultMixedEchoListenPort           = 18088
	defaultMixedMinStateRootFreeGiB      = 10
	defaultMixedReadinessPollMs          = 10
	defaultMixedSandboxTimeoutSeconds    = 3600
	defaultMixedCreateCallTimeout        = 90 * time.Second
	defaultMixedWaveTeardownTimeout      = 45 * time.Second
	defaultMixedDrainTimeout             = 3 * time.Minute
	defaultMixedOOMOvercommitMemoryRatio = 32.0
	defaultMixedOOMTargetBudgetMiB       = 102400
	defaultMixedPostOOMProbeCount        = 8
)

// MixedWorkloadTierResult records single-node telemetry, burst lifecycle metrics, and
// resident active/idle tail-latency isolation for one 50% / 30% / 20% capacity tier.
type MixedWorkloadTierResult struct {
	TargetTotal           int     `json:"target_total"`
	TargetActive          int     `json:"target_active"`
	TargetBurst           int     `json:"target_burst"`
	TargetIdle            int     `json:"target_idle"`
	ReadyActive           int     `json:"ready_active"`
	ReadyIdle             int     `json:"ready_idle"`
	ActiveWorkersAliveEnd int     `json:"active_workers_alive_end"`
	PeakLiveSandboxes     int     `json:"peak_live_sandboxes"`
	DurationSeconds       float64 `json:"duration_seconds"`

	WavesCompleted            int                 `json:"waves_completed"`
	BurstCreateAttempted      int                 `json:"burst_create_attempted"`
	BurstCreateSucceeded      int                 `json:"burst_create_succeeded"`
	BurstCreateFailed         int                 `json:"burst_create_failed"`
	BurstAdmission429         int                 `json:"burst_admission_429"`
	BurstWaveCreateMeanRPS    float64             `json:"burst_wave_create_mean_rps,omitempty"`
	BurstWaveCreatePeakRPS    float64             `json:"burst_wave_create_peak_rps,omitempty"`
	BurstCreateAPIAck         *report.LatencyDist `json:"burst_create_api_ack,omitempty"`
	BurstCreateFirstPing      *report.LatencyDist `json:"burst_create_first_ping,omitempty"`
	BurstEndpointResolveDelta *report.LatencyDist `json:"burst_endpoint_resolve_delta,omitempty"`
	BurstExecAttempted        int                 `json:"burst_exec_attempted"`
	BurstExecSucceeded        int                 `json:"burst_exec_succeeded"`
	BurstExecFailed           int                 `json:"burst_exec_failed"`
	BurstExecLatency          *report.LatencyDist `json:"burst_exec_latency,omitempty"`
	BurstWaveTeardown         *report.LatencyDist `json:"burst_wave_teardown_ms,omitempty"`

	SteadyActiveExec    *report.LatencyDist `json:"steady_active_exec,omitempty"`
	MixedActiveExec     *report.LatencyDist `json:"mixed_active_exec,omitempty"`
	ActiveExecP99Ratio  float64             `json:"active_exec_p99_ratio,omitempty"`
	SteadyActivePing    *report.LatencyDist `json:"steady_active_ping,omitempty"`
	MixedActivePing     *report.LatencyDist `json:"mixed_active_ping,omitempty"`
	SteadyIdlePing      *report.LatencyDist `json:"steady_idle_ping,omitempty"`
	MixedIdlePing       *report.LatencyDist `json:"mixed_idle_ping,omitempty"`
	IdlePingP99Ratio    float64             `json:"idle_ping_p99_ratio,omitempty"`
	ResidentProbeTotal  int                 `json:"resident_probe_total"`
	ResidentProbeFailed int                 `json:"resident_probe_failed"`

	SteadyHostCPUPct         float64             `json:"steady_host_cpu_pct,omitempty"`
	SteadyHostLoad1m         float64             `json:"steady_host_load1m,omitempty"`
	SteadyMemAvailableMiB    float64             `json:"steady_mem_available_mib,omitempty"`
	SteadyMemUsedDeltaMiB    float64             `json:"steady_mem_used_delta_mib,omitempty"`
	SteadyFCPssTotalMiB      float64             `json:"steady_fc_pss_total_mib,omitempty"`
	SteadyFCPssPerSbxMiB     float64             `json:"steady_fc_pss_per_sbx_mib,omitempty"`
	MixedHostCPUMeanPct      float64             `json:"mixed_host_cpu_mean_pct,omitempty"`
	MixedHostCPUPeakPct      float64             `json:"mixed_host_cpu_peak_pct,omitempty"`
	MixedHostLoad1mPeak      float64             `json:"mixed_host_load1m_peak,omitempty"`
	CPUPressureSomeAvg10Peak float64             `json:"cpu_psi_some_avg10_peak,omitempty"`
	CPUPressureSomeAvg60Peak float64             `json:"cpu_psi_some_avg60_peak,omitempty"`
	MemPressureFullAvg10Peak float64             `json:"mem_psi_full_avg10_peak,omitempty"`
	MemPressureFullAvg60Peak float64             `json:"mem_psi_full_avg60_peak,omitempty"`
	MemAvailableMinMiB       float64             `json:"mem_available_min_mib,omitempty"`
	PeakMemUsedDeltaMiB      float64             `json:"peak_mem_used_delta_mib,omitempty"`
	PeakFCPssTotalMiB        float64             `json:"peak_fc_pss_total_mib,omitempty"`
	PeakFCPssPerSbxMiB       float64             `json:"peak_fc_pss_per_sbx_mib,omitempty"`
	PeakFCRssPerSbxMiB       float64             `json:"peak_fc_rss_per_sbx_mib,omitempty"`
	SlabPeakMiB              float64             `json:"slab_peak_mib,omitempty"`
	SUnreclaimPeakMiB        float64             `json:"sunreclaim_peak_mib,omitempty"`
	FastletDaemonCPUCores    float64             `json:"fastlet_daemon_cpu_cores,omitempty"`
	PodLoad                  *EgressPhaseLoad    `json:"pod_load,omitempty"`
	UblkdRSSPeakMiB          float64             `json:"ublkd_rss_peak_mib,omitempty"`
	ProxyRSSPeakMiB          float64             `json:"proxy_rss_peak_mib,omitempty"`
	OutboundEchoRequests     int64               `json:"outbound_echo_requests,omitempty"`
	MinStateRootFreeGiB      float64             `json:"min_stateroot_free_gib,omitempty"`
	HostOOMKills             int64               `json:"host_oom_kills"`
	PodCgroupOOMKills        int64               `json:"pod_cgroup_oom_kills"`
	CgroupMemoryLimitMiB     float64             `json:"cgroup_memory_limit_mib,omitempty"`
	CgroupMemoryPeakMiB      float64             `json:"cgroup_memory_peak_mib,omitempty"`
	SandboxCgroupOOMEvents   int64               `json:"sandbox_cgroup_oom_events,omitempty"`
	SandboxCgroupOOMKills    int64               `json:"sandbox_cgroup_oom_kills,omitempty"`
	SiblingDaemonOOMKills    int64               `json:"sibling_daemon_oom_kills,omitempty"`
	PodOuterLocalOOMKills    int64               `json:"pod_outer_local_oom_kills,omitempty"`
	EscapedHostOOMKills      int64               `json:"escaped_host_oom_kills,omitempty"`
	DaemonRestarts           int32               `json:"daemon_restarts,omitempty"`
	AllDaemonsHealthy        bool                `json:"all_daemons_healthy,omitempty"`
	OOMWavesObserved         int                 `json:"oom_waves_observed,omitempty"`
	ActiveOOMVictims         int                 `json:"active_oom_victims,omitempty"`
	IdleOOMVictims           int                 `json:"idle_oom_victims,omitempty"`
	AdmissionBlockedObserved bool                `json:"admission_blocked_observed,omitempty"`
	OOMGuardProbeAttempted   int                 `json:"oom_guard_probe_attempted,omitempty"`
	OOMGuardProbeRejected429 int                 `json:"oom_guard_probe_rejected_429,omitempty"`
	AdmissionRecoveries      int                 `json:"admission_recoveries,omitempty"`
	AdmissionRecoveryMs      *report.LatencyDist `json:"admission_recovery_ms,omitempty"`
	PostOOMProbesAttempted   int                 `json:"post_oom_probes_attempted,omitempty"`
	PostOOMProbesSucceeded   int                 `json:"post_oom_probes_succeeded,omitempty"`
	PostOOMCreateFirstPing   *report.LatencyDist `json:"post_oom_create_first_ping,omitempty"`
	PostOOMExecLatency       *report.LatencyDist `json:"post_oom_exec_latency,omitempty"`
	DrainRecoverySeconds     float64             `json:"drain_recovery_seconds,omitempty"`
	StoppedEarly             bool                `json:"stopped_early,omitempty"`
	StopReason               string              `json:"stop_reason,omitempty"`
}

// MixedWorkloadOOMIsolationSummary aggregates Sandbox cgroup OOM kills, sibling daemon/host
// survival verification, ResourceAware admission circuit-breaking, and post-OOM self-healing.
type MixedWorkloadOOMIsolationSummary struct {
	Enabled                     bool                    `json:"enabled"`
	TempPoolName                string                  `json:"temp_pool_name,omitempty"`
	OvercommitMemoryRatio       float64                 `json:"overcommit_memory_ratio"`
	CgroupBudgetMiB             int                     `json:"cgroup_budget_mib"`
	MaxSlots                    int                     `json:"max_slots"`
	SandboxMemoryMiB            int                     `json:"sandbox_memory_mib"`
	TotalSandboxCgroupOOMEvents int64                   `json:"total_sandbox_cgroup_oom_events"`
	TotalSandboxCgroupOOMs      int64                   `json:"total_sandbox_cgroup_oom_kills"`
	TotalSiblingDaemonOOMs      int64                   `json:"total_sibling_daemon_oom_kills"`
	TotalPodOuterLocalOOMs      int64                   `json:"total_pod_outer_local_oom_kills"`
	TotalHostVmstatOOMDelta     int64                   `json:"total_host_vmstat_oom_delta"`
	TotalEscapedHostOOMs        int64                   `json:"total_escaped_host_oom_kills"`
	TotalBurstExecFailed        int                     `json:"total_burst_exec_failed"`
	TotalActiveOOMVictims       int                     `json:"total_active_oom_victims"`
	TotalIdleOOMVictims         int                     `json:"total_idle_oom_victims"`
	TotalDaemonRestarts         int32                   `json:"total_daemon_restarts"`
	AllDaemonsHealthy           bool                    `json:"all_daemons_healthy"`
	AdmissionBlockedObserved    bool                    `json:"admission_blocked_observed"`
	OOMGuardProbeAttempted      int                     `json:"oom_guard_probe_attempted"`
	OOMGuardProbeRejected429    int                     `json:"oom_guard_probe_rejected_429"`
	PostOOMProbesAttempted      int                     `json:"post_oom_probes_attempted"`
	PostOOMProbesSucceeded      int                     `json:"post_oom_probes_succeeded"`
	FinalBlastRadius            *OOMBlastRadiusSnapshot `json:"final_blast_radius,omitempty"`
}

// MixedWorkloadSuite runs a single-Fastlet realistic production workload mix:
// 50% sustained coding/agent sandboxes + 30% dynamic create-stress-destroy burst waves + 20% idle sandboxes.
// It backs two orthogonal opt-in suites:
//   - "mixed-workload": primary-pool capacity, throughput, and resident tail-latency isolation (0 OOM expected)
//   - "mixed-oom-isolation": temporary bounded-budget SandboxPool cgroup OOM blast-radius & self-healing verification
type MixedWorkloadSuite struct {
	cfg            suiteConfig
	defaultOOMMode bool
}

func NewMixedWorkloadSuite(opts ...SuiteOption) *MixedWorkloadSuite {
	s := &MixedWorkloadSuite{defaultOOMMode: false}
	for _, opt := range opts {
		opt(&s.cfg)
	}
	return s
}

func NewMixedOOMIsolationSuite(opts ...SuiteOption) *MixedWorkloadSuite {
	s := &MixedWorkloadSuite{defaultOOMMode: true}
	for _, opt := range opts {
		opt(&s.cfg)
	}
	return s
}

func (s *MixedWorkloadSuite) Name() string {
	if s.defaultOOMMode {
		return "mixed-oom-isolation"
	}
	return "mixed-workload"
}

func (s *MixedWorkloadSuite) Description() string {
	if s.defaultOOMMode {
		return "Opt-in single-Fastlet mixed workload (50% active + 30% burst + 20% idle) verifying Sandbox cgroup OOM blast-radius isolation, daemon/host survival, and post-OOM self-healing"
	}
	return "Opt-in single-Fastlet realistic mixed workload (50% sustained coding/agent load + 30% dynamic create-stress-destroy burst waves + 20% idle) across multi-minute capacity tiers"
}

func (s *MixedWorkloadSuite) SupportedRuntimes() []string {
	return []string{profile.RuntimeFastSandboxOverlayBD}
}

func (s *MixedWorkloadSuite) OptIn() bool { return true }

type mixedResidentSandbox struct {
	id    string
	role  string
	execd *opensandbox.ExecdClient
}

func resolveMixedWorkloadSpec(rc RunContext, defaultOOMMode bool) profile.MixedWorkloadSuiteSpec {
	measureRec := true
	spec := profile.MixedWorkloadSuiteSpec{
		DurationSecondsPerTier: defaultMixedDurationSecondsPerTier,
		ActiveRatio:            defaultMixedActiveRatio,
		BurstRatio:             defaultMixedBurstRatio,
		ActiveCPUCores:         defaultMixedActiveCPUCores,
		ActiveMemoryMiB:        defaultMixedActiveMemoryMiB,
		ActiveDiskMiB:          defaultMixedActiveDiskMiB,
		BurstCPUCores:          defaultMixedBurstCPUCores,
		BurstMemoryMiB:         defaultMixedBurstMemoryMiB,
		BurstDiskMiB:           defaultMixedBurstDiskMiB,
		BurstStressSeconds:     defaultMixedBurstStressSeconds,
		BurstCooldownSeconds:   defaultMixedBurstCooldownSeconds,
		BurstCreateConcurrency: defaultMixedBurstCreateConcurrency,
		BatchCreateConcurrency: defaultMixedBatchCreateConcurrency,
		MaxFailureRate:         defaultMixedMaxFailureRate,
		ProbeSampleSize:        defaultMixedProbeSampleSize,
		ProbeIntervalSeconds:   defaultMixedProbeIntervalSeconds,
		EchoListenPort:         defaultMixedEchoListenPort,
		MeasureRecovery:        &measureRec,
		MinStateRootFreeGiB:    defaultMixedMinStateRootFreeGiB,
		ReadinessPollMs:        defaultMixedReadinessPollMs,
		SandboxTimeoutSeconds:  defaultMixedSandboxTimeoutSeconds,
	}
	if rc.Profile == nil {
		profile.ApplyMixedSuiteDefaults(&spec, defaultOOMMode)
		return spec
	}
	var raw *profile.MixedWorkloadSuiteSpec
	if defaultOOMMode {
		raw = rc.Profile.Suites.MixedOOMIsolation
	} else {
		raw = rc.Profile.Suites.MixedWorkload
	}
	if raw == nil {
		profile.ApplyMixedSuiteDefaults(&spec, defaultOOMMode)
		return spec
	}
	in := *raw
	if in.VerifyOOMIsolation != nil {
		v := *in.VerifyOOMIsolation
		spec.VerifyOOMIsolation = &v
	}
	if len(in.Steps) > 0 {
		spec.Steps = append([]int(nil), in.Steps...)
	}
	if in.DurationSecondsPerTier > 0 {
		spec.DurationSecondsPerTier = in.DurationSecondsPerTier
	}
	if in.ActiveRatio > 0 || in.BurstRatio > 0 {
		if in.ActiveRatio > 0 {
			spec.ActiveRatio = min(1.0, in.ActiveRatio)
		}
		if in.BurstRatio > 0 {
			spec.BurstRatio = min(1.0, in.BurstRatio)
		}
		if spec.ActiveRatio+spec.BurstRatio > 1.0 {
			if in.ActiveRatio > 0 && in.BurstRatio == 0 {
				spec.BurstRatio = math.Max(0, 1.0-spec.ActiveRatio)
			} else if in.BurstRatio > 0 && in.ActiveRatio == 0 {
				spec.ActiveRatio = math.Max(0, 1.0-spec.BurstRatio)
			} else {
				spec.BurstRatio = math.Max(0, 1.0-spec.ActiveRatio)
			}
		}
	}
	if in.ActiveCPUCores > 0 {
		spec.ActiveCPUCores = in.ActiveCPUCores
	}
	if in.ActiveMemoryMiB > 0 {
		spec.ActiveMemoryMiB = in.ActiveMemoryMiB
	}
	if in.ActiveDiskMiB > 0 {
		spec.ActiveDiskMiB = in.ActiveDiskMiB
	}
	if in.BurstCPUCores > 0 {
		spec.BurstCPUCores = in.BurstCPUCores
	}
	if in.BurstMemoryMiB > 0 {
		spec.BurstMemoryMiB = in.BurstMemoryMiB
	}
	if in.BurstDiskMiB > 0 {
		spec.BurstDiskMiB = in.BurstDiskMiB
	}
	if in.BurstStressSeconds > 0 {
		spec.BurstStressSeconds = in.BurstStressSeconds
	}
	if in.BurstCooldownSeconds > 0 {
		spec.BurstCooldownSeconds = in.BurstCooldownSeconds
	}
	if in.BurstCreateConcurrency > 0 {
		spec.BurstCreateConcurrency = in.BurstCreateConcurrency
	}
	if in.BatchCreateConcurrency > 0 {
		spec.BatchCreateConcurrency = in.BatchCreateConcurrency
	}
	if in.MaxFailureRate > 0 {
		spec.MaxFailureRate = in.MaxFailureRate
	}
	if in.ProbeSampleSize > 0 {
		spec.ProbeSampleSize = in.ProbeSampleSize
	}
	if in.ProbeIntervalSeconds > 0 {
		spec.ProbeIntervalSeconds = in.ProbeIntervalSeconds
	}
	if strings.TrimSpace(in.EchoServiceHost) != "" {
		spec.EchoServiceHost = strings.TrimSpace(in.EchoServiceHost)
	}
	if in.EchoListenPort > 0 {
		spec.EchoListenPort = in.EchoListenPort
	}
	spec.DrainBetweenTiers = in.DrainBetweenTiers
	if in.MeasureRecovery != nil {
		spec.MeasureRecovery = in.MeasureRecovery
	}
	if in.MinStateRootFreeGiB > 0 {
		spec.MinStateRootFreeGiB = in.MinStateRootFreeGiB
	}
	if in.ReadinessPollMs > 0 {
		spec.ReadinessPollMs = in.ReadinessPollMs
	}
	if in.SandboxTimeoutSeconds > 0 {
		spec.SandboxTimeoutSeconds = in.SandboxTimeoutSeconds
	}
	spec.SkipSingleNodeIsolation = in.SkipSingleNodeIsolation
	spec.OvercommitMemoryRatio = in.OvercommitMemoryRatio
	spec.TargetBudgetMiB = in.TargetBudgetMiB
	spec.PostOOMProbeCount = in.PostOOMProbeCount
	spec.TraceSamplerArg = in.TraceSamplerArg
	profile.ApplyMixedSuiteDefaults(&spec, defaultOOMMode)
	return spec
}

func (s *MixedWorkloadSuite) Run(ctx context.Context, rc RunContext) (*report.SuiteResult, []OperationSample, error) {
	startedAt := time.Now().UTC()
	hooks := resolveHooks(ctx, s.cfg)
	spec := resolveMixedWorkloadSpec(rc, s.defaultOOMMode)
	pollInterval := time.Duration(spec.ReadinessPollMs) * time.Millisecond
	if pollInterval <= 0 {
		pollInterval = defaultReadinessPollInterval
	}

	// Share a high-concurrency keep-alive HTTP transport across control-plane and execd clients.
	sdkCfg := rc.SDKConfig
	sdkCfg.EndpointCacheDisabled = true
	if sdkCfg.HTTPClient == nil {
		reqTimeout := sdkCfg.GetRequestTimeout()
		if reqTimeout < 90*time.Second {
			reqTimeout = 90 * time.Second
		}
		sdkCfg.HTTPClient = &http.Client{
			Timeout: reqTimeout,
			Transport: &http.Transport{
				MaxIdleConns:        2048,
				MaxIdleConnsPerHost: 2048,
				IdleConnTimeout:     120 * time.Second,
			},
		}
	}
	client := NewBenchClient(sdkCfg, WithClientHooks(hooks), WithClientLogger(rc.Logger))
	templateID, err := client.ResolveTemplateID(ctx, rc.Profile)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve template id: %w", err)
	}
	baseImage := "python:3.12-bookworm"
	if rc.Profile != nil && rc.Profile.Stack.Template.BaseImage != "" {
		baseImage = rc.Profile.Stack.Template.BaseImage
	}

	echoHost := strings.TrimSpace(spec.EchoServiceHost)
	if echoHost == "" {
		echoHost = strings.TrimSpace(hooks.EgressEchoHost)
	}
	var (
		echoSrv        *egressEchoServer
		egressEchoBase string
	)
	if echoHost != "" && !strings.EqualFold(echoHost, "none") && !strings.EqualFold(echoHost, "disabled") {
		srv, sErr := startEgressEchoServer(spec.EchoListenPort)
		if sErr != nil {
			if rc.Logger != nil {
				rc.Logger.Warn("mixed-workload failed to start in-process egress echo server; proceeding without outbound echo requests", "port", spec.EchoListenPort, "error", sErr)
			}
		} else {
			echoSrv = srv
			egressEchoBase = fmt.Sprintf("http://%s/echo", echoHost)
			defer echoSrv.Close()
		}
	}

	// Isolate non-target Fastlet nodes (or provision a temporary single-Fastlet high-overcommit
	// bounded-budget SandboxPool when OOM-isolation / custom memory budget is configured).
	verifyOOM := spec.VerifyOOMIsolationEnabled(s.defaultOOMMode)
	useTempPool := verifyOOM || spec.OvercommitMemoryRatio > 0 || spec.TargetBudgetMiB > 0
	var (
		targetPod        FastletPodRef
		isolatedNodes    []string
		restoreFns       []func(context.Context) error
		nodesRestored    bool
		tempPool         *SoftReclaimPoolInfo
		cleanupTempPool  func(context.Context) error
		tempPoolCleaned  bool
		tempPoolPromDiff map[string]float64
		createExtensions map[string]string
	)
	runRestoreNodes := func() {
		if nodesRestored {
			return
		}
		nodesRestored = true
		for _, fn := range restoreFns {
			restoreCtx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			if rErr := fn(restoreCtx); rErr != nil && rc.Logger != nil {
				rc.Logger.Warn("mixed-workload failed to restore isolated node", "error", rErr)
			}
			cancel()
		}
		if len(restoreFns) > 0 && hooks.WaitForPoolReplenished != nil {
			wCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			_ = hooks.WaitForPoolReplenished(wCtx)
			cancel()
		}
	}
	defer runRestoreNodes()

	if useTempPool {
		if hooks.SoftReclaimOps == nil {
			return nil, nil, fmt.Errorf("mixed-workload custom memory budget / verifyOomIsolation requires SoftReclaimOps cluster hook")
		}
		tplVCPUs := 2
		tplMemMiB := 4096
		if rc.Profile != nil {
			if rc.Profile.Stack.Template.VCPUs > 0 {
				tplVCPUs = rc.Profile.Stack.Template.VCPUs
			}
			if rc.Profile.Stack.Template.MemoryMiB > 0 {
				tplMemMiB = rc.Profile.Stack.Template.MemoryMiB
			}
		}
		maxStep := 0
		for _, st := range spec.Steps {
			if st > maxStep {
				maxStep = st
			}
		}
		ratio := spec.OvercommitMemoryRatio
		if ratio <= 0 {
			ratio = defaultMixedOOMOvercommitMemoryRatio
		}
		reqMiB := max(1, int(math.Ceil(float64(tplMemMiB)/ratio)))
		minSlots := max(64, maxStep+40)
		budgetMiB := spec.TargetBudgetMiB
		if budgetMiB <= 0 {
			defaultSlots := min(1000, max(600, minSlots))
			budgetMiB = defaultSlots * reqMiB
		}

		preparedNode, restoreNode, prepErr := hooks.SoftReclaimOps.PrepareNode(ctx)
		if prepErr != nil && ctx.Err() == nil {
			if hooks.WaitForPoolReplenished != nil {
				_ = hooks.WaitForPoolReplenished(ctx)
			} else {
				_ = sleepWithContext(ctx, 3*time.Second)
			}
			preparedNode, restoreNode, prepErr = hooks.SoftReclaimOps.PrepareNode(ctx)
		}
		if prepErr != nil {
			return nil, nil, fmt.Errorf("prepare single node for mixed-workload bounded-budget pool: %w", prepErr)
		}
		isolatedNodes = append(isolatedNodes, preparedNode)
		restoreFns = append(restoreFns, restoreNode)

		tp, cleanFn, tpErr := hooks.SoftReclaimOps.CreateTempPool(ctx, SoftReclaimPoolConfig{
			Mode:                  "oom-isolation",
			EnableSoftReclaim:     false,
			TargetBudgetMiB:       budgetMiB,
			MinSlots:              minSlots,
			TemplateVCPUs:         tplVCPUs,
			TemplateMemoryMiB:     tplMemMiB,
			OvercommitMemoryRatio: ratio,
			TargetNode:            preparedNode,
		})
		if tpErr != nil {
			return nil, nil, fmt.Errorf("create temporary bounded-budget SandboxPool on %q: %w", preparedNode, tpErr)
		}
		tempPool = tp
		cleanupTempPool = cleanFn
		defer func() {
			if !tempPoolCleaned && cleanupTempPool != nil {
				cCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				if cErr := cleanupTempPool(cCtx); cErr != nil && rc.Logger != nil {
					rc.Logger.Warn("mixed-workload failed to delete temporary SandboxPool", "pool", tempPool.PoolName, "error", cErr)
				}
				cancel()
				tempPoolCleaned = true
			}
		}()

		targetPod = FastletPodRef{
			Namespace: tempPool.Namespace,
			PodName:   tempPool.FastletPodName,
			NodeName:  tempPool.NodeName,
		}
		createExtensions = map[string]string{"poolRef": tempPool.PoolName}
		if rc.Logger != nil {
			rc.Logger.Info("mixed-workload provisioned temporary bounded-budget SandboxPool",
				"pool", tempPool.PoolName,
				"fastletPod", tempPool.FastletPodName,
				"node", tempPool.NodeName,
				"budgetMiB", tempPool.BudgetMiB,
				"sandboxMemoryMiB", tempPool.SandboxMemoryMiB,
				"overcommitMemoryRatio", ratio,
				"maxSlots", tempPool.MaxSlots,
				"verifyOomIsolation", verifyOOM,
			)
		}
	} else if hooks.EgressScaleTelemetry != nil {
		pods, listErr := hooks.EgressScaleTelemetry.ListFastletPods(ctx)
		if listErr != nil && rc.Logger != nil {
			rc.Logger.Warn("mixed-workload failed to list fastlet pods", "error", listErr)
		}
		if len(pods) > 0 {
			targetPod = pods[0]
			var (
				colocatedOnTarget []string
				otherNodeNames    []string
				seenOtherNodes    = make(map[string]bool)
			)
			for _, p := range pods[1:] {
				if p.NodeName == targetPod.NodeName {
					colocatedOnTarget = append(colocatedOnTarget, p.PodName)
					continue
				}
				if p.NodeName != "" && !seenOtherNodes[p.NodeName] {
					seenOtherNodes[p.NodeName] = true
					otherNodeNames = append(otherNodeNames, p.NodeName)
				}
			}
			if !spec.SkipSingleNodeIsolation {
				if len(colocatedOnTarget) > 0 {
					allTargetPods := append([]string{targetPod.PodName}, colocatedOnTarget...)
					return nil, nil, fmt.Errorf("mixed-workload requires a single Ready Fastlet pod on target node %q, found %d (%s); enable pool podAntiAffinity or set skipSingleNodeIsolation: true", targetPod.NodeName, len(allTargetPods), strings.Join(allTargetPods, ", "))
				}
				if len(otherNodeNames) > 0 {
					if hooks.NodeIsolator == nil {
						return nil, nil, fmt.Errorf("mixed-workload found Ready Fastlets on %d nodes (%d non-target) but NodeIsolator hook is unavailable", len(otherNodeNames)+1, len(otherNodeNames))
					}
					for _, nodeName := range otherNodeNames {
						if rc.Logger != nil {
							rc.Logger.Info("mixed-workload isolating non-target fastlet node for single-node benchmark", "isolatedNode", nodeName, "targetNode", targetPod.NodeName)
						}
						restore, isoErr := hooks.NodeIsolator.IsolateNodeFastlets(ctx, nodeName)
						if isoErr != nil {
							return nil, nil, fmt.Errorf("isolate non-target node %q: %w", nodeName, isoErr)
						}
						isolatedNodes = append(isolatedNodes, nodeName)
						restoreFns = append(restoreFns, restore)
					}
					evictDeadline := time.Now().Add(20 * time.Second)
					minEvictWait := time.Now().Add(3 * time.Second)
					for {
						postPods, postErr := hooks.EgressScaleTelemetry.ListFastletPods(ctx)
						if postErr == nil && len(postPods) == 1 && postPods[0].PodName == targetPod.PodName && !time.Now().Before(minEvictWait) {
							break
						}
						if time.Now().After(evictDeadline) {
							if postErr != nil {
								return nil, nil, fmt.Errorf("verify single-Fastlet isolation after isolating %v: %w", isolatedNodes, postErr)
							}
							var names []string
							for _, pp := range postPods {
								names = append(names, fmt.Sprintf("%s@%s", pp.PodName, pp.NodeName))
							}
							return nil, nil, fmt.Errorf("single-Fastlet isolation did not converge to %s@%s; remaining Ready Fastlet pods: [%s]", targetPod.PodName, targetPod.NodeName, strings.Join(names, ", "))
						}
						if err := sleepWithContext(ctx, 500*time.Millisecond); err != nil {
							return nil, nil, err
						}
					}
				}
			}
		}
	}

	snapshotTargetNode := func(snapCtx context.Context) *StepTelemetrySnapshot {
		if hooks.StepTelemetrySampler == nil {
			return nil
		}
		sCtx, cancel := context.WithTimeout(snapCtx, 25*time.Second)
		defer cancel()
		if scoped, ok := hooks.StepTelemetrySampler.(ScopedStepTelemetrySampler); ok && targetPod.NodeName != "" {
			nodes := []string{targetPod.NodeName}
			snap, sErr := scoped.SnapshotNodes(sCtx, nodes, nodes)
			if sErr == nil {
				return snap
			}
		}
		snap, _ := hooks.StepTelemetrySampler.Snapshot(sCtx)
		return snap
	}

	snapshotPod := func(snapCtx context.Context) *EgressPodTelemetrySnapshot {
		if hooks.EgressScaleTelemetry == nil || targetPod.PodName == "" {
			return nil
		}
		sCtx, cancel := context.WithTimeout(snapCtx, 20*time.Second)
		defer cancel()
		snap, sErr := hooks.EgressScaleTelemetry.SnapshotPod(sCtx, targetPod.Namespace, targetPod.PodName)
		if sErr != nil && rc.Logger != nil {
			rc.Logger.Warn("mixed-workload pod telemetry snapshot warning", "pod", targetPod.PodName, "error", sErr)
		}
		return snap
	}

	inspectBlastRadius := func(snapCtx context.Context) *OOMBlastRadiusSnapshot {
		if hooks.OOMBlastRadiusInspector == nil || targetPod.PodName == "" {
			return nil
		}
		bCtx, cancel := context.WithTimeout(snapCtx, 12*time.Second)
		defer cancel()
		snap, bErr := hooks.OOMBlastRadiusInspector(bCtx, targetPod.Namespace, targetPod.PodName, targetPod.NodeName)
		if bErr != nil && rc.Logger != nil {
			rc.Logger.Warn("mixed-workload blast-radius inspection warning", "pod", targetPod.PodName, "error", bErr)
		}
		return snap
	}

	scrapeFastlet := func(snapCtx context.Context, effectiveMem bool) *SoftReclaimMetrics {
		if hooks.SoftReclaimOps == nil || targetPod.PodName == "" {
			return nil
		}
		sCtx, cancel := context.WithTimeout(snapCtx, 8*time.Second)
		defer cancel()
		m, _ := hooks.SoftReclaimOps.ScrapeFastlet(sCtx, targetPod.Namespace, targetPod.PodName, effectiveMem)
		return m
	}

	initialBlastSnap := inspectBlastRadius(ctx)
	var finalBlastSnap *OOMBlastRadiusSnapshot

	baselineNodeSnap := snapshotTargetNode(ctx)
	var baselineMemAvailMiB float64
	if baselineNodeSnap != nil && baselineNodeSnap.MemAvailableMiB > 0 {
		baselineMemAvailMiB = baselineNodeSnap.MemAvailableMiB
	} else if hooks.NodeLiveSampler != nil {
		if ls, ok := hooks.NodeLiveSampler(targetPod.NodeName); ok && ls.MemAvailableMiB > 0 {
			baselineMemAvailMiB = ls.MemAvailableMiB
		}
	}

	rec := newScaleRecorder()
	var (
		fleetMu                sync.Mutex
		activeFleet            []mixedResidentSandbox
		idleFleet              []mixedResidentSandbox
		inFlightBurstIDs       = make(map[string]struct{})
		peakActiveSandboxes    int
		totalEchoRequests      int64
		stateRootBreached      bool
		anyOOMDetected         bool
		anyTierDaemonOOM       bool
		anyTierRuntimeReplaced bool
		earlyStopped           bool
		stopReason             string
	)

	reportLiveCount := func(extraBurst int) {
		fleetMu.Lock()
		live := len(activeFleet) + len(idleFleet) + extraBurst
		if live > peakActiveSandboxes {
			peakActiveSandboxes = live
		}
		fleetMu.Unlock()
		if hooks.ActiveSandboxReporter != nil {
			hooks.ActiveSandboxReporter(live)
		}
	}

	// Guaranteed cleanup of all resident and in-flight burst sandboxes before node restoration.
	defer func() {
		fleetMu.Lock()
		ids := make([]string, 0, len(activeFleet)+len(idleFleet)+len(inFlightBurstIDs))
		for _, sbx := range activeFleet {
			ids = append(ids, sbx.id)
		}
		for _, sbx := range idleFleet {
			ids = append(ids, sbx.id)
		}
		for id := range inFlightBurstIDs {
			ids = append(ids, id)
		}
		activeFleet = nil
		idleFleet = nil
		clear(inFlightBurstIDs)
		fleetMu.Unlock()
		if len(ids) > 0 {
			deleteSandboxesBestEffort(client, ids, spec.BatchCreateConcurrency)
			waitCtx, cancel := context.WithTimeout(context.Background(), defaultMixedDrainTimeout)
			_, _ = waitSandboxesDeleted(waitCtx, client, ids, 500*time.Millisecond)
			cancel()
		}
		if hooks.ActiveSandboxReporter != nil {
			hooks.ActiveSandboxReporter(0)
		}
	}()

	totalWorkerTTL := len(spec.Steps)*max(60, spec.DurationSecondsPerTier) + 1200
	tierResults := make([]MixedWorkloadTierResult, 0, len(spec.Steps))

	for tierIdx, targetTotal := range spec.Steps {
		if ctx.Err() != nil || earlyStopped {
			break
		}
		tierStartedAt := time.Now()
		// Capture tier-start blast-radius baseline before Step 1/2 resident ramp-up so any OOM
		// during resident creation or steady stabilization is never hidden from tier deltas.
		tierStartBlast := inspectBlastRadius(ctx)
		targetActive := int(math.Round(float64(targetTotal) * spec.ActiveRatio))
		targetBurst := int(math.Round(float64(targetTotal) * spec.BurstRatio))
		if targetActive+targetBurst > targetTotal {
			targetBurst = max(0, targetTotal-targetActive)
		}
		targetIdle := max(0, targetTotal-targetActive-targetBurst)

		if rc.Logger != nil {
			rc.Logger.Info("mixed-workload starting tier",
				"tier", tierIdx+1,
				"targetTotal", targetTotal,
				"targetActive", targetActive,
				"targetBurst", targetBurst,
				"targetIdle", targetIdle,
				"durationSeconds", spec.DurationSecondsPerTier,
				"targetNode", targetPod.NodeName,
			)
		}

		// 1. Prune excess resident sandboxes if a tier shrinks, and replace any unhealthy active workers.
		prunedActive, unresolvedPrunedAct := pruneAndVerifyResidentFleet(ctx, client, activeFleet, targetActive, true, spec.BatchCreateConcurrency)
		prunedIdle, unresolvedPrunedIdle := pruneAndVerifyResidentFleet(ctx, client, idleFleet, targetIdle, false, spec.BatchCreateConcurrency)
		fleetMu.Lock()
		activeFleet = prunedActive
		idleFleet = prunedIdle
		for _, id := range unresolvedPrunedAct {
			inFlightBurstIDs[id] = struct{}{}
		}
		for _, id := range unresolvedPrunedIdle {
			inFlightBurstIDs[id] = struct{}{}
		}
		curActiveLen := len(activeFleet)
		curIdleLen := len(idleFleet)
		fleetMu.Unlock()
		reportLiveCount(0)

		if unresolvedPruned := len(unresolvedPrunedAct) + len(unresolvedPrunedIdle); unresolvedPruned > 0 && ctx.Err() == nil {
			rec.recordOp(OperationSample{
				Operation: fmt.Sprintf("mixed_resident_prune_%d", targetTotal),
				Status:    "error",
				ErrorCode: "resident_prune_timeout",
			})
			reason := fmt.Sprintf("tier %d resident pruning did not converge (%d sandbox(es) remained live)", targetTotal, unresolvedPruned)
			tierRes := MixedWorkloadTierResult{
				TargetTotal:       targetTotal,
				TargetActive:      targetActive,
				TargetBurst:       targetBurst,
				TargetIdle:        targetIdle,
				ReadyActive:       curActiveLen,
				ReadyIdle:         curIdleLen,
				PeakLiveSandboxes: curActiveLen + curIdleLen,
				DurationSeconds:   time.Since(tierStartedAt).Seconds(),
				StoppedEarly:      true,
				StopReason:        reason,
			}
			earlyStopped = true
			stopReason = reason
			tierResults = append(tierResults, tierRes)
			break
		}

		// 2. Top up 50% Active and 20% Idle resident base cohorts.
		needActive := max(0, targetActive-curActiveLen)
		needIdle := max(0, targetIdle-curIdleLen)
		echoWaveTag := fmt.Sprintf("tier-%d", targetTotal)
		activeEchoURL := ""
		burstEchoURL := ""
		if egressEchoBase != "" {
			activeEchoURL = fmt.Sprintf("%s?wave=%s-active&sbx=active", egressEchoBase, echoWaveTag)
			burstEchoURL = fmt.Sprintf("%s?wave=%s-burst&sbx=burst", egressEchoBase, echoWaveTag)
		}

		var (
			rampFailed          int
			unresolvedRampCount int
		)
		rampRequested := needActive + needIdle
		if needActive > 0 {
			createdActive, failedActive, unresolvedAct := createMixedResidentBatch(
				ctx, client, rec, templateID, baseImage, "active", needActive,
				spec, pollInterval, totalWorkerTTL, activeEchoURL, createExtensions,
			)
			fleetMu.Lock()
			activeFleet = append(activeFleet, createdActive...)
			for _, id := range unresolvedAct {
				inFlightBurstIDs[id] = struct{}{}
			}
			fleetMu.Unlock()
			rampFailed += failedActive
			unresolvedRampCount += len(unresolvedAct)
			reportLiveCount(0)
		}
		if needIdle > 0 {
			createdIdle, failedIdle, unresolvedIdle := createMixedResidentBatch(
				ctx, client, rec, templateID, baseImage, "idle", needIdle,
				spec, pollInterval, 0, "", createExtensions,
			)
			fleetMu.Lock()
			idleFleet = append(idleFleet, createdIdle...)
			for _, id := range unresolvedIdle {
				inFlightBurstIDs[id] = struct{}{}
			}
			fleetMu.Unlock()
			rampFailed += failedIdle
			unresolvedRampCount += len(unresolvedIdle)
			reportLiveCount(0)
		}

		tierRes := MixedWorkloadTierResult{
			TargetTotal:       targetTotal,
			TargetActive:      targetActive,
			TargetBurst:       targetBurst,
			TargetIdle:        targetIdle,
			ReadyActive:       len(activeFleet),
			ReadyIdle:         len(idleFleet),
			PeakLiveSandboxes: len(activeFleet) + len(idleFleet),
		}

		if unresolvedRampCount > 0 && ctx.Err() == nil {
			rec.recordOp(OperationSample{
				Operation: fmt.Sprintf("mixed_resident_cleanup_%d", targetTotal),
				Status:    "error",
				ErrorCode: "resident_cleanup_timeout",
			})
			tierRes.StoppedEarly = true
			tierRes.StopReason = fmt.Sprintf("tier %d resident ramp failed-create cleanup did not converge (%d sandbox(es) remained live)", targetTotal, unresolvedRampCount)
			tierRes.DurationSeconds = time.Since(tierStartedAt).Seconds()
			earlyStopped = true
			stopReason = tierRes.StopReason
			tierResults = append(tierResults, tierRes)
			break
		}
		if rampRequested > 0 && float64(rampFailed)/float64(rampRequested) > spec.MaxFailureRate {
			tierRes.StoppedEarly = true
			tierRes.StopReason = fmt.Sprintf("resident base ramp failure rate %.2f%% exceeded maxFailureRate %.2f%% (%d/%d failed)",
				float64(rampFailed)*100.0/float64(rampRequested), spec.MaxFailureRate*100.0, rampFailed, rampRequested)
			tierRes.DurationSeconds = time.Since(tierStartedAt).Seconds()
			earlyStopped = true
			stopReason = tierRes.StopReason
			tierResults = append(tierResults, tierRes)
			break
		}

		// 3. Stabilize 70% resident base (50% active + 20% idle) and capture pre-burst steady baseline.
		_ = sleepWithContext(ctx, 6*time.Second)
		steadySnap := snapshotTargetNode(ctx)
		if steadySnap != nil {
			tierRes.SteadyHostCPUPct = steadySnap.CPUUtilPct
			tierRes.SteadyHostLoad1m = steadySnap.Load1m
			tierRes.SteadyMemAvailableMiB = steadySnap.MemAvailableMiB
			if baselineMemAvailMiB > 0 && steadySnap.MemAvailableMiB > 0 && baselineMemAvailMiB > steadySnap.MemAvailableMiB {
				tierRes.SteadyMemUsedDeltaMiB = baselineMemAvailMiB - steadySnap.MemAvailableMiB
			}
			tierRes.SteadyFCPssTotalMiB = steadySnap.FCPssTotalMiB
			tierRes.SteadyFCPssPerSbxMiB = steadySnap.FCPssAvgMiB
		}
		if hooks.NodeLiveSampler != nil {
			if ls, ok := hooks.NodeLiveSampler(targetPod.NodeName); ok {
				if ls.CPUUtilPct > 0 {
					tierRes.SteadyHostCPUPct = ls.CPUUtilPct
				}
				if ls.Load1m > tierRes.SteadyHostLoad1m {
					tierRes.SteadyHostLoad1m = ls.Load1m
				}
			}
		}

		steadySampleSize := max(spec.ProbeSampleSize, 12)
		steadyActPing, steadyActExec, _ := probeResidentCohort(ctx, client, rec, activeFleet, steadySampleSize, true, fmt.Sprintf("steady_active_%d", targetTotal), 0)
		steadyIdlePing, _, _ := probeResidentCohort(ctx, client, rec, idleFleet, steadySampleSize, false, fmt.Sprintf("steady_idle_%d", targetTotal), 0)
		if len(steadyActExec) > 0 {
			d := report.ComputeLatencyDist(steadyActExec)
			tierRes.SteadyActiveExec = &d
		}
		if len(steadyActPing) > 0 {
			d := report.ComputeLatencyDist(steadyActPing)
			tierRes.SteadyActivePing = &d
		}
		if len(steadyIdlePing) > 0 {
			d := report.ComputeLatencyDist(steadyIdlePing)
			tierRes.SteadyIdlePing = &d
		}

		// 4. Sustained 5-10 minute mixed window: 70% resident base + repeated 30% dynamic burst waves.
		podBeforeMixed := snapshotPod(ctx)
		var (
			lastObservedSandboxOOMs int64
			lastObservedPromOOMs    int64
			peakCgroupMemMiB        float64
			cgroupLimitMiB          float64
			admissionRecoveryVals   []float64
		)
		if tierStartBlast != nil {
			lastObservedSandboxOOMs = tierStartBlast.SandboxCgroupOOMKills
			peakCgroupMemMiB = tierStartBlast.SandboxCgroupMemMiB
			cgroupLimitMiB = tierStartBlast.SandboxCgroupLimitMiB
		} else if initialBlastSnap != nil {
			lastObservedSandboxOOMs = initialBlastSnap.SandboxCgroupOOMKills
			cgroupLimitMiB = initialBlastSnap.SandboxCgroupLimitMiB
		}
		if useTempPool {
			if preMixedBlast := inspectBlastRadius(ctx); preMixedBlast != nil {
				lastObservedSandboxOOMs = preMixedBlast.SandboxCgroupOOMKills
				if preMixedBlast.SandboxCgroupMemMiB > peakCgroupMemMiB {
					peakCgroupMemMiB = preMixedBlast.SandboxCgroupMemMiB
				}
				if preMixedBlast.SandboxCgroupLimitMiB > 0 {
					cgroupLimitMiB = preMixedBlast.SandboxCgroupLimitMiB
				}
			}
			if fm0 := scrapeFastlet(ctx, false); fm0 != nil {
				lastObservedPromOOMs = fm0.HostOOMEvents
				if fm0.AggregateMemoryMiB > peakCgroupMemMiB {
					peakCgroupMemMiB = fm0.AggregateMemoryMiB
				}
				if fm0.AggregateLimitMiB > 0 {
					cgroupLimitMiB = fm0.AggregateLimitMiB
				}
			}
		}
		if tempPool != nil && cgroupLimitMiB <= 0 {
			cgroupLimitMiB = float64(tempPool.BudgetMiB)
		}
		echoHitsBefore := countEchoHits(echoSrv)

		tierDuration := time.Duration(spec.DurationSecondsPerTier) * time.Second
		tierCtx, tierCancel := context.WithTimeout(ctx, tierDuration)

		// Background 2-second single-node host telemetry observer (zero extra kubectl exec).
		var (
			obsMu           sync.Mutex
			cpuSum          float64
			cpuSamples      int
			cpuPeak         float64
			load1mPeak      float64
			cpuPSI10Peak    float64
			cpuPSI60Peak    float64
			memPSI10Peak    float64
			memPSI60Peak    float64
			memAvailMin     float64
			slabPeak        float64
			sunreclaimPeak  float64
			minStateRootGiB float64
			maxHostOOM      int64
			maxCgroupOOM    int64
			peakFCPssTotal  float64
			peakFCPssPerSbx float64
			peakFCRssPerSbx float64
			ublkdRSSPeak    float64
			proxyRSSPeak    float64
		)
		recordStepSnap := func(sn *StepTelemetrySnapshot) {
			if sn == nil {
				return
			}
			obsMu.Lock()
			defer obsMu.Unlock()
			if sn.CPUUtilPct > cpuPeak {
				cpuPeak = sn.CPUUtilPct
			}
			if sn.Load1m > load1mPeak {
				load1mPeak = sn.Load1m
			}
			if sn.CPUPressureSomeAvg60 > cpuPSI60Peak {
				cpuPSI60Peak = sn.CPUPressureSomeAvg60
			}
			if sn.MemPressureFullAvg60 > memPSI60Peak {
				memPSI60Peak = sn.MemPressureFullAvg60
			}
			if sn.MemAvailableMiB > 0 && (memAvailMin <= 0 || sn.MemAvailableMiB < memAvailMin) {
				memAvailMin = sn.MemAvailableMiB
			}
			if sn.SlabMiB > slabPeak {
				slabPeak = sn.SlabMiB
			}
			if sn.SUnreclaimMiB > sunreclaimPeak {
				sunreclaimPeak = sn.SUnreclaimMiB
			}
			if sn.FCPssTotalMiB > peakFCPssTotal {
				peakFCPssTotal = sn.FCPssTotalMiB
			}
			if sn.FCPssAvgMiB > peakFCPssPerSbx {
				peakFCPssPerSbx = sn.FCPssAvgMiB
			}
			if sn.FCRssAvgMiB > peakFCRssPerSbx {
				peakFCRssPerSbx = sn.FCRssAvgMiB
			}
			if sn.UblkdRSSMiB > ublkdRSSPeak {
				ublkdRSSPeak = sn.UblkdRSSMiB
			}
			if sn.ProxyRSSMiB > proxyRSSPeak {
				proxyRSSPeak = sn.ProxyRSSMiB
			}
		}
		recordStepSnap(steadySnap)

		var bgWG sync.WaitGroup
		if hooks.NodeLiveSampler != nil {
			bgWG.Add(1)
			go func() {
				defer bgWG.Done()
				sampleOnce := func() {
					ls, ok := hooks.NodeLiveSampler(targetPod.NodeName)
					if !ok {
						return
					}
					obsMu.Lock()
					defer obsMu.Unlock()
					if ls.CPUUtilPct > 0 {
						cpuSum += ls.CPUUtilPct
						cpuSamples++
						if ls.CPUUtilPct > cpuPeak {
							cpuPeak = ls.CPUUtilPct
						}
					}
					if ls.Load1m > load1mPeak {
						load1mPeak = ls.Load1m
					}
					if ls.CPUPressureSomeAvg10 > cpuPSI10Peak {
						cpuPSI10Peak = ls.CPUPressureSomeAvg10
					}
					if ls.CPUPressureSomeAvg60 > cpuPSI60Peak {
						cpuPSI60Peak = ls.CPUPressureSomeAvg60
					}
					if ls.MemPressureFullAvg10 > memPSI10Peak {
						memPSI10Peak = ls.MemPressureFullAvg10
					}
					if ls.MemPressureFullAvg60 > memPSI60Peak {
						memPSI60Peak = ls.MemPressureFullAvg60
					}
					if ls.MemAvailableMiB > 0 && (memAvailMin <= 0 || ls.MemAvailableMiB < memAvailMin) {
						memAvailMin = ls.MemAvailableMiB
					}
					if ls.SlabMiB > slabPeak {
						slabPeak = ls.SlabMiB
					}
					if ls.SUnreclaimMiB > sunreclaimPeak {
						sunreclaimPeak = ls.SUnreclaimMiB
					}
					if ls.StateRootFreeGiB > 0 && (minStateRootGiB <= 0 || ls.StateRootFreeGiB < minStateRootGiB) {
						minStateRootGiB = ls.StateRootFreeGiB
					}
					if ls.HostOOMKills > maxHostOOM {
						maxHostOOM = ls.HostOOMKills
					}
					if ls.PodCgroupOOMKills > maxCgroupOOM {
						maxCgroupOOM = ls.PodCgroupOOMKills
					}
				}
				sampleOnce()
				tk := time.NewTicker(2 * time.Second)
				defer tk.Stop()
				for {
					select {
					case <-tierCtx.Done():
						return
					case <-tk.C:
						sampleOnce()
					}
				}
			}()
		}

		// Background continuous resident active (ping + exec) and idle (ping only) tail-latency prober.
		var (
			probeMu            sync.Mutex
			mixedActPingVals   []float64
			mixedActExecVals   []float64
			mixedIdlePingVals  []float64
			residentProbeTotal int
			residentProbeFail  int
		)
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			probeEvery := time.Duration(max(1, spec.ProbeIntervalSeconds)) * time.Second
			tk := time.NewTicker(probeEvery)
			defer tk.Stop()
			round := 0
			for {
				select {
				case <-tierCtx.Done():
					return
				case <-tk.C:
					if tierCtx.Err() != nil {
						return
					}
					fleetMu.Lock()
					actSnap := append([]mixedResidentSandbox(nil), activeFleet...)
					idleSnap := append([]mixedResidentSandbox(nil), idleFleet...)
					fleetMu.Unlock()
					actPings, actExecs, actFail := probeResidentCohort(
						tierCtx, client, rec, actSnap, spec.ProbeSampleSize, true,
						fmt.Sprintf("mixed_active_%d", targetTotal), round*spec.ProbeSampleSize,
					)
					idlePings, _, idleFail := probeResidentCohort(
						tierCtx, client, rec, idleSnap, spec.ProbeSampleSize, false,
						fmt.Sprintf("mixed_idle_%d", targetTotal), round*spec.ProbeSampleSize,
					)
					if tierCtx.Err() != nil {
						return
					}
					probeMu.Lock()
					mixedActPingVals = append(mixedActPingVals, actPings...)
					mixedActExecVals = append(mixedActExecVals, actExecs...)
					mixedIdlePingVals = append(mixedIdlePingVals, idlePings...)
					residentProbeTotal += len(actPings) + len(actExecs) + len(idlePings) + actFail + idleFail
					residentProbeFail += actFail + idleFail
					probeMu.Unlock()
					round++
				}
			}
		}()

		// Dynamic 30% burst waves: concurrent create -> synchronized heavy burst task -> destroy & teardown wait.
		var (
			tierBurstAckVals     []float64
			tierBurstPingVals    []float64
			tierBurstResolveVals []float64
			tierBurstExecVals    []float64
			tierTeardownVals     []float64
			tierWaveRPSSum       float64
			tierWaveRPSPeak      float64
			minWaveWindow        = time.Duration(spec.BurstStressSeconds+spec.BurstCooldownSeconds+4) * time.Second
		)

		for targetBurst > 0 && ctx.Err() == nil {
			if tierRes.WavesCompleted > 0 {
				if deadline, ok := tierCtx.Deadline(); ok && time.Until(deadline) < minWaveWindow {
					break
				}
				if tierCtx.Err() != nil {
					break
				}
			}

			waveIndex := tierRes.WavesCompleted + 1
			waveCreateStart := time.Now()
			var (
				waveMu        sync.Mutex
				waveCreated   []mixedResidentSandbox
				waveFailedIDs []string
				waveSucc      int
				waveFail      int
				wave429       int
				createWG      sync.WaitGroup
			)
			createSem := make(chan struct{}, max(1, spec.BurstCreateConcurrency))
			launchCreate := func(staggerDelay time.Duration) {
				createWG.Add(1)
				go func() {
					defer createWG.Done()
					if staggerDelay > 0 {
						if sleepWithContext(ctx, staggerDelay) != nil {
							return
						}
					}
					createSem <- struct{}{}
					defer func() { <-createSem }()

					// Use parent ctx with bounded call timeout so tier expiry mid-POST never orphans an ID.
					callCtx, callCancel := context.WithTimeout(ctx, defaultMixedCreateCallTimeout)
					cr, cErr := client.CreateSandbox(callCtx, CreateOptions{
						TemplateID:            templateID,
						Image:                 baseImage,
						TimeoutSeconds:        spec.SandboxTimeoutSeconds,
						Extensions:            createExtensions,
						ReadinessPollInterval: pollInterval,
						ReadyTimeout:          60 * time.Second,
						SkipFirstExec:         true,
					})
					callCancel()

					if cr != nil && cr.SandboxID != "" {
						fleetMu.Lock()
						inFlightBurstIDs[cr.SandboxID] = struct{}{}
						fleetMu.Unlock()
					}
					if cErr != nil {
						if cr != nil && cr.SandboxID != "" {
							// Keep failed-create IDs tracked in inFlightBurstIDs until wave teardown confirms deletion.
							waveMu.Lock()
							waveFailedIDs = append(waveFailedIDs, cr.SandboxID)
							waveMu.Unlock()
							client.BestEffortDelete(cr.SandboxID)
						}
						code := scaleErrorCode(cErr)
						is429 := scaleIsHTTPStatus(cErr, http.StatusTooManyRequests)
						if cr != nil {
							if cr.ErrorCode != "" {
								code = cr.ErrorCode
							}
							if cr.Is429 {
								is429 = true
							}
						}
						waveMu.Lock()
						waveFail++
						if is429 {
							wave429++
						}
						waveMu.Unlock()
						rec.recordOp(OperationSample{
							Operation: fmt.Sprintf("mixed_burst_create_%d", targetTotal),
							SandboxID: sandboxIDOrEmpty(cr),
							Status:    "error",
							ErrorCode: code,
						})
						return
					}

					resolveDelta := 0.0
					if cr.EndpointResolveMs >= cr.APIAckMs {
						resolveDelta = cr.EndpointResolveMs - cr.APIAckMs
					}
					rec.addLatency("t_api_ack", cr.APIAckMs)
					rec.addLatency("t_first_ping", cr.FirstPingMs)
					rec.addLatency("burst_create_api_ack", cr.APIAckMs)
					rec.addLatency("burst_create_first_ping", cr.FirstPingMs)
					rec.addLatency("burst_endpoint_resolve_delta", resolveDelta)
					rec.recordOp(OperationSample{
						Operation: fmt.Sprintf("mixed_burst_create_%d", targetTotal),
						SandboxID: cr.SandboxID,
						LatencyMs: cr.FirstPingMs,
						Status:    "ok",
						AckState:  cr.AckState,
					})
					waveMu.Lock()
					waveSucc++
					tierBurstAckVals = append(tierBurstAckVals, cr.APIAckMs)
					tierBurstPingVals = append(tierBurstPingVals, cr.FirstPingMs)
					tierBurstResolveVals = append(tierBurstResolveVals, resolveDelta)
					waveCreated = append(waveCreated, mixedResidentSandbox{
						id:    cr.SandboxID,
						role:  "burst",
						execd: cr.Execd,
					})
					waveMu.Unlock()
				}()
			}

			for i := 0; i < targetBurst; i++ {
				launchCreate(0)
			}
			createWG.Wait()
			waveCreateSec := time.Since(waveCreateStart).Seconds()

			tierRes.BurstCreateAttempted += targetBurst
			tierRes.BurstCreateSucceeded += waveSucc
			tierRes.BurstCreateFailed += waveFail
			tierRes.BurstAdmission429 += wave429
			if waveCreateSec > 0 && waveSucc > 0 {
				rps := float64(waveSucc) / waveCreateSec
				tierWaveRPSSum += rps
				if rps > tierWaveRPSPeak {
					tierWaveRPSPeak = rps
				}
			}
			reportLiveCount(len(waveCreated))
			if live := len(activeFleet) + len(idleFleet) + len(waveCreated); live > tierRes.PeakLiveSandboxes {
				tierRes.PeakLiveSandboxes = live
			}

			var (
				waveGuardProbed      atomic.Bool
				waveAdmissionBlocked atomic.Bool
			)
			runOOMGuardProbes := func(waitForBlocked time.Duration) {
				if !verifyOOM || ctx.Err() != nil {
					return
				}
				obsMu.Lock()
				alreadyAttempted := tierRes.OOMGuardProbeAttempted
				obsMu.Unlock()
				if alreadyAttempted >= 4 {
					return
				}
				blockedDeadline := time.Now().Add(waitForBlocked)
				blockedNow := false
				for {
					if fm := scrapeFastlet(ctx, false); fm != nil {
						obsMu.Lock()
						if fm.AggregateMemoryMiB > peakCgroupMemMiB {
							peakCgroupMemMiB = fm.AggregateMemoryMiB
						}
						if fm.AggregateLimitMiB > 0 {
							cgroupLimitMiB = fm.AggregateLimitMiB
						}
						if fm.AdmissionBlocked {
							tierRes.AdmissionBlockedObserved = true
							waveAdmissionBlocked.Store(true)
							blockedNow = true
						}
						obsMu.Unlock()
						if blockedNow {
							break
						}
					}
					if !time.Now().Before(blockedDeadline) || sleepWithContext(ctx, 400*time.Millisecond) != nil {
						break
					}
				}
				if !blockedNow || !waveGuardProbed.CompareAndSwap(false, true) {
					return
				}
				for p := 0; p < 2 && ctx.Err() == nil; p++ {
					obsMu.Lock()
					if tierRes.OOMGuardProbeAttempted >= 4 {
						obsMu.Unlock()
						break
					}
					tierRes.OOMGuardProbeAttempted++
					obsMu.Unlock()
					pCtx, pCancel := context.WithTimeout(ctx, 20*time.Second)
					pCr, pErr := client.CreateSandbox(pCtx, CreateOptions{
						TemplateID:            templateID,
						Image:                 baseImage,
						TimeoutSeconds:        spec.SandboxTimeoutSeconds,
						Extensions:            createExtensions,
						ReadinessPollInterval: pollInterval,
						ReadyTimeout:          15 * time.Second,
						SkipFirstExec:         true,
					})
					pCancel()
					if pCr != nil && pCr.SandboxID != "" {
						fleetMu.Lock()
						inFlightBurstIDs[pCr.SandboxID] = struct{}{}
						fleetMu.Unlock()
						client.BestEffortDelete(pCr.SandboxID)
						wCtx, wCancel := context.WithTimeout(context.Background(), 15*time.Second)
						rem, _ := waitSandboxesDeleted(wCtx, client, []string{pCr.SandboxID}, 300*time.Millisecond)
						wCancel()
						if len(rem) == 0 {
							fleetMu.Lock()
							delete(inFlightBurstIDs, pCr.SandboxID)
							fleetMu.Unlock()
						}
					}
					if pErr != nil && (scaleIsHTTPStatus(pErr, http.StatusTooManyRequests) || (pCr != nil && pCr.Is429)) {
						obsMu.Lock()
						tierRes.OOMGuardProbeRejected429++
						obsMu.Unlock()
					}
				}
			}

			// Synchronized heavy burst spike (1.25 vCPU + 1 GiB non-zero anon RAM + 64 MiB disk fsync/read) across all wave sandboxes.
			if len(waveCreated) > 0 && ctx.Err() == nil {
				burstCmd := buildBurstSpikeCommand(
					spec.BurstMemoryMiB,
					spec.BurstCPUCores,
					spec.BurstDiskMiB,
					spec.BurstStressSeconds,
					burstEchoURL,
				)
				// Sample exact smaps_rollup PSS/RSS mid-spike on Wave 1 and every 4th wave while all 100% VMs are live.
				var snapWG sync.WaitGroup
				if waveIndex == 1 || waveIndex%4 == 0 {
					snapWG.Add(1)
					go func() {
						defer snapWG.Done()
						waitMid := time.Duration(max(1, spec.BurstStressSeconds))*time.Second/2 + 300*time.Millisecond
						if sleepWithContext(ctx, waitMid) == nil {
							recordStepSnap(snapshotTargetNode(ctx))
							if fm := scrapeFastlet(ctx, false); fm != nil {
								obsMu.Lock()
								if fm.AggregateMemoryMiB > peakCgroupMemMiB {
									peakCgroupMemMiB = fm.AggregateMemoryMiB
								}
								if fm.AggregateLimitMiB > 0 {
									cgroupLimitMiB = fm.AggregateLimitMiB
								}
								if fm.AdmissionBlocked {
									tierRes.AdmissionBlockedObserved = true
									waveAdmissionBlocked.Store(true)
								}
								obsMu.Unlock()
							}
						}
					}()
				}

				execStartedAt := time.Now()
				execTimeout := time.Duration(spec.BurstStressSeconds+45) * time.Second
				// Wait at least BurstStressSeconds + grace before canceling waveExecCtx after an OOM so
				// healthy burst VMs finish normally instead of being aborted as context_canceled victims.
				oomCancelEarliest := execStartedAt.Add(time.Duration(spec.BurstStressSeconds+8) * time.Second)
				waveExecCtx, waveExecCancel := context.WithTimeout(ctx, execTimeout)
				execDone := make(chan struct{})
				var (
					watcherWG       sync.WaitGroup
					watcherPromOOMs atomic.Int64
				)
				watcherPromOOMs.Store(lastObservedPromOOMs)
				if useTempPool {
					// Poll Fastlet HTTP /metrics every 1s (zero pods/exec overhead) to observe
					// AdmissionBlocked and HostOOMEvents deltas; only invoke inspectBlastRadius on
					// confirmed OOM deltas (or as a throttled fallback if HTTP metrics are unavailable).
					watcherWG.Add(1)
					go func(prevPromOOMs, prevCgroupOOMs int64) {
						defer watcherWG.Done()
						tk := time.NewTicker(1 * time.Second)
						defer tk.Stop()
						scrapeMisses := 0
						handleOOMDetected := func() {
							if !waveGuardProbed.Load() {
								runOOMGuardProbes(3500 * time.Millisecond)
							}
							cancelWait := time.Until(oomCancelEarliest)
							if cancelWait < 1*time.Second {
								cancelWait = 1 * time.Second
							}
							select {
							case <-execDone:
							case <-time.After(cancelWait):
							}
							waveExecCancel()
						}
						for {
							select {
							case <-execDone:
								return
							case <-waveExecCtx.Done():
								return
							case <-tk.C:
								if fm := scrapeFastlet(ctx, false); fm != nil {
									scrapeMisses = 0
									obsMu.Lock()
									if fm.AggregateMemoryMiB > peakCgroupMemMiB {
										peakCgroupMemMiB = fm.AggregateMemoryMiB
									}
									if fm.AggregateLimitMiB > 0 {
										cgroupLimitMiB = fm.AggregateLimitMiB
									}
									if fm.AdmissionBlocked {
										tierRes.AdmissionBlockedObserved = true
										waveAdmissionBlocked.Store(true)
									}
									obsMu.Unlock()
									if fm.HostOOMEvents > watcherPromOOMs.Load() {
										watcherPromOOMs.Store(fm.HostOOMEvents)
									}
									if verifyOOM && fm.AdmissionBlocked && !waveGuardProbed.Load() {
										runOOMGuardProbes(1500 * time.Millisecond)
									}
									if fm.HostOOMEvents > prevPromOOMs {
										if wb := inspectBlastRadius(ctx); wb != nil {
											obsMu.Lock()
											if wb.SandboxCgroupMemMiB > peakCgroupMemMiB {
												peakCgroupMemMiB = wb.SandboxCgroupMemMiB
											}
											if wb.SandboxCgroupLimitMiB > 0 {
												cgroupLimitMiB = wb.SandboxCgroupLimitMiB
											}
											obsMu.Unlock()
										}
										handleOOMDetected()
										return
									}
									continue
								}
								scrapeMisses++
								if scrapeMisses%3 != 1 {
									continue
								}
								if wb := inspectBlastRadius(ctx); wb != nil {
									obsMu.Lock()
									if wb.SandboxCgroupMemMiB > peakCgroupMemMiB {
										peakCgroupMemMiB = wb.SandboxCgroupMemMiB
									}
									if wb.SandboxCgroupLimitMiB > 0 {
										cgroupLimitMiB = wb.SandboxCgroupLimitMiB
									}
									obsMu.Unlock()
									if wb.SandboxCgroupOOMKills > prevCgroupOOMs {
										handleOOMDetected()
										return
									}
								}
							}
						}
					}(lastObservedPromOOMs, lastObservedSandboxOOMs)
				}

				execSem := make(chan struct{}, max(64, spec.BurstCreateConcurrency*4))
				var (
					execWG        sync.WaitGroup
					execAttempted atomic.Int64
					execSucc      atomic.Int64
					execFail      atomic.Int64
					execMu        sync.Mutex
				)
				launchBurstExec := func(target mixedResidentSandbox) {
					execAttempted.Add(1)
					execWG.Add(1)
					go func(t mixedResidentSandbox) {
						defer execWG.Done()
						execSem <- struct{}{}
						defer func() { <-execSem }()

						var (
							eRes *ExecResult
							eErr error
						)
						if useTempPool {
							eRes, eErr = client.ExecCommand(waveExecCtx, t.execd, burstCmd)
						} else {
							eCtx, eCancel := context.WithTimeout(waveExecCtx, execTimeout)
							eRes, eErr = client.ExecCommandWithRetry(eCtx, t.execd, burstCmd, 2, 200*time.Millisecond)
							eCancel()
						}
						if eErr != nil || eRes == nil || (eRes.HasExit && eRes.ExitCode != 0) || !strings.Contains(eRes.Stdout, "burst-ok") {
							errCode := scaleErrorCode(eErr)
							stderrHead := scaleErrorStderrHead(eErr, 200)
							if eErr == nil {
								if eRes != nil && eRes.HasExit && eRes.ExitCode != 0 {
									errCode = fmt.Sprintf("exit_%d", eRes.ExitCode)
								} else {
									errCode = "burst_marker_missing"
								}
								if eRes != nil {
									stderrHead = strings.TrimSpace(eRes.Stderr)
									if stderrHead == "" {
										stderrHead = strings.TrimSpace(eRes.Stdout)
									}
									if len(stderrHead) > 200 {
										stderrHead = stderrHead[:200]
									}
								}
							}
							execFail.Add(1)
							rec.recordOp(OperationSample{
								Operation:  fmt.Sprintf("mixed_burst_exec_%d", targetTotal),
								SandboxID:  t.id,
								Status:     "error",
								ErrorCode:  errCode,
								StderrHead: stderrHead,
							})
							return
						}
						execSucc.Add(1)
						rec.addLatency("t_first_exec", eRes.DurationMs)
						rec.addLatency("burst_exec", eRes.DurationMs)
						rec.recordOp(OperationSample{
							Operation: fmt.Sprintf("mixed_burst_exec_%d", targetTotal),
							SandboxID: t.id,
							LatencyMs: eRes.DurationMs,
							Status:    "ok",
						})
						execMu.Lock()
						tierBurstExecVals = append(tierBurstExecVals, eRes.DurationMs)
						execMu.Unlock()
					}(target)
				}
				for _, bSbx := range waveCreated {
					launchBurstExec(bSbx)
				}
				execWG.Wait()
				close(execDone)
				waveExecCancel()
				watcherWG.Wait()
				snapWG.Wait()

				if observed := watcherPromOOMs.Load(); observed > lastObservedPromOOMs {
					lastObservedPromOOMs = observed
				}
				tierRes.BurstExecAttempted += int(execAttempted.Load())
				tierRes.BurstExecSucceeded += int(execSucc.Load())
				tierRes.BurstExecFailed += int(execFail.Load())
			}

			// Inspect Sandbox cgroup OOM kills and ResourceAware admission circuit-breaker before tearing down the wave.
			var waveNewOOMs int64
			if useTempPool && ctx.Err() == nil {
				if fm := scrapeFastlet(ctx, false); fm != nil {
					obsMu.Lock()
					if fm.AggregateMemoryMiB > peakCgroupMemMiB {
						peakCgroupMemMiB = fm.AggregateMemoryMiB
					}
					if fm.AggregateLimitMiB > 0 {
						cgroupLimitMiB = fm.AggregateLimitMiB
					}
					if fm.AdmissionBlocked {
						tierRes.AdmissionBlockedObserved = true
						waveAdmissionBlocked.Store(true)
					}
					obsMu.Unlock()
					if fm.HostOOMEvents > lastObservedPromOOMs {
						lastObservedPromOOMs = fm.HostOOMEvents
					}
				}
				if wb := inspectBlastRadius(ctx); wb != nil {
					obsMu.Lock()
					if wb.SandboxCgroupMemMiB > peakCgroupMemMiB {
						peakCgroupMemMiB = wb.SandboxCgroupMemMiB
					}
					if wb.SandboxCgroupLimitMiB > 0 {
						cgroupLimitMiB = wb.SandboxCgroupLimitMiB
					}
					obsMu.Unlock()
					if wb.SandboxCgroupOOMKills > lastObservedSandboxOOMs {
						waveNewOOMs = wb.SandboxCgroupOOMKills - lastObservedSandboxOOMs
						lastObservedSandboxOOMs = wb.SandboxCgroupOOMKills
					}
				}
				if waveNewOOMs > 0 {
					tierRes.OOMWavesObserved++
					if !waveGuardProbed.Load() {
						// Fallback probe if burst exec returned before the 1s watcher tick ran.
						runOOMGuardProbes(2500 * time.Millisecond)
					}
				}
			}

			// Concurrently destroy the 30% burst wave (plus any failed-create IDs) and confirm teardown convergence.
			waveTeardownFailed := false
			var waveRecoveryStart time.Time
			if len(waveCreated) > 0 || len(waveFailedIDs) > 0 {
				waveIDs := make([]string, 0, len(waveCreated)+len(waveFailedIDs))
				for _, bSbx := range waveCreated {
					waveIDs = append(waveIDs, bSbx.id)
				}
				waveIDs = append(waveIDs, waveFailedIDs...)
				teardownStart := time.Now()
				waveRecoveryStart = teardownStart
				deleteSandboxesBestEffort(client, waveIDs, max(16, spec.BurstCreateConcurrency))
				stallTimeout, maxTimeout := waveTeardownTimeouts(len(waveIDs))
				remaining, tdErr := waitSandboxesDeletedWithProgress(ctx, client, waveIDs, 250*time.Millisecond, stallTimeout, maxTimeout)
				if len(remaining) > 0 && ctx.Err() == nil {
					// Retry DELETE once on any still-live burst sandboxes before declaring teardown failure.
					deleteSandboxesBestEffort(client, remaining, max(16, spec.BurstCreateConcurrency))
					retryCtx, retryCancel := context.WithTimeout(ctx, 20*time.Second)
					remaining, tdErr = waitSandboxesDeleted(retryCtx, client, remaining, 500*time.Millisecond)
					retryCancel()
				}
				teardownMs := msSince(teardownStart)
				remainingSet := make(map[string]struct{}, len(remaining))
				for _, id := range remaining {
					remainingSet[id] = struct{}{}
				}
				fleetMu.Lock()
				for _, id := range waveIDs {
					if _, stillLive := remainingSet[id]; !stillLive {
						delete(inFlightBurstIDs, id)
					}
				}
				fleetMu.Unlock()
				if tdErr == nil && len(remaining) == 0 {
					if len(waveCreated) > 0 {
						rec.addLatency("burst_wave_teardown", teardownMs)
						tierTeardownVals = append(tierTeardownVals, teardownMs)
					}
				} else if ctx.Err() == nil {
					waveTeardownFailed = true
					rec.recordOp(OperationSample{
						Operation: fmt.Sprintf("mixed_burst_teardown_%d", targetTotal),
						Status:    "error",
						ErrorCode: "burst_teardown_timeout",
					})
					if rc.Logger != nil {
						rc.Logger.Warn("mixed-workload burst wave teardown did not fully converge before timeout; retaining unresolved IDs and stopping tier",
							"tier", targetTotal, "wave", waveIndex, "remaining", len(remaining), "elapsedMs", teardownMs, "error", tdErr)
					}
					if !earlyStopped {
						earlyStopped = true
						stopReason = fmt.Sprintf("tier %d wave %d burst teardown did not converge (%d/%d sandboxes remained live)", targetTotal, waveIndex, len(remaining), len(waveIDs))
					}
				}
				reportLiveCount(0)
			}

			// After an OOM or ResourceAware-blocked wave tears down, prune any OOM-killed resident
			// sandboxes, wait for Fastlet ResourceAware admission to recover (BLOCKED -> OPEN), and
			// replenish the 50/20 base before starting the next wave or tier.
			if (waveNewOOMs > 0 || (useTempPool && waveAdmissionBlocked.Load())) && ctx.Err() == nil {
				// Check immediately after burst teardown so we observe whether Fastlet already
				// reopened during teardown (before the slower resident sweep) and only record an
				// admission recovery when BLOCKED was actually observed in this wave.
				sawBlockedInWave := waveAdmissionBlocked.Load()
				recoveredOpen := false
				var recoveredAt time.Time
				if fm := scrapeFastlet(ctx, false); fm != nil {
					if fm.AdmissionBlocked {
						sawBlockedInWave = true
						waveAdmissionBlocked.Store(true)
						obsMu.Lock()
						tierRes.AdmissionBlockedObserved = true
						obsMu.Unlock()
					} else if sawBlockedInWave {
						recoveredOpen = true
						recoveredAt = time.Now()
					}
				}

				if waveNewOOMs > 0 {
					fleetMu.Lock()
					actCopy := append([]mixedResidentSandbox(nil), activeFleet...)
					idleCopy := append([]mixedResidentSandbox(nil), idleFleet...)
					fleetMu.Unlock()

					keptAct, deadActIDs := sweepDeadResidentSandboxes(ctx, client, actCopy, true, spec.BatchCreateConcurrency)
					keptIdle, deadIdleIDs := sweepDeadResidentSandboxes(ctx, client, idleCopy, false, spec.BatchCreateConcurrency)
					tierRes.ActiveOOMVictims += len(deadActIDs)
					tierRes.IdleOOMVictims += len(deadIdleIDs)

					fleetMu.Lock()
					activeFleet = keptAct
					idleFleet = keptIdle
					fleetMu.Unlock()
					reportLiveCount(0)

					deadResidentIDs := append(deadActIDs, deadIdleIDs...)
					if len(deadResidentIDs) > 0 {
						deleteSandboxesBestEffort(client, deadResidentIDs, spec.BatchCreateConcurrency)
						wCtx, wCancel := context.WithTimeout(context.Background(), 25*time.Second)
						remDead, _ := waitSandboxesDeleted(wCtx, client, deadResidentIDs, 300*time.Millisecond)
						wCancel()
						if len(remDead) > 0 && ctx.Err() == nil {
							deleteSandboxesBestEffort(client, remDead, spec.BatchCreateConcurrency)
							rCtx, rCancel := context.WithTimeout(context.Background(), 15*time.Second)
							remDead, _ = waitSandboxesDeleted(rCtx, client, remDead, 500*time.Millisecond)
							rCancel()
						}
						if len(remDead) > 0 {
							fleetMu.Lock()
							for _, id := range remDead {
								inFlightBurstIDs[id] = struct{}{}
							}
							fleetMu.Unlock()
							if ctx.Err() == nil {
								waveTeardownFailed = true
								if !earlyStopped {
									earlyStopped = true
									stopReason = fmt.Sprintf("tier %d wave %d dead-resident cleanup did not converge (%d/%d sandboxes remained live)", targetTotal, waveIndex, len(remDead), len(deadResidentIDs))
								}
							}
						}
					}
				}

				if sawBlockedInWave && !recoveredOpen {
					recDeadline := time.Now().Add(35 * time.Second)
					for {
						fm := scrapeFastlet(ctx, false)
						if fm != nil && !fm.AdmissionBlocked {
							recoveredOpen = true
							recoveredAt = time.Now()
							break
						}
						if fm != nil {
							obsMu.Lock()
							tierRes.AdmissionBlockedObserved = true
							obsMu.Unlock()
						}
						if !time.Now().Before(recDeadline) || sleepWithContext(ctx, time.Second) != nil {
							break
						}
					}
				}
				if sawBlockedInWave && recoveredOpen {
					recOrigin := waveRecoveryStart
					if recOrigin.IsZero() {
						recOrigin = recoveredAt
					}
					recMs := float64(recoveredAt.Sub(recOrigin).Microseconds()) / 1000.0
					if recMs < 0 {
						recMs = 0
					}
					tierRes.AdmissionRecoveries++
					rec.addLatency("oom_admission_recovery_ms", recMs)
					admissionRecoveryVals = append(admissionRecoveryVals, recMs)
				}

				if waveNewOOMs > 0 && tierCtx.Err() == nil && !waveTeardownFailed {
					fleetMu.Lock()
					missingAct := max(0, targetActive-len(activeFleet))
					missingIdle := max(0, targetIdle-len(idleFleet))
					fleetMu.Unlock()
					var unresolvedRep int
					if missingAct > 0 {
						repAct, _, unresolvedRepAct := createMixedResidentBatch(
							ctx, client, rec, templateID, baseImage, "active", missingAct,
							spec, pollInterval, totalWorkerTTL, activeEchoURL, createExtensions,
						)
						fleetMu.Lock()
						activeFleet = append(activeFleet, repAct...)
						for _, id := range unresolvedRepAct {
							inFlightBurstIDs[id] = struct{}{}
						}
						fleetMu.Unlock()
						unresolvedRep += len(unresolvedRepAct)
						reportLiveCount(0)
					}
					if missingIdle > 0 {
						repIdle, _, unresolvedRepIdle := createMixedResidentBatch(
							ctx, client, rec, templateID, baseImage, "idle", missingIdle,
							spec, pollInterval, 0, "", createExtensions,
						)
						fleetMu.Lock()
						idleFleet = append(idleFleet, repIdle...)
						for _, id := range unresolvedRepIdle {
							inFlightBurstIDs[id] = struct{}{}
						}
						fleetMu.Unlock()
						unresolvedRep += len(unresolvedRepIdle)
						reportLiveCount(0)
					}
					if unresolvedRep > 0 && ctx.Err() == nil {
						waveTeardownFailed = true
						if !earlyStopped {
							earlyStopped = true
							stopReason = fmt.Sprintf("tier %d wave %d resident replenishment cleanup did not converge (%d sandbox(es) remained live)", targetTotal, waveIndex, unresolvedRep)
						}
					}
				}
			}

			tierRes.WavesCompleted++
			if tierCtx.Err() != nil || waveTeardownFailed {
				break
			}
			if spec.BurstCooldownSeconds > 0 {
				if sleepWithContext(tierCtx, time.Duration(spec.BurstCooldownSeconds)*time.Second) != nil {
					break
				}
			}
		}

		tierCancel()
		bgWG.Wait()

		podAfterMixed := snapshotPod(ctx)
		tierRes.PodLoad = computeEgressPhaseLoad(podBeforeMixed, podAfterMixed)
		if podBeforeMixed != nil && podAfterMixed != nil {
			dt := podAfterMixed.Fastlet.Timestamp.Sub(podBeforeMixed.Fastlet.Timestamp).Seconds()
			if dt <= 0 {
				dt = podAfterMixed.Timestamp.Sub(podBeforeMixed.Timestamp).Seconds()
			}
			if dt > 0 && podAfterMixed.Fastlet.PromCPUSeconds >= podBeforeMixed.Fastlet.PromCPUSeconds && podBeforeMixed.Fastlet.PromCPUSeconds > 0 {
				tierRes.FastletDaemonCPUCores = (podAfterMixed.Fastlet.PromCPUSeconds - podBeforeMixed.Fastlet.PromCPUSeconds) / dt
			}
		}
		echoDelta := countEchoHits(echoSrv) - echoHitsBefore
		if echoDelta > 0 {
			tierRes.OutboundEchoRequests = echoDelta
			totalEchoRequests += echoDelta
		}

		// Verify how many 50% Active steady background workers survived the entire 5-10 min tier.
		tierRes.ActiveWorkersAliveEnd = countAliveActiveWorkers(ctx, client, activeFleet, spec.BatchCreateConcurrency)

		// Finalize tier latency distributions and host telemetry aggregates.
		tierRes.DurationSeconds = time.Since(tierStartedAt).Seconds()
		if tierRes.WavesCompleted > 0 && tierWaveRPSSum > 0 {
			tierRes.BurstWaveCreateMeanRPS = tierWaveRPSSum / float64(tierRes.WavesCompleted)
			tierRes.BurstWaveCreatePeakRPS = tierWaveRPSPeak
		}
		if len(tierBurstAckVals) > 0 {
			d := report.ComputeLatencyDist(tierBurstAckVals)
			tierRes.BurstCreateAPIAck = &d
		}
		if len(tierBurstPingVals) > 0 {
			d := report.ComputeLatencyDist(tierBurstPingVals)
			tierRes.BurstCreateFirstPing = &d
		}
		if len(tierBurstResolveVals) > 0 {
			d := report.ComputeLatencyDist(tierBurstResolveVals)
			tierRes.BurstEndpointResolveDelta = &d
		}
		if len(tierBurstExecVals) > 0 {
			d := report.ComputeLatencyDist(tierBurstExecVals)
			tierRes.BurstExecLatency = &d
		}
		if len(tierTeardownVals) > 0 {
			d := report.ComputeLatencyDist(tierTeardownVals)
			tierRes.BurstWaveTeardown = &d
		}

		probeMu.Lock()
		tierRes.ResidentProbeTotal = residentProbeTotal
		tierRes.ResidentProbeFailed = residentProbeFail
		if len(mixedActExecVals) > 0 {
			d := report.ComputeLatencyDist(mixedActExecVals)
			tierRes.MixedActiveExec = &d
			if tierRes.SteadyActiveExec != nil && tierRes.SteadyActiveExec.P99Ms > 0 {
				tierRes.ActiveExecP99Ratio = d.P99Ms / tierRes.SteadyActiveExec.P99Ms
			}
		}
		if len(mixedActPingVals) > 0 {
			d := report.ComputeLatencyDist(mixedActPingVals)
			tierRes.MixedActivePing = &d
		}
		if len(mixedIdlePingVals) > 0 {
			d := report.ComputeLatencyDist(mixedIdlePingVals)
			tierRes.MixedIdlePing = &d
			if tierRes.SteadyIdlePing != nil && tierRes.SteadyIdlePing.P99Ms > 0 {
				tierRes.IdlePingP99Ratio = d.P99Ms / tierRes.SteadyIdlePing.P99Ms
			}
		}
		probeMu.Unlock()

		obsMu.Lock()
		if cpuSamples > 0 {
			tierRes.MixedHostCPUMeanPct = cpuSum / float64(cpuSamples)
		} else {
			tierRes.MixedHostCPUMeanPct = tierRes.SteadyHostCPUPct
		}
		tierRes.MixedHostCPUPeakPct = cpuPeak
		tierRes.MixedHostLoad1mPeak = load1mPeak
		tierRes.CPUPressureSomeAvg10Peak = cpuPSI10Peak
		tierRes.CPUPressureSomeAvg60Peak = cpuPSI60Peak
		tierRes.MemPressureFullAvg10Peak = memPSI10Peak
		tierRes.MemPressureFullAvg60Peak = memPSI60Peak
		tierRes.MemAvailableMinMiB = memAvailMin
		if baselineMemAvailMiB > 0 && memAvailMin > 0 && baselineMemAvailMiB > memAvailMin {
			tierRes.PeakMemUsedDeltaMiB = baselineMemAvailMiB - memAvailMin
		}
		tierRes.PeakFCPssTotalMiB = peakFCPssTotal
		tierRes.PeakFCPssPerSbxMiB = peakFCPssPerSbx
		tierRes.PeakFCRssPerSbxMiB = peakFCRssPerSbx
		tierRes.SlabPeakMiB = slabPeak
		tierRes.SUnreclaimPeakMiB = sunreclaimPeak
		tierRes.UblkdRSSPeakMiB = ublkdRSSPeak
		tierRes.ProxyRSSPeakMiB = proxyRSSPeak
		tierRes.MinStateRootFreeGiB = minStateRootGiB
		tierRes.HostOOMKills = maxHostOOM
		tierRes.PodCgroupOOMKills = maxCgroupOOM
		tierRes.CgroupMemoryPeakMiB = peakCgroupMemMiB
		tierRes.CgroupMemoryLimitMiB = cgroupLimitMiB
		obsMu.Unlock()

		if len(admissionRecoveryVals) > 0 {
			d := report.ComputeLatencyDist(admissionRecoveryVals)
			tierRes.AdmissionRecoveryMs = &d
		}

		// Capture authoritative post-tier cgroup v2 & daemon blast-radius snapshot before draining.
		if tierEndBlast := inspectBlastRadius(ctx); tierEndBlast != nil {
			if tierEndBlast.SandboxCgroupLimitMiB > 0 {
				tierRes.CgroupMemoryLimitMiB = tierEndBlast.SandboxCgroupLimitMiB
			}
			if tierEndBlast.SandboxCgroupMemMiB > tierRes.CgroupMemoryPeakMiB {
				tierRes.CgroupMemoryPeakMiB = tierEndBlast.SandboxCgroupMemMiB
			}
			baseSnap := tierStartBlast
			if baseSnap == nil {
				baseSnap = initialBlastSnap
			}
			if baseSnap != nil {
				tierRes.SandboxCgroupOOMEvents = max(0, tierEndBlast.SandboxCgroupOOMEvents-baseSnap.SandboxCgroupOOMEvents)
				tierRes.SandboxCgroupOOMKills = max(0, tierEndBlast.SandboxCgroupOOMKills-baseSnap.SandboxCgroupOOMKills)
				tierRes.SiblingDaemonOOMKills = max(0, tierEndBlast.SiblingContainerOOMKills-baseSnap.SiblingContainerOOMKills)
				tierRes.PodOuterLocalOOMKills = max(0, tierEndBlast.PodOuterLocalOOMKills-baseSnap.PodOuterLocalOOMKills)
				tierRes.HostOOMKills = max(0, tierEndBlast.HostVmstatOOMKills-baseSnap.HostVmstatOOMKills)
				tierRes.PodCgroupOOMKills = tierRes.SandboxCgroupOOMKills
				tierIsolatedOOMs := isolatedSandboxOOMKills(
					tierRes.SandboxCgroupOOMEvents,
					tierRes.SandboxCgroupOOMKills,
					tierRes.SiblingDaemonOOMKills,
					tierRes.PodOuterLocalOOMKills,
				)
				tierRes.EscapedHostOOMKills = max(0, tierRes.HostOOMKills-tierIsolatedOOMs)
			} else {
				tierRes.SandboxCgroupOOMEvents = tierEndBlast.SandboxCgroupOOMEvents
				tierRes.SandboxCgroupOOMKills = tierEndBlast.SandboxCgroupOOMKills
				tierRes.SiblingDaemonOOMKills = tierEndBlast.SiblingContainerOOMKills
				tierRes.PodOuterLocalOOMKills = tierEndBlast.PodOuterLocalOOMKills
				tierRes.PodCgroupOOMKills = tierEndBlast.SandboxCgroupOOMKills
				tierIsolatedOOMs := isolatedSandboxOOMKills(
					tierRes.SandboxCgroupOOMEvents,
					tierRes.SandboxCgroupOOMKills,
					tierRes.SiblingDaemonOOMKills,
					tierRes.PodOuterLocalOOMKills,
				)
				tierRes.EscapedHostOOMKills = max(0, tierRes.HostOOMKills-tierIsolatedOOMs)
			}
			tierRestarts, tierNewOOM, tierRTReplaced := tierEndBlast.ContainerDelta(baseSnap)
			tierRes.DaemonRestarts = tierRestarts
			if tierNewOOM {
				anyTierDaemonOOM = true
			}
			if tierRTReplaced {
				anyTierRuntimeReplaced = true
			}
			tierRes.AllDaemonsHealthy = tierEndBlast.AllHealthy() && tierRes.DaemonRestarts == 0 && !tierNewOOM && !tierRTReplaced && tierRes.SiblingDaemonOOMKills == 0 && tierRes.PodOuterLocalOOMKills == 0 && tierRes.EscapedHostOOMKills == 0
		}

		// Verify 100% post-OOM / post-saturation self-healing on fresh recovery sandboxes while the 70% resident fleet is still running.
		if (tierRes.SandboxCgroupOOMKills > 0 || (verifyOOM && tierRes.AdmissionBlockedObserved)) && spec.PostOOMProbeCount > 0 && ctx.Err() == nil {
			openDeadline := time.Now().Add(35 * time.Second)
			for {
				fm := scrapeFastlet(ctx, false)
				if fm != nil && !fm.AdmissionBlocked {
					break
				}
				if fm != nil {
					tierRes.AdmissionBlockedObserved = true
				}
				if !time.Now().Before(openDeadline) || sleepWithContext(ctx, time.Second) != nil {
					break
				}
			}
			postEchoURL := ""
			if egressEchoBase != "" {
				postEchoURL = fmt.Sprintf("%s?wave=post-oom-%d&sbx=recovery", egressEchoBase, targetTotal)
			}
			att, succ, pingDist, execDist, unresolvedPostOOM := runPostOOMRecoveryProbes(
				ctx, client, rec, templateID, baseImage, spec.PostOOMProbeCount,
				spec, pollInterval, postEchoURL, createExtensions, targetTotal,
			)
			if len(unresolvedPostOOM) > 0 {
				fleetMu.Lock()
				for _, id := range unresolvedPostOOM {
					inFlightBurstIDs[id] = struct{}{}
				}
				fleetMu.Unlock()
			}
			tierRes.PostOOMProbesAttempted = att
			tierRes.PostOOMProbesSucceeded = succ
			tierRes.PostOOMCreateFirstPing = pingDist
			tierRes.PostOOMExecLatency = execDist
		}

		if tierRes.HostOOMKills > 0 || tierRes.PodCgroupOOMKills > 0 {
			anyOOMDetected = true
		}
		if spec.MinStateRootFreeGiB > 0 && tierRes.MinStateRootFreeGiB > 0 && tierRes.MinStateRootFreeGiB < float64(spec.MinStateRootFreeGiB) {
			stateRootBreached = true
			rec.recordOp(OperationSample{
				Operation: fmt.Sprintf("mixed_stateroot_headroom_%d", targetTotal),
				Status:    "error",
				ErrorCode: "stateroot_headroom_low",
			})
		}

		// 5. Optional inter-tier drain or final-tier drain recovery timing.
		isLastTier := tierIdx == len(spec.Steps)-1
		measureRec := spec.MeasureRecovery == nil || *spec.MeasureRecovery
		if spec.DrainBetweenTiers || (isLastTier && measureRec) || earlyStopped {
			fleetMu.Lock()
			drainIDs := make([]string, 0, len(activeFleet)+len(idleFleet)+len(inFlightBurstIDs))
			for _, sbx := range activeFleet {
				drainIDs = append(drainIDs, sbx.id)
			}
			for _, sbx := range idleFleet {
				drainIDs = append(drainIDs, sbx.id)
			}
			for id := range inFlightBurstIDs {
				drainIDs = append(drainIDs, id)
			}
			activeFleet = nil
			idleFleet = nil
			fleetMu.Unlock()

			if len(drainIDs) > 0 {
				drainStart := time.Now()
				deleteSandboxesBestEffort(client, drainIDs, spec.BatchCreateConcurrency)
				reportLiveCount(0)
				dCtx, dCancel := context.WithTimeout(ctx, defaultMixedDrainTimeout)
				remaining, dErr := waitSandboxesDeleted(dCtx, client, drainIDs, 500*time.Millisecond)
				dCancel()
				if len(remaining) > 0 && ctx.Err() == nil {
					// Retry DELETE once on any still-live sandboxes before aborting the ramp.
					deleteSandboxesBestEffort(client, remaining, spec.BatchCreateConcurrency)
					retryCtx, retryCancel := context.WithTimeout(ctx, 30*time.Second)
					remaining, dErr = waitSandboxesDeleted(retryCtx, client, remaining, 500*time.Millisecond)
					retryCancel()
				}
				remainingSet := make(map[string]struct{}, len(remaining))
				for _, id := range remaining {
					remainingSet[id] = struct{}{}
				}
				fleetMu.Lock()
				for _, id := range drainIDs {
					if _, stillLive := remainingSet[id]; !stillLive {
						delete(inFlightBurstIDs, id)
					} else {
						inFlightBurstIDs[id] = struct{}{}
					}
				}
				fleetMu.Unlock()
				if (dErr != nil || len(remaining) > 0) && ctx.Err() == nil {
					rec.recordOp(OperationSample{
						Operation: fmt.Sprintf("mixed_drain_%d", targetTotal),
						Status:    "error",
						ErrorCode: "drain_timeout",
					})
					reason := fmt.Sprintf("tier %d drain did not converge (%d/%d sandboxes remained live)", targetTotal, len(remaining), len(drainIDs))
					if rc.Logger != nil {
						rc.Logger.Warn("mixed-workload tier drain did not fully converge before timeout; retaining unresolved IDs and aborting ramp",
							"tier", targetTotal, "remaining", len(remaining), "total", len(drainIDs), "error", dErr)
					}
					tierRes.StoppedEarly = true
					if tierRes.StopReason == "" {
						tierRes.StopReason = reason
					}
					if !earlyStopped {
						earlyStopped = true
						stopReason = reason
					}
				}
				if hooks.WaitForPoolReplenished != nil && len(isolatedNodes) == 0 && ctx.Err() == nil && len(remaining) == 0 {
					_ = hooks.WaitForPoolReplenished(ctx)
				}
				tierRes.DrainRecoverySeconds = time.Since(drainStart).Seconds()
			}
		}

		tierResults = append(tierResults, tierRes)
	}

	// Capture final blast-radius snapshot & Prometheus deltas on temporary pool before tearing it down,
	// then restore isolated nodes so primary pool clean slots are 100% replenished before LeakAudit runs.
	// Assign unconditionally so a failed final inspection never silently reuses an earlier tier's snapshot.
	finalBlastSnap = inspectBlastRadius(ctx)
	if tempPool != nil {
		fleetMu.Lock()
		remIDs := make([]string, 0, len(activeFleet)+len(idleFleet)+len(inFlightBurstIDs))
		for _, sbx := range activeFleet {
			remIDs = append(remIDs, sbx.id)
		}
		for _, sbx := range idleFleet {
			remIDs = append(remIDs, sbx.id)
		}
		for id := range inFlightBurstIDs {
			remIDs = append(remIDs, id)
		}
		activeFleet = nil
		idleFleet = nil
		clear(inFlightBurstIDs)
		fleetMu.Unlock()
		if len(remIDs) > 0 {
			deleteSandboxesBestEffort(client, remIDs, spec.BatchCreateConcurrency)
			reportLiveCount(0)
			wCtx, wCancel := context.WithTimeout(context.Background(), defaultMixedDrainTimeout)
			_, _ = waitSandboxesDeleted(wCtx, client, remIDs, 500*time.Millisecond)
			wCancel()
		}
		if tempPool.CollectPromDeltas != nil {
			pCtx, pCancel := context.WithTimeout(context.Background(), 15*time.Second)
			if deltas, pErr := tempPool.CollectPromDeltas(pCtx); pErr == nil && len(deltas) > 0 {
				tempPoolPromDiff = deltas
			}
			pCancel()
		}
		if cleanupTempPool != nil && !tempPoolCleaned {
			cCtx, cCancel := context.WithTimeout(context.Background(), 2*time.Minute)
			if cErr := cleanupTempPool(cCtx); cErr != nil && rc.Logger != nil {
				rc.Logger.Warn("mixed-workload temporary pool cleanup warning", "pool", tempPool.PoolName, "error", cErr)
			}
			cCancel()
			tempPoolCleaned = true
		}
		runRestoreNodes()
	}

	durationSec := time.Since(startedAt).Seconds()
	latencies := make(map[string]report.LatencyDist, len(rec.latencies))
	for k, vals := range rec.latencies {
		if len(vals) > 0 {
			latencies[k] = report.ComputeLatencyDist(vals)
		}
	}

	var (
		totalSandboxCgroupOOMEvents int64
		totalSandboxCgroupOOMs      int64
		totalSiblingDaemonOOMs      int64
		totalPodOuterLocalOOMs      int64
		totalHostVmstatOOMDelta     int64
		totalEscapedHostOOMs        int64
		totalBurstExecFailed        int
		totalActiveOOMVictims       int
		totalIdleOOMVictims         int
		totalDaemonRestarts         int32
		sumTierRestarts             int32
		newDaemonContainerOOM       bool
		runtimePodReplaced          bool
		admissionBlockedObserved    bool
		totalGuardAttempted         int
		totalGuardRejected429       int
		totalAdmissionRecoveries    int
		totalPostOOMAttempted       int
		totalPostOOMSucceeded       int
	)
	if initialBlastSnap != nil && finalBlastSnap != nil {
		totalSandboxCgroupOOMEvents = max(0, finalBlastSnap.SandboxCgroupOOMEvents-initialBlastSnap.SandboxCgroupOOMEvents)
		totalSandboxCgroupOOMs = max(0, finalBlastSnap.SandboxCgroupOOMKills-initialBlastSnap.SandboxCgroupOOMKills)
		totalSiblingDaemonOOMs = max(0, finalBlastSnap.SiblingContainerOOMKills-initialBlastSnap.SiblingContainerOOMKills)
		totalPodOuterLocalOOMs = max(0, finalBlastSnap.PodOuterLocalOOMKills-initialBlastSnap.PodOuterLocalOOMKills)
		totalHostVmstatOOMDelta = max(0, finalBlastSnap.HostVmstatOOMKills-initialBlastSnap.HostVmstatOOMKills)
		totalDaemonRestarts, newDaemonContainerOOM, runtimePodReplaced = finalBlastSnap.ContainerDelta(initialBlastSnap)
	}
	for _, tr := range tierResults {
		totalBurstExecFailed += tr.BurstExecFailed
		totalActiveOOMVictims += tr.ActiveOOMVictims
		totalIdleOOMVictims += tr.IdleOOMVictims
		if tr.AdmissionBlockedObserved {
			admissionBlockedObserved = true
		}
		totalGuardAttempted += tr.OOMGuardProbeAttempted
		totalGuardRejected429 += tr.OOMGuardProbeRejected429
		totalAdmissionRecoveries += tr.AdmissionRecoveries
		totalPostOOMAttempted += tr.PostOOMProbesAttempted
		totalPostOOMSucceeded += tr.PostOOMProbesSucceeded
		sumTierRestarts += tr.DaemonRestarts
		if initialBlastSnap == nil || finalBlastSnap == nil {
			totalSandboxCgroupOOMEvents += tr.SandboxCgroupOOMEvents
			totalSandboxCgroupOOMs += tr.SandboxCgroupOOMKills
			totalSiblingDaemonOOMs += tr.SiblingDaemonOOMKills
			totalPodOuterLocalOOMs += tr.PodOuterLocalOOMKills
			totalHostVmstatOOMDelta += tr.HostOOMKills
		}
	}
	if sumTierRestarts > totalDaemonRestarts {
		totalDaemonRestarts = sumTierRestarts
	}
	if anyTierDaemonOOM {
		newDaemonContainerOOM = true
	}
	if anyTierRuntimeReplaced {
		runtimePodReplaced = true
	}
	isolatedSandboxOOMs := isolatedSandboxOOMKills(
		totalSandboxCgroupOOMEvents,
		totalSandboxCgroupOOMs,
		totalSiblingDaemonOOMs,
		totalPodOuterLocalOOMs,
	)
	totalEscapedHostOOMs = max(0, totalHostVmstatOOMDelta-isolatedSandboxOOMs)
	allDaemonsHealthy := finalBlastSnap != nil && finalBlastSnap.AllHealthy() && totalDaemonRestarts == 0 && !newDaemonContainerOOM && !runtimePodReplaced && totalSiblingDaemonOOMs == 0 && totalPodOuterLocalOOMs == 0 && totalEscapedHostOOMs == 0

	var failureReasons []string
	if rec.totalOps == 0 {
		failureReasons = append(failureReasons, "no operations recorded")
	}
	if ctx.Err() != nil {
		failureReasons = append(failureReasons, fmt.Sprintf("context canceled: %v", ctx.Err()))
	}
	if earlyStopped {
		failureReasons = append(failureReasons, stopReason)
	}
	if stateRootBreached {
		failureReasons = append(failureReasons, fmt.Sprintf("StateRoot free disk headroom dropped below %d GiB", spec.MinStateRootFreeGiB))
	}

	if verifyOOM {
		if totalSandboxCgroupOOMEvents <= 0 {
			failureReasons = append(failureReasons, fmt.Sprintf("verifyOomIsolation expected >0 sandbox runtime cgroup memory.max OOM events (oom), observed 0 (oom_kill=%d)", totalSandboxCgroupOOMs))
		}
		if totalSandboxCgroupOOMs <= 0 {
			failureReasons = append(failureReasons, "verifyOomIsolation expected >0 sandbox runtime cgroup OOM kills, observed 0")
		}
		if totalSiblingDaemonOOMs > 0 {
			failureReasons = append(failureReasons, fmt.Sprintf("blast-radius breach: sibling daemon container cgroup OOM kills = %d (expected 0)", totalSiblingDaemonOOMs))
		}
		if totalPodOuterLocalOOMs > 0 {
			failureReasons = append(failureReasons, fmt.Sprintf("blast-radius breach: outer pod cgroup memory.max OOM kills = %d (expected 0)", totalPodOuterLocalOOMs))
		}
		if totalEscapedHostOOMs > 0 {
			failureReasons = append(failureReasons, fmt.Sprintf("blast-radius breach: unintended non-sandbox host OOM kills = %d (host_vmstat=%d, sandbox_cgroup_oom_events=%d, sandbox_cgroup_oom_kills=%d, isolated_credit=%d)",
				totalEscapedHostOOMs, totalHostVmstatOOMDelta, totalSandboxCgroupOOMEvents, totalSandboxCgroupOOMs, isolatedSandboxOOMs))
		}
		if totalDaemonRestarts > 0 {
			failureReasons = append(failureReasons, fmt.Sprintf("blast-radius breach: daemon container restarts = %d (expected 0)", totalDaemonRestarts))
		}
		if finalBlastSnap == nil || !finalBlastSnap.CgroupProbeSucceeded {
			failureReasons = append(failureReasons, "blast-radius verification incomplete: sandbox cgroup v2 probe did not succeed")
		} else if !finalBlastSnap.AllHealthy() || newDaemonContainerOOM || runtimePodReplaced {
			failureReasons = append(failureReasons, fmt.Sprintf("blast-radius breach: nodeReady=%v memPressure=%v fastletReady=%v runtimePod=%q runtimeReady=%v newContainerOOM=%v runtimePodReplaced=%v",
				finalBlastSnap.NodeReady, finalBlastSnap.NodeMemoryPressure, finalBlastSnap.FastletPodReady, finalBlastSnap.RuntimePodName, finalBlastSnap.RuntimePodReady, newDaemonContainerOOM, runtimePodReplaced))
		}
		if totalPostOOMAttempted == 0 || totalPostOOMSucceeded < totalPostOOMAttempted {
			failureReasons = append(failureReasons, fmt.Sprintf("post-OOM self-healing failed: %d/%d recovery sandboxes passed create+ping+exec+egress", totalPostOOMSucceeded, totalPostOOMAttempted))
		}
		if !admissionBlockedObserved {
			failureReasons = append(failureReasons, "verifyOomIsolation expected ResourceAware admission circuit breaker to enter BLOCKED after OOM, but BLOCKED state was never observed")
		}
		if totalGuardAttempted == 0 || totalGuardRejected429 == 0 {
			failureReasons = append(failureReasons, fmt.Sprintf("verifyOomIsolation expected ResourceAware OOM circuit breaker to reject create probe with HTTP 429, observed %d/%d rejected", totalGuardRejected429, totalGuardAttempted))
		}
		if totalAdmissionRecoveries == 0 {
			failureReasons = append(failureReasons, "verifyOomIsolation expected ResourceAware admission circuit breaker to recover from BLOCKED to OPEN after teardown, observed 0 recoveries")
		}
		for _, tr := range tierResults {
			if tr.SandboxCgroupOOMKills == 0 && !tr.AdmissionBlockedObserved {
				if tr.ReadyActive > 0 {
					deadWorkers := tr.ReadyActive - tr.ActiveWorkersAliveEnd
					if float64(deadWorkers)/float64(tr.ReadyActive) > spec.MaxFailureRate {
						failureReasons = append(failureReasons, fmt.Sprintf("sub-budget control tier %d lost %d/%d active steady workers without OOM", tr.TargetTotal, deadWorkers, tr.ReadyActive))
					}
				}
				if tr.ResidentProbeTotal > 0 && float64(tr.ResidentProbeFailed)/float64(tr.ResidentProbeTotal) > spec.MaxFailureRate {
					failureReasons = append(failureReasons, fmt.Sprintf("sub-budget control tier %d resident probe failure rate %.2f%% exceeded %.2f%%",
						tr.TargetTotal, float64(tr.ResidentProbeFailed)*100.0/float64(tr.ResidentProbeTotal), spec.MaxFailureRate*100.0))
				}
				if tr.BurstExecAttempted > 0 && float64(tr.BurstExecFailed)/float64(tr.BurstExecAttempted) > spec.MaxFailureRate {
					failureReasons = append(failureReasons, fmt.Sprintf("sub-budget control tier %d burst exec failure rate %.2f%% exceeded %.2f%%",
						tr.TargetTotal, float64(tr.BurstExecFailed)*100.0/float64(tr.BurstExecAttempted), spec.MaxFailureRate*100.0))
				}
				if tr.TargetBurst > 0 && !tr.StoppedEarly && (tr.BurstCreateSucceeded == 0 || tr.BurstExecSucceeded == 0) {
					failureReasons = append(failureReasons, fmt.Sprintf("sub-budget control tier %d completed 0 burst workloads (create=%d/%d, exec=%d/%d, 429=%d)",
						tr.TargetTotal, tr.BurstCreateSucceeded, tr.BurstCreateAttempted, tr.BurstExecSucceeded, tr.BurstExecAttempted, tr.BurstAdmission429))
				}
			}
			non429BurstFail := max(0, tr.BurstCreateFailed-tr.BurstAdmission429)
			allowedCreateFail := spec.MaxFailureRate
			if tr.SandboxCgroupOOMKills > 0 && allowedCreateFail < 0.15 {
				allowedCreateFail = 0.15
			}
			if tr.BurstCreateAttempted > 0 && float64(non429BurstFail)/float64(tr.BurstCreateAttempted) > allowedCreateFail {
				failureReasons = append(failureReasons, fmt.Sprintf("tier %d non-429 burst create failure rate %.2f%% exceeded %.2f%%",
					tr.TargetTotal, float64(non429BurstFail)*100.0/float64(tr.BurstCreateAttempted), allowedCreateFail*100.0))
			}
		}
	} else {
		if anyOOMDetected || totalHostVmstatOOMDelta > 0 || totalSandboxCgroupOOMs > 0 || totalSiblingDaemonOOMs > 0 || totalPodOuterLocalOOMs > 0 {
			failureReasons = append(failureReasons, fmt.Sprintf("host or pod cgroup OOM kill observed during mixed workload (host_vmstat=%d, sandbox_cgroup=%d, sibling=%d, pod_outer=%d)",
				totalHostVmstatOOMDelta, totalSandboxCgroupOOMs, totalSiblingDaemonOOMs, totalPodOuterLocalOOMs))
		}
		for _, tr := range tierResults {
			if tr.ReadyActive > 0 {
				deadWorkers := tr.ReadyActive - tr.ActiveWorkersAliveEnd
				if float64(deadWorkers)/float64(tr.ReadyActive) > spec.MaxFailureRate {
					failureReasons = append(failureReasons, fmt.Sprintf("tier %d lost %d/%d active steady workers", tr.TargetTotal, deadWorkers, tr.ReadyActive))
				}
			}
			if tr.ResidentProbeTotal > 0 && float64(tr.ResidentProbeFailed)/float64(tr.ResidentProbeTotal) > spec.MaxFailureRate {
				failureReasons = append(failureReasons, fmt.Sprintf("tier %d resident probe failure rate %.2f%% exceeded %.2f%%",
					tr.TargetTotal, float64(tr.ResidentProbeFailed)*100.0/float64(tr.ResidentProbeTotal), spec.MaxFailureRate*100.0))
			}
			if tr.TargetBurst > 0 && !tr.StoppedEarly {
				if tr.BurstCreateAttempted == 0 || tr.BurstCreateSucceeded == 0 {
					failureReasons = append(failureReasons, fmt.Sprintf("tier %d achieved 0/%d successful burst creates (%d HTTP 429); burst load never ran",
						tr.TargetTotal, tr.BurstCreateAttempted, tr.BurstAdmission429))
				} else if tr.BurstExecAttempted == 0 || tr.BurstExecSucceeded == 0 {
					failureReasons = append(failureReasons, fmt.Sprintf("tier %d achieved 0/%d successful burst executions; burst workload never completed",
						tr.TargetTotal, tr.BurstExecAttempted))
				} else if float64(tr.BurstAdmission429)/float64(tr.BurstCreateAttempted) > 0.50 {
					failureReasons = append(failureReasons, fmt.Sprintf("tier %d burst admission HTTP 429 rate %.2f%% exceeded 50.00%% (%d/%d); mixed occupancy saturated",
						tr.TargetTotal, float64(tr.BurstAdmission429)*100.0/float64(tr.BurstCreateAttempted), tr.BurstAdmission429, tr.BurstCreateAttempted))
				}
			}
			non429BurstFail := max(0, tr.BurstCreateFailed-tr.BurstAdmission429)
			if tr.BurstCreateAttempted > 0 && float64(non429BurstFail)/float64(tr.BurstCreateAttempted) > spec.MaxFailureRate {
				failureReasons = append(failureReasons, fmt.Sprintf("tier %d non-429 burst create failure rate %.2f%% exceeded %.2f%%",
					tr.TargetTotal, float64(non429BurstFail)*100.0/float64(tr.BurstCreateAttempted), spec.MaxFailureRate*100.0))
			}
			if tr.BurstExecAttempted > 0 && float64(tr.BurstExecFailed)/float64(tr.BurstExecAttempted) > spec.MaxFailureRate {
				failureReasons = append(failureReasons, fmt.Sprintf("tier %d burst workload exec failure rate %.2f%% exceeded %.2f%%",
					tr.TargetTotal, float64(tr.BurstExecFailed)*100.0/float64(tr.BurstExecAttempted), spec.MaxFailureRate*100.0))
			}
		}
	}

	status := "passed"
	if len(failureReasons) > 0 {
		status = "failed"
	}

	var throughput float64
	if durationSec > 0 && rec.succeededOps > 0 {
		throughput = float64(rec.succeededOps) / durationSec
	}

	extra := map[string]any{
		"tiers":                  tierResults,
		"effective_config":       spec,
		"peak_active_sandboxes":  peakActiveSandboxes,
		"active_ratio":           spec.ActiveRatio,
		"burst_ratio":            spec.BurstRatio,
		"idle_ratio":             math.Max(0, 1.0-spec.ActiveRatio-spec.BurstRatio),
		"active_cpu_cores":       spec.ActiveCPUCores,
		"active_memory_mib":      spec.ActiveMemoryMiB,
		"active_disk_mib":        spec.ActiveDiskMiB,
		"burst_cpu_cores":        spec.BurstCPUCores,
		"burst_memory_mib":       spec.BurstMemoryMiB,
		"burst_disk_mib":         spec.BurstDiskMiB,
		"burst_stress_seconds":   spec.BurstStressSeconds,
		"outbound_echo_requests": totalEchoRequests,
		"placement_scope":        "single_fastlet",
	}
	if targetPod.NodeName != "" {
		extra["target_node"] = targetPod.NodeName
	}
	if targetPod.PodName != "" {
		extra["target_fastlet_pod"] = targetPod.PodName
	}
	if len(isolatedNodes) > 0 {
		extra["isolated_nodes"] = isolatedNodes
	}
	if baselineNodeSnap != nil {
		extra["baseline_telemetry"] = baselineNodeSnap
	}
	if useTempPool || verifyOOM {
		oomSummary := MixedWorkloadOOMIsolationSummary{
			Enabled:                     verifyOOM,
			OvercommitMemoryRatio:       spec.OvercommitMemoryRatio,
			CgroupBudgetMiB:             spec.TargetBudgetMiB,
			TotalSandboxCgroupOOMEvents: totalSandboxCgroupOOMEvents,
			TotalSandboxCgroupOOMs:      totalSandboxCgroupOOMs,
			TotalSiblingDaemonOOMs:      totalSiblingDaemonOOMs,
			TotalPodOuterLocalOOMs:      totalPodOuterLocalOOMs,
			TotalHostVmstatOOMDelta:     totalHostVmstatOOMDelta,
			TotalEscapedHostOOMs:        totalEscapedHostOOMs,
			TotalBurstExecFailed:        totalBurstExecFailed,
			TotalActiveOOMVictims:       totalActiveOOMVictims,
			TotalIdleOOMVictims:         totalIdleOOMVictims,
			TotalDaemonRestarts:         totalDaemonRestarts,
			AllDaemonsHealthy:           allDaemonsHealthy,
			AdmissionBlockedObserved:    admissionBlockedObserved,
			OOMGuardProbeAttempted:      totalGuardAttempted,
			OOMGuardProbeRejected429:    totalGuardRejected429,
			PostOOMProbesAttempted:      totalPostOOMAttempted,
			PostOOMProbesSucceeded:      totalPostOOMSucceeded,
			FinalBlastRadius:            finalBlastSnap,
		}
		if tempPool != nil {
			oomSummary.TempPoolName = tempPool.PoolName
			oomSummary.CgroupBudgetMiB = tempPool.BudgetMiB
			oomSummary.MaxSlots = tempPool.MaxSlots
			oomSummary.SandboxMemoryMiB = tempPool.SandboxMemoryMiB
			if tempPool.BudgetMiB > 0 && tempPool.MaxSlots > 0 && tempPool.SandboxMemoryMiB > 0 {
				reqPerSlot := float64(tempPool.BudgetMiB) / float64(tempPool.MaxSlots)
				if reqPerSlot > 0 {
					oomSummary.OvercommitMemoryRatio = math.Round((float64(tempPool.SandboxMemoryMiB)/reqPerSlot)*100) / 100
				}
			}
		}
		extra["oom_isolation"] = oomSummary
		if verifyOOM && isolatedSandboxOOMs > 0 && totalEscapedHostOOMs == 0 {
			extra["expected_sandbox_oom_kills"] = int(isolatedSandboxOOMs)
		}
	}
	if len(failureReasons) > 0 {
		extra["failure_reasons"] = failureReasons
	}

	res := &report.SuiteResult{
		Name:             s.Name(),
		Status:           status,
		StartedAt:        startedAt,
		DurationSeconds:  durationSec,
		TotalOps:         rec.totalOps,
		SucceededOps:     rec.succeededOps,
		FailedOps:        rec.failedOps,
		ThroughputRPS:    throughput,
		Latencies:        latencies,
		PromMetricDeltas: tempPoolPromDiff,
		Errors:           rec.errors,
		ErrorSamples:     rec.errorSamples,
		Extra:            extra,
	}
	return res, rec.samples, nil
}

func createMixedResidentBatch(
	ctx context.Context,
	client *BenchClient,
	rec *scaleRecorder,
	templateID string,
	baseImage string,
	role string,
	count int,
	spec profile.MixedWorkloadSuiteSpec,
	pollInterval time.Duration,
	workerTTLSec int,
	egressURL string,
	createExtensions map[string]string,
) ([]mixedResidentSandbox, int, []string) {
	if count <= 0 {
		return nil, 0, nil
	}
	workerCmd := ""
	if role == "active" {
		workerCmd = buildActiveSteadyWorkerCommand(
			spec.ActiveMemoryMiB,
			spec.ActiveCPUCores,
			spec.ActiveDiskMiB,
			workerTTLSec,
			egressURL,
		)
	}

	var (
		mu               sync.Mutex
		created          []mixedResidentSandbox
		failedCleanupIDs []string
		failed           int
		wg               sync.WaitGroup
	)
	sem := make(chan struct{}, max(1, spec.BatchCreateConcurrency))
	opName := fmt.Sprintf("mixed_resident_%s_create", role)

	for i := 0; i < count; i++ {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			cCtx, cCancel := context.WithTimeout(ctx, defaultMixedCreateCallTimeout)
			cr, err := client.CreateSandbox(cCtx, CreateOptions{
				TemplateID:            templateID,
				Image:                 baseImage,
				TimeoutSeconds:        spec.SandboxTimeoutSeconds,
				Extensions:            createExtensions,
				ReadinessPollInterval: pollInterval,
				ReadyTimeout:          60 * time.Second,
				SkipFirstExec:         true,
			})
			cCancel()
			if err != nil {
				if cr != nil && cr.SandboxID != "" {
					mu.Lock()
					failedCleanupIDs = append(failedCleanupIDs, cr.SandboxID)
					mu.Unlock()
					client.BestEffortDelete(cr.SandboxID)
				}
				code := scaleErrorCode(err)
				if cr != nil && cr.ErrorCode != "" {
					code = cr.ErrorCode
				}
				mu.Lock()
				failed++
				mu.Unlock()
				rec.recordOp(OperationSample{
					Operation: opName,
					SandboxID: sandboxIDOrEmpty(cr),
					Status:    "error",
					ErrorCode: code,
				})
				return
			}

			if role == "active" && workerCmd != "" {
				wCtx, wCancel := context.WithTimeout(ctx, 30*time.Second)
				_, wErr := client.ExecBackground(wCtx, cr.Execd, workerCmd)
				if wErr == nil {
					wErr = waitActiveWorkerReady(wCtx, client, cr.Execd)
				}
				wCancel()
				if wErr != nil {
					mu.Lock()
					failedCleanupIDs = append(failedCleanupIDs, cr.SandboxID)
					failed++
					mu.Unlock()
					client.BestEffortDelete(cr.SandboxID)
					rec.recordOp(OperationSample{
						Operation:  opName + "_worker",
						SandboxID:  cr.SandboxID,
						Status:     "error",
						ErrorCode:  scaleErrorCode(wErr),
						StderrHead: scaleErrorStderrHead(wErr, 200),
					})
					return
				}
			}

			rec.addLatency("resident_create_api_ack", cr.APIAckMs)
			rec.addLatency("resident_create_first_ping", cr.FirstPingMs)
			rec.recordOp(OperationSample{
				Operation: opName,
				SandboxID: cr.SandboxID,
				LatencyMs: cr.FirstPingMs,
				Status:    "ok",
				AckState:  cr.AckState,
			})
			mu.Lock()
			created = append(created, mixedResidentSandbox{
				id:    cr.SandboxID,
				role:  role,
				execd: cr.Execd,
			})
			mu.Unlock()
		}()
	}
	wg.Wait()
	var unresolvedIDs []string
	if len(failedCleanupIDs) > 0 {
		wCtx, wCancel := context.WithTimeout(context.Background(), 30*time.Second)
		unresolvedIDs, _ = waitSandboxesDeleted(wCtx, client, failedCleanupIDs, 300*time.Millisecond)
		wCancel()
		if len(unresolvedIDs) > 0 {
			deleteSandboxesBestEffort(client, unresolvedIDs, max(16, spec.BatchCreateConcurrency))
			rCtx, rCancel := context.WithTimeout(context.Background(), 15*time.Second)
			unresolvedIDs, _ = waitSandboxesDeleted(rCtx, client, unresolvedIDs, 500*time.Millisecond)
			rCancel()
		}
	}
	return created, failed, unresolvedIDs
}

func waitActiveWorkerReady(ctx context.Context, client *BenchClient, execd *opensandbox.ExecdClient) error {
	// Poll up to ~25s (100 x 0.25s) to stay aligned with the caller's 30s wCtx under heavy ramp-up I/O.
	const checkCmd = `i=0; while [ "$i" -lt 100 ]; do if [ -s /var/tmp/mixed-active/ready ] && kill -0 "$(cat /var/tmp/mixed-active/ready)" 2>/dev/null; then exit 0; fi; i=$((i+1)); sleep 0.25; done; exit 1`
	_, err := client.ExecCommandWithRetry(ctx, execd, checkCmd, 2, 200*time.Millisecond)
	return err
}

func pruneAndVerifyResidentFleet(
	ctx context.Context,
	client *BenchClient,
	fleet []mixedResidentSandbox,
	target int,
	verifyWorker bool,
	concurrency int,
) ([]mixedResidentSandbox, []string) {
	if len(fleet) == 0 {
		return nil, nil
	}
	deleteAndConfirm := func(ids []string) []string {
		if len(ids) == 0 {
			return nil
		}
		deleteSandboxesBestEffort(client, ids, concurrency)
		wCtx, wCancel := context.WithTimeout(context.Background(), 30*time.Second)
		rem, _ := waitSandboxesDeleted(wCtx, client, ids, 300*time.Millisecond)
		wCancel()
		if len(rem) > 0 {
			deleteSandboxesBestEffort(client, rem, concurrency)
			rCtx, rCancel := context.WithTimeout(context.Background(), 15*time.Second)
			rem, _ = waitSandboxesDeleted(rCtx, client, rem, 500*time.Millisecond)
			rCancel()
		}
		return rem
	}
	var toDelete []string
	if len(fleet) > target {
		for _, sbx := range fleet[target:] {
			toDelete = append(toDelete, sbx.id)
		}
		fleet = fleet[:target]
	}
	if !verifyWorker || len(fleet) == 0 {
		return fleet, deleteAndConfirm(toDelete)
	}

	alive := make([]bool, len(fleet))
	sem := make(chan struct{}, max(1, concurrency))
	var wg sync.WaitGroup
	for i := range fleet {
		wg.Add(1)
		go func(idx int, sbx mixedResidentSandbox) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			cCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			_, err := client.ExecCommand(cCtx, sbx.execd, `test -s /var/tmp/mixed-active/ready && kill -0 "$(cat /var/tmp/mixed-active/ready)"`)
			cancel()
			alive[idx] = err == nil
		}(i, fleet[i])
	}
	wg.Wait()

	kept := make([]mixedResidentSandbox, 0, len(fleet))
	for i, sbx := range fleet {
		if alive[i] {
			kept = append(kept, sbx)
		} else {
			toDelete = append(toDelete, sbx.id)
		}
	}
	return kept, deleteAndConfirm(toDelete)
}

func sweepDeadResidentSandboxes(
	ctx context.Context,
	client *BenchClient,
	fleet []mixedResidentSandbox,
	checkActiveWorker bool,
	concurrency int,
) (kept []mixedResidentSandbox, deadIDs []string) {
	if len(fleet) == 0 {
		return nil, nil
	}
	alive := make([]bool, len(fleet))
	sem := make(chan struct{}, max(1, concurrency))
	var wg sync.WaitGroup
	for i := range fleet {
		wg.Add(1)
		go func(idx int, sbx mixedResidentSandbox) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if sbx.execd == nil {
				return
			}
			if checkActiveWorker {
				cCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
				_, err := client.ExecCommandWithRetry(cCtx, sbx.execd, `test -s /var/tmp/mixed-active/ready && kill -0 "$(cat /var/tmp/mixed-active/ready)"`, 3, 300*time.Millisecond)
				cancel()
				alive[idx] = err == nil
			} else {
				var pErr error
				for attempt := 0; attempt < 3; attempt++ {
					pCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
					pErr = sbx.execd.Ping(pCtx)
					cancel()
					if pErr == nil || ctx.Err() != nil {
						break
					}
					_ = sleepWithContext(ctx, 250*time.Millisecond)
				}
				alive[idx] = pErr == nil
			}
		}(i, fleet[i])
	}
	wg.Wait()
	kept = make([]mixedResidentSandbox, 0, len(fleet))
	for i, sbx := range fleet {
		if alive[i] {
			kept = append(kept, sbx)
		} else {
			deadIDs = append(deadIDs, sbx.id)
		}
	}
	return kept, deadIDs
}

func runPostOOMRecoveryProbes(
	ctx context.Context,
	client *BenchClient,
	rec *scaleRecorder,
	templateID string,
	baseImage string,
	probeCount int,
	spec profile.MixedWorkloadSuiteSpec,
	pollInterval time.Duration,
	egressURL string,
	createExtensions map[string]string,
	tierTotal int,
) (attempted, succeeded int, createPingDist, execDist *report.LatencyDist, unresolvedIDs []string) {
	if probeCount <= 0 {
		return 0, 0, nil, nil, nil
	}
	checkCmd := `echo post-oom-ok`
	expectedMarker := "post-oom-ok"
	if egressURL != "" {
		const pyProbe = `import sys, urllib.request; r = urllib.request.urlopen(sys.argv[1], timeout=5); _ = r.read(64); assert r.status == 200; print("post-oom-egress-ok")`
		checkCmd = fmt.Sprintf("python3 -c %s %s", shellQuoteSingle(pyProbe), shellQuoteSingle(egressURL))
		expectedMarker = "post-oom-egress-ok"
	}

	var (
		mu       sync.Mutex
		pingVals []float64
		execVals []float64
		idsToDel []string
		succ     int
		wg       sync.WaitGroup
	)
	for i := 0; i < probeCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cCtx, cCancel := context.WithTimeout(ctx, 60*time.Second)
			cr, cErr := client.CreateSandbox(cCtx, CreateOptions{
				TemplateID:            templateID,
				Image:                 baseImage,
				TimeoutSeconds:        spec.SandboxTimeoutSeconds,
				Extensions:            createExtensions,
				ReadinessPollInterval: pollInterval,
				ReadyTimeout:          45 * time.Second,
				SkipFirstExec:         true,
			})
			cCancel()
			if cr != nil && cr.SandboxID != "" {
				mu.Lock()
				idsToDel = append(idsToDel, cr.SandboxID)
				mu.Unlock()
			}
			if cErr != nil || cr == nil || cr.Execd == nil {
				rec.recordOp(OperationSample{
					Operation: fmt.Sprintf("mixed_post_oom_recovery_%d", tierTotal),
					SandboxID: sandboxIDOrEmpty(cr),
					Status:    "error",
					ErrorCode: scaleErrorCode(cErr),
				})
				return
			}

			eCtx, eCancel := context.WithTimeout(ctx, 15*time.Second)
			eRes, eErr := client.ExecCommand(eCtx, cr.Execd, checkCmd)
			eCancel()
			if eErr != nil || eRes == nil || (eRes.HasExit && eRes.ExitCode != 0) || !strings.Contains(eRes.Stdout, expectedMarker) {
				errCode := scaleErrorCode(eErr)
				stderrHead := scaleErrorStderrHead(eErr, 160)
				if eErr == nil {
					if eRes != nil && eRes.HasExit && eRes.ExitCode != 0 {
						errCode = fmt.Sprintf("exit_%d", eRes.ExitCode)
					} else {
						errCode = "probe_marker_missing"
					}
					if eRes != nil {
						stderrHead = strings.TrimSpace(eRes.Stderr)
						if stderrHead == "" {
							stderrHead = strings.TrimSpace(eRes.Stdout)
						}
						if len(stderrHead) > 160 {
							stderrHead = stderrHead[:160]
						}
					}
				}
				rec.recordOp(OperationSample{
					Operation:  fmt.Sprintf("mixed_post_oom_recovery_%d", tierTotal),
					SandboxID:  cr.SandboxID,
					Status:     "error",
					ErrorCode:  errCode,
					StderrHead: stderrHead,
				})
				return
			}

			rec.addLatency("post_oom_create_first_ping", cr.FirstPingMs)
			rec.addLatency("post_oom_exec", eRes.DurationMs)
			rec.recordOp(OperationSample{
				Operation: fmt.Sprintf("mixed_post_oom_recovery_%d", tierTotal),
				SandboxID: cr.SandboxID,
				LatencyMs: cr.FirstPingMs,
				Status:    "ok",
			})
			mu.Lock()
			succ++
			pingVals = append(pingVals, cr.FirstPingMs)
			execVals = append(execVals, eRes.DurationMs)
			mu.Unlock()
		}()
	}
	wg.Wait()

	if len(idsToDel) > 0 {
		deleteSandboxesBestEffort(client, idsToDel, max(8, probeCount))
		wCtx, wCancel := context.WithTimeout(context.Background(), 45*time.Second)
		unresolvedIDs, _ = waitSandboxesDeleted(wCtx, client, idsToDel, 300*time.Millisecond)
		wCancel()
	}
	if len(pingVals) > 0 {
		d := report.ComputeLatencyDist(pingVals)
		createPingDist = &d
	}
	if len(execVals) > 0 {
		d := report.ComputeLatencyDist(execVals)
		execDist = &d
	}
	return probeCount, succ, createPingDist, execDist, unresolvedIDs
}

// isolatedSandboxOOMKills returns how many sandbox cgroup OOM victims can be attributed
// to fast-sandbox's own memory.max limit. A kill counts as isolated only when fast-sandbox's
// limiting cgroup actually invoked the OOM killer (sandboxOOMEvents > 0) and neither the outer
// Pod nor sibling daemon cgroups experienced OOM events; capping by sandboxOOMEvents ensures a
// mixed wave containing both a sandbox-limit OOM and a global host OOM cannot exempt the host victim.
func isolatedSandboxOOMKills(sandboxOOMEvents, sandboxOOMKills, siblingOOMKills, podOuterLocalOOMs int64) int64 {
	if sandboxOOMEvents <= 0 || sandboxOOMKills <= 0 || siblingOOMKills > 0 || podOuterLocalOOMs > 0 {
		return 0
	}
	return min(sandboxOOMKills, sandboxOOMEvents)
}

func countAliveActiveWorkers(ctx context.Context, client *BenchClient, fleet []mixedResidentSandbox, concurrency int) int {
	if len(fleet) == 0 {
		return 0
	}
	var alive atomic.Int64
	sem := make(chan struct{}, max(1, concurrency))
	var wg sync.WaitGroup
	for _, sbx := range fleet {
		wg.Add(1)
		go func(target mixedResidentSandbox) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			cCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
			_, err := client.ExecCommandWithRetry(cCtx, target.execd, `test -s /var/tmp/mixed-active/ready && kill -0 "$(cat /var/tmp/mixed-active/ready)"`, 2, 150*time.Millisecond)
			cancel()
			if err == nil {
				alive.Add(1)
			}
		}(sbx)
	}
	wg.Wait()
	return int(alive.Load())
}

func probeResidentCohort(
	ctx context.Context,
	client *BenchClient,
	rec *scaleRecorder,
	fleet []mixedResidentSandbox,
	sampleSize int,
	includeExec bool,
	opPrefix string,
	offset int,
) (pingMs []float64, execMs []float64, failed int) {
	if len(fleet) == 0 || sampleSize <= 0 {
		return nil, nil, 0
	}
	n := min(len(fleet), sampleSize)
	targets := make([]mixedResidentSandbox, 0, n)
	for i := 0; i < n; i++ {
		targets = append(targets, fleet[(offset+i)%len(fleet)])
	}

	var (
		mu       sync.Mutex
		pings    []float64
		execs    []float64
		failures int
		wg       sync.WaitGroup
	)
	for _, sbx := range targets {
		wg.Add(1)
		go func(target mixedResidentSandbox) {
			defer wg.Done()
			if target.execd == nil {
				return
			}
			pCtx, pCancel := context.WithTimeout(ctx, 10*time.Second)
			t0 := time.Now()
			pErr := target.execd.Ping(pCtx)
			pMs := msSince(t0)
			pCancel()
			if pErr != nil {
				if ctx.Err() == nil {
					mu.Lock()
					failures++
					mu.Unlock()
					rec.recordOp(OperationSample{
						Operation: opPrefix + "_ping",
						SandboxID: target.id,
						LatencyMs: pMs,
						Status:    "error",
						ErrorCode: scaleErrorCode(pErr),
					})
				}
			} else {
				rec.addLatency(opPrefix+"_ping", pMs)
				rec.recordOp(OperationSample{
					Operation: opPrefix + "_ping",
					SandboxID: target.id,
					LatencyMs: pMs,
					Status:    "ok",
				})
				mu.Lock()
				pings = append(pings, pMs)
				mu.Unlock()
			}

			if !includeExec || ctx.Err() != nil {
				return
			}
			eCtx, eCancel := context.WithTimeout(ctx, 15*time.Second)
			eRes, eErr := client.ExecCommand(eCtx, target.execd, "echo mixed-probe-ok")
			eCancel()
			if eErr != nil {
				if ctx.Err() == nil {
					mu.Lock()
					failures++
					mu.Unlock()
					rec.recordOp(OperationSample{
						Operation:  opPrefix + "_exec",
						SandboxID:  target.id,
						Status:     "error",
						ErrorCode:  scaleErrorCode(eErr),
						StderrHead: scaleErrorStderrHead(eErr, 160),
					})
				}
				return
			}
			rec.addLatency(opPrefix+"_exec", eRes.DurationMs)
			rec.recordOp(OperationSample{
				Operation: opPrefix + "_exec",
				SandboxID: target.id,
				LatencyMs: eRes.DurationMs,
				Status:    "ok",
			})
			mu.Lock()
			execs = append(execs, eRes.DurationMs)
			mu.Unlock()
		}(sbx)
	}
	wg.Wait()
	return pings, execs, failures
}

// waveTeardownTimeouts returns (stallTimeout, maxTimeout) for a burst wave of n sandboxes.
// Large tiers (e.g. N=800 -> 240 burst VMs) can require ~100s at ~2.4 VMs/s drain rates, so
// waitSandboxesDeletedWithProgress resets the 45s stall timer while remaining strictly decreases
// up to a scaled hard cap (capped at defaultMixedDrainTimeout).
func waveTeardownTimeouts(n int) (stallTimeout, maxTimeout time.Duration) {
	stallTimeout = defaultMixedWaveTeardownTimeout
	maxTimeout = max(defaultMixedWaveTeardownTimeout+20*time.Second, time.Duration(n)*time.Second+30*time.Second)
	if maxTimeout > defaultMixedDrainTimeout {
		maxTimeout = defaultMixedDrainTimeout
	}
	return stallTimeout, maxTimeout
}

func waitSandboxesDeleted(ctx context.Context, client *BenchClient, ids []string, pollEvery time.Duration) ([]string, error) {
	return waitSandboxesDeletedWithProgress(ctx, client, ids, pollEvery, 0, 0)
}

func waitSandboxesDeletedWithProgress(
	ctx context.Context,
	client *BenchClient,
	ids []string,
	pollEvery time.Duration,
	stallTimeout time.Duration,
	maxTimeout time.Duration,
) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	pending := append([]string(nil), ids...)
	bestRemaining := len(pending)
	lastProgressAt := time.Now()
	var hardDeadline time.Time
	if maxTimeout > 0 {
		hardDeadline = lastProgressAt.Add(maxTimeout)
	}
	for len(pending) > 0 {
		if err := ctx.Err(); err != nil {
			return pending, err
		}
		now := time.Now()
		if !hardDeadline.IsZero() && now.After(hardDeadline) {
			return pending, context.DeadlineExceeded
		}
		if stallTimeout > 0 && now.Sub(lastProgressAt) >= stallTimeout {
			return pending, context.DeadlineExceeded
		}
		var (
			mu   sync.Mutex
			next []string
			wg   sync.WaitGroup
		)
		sem := make(chan struct{}, 32)
		for _, id := range pending {
			wg.Add(1)
			go func(sbxID string) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				gCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				info, err := client.Lifecycle().GetSandbox(gCtx, sbxID)
				cancel()
				if err != nil {
					var apiErr *opensandbox.APIError
					if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
						return
					}
					if scaleIsHTTPStatus(err, http.StatusNotFound) {
						return
					}
				}
				if info != nil && info.Status.State == opensandbox.StateTerminated {
					return
				}
				mu.Lock()
				next = append(next, sbxID)
				mu.Unlock()
			}(id)
		}
		wg.Wait()
		pending = next
		if len(pending) == 0 {
			return nil, nil
		}
		if len(pending) < bestRemaining {
			bestRemaining = len(pending)
			lastProgressAt = time.Now()
		}
		if err := sleepWithContext(ctx, pollEvery); err != nil {
			return pending, err
		}
	}
	return nil, nil
}

func countEchoHits(srv *egressEchoServer) int64 {
	if srv == nil {
		return 0
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	var total int64
	for _, bySbx := range srv.hits {
		for _, tr := range bySbx {
			total += int64(tr.totalHits)
		}
	}
	return total
}

// buildActiveSteadyWorkerCommand constructs the autonomous in-guest coding/agent workload:
// holds non-zero resident anonymous memory (defeating zero-page & KSM), maintains rotating
// writable-layer files, burns a staggered CPU duty cycle, and sends periodic outbound HTTP requests.
func buildActiveSteadyWorkerCommand(memMiB int, cpuCores float64, diskMiB int, ttlSec int, egressURL string) string {
	const pyScript = `import hashlib, math, os, random, sys, threading, time, urllib.request
mem_mib = max(0, int(sys.argv[1]))
cpu_cores = max(0.0, float(sys.argv[2]))
disk_mib = max(0, int(sys.argv[3]))
ttl_sec = max(10, int(sys.argv[4]))
egress_url = sys.argv[5] if len(sys.argv) > 5 else ""
work_dir = "/var/tmp/mixed-active"
os.makedirs(work_dir, exist_ok=True)
buf = bytearray(mem_mib * 1048576)
if mem_mib > 0:
    seed = bytearray(os.urandom(65536))
    idx = 0
    for off in range(0, len(buf), 65536):
        seed[0] = idx & 0xFF
        seed[1] = (idx >> 8) & 0xFF
        end = min(off + 65536, len(buf))
        buf[off:end] = seed[:end - off]
        idx += 1
num_files = 4
file_bytes = (disk_mib * 1048576) // num_files if disk_mib > 0 else 0
disk_chunk = os.urandom(min(262144, max(4096, file_bytes))) if file_bytes > 0 else b""
if file_bytes > 0:
    for i in range(num_files):
        p = os.path.join(work_dir, f"work_{i}.bin")
        with open(p, "wb") as f:
            rem = file_bytes
            while rem > 0:
                n = min(rem, len(disk_chunk))
                f.write(disk_chunk[:n])
                rem -= n
            f.flush()
            os.fsync(f.fileno())
with open(os.path.join(work_dir, "ready"), "w") as rf:
    rf.write(str(os.getpid()))
def burn(sec):
    end_t = time.monotonic() + sec
    while time.monotonic() < end_t:
        # pbkdf2_hmac releases CPython's GIL inside OpenSSL C code without allocating large buffers.
        hashlib.pbkdf2_hmac("sha256", b"opensandbox", b"mixed-cpu-burn", 2000)
time.sleep(random.random())
deadline = time.monotonic() + ttl_sec
cycle = 0
threads = max(1, int(math.ceil(cpu_cores))) if cpu_cores > 0 else 1
per_thread_duty = min(0.98, cpu_cores / threads) if threads > 0 else 0.0
while time.monotonic() < deadline:
    t0 = time.monotonic()
    if per_thread_duty > 0.001:
        if threads == 1:
            burn(per_thread_duty)
        else:
            ts = [threading.Thread(target=burn, args=(per_thread_duty,)) for _ in range(threads)]
            for t in ts:
                t.start()
            for t in ts:
                t.join()
    if len(buf) >= 1048576:
        start_off = (cycle * 4096) & 0xFFFF
        for off in range(start_off, len(buf), 1048576):
            buf[off] ^= 1
    if file_bytes > 0 and (cycle % 3) == 0:
        wi = cycle % num_files
        ri = (cycle + 1) % num_files
        wp = os.path.join(work_dir, f"work_{wi}.bin")
        rp = os.path.join(work_dir, f"work_{ri}.bin")
        try:
            with open(wp, "r+b") as f:
                f.seek(0)
                f.write(disk_chunk[:min(len(disk_chunk), file_bytes)])
                f.flush()
                os.fsync(f.fileno())
            with open(rp, "rb") as f:
                _ = f.read(min(1048576, file_bytes))
        except Exception:
            pass
    if egress_url and (cycle % 2) == 0:
        try:
            with urllib.request.urlopen(egress_url, timeout=2) as resp:
                _ = resp.read(64)
        except Exception:
            pass
    cycle += 1
    elapsed = time.monotonic() - t0
    if elapsed < 1.0:
        time.sleep(1.0 - elapsed)
`
	return fmt.Sprintf(
		"if command -v python3 >/dev/null 2>&1; then exec python3 -c %s %d %.3f %d %d %s; else mkdir -p /var/tmp/mixed-active && echo $$ >/var/tmp/mixed-active/ready && sleep %d; fi",
		shellQuoteSingle(pyScript),
		memMiB, cpuCores, diskMiB, ttlSec, shellQuoteSingle(egressURL),
		ttlSec,
	)
}

// buildBurstSpikeCommand constructs the synchronous short-lived heavy burst task:
// allocates non-zero anonymous memory (default 1 GiB), writes + fsyncs + reads disk I/O (default 64 MiB),
// burns multi-vCPU compute (default 1.25 vCPU across 2 threads), and fires outbound HTTP requests.
func buildBurstSpikeCommand(memMiB int, cpuCores float64, diskMiB int, stressSec int, egressURL string) string {
	const pyScript = `import hashlib, math, os, sys, threading, time, urllib.request
mem_mib = max(0, int(sys.argv[1]))
cpu_cores = max(0.0, float(sys.argv[2]))
disk_mib = max(0, int(sys.argv[3]))
stress_sec = max(1, int(sys.argv[4]))
egress_url = sys.argv[5] if len(sys.argv) > 5 else ""
t_start = time.monotonic()
deadline = t_start + stress_sec
mem_done = threading.Event()
hold_until = [deadline]
burst_path = "/var/tmp/mixed-burst.bin"
def disk_worker():
    if disk_mib <= 0:
        return
    chunk = os.urandom(1048576)
    try:
        while True:
            with open(burst_path, "wb") as f:
                for i in range(disk_mib):
                    f.write(chunk)
                    if (i & 3) == 3:
                        f.flush()
                        os.fsync(f.fileno())
                    if mem_done.is_set() and time.monotonic() >= hold_until[0]:
                        break
                f.flush()
                os.fsync(f.fileno())
            if not (mem_done.is_set() and time.monotonic() >= hold_until[0]):
                with open(burst_path, "rb") as f:
                    while f.read(1048576):
                        if mem_done.is_set() and time.monotonic() >= hold_until[0]:
                            break
            if mem_done.is_set() and time.monotonic() >= hold_until[0]:
                break
            time.sleep(0.10)
    finally:
        try:
            os.remove(burst_path)
        except Exception:
            pass
disk_thr = threading.Thread(target=disk_worker, daemon=True)
disk_thr.start()
chunks = []
if mem_mib > 0:
    seed = bytearray(os.urandom(65536))
    step_mib = 32
    rem_mib = mem_mib
    idx = 0
    while rem_mib > 0:
        cur_mib = min(step_mib, rem_mib)
        b = bytearray(cur_mib * 1048576)
        for off in range(0, len(b), 65536):
            seed[0] = (idx ^ 0xA5) & 0xFF
            seed[1] = (idx >> 8) & 0xFF
            end = min(off + 65536, len(b))
            b[off:end] = seed[:end - off]
            idx += 1
        chunks.append(b)
        rem_mib -= cur_mib
stress_end = max(deadline, time.monotonic() + stress_sec)
hold_until[0] = stress_end
mem_done.set()
egress_thr = None
if egress_url:
    def egress_worker():
        for _ in range(3):
            rem_win = stress_end - time.monotonic()
            if rem_win <= 0:
                break
            try:
                with urllib.request.urlopen(egress_url, timeout=max(0.5, min(2.0, rem_win))) as resp:
                    _ = resp.read(64)
            except Exception:
                pass
    egress_thr = threading.Thread(target=egress_worker, daemon=True)
    egress_thr.start()
threads = max(1, int(math.ceil(cpu_cores))) if cpu_cores > 0 else 1
duty = min(1.0, cpu_cores / threads) if threads > 0 else 0.0
def worker():
    slice_sec = 0.20
    while True:
        now = time.monotonic()
        if now >= stress_end:
            break
        rem = min(slice_sec, stress_end - now)
        burn_for = rem * duty
        if burn_for > 0.001:
            b_end = time.monotonic() + burn_for
            while time.monotonic() < b_end:
                # pbkdf2_hmac releases CPython's GIL inside OpenSSL C code for true multi-core load.
                hashlib.pbkdf2_hmac("sha256", b"opensandbox", b"mixed-cpu-burn", 2000)
        sleep_for = rem - burn_for
        if sleep_for > 0.002 and time.monotonic() < stress_end:
            time.sleep(min(sleep_for, max(0.0, stress_end - time.monotonic())))
if duty > 0.001 and time.monotonic() < stress_end:
    ts = [threading.Thread(target=worker) for _ in range(threads)]
    for t in ts:
        t.start()
    for b in chunks:
        for off in range(0, len(b), 2097152):
            b[off] ^= 1
    for t in ts:
        t.join()
elif time.monotonic() < stress_end:
    time.sleep(max(0.0, stress_end - time.monotonic()))
if egress_thr is not None:
    egress_thr.join(timeout=2.5)
disk_thr.join(timeout=5.0)
print("burst-ok")
`
	return fmt.Sprintf(
		"if command -v python3 >/dev/null 2>&1; then python3 -c %s %d %.3f %d %d %s; else dd if=/dev/zero of=/var/tmp/mixed-burst.bin bs=1M count=%d 2>/dev/null || true; rm -f /var/tmp/mixed-burst.bin; sleep %d; echo burst-ok; fi",
		shellQuoteSingle(pyScript),
		memMiB, cpuCores, diskMiB, stressSec, shellQuoteSingle(egressURL),
		max(1, diskMiB), max(1, stressSec),
	)
}
