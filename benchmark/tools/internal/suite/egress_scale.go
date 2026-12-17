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
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/report"
)

const (
	defaultEgressScaleBatchConcurrency = 32
	defaultEgressScaleMaxFailureRate   = 0.05
	defaultEgressScaleMarginalProbes   = 5
	defaultEgressScaleEnforceProbes    = 4
	defaultEgressScaleEnforcePollMs    = 25
	defaultEgressScaleEnforceTimeoutS  = profile.DefaultEgressScaleEnforcementTimeoutSeconds
	defaultEgressScaleEchoListenPort   = 18088
	defaultEgressScaleSandboxTimeoutS  = 3600
	defaultEgressScaleWaveHTTPTimeout  = 180 * time.Second
	defaultEgressScaleSyntheticHost    = "vault-target.bench.invalid"
)

// EgressPhaseLoad summarizes egress and fastlet container resource load over a measured phase.
type EgressPhaseLoad struct {
	DurationMs                float64 `json:"duration_ms"`
	EgressCPUCores            float64 `json:"egress_cpu_cores"`
	EgressCPUUserCores        float64 `json:"egress_cpu_user_cores,omitempty"`
	EgressCPUSysCores         float64 `json:"egress_cpu_sys_cores,omitempty"`
	EgressCPUThrottledPeriods int64   `json:"egress_cpu_throttled_periods,omitempty"`
	EgressCPUThrottledMs      float64 `json:"egress_cpu_throttled_ms,omitempty"`
	EgressCgroupMemMiB        float64 `json:"egress_cgroup_mem_mib,omitempty"`
	EgressGoRSSMiB            float64 `json:"egress_go_rss_mib,omitempty"`
	EgressMitmRSSMiB          float64 `json:"egress_mitm_rss_mib,omitempty"`
	EgressMitmPIDCount        int     `json:"egress_mitm_pid_count,omitempty"`
	EgressOpenFDs             int64   `json:"egress_open_fds,omitempty"`
	EgressMitmOpenFDs         int64   `json:"egress_mitm_open_fds,omitempty"`
	EgressThreads             int64   `json:"egress_threads,omitempty"`
	EgressNftFastLines        int64   `json:"egress_nft_fast_sandbox_lines,omitempty"`
	EgressNftMitmLines        int64   `json:"egress_nft_mitm_lines,omitempty"`
	EgressNftGatewayLines     int64   `json:"egress_nft_gateway_dns_lines,omitempty"`

	FastletCPUCores            float64 `json:"fastlet_cpu_cores"`
	FastletCPUThrottledPeriods int64   `json:"fastlet_cpu_throttled_periods,omitempty"`
	FastletCPUThrottledMs      float64 `json:"fastlet_cpu_throttled_ms,omitempty"`
	FastletCgroupMemMiB        float64 `json:"fastlet_cgroup_mem_mib,omitempty"`
	FastletRSSMiB              float64 `json:"fastlet_rss_mib,omitempty"`
	FastletGoroutines          float64 `json:"fastlet_goroutines,omitempty"`
	FastletOpenFDs             int64   `json:"fastlet_open_fds,omitempty"`
	FastletThreads             int64   `json:"fastlet_threads,omitempty"`
}

// EgressMarginalProbeSummary records +1 sandbox create/delete behavior on top of N live sandboxes.
type EgressMarginalProbeSummary struct {
	BaseSandboxes     int                 `json:"base_sandboxes"`
	ProbesAttempted   int                 `json:"probes_attempted"`
	ProbesSucceeded   int                 `json:"probes_succeeded"`
	ProbesFailed      int                 `json:"probes_failed"`
	APIAck            *report.LatencyDist `json:"api_ack,omitempty"`
	EndpointResolve   *report.LatencyDist `json:"endpoint_resolve,omitempty"`
	FirstPing         *report.LatencyDist `json:"first_ping,omitempty"`
	Delete            *report.LatencyDist `json:"delete,omitempty"`
	EgressOnRegTotal  *report.LatencyDist `json:"egress_on_registered_total,omitempty"`
	EgressDenyFirst   *report.LatencyDist `json:"egress_deny_first,omitempty"`
	EgressDNSRedirect *report.LatencyDist `json:"egress_dns_redirect,omitempty"`
	EgressMitm        *report.LatencyDist `json:"egress_mitm,omitempty"`
	EgressLogMatched  int                 `json:"egress_log_matched,omitempty"`
	Load              *EgressPhaseLoad    `json:"load,omitempty"`
}

// EgressDataplaneProbeSample records end-to-end dataplane enforcement observation for one probe sandbox.
type EgressDataplaneProbeSample struct {
	SandboxID            string   `json:"sandbox_id"`
	IndexInFleet         int      `json:"index_in_fleet"`
	APIAckMs             float64  `json:"api_ack_ms"`
	APISucceeded         bool     `json:"api_succeeded"`
	DataplaneObserved    bool     `json:"dataplane_observed"`
	RevokeLeaked         bool     `json:"revoke_leaked,omitempty"`
	DataplaneEffectiveMs *float64 `json:"dataplane_effective_ms,omitempty"`
	PostAckDeltaMs       *float64 `json:"post_ack_delta_ms,omitempty"`
	TotalHits            int      `json:"total_hits,omitempty"`
}

// EgressUpdateWaveSummary records a concurrent N-sandbox NetworkPolicy or CredentialVault update wave.
type EgressUpdateWaveSummary struct {
	WaveName             string                       `json:"wave_name"`
	TargetCount          int                          `json:"target_count"`
	Concurrency          int                          `json:"concurrency"`
	Succeeded            int                          `json:"succeeded"`
	Failed               int                          `json:"failed"`
	FailureRate          float64                      `json:"failure_rate"`
	WaveWallMs           float64                      `json:"wave_wall_ms"`
	ThroughputRPS        float64                      `json:"throughput_rps,omitempty"`
	APIAck               *report.LatencyDist          `json:"api_ack,omitempty"`
	Errors               map[string]int               `json:"errors,omitempty"`
	DataplaneMode        string                       `json:"dataplane_mode,omitempty"` // allow | secret_cutover | revoke | disabled
	DataplaneVerified    int                          `json:"dataplane_verified,omitempty"`
	DataplaneProbed      int                          `json:"dataplane_probed,omitempty"`
	EffectiveWindowMaxMs *float64                     `json:"effective_window_max_ms,omitempty"`
	PostAckDeltaMaxMs    *float64                     `json:"post_ack_delta_max_ms,omitempty"`
	Probes               []EgressDataplaneProbeSample `json:"probes,omitempty"`
	Load                 *EgressPhaseLoad             `json:"load,omitempty"`
}

// EgressCombinedWaveSummary records a simultaneous 2N (NetworkPolicy + CredentialVault) update wave.
type EgressCombinedWaveSummary struct {
	TargetCount          int                          `json:"target_count"`
	TotalRequests        int                          `json:"total_requests"`
	WaveWallMs           float64                      `json:"wave_wall_ms"`
	ThroughputRPS        float64                      `json:"throughput_rps,omitempty"`
	PolicySucceeded      int                          `json:"policy_succeeded"`
	PolicyFailed         int                          `json:"policy_failed"`
	PolicyAPIAck         *report.LatencyDist          `json:"policy_api_ack,omitempty"`
	VaultSucceeded       int                          `json:"vault_succeeded"`
	VaultFailed          int                          `json:"vault_failed"`
	VaultAPIAck          *report.LatencyDist          `json:"vault_api_ack,omitempty"`
	Errors               map[string]int               `json:"errors,omitempty"`
	DataplaneVerified    int                          `json:"dataplane_verified,omitempty"`
	DataplaneProbed      int                          `json:"dataplane_probed,omitempty"`
	EffectiveWindowMaxMs *float64                     `json:"effective_window_max_ms,omitempty"`
	PostAckDeltaMaxMs    *float64                     `json:"post_ack_delta_max_ms,omitempty"`
	Probes               []EgressDataplaneProbeSample `json:"probes,omitempty"`
	Load                 *EgressPhaseLoad             `json:"load,omitempty"`
}

// EgressScaleStepResult records all measurements at a single live-sandbox tier N on one Fastlet/Egress.
type EgressScaleStepResult struct {
	TargetCount          int                         `json:"target_count"`
	RequestedDelta       int                         `json:"requested_delta"`
	BatchSucceeded       int                         `json:"batch_succeeded"`
	BatchFailed          int                         `json:"batch_failed"`
	BatchFailureRate     float64                     `json:"batch_failure_rate"`
	LiveSandboxes        int                         `json:"live_sandboxes"`
	RampDurationSeconds  float64                     `json:"ramp_duration_seconds"`
	SingleFastletPinned  bool                        `json:"single_fastlet_pinned"`
	ActiveFastletPods    int                         `json:"active_fastlet_pods,omitempty"`
	DistinctNodes        []string                    `json:"distinct_nodes,omitempty"`
	StoppedEarly         bool                        `json:"stopped_early,omitempty"`
	SteadyStateTelemetry *EgressPodTelemetrySnapshot `json:"steady_state_telemetry,omitempty"`
	MarginalPlusOne      *EgressMarginalProbeSummary `json:"marginal_plus_one,omitempty"`
	PolicyAllowWave      *EgressUpdateWaveSummary    `json:"policy_allow_wave,omitempty"`
	VaultCreateWave      *EgressUpdateWaveSummary    `json:"vault_create_wave,omitempty"`
	VaultPatchWave       *EgressUpdateWaveSummary    `json:"vault_patch_wave,omitempty"`
	CombinedUpdateWave   *EgressCombinedWaveSummary  `json:"combined_update_wave,omitempty"`
	PolicyRevokeWave     *EgressUpdateWaveSummary    `json:"policy_revoke_wave,omitempty"`
}

// EgressScaleSuite measures single-Fastlet/Egress marginal +1 sandbox behavior,
// concurrent NetworkPolicy & Credential Vault update windows, and egress/fastlet load
// across configurable live-sandbox tiers (default 32, 128, 512, 999).
type EgressScaleSuite struct {
	cfg suiteConfig
}

// NewEgressScaleSuite constructs the opt-in egress-scale suite.
func NewEgressScaleSuite(opts ...SuiteOption) *EgressScaleSuite {
	s := &EgressScaleSuite{}
	for _, opt := range opts {
		opt(&s.cfg)
	}
	return s
}

func (s *EgressScaleSuite) Name() string { return "egress-scale" }

func (s *EgressScaleSuite) Description() string {
	return "Single-Fastlet/Egress scale benchmark at 32/128/512/999 sandboxes: +1 create probe, concurrent NetworkPolicy & Credential Vault update enforcement windows, and egress/fastlet load"
}

func (s *EgressScaleSuite) SupportedRuntimes() []string { return nil }

// OptIn excludes egress-scale from `--suite all` because it temporarily isolates
// non-target nodes to pin up to 1,000 live sandboxes onto a single Fastlet/Egress Pod.
func (s *EgressScaleSuite) OptIn() bool { return true }

type egressActiveSandbox struct {
	id        string
	epURL     string
	epHeaders map[string]string
	hasVault  bool
	fleetIdx  int
}

// egressEchoServer runs in-process inside the Runner Pod so wave start, API ACK, and
// in-guest HTTP/MITM dataplane hits share the exact same monotonic clock (zero skew).
type egressEchoServer struct {
	srv      *http.Server
	listener net.Listener

	mu   sync.Mutex
	hits map[string]map[string]*egressEchoTrack // wave -> sandboxID -> track
}

type egressEchoTrack struct {
	firstHit  time.Time
	lastHit   time.Time
	totalHits int
}

func startEgressEchoServer(port int) (*egressEchoServer, error) {
	if port <= 0 {
		port = defaultEgressScaleEchoListenPort
	}
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return nil, err
	}
	es := &egressEchoServer{
		listener: ln,
		hits:     make(map[string]map[string]*egressEchoTrack),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/echo", es.handleEcho)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	es.srv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		_ = es.srv.Serve(ln)
	}()
	return es, nil
}

func (e *egressEchoServer) Close() {
	if e == nil || e.srv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = e.srv.Shutdown(ctx)
}

func (e *egressEchoServer) handleEcho(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	wave := r.URL.Query().Get("wave")
	sbx := r.URL.Query().Get("sbx")

	if wave != "" && sbx != "" {
		e.mu.Lock()
		bySbx, ok := e.hits[wave]
		if !ok {
			bySbx = make(map[string]*egressEchoTrack)
			e.hits[wave] = bySbx
		}
		tr, ok := bySbx[sbx]
		if !ok {
			tr = &egressEchoTrack{firstHit: now}
			bySbx[sbx] = tr
		}
		tr.lastHit = now
		tr.totalHits++
		e.mu.Unlock()
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Connection", "close")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":            true,
		"authorization": r.Header.Get("Authorization"),
	})
}

func (e *egressEchoServer) snapshotWaveTrack(wave, sbx string) (firstHit, lastHit time.Time, total int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	bySbx := e.hits[wave]
	if bySbx == nil || bySbx[sbx] == nil {
		return time.Time{}, time.Time{}, 0
	}
	tr := bySbx[sbx]
	return tr.firstHit, tr.lastHit, tr.totalHits
}

func resolveEgressScaleSpec(rc RunContext) profile.EgressScaleSuiteSpec {
	spec := profile.EgressScaleSuiteSpec{
		Steps:                     []int{32, 128, 512, 999},
		BatchCreateConcurrency:    defaultEgressScaleBatchConcurrency,
		MaxBatchFailureRate:       defaultEgressScaleMaxFailureRate,
		MarginalProbeCount:        defaultEgressScaleMarginalProbes,
		EnforcementProbeCount:     defaultEgressScaleEnforceProbes,
		EnforcementPollIntervalMs: defaultEgressScaleEnforcePollMs,
		EnforcementTimeoutSeconds: defaultEgressScaleEnforceTimeoutS,
		EchoListenPort:            defaultEgressScaleEchoListenPort,
		ReadinessPollMs:           10,
		SandboxTimeoutSeconds:     defaultEgressScaleSandboxTimeoutS,
	}
	if rc.Profile != nil && rc.Profile.Suites.EgressScale != nil {
		in := rc.Profile.Suites.EgressScale
		if len(in.Steps) > 0 {
			spec.Steps = append([]int(nil), in.Steps...)
		}
		if in.BatchCreateConcurrency > 0 {
			spec.BatchCreateConcurrency = in.BatchCreateConcurrency
		}
		if in.MaxBatchFailureRate > 0 {
			spec.MaxBatchFailureRate = in.MaxBatchFailureRate
		}
		if in.MarginalProbeCount > 0 {
			spec.MarginalProbeCount = in.MarginalProbeCount
		}
		if in.UpdateWaveConcurrency > 0 {
			spec.UpdateWaveConcurrency = in.UpdateWaveConcurrency
		}
		if in.EnforcementProbeCount > 0 {
			spec.EnforcementProbeCount = in.EnforcementProbeCount
		}
		if in.EnforcementPollIntervalMs > 0 {
			spec.EnforcementPollIntervalMs = in.EnforcementPollIntervalMs
		}
		if in.EnforcementTimeoutSeconds > 0 {
			spec.EnforcementTimeoutSeconds = in.EnforcementTimeoutSeconds
		}
		if strings.TrimSpace(in.EchoServiceHost) != "" {
			spec.EchoServiceHost = strings.TrimSpace(in.EchoServiceHost)
		}
		if in.EchoListenPort > 0 {
			spec.EchoListenPort = in.EchoListenPort
		}
		if in.ReadinessPollMs > 0 {
			spec.ReadinessPollMs = in.ReadinessPollMs
		}
		if in.SandboxTimeoutSeconds > 0 {
			spec.SandboxTimeoutSeconds = in.SandboxTimeoutSeconds
		}
		spec.SkipSingleNodeIsolation = in.SkipSingleNodeIsolation
	}
	return spec
}

func newWaveLifecycleClient(rc RunContext) *opensandbox.LifecycleClient {
	cfg := rc.SDKConfig
	baseURL := cfg.GetBaseURL() + "/" + opensandbox.APIVersion
	httpClient := &http.Client{
		Timeout: defaultEgressScaleWaveHTTPTimeout,
		Transport: &http.Transport{
			MaxIdleConns:        2048,
			MaxIdleConnsPerHost: 2048,
			MaxConnsPerHost:     0,
			IdleConnTimeout:     120 * time.Second,
		},
	}
	opts := []opensandbox.Option{
		opensandbox.WithHTTPClient(httpClient),
		opensandbox.WithTimeout(defaultEgressScaleWaveHTTPTimeout),
	}
	if cfg.AuthHeader != "" {
		opts = append(opts, opensandbox.WithAuthHeader(cfg.AuthHeader))
	}
	if len(cfg.Headers) > 0 {
		opts = append(opts, opensandbox.WithHeaders(cfg.Headers))
	}
	return opensandbox.NewLifecycleClientWithCache(baseURL, cfg.GetAPIKey(), nil, opts...)
}

func (s *EgressScaleSuite) Run(ctx context.Context, rc RunContext) (*report.SuiteResult, []OperationSample, error) {
	startedAt := time.Now().UTC()
	hooks := resolveHooks(ctx, s.cfg)
	spec := resolveEgressScaleSpec(rc)

	echoHost := strings.TrimSpace(spec.EchoServiceHost)
	if echoHost == "" {
		echoHost = strings.TrimSpace(hooks.EgressEchoHost)
	}
	dataplaneEchoEnabled := echoHost != ""
	var echoSrv *egressEchoServer
	if dataplaneEchoEnabled {
		srv, err := startEgressEchoServer(spec.EchoListenPort)
		if err != nil {
			if rc.Logger != nil {
				rc.Logger.Warn("failed to start in-process egress echo server; falling back to API-only enforcement measurement", "port", spec.EchoListenPort, "error", err)
			}
			dataplaneEchoEnabled = false
		} else {
			echoSrv = srv
			defer echoSrv.Close()
		}
	}
	policyTargetHost := echoHost
	if policyTargetHost == "" {
		policyTargetHost = defaultEgressScaleSyntheticHost
	}

	client := newScaleClient(rc)
	waveLC := newWaveLifecycleClient(rc)
	rec := newScaleRecorder()

	// Pin to a single Fastlet/Egress Pod by isolating all other Fastlet nodes (restored on defer).
	var (
		targetPod     FastletPodRef
		isolatedNodes []string
		restoreFns    []func(context.Context) error
	)
	defer func() {
		for _, fn := range restoreFns {
			restoreCtx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			if rErr := fn(restoreCtx); rErr != nil && rc.Logger != nil {
				rc.Logger.Warn("egress-scale failed to restore isolated node", "error", rErr)
			}
			cancel()
		}
	}()

	if hooks.EgressScaleTelemetry != nil {
		pods, listErr := hooks.EgressScaleTelemetry.ListFastletPods(ctx)
		if listErr != nil && rc.Logger != nil {
			rc.Logger.Warn("egress-scale failed to list fastlet pods", "error", listErr)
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
					return nil, nil, fmt.Errorf("egress-scale requires a single Ready Fastlet pod on target node %q, found %d (%s); enable pool podAntiAffinity or scale down co-located Fastlets (or set skipSingleNodeIsolation: true)", targetPod.NodeName, len(allTargetPods), strings.Join(allTargetPods, ", "))
				}
				if len(otherNodeNames) > 0 {
					if hooks.NodeIsolator == nil {
						return nil, nil, fmt.Errorf("egress-scale found Ready Fastlets on %d nodes (%d non-target) but NodeIsolator hook is unavailable; cannot enforce single-Fastlet placement", len(otherNodeNames)+1, len(otherNodeNames))
					}
					for _, nodeName := range otherNodeNames {
						if rc.Logger != nil {
							rc.Logger.Info("egress-scale isolating non-target fastlet node for single-fastlet test", "isolatedNode", nodeName, "targetNode", targetPod.NodeName)
						}
						restore, isoErr := hooks.NodeIsolator.IsolateNodeFastlets(ctx, nodeName)
						if isoErr != nil {
							return nil, nil, fmt.Errorf("isolate non-target node %q: %w", nodeName, isoErr)
						}
						isolatedNodes = append(isolatedNodes, nodeName)
						restoreFns = append(restoreFns, restore)
					}
					// Wait for isolated Fastlets to disappear from Ready pods and for FastPath registry eviction.
					evictDeadline := time.Now().Add(15 * time.Second)
					minEvictWait := time.Now().Add(3 * time.Second)
					for {
						postPods, postErr := hooks.EgressScaleTelemetry.ListFastletPods(ctx)
						if postErr == nil && len(postPods) == 1 && postPods[0].PodName == targetPod.PodName && !time.Now().Before(minEvictWait) {
							break
						}
						if time.Now().After(evictDeadline) {
							var names []string
							for _, pp := range postPods {
								names = append(names, fmt.Sprintf("%s@%s", pp.PodName, pp.NodeName))
							}
							if postErr != nil {
								return nil, nil, fmt.Errorf("verify single-Fastlet isolation after isolating %v: %w", isolatedNodes, postErr)
							}
							return nil, nil, fmt.Errorf("single-Fastlet isolation did not converge to %s@%s; remaining Ready Fastlet pods: [%s]", targetPod.PodName, targetPod.NodeName, strings.Join(names, ", "))
						}
						select {
						case <-ctx.Done():
							return nil, nil, ctx.Err()
						case <-time.After(500 * time.Millisecond):
						}
					}
				}
			}
		}
	}

	snapshotPod := func(snapCtx context.Context) *EgressPodTelemetrySnapshot {
		if hooks.EgressScaleTelemetry == nil || targetPod.PodName == "" {
			return nil
		}
		sCtx, cancel := context.WithTimeout(snapCtx, 20*time.Second)
		defer cancel()
		snap, err := hooks.EgressScaleTelemetry.SnapshotPod(sCtx, targetPod.Namespace, targetPod.PodName)
		if err != nil && rc.Logger != nil {
			rc.Logger.Warn("egress-scale pod snapshot warning", "pod", targetPod.PodName, "error", err)
		}
		return snap
	}

	baselineTelemetry := snapshotPod(ctx)

	var (
		activeMu sync.Mutex
		active   []egressActiveSandbox
		residual []egressActiveSandbox
	)
	trackResidual := func(id string) {
		if id == "" {
			return
		}
		activeMu.Lock()
		residual = append(residual, egressActiveSandbox{id: id})
		activeMu.Unlock()
	}
	// Always delete every created sandbox (including failed-delete residuals) before restoring isolated nodes and running LeakAudit.
	defer func() {
		activeMu.Lock()
		toDelete := make([]egressActiveSandbox, 0, len(active)+len(residual))
		toDelete = append(toDelete, active...)
		toDelete = append(toDelete, residual...)
		activeMu.Unlock()
		deleteEgressSandboxesBestEffort(waveLC, toDelete, 32, rc.Logger)
		if hooks.ActiveSandboxReporter != nil {
			hooks.ActiveSandboxReporter(0)
		}
	}()

	pollInterval := time.Duration(spec.ReadinessPollMs) * time.Millisecond
	if pollInterval <= 0 {
		pollInterval = scaleDefaultPollInterval
	}

	stepResults := make([]EgressScaleStepResult, 0, len(spec.Steps))
	var (
		peakActive   int
		earlyStopped bool
		stopReason   string
	)

	for _, stepTarget := range spec.Steps {
		if err := ctx.Err(); err != nil {
			earlyStopped = true
			stopReason = fmt.Sprintf("context ended before step %d: %v", stepTarget, err)
			break
		}

		if rc.Logger != nil {
			rc.Logger.Info("egress-scale starting tier", "targetSandboxes", stepTarget, "targetPod", targetPod.PodName, "targetNode", targetPod.NodeName)
		}

		// 1. Ramp fleet from current live count up to stepTarget with baseline NetworkPolicy (deny echoHost).
		rampStart := time.Now()
		activeMu.Lock()
		currentLive := len(active)
		activeMu.Unlock()

		delta := stepTarget - currentLive
		if delta < 0 {
			delta = 0
		}

		var batchSucceeded, batchFailed atomic.Int64
		if delta > 0 {
			sem := make(chan struct{}, spec.BatchCreateConcurrency)
			var wg sync.WaitGroup
			opName := fmt.Sprintf("egress_scale_ramp_create_%d", stepTarget)

			for i := 0; i < delta; i++ {
				if ctx.Err() != nil {
					batchFailed.Add(1)
					continue
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					sem <- struct{}{}
					defer func() { <-sem }()

					if ctx.Err() != nil {
						batchFailed.Add(1)
						return
					}

					req := buildEgressBaselineCreateRequest(rc.Profile, spec.SandboxTimeoutSeconds)
					t0 := time.Now()
					createCtx, createCancel := context.WithTimeout(context.Background(), scaleDefaultReadyTimeout)
					info, err := client.lifecycle.CreateSandbox(createCtx, req)
					createCancel()
					ackMs := scaleElapsedMs(t0)
					if err != nil {
						batchFailed.Add(1)
						rec.recordOp(OperationSample{
							Operation:  opName,
							LatencyMs:  ackMs,
							Status:     "error",
							ErrorCode:  scaleErrorCode(err),
							StderrHead: scaleErrorStderrHead(err, 200),
						})
						return
					}

					readyCtx, cancel := context.WithTimeout(ctx, scaleDefaultReadyTimeout)
					epURL, epHeaders, resolveAt, err := client.waitSandboxRunningAndPingTimed(readyCtx, info.ID, pollInterval)
					cancel()
					pingMs := scaleElapsedMs(t0)
					if err != nil {
						if delErr := deleteEgressSandboxChecked(waveLC, info.ID); delErr != nil {
							trackResidual(info.ID)
						}
						batchFailed.Add(1)
						rec.recordOp(OperationSample{
							Operation:  opName,
							SandboxID:  info.ID,
							LatencyMs:  pingMs,
							Status:     "error",
							AckState:   string(info.Status.State),
							ErrorCode:  scaleErrorCode(err),
							StderrHead: scaleErrorStderrHead(err, 200),
						})
						return
					}

					rec.addLatency("t_api_ack", ackMs)
					if !resolveAt.IsZero() {
						rec.addLatency("t_endpoint_resolve", float64(resolveAt.Sub(t0).Microseconds())/1000.0)
					}
					rec.addLatency("t_first_ping", pingMs)
					rec.recordOp(OperationSample{
						Operation: opName,
						SandboxID: info.ID,
						LatencyMs: pingMs,
						Status:    "ok",
						AckState:  string(info.Status.State),
					})

					activeMu.Lock()
					idx := len(active)
					active = append(active, egressActiveSandbox{
						id:        info.ID,
						epURL:     epURL,
						epHeaders: epHeaders,
						fleetIdx:  idx,
					})
					activeMu.Unlock()
					batchSucceeded.Add(1)
				}()
			}
			wg.Wait()
		}

		activeMu.Lock()
		liveSnapshot := append([]egressActiveSandbox(nil), active...)
		activeMu.Unlock()
		if len(liveSnapshot) > peakActive {
			peakActive = len(liveSnapshot)
		}
		if hooks.ActiveSandboxReporter != nil {
			hooks.ActiveSandboxReporter(len(liveSnapshot))
		}

		succ := int(batchSucceeded.Load())
		fail := int(batchFailed.Load())
		var failRate float64
		if delta > 0 {
			failRate = float64(fail) / float64(delta)
		}

		distinctNodes := resolveEgressDistinctNodes(ctx, hooks.NodeResolver, liveSnapshot)
		activeFastletPods := 0
		singlePodMatchesTarget := targetPod.PodName != ""
		if hooks.EgressScaleTelemetry != nil {
			if curPods, listErr := hooks.EgressScaleTelemetry.ListFastletPods(ctx); listErr == nil {
				activeFastletPods = len(curPods)
				singlePodMatchesTarget = len(curPods) == 1 && (targetPod.PodName == "" || curPods[0].PodName == targetPod.PodName)
			}
		}
		nodeMatchesTarget := (len(distinctNodes) == 1 && (targetPod.NodeName == "" || distinctNodes[0] == targetPod.NodeName)) ||
			(len(distinctNodes) == 0 && targetPod.NodeName != "")
		singlePinned := nodeMatchesTarget && singlePodMatchesTarget

		stepRes := EgressScaleStepResult{
			TargetCount:          stepTarget,
			RequestedDelta:       delta,
			BatchSucceeded:       succ,
			BatchFailed:          fail,
			BatchFailureRate:     failRate,
			LiveSandboxes:        len(liveSnapshot),
			RampDurationSeconds:  time.Since(rampStart).Seconds(),
			SingleFastletPinned:  singlePinned,
			ActiveFastletPods:    activeFastletPods,
			DistinctNodes:        distinctNodes,
			SteadyStateTelemetry: snapshotPod(ctx),
		}

		if delta > 0 && failRate > spec.MaxBatchFailureRate {
			stepRes.StoppedEarly = true
			earlyStopped = true
			stopReason = fmt.Sprintf("step %d ramp failure rate %.2f%% exceeded threshold %.2f%% (%d/%d failed)",
				stepTarget, failRate*100.0, spec.MaxBatchFailureRate*100.0, fail, delta)
			stepResults = append(stepResults, stepRes)
			break
		}

		if len(liveSnapshot) == 0 {
			stepResults = append(stepResults, stepRes)
			continue
		}

		// 2. Phase A: Marginal +1 sandbox create/delete probes at N live sandboxes.
		stepRes.MarginalPlusOne = s.runMarginalPlusOneProbes(ctx, rc, client, waveLC, hooks, rec, targetPod, stepTarget, len(liveSnapshot), spec, pollInterval, snapshotPod, trackResidual)

		// Select evenly-spaced probe sandboxes (including index 0 and N-1) for in-guest dataplane enforcement checks.
		probeSandboxes := pickEgressProbeSandboxes(liveSnapshot, spec.EnforcementProbeCount)

		// 3. Phase B: Concurrent NetworkPolicy Allow Wave across ALL N sandboxes (deny -> allow echoHost).
		waveConc := spec.UpdateWaveConcurrency
		if waveConc <= 0 || waveConc > len(liveSnapshot) {
			waveConc = len(liveSnapshot)
		}
		stepRes.PolicyAllowWave = s.runPolicyAllowWave(ctx, rc.Logger, client, waveLC, rec, echoSrv, dataplaneEchoEnabled, policyTargetHost, liveSnapshot, probeSandboxes, stepTarget, waveConc, spec, snapshotPod)

		// 4a. Ensure all N sandboxes have an initial Credential Vault (POST for newly ramped sandboxes).
		var needVault []egressActiveSandbox
		for _, sbx := range liveSnapshot {
			if !sbx.hasVault {
				needVault = append(needVault, sbx)
			}
		}
		if len(needVault) > 0 {
			createConc := spec.UpdateWaveConcurrency
			if createConc <= 0 || createConc > len(needVault) {
				createConc = len(needVault)
			}
			vcWave, createdIDs := s.runVaultCreateWave(ctx, waveLC, rec, policyTargetHost, needVault, stepTarget, createConc, snapshotPod)
			stepRes.VaultCreateWave = vcWave
			activeMu.Lock()
			for i := range active {
				if createdIDs[active[i].id] {
					active[i].hasVault = true
				}
			}
			liveSnapshot = append([]egressActiveSandbox(nil), active...)
			activeMu.Unlock()
			probeSandboxes = pickEgressProbeSandboxes(liveSnapshot, spec.EnforcementProbeCount)
		}

		// 4b. Phase C: Concurrent Credential Vault PATCH Wave across ALL N sandboxes simultaneously (secret rotation v1 -> v2).
		stepRes.VaultPatchWave = s.runVaultPatchWave(ctx, waveLC, rec, liveSnapshot, stepTarget, waveConc, snapshotPod)

		// 5. Phase D: Combined Simultaneous NetworkPolicy + CredentialVault Update Wave (2N concurrent ops).
		stepRes.CombinedUpdateWave = s.runCombinedUpdateWave(ctx, waveLC, rec, liveSnapshot, stepTarget, waveConc, snapshotPod)

		// 6. Phase E: Concurrent NetworkPolicy Revoke Wave across ALL N sandboxes (allow -> deny echoHost).
		stepRes.PolicyRevokeWave = s.runPolicyRevokeWave(ctx, rc.Logger, client, waveLC, rec, echoSrv, dataplaneEchoEnabled, policyTargetHost, liveSnapshot, probeSandboxes, stepTarget, waveConc, spec, snapshotPod)

		stepResults = append(stepResults, stepRes)
	}

	durationSec := time.Since(startedAt).Seconds()
	latencies := make(map[string]report.LatencyDist, len(rec.latencies))
	for k, vals := range rec.latencies {
		if len(vals) > 0 {
			latencies[k] = report.ComputeLatencyDist(vals)
		}
	}

	requireSingleFastlet := !spec.SkipSingleNodeIsolation && targetPod.PodName != ""
	failureReasons := evaluateEgressScaleFailures(stepResults, spec.MaxBatchFailureRate, requireSingleFastlet)
	status := "passed"
	if rec.totalOps == 0 || earlyStopped || ctx.Err() != nil || len(failureReasons) > 0 {
		status = "failed"
	}

	var throughput float64
	if durationSec > 0 && rec.succeededOps > 0 {
		throughput = float64(rec.succeededOps) / durationSec
	}

	extra := map[string]any{
		"tiers":                    stepResults,
		"peak_active_sandboxes":    peakActive,
		"early_stopped":            earlyStopped,
		"target_node":              targetPod.NodeName,
		"target_fastlet_pod":       targetPod.PodName,
		"isolated_nodes":           isolatedNodes,
		"dataplane_echo_enabled":   dataplaneEchoEnabled,
		"policy_target_host":       policyTargetHost,
		"marginal_probe_count":     spec.MarginalProbeCount,
		"enforcement_probe_count":  spec.EnforcementProbeCount,
		"batch_create_concurrency": spec.BatchCreateConcurrency,
		"update_wave_concurrency":  spec.UpdateWaveConcurrency,
	}
	if stopReason != "" {
		extra["stop_reason"] = stopReason
	}
	if len(failureReasons) > 0 {
		extra["failure_reasons"] = failureReasons
	}
	if baselineTelemetry != nil {
		extra["baseline_telemetry"] = baselineTelemetry
	}

	res := &report.SuiteResult{
		Name:               s.Name(),
		Status:             status,
		StartedAt:          startedAt,
		DurationSeconds:    durationSec,
		ThroughputRPS:      throughput,
		TotalOps:           rec.totalOps,
		SucceededOps:       rec.succeededOps,
		FailedOps:          rec.failedOps,
		PendingFallbackOps: rec.pendingFallback,
		Errors:             rec.errors,
		Latencies:          latencies,
		Extra:              extra,
	}
	if len(rec.errorsByOp) > 0 {
		res.ErrorsByOperation = rec.errorsByOp
	}
	if len(rec.errorSamples) > 0 {
		res.ErrorSamples = rec.errorSamples
	}
	return res, rec.samples, nil
}

func buildEgressBaselineCreateRequest(prof *profile.BenchmarkProfile, timeoutSec int) opensandbox.CreateSandboxRequest {
	req := scaleBuildBaseCreateRequest(prof, timeoutSec, nil)
	req.NetworkPolicy = &opensandbox.NetworkPolicy{
		DefaultAction: "deny",
		Egress: []opensandbox.NetworkRule{
			{Action: "allow", Target: "base-allow.bench.invalid"},
		},
	}
	return req
}

func (s *EgressScaleSuite) runMarginalPlusOneProbes(
	ctx context.Context,
	rc RunContext,
	client *scaleClient,
	waveLC *opensandbox.LifecycleClient,
	hooks BenchHooks,
	rec *scaleRecorder,
	targetPod FastletPodRef,
	stepTarget int,
	liveCount int,
	spec profile.EgressScaleSuiteSpec,
	pollInterval time.Duration,
	snapshotPod func(context.Context) *EgressPodTelemetrySnapshot,
	trackResidual func(string),
) *EgressMarginalProbeSummary {
	summary := &EgressMarginalProbeSummary{
		BaseSandboxes:   liveCount,
		ProbesAttempted: spec.MarginalProbeCount,
	}
	if spec.MarginalProbeCount <= 0 {
		return summary
	}

	beforeSnap := snapshotPod(ctx)
	logSince := time.Now().UTC()

	var ackVals, resolveVals, pingVals, delVals []float64
	opName := fmt.Sprintf("egress_scale_plus1_%d", stepTarget)

	for i := 0; i < spec.MarginalProbeCount; i++ {
		if ctx.Err() != nil {
			summary.ProbesFailed++
			continue
		}
		req := buildEgressBaselineCreateRequest(rc.Profile, spec.SandboxTimeoutSeconds)
		t0 := time.Now()
		createCtx, createCancel := context.WithTimeout(context.Background(), scaleDefaultReadyTimeout)
		info, err := client.lifecycle.CreateSandbox(createCtx, req)
		createCancel()
		ackMs := scaleElapsedMs(t0)
		if err != nil {
			summary.ProbesFailed++
			rec.recordOp(OperationSample{
				Operation:  opName,
				LatencyMs:  ackMs,
				Status:     "error",
				ErrorCode:  scaleErrorCode(err),
				StderrHead: scaleErrorStderrHead(err, 200),
			})
			continue
		}

		readyCtx, cancel := context.WithTimeout(ctx, scaleDefaultReadyTimeout)
		_, _, resolveAt, err := client.waitSandboxRunningAndPingTimed(readyCtx, info.ID, pollInterval)
		cancel()
		pingMs := scaleElapsedMs(t0)

		delStart := time.Now()
		delErr := deleteEgressSandboxChecked(waveLC, info.ID)
		delMs := scaleElapsedMs(delStart)
		if delErr != nil {
			if trackResidual != nil {
				trackResidual(info.ID)
			}
			if rc.Logger != nil {
				rc.Logger.Warn("egress-scale marginal +1 probe delete failed; retained for deferred cleanup", "sandboxId", info.ID, "error", delErr)
			}
		}

		if err != nil {
			summary.ProbesFailed++
			rec.recordOp(OperationSample{
				Operation:  opName,
				SandboxID:  info.ID,
				LatencyMs:  pingMs,
				Status:     "error",
				AckState:   string(info.Status.State),
				ErrorCode:  scaleErrorCode(err),
				StderrHead: scaleErrorStderrHead(err, 200),
			})
			continue
		}
		if delErr != nil {
			summary.ProbesFailed++
			rec.recordOp(OperationSample{
				Operation:  opName + "_delete",
				SandboxID:  info.ID,
				LatencyMs:  delMs,
				Status:     "error",
				AckState:   string(info.Status.State),
				ErrorCode:  scaleErrorCode(delErr),
				StderrHead: scaleErrorStderrHead(delErr, 200),
			})
			continue
		}

		summary.ProbesSucceeded++
		ackVals = append(ackVals, ackMs)
		if !resolveAt.IsZero() {
			resolveVals = append(resolveVals, float64(resolveAt.Sub(t0).Microseconds())/1000.0)
		}
		pingVals = append(pingVals, pingMs)
		delVals = append(delVals, delMs)

		rec.addLatency(fmt.Sprintf("plus1_n%d_api_ack", stepTarget), ackMs)
		rec.addLatency(fmt.Sprintf("plus1_n%d_first_ping", stepTarget), pingMs)
		rec.recordOp(OperationSample{
			Operation: opName,
			SandboxID: info.ID,
			LatencyMs: pingMs,
			Status:    "ok",
			AckState:  string(info.Status.State),
		})

		// Brief pause so slot teardown settles before next +1 probe (important at N=999/1000).
		select {
		case <-ctx.Done():
		case <-time.After(300 * time.Millisecond):
		}
	}

	afterSnap := snapshotPod(ctx)
	summary.Load = computeEgressPhaseLoad(beforeSnap, afterSnap)

	if len(ackVals) > 0 {
		d := report.ComputeLatencyDist(ackVals)
		summary.APIAck = &d
	}
	if len(resolveVals) > 0 {
		d := report.ComputeLatencyDist(resolveVals)
		summary.EndpointResolve = &d
	}
	if len(pingVals) > 0 {
		d := report.ComputeLatencyDist(pingVals)
		summary.FirstPing = &d
	}
	if len(delVals) > 0 {
		d := report.ComputeLatencyDist(delVals)
		summary.Delete = &d
	}

	if hooks.EgressScaleTelemetry != nil && targetPod.PodName != "" {
		logCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		entries, logErr := hooks.EgressScaleTelemetry.ReadDenyFirstLogs(logCtx, targetPod.Namespace, targetPod.PodName, logSince)
		cancel()
		if logErr == nil && len(entries) > 0 {
			// Take up to the last ProbesSucceeded entries corresponding to these +1 probes.
			if summary.ProbesSucceeded > 0 && len(entries) > summary.ProbesSucceeded {
				entries = entries[len(entries)-summary.ProbesSucceeded:]
			}
			var tot, df, dns, mitm []float64
			for _, e := range entries {
				tot = append(tot, e.TotalMs)
				df = append(df, e.DenyFirstMs)
				dns = append(dns, e.DNSRedirectMs)
				mitm = append(mitm, e.MitmMs)
			}
			summary.EgressLogMatched = len(entries)
			if len(tot) > 0 {
				d := report.ComputeLatencyDist(tot)
				summary.EgressOnRegTotal = &d
			}
			if len(df) > 0 {
				d := report.ComputeLatencyDist(df)
				summary.EgressDenyFirst = &d
			}
			if len(dns) > 0 {
				d := report.ComputeLatencyDist(dns)
				summary.EgressDNSRedirect = &d
			}
			if len(mitm) > 0 {
				d := report.ComputeLatencyDist(mitm)
				summary.EgressMitm = &d
			}
		}
	}

	return summary
}

func (s *EgressScaleSuite) runPolicyAllowWave(
	ctx context.Context,
	logger interface{ Warn(string, ...any) },
	client *scaleClient,
	waveLC *opensandbox.LifecycleClient,
	rec *scaleRecorder,
	echoSrv *egressEchoServer,
	echoEnabled bool,
	targetHost string,
	live []egressActiveSandbox,
	probes []egressActiveSandbox,
	stepTarget int,
	concurrency int,
	spec profile.EgressScaleSuiteSpec,
	snapshotPod func(context.Context) *EgressPodTelemetrySnapshot,
) *EgressUpdateWaveSummary {
	waveKey := fmt.Sprintf("np_allow_%d", stepTarget)
	opName := fmt.Sprintf("egress_scale_policy_allow_%d", stepTarget)

	var probeGroup *guestEchoProbeGroup
	if echoEnabled && echoSrv != nil && len(probes) > 0 {
		probeGroup = startGuestEchoProbes(ctx, client, probes, targetHost, waveKey, spec.EnforcementPollIntervalMs, spec.EnforcementTimeoutSeconds, logger)
		defer probeGroup.Stop()
		select {
		case <-ctx.Done():
		case <-time.After(1200 * time.Millisecond):
		}
	}

	beforeSnap := snapshotPod(ctx)
	waveStart := time.Now()

	rules := []opensandbox.NetworkRule{
		{Action: "allow", Target: targetHost},
		{Action: "allow", Target: fmt.Sprintf("wave-n%d-allow.bench.invalid", stepTarget)},
	}

	ackTimes, ackLatencies, succeeded, failed, errCounts := runConcurrentSandboxWave(ctx, live, concurrency, func(callCtx context.Context, sbx egressActiveSandbox) error {
		_, err := waveLC.PatchNetworkPolicy(callCtx, sbx.id, rules)
		return err
	}, rec, opName)

	waveWallMs := scaleElapsedMs(waveStart)
	afterSnap := snapshotPod(ctx)

	out := buildWaveSummary(waveKey, len(live), concurrency, succeeded, failed, waveWallMs, ackLatencies, errCounts, computeEgressPhaseLoad(beforeSnap, afterSnap))
	addLatencySlice(rec, fmt.Sprintf("policy_allow_n%d_ack", stepTarget), ackLatencies)

	if echoEnabled && echoSrv != nil && len(probes) > 0 {
		out.DataplaneMode = "allow"
		out.DataplaneProbed = len(probes)
		// Wait up to 5s after all API ACKs for remaining probes to observe HTTP 200.
		waitDeadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(waitDeadline) && ctx.Err() == nil {
			allSeen := true
			for _, p := range probes {
				firstHit, _, _ := echoSrv.snapshotWaveTrack(waveKey, p.id)
				if firstHit.IsZero() {
					allSeen = false
					break
				}
			}
			if allSeen {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		probeGroup.Stop()

		var maxEff, maxPostAck float64
		hasEff, hasPost := false, false
		for _, p := range probes {
			ackInfo := ackTimes[p.id]
			firstHit, _, totalHits := echoSrv.snapshotWaveTrack(waveKey, p.id)
			sample := EgressDataplaneProbeSample{
				SandboxID:    p.id,
				IndexInFleet: p.fleetIdx,
				APIAckMs:     ackInfo.ackMs,
				APISucceeded: ackInfo.ok,
				TotalHits:    totalHits,
			}
			if !firstHit.IsZero() {
				sample.DataplaneObserved = true
				out.DataplaneVerified++
				effMs := float64(firstHit.Sub(waveStart).Microseconds()) / 1000.0
				sample.DataplaneEffectiveMs = &effMs
				if !hasEff || effMs > maxEff {
					maxEff = effMs
					hasEff = true
				}
				if ackInfo.ok && !ackInfo.ackAt.IsZero() {
					deltaMs := float64(firstHit.Sub(ackInfo.ackAt).Microseconds()) / 1000.0
					sample.PostAckDeltaMs = &deltaMs
					if !hasPost || deltaMs > maxPostAck {
						maxPostAck = deltaMs
						hasPost = true
					}
				}
			}
			out.Probes = append(out.Probes, sample)
		}
		if hasEff {
			out.EffectiveWindowMaxMs = &maxEff
		}
		if hasPost {
			out.PostAckDeltaMaxMs = &maxPostAck
		}
	} else {
		out.DataplaneMode = "disabled"
		if probeGroup != nil {
			probeGroup.Stop()
		}
	}
	return out
}

func (s *EgressScaleSuite) runVaultCreateWave(
	ctx context.Context,
	waveLC *opensandbox.LifecycleClient,
	rec *scaleRecorder,
	targetHost string,
	targets []egressActiveSandbox,
	stepTarget int,
	concurrency int,
	snapshotPod func(context.Context) *EgressPodTelemetrySnapshot,
) (*EgressUpdateWaveSummary, map[string]bool) {
	waveKey := fmt.Sprintf("vault_create_%d", stepTarget)
	opName := fmt.Sprintf("egress_scale_vault_create_%d", stepTarget)

	beforeSnap := snapshotPod(ctx)
	waveStart := time.Now()

	var (
		mu         sync.Mutex
		createdIDs = make(map[string]bool, len(targets))
	)

	_, ackLatencies, succeeded, failed, errCounts := runConcurrentSandboxWave(ctx, targets, concurrency, func(callCtx context.Context, sbx egressActiveSandbox) error {
		secret := fmt.Sprintf("bench-tok-init-%d", sbx.fleetIdx)
		req := opensandbox.CredentialVaultCreateRequest{
			Credentials: []opensandbox.Credential{
				{
					Name: "bench-token",
					Source: opensandbox.CredentialSource{
						Type:  opensandbox.CredentialSourceInline,
						Value: secret,
					},
				},
			},
			Bindings: []opensandbox.CredentialBinding{
				{
					Name: "bench-echo",
					Match: opensandbox.CredentialMatch{
						Schemes: []opensandbox.CredentialScheme{opensandbox.CredentialSchemeHTTPS},
						Hosts:   []string{targetHost},
						Paths:   []string{"/*"},
					},
					Auth: opensandbox.CredentialAuth{
						Type:       opensandbox.CredentialAuthBearer,
						Credential: "bench-token",
					},
				},
			},
		}
		_, err := waveLC.CreateCredentialVault(callCtx, sbx.id, req)
		if err == nil {
			mu.Lock()
			createdIDs[sbx.id] = true
			mu.Unlock()
		}
		return err
	}, rec, opName)

	waveWallMs := scaleElapsedMs(waveStart)
	afterSnap := snapshotPod(ctx)

	addLatencySlice(rec, fmt.Sprintf("vault_create_n%d_ack", stepTarget), ackLatencies)
	out := buildWaveSummary(waveKey, len(targets), concurrency, succeeded, failed, waveWallMs, ackLatencies, errCounts, computeEgressPhaseLoad(beforeSnap, afterSnap))
	out.DataplaneMode = "sync_proxy_ack"
	return out, createdIDs
}

func (s *EgressScaleSuite) runVaultPatchWave(
	ctx context.Context,
	waveLC *opensandbox.LifecycleClient,
	rec *scaleRecorder,
	live []egressActiveSandbox,
	stepTarget int,
	concurrency int,
	snapshotPod func(context.Context) *EgressPodTelemetrySnapshot,
) *EgressUpdateWaveSummary {
	waveKey := fmt.Sprintf("vault_patch_%d", stepTarget)
	opName := fmt.Sprintf("egress_scale_vault_patch_%d", stepTarget)

	secretFor := func(sbx egressActiveSandbox) string {
		return fmt.Sprintf("bench-tok-rot-n%d-%d", stepTarget, sbx.fleetIdx)
	}

	beforeSnap := snapshotPod(ctx)
	waveStart := time.Now()

	_, ackLatencies, succeeded, failed, errCounts := runConcurrentSandboxWave(ctx, live, concurrency, func(callCtx context.Context, sbx egressActiveSandbox) error {
		req := opensandbox.CredentialVaultPatchRequest{
			Credentials: &opensandbox.CredentialMutationSet{
				Replace: []opensandbox.Credential{
					{
						Name: "bench-token",
						Source: opensandbox.CredentialSource{
							Type:  opensandbox.CredentialSourceInline,
							Value: secretFor(sbx),
						},
					},
				},
			},
		}
		_, err := waveLC.PatchCredentialVault(callCtx, sbx.id, req)
		return err
	}, rec, opName)

	waveWallMs := scaleElapsedMs(waveStart)
	afterSnap := snapshotPod(ctx)

	addLatencySlice(rec, fmt.Sprintf("vault_patch_n%d_ack", stepTarget), ackLatencies)
	out := buildWaveSummary(waveKey, len(live), concurrency, succeeded, failed, waveWallMs, ackLatencies, errCounts, computeEgressPhaseLoad(beforeSnap, afterSnap))
	// In credential-bound mode, egress synchronously awaits mitmproxy installation ACK
	// (awaitVaultWriteACK) before returning HTTP 200; wave_wall_ms is the proxy-confirmed window.
	out.DataplaneMode = "sync_proxy_ack"
	if out.APIAck != nil && out.APIAck.Count > 0 {
		eff := waveWallMs
		out.EffectiveWindowMaxMs = &eff
	}
	return out
}

func (s *EgressScaleSuite) runCombinedUpdateWave(
	ctx context.Context,
	waveLC *opensandbox.LifecycleClient,
	rec *scaleRecorder,
	live []egressActiveSandbox,
	stepTarget int,
	concurrency int,
	snapshotPod func(context.Context) *EgressPodTelemetrySnapshot,
) *EgressCombinedWaveSummary {
	polOpName := fmt.Sprintf("egress_scale_combined_policy_%d", stepTarget)
	vaultOpName := fmt.Sprintf("egress_scale_combined_vault_%d", stepTarget)

	secretFor := func(sbx egressActiveSandbox) string {
		return fmt.Sprintf("bench-tok-comb-n%d-%d", stepTarget, sbx.fleetIdx)
	}

	beforeSnap := snapshotPod(ctx)
	waveStart := time.Now()

	rules := []opensandbox.NetworkRule{
		{Action: "allow", Target: fmt.Sprintf("combined-n%d.bench.invalid", stepTarget)},
	}

	var (
		mu        sync.Mutex
		polLats   []float64
		vaultLats []float64
		errCounts = make(map[string]int)
		polSucc   atomic.Int64
		polFail   atomic.Int64
		vaultSucc atomic.Int64
		vaultFail atomic.Int64
		wg        sync.WaitGroup
	)
	sem := make(chan struct{}, concurrency*2)

	for _, sbx := range live {
		// Policy PATCH goroutine
		wg.Add(1)
		go func(target egressActiveSandbox) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			t0 := time.Now()
			_, err := waveLC.PatchNetworkPolicy(ctx, target.id, rules)
			latMs := scaleElapsedMs(t0)
			if err != nil {
				polFail.Add(1)
				code := scaleErrorCode(err)
				mu.Lock()
				errCounts["policy:"+code]++
				mu.Unlock()
				rec.recordOp(OperationSample{
					Operation:  polOpName,
					SandboxID:  target.id,
					LatencyMs:  latMs,
					Status:     "error",
					ErrorCode:  code,
					StderrHead: scaleErrorStderrHead(err, 200),
				})
				return
			}
			polSucc.Add(1)
			mu.Lock()
			polLats = append(polLats, latMs)
			mu.Unlock()
			rec.recordOp(OperationSample{
				Operation: polOpName,
				SandboxID: target.id,
				LatencyMs: latMs,
				Status:    "ok",
			})
		}(sbx)

		// Vault PATCH goroutine
		wg.Add(1)
		go func(target egressActiveSandbox) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			t0 := time.Now()
			req := opensandbox.CredentialVaultPatchRequest{
				Credentials: &opensandbox.CredentialMutationSet{
					Replace: []opensandbox.Credential{
						{
							Name: "bench-token",
							Source: opensandbox.CredentialSource{
								Type:  opensandbox.CredentialSourceInline,
								Value: secretFor(target),
							},
						},
					},
				},
			}
			_, err := waveLC.PatchCredentialVault(ctx, target.id, req)
			latMs := scaleElapsedMs(t0)
			if err != nil {
				vaultFail.Add(1)
				code := scaleErrorCode(err)
				mu.Lock()
				errCounts["vault:"+code]++
				mu.Unlock()
				rec.recordOp(OperationSample{
					Operation:  vaultOpName,
					SandboxID:  target.id,
					LatencyMs:  latMs,
					Status:     "error",
					ErrorCode:  code,
					StderrHead: scaleErrorStderrHead(err, 200),
				})
				return
			}
			vaultSucc.Add(1)
			mu.Lock()
			vaultLats = append(vaultLats, latMs)
			mu.Unlock()
			rec.recordOp(OperationSample{
				Operation: vaultOpName,
				SandboxID: target.id,
				LatencyMs: latMs,
				Status:    "ok",
			})
		}(sbx)
	}
	wg.Wait()

	waveWallMs := scaleElapsedMs(waveStart)
	afterSnap := snapshotPod(ctx)

	addLatencySlice(rec, fmt.Sprintf("combined_policy_n%d_ack", stepTarget), polLats)
	addLatencySlice(rec, fmt.Sprintf("combined_vault_n%d_ack", stepTarget), vaultLats)

	totalSucc := int(polSucc.Load() + vaultSucc.Load())
	var rps float64
	if waveWallMs > 0 && totalSucc > 0 {
		rps = float64(totalSucc) / (waveWallMs / 1000.0)
	}
	out := &EgressCombinedWaveSummary{
		TargetCount:     len(live),
		TotalRequests:   len(live) * 2,
		WaveWallMs:      waveWallMs,
		ThroughputRPS:   rps,
		PolicySucceeded: int(polSucc.Load()),
		PolicyFailed:    int(polFail.Load()),
		VaultSucceeded:  int(vaultSucc.Load()),
		VaultFailed:     int(vaultFail.Load()),
		Load:            computeEgressPhaseLoad(beforeSnap, afterSnap),
	}
	if len(polLats) > 0 {
		d := report.ComputeLatencyDist(polLats)
		out.PolicyAPIAck = &d
	}
	if len(vaultLats) > 0 {
		d := report.ComputeLatencyDist(vaultLats)
		out.VaultAPIAck = &d
	}
	if len(errCounts) > 0 {
		out.Errors = errCounts
	}
	if totalSucc > 0 {
		eff := waveWallMs
		out.EffectiveWindowMaxMs = &eff
	}
	return out
}

func (s *EgressScaleSuite) runPolicyRevokeWave(
	ctx context.Context,
	logger interface{ Warn(string, ...any) },
	client *scaleClient,
	waveLC *opensandbox.LifecycleClient,
	rec *scaleRecorder,
	echoSrv *egressEchoServer,
	echoEnabled bool,
	targetHost string,
	live []egressActiveSandbox,
	probes []egressActiveSandbox,
	stepTarget int,
	concurrency int,
	spec profile.EgressScaleSuiteSpec,
	snapshotPod func(context.Context) *EgressPodTelemetrySnapshot,
) *EgressUpdateWaveSummary {
	waveKey := fmt.Sprintf("np_deny_%d", stepTarget)
	opName := fmt.Sprintf("egress_scale_policy_revoke_%d", stepTarget)

	var (
		probeDeadline time.Time
		probeGroup    *guestEchoProbeGroup
	)
	if echoEnabled && echoSrv != nil && len(probes) > 0 {
		maxSec := spec.EnforcementTimeoutSeconds
		if maxSec <= 0 {
			maxSec = defaultEgressScaleEnforceTimeoutS
		}
		probeDeadline = time.Now().Add(time.Duration(maxSec) * time.Second)
		probeGroup = startGuestEchoProbes(ctx, client, probes, targetHost, waveKey, spec.EnforcementPollIntervalMs, maxSec, logger)
		defer probeGroup.Stop()
		// Wait up to 4s for probes to confirm active traffic before revoking.
		warmDeadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(warmDeadline) && ctx.Err() == nil && time.Now().Before(probeDeadline) {
			allFlowing := true
			for _, p := range probes {
				_, _, total := echoSrv.snapshotWaveTrack(waveKey, p.id)
				if total == 0 {
					allFlowing = false
					break
				}
			}
			if allFlowing {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	beforeSnap := snapshotPod(ctx)
	waveStart := time.Now()

	rules := []opensandbox.NetworkRule{
		{Action: "deny", Target: targetHost},
	}

	ackTimes, ackLatencies, succeeded, failed, errCounts := runConcurrentSandboxWave(ctx, live, concurrency, func(callCtx context.Context, sbx egressActiveSandbox) error {
		_, err := waveLC.PatchNetworkPolicy(callCtx, sbx.id, rules)
		return err
	}, rec, opName)

	waveWallMs := scaleElapsedMs(waveStart)
	afterSnap := snapshotPod(ctx)

	addLatencySlice(rec, fmt.Sprintf("policy_revoke_n%d_ack", stepTarget), ackLatencies)
	out := buildWaveSummary(waveKey, len(live), concurrency, succeeded, failed, waveWallMs, ackLatencies, errCounts, computeEgressPhaseLoad(beforeSnap, afterSnap))

	if echoEnabled && echoSrv != nil && len(probes) > 0 {
		out.DataplaneMode = "revoke"
		out.DataplaneProbed = len(probes)
		pollMs := spec.EnforcementPollIntervalMs
		if pollMs <= 0 {
			pollMs = defaultEgressScaleEnforcePollMs
		}
		quietTail := max(time.Second, time.Duration(pollMs*4)*time.Millisecond)
		minQuietWait := max(1500*time.Millisecond, quietTail)
		maxQuietWait := max(5*time.Second, minQuietWait+time.Second)

		// Require a hit-free tail while the guest probes are still running so continuous
		// post-ACK leakage through the quiet window is flagged rather than counted verified.
		quietStart := time.Now()
		quietDeadline := quietStart.Add(maxQuietWait)
		for ctx.Err() == nil && time.Now().Before(probeDeadline) && time.Now().Before(quietDeadline) {
			if time.Since(quietStart) >= minQuietWait {
				allQuiet := true
				now := time.Now()
				for _, p := range probes {
					_, lastHit, total := echoSrv.snapshotWaveTrack(waveKey, p.id)
					if total == 0 || lastHit.IsZero() || now.Sub(lastHit) < quietTail {
						allQuiet = false
						break
					}
				}
				if allQuiet {
					break
				}
			}
			select {
			case <-ctx.Done():
			case <-time.After(50 * time.Millisecond):
			}
		}

		observedAt := time.Now()
		withinBudget := ctx.Err() == nil && observedAt.Before(probeDeadline)
		runningMap := probeGroup.RunningMap(ctx)
		type revokeSnapshot struct {
			lastHit   time.Time
			totalHits int
		}
		snaps := make(map[string]revokeSnapshot, len(probes))
		for _, p := range probes {
			_, lastHit, totalHits := echoSrv.snapshotWaveTrack(waveKey, p.id)
			snaps[p.id] = revokeSnapshot{lastHit: lastHit, totalHits: totalHits}
		}
		probeGroup.Stop()

		var maxRevoke, maxPostAck float64
		hasRevoke, hasPost := false, false
		for _, p := range probes {
			ackInfo := ackTimes[p.id]
			snap := snaps[p.id]
			probeAlive := withinBudget && runningMap[p.id]
			sample := EgressDataplaneProbeSample{
				SandboxID:    p.id,
				IndexInFleet: p.fleetIdx,
				APIAckMs:     ackInfo.ackMs,
				APISucceeded: ackInfo.ok,
				TotalHits:    snap.totalHits,
			}
			if snap.totalHits > 0 && !snap.lastHit.IsZero() {
				effMs := math.Max(0, float64(snap.lastHit.Sub(waveStart).Microseconds())/1000.0)
				sample.DataplaneEffectiveMs = &effMs
				if !hasRevoke || effMs > maxRevoke {
					maxRevoke = effMs
					hasRevoke = true
				}
				if ackInfo.ok && !ackInfo.ackAt.IsZero() {
					deltaMs := float64(snap.lastHit.Sub(ackInfo.ackAt).Microseconds()) / 1000.0
					sample.PostAckDeltaMs = &deltaMs
					if !hasPost || deltaMs > maxPostAck {
						maxPostAck = deltaMs
						hasPost = true
					}
				}
				if probeAlive && observedAt.Sub(snap.lastHit) >= quietTail {
					sample.DataplaneObserved = true
					out.DataplaneVerified++
				} else if probeAlive {
					sample.RevokeLeaked = true
				}
			}
			out.Probes = append(out.Probes, sample)
		}
		if hasRevoke {
			out.EffectiveWindowMaxMs = &maxRevoke
		}
		if hasPost {
			out.PostAckDeltaMaxMs = &maxPostAck
		}
	} else {
		out.DataplaneMode = "disabled"
		if probeGroup != nil {
			probeGroup.Stop()
		}
	}
	return out
}

func evaluateEgressScaleFailures(tiers []EgressScaleStepResult, maxFailureRate float64, requireSingleFastlet bool) []string {
	if len(tiers) == 0 {
		return []string{"no egress-scale tiers executed"}
	}
	var reasons []string
	checkWave := func(tierTarget int, label string, w *EgressUpdateWaveSummary) {
		if w == nil {
			return
		}
		if w.TargetCount > 0 && (w.Succeeded == 0 || w.FailureRate > maxFailureRate) {
			reasons = append(reasons, fmt.Sprintf("tier %d %s wave failed: %d/%d failed (rate %.2f%% > max %.2f%%)",
				tierTarget, label, w.Failed, w.TargetCount, w.FailureRate*100.0, maxFailureRate*100.0))
		}
		var leaked int
		for _, p := range w.Probes {
			if p.RevokeLeaked {
				leaked++
			}
		}
		if leaked > 0 {
			reasons = append(reasons, fmt.Sprintf("tier %d %s detected post-revoke dataplane leakage on %d/%d probes",
				tierTarget, label, leaked, w.DataplaneProbed))
		} else if w.DataplaneProbed > 0 && w.DataplaneVerified < w.DataplaneProbed {
			reasons = append(reasons, fmt.Sprintf("tier %d %s dataplane verification incomplete: %d/%d probes verified",
				tierTarget, label, w.DataplaneVerified, w.DataplaneProbed))
		}
	}
	for _, tier := range tiers {
		if tier.StoppedEarly {
			continue
		}
		if tier.LiveSandboxes == 0 {
			reasons = append(reasons, fmt.Sprintf("tier %d reached 0 live sandboxes", tier.TargetCount))
			continue
		}
		if requireSingleFastlet && !tier.SingleFastletPinned {
			reasons = append(reasons, fmt.Sprintf("tier %d violated single-Fastlet pinning (active_fastlet_pods=%d, distinct_nodes=%v)",
				tier.TargetCount, tier.ActiveFastletPods, tier.DistinctNodes))
		}
		if m := tier.MarginalPlusOne; m != nil && m.ProbesAttempted > 0 {
			failRate := float64(m.ProbesFailed) / float64(m.ProbesAttempted)
			if m.ProbesSucceeded == 0 || failRate > maxFailureRate {
				reasons = append(reasons, fmt.Sprintf("tier %d marginal +1 probes failed: %d/%d failed (rate %.2f%% > max %.2f%%)",
					tier.TargetCount, m.ProbesFailed, m.ProbesAttempted, failRate*100.0, maxFailureRate*100.0))
			}
		}
		checkWave(tier.TargetCount, "policy-allow", tier.PolicyAllowWave)
		checkWave(tier.TargetCount, "vault-create", tier.VaultCreateWave)
		checkWave(tier.TargetCount, "vault-patch", tier.VaultPatchWave)
		if c := tier.CombinedUpdateWave; c != nil && c.TotalRequests > 0 {
			totalSucc := c.PolicySucceeded + c.VaultSucceeded
			totalFail := c.PolicyFailed + c.VaultFailed
			totalRate := float64(totalFail) / float64(c.TotalRequests)
			var polRate, vaultRate float64
			if c.TargetCount > 0 {
				polRate = float64(c.PolicyFailed) / float64(c.TargetCount)
				vaultRate = float64(c.VaultFailed) / float64(c.TargetCount)
			}
			if totalSucc == 0 || totalRate > maxFailureRate || polRate > maxFailureRate || vaultRate > maxFailureRate {
				reasons = append(reasons, fmt.Sprintf("tier %d combined-2N wave failed: policy %d/%d failed, vault %d/%d failed (max %.2f%%)",
					tier.TargetCount, c.PolicyFailed, c.TargetCount, c.VaultFailed, c.TargetCount, maxFailureRate*100.0))
			}
		}
		checkWave(tier.TargetCount, "policy-revoke", tier.PolicyRevokeWave)
	}
	return reasons
}

type waveAckInfo struct {
	ackMs float64
	ackAt time.Time
	ok    bool
}

func runConcurrentSandboxWave(
	ctx context.Context,
	targets []egressActiveSandbox,
	concurrency int,
	fn func(context.Context, egressActiveSandbox) error,
	rec *scaleRecorder,
	opName string,
) (map[string]waveAckInfo, []float64, int, int, map[string]int) {
	if concurrency <= 0 {
		concurrency = len(targets)
	}
	if concurrency == 0 {
		return nil, nil, 0, 0, nil
	}
	var (
		mu        sync.Mutex
		ackMap    = make(map[string]waveAckInfo, len(targets))
		latencies = make([]float64, 0, len(targets))
		errCounts = make(map[string]int)
		succeeded atomic.Int64
		failed    atomic.Int64
		wg        sync.WaitGroup
		sem       = make(chan struct{}, concurrency)
	)
	for _, sbx := range targets {
		wg.Add(1)
		go func(target egressActiveSandbox) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			t0 := time.Now()
			err := fn(ctx, target)
			ackAt := time.Now()
			latMs := float64(ackAt.Sub(t0).Microseconds()) / 1000.0
			if err != nil {
				failed.Add(1)
				code := scaleErrorCode(err)
				mu.Lock()
				errCounts[code]++
				ackMap[target.id] = waveAckInfo{ackMs: latMs, ackAt: ackAt, ok: false}
				mu.Unlock()
				rec.recordOp(OperationSample{
					Operation:  opName,
					SandboxID:  target.id,
					LatencyMs:  latMs,
					Status:     "error",
					ErrorCode:  code,
					StderrHead: scaleErrorStderrHead(err, 200),
				})
				return
			}
			succeeded.Add(1)
			mu.Lock()
			latencies = append(latencies, latMs)
			ackMap[target.id] = waveAckInfo{ackMs: latMs, ackAt: ackAt, ok: true}
			mu.Unlock()
			rec.recordOp(OperationSample{
				Operation: opName,
				SandboxID: target.id,
				LatencyMs: latMs,
				Status:    "ok",
			})
		}(sbx)
	}
	wg.Wait()
	return ackMap, latencies, int(succeeded.Load()), int(failed.Load()), errCounts
}

func buildWaveSummary(
	waveName string,
	targetCount, concurrency, succeeded, failed int,
	waveWallMs float64,
	ackLatencies []float64,
	errCounts map[string]int,
	load *EgressPhaseLoad,
) *EgressUpdateWaveSummary {
	var failRate, rps float64
	if targetCount > 0 {
		failRate = float64(failed) / float64(targetCount)
	}
	if waveWallMs > 0 && succeeded > 0 {
		rps = float64(succeeded) / (waveWallMs / 1000.0)
	}
	out := &EgressUpdateWaveSummary{
		WaveName:      waveName,
		TargetCount:   targetCount,
		Concurrency:   concurrency,
		Succeeded:     succeeded,
		Failed:        failed,
		FailureRate:   failRate,
		WaveWallMs:    waveWallMs,
		ThroughputRPS: rps,
		Load:          load,
	}
	if len(ackLatencies) > 0 {
		d := report.ComputeLatencyDist(ackLatencies)
		out.APIAck = &d
	}
	if len(errCounts) > 0 {
		out.Errors = errCounts
	}
	return out
}

type guestEchoProbeHandle struct {
	sbx   egressActiveSandbox
	cmdID string
}

// guestEchoProbeGroup tracks background guest Python probe commands so each wave can
// explicitly interrupt their process groups and confirm termination before returning.
type guestEchoProbeGroup struct {
	client  *scaleClient
	logger  interface{ Warn(string, ...any) }
	handles []guestEchoProbeHandle
	stopped atomic.Bool
}

func startGuestEchoProbes(
	ctx context.Context,
	client *scaleClient,
	probes []egressActiveSandbox,
	echoHost, waveKey string,
	pollIntervalMs, maxSec int,
	logger interface{ Warn(string, ...any) },
) *guestEchoProbeGroup {
	if pollIntervalMs <= 0 {
		pollIntervalMs = defaultEgressScaleEnforcePollMs
	}
	if maxSec <= 0 {
		maxSec = defaultEgressScaleEnforceTimeoutS
	}
	pollSec := float64(pollIntervalMs) / 1000.0
	group := &guestEchoProbeGroup{
		client: client,
		logger: logger,
	}
	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)
	for _, p := range probes {
		wg.Add(1)
		go func(sbx egressActiveSandbox) {
			defer wg.Done()
			probeURL := fmt.Sprintf("http://%s/echo?sbx=%s&wave=%s", echoHost, url.QueryEscape(sbx.id), url.QueryEscape(waveKey))
			py := fmt.Sprintf(`python3 -c '
import sys, time, urllib.request
url, max_s, poll_s = sys.argv[1], float(sys.argv[2]), float(sys.argv[3])
end = time.monotonic() + max_s
while time.monotonic() < end:
    try:
        req = urllib.request.Request(url, headers={"Connection": "close"})
        with urllib.request.urlopen(req, timeout=0.5) as r:
            r.read(256)
    except Exception:
        pass
    time.sleep(poll_s)
' %s %d %.4f`, shellQuoteSingle(probeURL), maxSec, pollSec)
			cmdID, err := client.startBackgroundCommand(ctx, sbx.epURL, sbx.epHeaders, py, int64(maxSec+5)*1000)
			if err != nil {
				if logger != nil {
					logger.Warn("egress-scale failed to start background guest echo probe", "sandboxId", sbx.id, "wave", waveKey, "error", err)
				}
				return
			}
			mu.Lock()
			group.handles = append(group.handles, guestEchoProbeHandle{sbx: sbx, cmdID: cmdID})
			mu.Unlock()
		}(p)
	}
	wg.Wait()
	return group
}

func (g *guestEchoProbeGroup) RunningMap(ctx context.Context) map[string]bool {
	out := make(map[string]bool)
	if g == nil || len(g.handles) == 0 {
		return out
	}
	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)
	for _, h := range g.handles {
		wg.Add(1)
		go func(handle guestEchoProbeHandle) {
			defer wg.Done()
			checkCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			running, err := g.client.isBackgroundCommandRunning(checkCtx, handle.sbx.epURL, handle.sbx.epHeaders, handle.cmdID)
			cancel()
			if err == nil && running {
				mu.Lock()
				out[handle.sbx.id] = true
				mu.Unlock()
			}
		}(h)
	}
	wg.Wait()
	return out
}

func (g *guestEchoProbeGroup) Stop() {
	if g == nil || !g.stopped.CompareAndSwap(false, true) {
		return
	}
	var wg sync.WaitGroup
	for _, h := range g.handles {
		wg.Add(1)
		go func(handle guestEchoProbeHandle) {
			defer wg.Done()
			stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			err := g.client.stopBackgroundCommand(stopCtx, handle.sbx.epURL, handle.sbx.epHeaders, handle.cmdID)
			cancel()
			if err != nil && g.logger != nil {
				g.logger.Warn("egress-scale failed to confirm guest echo probe termination", "sandboxId", handle.sbx.id, "commandId", handle.cmdID, "error", err)
			}
		}(h)
	}
	wg.Wait()
}

func shellQuoteSingle(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func pickEgressProbeSandboxes(live []egressActiveSandbox, count int) []egressActiveSandbox {
	if len(live) == 0 || count <= 0 {
		return nil
	}
	if len(live) <= count {
		return append([]egressActiveSandbox(nil), live...)
	}
	if count == 1 {
		return []egressActiveSandbox{live[len(live)-1]}
	}
	out := make([]egressActiveSandbox, 0, count)
	seen := make(map[int]bool, count)
	for i := 0; i < count; i++ {
		idx := int(math.Round(float64(i) * float64(len(live)-1) / float64(count-1)))
		if idx >= len(live) {
			idx = len(live) - 1
		}
		if !seen[idx] {
			seen[idx] = true
			out = append(out, live[idx])
		}
	}
	return out
}

func computeEgressPhaseLoad(before, after *EgressPodTelemetrySnapshot) *EgressPhaseLoad {
	if after == nil {
		return nil
	}
	out := &EgressPhaseLoad{
		EgressCgroupMemMiB:    after.Egress.CgroupMemMiB,
		EgressGoRSSMiB:        after.Egress.PrimaryRSSMiB,
		EgressMitmRSSMiB:      after.Egress.MitmRSSMiB,
		EgressMitmPIDCount:    after.Egress.MitmPIDCount,
		EgressOpenFDs:         after.Egress.PrimaryOpenFDs,
		EgressMitmOpenFDs:     after.Egress.MitmOpenFDs,
		EgressThreads:         after.Egress.PrimaryThreads,
		EgressNftFastLines:    after.Egress.NftFastLines,
		EgressNftMitmLines:    after.Egress.NftMitmLines,
		EgressNftGatewayLines: after.Egress.NftGatewayLines,
		FastletCgroupMemMiB:   after.Fastlet.CgroupMemMiB,
		FastletRSSMiB:         after.Fastlet.PrimaryRSSMiB,
		FastletGoroutines:     after.Fastlet.Goroutines,
		FastletOpenFDs:        after.Fastlet.PrimaryOpenFDs,
		FastletThreads:        after.Fastlet.PrimaryThreads,
	}
	if before == nil {
		return out
	}
	dt := after.Timestamp.Sub(before.Timestamp).Seconds()
	if dt <= 0 {
		return out
	}
	out.DurationMs = dt * 1000.0

	egressDt := after.Egress.Timestamp.Sub(before.Egress.Timestamp).Seconds()
	if egressDt <= 0 {
		egressDt = dt
	}
	if after.Egress.CPUUsageUsec >= before.Egress.CPUUsageUsec && before.Egress.CPUUsageUsec > 0 {
		out.EgressCPUCores = float64(after.Egress.CPUUsageUsec-before.Egress.CPUUsageUsec) / (egressDt * 1e6)
	}
	if after.Egress.CPUUserUsec >= before.Egress.CPUUserUsec && before.Egress.CPUUserUsec > 0 {
		out.EgressCPUUserCores = float64(after.Egress.CPUUserUsec-before.Egress.CPUUserUsec) / (egressDt * 1e6)
	}
	if after.Egress.CPUSystemUsec >= before.Egress.CPUSystemUsec && before.Egress.CPUSystemUsec > 0 {
		out.EgressCPUSysCores = float64(after.Egress.CPUSystemUsec-before.Egress.CPUSystemUsec) / (egressDt * 1e6)
	}
	if after.Egress.NrThrottled >= before.Egress.NrThrottled {
		out.EgressCPUThrottledPeriods = after.Egress.NrThrottled - before.Egress.NrThrottled
	}
	if after.Egress.ThrottledUsec >= before.Egress.ThrottledUsec {
		out.EgressCPUThrottledMs = float64(after.Egress.ThrottledUsec-before.Egress.ThrottledUsec) / 1000.0
	}

	fastletDt := after.Fastlet.Timestamp.Sub(before.Fastlet.Timestamp).Seconds()
	if fastletDt <= 0 {
		fastletDt = dt
	}
	if after.Fastlet.CPUUsageUsec >= before.Fastlet.CPUUsageUsec && before.Fastlet.CPUUsageUsec > 0 {
		out.FastletCPUCores = float64(after.Fastlet.CPUUsageUsec-before.Fastlet.CPUUsageUsec) / (fastletDt * 1e6)
	} else if after.Fastlet.PromCPUSeconds >= before.Fastlet.PromCPUSeconds && before.Fastlet.PromCPUSeconds > 0 {
		out.FastletCPUCores = (after.Fastlet.PromCPUSeconds - before.Fastlet.PromCPUSeconds) / fastletDt
	}
	if after.Fastlet.NrThrottled >= before.Fastlet.NrThrottled {
		out.FastletCPUThrottledPeriods = after.Fastlet.NrThrottled - before.Fastlet.NrThrottled
	}
	if after.Fastlet.ThrottledUsec >= before.Fastlet.ThrottledUsec {
		out.FastletCPUThrottledMs = float64(after.Fastlet.ThrottledUsec-before.Fastlet.ThrottledUsec) / 1000.0
	}
	return out
}

func resolveEgressDistinctNodes(ctx context.Context, resolver NodeResolver, live []egressActiveSandbox) []string {
	if resolver == nil || len(live) == 0 {
		return nil
	}
	ids := make([]string, 0, len(live))
	for _, sbx := range live {
		ids = append(ids, sbx.id)
	}
	placements, _ := resolver.SandboxNodes(ctx, ids)
	nodes := make(map[string]struct{})
	for _, node := range placements {
		if n := strings.TrimSpace(node); n != "" {
			nodes[n] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(nodes))
}

func addLatencySlice(rec *scaleRecorder, name string, vals []float64) {
	for _, v := range vals {
		rec.addLatency(name, v)
	}
}

func deleteEgressSandboxChecked(lc *opensandbox.LifecycleClient, sandboxID string) error {
	if lc == nil || sandboxID == "" {
		return nil
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		delCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := lc.DeleteSandbox(delCtx, sandboxID)
		cancel()
		if err == nil || scaleIsHTTPStatus(err, http.StatusNotFound) {
			return nil
		}
		lastErr = err
		time.Sleep(time.Duration(attempt+1) * 500 * time.Millisecond)
	}
	return lastErr
}

func deleteEgressSandboxesBestEffort(lc *opensandbox.LifecycleClient, sandboxes []egressActiveSandbox, concurrency int, logger interface{ Warn(string, ...any) }) {
	if lc == nil || len(sandboxes) == 0 {
		return
	}
	if concurrency <= 0 {
		concurrency = 32
	}
	sem := make(chan struct{}, concurrency)
	var (
		wg     sync.WaitGroup
		failed atomic.Int64
	)
	for _, sbx := range sandboxes {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if err := deleteEgressSandboxChecked(lc, id); err != nil {
				failed.Add(1)
				if logger != nil && failed.Load() <= 5 {
					logger.Warn("egress-scale cleanup failed to delete sandbox", "sandboxId", id, "error", err)
				}
			}
		}(sbx.id)
	}
	wg.Wait()
	if n := failed.Load(); n > 0 && logger != nil {
		logger.Warn("egress-scale cleanup completed with residual delete errors", "failed", n, "total", len(sandboxes))
	}
}
