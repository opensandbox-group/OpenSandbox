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
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/report"
)

// VolumeBenchmarkSuite is an opt-in, driver-agnostic suite that benchmarks shared-filesystem
// virtio-blk volumes across lifecycle/cross-node latency, guest data-plane I/O, concurrent
// RWO burst, single-volume ROX fanout, high-density ramp, and 4-stream mixed soak.
type VolumeBenchmarkSuite struct {
	cfg suiteConfig
}

// NewVolumeBenchmarkSuite constructs the opt-in volume-benchmark suite.
func NewVolumeBenchmarkSuite(opts ...SuiteOption) *VolumeBenchmarkSuite {
	cfg := suiteConfig{}
	for _, opt := range opts {
		opt(&cfg)
	}
	return &VolumeBenchmarkSuite{cfg: cfg}
}

func (s *VolumeBenchmarkSuite) Name() string { return "volume-benchmark" }

func (s *VolumeBenchmarkSuite) Description() string {
	return "Shared-filesystem virtio-blk volume benchmark: lifecycle & cross-node latency, guest data-plane I/O, RWO burst, ROX fanout, density ramp, and 4-stream mixed soak"
}

func (s *VolumeBenchmarkSuite) SupportedRuntimes() []string {
	return []string{profile.RuntimeFastSandboxOverlayBD}
}

// OptIn excludes volume-benchmark from `--suite all` because it requires nodes labeled
// with fast-sandbox.io/volume-store-ready=true and configured volume StorageClasses.
func (s *VolumeBenchmarkSuite) OptIn() bool { return true }

type resolvedVolumeBenchConfig struct {
	Scenarios               []string `json:"scenarios"`
	StorageClass            string   `json:"storage_class"`
	SyncStorageClass        string   `json:"sync_storage_class,omitempty"`
	MountPath               string   `json:"mount_path"`
	VolumeStoreRoot         string   `json:"volume_store_root"`
	LifecycleSamples        int      `json:"lifecycle_samples"`
	CrossNodeSamples        int      `json:"cross_node_samples"`
	CrossNodePayloadMiB     int      `json:"cross_node_payload_mib"`
	BurstConcurrencies      []int    `json:"burst_concurrencies"`
	ROXConcurrencies        []int    `json:"rox_concurrencies"`
	ROXVolumeSize           string   `json:"rox_volume_size"`
	ROXSeedMiB              int      `json:"rox_seed_mib"`
	ROXReadMiB              int      `json:"rox_read_mib"`
	DensitySteps            []int    `json:"density_steps"`
	DensityHoldSeconds      int      `json:"density_hold_seconds"`
	DensityBatchConcurrency int      `json:"density_batch_concurrency"`
	SoakDurationSeconds     int      `json:"soak_duration_seconds"`
	SoakStream1Workers      int      `json:"soak_stream1_workers"`
	SoakStream2Workspaces   int      `json:"soak_stream2_workspaces"`
	SoakStream3Readers      int      `json:"soak_stream3_readers"`
	SoakStream4ClaimsPerSC  int      `json:"soak_stream4_claims_per_class"`
	ReadinessPollMs         int      `json:"readiness_poll_ms"`
	SandboxTimeoutSeconds   int      `json:"sandbox_timeout_seconds"`
	MetricsPort             int      `json:"metrics_port,omitempty"`
}

func resolveVolumeBenchConfig(prof *profile.BenchmarkProfile) resolvedVolumeBenchConfig {
	cfg := resolvedVolumeBenchConfig{
		Scenarios:               append([]string(nil), profile.AllowedVolumeBenchmarkScenarios...),
		StorageClass:            defaultVolumeStorageClass,
		SyncStorageClass:        defaultVolumeSyncStorageClass,
		MountPath:               defaultVolumeMountPath,
		VolumeStoreRoot:         defaultVolumeStoreRoot,
		LifecycleSamples:        10,
		CrossNodeSamples:        5,
		CrossNodePayloadMiB:     50,
		BurstConcurrencies:      []int{16, 32, 64},
		ROXConcurrencies:        []int{16, 32, 64},
		ROXVolumeSize:           "10Gi",
		ROXSeedMiB:              256,
		ROXReadMiB:              64,
		DensitySteps:            []int{100, 200},
		DensityHoldSeconds:      30,
		DensityBatchConcurrency: 50,
		SoakDurationSeconds:     300,
		SoakStream1Workers:      2,
		SoakStream2Workspaces:   8,
		SoakStream3Readers:      8,
		SoakStream4ClaimsPerSC:  2,
		ReadinessPollMs:         10,
		SandboxTimeoutSeconds:   600,
	}
	if prof == nil || prof.Suites.VolumeBenchmark == nil {
		return cfg
	}
	sp := prof.Suites.VolumeBenchmark
	if len(sp.Scenarios) > 0 {
		cfg.Scenarios = append([]string(nil), sp.Scenarios...)
	}
	if strings.TrimSpace(sp.StorageClass) != "" {
		cfg.StorageClass = strings.TrimSpace(sp.StorageClass)
	}
	if sp.SkipSyncStorageClass {
		cfg.SyncStorageClass = ""
	} else if strings.TrimSpace(sp.SyncStorageClass) != "" {
		cfg.SyncStorageClass = strings.TrimSpace(sp.SyncStorageClass)
	}
	if strings.TrimSpace(sp.MountPath) != "" {
		cfg.MountPath = strings.TrimSpace(sp.MountPath)
	}
	if strings.TrimSpace(sp.VolumeStoreRoot) != "" {
		cfg.VolumeStoreRoot = strings.TrimSpace(sp.VolumeStoreRoot)
	}
	if sp.LifecycleSamples > 0 {
		cfg.LifecycleSamples = sp.LifecycleSamples
	}
	if sp.CrossNodeSamples > 0 {
		cfg.CrossNodeSamples = sp.CrossNodeSamples
	}
	if sp.CrossNodePayloadMiB > 0 {
		cfg.CrossNodePayloadMiB = sp.CrossNodePayloadMiB
	}
	if len(sp.BurstConcurrencies) > 0 {
		cfg.BurstConcurrencies = append([]int(nil), sp.BurstConcurrencies...)
	}
	if len(sp.ROXConcurrencies) > 0 {
		cfg.ROXConcurrencies = append([]int(nil), sp.ROXConcurrencies...)
	}
	if strings.TrimSpace(sp.ROXVolumeSize) != "" {
		cfg.ROXVolumeSize = strings.TrimSpace(sp.ROXVolumeSize)
	}
	if sp.ROXSeedMiB > 0 {
		cfg.ROXSeedMiB = sp.ROXSeedMiB
	}
	if sp.ROXReadMiB > 0 {
		cfg.ROXReadMiB = sp.ROXReadMiB
	}
	if len(sp.DensitySteps) > 0 {
		cfg.DensitySteps = append([]int(nil), sp.DensitySteps...)
	}
	if sp.DensityHoldSeconds > 0 {
		cfg.DensityHoldSeconds = sp.DensityHoldSeconds
	}
	if sp.DensityBatchConcurrency > 0 {
		cfg.DensityBatchConcurrency = sp.DensityBatchConcurrency
	}
	if sp.SoakDurationSeconds > 0 {
		cfg.SoakDurationSeconds = sp.SoakDurationSeconds
	}
	if sp.SoakStream1Workers > 0 {
		cfg.SoakStream1Workers = sp.SoakStream1Workers
	}
	if sp.SoakStream2Workspaces > 0 {
		cfg.SoakStream2Workspaces = sp.SoakStream2Workspaces
	}
	if sp.SoakStream3Readers > 0 {
		cfg.SoakStream3Readers = sp.SoakStream3Readers
	}
	if sp.SoakStream4ClaimsPerSC > 0 {
		cfg.SoakStream4ClaimsPerSC = sp.SoakStream4ClaimsPerSC
	}
	if sp.ReadinessPollMs > 0 {
		cfg.ReadinessPollMs = sp.ReadinessPollMs
	}
	if sp.SandboxTimeoutSeconds > 0 {
		cfg.SandboxTimeoutSeconds = sp.SandboxTimeoutSeconds
	}
	if sp.MetricsPort > 0 {
		cfg.MetricsPort = sp.MetricsPort
	}
	return cfg
}

type volumeBenchRunner struct {
	client     *BenchClient
	hooks      BenchHooks
	cfg        resolvedVolumeBenchConfig
	templateID string
	tag        string
	poll       time.Duration
	readyNodes []string

	mu          sync.Mutex
	totalOps    int
	okOps       int
	failOps     int
	ackSamples  []float64
	pingSamples []float64
	execSamples []float64
	errCounts   map[string]int
	opSamples   []OperationSample
	claims      []string
	peakActive  int
}

func (r *volumeBenchRunner) trackClaim(c string) {
	r.mu.Lock()
	r.claims = append(r.claims, c)
	r.mu.Unlock()
}

func (r *volumeBenchRunner) recordOp(op string, res *CreateResult, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.totalOps++
	if err != nil {
		r.failOps++
		code := "error"
		if res != nil && res.ErrorCode != "" {
			code = res.ErrorCode
		}
		r.errCounts[code]++
		r.opSamples = append(r.opSamples, OperationSample{Operation: op, Status: "error", ErrorCode: code})
		return
	}
	r.okOps++
	if res != nil {
		if res.APIAckMs > 0 {
			r.ackSamples = append(r.ackSamples, res.APIAckMs)
		}
		if res.FirstPingMs > 0 {
			r.pingSamples = append(r.pingSamples, res.FirstPingMs)
		}
		if res.FirstExecMs > 0 {
			r.execSamples = append(r.execSamples, res.FirstExecMs)
		}
		r.opSamples = append(r.opSamples, OperationSample{
			Operation: op,
			SandboxID: res.SandboxID,
			LatencyMs: res.FirstPingMs,
			Status:    "ok",
			AckState:  res.AckState,
		})
	}
}

func (r *volumeBenchRunner) recordSimpleOp(op string, latencyMs float64, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.totalOps++
	if err != nil {
		r.failOps++
		r.errCounts[op+"_error"]++
		r.opSamples = append(r.opSamples, OperationSample{Operation: op, LatencyMs: latencyMs, Status: "error"})
		return
	}
	r.okOps++
	r.opSamples = append(r.opSamples, OperationSample{Operation: op, LatencyMs: latencyMs, Status: "ok"})
}

func (r *volumeBenchRunner) notePeak(n int) {
	r.mu.Lock()
	if n > r.peakActive {
		r.peakActive = n
	}
	r.mu.Unlock()
	if r.hooks.ActiveSandboxReporter != nil {
		r.hooks.ActiveSandboxReporter(n)
	}
}

func (r *volumeBenchRunner) scrapeMetrics(ctx context.Context) map[string]string {
	if r.hooks.VolumeOps == nil || r.cfg.MetricsPort <= 0 {
		return nil
	}
	return r.hooks.VolumeOps.ScrapeNodeMetrics(ctx, r.cfg.MetricsPort)
}

func (r *volumeBenchRunner) createVolumeSandbox(ctx context.Context, vols []opensandbox.Volume, skipFirstExec bool) (*CreateResult, error) {
	return r.client.CreateSandbox(ctx, CreateOptions{
		TemplateID:            r.templateID,
		TimeoutSeconds:        r.cfg.SandboxTimeoutSeconds,
		Volumes:               vols,
		ReadinessPollInterval: r.poll,
		ReadyTimeout:          120 * time.Second,
		SkipFirstExec:         skipFirstExec,
	})
}

func (r *volumeBenchRunner) Run(ctx context.Context, rc RunContext) (*report.SuiteResult, []OperationSample, error) {
	startedAt := time.Now().UTC()

	// Preflight: verify volume-store-ready nodes when VolumeOps is available.
	if r.hooks.VolumeOps != nil {
		nodes, err := r.hooks.VolumeOps.VolumeReadyNodes(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("volume preflight: %w", err)
		}
		if len(nodes) == 0 {
			return nil, nil, fmt.Errorf("volume preflight: no Ready nodes carry label fast-sandbox.io/volume-store-ready=true")
		}
		r.readyNodes = nodes
	}

	defer func() {
		cleanupClaimsBestEffort(r.hooks.VolumeOps, r.cfg.VolumeStoreRoot, r.claims)
	}()

	scenarioResults := make(map[string]any, len(r.cfg.Scenarios))
	allPassed := true
	var firstErr error

	for _, sc := range r.cfg.Scenarios {
		if ctx.Err() != nil {
			allPassed = false
			if firstErr == nil {
				firstErr = ctx.Err()
			}
			break
		}
		rc.Logger.Info("volume-benchmark scenario starting", "scenario", sc, "tag", r.tag)
		var (
			out map[string]any
			err error
		)
		switch sc {
		case "lifecycle":
			out, err = r.runLifecycleScenario(ctx, rc)
		case "dataplane-io":
			out, err = r.runDataplaneIOScenario(ctx, rc)
		case "burst-rwo":
			out, err = r.runBurstRWOScenario(ctx, rc)
		case "rox-fanout":
			out, err = r.runROXFanoutScenario(ctx, rc)
		case "density-ramp":
			out, err = r.runDensityRampScenario(ctx, rc)
		case "mixed-soak":
			out, err = r.runMixedSoakScenario(ctx, rc)
		default:
			err = fmt.Errorf("unsupported volume-benchmark scenario %q", sc)
		}
		if out == nil {
			out = map[string]any{}
		}
		if err != nil {
			out["status"] = "failed"
			out["error"] = err.Error()
			allPassed = false
			if firstErr == nil {
				firstErr = fmt.Errorf("scenario %s: %w", sc, err)
			}
			rc.Logger.Error("volume-benchmark scenario failed", "scenario", sc, "error", err)
		} else {
			if _, has := out["status"]; !has {
				out["status"] = "passed"
			}
			if st, _ := out["status"].(string); st == "failed" {
				allPassed = false
			}
			rc.Logger.Info("volume-benchmark scenario finished", "scenario", sc, "status", out["status"])
		}
		scenarioResults[sc] = out
	}

	// Clean up test claims before taking final store health snapshot.
	cleanupClaimsBestEffort(r.hooks.VolumeOps, r.cfg.VolumeStoreRoot, r.claims)
	r.claims = nil

	var storeHealth *VolumeStoreHealth
	if r.hooks.VolumeOps != nil {
		if sh, err := r.hooks.VolumeOps.StoreHealth(ctx, r.cfg.VolumeStoreRoot); err == nil {
			storeHealth = sh
		}
	}

	dur := time.Since(startedAt).Seconds()
	status := "passed"
	if !allPassed || r.failOps > 0 {
		status = "failed"
	}

	lats := make(map[string]report.LatencyDist)
	if st := computeLatSummary(r.ackSamples); st != nil {
		lats["t_api_ack"] = *st
	}
	if st := computeLatSummary(r.pingSamples); st != nil {
		lats["t_first_ping"] = *st
	}
	if st := computeLatSummary(r.execSamples); st != nil {
		lats["t_first_exec"] = *st
	}

	var rps float64
	if dur > 0 && r.okOps > 0 {
		rps = float64(r.okOps) / dur
	}

	extra := map[string]any{
		"config":                r.cfg,
		"template_id":           r.templateID,
		"volume_ready_nodes":    r.readyNodes,
		"peak_active_sandboxes": r.peakActive,
		"scenarios":             scenarioResults,
	}
	if storeHealth != nil {
		extra["post_store_health"] = storeHealth
	}

	res := &report.SuiteResult{
		Name:            "volume-benchmark",
		Status:          status,
		StartedAt:       startedAt,
		DurationSeconds: dur,
		TotalOps:        r.totalOps,
		SucceededOps:    r.okOps,
		FailedOps:       r.failOps,
		ThroughputRPS:   rps,
		Latencies:       lats,
		Errors:          r.errCounts,
		Extra:           extra,
	}
	return res, r.opSamples, firstErr
}

func (s *VolumeBenchmarkSuite) Run(ctx context.Context, rc RunContext) (*report.SuiteResult, []OperationSample, error) {
	hooks := resolveHooks(ctx, s.cfg)
	client := NewBenchClient(rc.SDKConfig, WithClientHooks(hooks), WithClientLogger(rc.Logger))
	templateID, err := client.ResolveTemplateID(ctx, rc.Profile)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve template: %w", err)
	}
	cfg := resolveVolumeBenchConfig(rc.Profile)
	runner := &volumeBenchRunner{
		client:     client,
		hooks:      hooks,
		cfg:        cfg,
		templateID: templateID,
		tag:        shortVolumeTag("vb"),
		poll:       time.Duration(cfg.ReadinessPollMs) * time.Millisecond,
		errCounts:  make(map[string]int),
	}
	return runner.Run(ctx, rc)
}

// ---------------------------------------------------------------------------
// Scenario 1: Lifecycle & Cross-Node Latency (2A)
// ---------------------------------------------------------------------------

func (r *volumeBenchRunner) runLifecycleScenario(ctx context.Context, _ RunContext) (map[string]any, error) {
	cases := make(map[string]any)
	n := r.cfg.LifecycleSamples
	xn := r.cfg.CrossNodeSamples
	payloadMiB := r.cfg.CrossNodePayloadMiB

	runCreateSeries := func(label string, samples int, makeVol func(i int) []opensandbox.Volume, writeCheck bool) (map[string]any, error) {
		var readyMs, ackMs, delMs []float64
		mBefore := r.scrapeMetrics(ctx)
		for i := 0; i < samples; i++ {
			vols := makeVol(i)
			res, err := r.createVolumeSandbox(ctx, vols, true)
			r.recordOp("lifecycle_"+label, res, err)
			if err != nil {
				if res != nil && res.SandboxID != "" {
					r.client.BestEffortDelete(res.SandboxID)
				}
				return nil, fmt.Errorf("%s iter %d: %w", label, i, err)
			}
			readyMs = append(readyMs, res.FirstPingMs)
			ackMs = append(ackMs, res.APIAckMs)
			if writeCheck {
				cmd := fmt.Sprintf("echo %s-%d > %s/ok.txt && cat %s/ok.txt", label, i, r.cfg.MountPath, r.cfg.MountPath)
				if _, eErr := r.client.ExecCommandWithRetry(ctx, res.Execd, cmd, 3, 150*time.Millisecond); eErr != nil {
					r.client.BestEffortDelete(res.SandboxID)
					return nil, fmt.Errorf("%s iter %d write verify: %w", label, i, eErr)
				}
			}
			dMs, dErr := r.client.DeleteAndWaitGone(ctx, res.SandboxID, 90*time.Second)
			if dErr != nil {
				return nil, fmt.Errorf("%s iter %d delete: %w", label, i, dErr)
			}
			delMs = append(delMs, dMs)
		}
		mAfter := r.scrapeMetrics(ctx)
		out := map[string]any{
			"samples":        samples,
			"ack_ms":         computeLatSummary(ackMs),
			"ready_ms":       computeLatSummary(readyMs),
			"delete_gone_ms": computeLatSummary(delMs),
		}
		if md := computeVolumeMetricsDelta(mBefore, mAfter); md != nil {
			out["metrics_delta"] = md
		}
		return out, nil
	}

	// 1. No-volume baseline
	noVol, err := runCreateSeries("no_volume", n, func(int) []opensandbox.Volume { return nil }, false)
	if err != nil {
		return nil, err
	}
	cases["no_volume"] = noVol

	// 2. Cold new 1Gi (default SC)
	coldDefault, err := runCreateSeries("cold_new_"+r.cfg.StorageClass, n, func(i int) []opensandbox.Volume {
		return []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, fmt.Sprintf("%s-cdef-%02d", r.tag, i), r.cfg.StorageClass, "1Gi", true, true, false)}
	}, true)
	if err != nil {
		return nil, err
	}
	cases["cold_new_default"] = coldDefault

	// 3. Cold new 1Gi (sync SC, if enabled)
	if r.cfg.SyncStorageClass != "" {
		coldSync, err := runCreateSeries("cold_new_"+r.cfg.SyncStorageClass, n, func(i int) []opensandbox.Volume {
			return []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, fmt.Sprintf("%s-csyn-%02d", r.tag, i), r.cfg.SyncStorageClass, "1Gi", true, true, false)}
		}, true)
		if err != nil {
			return nil, err
		}
		cases["cold_new_sync"] = coldSync
	}

	// 4. Warm same-claim reattach
	warmClaim := fmt.Sprintf("%s-warm", r.tag)
	r.trackClaim(warmClaim)
	warmRes, err := runCreateSeries("warm_reattach", n, func(i int) []opensandbox.Volume {
		return []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, warmClaim, r.cfg.StorageClass, "1Gi", i == 0, false, false)}
	}, true)
	if err != nil {
		return nil, err
	}
	if r.hooks.VolumeOps != nil {
		ck, ckErr := r.hooks.VolumeOps.RunE2fsck(ctx, r.cfg.VolumeStoreRoot, warmClaim)
		if ckErr != nil {
			return nil, ckErr
		}
		warmRes["e2fsck_exit"] = ck.ExitCode
		if ck.ExitCode != 0 {
			return nil, fmt.Errorf("warm_reattach e2fsck exited %d: %s", ck.ExitCode, ck.Output)
		}
	}
	cases["warm_reattach"] = warmRes

	// 5 & 6. Cross-node cold reattach + cross-node Pause/Resume (requires >=2 nodes + NodeIsolator + NodeResolver).
	// Batch all source-node seeding under a single peer isolation, then flip isolation once so all
	// cross-node reattaches and Resumes execute on the peer node with only 2 Fastlet cycles total.
	if len(r.readyNodes) >= 2 && r.hooks.NodeIsolator != nil && r.hooks.NodeResolver != nil {
		xOut, xErr := r.runCrossNodeBatched(ctx, xn, payloadMiB)
		if xErr != nil {
			return nil, xErr
		}
		for k, v := range xOut {
			cases[k] = v
		}
	} else {
		cases["cross_node_skipped"] = fmt.Sprintf("requires >=2 volume-ready nodes and NodeIsolator/NodeResolver (found %d ready nodes)", len(r.readyNodes))
	}

	return map[string]any{"status": "passed", "cases": cases}, nil
}

func (r *volumeBenchRunner) runCrossNodeBatched(ctx context.Context, samples, payloadMiB int) (map[string]any, error) {
	type reattachSeed struct {
		claim   string
		wantSHA string
		srcNode string
	}
	type pausedSeed struct {
		sandboxID string
		claim     string
		wantSHA   string
		srcNode   string
		pauseMs   float64
	}
	type isolatedNode struct {
		name     string
		restore  func(context.Context) error
		restored bool
	}
	restoreNodes := func(rctx context.Context, list []*isolatedNode) error {
		var firstErr error
		for i := len(list) - 1; i >= 0; i-- {
			iso := list[i]
			if iso.restored {
				continue
			}
			if err := iso.restore(rctx); err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("restore isolated node %s: %w", iso.name, err)
				}
			} else {
				iso.restored = true
			}
		}
		return firstErr
	}

	prLabels := []struct {
		key string
		sc  string
	}{
		{"cross_node_pr_no_volume", ""},
		{"cross_node_pr_default", r.cfg.StorageClass},
	}
	if r.cfg.SyncStorageClass != "" {
		prLabels = append(prLabels, struct {
			key string
			sc  string
		}{"cross_node_pr_sync", r.cfg.SyncStorageClass})
	}

	var reattachSeeds []reattachSeed
	pausedByKey := make(map[string][]pausedSeed, len(prLabels))
	defer func() {
		for _, list := range pausedByKey {
			for _, ps := range list {
				if ps.sandboxID != "" {
					r.client.BestEffortDelete(ps.sandboxID)
				}
			}
		}
	}()

	// Phase 1: Isolate all peer ready nodes (r.readyNodes[1:]) so source creates/writes/pauses
	// land on r.readyNodes[0] even on >=3-node clusters; register bounded deferred restoration
	// immediately after each isolation so no node is left tainted on error or cancellation.
	var phase1Isolated []*isolatedNode
	defer func() {
		rctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		_ = restoreNodes(rctx, phase1Isolated)
	}()
	for _, peer := range r.readyNodes[1:] {
		restoreFn, err := r.hooks.NodeIsolator.IsolateNodeFastlets(ctx, peer)
		if err != nil {
			return nil, fmt.Errorf("isolate peer %s for source seeding: %w", peer, err)
		}
		phase1Isolated = append(phase1Isolated, &isolatedNode{name: peer, restore: restoreFn})
	}

	for i := 0; i < samples; i++ {
		claim := fmt.Sprintf("%s-xre-%02d", r.tag, i)
		r.trackClaim(claim)
		volsCreate := []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, claim, r.cfg.StorageClass, "1Gi", true, false, false)}
		h1, cErr := r.createVolumeSandbox(ctx, volsCreate, true)
		if cErr != nil {
			if h1 != nil && h1.SandboxID != "" {
				r.client.BestEffortDelete(h1.SandboxID)
			}
			return nil, fmt.Errorf("xnode reattach seed %d: %w", i, cErr)
		}
		srcNode, nErr := r.hooks.NodeResolver.SandboxNode(ctx, h1.SandboxID)
		writeCmd := fmt.Sprintf("dd if=/dev/urandom of=%s/payload.bin bs=1M count=%d status=none && sync && sha256sum %s/payload.bin | awk '{print $1}'", r.cfg.MountPath, payloadMiB, r.cfg.MountPath)
		wr, wErr := r.client.ExecCommandWithRetry(ctx, h1.Execd, writeCmd, 3, 150*time.Millisecond)
		_, dErr := r.client.DeleteAndWaitGone(ctx, h1.SandboxID, 90*time.Second)
		if nErr != nil || srcNode == "" {
			return nil, fmt.Errorf("xnode reattach seed %d resolve source node: %v", i, nErr)
		}
		if wErr != nil {
			return nil, wErr
		}
		if dErr != nil {
			return nil, dErr
		}
		reattachSeeds = append(reattachSeeds, reattachSeed{claim: claim, wantSHA: strings.TrimSpace(wr.Stdout), srcNode: srcNode})
	}

	for _, prDef := range prLabels {
		for i := 0; i < samples; i++ {
			var vols []opensandbox.Volume
			claim := ""
			if prDef.sc != "" {
				claim = fmt.Sprintf("%s-xpr-%s-%02d", r.tag, strings.TrimPrefix(prDef.key, "cross_node_pr_"), i)
				r.trackClaim(claim)
				vols = []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, claim, prDef.sc, "1Gi", true, false, false)}
			}
			h, cErr := r.createVolumeSandbox(ctx, vols, true)
			if cErr != nil {
				if h != nil && h.SandboxID != "" {
					r.client.BestEffortDelete(h.SandboxID)
				}
				return nil, fmt.Errorf("%s seed %d: %w", prDef.key, i, cErr)
			}
			srcNode, nErr := r.hooks.NodeResolver.SandboxNode(ctx, h.SandboxID)
			if nErr != nil || srcNode == "" {
				r.client.BestEffortDelete(h.SandboxID)
				return nil, fmt.Errorf("%s seed %d resolve source node: %v", prDef.key, i, nErr)
			}
			wantSHA := ""
			if prDef.sc != "" {
				writeCmd := fmt.Sprintf("dd if=/dev/urandom of=%s/dirty.bin bs=1M count=%d status=none && sha256sum %s/dirty.bin | awk '{print $1}'", r.cfg.MountPath, payloadMiB, r.cfg.MountPath)
				wr, wErr := r.client.ExecCommandWithRetry(ctx, h.Execd, writeCmd, 3, 150*time.Millisecond)
				if wErr != nil {
					r.client.BestEffortDelete(h.SandboxID)
					return nil, wErr
				}
				wantSHA = strings.TrimSpace(wr.Stdout)
			}
			pr, pErr := r.client.Pause(ctx, h.SandboxID, r.poll, 120*time.Second)
			r.recordSimpleOp(prDef.key+"_pause", pr.TotalMs, pErr)
			if pErr != nil {
				r.client.BestEffortDelete(h.SandboxID)
				return nil, pErr
			}
			if r.hooks.PublishWaiter != nil {
				if wErr := r.hooks.PublishWaiter.WaitSandboxPublished(ctx, h.SandboxID, 50*time.Millisecond); wErr != nil {
					r.client.BestEffortDelete(h.SandboxID)
					return nil, wErr
				}
			}
			pausedByKey[prDef.key] = append(pausedByKey[prDef.key], pausedSeed{
				sandboxID: h.SandboxID,
				claim:     claim,
				wantSHA:   wantSHA,
				srcNode:   srcNode,
				pauseMs:   pr.TotalMs,
			})
		}
	}
	if err := restoreNodes(ctx, phase1Isolated); err != nil {
		return nil, fmt.Errorf("restore peers after source seeding: %w", err)
	}

	// Phase 2: Isolate every distinct actual source node observed in Phase 1 (leaving >=1
	// ready peer node unisolated) so all reattaches and Resumes migrate off their real source.
	srcNodeSet := make(map[string]struct{})
	for _, sd := range reattachSeeds {
		srcNodeSet[sd.srcNode] = struct{}{}
	}
	for _, list := range pausedByKey {
		for _, ps := range list {
			srcNodeSet[ps.srcNode] = struct{}{}
		}
	}
	if len(srcNodeSet) >= len(r.readyNodes) {
		return nil, fmt.Errorf("cross-node seeding spanned %d/%d ready nodes; no peer left for migration", len(srcNodeSet), len(r.readyNodes))
	}
	srcNodes := make([]string, 0, len(srcNodeSet))
	for n := range srcNodeSet {
		srcNodes = append(srcNodes, n)
	}
	sort.Strings(srcNodes)

	var phase2Isolated []*isolatedNode
	defer func() {
		rctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		_ = restoreNodes(rctx, phase2Isolated)
	}()
	for _, src := range srcNodes {
		restoreFn, err := r.hooks.NodeIsolator.IsolateNodeFastlets(ctx, src)
		if err != nil {
			return nil, fmt.Errorf("isolate source %s for peer restore: %w", src, err)
		}
		phase2Isolated = append(phase2Isolated, &isolatedNode{name: src, restore: restoreFn})
	}

	results := make(map[string]any, 1+len(prLabels))

	var readyMs, readShaMs []float64
	reattachVerified := 0
	for i, sd := range reattachSeeds {
		volsAttach := []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, sd.claim, "", "", false, false, false)}
		h2, cErr := r.createVolumeSandbox(ctx, volsAttach, true)
		r.recordOp("lifecycle_xnode_reattach", h2, cErr)
		if cErr != nil {
			if h2 != nil && h2.SandboxID != "" {
				r.client.BestEffortDelete(h2.SandboxID)
			}
			return nil, fmt.Errorf("xnode reattach peer %d: %w", i, cErr)
		}
		dstNode, _ := r.hooks.NodeResolver.SandboxNode(ctx, h2.SandboxID)
		tRead := time.Now()
		rr, rErr := r.client.ExecCommandWithRetry(ctx, h2.Execd, fmt.Sprintf("sha256sum %s/payload.bin | awk '{print $1}'", r.cfg.MountPath), 3, 150*time.Millisecond)
		rMs := msSince(tRead)
		_, _ = r.client.DeleteAndWaitGone(ctx, h2.SandboxID, 90*time.Second)
		if rErr != nil {
			return nil, rErr
		}
		if strings.TrimSpace(rr.Stdout) != sd.wantSHA {
			return nil, fmt.Errorf("xnode reattach iter %d SHA mismatch", i)
		}
		if dstNode == "" || dstNode == sd.srcNode {
			return nil, fmt.Errorf("xnode reattach iter %d did not migrate off source node (src=%q dst=%q)", i, sd.srcNode, dstNode)
		}
		reattachVerified++
		readyMs = append(readyMs, h2.FirstPingMs)
		readShaMs = append(readShaMs, rMs)
	}
	results["cross_node_cold_reattach"] = map[string]any{
		"samples":      samples,
		"payload_mib":  payloadMiB,
		"sha_verified": reattachVerified,
		"ready_ms":     computeLatSummary(readyMs),
		"read_sha_ms":  computeLatSummary(readShaMs),
	}

	for _, prDef := range prLabels {
		list := pausedByKey[prDef.key]
		var pauseLats, resumeLats []float64
		verified := 0
		for i := range list {
			ps := &list[i]
			rr, rErr := r.client.Resume(ctx, ps.sandboxID, r.poll, 120*time.Second)
			r.recordSimpleOp(prDef.key+"_resume", rr.FirstPingMs, rErr)
			if rErr != nil {
				return nil, fmt.Errorf("%s resume %d: %w", prDef.key, i, rErr)
			}
			dstNode, _ := r.hooks.NodeResolver.SandboxNode(ctx, ps.sandboxID)
			if prDef.sc != "" {
				ver, vErr := r.client.ExecCommandWithRetry(ctx, rr.Execd, fmt.Sprintf("sha256sum %s/dirty.bin | awk '{print $1}'", r.cfg.MountPath), 3, 150*time.Millisecond)
				_, _ = r.client.DeleteAndWaitGone(ctx, ps.sandboxID, 90*time.Second)
				ps.sandboxID = ""
				if vErr != nil {
					return nil, vErr
				}
				if strings.TrimSpace(ver.Stdout) != ps.wantSHA {
					return nil, fmt.Errorf("%s iter %d SHA mismatch", prDef.key, i)
				}
				verified++
			} else {
				_, _ = r.client.DeleteAndWaitGone(ctx, ps.sandboxID, 90*time.Second)
				ps.sandboxID = ""
			}
			if dstNode == "" || dstNode == ps.srcNode {
				return nil, fmt.Errorf("%s iter %d did not resume off source node (src=%q dst=%q)", prDef.key, i, ps.srcNode, dstNode)
			}
			pauseLats = append(pauseLats, ps.pauseMs)
			resumeLats = append(resumeLats, rr.FirstPingMs)
		}
		entry := map[string]any{
			"samples":   samples,
			"pause_ms":  computeLatSummary(pauseLats),
			"resume_ms": computeLatSummary(resumeLats),
		}
		if prDef.sc != "" {
			entry["payload_mib"] = payloadMiB
			entry["sha_verified"] = verified
		}
		results[prDef.key] = entry
	}
	if err := restoreNodes(ctx, phase2Isolated); err != nil {
		return results, fmt.Errorf("restore source nodes after cross-node checks: %w", err)
	}
	return results, nil
}

// ---------------------------------------------------------------------------
// Scenario 2: Guest Data-Plane I/O (2B)
// ---------------------------------------------------------------------------

func (r *volumeBenchRunner) runDataplaneIOScenario(ctx context.Context, _ RunContext) (map[string]any, error) {
	classes := []string{r.cfg.StorageClass}
	if r.cfg.SyncStorageClass != "" {
		classes = append(classes, r.cfg.SyncStorageClass)
	}
	byClass := make(map[string]any, len(classes))
	for _, sc := range classes {
		claim := fmt.Sprintf("%s-io-%s", r.tag, strings.ReplaceAll(sc, "_", "-"))
		r.trackClaim(claim)
		vols := []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, claim, sc, "10Gi", true, false, false)}
		h, err := r.createVolumeSandbox(ctx, vols, true)
		r.recordOp("dataplane_io_create", h, err)
		if err != nil {
			if h != nil && h.SandboxID != "" {
				r.client.BestEffortDelete(h.SandboxID)
			}
			return nil, fmt.Errorf("dataplane-io create %s: %w", sc, err)
		}

		scRes := make(map[string]any)
		// 1. 5,000 x 4 KiB small files
		smallCmd := fmt.Sprintf(`python3 - <<'PY'
import json, os, time
d = %q + "/small5k"
os.makedirs(d, exist_ok=True)
buf = b"A" * 4096
t0 = time.monotonic()
for i in range(5000):
    with open(f"{d}/f{i:04d}.dat", "wb") as f:
        f.write(buf)
t1 = time.monotonic()
os.sync()
t2 = time.monotonic()
print(json.dumps({"files": 5000, "write_s": round(t1-t0, 4), "sync_s": round(t2-t1, 4), "files_per_s": round(5000.0/max(t1-t0, 1e-6), 1)}))
PY`, r.cfg.MountPath)
		mB := r.scrapeMetrics(ctx)
		sOut, err := r.client.ExecCommandWithRetry(ctx, h.Execd, smallCmd, 3, 200*time.Millisecond)
		mA := r.scrapeMetrics(ctx)
		if err != nil {
			r.client.BestEffortDelete(h.SandboxID)
			return nil, fmt.Errorf("dataplane-io small5k %s: %w", sc, err)
		}
		var smallMap map[string]any
		_ = json.Unmarshal([]byte(lastJSONLine(sOut.Stdout)), &smallMap)
		if md := computeVolumeMetricsDelta(mB, mA); md != nil && smallMap != nil {
			smallMap["metrics_delta"] = md
		}
		scRes["small_files_5k"] = smallMap

		// 2. fio 6-pattern matrix (if fio is installed in the template image)
		fioCheck, _ := r.client.ExecCommand(ctx, h.Execd, "command -v fio >/dev/null && echo YES || echo NO")
		if fioCheck != nil && strings.Contains(fioCheck.Stdout, "YES") {
			fioPatterns := []struct {
				name string
				args string
			}{
				{"4k_randread", "--rw=randread --bs=4k --iodepth=32 --size=256M --runtime=15 --time_based --direct=1"},
				{"1m_seqread", "--rw=read --bs=1m --iodepth=8 --size=256M --runtime=15 --time_based --direct=1"},
				{"4k_randwrite", "--rw=randwrite --bs=4k --iodepth=32 --size=256M --runtime=15 --time_based --direct=1"},
				{"4k_randwrite_fsync", "--rw=randwrite --bs=4k --iodepth=1 --fsync=1 --size=128M --runtime=15 --time_based --direct=1"},
				{"4k_randrw_70_30", "--rw=randrw --rwmixread=70 --bs=4k --iodepth=16 --size=256M --runtime=15 --time_based --direct=1"},
				{"1m_seqwrite", "--rw=write --bs=1m --iodepth=4 --size=256M --runtime=15 --time_based --direct=1"},
			}
			fioRes := make(map[string]any, len(fioPatterns))
			for _, pat := range fioPatterns {
				mBefore := r.scrapeMetrics(ctx)
				fCmd := fmt.Sprintf(`fio --name=%s --filename=%s/fio.dat --ioengine=libaio --group_reporting --output-format=json %s`, pat.name, r.cfg.MountPath, pat.args)
				fOut, fErr := r.client.ExecCommand(ctx, h.Execd, fCmd)
				mAfter := r.scrapeMetrics(ctx)
				if fErr != nil {
					fioRes[pat.name] = map[string]any{"error": fErr.Error()}
					continue
				}
				parsed := parseFioJSON(fOut.Stdout)
				if md := computeVolumeMetricsDelta(mBefore, mAfter); md != nil {
					parsed["metrics_delta"] = md
				}
				fioRes[pat.name] = parsed
			}
			scRes["fio_available"] = true
			scRes["fio"] = fioRes
		} else {
			scRes["fio_available"] = false
		}

		// 3. SQLite WAL 1,000 transactions
		sqlCmd := fmt.Sprintf(`python3 - <<'PY'
import json, sqlite3, time
db = %q + "/wal_bench.db"
conn = sqlite3.connect(db)
conn.execute("PRAGMA journal_mode=WAL")
conn.execute("PRAGMA synchronous=FULL")
conn.execute("CREATE TABLE IF NOT EXISTS kv(k INTEGER PRIMARY KEY, v TEXT)")
lats = []
t_all = time.monotonic()
for i in range(1000):
    t0 = time.monotonic()
    conn.execute("INSERT OR REPLACE INTO kv VALUES (?, ?)", (i, "x" * 256))
    conn.commit()
    lats.append((time.monotonic() - t0) * 1000.0)
dur = time.monotonic() - t_all
chk = conn.execute("PRAGMA integrity_check").fetchone()[0]
conn.close()
lats.sort()
print(json.dumps({
    "txns": 1000,
    "tps": round(1000.0 / max(dur, 1e-6), 1),
    "p50_ms": round(lats[len(lats)//2], 3),
    "p99_ms": round(lats[min(len(lats)-1, int(len(lats)*0.99))], 3),
    "integrity_check": chk,
}))
PY`, r.cfg.MountPath)
		mB = r.scrapeMetrics(ctx)
		qOut, err := r.client.ExecCommandWithRetry(ctx, h.Execd, sqlCmd, 3, 200*time.Millisecond)
		mA = r.scrapeMetrics(ctx)
		if err != nil {
			r.client.BestEffortDelete(h.SandboxID)
			return nil, fmt.Errorf("dataplane-io sqlite %s: %w", sc, err)
		}
		var sqlMap map[string]any
		if err := json.Unmarshal([]byte(lastJSONLine(qOut.Stdout)), &sqlMap); err != nil {
			r.client.BestEffortDelete(h.SandboxID)
			return nil, fmt.Errorf("dataplane-io sqlite %s parse output: %w", sc, err)
		}
		if md := computeVolumeMetricsDelta(mB, mA); md != nil {
			sqlMap["metrics_delta"] = md
		}
		scRes["sqlite_wal"] = sqlMap
		if chk, _ := sqlMap["integrity_check"].(string); strings.ToLower(strings.TrimSpace(chk)) != "ok" {
			r.client.BestEffortDelete(h.SandboxID)
			return nil, fmt.Errorf("dataplane-io sqlite %s integrity_check failed: %q", sc, chk)
		}

		if _, err := r.client.DeleteAndWaitGone(ctx, h.SandboxID, 90*time.Second); err != nil {
			return nil, err
		}
		if r.hooks.VolumeOps != nil {
			ck, ckErr := r.hooks.VolumeOps.RunE2fsck(ctx, r.cfg.VolumeStoreRoot, claim)
			if ckErr != nil {
				return nil, ckErr
			}
			scRes["e2fsck_exit"] = ck.ExitCode
			if ck.ExitCode != 0 {
				return nil, fmt.Errorf("dataplane-io %s e2fsck exited %d: %s", sc, ck.ExitCode, ck.Output)
			}
		}
		byClass[sc] = scRes
	}
	return map[string]any{"status": "passed", "storage_classes": byClass}, nil
}

// ---------------------------------------------------------------------------
// Scenario 3: Concurrent RWO Burst (2C-1)
// ---------------------------------------------------------------------------

func (r *volumeBenchRunner) runBurstRWOScenario(ctx context.Context, _ RunContext) (map[string]any, error) {
	tiers := make(map[string]any, len(r.cfg.BurstConcurrencies))
	for _, c := range r.cfg.BurstConcurrencies {
		mBefore := r.scrapeMetrics(ctx)
		tWave := time.Now()

		var (
			wg      sync.WaitGroup
			mu      sync.Mutex
			ackMs   []float64
			readyMs []float64
			ids     []string
			failed  int
			errSamp []string
		)
		for i := 0; i < c; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				claim := fmt.Sprintf("%s-b%d-%03d", r.tag, c, idx)
				vols := []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, claim, r.cfg.StorageClass, "1Gi", true, true, false)}
				res, err := r.createVolumeSandbox(ctx, vols, true)
				r.recordOp(fmt.Sprintf("burst_c%d", c), res, err)
				if err != nil {
					mu.Lock()
					failed++
					if len(errSamp) < 5 {
						errSamp = append(errSamp, err.Error())
					}
					if res != nil && res.SandboxID != "" {
						ids = append(ids, res.SandboxID)
					}
					mu.Unlock()
					return
				}
				_, eErr := r.client.ExecCommandWithRetry(ctx, res.Execd, fmt.Sprintf("echo ok > %s/b.txt && cat %s/b.txt", r.cfg.MountPath, r.cfg.MountPath), 3, 150*time.Millisecond)
				mu.Lock()
				ids = append(ids, res.SandboxID)
				if eErr != nil {
					failed++
					if len(errSamp) < 5 {
						errSamp = append(errSamp, eErr.Error())
					}
				} else {
					ackMs = append(ackMs, res.APIAckMs)
					readyMs = append(readyMs, res.FirstPingMs)
				}
				mu.Unlock()
			}(i)
		}
		wg.Wait()
		waveWall := time.Since(tWave).Seconds()
		r.notePeak(len(ids))

		// Parallel teardown using an independent bounded context so ctx cancellation mid-wave
		// does not skip sandbox deletion and leak live sandboxes/claims.
		tDel := time.Now()
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 3*time.Minute)
		var dwg sync.WaitGroup
		sem := make(chan struct{}, 32)
		for _, id := range ids {
			dwg.Add(1)
			go func(sbxID string) {
				defer dwg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				_, _ = r.client.DeleteAndWaitGone(cleanupCtx, sbxID, 120*time.Second)
			}(id)
		}
		dwg.Wait()
		cleanupCancel()
		delWall := time.Since(tDel).Seconds()
		r.notePeak(0)
		mAfter := r.scrapeMetrics(ctx)

		tier := map[string]any{
			"concurrency":   c,
			"success":       c - failed,
			"failed":        failed,
			"wave_wall_s":   math.Round(waveWall*100) / 100,
			"delete_wall_s": math.Round(delWall*100) / 100,
			"ack_ms":        computeLatSummary(ackMs),
			"ready_ms":      computeLatSummary(readyMs),
		}
		if len(errSamp) > 0 {
			tier["sample_errors"] = errSamp
		}
		if md := computeVolumeMetricsDelta(mBefore, mAfter); md != nil {
			tier["metrics_delta"] = md
		}
		tiers[fmt.Sprintf("%d", c)] = tier
		if failed > 0 {
			return map[string]any{"status": "failed", "tiers": tiers}, fmt.Errorf("burst-rwo c=%d had %d/%d failures", c, failed, c)
		}
	}
	return map[string]any{"status": "passed", "tiers": tiers}, nil
}

// ---------------------------------------------------------------------------
// Scenario 4: Single-Volume ROX Fanout (2C-2)
// ---------------------------------------------------------------------------

func (r *volumeBenchRunner) runROXFanoutScenario(ctx context.Context, _ RunContext) (map[string]any, error) {
	claim := fmt.Sprintf("%s-rox", r.tag)
	r.trackClaim(claim)

	// Seed deterministic 4 MiB blocks + manifest SHA-256
	seedVols := []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, claim, r.cfg.StorageClass, r.cfg.ROXVolumeSize, true, false, false)}
	sh, err := r.createVolumeSandbox(ctx, seedVols, true)
	if err != nil {
		if sh != nil && sh.SandboxID != "" {
			r.client.BestEffortDelete(sh.SandboxID)
		}
		return nil, fmt.Errorf("rox seed create: %w", err)
	}
	blocks := max(r.cfg.ROXSeedMiB/4, 1)
	readBlocks := min(max(r.cfg.ROXReadMiB/4, 1), blocks)
	seedCmd := fmt.Sprintf(`python3 - <<'PY'
import hashlib, json, os
d = %q + "/blocks"
os.makedirs(d, exist_ok=True)
manifest = {}
for i in range(%d):
    data = (f"block-{i:04d}-".encode() * (4*1024*1024 // 11 + 1))[:4*1024*1024]
    p = f"{d}/b{i:04d}.bin"
    with open(p, "wb") as f:
        f.write(data)
    manifest[f"b{i:04d}.bin"] = hashlib.sha256(data).hexdigest()
with open(%q + "/manifest.json", "w") as f:
    json.dump(manifest, f)
os.sync()
print("SEEDED", len(manifest))
PY`, r.cfg.MountPath, blocks, r.cfg.MountPath)
	if _, err := r.client.ExecCommandWithRetry(ctx, sh.Execd, seedCmd, 3, 200*time.Millisecond); err != nil {
		r.client.BestEffortDelete(sh.SandboxID)
		return nil, fmt.Errorf("rox seed data: %w", err)
	}
	if _, err := r.client.DeleteAndWaitGone(ctx, sh.SandboxID, 90*time.Second); err != nil {
		return nil, err
	}

	readCmd := fmt.Sprintf(`python3 - <<'PY'
import hashlib, json, time
m = json.load(open(%q + "/manifest.json"))
keys = sorted(m.keys())[:%d]
t0 = time.monotonic()
for k in keys:
    h = hashlib.sha256(open(%q + "/blocks/" + k, "rb").read()).hexdigest()
    assert h == m[k], f"sha mismatch on {k}"
print(round((time.monotonic() - t0) * 1000.0, 2))
PY`, r.cfg.MountPath, readBlocks, r.cfg.MountPath)

	tiers := make(map[string]any, len(r.cfg.ROXConcurrencies))
	for _, c := range r.cfg.ROXConcurrencies {
		mBefore := r.scrapeMetrics(ctx)
		tWave := time.Now()
		var (
			wg      sync.WaitGroup
			mu      sync.Mutex
			readyMs []float64
			readMs  []float64
			ids     []string
			nodes   = make(map[string]int)
			failed  int
			errSamp []string
		)
		roxVols := []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, claim, "", "", false, false, true)}
		for i := 0; i < c; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, err := r.createVolumeSandbox(ctx, roxVols, true)
				r.recordOp(fmt.Sprintf("rox_c%d", c), res, err)
				if err != nil {
					mu.Lock()
					failed++
					if len(errSamp) < 5 {
						errSamp = append(errSamp, err.Error())
					}
					if res != nil && res.SandboxID != "" {
						ids = append(ids, res.SandboxID)
					}
					mu.Unlock()
					return
				}
				var node string
				if r.hooks.NodeResolver != nil {
					node, _ = r.hooks.NodeResolver.SandboxNode(ctx, res.SandboxID)
				}
				er, eErr := r.client.ExecCommandWithRetry(ctx, res.Execd, readCmd, 3, 200*time.Millisecond)
				mu.Lock()
				ids = append(ids, res.SandboxID)
				if node != "" {
					nodes[node]++
				}
				if eErr != nil {
					failed++
					if len(errSamp) < 5 {
						errSamp = append(errSamp, eErr.Error())
					}
				} else {
					readyMs = append(readyMs, res.FirstPingMs)
					var ms float64
					if _, scanErr := fmt.Sscanf(strings.TrimSpace(er.Stdout), "%f", &ms); scanErr == nil {
						readMs = append(readMs, ms)
					}
				}
				mu.Unlock()
			}()
		}
		wg.Wait()
		waveWall := time.Since(tWave).Seconds()
		r.notePeak(len(ids))

		tDel := time.Now()
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 3*time.Minute)
		var dwg sync.WaitGroup
		sem := make(chan struct{}, 32)
		for _, id := range ids {
			dwg.Add(1)
			go func(sbxID string) {
				defer dwg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				_, _ = r.client.DeleteAndWaitGone(cleanupCtx, sbxID, 120*time.Second)
			}(id)
		}
		dwg.Wait()
		cleanupCancel()
		delWall := time.Since(tDel).Seconds()
		r.notePeak(0)
		mAfter := r.scrapeMetrics(ctx)

		tier := map[string]any{
			"concurrency":              c,
			"success":                  c - failed,
			"failed":                   failed,
			"node_distribution":        nodes,
			"wave_wall_s":              math.Round(waveWall*100) / 100,
			"delete_wall_s":            math.Round(delWall*100) / 100,
			"ready_ms":                 computeLatSummary(readyMs),
			"read_ms":                  computeLatSummary(readMs),
			"aggregate_guest_read_mib": (c - failed) * readBlocks * 4,
		}
		if len(errSamp) > 0 {
			tier["sample_errors"] = errSamp
		}
		if md := computeVolumeMetricsDelta(mBefore, mAfter); md != nil {
			tier["metrics_delta"] = md
		}
		tiers[fmt.Sprintf("%d", c)] = tier
		if failed > 0 {
			return map[string]any{"status": "failed", "tiers": tiers}, fmt.Errorf("rox-fanout c=%d had %d/%d failures", c, failed, c)
		}
	}

	e2fsckExit := 0
	if r.hooks.VolumeOps != nil {
		ck, ckErr := r.hooks.VolumeOps.RunE2fsck(ctx, r.cfg.VolumeStoreRoot, claim)
		if ckErr != nil {
			return nil, ckErr
		}
		e2fsckExit = ck.ExitCode
		if ck.ExitCode != 0 {
			return nil, fmt.Errorf("rox-fanout e2fsck exited %d: %s", ck.ExitCode, ck.Output)
		}
	}
	return map[string]any{"status": "passed", "volume_size": r.cfg.ROXVolumeSize, "e2fsck_exit": e2fsckExit, "tiers": tiers}, nil
}

// ---------------------------------------------------------------------------
// Scenario 5: High-Density Ramp (2C-3)
// ---------------------------------------------------------------------------

func (r *volumeBenchRunner) runDensityRampScenario(ctx context.Context, _ RunContext) (map[string]any, error) {
	steps := append([]int(nil), r.cfg.DensitySteps...)
	sort.Ints(steps)

	type liveVM struct {
		id    string
		execd *opensandbox.ExecdClient
	}
	var live []liveVM
	defer func() {
		var dwg sync.WaitGroup
		sem := make(chan struct{}, 32)
		for _, vm := range live {
			dwg.Add(1)
			go func(id string) {
				defer dwg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				r.client.BestEffortDelete(id)
			}(vm.id)
		}
		dwg.Wait()
		r.notePeak(0)
	}()

	plateaus := make(map[string]any, len(steps))
	var failedTotal int
	var probeErrsTotal int
	batchConc := max(r.cfg.DensityBatchConcurrency, 1)

	for _, target := range steps {
		toAdd := target - len(live)
		if toAdd <= 0 {
			continue
		}
		tStep := time.Now()
		var (
			mu      sync.Mutex
			readyMs []float64
			stepErr int
		)
		baseIdx := len(live)
		sem := make(chan struct{}, batchConc)
		var wg sync.WaitGroup
		for i := 0; i < toAdd; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				claim := fmt.Sprintf("%s-den-%04d", r.tag, baseIdx+idx)
				vols := []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, claim, r.cfg.StorageClass, "1Gi", true, true, false)}
				res, err := r.createVolumeSandbox(ctx, vols, true)
				r.recordOp("density_create", res, err)
				mu.Lock()
				if err != nil {
					stepErr++
					failedTotal++
					if res != nil && res.SandboxID != "" {
						live = append(live, liveVM{id: res.SandboxID})
					}
				} else {
					live = append(live, liveVM{id: res.SandboxID, execd: res.Execd})
					readyMs = append(readyMs, res.FirstPingMs)
				}
				mu.Unlock()
			}(i)
		}
		wg.Wait()
		rampS := time.Since(tStep).Seconds()
		r.notePeak(len(live))

		// Hold window + sample /ping and volume I/O across up to 20 live sandboxes
		holdEnd := time.Now().Add(time.Duration(r.cfg.DensityHoldSeconds) * time.Second)
		var pingMs, ioMs []float64
		probeErrs := 0
		sampleCount := min(20, len(live))
		for {
			for i := 0; i < sampleCount; i++ {
				vm := live[(i*len(live))/max(sampleCount, 1)]
				if vm.execd == nil {
					continue
				}
				tp := time.Now()
				if err := vm.execd.Ping(ctx); err != nil {
					probeErrs++
					probeErrsTotal++
					r.recordSimpleOp("density_probe_ping", msSince(tp), err)
				} else {
					pingMs = append(pingMs, msSince(tp))
				}
				ti := time.Now()
				if _, err := r.client.ExecCommandWithRetry(ctx, vm.execd, fmt.Sprintf("echo tick > %s/probe.txt && cat %s/probe.txt", r.cfg.MountPath, r.cfg.MountPath), 2, 100*time.Millisecond); err != nil {
					probeErrs++
					probeErrsTotal++
					r.recordSimpleOp("density_probe_io", msSince(ti), err)
				} else {
					ioMs = append(ioMs, msSince(ti))
				}
			}
			if time.Now().After(holdEnd) || ctx.Err() != nil {
				break
			}
			if err := sleepWithContext(ctx, 5*time.Second); err != nil {
				break
			}
		}

		pMap := map[string]any{
			"target":         target,
			"live":           len(live),
			"step_errors":    stepErr,
			"step_ramp_s":    math.Round(rampS*100) / 100,
			"ready_ms":       computeLatSummary(readyMs),
			"steady_ping_ms": computeLatSummary(pingMs),
			"steady_io_ms":   computeLatSummary(ioMs),
			"probe_errors":   probeErrs,
		}
		if raw := r.scrapeMetrics(ctx); len(raw) > 0 {
			gauges := make(map[string]map[string]float64, len(raw))
			for n, txt := range raw {
				pm := parseJuiceFSMetrics(txt)
				gauges[n] = map[string]float64{
					"rss_mib":            math.Round(pm["rss_mib"]*10) / 10,
					"open_fds":           pm["open_fds"],
					"fuse_open_handlers": pm["fuse_open_handlers"],
				}
			}
			pMap["node_gauges"] = gauges
		}
		plateaus[fmt.Sprintf("%d", target)] = pMap
	}

	// Measure full teardown wall time
	tDrain := time.Now()
	var (
		dwg       sync.WaitGroup
		drainErrs atomic.Int64
	)
	sem := make(chan struct{}, 32)
	for _, vm := range live {
		dwg.Add(1)
		go func(id string) {
			defer dwg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			td := time.Now()
			if _, dErr := r.client.DeleteAndWaitGone(ctx, id, 180*time.Second); dErr != nil {
				drainErrs.Add(1)
				r.recordSimpleOp("density_drain", msSince(td), dErr)
			}
		}(vm.id)
	}
	dwg.Wait()
	drainS := time.Since(tDrain).Seconds()
	drainErrCount := drainErrs.Load()
	live = nil
	r.notePeak(0)

	out := map[string]any{
		"status":             "passed",
		"create_errors":      failedTotal,
		"probe_errors_total": probeErrsTotal,
		"drain_errors":       drainErrCount,
		"drain_wall_s":       math.Round(drainS*100) / 100,
		"plateaus":           plateaus,
	}
	if failedTotal > 0 || probeErrsTotal > 0 || drainErrCount > 0 {
		out["status"] = "failed"
		return out, fmt.Errorf("density-ramp failed (create_errors=%d, probe_errors=%d, drain_errors=%d)", failedTotal, probeErrsTotal, drainErrCount)
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Scenario 6: 4-Stream Mixed Soak (Phase 3)
// ---------------------------------------------------------------------------

func (r *volumeBenchRunner) runMixedSoakScenario(ctx context.Context, _ RunContext) (map[string]any, error) {
	soakDur := time.Duration(r.cfg.SoakDurationSeconds) * time.Second
	soakCtx, cancel := context.WithTimeout(ctx, soakDur)
	defer cancel()

	mBefore := r.scrapeMetrics(ctx)

	var (
		mu             sync.Mutex
		s1AutoOK       int64
		s1PoolOK       int64
		s1B2BOK        int64
		s1False409     int64
		s2PROK         int64
		s2SnapOK       int64
		s3ROXReadsOK   int64
		s3VersionBumps int64
		s3StaleReads   int64
		s4BlkOK        int64
		s4SyncOK       int64
		s4E2fsckOK     int64
		streamErrors   []string

		s1AutoLat []float64
		s1PoolLat []float64
		s2PLat    []float64
		s2RLat    []float64
		s2SnapLat []float64
		s3Ready   []float64
		s3Read    []float64
		s4Cycle   []float64
	)

	recordErr := func(msg string) {
		mu.Lock()
		if len(streamErrors) < 20 {
			streamErrors = append(streamErrors, msg)
		}
		mu.Unlock()
	}

	// Stream 1: Lifecycle churn (50% fresh autoDelete + 50% pooled persistent claims with back-to-back Delete->Create)
	poolSize := max(16, r.cfg.SoakStream1Workers*12)
	poolCh := make(chan string, poolSize)
	for i := 0; i < poolSize; i++ {
		c := fmt.Sprintf("%s-s1p-%03d", r.tag, i)
		r.trackClaim(c)
		poolCh <- c
	}

	var wg sync.WaitGroup
	for w := 0; w < r.cfg.SoakStream1Workers; w++ {
		wg.Add(1)
		go func(workerIdx int) {
			defer wg.Done()
			iter := 0
			for soakCtx.Err() == nil {
				iter++
				if iter%2 == 1 {
					claim := fmt.Sprintf("%s-s1a-%d-%d", r.tag, workerIdx, iter)
					vols := []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, claim, r.cfg.StorageClass, "1Gi", true, true, false)}
					res, err := r.createVolumeSandbox(soakCtx, vols, true)
					if soakCtx.Err() != nil {
						if res != nil && res.SandboxID != "" {
							r.client.BestEffortDelete(res.SandboxID)
						}
						return
					}
					r.recordOp("soak_s1_auto", res, err)
					if err != nil {
						recordErr(fmt.Sprintf("s1-auto: %v", err))
						if res != nil && res.SandboxID != "" {
							r.client.BestEffortDelete(res.SandboxID)
						}
						continue
					}
					_, _ = r.client.DeleteAndWaitGone(context.Background(), res.SandboxID, 90*time.Second)
					atomic.AddInt64(&s1AutoOK, 1)
					mu.Lock()
					s1AutoLat = append(s1AutoLat, res.FirstPingMs)
					mu.Unlock()
				} else {
					claim := <-poolCh
					vols := []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, claim, r.cfg.StorageClass, "1Gi", true, false, false)}
					res, err := r.createVolumeSandbox(soakCtx, vols, true)
					if soakCtx.Err() != nil {
						if res != nil && res.SandboxID != "" {
							r.client.BestEffortDelete(res.SandboxID)
						}
						poolCh <- claim
						return
					}
					r.recordOp("soak_s1_pool", res, err)
					if err != nil {
						if res != nil && res.StatusCode == 409 {
							atomic.AddInt64(&s1False409, 1)
						}
						recordErr(fmt.Sprintf("s1-pool %s: %v", claim, err))
						if res != nil && res.SandboxID != "" {
							r.client.BestEffortDelete(res.SandboxID)
						}
						poolCh <- claim
						continue
					}
					_, _ = r.client.DeleteAndWaitGone(context.Background(), res.SandboxID, 90*time.Second)
					atomic.AddInt64(&s1PoolOK, 1)
					mu.Lock()
					s1PoolLat = append(s1PoolLat, res.FirstPingMs)
					mu.Unlock()

					// Every 4th pool cycle: immediate back-to-back reattach on same claim
					if iter%8 == 0 && soakCtx.Err() == nil {
						res2, err2 := r.createVolumeSandbox(soakCtx, vols, true)
						if soakCtx.Err() == nil {
							r.recordOp("soak_s1_b2b", res2, err2)
							if err2 != nil {
								if res2 != nil && res2.StatusCode == 409 {
									atomic.AddInt64(&s1False409, 1)
								}
								recordErr(fmt.Sprintf("s1-b2b %s: %v", claim, err2))
							} else {
								atomic.AddInt64(&s1B2BOK, 1)
								mu.Lock()
								s1PoolLat = append(s1PoolLat, res2.FirstPingMs)
								mu.Unlock()
							}
						}
						if res2 != nil && res2.SandboxID != "" {
							_, _ = r.client.DeleteAndWaitGone(context.Background(), res2.SandboxID, 90*time.Second)
						}
					}
					poolCh <- claim
				}
			}
		}(w)
	}

	// Stream 2: Persistent workspaces (SHA chain + open-fd Pause/Resume + rootfsOnly snapshot restore)
	for ws := 0; ws < r.cfg.SoakStream2Workspaces; ws++ {
		wg.Add(1)
		go func(wsIdx int) {
			defer wg.Done()
			claim := fmt.Sprintf("%s-s2ws-%02d", r.tag, wsIdx)
			r.trackClaim(claim)
			vols := []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, claim, r.cfg.StorageClass, "1Gi", true, false, false)}
			h, err := r.createVolumeSandbox(soakCtx, vols, true)
			if err != nil {
				if soakCtx.Err() == nil {
					recordErr(fmt.Sprintf("s2-ws%d create: %v", wsIdx, err))
				}
				if h != nil && h.SandboxID != "" {
					r.client.BestEffortDelete(h.SandboxID)
				}
				return
			}
			curID := h.SandboxID
			curExecd := h.Execd
			var pendingSnaps []string
			defer func() {
				if curID != "" {
					_, _ = r.client.DeleteAndWaitGone(context.Background(), curID, 90*time.Second)
				}
				for _, sid := range pendingSnaps {
					r.client.BestEffortDeleteSnapshot(sid)
				}
			}()

			cycle := 0
			for soakCtx.Err() == nil {
				cycle++
				// Append 1 MiB + compute SHA-256 chain
				appCmd := fmt.Sprintf("dd if=/dev/urandom bs=1M count=1 status=none >> %s/chain.bin && sync && sha256sum %s/chain.bin | awk '{print $1}'", r.cfg.MountPath, r.cfg.MountPath)
				wr, wErr := r.client.ExecCommandWithRetry(soakCtx, curExecd, appCmd, 3, 200*time.Millisecond)
				if wErr != nil {
					if soakCtx.Err() == nil {
						recordErr(fmt.Sprintf("s2-ws%d append: %v", wsIdx, wErr))
					}
					return
				}
				wantSHA := strings.TrimSpace(wr.Stdout)

				pr, pErr := r.client.Pause(soakCtx, curID, r.poll, 120*time.Second)
				if pErr != nil {
					if soakCtx.Err() == nil {
						recordErr(fmt.Sprintf("s2-ws%d pause: %v", wsIdx, pErr))
					}
					return
				}
				rr, rErr := r.client.Resume(soakCtx, curID, r.poll, 120*time.Second)
				if rErr != nil {
					if soakCtx.Err() == nil {
						recordErr(fmt.Sprintf("s2-ws%d resume: %v", wsIdx, rErr))
					}
					return
				}
				curExecd = rr.Execd
				ver, vErr := r.client.ExecCommandWithRetry(soakCtx, curExecd, fmt.Sprintf("sha256sum %s/chain.bin | awk '{print $1}'", r.cfg.MountPath), 3, 200*time.Millisecond)
				if vErr != nil || strings.TrimSpace(ver.Stdout) != wantSHA {
					if soakCtx.Err() == nil {
						recordErr(fmt.Sprintf("s2-ws%d sha verify failed: err=%v", wsIdx, vErr))
					}
					return
				}
				atomic.AddInt64(&s2PROK, 1)
				r.recordSimpleOp("soak_s2_pr", pr.TotalMs+rr.FirstPingMs, nil)
				mu.Lock()
				s2PLat = append(s2PLat, pr.TotalMs)
				s2RLat = append(s2RLat, rr.FirstPingMs)
				mu.Unlock()

				// Every 3rd cycle: rootfsOnly snapshot -> delete -> clone with same volume claim
				if cycle%3 == 0 && soakCtx.Err() == nil {
					if wRunErr := r.client.WaitRunning(soakCtx, curID, 50*time.Millisecond, 30*time.Second); wRunErr != nil {
						if soakCtx.Err() == nil {
							recordErr(fmt.Sprintf("s2-ws%d wait-running before snapshot: %v", wsIdx, wRunErr))
						}
						return
					}
					tSnap := time.Now()
					snap, sErr := r.client.Lifecycle().CreateSnapshot(soakCtx, curID, opensandbox.CreateSnapshotRequest{
						Mode: opensandbox.SnapshotModeRootfsOnly,
					})
					if sErr != nil {
						if soakCtx.Err() == nil {
							recordErr(fmt.Sprintf("s2-ws%d create snapshot: %v", wsIdx, sErr))
						}
						return
					}
					_, wsErr := r.client.WaitSnapshotConsumable(soakCtx, snap.ID, 100*time.Millisecond)
					snapMs := msSince(tSnap)
					if wsErr != nil {
						r.client.BestEffortDeleteSnapshot(snap.ID)
						if soakCtx.Err() == nil {
							recordErr(fmt.Sprintf("s2-ws%d wait snapshot consumable (%s): %v", wsIdx, snap.ID, wsErr))
						}
						return
					}
					_, _ = r.client.DeleteAndWaitGone(context.Background(), curID, 90*time.Second)
					curID = ""
					clRes, clErr := r.client.CreateSandbox(soakCtx, CreateOptions{
						SnapshotID:            snap.ID,
						TimeoutSeconds:        r.cfg.SandboxTimeoutSeconds,
						Volumes:               []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, claim, "", "", false, false, false)},
						ReadinessPollInterval: r.poll,
						ReadyTimeout:          120 * time.Second,
						SkipFirstExec:         true,
					})
					pendingSnaps = append(pendingSnaps, snap.ID)
					if clErr != nil {
						if soakCtx.Err() == nil {
							recordErr(fmt.Sprintf("s2-ws%d snap clone: %v", wsIdx, clErr))
						}
						if clRes != nil && clRes.SandboxID != "" {
							r.client.BestEffortDelete(clRes.SandboxID)
						}
						return
					}
					curID = clRes.SandboxID
					curExecd = clRes.Execd
					ver2, v2Err := r.client.ExecCommandWithRetry(soakCtx, curExecd, fmt.Sprintf("sha256sum %s/chain.bin | awk '{print $1}'", r.cfg.MountPath), 3, 200*time.Millisecond)
					if v2Err != nil || strings.TrimSpace(ver2.Stdout) != wantSHA {
						if soakCtx.Err() == nil {
							recordErr(fmt.Sprintf("s2-ws%d post-clone sha mismatch: %v", wsIdx, v2Err))
						}
						return
					}
					atomic.AddInt64(&s2SnapOK, 1)
					mu.Lock()
					s2SnapLat = append(s2SnapLat, snapMs)
					mu.Unlock()
				}
				_ = sleepWithContext(soakCtx, 2*time.Second)
			}
		}(ws)
	}

	// Stream 3: Shared 10Gi ROX dataset + mid-soak RWO version bump (v1 -> v2)
	wg.Add(1)
	go func() {
		defer wg.Done()
		roxClaim := fmt.Sprintf("%s-s3rox", r.tag)
		r.trackClaim(roxClaim)
		writeVersion := func(ver string, create bool) error {
			vols := []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, roxClaim, r.cfg.StorageClass, r.cfg.ROXVolumeSize, create, false, false)}
			hw, err := r.createVolumeSandbox(context.Background(), vols, true)
			if err != nil {
				if hw != nil && hw.SandboxID != "" {
					r.client.BestEffortDelete(hw.SandboxID)
				}
				return err
			}
			cmd := fmt.Sprintf("echo %s > %s/version.txt && dd if=/dev/urandom of=%s/data.bin bs=1M count=32 status=none && sync", ver, r.cfg.MountPath, r.cfg.MountPath)
			_, eErr := r.client.ExecCommandWithRetry(context.Background(), hw.Execd, cmd, 3, 200*time.Millisecond)
			_, dErr := r.client.DeleteAndWaitGone(context.Background(), hw.SandboxID, 90*time.Second)
			if eErr != nil {
				return eErr
			}
			return dErr
		}
		if err := writeVersion("v1", true); err != nil {
			recordErr(fmt.Sprintf("s3 seed v1: %v", err))
			return
		}
		curVer := "v1"
		bumped := false
		bumpAt := time.Now().Add(soakDur / 2)

		for soakCtx.Err() == nil {
			if !bumped && time.Now().After(bumpAt) {
				if err := writeVersion("v2", false); err != nil {
					recordErr(fmt.Sprintf("s3 bump v2: %v", err))
					return
				}
				if r.hooks.VolumeOps != nil {
					if ck, ckErr := r.hooks.VolumeOps.RunE2fsck(context.Background(), r.cfg.VolumeStoreRoot, roxClaim); ckErr != nil || ck.ExitCode != 0 {
						recordErr(fmt.Sprintf("s3 bump e2fsck failed: err=%v rc=%v", ckErr, ck))
						return
					}
				}
				curVer = "v2"
				bumped = true
				atomic.AddInt64(&s3VersionBumps, 1)
			}

			roxVols := []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, roxClaim, "", "", false, false, true)}
			var rwg sync.WaitGroup
			for i := 0; i < r.cfg.SoakStream3Readers; i++ {
				rwg.Add(1)
				go func() {
					defer rwg.Done()
					if soakCtx.Err() != nil {
						return
					}
					hr, err := r.createVolumeSandbox(soakCtx, roxVols, true)
					if soakCtx.Err() != nil {
						if hr != nil && hr.SandboxID != "" {
							r.client.BestEffortDelete(hr.SandboxID)
						}
						return
					}
					r.recordOp("soak_s3_rox", hr, err)
					if err != nil {
						recordErr(fmt.Sprintf("s3 rox create: %v", err))
						if hr != nil && hr.SandboxID != "" {
							r.client.BestEffortDelete(hr.SandboxID)
						}
						return
					}
					tR := time.Now()
					ro, rErr := r.client.ExecCommandWithRetry(soakCtx, hr.Execd, fmt.Sprintf("cat %s/version.txt && sha256sum %s/data.bin >/dev/null", r.cfg.MountPath, r.cfg.MountPath), 3, 200*time.Millisecond)
					readMs := msSince(tR)
					_, _ = r.client.DeleteAndWaitGone(context.Background(), hr.SandboxID, 90*time.Second)
					if rErr != nil {
						if soakCtx.Err() == nil {
							recordErr(fmt.Sprintf("s3 rox read: %v", rErr))
						}
						return
					}
					if strings.TrimSpace(ro.Stdout) != curVer {
						atomic.AddInt64(&s3StaleReads, 1)
						recordErr(fmt.Sprintf("s3 stale read: want %s got %q", curVer, strings.TrimSpace(ro.Stdout)))
						return
					}
					atomic.AddInt64(&s3ROXReadsOK, 1)
					mu.Lock()
					s3Ready = append(s3Ready, hr.FirstPingMs)
					s3Read = append(s3Read, readMs)
					mu.Unlock()
				}()
			}
			rwg.Wait()
			_ = sleepWithContext(soakCtx, 2*time.Second)
		}
	}()

	// Stream 4: Heavy write + SQLite WAL across fsb-blk & fsb-blk-sync + post-soak e2fsck
	s4Classes := []string{r.cfg.StorageClass}
	if r.cfg.SyncStorageClass != "" {
		s4Classes = append(s4Classes, r.cfg.SyncStorageClass)
	}
	var s4Claims []string
	for scIdx, sc := range s4Classes {
		for i := 0; i < r.cfg.SoakStream4ClaimsPerSC; i++ {
			claim := fmt.Sprintf("%s-s4-%d-%02d", r.tag, scIdx, i)
			r.trackClaim(claim)
			s4Claims = append(s4Claims, claim)
			wg.Add(1)
			go func(storageClass, claimName string, isSync bool) {
				defer wg.Done()
				vols := []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, claimName, storageClass, "10Gi", true, false, false)}
				h, err := r.createVolumeSandbox(soakCtx, vols, true)
				if err != nil {
					if soakCtx.Err() == nil {
						recordErr(fmt.Sprintf("s4 %s create: %v", claimName, err))
					}
					if h != nil && h.SandboxID != "" {
						r.client.BestEffortDelete(h.SandboxID)
					}
					return
				}
				defer func() {
					_, _ = r.client.DeleteAndWaitGone(context.Background(), h.SandboxID, 90*time.Second)
				}()
				cycleCmd := fmt.Sprintf(`python3 - <<'PY'
import os, random, sqlite3, time
t0 = time.monotonic()
p = %q + "/rand.bin"
fd = os.open(p, os.O_CREAT | os.O_RDWR, 0o644)
try:
    for _ in range(16):
        off = random.randint(0, 1024) * 4096
        os.pwrite(fd, os.urandom(4096), off)
    os.fdatasync(fd)
finally:
    os.close(fd)
conn = sqlite3.connect(%q + "/soak.db")
conn.execute("PRAGMA journal_mode=WAL")
conn.execute("CREATE TABLE IF NOT EXISTS t(k INTEGER PRIMARY KEY, v TEXT)")
for _ in range(20):
    conn.execute("INSERT OR REPLACE INTO t VALUES (?, ?)", (random.randint(0, 500), "v"*128))
conn.commit()
assert conn.execute("PRAGMA integrity_check").fetchone()[0] == "ok"
conn.close()
print(round((time.monotonic() - t0) * 1000.0, 2))
PY`, r.cfg.MountPath, r.cfg.MountPath)
				for soakCtx.Err() == nil {
					er, eErr := r.client.ExecCommandWithRetry(soakCtx, h.Execd, cycleCmd, 3, 200*time.Millisecond)
					if eErr != nil {
						if soakCtx.Err() == nil {
							recordErr(fmt.Sprintf("s4 %s cycle: %v", claimName, eErr))
						}
						return
					}
					var ms float64
					_, _ = fmt.Sscanf(strings.TrimSpace(er.Stdout), "%f", &ms)
					if isSync {
						atomic.AddInt64(&s4SyncOK, 1)
					} else {
						atomic.AddInt64(&s4BlkOK, 1)
					}
					r.recordSimpleOp("soak_s4", ms, nil)
					mu.Lock()
					s4Cycle = append(s4Cycle, ms)
					mu.Unlock()
					_ = sleepWithContext(soakCtx, 500*time.Millisecond)
				}
			}(sc, claim, sc == r.cfg.SyncStorageClass && r.cfg.SyncStorageClass != "")
		}
	}

	wg.Wait()
	mAfter := r.scrapeMetrics(ctx)

	// Offline e2fsck on all Stream 4 claims after clean unmount
	if r.hooks.VolumeOps != nil {
		for _, c := range s4Claims {
			ck, ckErr := r.hooks.VolumeOps.RunE2fsck(context.Background(), r.cfg.VolumeStoreRoot, c)
			if ckErr != nil || ck.ExitCode != 0 {
				recordErr(fmt.Sprintf("s4 e2fsck %s failed: err=%v rc=%v", c, ckErr, ck))
			} else {
				atomic.AddInt64(&s4E2fsckOK, 1)
			}
		}
	}

	totalSoakOps := s1AutoOK + s1PoolOK + s2PROK + s3ROXReadsOK + s3VersionBumps + s4BlkOK + s4SyncOK
	status := "passed"
	if len(streamErrors) > 0 || s1False409 > 0 || s3StaleReads > 0 {
		status = "failed"
	}

	out := map[string]any{
		"status":                status,
		"duration_seconds":      r.cfg.SoakDurationSeconds,
		"total_soak_operations": totalSoakOps,
		"counters": map[string]int64{
			"s1_auto_ok":          s1AutoOK,
			"s1_pool_ok":          s1PoolOK,
			"s1_b2b_ok":           s1B2BOK,
			"s1_false_409":        s1False409,
			"s2_pr_ok":            s2PROK,
			"s2_snap_restore_ok":  s2SnapOK,
			"s3_rox_reads_ok":     s3ROXReadsOK,
			"s3_version_bumps_ok": s3VersionBumps,
			"s3_stale_reads":      s3StaleReads,
			"s4_default_ok":       s4BlkOK,
			"s4_sync_ok":          s4SyncOK,
			"s4_e2fsck_ok":        s4E2fsckOK,
		},
		"latencies_ms": map[string]any{
			"s1_auto_ready_ms": computeLatSummary(s1AutoLat),
			"s1_pool_ready_ms": computeLatSummary(s1PoolLat),
			"s2_pause_ms":      computeLatSummary(s2PLat),
			"s2_resume_ms":     computeLatSummary(s2RLat),
			"s2_snap_ms":       computeLatSummary(s2SnapLat),
			"s3_rox_ready_ms":  computeLatSummary(s3Ready),
			"s3_rox_read_ms":   computeLatSummary(s3Read),
			"s4_cycle_ms":      computeLatSummary(s4Cycle),
		},
	}
	if len(streamErrors) > 0 {
		out["errors"] = streamErrors
	}
	if md := computeVolumeMetricsDelta(mBefore, mAfter); md != nil {
		out["metrics_delta"] = md
	}
	if status == "failed" {
		return out, fmt.Errorf("mixed-soak failed (errors=%d, false_409=%d, stale_reads=%d)", len(streamErrors), s1False409, s3StaleReads)
	}
	return out, nil
}

func lastJSONLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		ln := strings.TrimSpace(lines[i])
		if strings.HasPrefix(ln, "{") && strings.HasSuffix(ln, "}") {
			return ln
		}
	}
	return strings.TrimSpace(s)
}

func parseFioJSON(raw string) map[string]any {
	idx := strings.IndexByte(raw, '{')
	if idx < 0 {
		return map[string]any{"parse_error": "no json payload"}
	}
	var doc struct {
		Jobs []struct {
			Read struct {
				IOPS  float64 `json:"iops"`
				BWKiB float64 `json:"bw"`
				Clat  struct {
					Percentile map[string]float64 `json:"percentile"`
				} `json:"clat_ns"`
			} `json:"read"`
			Write struct {
				IOPS  float64 `json:"iops"`
				BWKiB float64 `json:"bw"`
				Clat  struct {
					Percentile map[string]float64 `json:"percentile"`
				} `json:"clat_ns"`
			} `json:"write"`
		} `json:"jobs"`
	}
	if err := json.Unmarshal([]byte(raw[idx:]), &doc); err != nil || len(doc.Jobs) == 0 {
		return map[string]any{"parse_error": fmt.Sprintf("%v", err)}
	}
	j := doc.Jobs[0]
	return map[string]any{
		"read_iops":    math.Round(j.Read.IOPS*10) / 10,
		"read_mib_s":   math.Round((j.Read.BWKiB/1024.0)*100) / 100,
		"read_p99_ms":  math.Round((j.Read.Clat.Percentile["99.000000"]/1e6)*1000) / 1000,
		"write_iops":   math.Round(j.Write.IOPS*10) / 10,
		"write_mib_s":  math.Round((j.Write.BWKiB/1024.0)*100) / 100,
		"write_p99_ms": math.Round((j.Write.Clat.Percentile["99.000000"]/1e6)*1000) / 1000,
	}
}
