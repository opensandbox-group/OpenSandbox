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
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/report"
)

// FullSnapshotCaseResult records one Full snapshot create + clone benchmark case
// (immediate clone during Publishing, published clone after Succeeded, and optional cross-node clone).
type FullSnapshotCaseResult struct {
	Name                       string  `json:"name"`
	DirtyUpperMiB              int     `json:"dirty_upper_mib"`
	DirtyMemoryMiB             int     `json:"dirty_memory_mib"`
	Incompressible             bool    `json:"incompressible"`
	SourceSandboxID            string  `json:"source_sandbox_id,omitempty"`
	SourceNode                 string  `json:"source_node,omitempty"`
	SnapshotID                 string  `json:"snapshot_id,omitempty"`
	SnapshotInitialReason      string  `json:"snapshot_initial_reason,omitempty"`
	SnapshotAPIAckMs           float64 `json:"snapshot_api_ack_ms"`
	SnapshotPublishedMs        float64 `json:"snapshot_published_ms"`
	ImmediateCloneSandboxID    string  `json:"immediate_clone_sandbox_id,omitempty"`
	ImmediateCloneNode         string  `json:"immediate_clone_node,omitempty"`
	ImmediateCloneAPIAckMs     float64 `json:"immediate_clone_api_ack_ms"`
	ImmediateCloneFirstPingMs  float64 `json:"immediate_clone_first_ping_ms"`
	ImmediateCloneFirstExecMs  float64 `json:"immediate_clone_first_exec_ms"`
	ImmediateCloneDiskVerified bool    `json:"immediate_clone_disk_verified"`
	ImmediateCloneMemVerified  bool    `json:"immediate_clone_mem_verified"`
	PublishedCloneSandboxID    string  `json:"published_clone_sandbox_id,omitempty"`
	PublishedCloneNode         string  `json:"published_clone_node,omitempty"`
	PublishedCloneAPIAckMs     float64 `json:"published_clone_api_ack_ms"`
	PublishedCloneFirstPingMs  float64 `json:"published_clone_first_ping_ms"`
	PublishedCloneFirstExecMs  float64 `json:"published_clone_first_exec_ms"`
	PublishedCloneDiskVerified bool    `json:"published_clone_disk_verified"`
	PublishedCloneMemVerified  bool    `json:"published_clone_mem_verified"`
	CrossNodeCloneSandboxID    string  `json:"cross_node_clone_sandbox_id,omitempty"`
	CrossNodeCloneNode         string  `json:"cross_node_clone_node,omitempty"`
	CrossNodeCloneAPIAckMs     float64 `json:"cross_node_clone_api_ack_ms,omitempty"`
	CrossNodeCloneFirstPingMs  float64 `json:"cross_node_clone_first_ping_ms,omitempty"`
	CrossNodeCloneFirstExecMs  float64 `json:"cross_node_clone_first_exec_ms,omitempty"`
	CrossNodeVerified          bool    `json:"cross_node_verified,omitempty"`
	CrossNodeCloneDiskVerified bool    `json:"cross_node_clone_disk_verified,omitempty"`
	CrossNodeCloneMemVerified  bool    `json:"cross_node_clone_mem_verified,omitempty"`
	Status                     string  `json:"status"` // ok | error
	Error                      string  `json:"error,omitempty"`
}

// FullSnapshotRepeatedRoundResult captures one round of taking repeated Full snapshots
// against the same live sandbox (exposing diffMemory=true -> false degradation across snapshots).
type FullSnapshotRepeatedRoundResult struct {
	Round                 int     `json:"round"`
	SnapshotID            string  `json:"snapshot_id,omitempty"`
	SnapshotInitialReason string  `json:"snapshot_initial_reason,omitempty"`
	SnapshotAPIAckMs      float64 `json:"snapshot_api_ack_ms"`
	SnapshotPublishedMs   float64 `json:"snapshot_published_ms"`
	Status                string  `json:"status"` // ok | error
	Error                 string  `json:"error,omitempty"`
}

// FullSnapshotRepeatedSummary summarizes repeated Full snapshots on one live sandbox.
type FullSnapshotRepeatedSummary struct {
	SourceSandboxID            string                            `json:"source_sandbox_id,omitempty"`
	SourceNode                 string                            `json:"source_node,omitempty"`
	RoundsConfigured           int                               `json:"rounds_configured"`
	RoundsCompleted            int                               `json:"rounds_completed"`
	InitialDirtyUpperMiB       int                               `json:"initial_dirty_upper_mib"`
	DeltaDirtyUpperMiB         int                               `json:"delta_dirty_upper_mib"`
	InitialDirtyMemoryMiB      int                               `json:"initial_dirty_memory_mib"`
	DeltaDirtyMemoryMiB        int                               `json:"delta_dirty_memory_mib"`
	Incompressible             bool                              `json:"incompressible"`
	Round1SnapshotAckMs        float64                           `json:"round1_snapshot_ack_ms,omitempty"`
	SubsequentSnapshotAckP50Ms float64                           `json:"subsequent_snapshot_ack_p50_ms,omitempty"`
	SubsequentSnapshotAckMaxMs float64                           `json:"subsequent_snapshot_ack_max_ms,omitempty"`
	Round1PublishedMs          float64                           `json:"round1_published_ms,omitempty"`
	SubsequentPublishedP50Ms   float64                           `json:"subsequent_published_p50_ms,omitempty"`
	SubsequentPublishedMaxMs   float64                           `json:"subsequent_published_max_ms,omitempty"`
	AckDegradationRatio        float64                           `json:"ack_degradation_ratio,omitempty"`
	LastCloneSandboxID         string                            `json:"last_clone_sandbox_id,omitempty"`
	LastCloneFirstPingMs       float64                           `json:"last_clone_first_ping_ms,omitempty"`
	LastCloneFirstExecMs       float64                           `json:"last_clone_first_exec_ms,omitempty"`
	LastCloneDiskVerified      bool                              `json:"last_clone_disk_verified,omitempty"`
	LastCloneMemVerified       bool                              `json:"last_clone_mem_verified,omitempty"`
	Rounds                     []FullSnapshotRepeatedRoundResult `json:"rounds"`
}

type fullSnapshotSuite struct {
	cfg suiteConfig
}

// NewFullSnapshotSuite returns the Full snapshot create & clone benchmark suite.
func NewFullSnapshotSuite(opts ...SuiteOption) Suite {
	var cfg suiteConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	return &fullSnapshotSuite{cfg: cfg}
}

func (s *fullSnapshotSuite) Name() string { return "full-snapshot" }

func (s *fullSnapshotSuite) Description() string {
	return "Full snapshot create & clone from snapshotId (immediate during Publishing, after Published, cross-node, repeated live snapshots, incompressible dirty upper + guest RAM)"
}

func (s *fullSnapshotSuite) SupportedRuntimes() []string {
	return []string{profile.RuntimeFastSandboxOverlayBD}
}

func (s *fullSnapshotSuite) Run(ctx context.Context, rc RunContext) (*report.SuiteResult, []OperationSample, error) {
	log := loggerFromRunContext(rc)
	hooks := resolveHooks(ctx, s.cfg)
	client := NewBenchClient(rc.SDKConfig, WithClientHooks(hooks), WithClientLogger(log))

	cases := []profile.FullSnapshotCaseSpec{
		{
			Name:           "baseline-0m-0m",
			DirtyUpperMiB:  0,
			DirtyMemoryMiB: 0,
			Incompressible: false,
			CrossNode:      false,
		},
		{
			Name:           "incompressible-512m-1g",
			DirtyUpperMiB:  512,
			DirtyMemoryMiB: 1024,
			Incompressible: true,
			CrossNode:      true,
		},
	}
	var repeatedSpec *profile.FullSnapshotRepeatedSpec
	if rc.Profile != nil && rc.Profile.Suites.FullSnapshot != nil {
		fs := rc.Profile.Suites.FullSnapshot
		if fs.RepeatedSnapshots != nil && fs.RepeatedSnapshots.Rounds > 0 {
			repeatedSpec = fs.RepeatedSnapshots
		}
		if len(fs.Cases) > 0 {
			cases = fs.Cases
		} else if repeatedSpec != nil {
			cases = nil
		}
	}

	templateID, err := client.ResolveTemplateID(ctx, rc.Profile)
	if err != nil {
		return nil, nil, fmt.Errorf("full-snapshot: resolve template: %w", err)
	}
	baseImage := ""
	if rc.Profile != nil {
		baseImage = rc.Profile.Stack.Template.BaseImage
	}
	limits := templateResourceLimits(rc.Profile)
	if templateID != "" {
		if tplInfo, tplErr := client.lifecycle.GetTemplate(ctx, templateID); tplErr == nil && len(tplInfo.ResourceLimits) > 0 {
			limits = tplInfo.ResourceLimits
		}
	}
	pollInterval := defaultReadinessPollInterval

	if hooks.MetricsSnapshotter != nil {
		if err := hooks.MetricsSnapshotter.BeforeSuite(ctx, s.Name()); err != nil {
			log.Warn("metrics snapshotter BeforeSuite failed", "suite", s.Name(), "error", err)
		}
	}

	suiteStart := time.Now().UTC()

	var (
		samples            []OperationSample
		snapAPIAckMs       []float64
		snapPublishedMs    []float64
		immClonePingMs     []float64
		pubClonePingMs     []float64
		crossClonePingMs   []float64
		allClonePingMs     []float64
		allCloneAPIAckMs   []float64
		allCloneExecMs     []float64
		repSnapAPIAckMs    []float64
		repSnapPublishedMs []float64
		errCounts          = make(map[string]int)
		totalOps           int
		succeededOps       int
		failedOps          int
		caseResults        = make([]FullSnapshotCaseResult, 0, len(cases))
	)

	for i, c := range cases {
		if ctx.Err() != nil {
			return nil, samples, ctx.Err()
		}
		if c.Name == "" {
			c.Name = fmt.Sprintf("full-snap-%d-%dm-%dm", i+1, c.DirtyUpperMiB, c.DirtyMemoryMiB)
		}
		caseRes, caseSamples, caseErr := s.runCase(ctx, client, hooks, rc, templateID, baseImage, limits, pollInterval, c)
		caseResults = append(caseResults, caseRes)
		samples = append(samples, caseSamples...)
		totalOps++
		if caseErr != nil {
			failedOps++
			errCode, _, _, _ := ClassifyError(caseErr)
			errCounts[errCode]++
		} else {
			succeededOps++
			snapAPIAckMs = append(snapAPIAckMs, caseRes.SnapshotAPIAckMs)
			snapPublishedMs = append(snapPublishedMs, caseRes.SnapshotPublishedMs)
			immClonePingMs = append(immClonePingMs, caseRes.ImmediateCloneFirstPingMs)
			pubClonePingMs = append(pubClonePingMs, caseRes.PublishedCloneFirstPingMs)
			allCloneAPIAckMs = append(allCloneAPIAckMs, caseRes.ImmediateCloneAPIAckMs, caseRes.PublishedCloneAPIAckMs)
			allClonePingMs = append(allClonePingMs, caseRes.ImmediateCloneFirstPingMs, caseRes.PublishedCloneFirstPingMs)
			allCloneExecMs = append(allCloneExecMs, caseRes.ImmediateCloneFirstExecMs, caseRes.PublishedCloneFirstExecMs)
			if caseRes.CrossNodeVerified {
				crossClonePingMs = append(crossClonePingMs, caseRes.CrossNodeCloneFirstPingMs)
				allCloneAPIAckMs = append(allCloneAPIAckMs, caseRes.CrossNodeCloneAPIAckMs)
				allClonePingMs = append(allClonePingMs, caseRes.CrossNodeCloneFirstPingMs)
				allCloneExecMs = append(allCloneExecMs, caseRes.CrossNodeCloneFirstExecMs)
			}
		}
	}

	var repeatedSummary *FullSnapshotRepeatedSummary
	if repeatedSpec != nil {
		repSum, repSamples, repErrs := s.runRepeatedSnapshots(ctx, client, rc, templateID, baseImage, limits, pollInterval, *repeatedSpec)
		repeatedSummary = repSum
		samples = append(samples, repSamples...)
		for _, r := range repSum.Rounds {
			totalOps++
			if r.Status == "ok" {
				succeededOps++
				repSnapAPIAckMs = append(repSnapAPIAckMs, r.SnapshotAPIAckMs)
				repSnapPublishedMs = append(repSnapPublishedMs, r.SnapshotPublishedMs)
			} else {
				failedOps++
			}
		}
		for k, v := range repErrs {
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

	latencies := map[string]report.LatencyDist{
		"t_api_ack":                    report.ComputeLatencyDist(allCloneAPIAckMs),
		"t_first_ping":                 report.ComputeLatencyDist(allClonePingMs),
		"t_first_exec":                 report.ComputeLatencyDist(allCloneExecMs),
		"t_snapshot_api_ack":           report.ComputeLatencyDist(snapAPIAckMs),
		"t_snapshot_published":         report.ComputeLatencyDist(snapPublishedMs),
		"t_immediate_clone_first_ping": report.ComputeLatencyDist(immClonePingMs),
		"t_published_clone_first_ping": report.ComputeLatencyDist(pubClonePingMs),
	}
	if len(crossClonePingMs) > 0 {
		latencies["t_cross_node_clone_first_ping"] = report.ComputeLatencyDist(crossClonePingMs)
	}
	if len(repSnapAPIAckMs) > 0 {
		latencies["t_repeated_snapshot_api_ack"] = report.ComputeLatencyDist(repSnapAPIAckMs)
		latencies["t_repeated_snapshot_published"] = report.ComputeLatencyDist(repSnapPublishedMs)
	}

	extra := map[string]any{
		"cases": caseResults,
	}
	if repeatedSummary != nil {
		extra["repeated_snapshots"] = repeatedSummary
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

// fullSnapshotCloneResourceLimits removes "disk" from template resourceLimits
// before cloning a Full Snapshot: opensandbox-server requires resourceLimits on
// snapshot restore but fixes resources to the snapshot's recorded cpu/memory
// shape and rejects "disk" with HTTP 400.
func fullSnapshotCloneResourceLimits(limits opensandbox.ResourceLimits) opensandbox.ResourceLimits {
	if len(limits) == 0 {
		return nil
	}
	out := make(opensandbox.ResourceLimits, len(limits))
	for k, v := range limits {
		if k == "disk" {
			continue
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (s *fullSnapshotSuite) runCase(
	ctx context.Context,
	client *BenchClient,
	hooks BenchHooks,
	rc RunContext,
	templateID, baseImage string,
	limits opensandbox.ResourceLimits,
	pollInterval time.Duration,
	cfg profile.FullSnapshotCaseSpec,
) (FullSnapshotCaseResult, []OperationSample, error) {
	res := FullSnapshotCaseResult{
		Name:           cfg.Name,
		DirtyUpperMiB:  cfg.DirtyUpperMiB,
		DirtyMemoryMiB: cfg.DirtyMemoryMiB,
		Incompressible: cfg.Incompressible,
		Status:         "error",
	}
	var samples []OperationSample

	src, err := client.CreateSandbox(ctx, CreateOptions{
		TemplateID:            templateID,
		Image:                 baseImage,
		ResourceLimits:        limits,
		ReadinessPollInterval: pollInterval,
		SkipFirstExec:         true,
		Metadata: map[string]string{
			"bench-suite":  s.Name(),
			"bench-run-id": rc.RunID,
			"bench-case":   cfg.Name,
		},
	})
	if src != nil && src.SandboxID != "" {
		res.SourceSandboxID = src.SandboxID
		defer client.BestEffortDelete(src.SandboxID)
	}
	if err != nil {
		res.Error = fmt.Sprintf("create source sandbox: %v", err)
		samples = append(samples, newOperationSample("full_snapshot_src_create_"+cfg.Name, res.SourceSandboxID, 0, "", err))
		return res, samples, err
	}
	res.SourceNode, _ = client.GetSandboxNode(ctx, src.SandboxID)

	marker := fmt.Sprintf("osb-fullsnap-%s-%d", cfg.Name, time.Now().UnixNano())
	if err := preparePauseState(ctx, client, src.Execd, marker, cfg.DirtyUpperMiB, cfg.DirtyMemoryMiB, cfg.Incompressible); err != nil {
		res.Error = fmt.Sprintf("prepare source state: %v", err)
		samples = append(samples, newOperationSample("full_snapshot_prepare_"+cfg.Name, src.SandboxID, 0, "", err))
		return res, samples, err
	}

	// Wait until the control plane reports StateRunning before calling CreateSnapshot
	// (guest /ping can succeed slightly before the Sandbox CR status reaches Running).
	runCtx, runCancel := context.WithTimeout(ctx, 15*time.Second)
	running := false
	for runCtx.Err() == nil {
		if info, gErr := client.lifecycle.GetSandbox(runCtx, src.SandboxID); gErr == nil && info.Status.State == opensandbox.StateRunning {
			running = true
			break
		}
		_ = sleepWithContext(runCtx, 100*time.Millisecond)
	}
	runCancel()
	if !running {
		err := fmt.Errorf("source sandbox %s did not reach Running within 15s before snapshot", src.SandboxID)
		res.Error = err.Error()
		samples = append(samples, newOperationSample("full_snapshot_wait_running_"+cfg.Name, src.SandboxID, 0, "", err))
		return res, samples, err
	}

	// 1) Create Full snapshot.
	snapStart := time.Now()
	snapName := fmt.Sprintf("bench-fullsnap-%s-%d", cfg.Name, time.Now().UnixNano())
	snapInfo, err := client.lifecycle.CreateSnapshot(ctx, src.SandboxID, opensandbox.CreateSnapshotRequest{
		Name: snapName,
		Mode: opensandbox.SnapshotModeFull,
	})
	res.SnapshotAPIAckMs = msSince(snapStart)
	samples = append(samples, newOperationSample("full_snapshot_create_"+cfg.Name, src.SandboxID, res.SnapshotAPIAckMs, "", err))
	if err != nil {
		res.Error = fmt.Sprintf("create full snapshot: %v", err)
		return res, samples, err
	}
	res.SnapshotID = snapInfo.ID
	res.SnapshotInitialReason = snapInfo.Status.Reason
	defer client.BestEffortDeleteSnapshot(snapInfo.ID)

	// Observe remote publication independently so immediate-clone creation/verification latency
	// never inflates t_snapshot_published.
	type pubOutcome struct {
		ms  float64
		err error
	}
	pubCh := make(chan pubOutcome, 1)
	pubCtx, pubCancel := context.WithTimeout(ctx, defaultPauseTimeout)
	defer pubCancel()
	go func() {
		_, pErr := client.WaitSnapshotPublished(pubCtx, snapInfo.ID, pollInterval)
		pubCh <- pubOutcome{ms: msSince(snapStart), err: pErr}
	}()

	// Ensure snapshot is consumable (State == Ready, allowing FSEP-0007's local Publishing state)
	// before issuing the immediate clone so non-FSEP-0007 servers returning Creating don't 409.
	if snapInfo.Status.State != opensandbox.SnapshotStateReady {
		consCtx, consCancel := context.WithTimeout(ctx, defaultPauseTimeout)
		consInfo, cErr := client.WaitSnapshotConsumable(consCtx, snapInfo.ID, pollInterval)
		consCancel()
		if cErr != nil {
			res.Error = fmt.Sprintf("wait full snapshot consumable: %v", cErr)
			samples = append(samples, newOperationSample("full_snapshot_wait_consumable_"+cfg.Name, src.SandboxID, msSince(snapStart), "", cErr))
			return res, samples, cErr
		}
		res.SnapshotAPIAckMs = msSince(snapStart)
		res.SnapshotInitialReason = consInfo.Status.Reason
	}

	// 2) Immediate clone from snapshotId (consumes locally during Publishing on FSEP-0007).
	immStart := time.Now()
	immClone, err := client.CreateSandbox(ctx, CreateOptions{
		SnapshotID:            snapInfo.ID,
		ResourceLimits:        fullSnapshotCloneResourceLimits(limits),
		ReadinessPollInterval: pollInterval,
		SkipFirstExec:         true,
		Metadata: map[string]string{
			"bench-suite":  s.Name(),
			"bench-run-id": rc.RunID,
			"bench-case":   cfg.Name,
			"bench-phase":  "immediate-clone",
		},
	})
	if immClone != nil && immClone.SandboxID != "" {
		res.ImmediateCloneSandboxID = immClone.SandboxID
		res.ImmediateCloneAPIAckMs = immClone.APIAckMs
		res.ImmediateCloneFirstPingMs = immClone.FirstPingMs
		defer client.BestEffortDelete(immClone.SandboxID)
	}
	if err != nil {
		res.Error = fmt.Sprintf("immediate clone from full snapshot: %v", err)
		samples = append(samples, newOperationSample("full_snapshot_immediate_clone_"+cfg.Name, res.ImmediateCloneSandboxID, res.ImmediateCloneFirstPingMs, "", err))
		return res, samples, err
	}
	res.ImmediateCloneNode, _ = client.GetSandboxNode(ctx, immClone.SandboxID)
	diskOK, memOK, vErr := verifyRestoredState(ctx, client, immClone.Execd, marker)
	res.ImmediateCloneFirstExecMs = msSince(immStart)
	res.ImmediateCloneDiskVerified = diskOK
	res.ImmediateCloneMemVerified = memOK
	samples = append(samples, newOperationSample("full_snapshot_immediate_clone_"+cfg.Name, immClone.SandboxID, res.ImmediateCloneFirstPingMs, "", vErr))
	if vErr != nil {
		res.Error = fmt.Sprintf("verify immediate clone: %v", vErr)
		return res, samples, vErr
	}

	// 3) Await independent remote publication completion, then clone again.
	pubRes := <-pubCh
	res.SnapshotPublishedMs = pubRes.ms
	if pubRes.err != nil {
		res.Error = fmt.Sprintf("wait full snapshot published: %v", pubRes.err)
		samples = append(samples, newOperationSample("full_snapshot_wait_published_"+cfg.Name, src.SandboxID, res.SnapshotPublishedMs, "", pubRes.err))
		return res, samples, pubRes.err
	}

	pubStart := time.Now()
	pubClone, err := client.CreateSandbox(ctx, CreateOptions{
		SnapshotID:            snapInfo.ID,
		ResourceLimits:        fullSnapshotCloneResourceLimits(limits),
		ReadinessPollInterval: pollInterval,
		SkipFirstExec:         true,
		Metadata: map[string]string{
			"bench-suite":  s.Name(),
			"bench-run-id": rc.RunID,
			"bench-case":   cfg.Name,
			"bench-phase":  "published-clone",
		},
	})
	if pubClone != nil && pubClone.SandboxID != "" {
		res.PublishedCloneSandboxID = pubClone.SandboxID
		res.PublishedCloneAPIAckMs = pubClone.APIAckMs
		res.PublishedCloneFirstPingMs = pubClone.FirstPingMs
		defer client.BestEffortDelete(pubClone.SandboxID)
	}
	if err != nil {
		res.Error = fmt.Sprintf("published clone from full snapshot: %v", err)
		samples = append(samples, newOperationSample("full_snapshot_published_clone_"+cfg.Name, res.PublishedCloneSandboxID, res.PublishedCloneFirstPingMs, "", err))
		return res, samples, err
	}
	res.PublishedCloneNode, _ = client.GetSandboxNode(ctx, pubClone.SandboxID)
	diskOK, memOK, vErr = verifyRestoredState(ctx, client, pubClone.Execd, marker)
	res.PublishedCloneFirstExecMs = msSince(pubStart)
	res.PublishedCloneDiskVerified = diskOK
	res.PublishedCloneMemVerified = memOK
	samples = append(samples, newOperationSample("full_snapshot_published_clone_"+cfg.Name, pubClone.SandboxID, res.PublishedCloneFirstPingMs, "", vErr))
	if vErr != nil {
		res.Error = fmt.Sprintf("verify published clone: %v", vErr)
		return res, samples, vErr
	}

	// 4) Optional cross-node clone after Published (isolates sourceNode so clone must pull remotely on another Fastlet).
	if cfg.CrossNode {
		if hooks.NodeIsolator == nil || res.SourceNode == "" {
			err := fmt.Errorf("cross-node full-snapshot clone requires NodeIsolator hook and resolved source node (isolator=%v, source_node=%q)", hooks.NodeIsolator != nil, res.SourceNode)
			res.Error = err.Error()
			samples = append(samples, newOperationSample("full_snapshot_cross_node_clone_"+cfg.Name, "", 0, "", err))
			return res, samples, err
		}
		restore, isoErr := hooks.NodeIsolator.IsolateNodeFastlets(ctx, res.SourceNode)
		if isoErr != nil {
			res.Error = fmt.Sprintf("isolate source node %s for cross-node clone: %v", res.SourceNode, isoErr)
			return res, samples, isoErr
		}
		if restore != nil {
			defer func() {
				rCtx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
				defer cancel()
				_ = restore(rCtx)
			}()
		}

		cnStart := time.Now()
		cnClone, err := client.CreateSandbox(ctx, CreateOptions{
			SnapshotID:            snapInfo.ID,
			ResourceLimits:        fullSnapshotCloneResourceLimits(limits),
			ReadinessPollInterval: pollInterval,
			SkipFirstExec:         true,
			Metadata: map[string]string{
				"bench-suite":  s.Name(),
				"bench-run-id": rc.RunID,
				"bench-case":   cfg.Name,
				"bench-phase":  "cross-node-clone",
			},
		})
		if cnClone != nil && cnClone.SandboxID != "" {
			res.CrossNodeCloneSandboxID = cnClone.SandboxID
			res.CrossNodeCloneAPIAckMs = cnClone.APIAckMs
			res.CrossNodeCloneFirstPingMs = cnClone.FirstPingMs
			defer client.BestEffortDelete(cnClone.SandboxID)
		}
		if err != nil {
			res.Error = fmt.Sprintf("cross-node clone from full snapshot: %v", err)
			samples = append(samples, newOperationSample("full_snapshot_cross_node_clone_"+cfg.Name, res.CrossNodeCloneSandboxID, res.CrossNodeCloneFirstPingMs, "", err))
			return res, samples, err
		}
		res.CrossNodeCloneNode, _ = client.GetSandboxNode(ctx, cnClone.SandboxID)
		if res.CrossNodeCloneNode == "" || res.CrossNodeCloneNode == res.SourceNode {
			err := fmt.Errorf("cross-node full-snapshot clone assertion failed: source_node=%q clone_node=%q", res.SourceNode, res.CrossNodeCloneNode)
			res.Error = err.Error()
			samples = append(samples, newOperationSample("full_snapshot_cross_node_clone_"+cfg.Name, cnClone.SandboxID, res.CrossNodeCloneFirstPingMs, "", err))
			return res, samples, err
		}
		res.CrossNodeVerified = true
		diskOK, memOK, vErr = verifyRestoredState(ctx, client, cnClone.Execd, marker)
		res.CrossNodeCloneFirstExecMs = msSince(cnStart)
		res.CrossNodeCloneDiskVerified = diskOK
		res.CrossNodeCloneMemVerified = memOK
		samples = append(samples, newOperationSample("full_snapshot_cross_node_clone_"+cfg.Name, cnClone.SandboxID, res.CrossNodeCloneFirstPingMs, "", vErr))
		if vErr != nil {
			res.Error = fmt.Sprintf("verify cross-node clone: %v", vErr)
			return res, samples, vErr
		}
	}

	res.Status = "ok"
	return res, samples, nil
}

func (s *fullSnapshotSuite) runRepeatedSnapshots(
	ctx context.Context,
	client *BenchClient,
	rc RunContext,
	templateID, baseImage string,
	limits opensandbox.ResourceLimits,
	pollInterval time.Duration,
	spec profile.FullSnapshotRepeatedSpec,
) (*FullSnapshotRepeatedSummary, []OperationSample, map[string]int) {
	summary := &FullSnapshotRepeatedSummary{
		RoundsConfigured:      spec.Rounds,
		InitialDirtyUpperMiB:  spec.InitialDirtyUpperMiB,
		DeltaDirtyUpperMiB:    spec.DeltaDirtyUpperMiB,
		InitialDirtyMemoryMiB: spec.InitialDirtyMemoryMiB,
		DeltaDirtyMemoryMiB:   spec.DeltaDirtyMemoryMiB,
		Incompressible:        spec.Incompressible,
	}
	var samples []OperationSample
	errCounts := make(map[string]int)

	src, err := client.CreateSandbox(ctx, CreateOptions{
		TemplateID:            templateID,
		Image:                 baseImage,
		ResourceLimits:        limits,
		ReadinessPollInterval: pollInterval,
		SkipFirstExec:         true,
		Metadata: map[string]string{
			"bench-suite":  s.Name(),
			"bench-run-id": rc.RunID,
			"bench-case":   "repeated-snapshots",
		},
	})
	if src != nil && src.SandboxID != "" {
		summary.SourceSandboxID = src.SandboxID
		defer client.BestEffortDelete(src.SandboxID)
	}
	if err != nil {
		errCode, _, _, _ := ClassifyError(err)
		errCounts[errCode]++
		summary.Rounds = append(summary.Rounds, FullSnapshotRepeatedRoundResult{
			Round:  1,
			Status: "error",
			Error:  fmt.Sprintf("create source sandbox: %v", err),
		})
		return summary, samples, errCounts
	}
	summary.SourceNode, _ = client.GetSandboxNode(ctx, src.SandboxID)

	baseMarker := fmt.Sprintf("osb-repsnap-%d", time.Now().UnixNano())
	if err := preparePauseState(ctx, client, src.Execd, baseMarker, spec.InitialDirtyUpperMiB, spec.InitialDirtyMemoryMiB, spec.Incompressible); err != nil {
		errCode, _, _, _ := ClassifyError(err)
		errCounts[errCode]++
		summary.Rounds = append(summary.Rounds, FullSnapshotRepeatedRoundResult{
			Round:  1,
			Status: "error",
			Error:  fmt.Sprintf("prepare source state: %v", err),
		})
		return summary, samples, errCounts
	}

	runCtx, runCancel := context.WithTimeout(ctx, 15*time.Second)
	running := false
	for runCtx.Err() == nil {
		if info, gErr := client.lifecycle.GetSandbox(runCtx, src.SandboxID); gErr == nil && info.Status.State == opensandbox.StateRunning {
			running = true
			break
		}
		_ = sleepWithContext(runCtx, 100*time.Millisecond)
	}
	runCancel()
	if !running {
		errCounts["wait_running_timeout"]++
		summary.Rounds = append(summary.Rounds, FullSnapshotRepeatedRoundResult{
			Round:  1,
			Status: "error",
			Error:  fmt.Sprintf("source sandbox %s did not reach Running within 15s before snapshot", src.SandboxID),
		})
		return summary, samples, errCounts
	}

	var createdSnapIDs []string
	defer func() {
		for i := len(createdSnapIDs) - 1; i >= 0; i-- {
			client.BestEffortDeleteSnapshot(createdSnapIDs[i])
		}
	}()

	var lastSnapID, lastRoundMarker string
	var lastRound int
	var subAckMs, subPubMs []float64

	for round := 1; round <= spec.Rounds; round++ {
		rr := FullSnapshotRepeatedRoundResult{Round: round, Status: "error"}
		roundMarker := fmt.Sprintf("repsnap-r%d-%d", round, time.Now().UnixNano())

		if round > 1 {
			var deltaCmd string
			switch {
			case spec.DeltaDirtyUpperMiB > 0 && spec.Incompressible:
				deltaCmd = fmt.Sprintf(
					"printf '%%s' '%s' > /tmp/bench-round-%d.dat && dd if=/dev/urandom of=/tmp/bench-repsnap-delta-%d.bin bs=1M count=%d status=none && sync",
					roundMarker, round, round, spec.DeltaDirtyUpperMiB,
				)
			case spec.DeltaDirtyUpperMiB > 0:
				deltaCmd = fmt.Sprintf(
					"printf '%%s' '%s' > /tmp/bench-round-%d.dat && dd if=/dev/zero bs=1M count=%d 2>/dev/null | tr '\\0' 'X' > /tmp/bench-repsnap-delta-%d.bin && sync",
					roundMarker, round, spec.DeltaDirtyUpperMiB, round,
				)
			default:
				deltaCmd = fmt.Sprintf("printf '%%s' '%s' > /tmp/bench-round-%d.dat && sync", roundMarker, round)
			}
			if _, wErr := client.ExecCommandWithRetry(ctx, src.Execd, deltaCmd, postResumeExecMaxAttempts, postResumeExecRetryBackoff); wErr != nil {
				rr.Error = fmt.Sprintf("round %d delta write: %v", round, wErr)
				summary.Rounds = append(summary.Rounds, rr)
				errCounts["repeated_snapshot_write_error"]++
				break
			}
			if spec.DeltaDirtyMemoryMiB > 0 {
				bgCmd := fmt.Sprintf(
					"BENCH_REPSNAP_ROUND=%s python3 -c 'import os, time; bufs = [os.urandom(1024*1024) for _ in range(%d)]; open(\"/tmp/bench-repsnap-mem-%d.pid\", \"w\").write(str(os.getpid())); time.sleep(3600)'",
					roundMarker, spec.DeltaDirtyMemoryMiB, round,
				)
				if _, mErr := client.ExecBackground(ctx, src.Execd, bgCmd); mErr != nil {
					rr.Error = fmt.Sprintf("round %d delta mem start: %v", round, mErr)
					summary.Rounds = append(summary.Rounds, rr)
					errCounts["repeated_snapshot_mem_error"]++
					break
				}
				waitCmd := fmt.Sprintf(
					"i=0; while [ ! -s /tmp/bench-repsnap-mem-%d.pid ] && [ $i -lt 300 ]; do sleep 0.1; i=$((i+1)); done; test -s /tmp/bench-repsnap-mem-%d.pid",
					round, round,
				)
				if _, wErr := client.ExecCommand(ctx, src.Execd, waitCmd); wErr != nil {
					rr.Error = fmt.Sprintf("round %d delta mem pid wait: %v", round, wErr)
					summary.Rounds = append(summary.Rounds, rr)
					errCounts["repeated_snapshot_mem_error"]++
					break
				}
			}
		}

		snapStart := time.Now()
		snapName := fmt.Sprintf("bench-repsnap-r%d-%d", round, time.Now().UnixNano())
		snapInfo, sErr := client.lifecycle.CreateSnapshot(ctx, src.SandboxID, opensandbox.CreateSnapshotRequest{
			Name: snapName,
			Mode: opensandbox.SnapshotModeFull,
		})
		rr.SnapshotAPIAckMs = msSince(snapStart)
		samples = append(samples, newOperationSample("full_snapshot_repeated_create", src.SandboxID, rr.SnapshotAPIAckMs, "", sErr))
		if sErr != nil {
			rr.Error = fmt.Sprintf("round %d create snapshot: %v", round, sErr)
			summary.Rounds = append(summary.Rounds, rr)
			errCode, _, _, _ := ClassifyError(sErr)
			errCounts[errCode]++
			break
		}
		rr.SnapshotID = snapInfo.ID
		rr.SnapshotInitialReason = snapInfo.Status.Reason
		createdSnapIDs = append(createdSnapIDs, snapInfo.ID)

		if snapInfo.Status.State != opensandbox.SnapshotStateReady {
			consCtx, consCancel := context.WithTimeout(ctx, defaultPauseTimeout)
			consInfo, cErr := client.WaitSnapshotConsumable(consCtx, snapInfo.ID, pollInterval)
			consCancel()
			if cErr != nil {
				rr.Error = fmt.Sprintf("round %d wait consumable: %v", round, cErr)
				summary.Rounds = append(summary.Rounds, rr)
				errCode, _, _, _ := ClassifyError(cErr)
				errCounts[errCode]++
				break
			}
			rr.SnapshotAPIAckMs = msSince(snapStart)
			rr.SnapshotInitialReason = consInfo.Status.Reason
		}

		pubCtx, pubCancel := context.WithTimeout(ctx, defaultPauseTimeout)
		_, pErr := client.WaitSnapshotPublished(pubCtx, snapInfo.ID, pollInterval)
		pubCancel()
		rr.SnapshotPublishedMs = msSince(snapStart)
		samples = append(samples, newOperationSample("full_snapshot_repeated_published", src.SandboxID, rr.SnapshotPublishedMs, "", pErr))
		if pErr != nil {
			rr.Error = fmt.Sprintf("round %d wait published: %v", round, pErr)
			summary.Rounds = append(summary.Rounds, rr)
			errCode, _, _, _ := ClassifyError(pErr)
			errCounts[errCode]++
			break
		}

		rr.Status = "ok"
		summary.RoundsCompleted++
		summary.Rounds = append(summary.Rounds, rr)
		lastSnapID = snapInfo.ID
		lastRoundMarker = roundMarker
		lastRound = round
		if round == 1 {
			summary.Round1SnapshotAckMs = rr.SnapshotAPIAckMs
			summary.Round1PublishedMs = rr.SnapshotPublishedMs
		} else {
			subAckMs = append(subAckMs, rr.SnapshotAPIAckMs)
			subPubMs = append(subPubMs, rr.SnapshotPublishedMs)
		}
	}

	if len(subAckMs) > 0 {
		dAck := report.ComputeLatencyDist(subAckMs)
		dPub := report.ComputeLatencyDist(subPubMs)
		summary.SubsequentSnapshotAckP50Ms = dAck.P50Ms
		summary.SubsequentSnapshotAckMaxMs = dAck.MaxMs
		summary.SubsequentPublishedP50Ms = dPub.P50Ms
		summary.SubsequentPublishedMaxMs = dPub.MaxMs
		if summary.Round1SnapshotAckMs > 0 {
			summary.AckDegradationRatio = dAck.P50Ms / summary.Round1SnapshotAckMs
		}
	}

	if spec.CloneLast && lastSnapID != "" && summary.RoundsCompleted == spec.Rounds {
		cloneStart := time.Now()
		clone, cErr := client.CreateSandbox(ctx, CreateOptions{
			SnapshotID:            lastSnapID,
			ResourceLimits:        fullSnapshotCloneResourceLimits(limits),
			ReadinessPollInterval: pollInterval,
			SkipFirstExec:         true,
			Metadata: map[string]string{
				"bench-suite":  s.Name(),
				"bench-run-id": rc.RunID,
				"bench-case":   "repeated-snapshots-clone-last",
			},
		})
		if clone != nil && clone.SandboxID != "" {
			summary.LastCloneSandboxID = clone.SandboxID
			defer client.BestEffortDelete(clone.SandboxID)
			summary.LastCloneFirstPingMs = clone.FirstPingMs
		}
		if cErr != nil {
			errCounts["repeated_snapshot_clone_error"]++
			summary.Rounds[len(summary.Rounds)-1].Status = "error"
			summary.Rounds[len(summary.Rounds)-1].Error = fmt.Sprintf("clone last snapshot: %v", cErr)
			return summary, samples, errCounts
		}
		diskOK, memOK, vErr := verifyRestoredState(ctx, client, clone.Execd, baseMarker)
		// Capture immediately after verifyRestoredState, matching the single-snapshot cases:
		// verifyRestoredState itself runs the clone's first exec, while the round-marker and
		// delta-memory checks below are extra round trips that must stay out of the measurement.
		summary.LastCloneFirstExecMs = msSince(cloneStart)
		if vErr == nil && lastRound > 1 {
			if mErr := verifyRoundMarker(ctx, client, clone.Execd, lastRound, lastRoundMarker); mErr != nil {
				diskOK = false
				vErr = mErr
			}
		}
		if vErr == nil && lastRound > 1 && spec.DeltaDirtyMemoryMiB > 0 {
			checkMemCmd := fmt.Sprintf(
				"PID=$(cat /tmp/bench-repsnap-mem-%d.pid 2>/dev/null); test -n \"$PID\" && kill -0 \"$PID\" 2>/dev/null && tr '\\0' '\\n' < /proc/\"$PID\"/environ 2>/dev/null | grep -qx 'BENCH_REPSNAP_ROUND=%s'",
				lastRound, lastRoundMarker,
			)
			if _, mErr := client.ExecCommandWithRetry(ctx, clone.Execd, checkMemCmd, postResumeExecMaxAttempts, postResumeExecRetryBackoff); mErr != nil {
				memOK = false
				vErr = fmt.Errorf("last clone round %d delta memory process not alive: %w", lastRound, mErr)
			}
		}
		summary.LastCloneDiskVerified = diskOK
		summary.LastCloneMemVerified = memOK
		if vErr != nil {
			errCounts["repeated_snapshot_verify_error"]++
			summary.Rounds[len(summary.Rounds)-1].Status = "error"
			summary.Rounds[len(summary.Rounds)-1].Error = fmt.Sprintf("verify last clone: %v", vErr)
		}
	}

	return summary, samples, errCounts
}
