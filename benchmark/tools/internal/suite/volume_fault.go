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
	"slices"
	"strings"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/report"
)

// VolumeFaultSuite is an opt-in, cluster-mutating suite verifying Kubernetes-level
// virtio-blk volume fault recovery and self-healing without requiring host privileged
// systemd/nsenter access:
//   - busy-rwo-isolation: per-volume needsRecovery propagation on busy open+unlink unmount
//   - fastlet-kill-recovery: Fastlet --force kill 0s immediate lease/autoDelete reclamation
//     plus controller restart Paused RWO 409 fencing and Resume continuity
//   - janitor-orphan-sweep: NodeJanitor periodic 5m stale foreign lease & .deleting-* sweep
//     with fresh negative controls preserved
type VolumeFaultSuite struct {
	cfg suiteConfig
}

// NewVolumeFaultSuite constructs the opt-in volume-fault suite.
func NewVolumeFaultSuite(opts ...SuiteOption) *VolumeFaultSuite {
	cfg := suiteConfig{}
	for _, opt := range opts {
		opt(&cfg)
	}
	return &VolumeFaultSuite{cfg: cfg}
}

func (s *VolumeFaultSuite) Name() string { return "volume-fault" }

func (s *VolumeFaultSuite) Description() string {
	return "Kubernetes-level virtio-blk volume fault recovery & self-healing: busy-detached RWO isolation, Fastlet force-kill + controller restart recovery, and NodeJanitor periodic orphan sweep"
}

func (s *VolumeFaultSuite) SupportedRuntimes() []string {
	return []string{profile.RuntimeFastSandboxOverlayBD}
}

// OptIn excludes volume-fault from `--suite all` because it force-deletes Fastlet Pods,
// restarts fast-sandbox-controller, and injects synthetic orphan volume artifacts.
func (s *VolumeFaultSuite) OptIn() bool { return true }

type resolvedVolumeFaultConfig struct {
	Scenarios                  []string `json:"scenarios"`
	StorageClass               string   `json:"storage_class"`
	MountPath                  string   `json:"mount_path"`
	VolumeStoreRoot            string   `json:"volume_store_root"`
	ControllerDeploymentName   string   `json:"controller_deployment_name"`
	JanitorSweepTimeoutSeconds int      `json:"janitor_sweep_timeout_seconds"`
	StaleAgeMinutes            int      `json:"stale_age_minutes"`
	FreshAgeMinutes            int      `json:"fresh_age_minutes"`
	ReadinessPollMs            int      `json:"readiness_poll_ms"`
	SandboxTimeoutSeconds      int      `json:"sandbox_timeout_seconds"`
}

func resolveVolumeFaultConfig(prof *profile.BenchmarkProfile) resolvedVolumeFaultConfig {
	cfg := resolvedVolumeFaultConfig{
		Scenarios:                  append([]string(nil), profile.AllowedVolumeFaultScenarios...),
		StorageClass:               defaultVolumeStorageClass,
		MountPath:                  defaultVolumeMountPath,
		VolumeStoreRoot:            defaultVolumeStoreRoot,
		ControllerDeploymentName:   "fast-sandbox-controller",
		JanitorSweepTimeoutSeconds: 360,
		StaleAgeMinutes:            25,
		FreshAgeMinutes:            2,
		ReadinessPollMs:            10,
		SandboxTimeoutSeconds:      600,
	}
	if prof == nil || prof.Suites.VolumeFault == nil {
		return cfg
	}
	sp := prof.Suites.VolumeFault
	if len(sp.Scenarios) > 0 {
		cfg.Scenarios = append([]string(nil), sp.Scenarios...)
	}
	if strings.TrimSpace(sp.StorageClass) != "" {
		cfg.StorageClass = strings.TrimSpace(sp.StorageClass)
	}
	if strings.TrimSpace(sp.MountPath) != "" {
		cfg.MountPath = strings.TrimSpace(sp.MountPath)
	}
	if strings.TrimSpace(sp.VolumeStoreRoot) != "" {
		cfg.VolumeStoreRoot = strings.TrimSpace(sp.VolumeStoreRoot)
	}
	if strings.TrimSpace(sp.ControllerDeploymentName) != "" {
		cfg.ControllerDeploymentName = strings.TrimSpace(sp.ControllerDeploymentName)
	}
	if sp.JanitorSweepTimeoutSeconds > 0 {
		cfg.JanitorSweepTimeoutSeconds = sp.JanitorSweepTimeoutSeconds
	}
	if sp.StaleAgeMinutes > 0 {
		cfg.StaleAgeMinutes = sp.StaleAgeMinutes
	}
	if sp.FreshAgeMinutes > 0 {
		cfg.FreshAgeMinutes = sp.FreshAgeMinutes
	}
	if sp.ReadinessPollMs > 0 {
		cfg.ReadinessPollMs = sp.ReadinessPollMs
	}
	if sp.SandboxTimeoutSeconds > 0 {
		cfg.SandboxTimeoutSeconds = sp.SandboxTimeoutSeconds
	}
	return cfg
}

type volumeFaultRunner struct {
	client     *BenchClient
	hooks      BenchHooks
	cfg        resolvedVolumeFaultConfig
	templateID string
	tag        string
	poll       time.Duration
	readyNodes []string
	claims     []string
	opSamples  []OperationSample
	totalOps   int
	okOps      int
	failOps    int
	errCounts  map[string]int
}

func (r *volumeFaultRunner) trackClaim(c string) {
	r.claims = append(r.claims, c)
}

func (r *volumeFaultRunner) createVol(ctx context.Context, vols []opensandbox.Volume) (*CreateResult, error) {
	return r.client.CreateSandbox(ctx, CreateOptions{
		TemplateID:            r.templateID,
		TimeoutSeconds:        r.cfg.SandboxTimeoutSeconds,
		Volumes:               vols,
		ReadinessPollInterval: r.poll,
		ReadyTimeout:          120 * time.Second,
		SkipFirstExec:         true,
	})
}

func (r *volumeFaultRunner) tryProbeAttach(ctx context.Context, claim string, rox bool) (admitted bool, statusCode int, msg string) {
	vols := []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, claim, "", "", false, false, rox)}
	res, err := r.client.CreateSandbox(ctx, CreateOptions{
		TemplateID:            r.templateID,
		TimeoutSeconds:        300,
		Volumes:               vols,
		ReadinessPollInterval: r.poll,
		ReadyTimeout:          60 * time.Second,
		SkipFirstExec:         true,
	})
	if err != nil {
		if res != nil && res.SandboxID != "" {
			_, _ = r.client.DeleteAndWaitGone(context.Background(), res.SandboxID, 60*time.Second)
		}
		sc := 0
		if res != nil {
			sc = res.StatusCode
		}
		return false, sc, err.Error()
	}
	_, _ = r.client.DeleteAndWaitGone(context.Background(), res.SandboxID, 60*time.Second)
	return true, 200, "ADMITTED"
}

func startBusyUnlinkCmd(mountDir, sentinelText string) string {
	return fmt.Sprintf(`python3 - <<'PY'
import os, subprocess, sys, time
with open(%q + "/keep.txt", "w") as f:
    f.write(%q + "\n")
    f.flush()
    os.fsync(f.fileno())
code = r'''
import os, time
p = %q + "/unlinked_busy.bin"
f = open(p, "w+b")
f.write(b"A" * 65536)
f.flush()
os.fsync(f.fileno())
os.unlink(p)
i = 0
while True:
    i += 1
    f.write((f"line-{i}\n").encode() * 64)
    f.flush()
    time.sleep(0.05)
'''
proc = subprocess.Popen([sys.executable, "-u", "-c", code], stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, close_fds=True, start_new_session=True)
time.sleep(0.5)
assert proc.poll() is None, f"busy writer exited early: {proc.returncode}"
print(f"BUSY_PID={proc.pid}")
PY`, mountDir, sentinelText, mountDir)
}

func (s *VolumeFaultSuite) Run(ctx context.Context, rc RunContext) (*report.SuiteResult, []OperationSample, error) {
	startedAt := time.Now().UTC()
	hooks := resolveHooks(ctx, s.cfg)
	if hooks.VolumeOps == nil {
		return nil, nil, fmt.Errorf("volume-fault requires BenchHooks.VolumeOps (in-cluster collector clients)")
	}
	nodes, err := hooks.VolumeOps.VolumeReadyNodes(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("volume-fault preflight: %w", err)
	}
	if len(nodes) == 0 {
		return nil, nil, fmt.Errorf("volume-fault preflight: no Ready nodes carry label fast-sandbox.io/volume-store-ready=true")
	}

	client := NewBenchClient(rc.SDKConfig, WithClientHooks(hooks), WithClientLogger(rc.Logger))
	templateID, err := client.ResolveTemplateID(ctx, rc.Profile)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve template: %w", err)
	}
	cfg := resolveVolumeFaultConfig(rc.Profile)
	r := &volumeFaultRunner{
		client:     client,
		hooks:      hooks,
		cfg:        cfg,
		templateID: templateID,
		tag:        shortVolumeTag("vf"),
		poll:       time.Duration(cfg.ReadinessPollMs) * time.Millisecond,
		readyNodes: nodes,
		errCounts:  make(map[string]int),
	}
	defer func() {
		cleanupClaimsBestEffort(r.hooks.VolumeOps, r.cfg.VolumeStoreRoot, r.claims)
	}()

	results := make(map[string]any, len(cfg.Scenarios))
	allPassed := true
	var firstErr error

	for _, sc := range cfg.Scenarios {
		tSc := time.Now()
		rc.Logger.Info("volume-fault scenario starting", "scenario", sc, "tag", r.tag)
		var (
			out map[string]any
			err error
		)
		switch sc {
		case "busy-rwo-isolation":
			out, err = r.runBusyRWOIsolation(ctx)
		case "fastlet-kill-recovery":
			out, err = r.runFastletKillRecovery(ctx)
		case "janitor-orphan-sweep":
			out, err = r.runJanitorOrphanSweep(ctx)
		default:
			err = fmt.Errorf("unsupported volume-fault scenario %q", sc)
		}
		scMs := msSince(tSc)
		r.totalOps++
		if out == nil {
			out = map[string]any{}
		}
		if err != nil {
			out["status"] = "failed"
			out["error"] = err.Error()
			allPassed = false
			r.failOps++
			r.errCounts[sc+"_error"]++
			r.opSamples = append(r.opSamples, OperationSample{Operation: sc, LatencyMs: scMs, Status: "error"})
			if firstErr == nil {
				firstErr = fmt.Errorf("scenario %s: %w", sc, err)
			}
			rc.Logger.Error("volume-fault scenario failed", "scenario", sc, "error", err)
		} else {
			out["status"] = "passed"
			r.okOps++
			r.opSamples = append(r.opSamples, OperationSample{Operation: sc, LatencyMs: scMs, Status: "ok"})
			rc.Logger.Info("volume-fault scenario passed", "scenario", sc, "duration_ms", math.Round(scMs))
		}
		out["duration_s"] = math.Round((scMs/1000.0)*100) / 100
		results[sc] = out
	}

	cleanupClaimsBestEffort(r.hooks.VolumeOps, r.cfg.VolumeStoreRoot, r.claims)
	r.claims = nil

	dur := time.Since(startedAt).Seconds()
	status := "passed"
	if !allPassed {
		status = "failed"
	}
	res := &report.SuiteResult{
		Name:            "volume-fault",
		Status:          status,
		StartedAt:       startedAt,
		DurationSeconds: dur,
		TotalOps:        r.totalOps,
		SucceededOps:    r.okOps,
		FailedOps:       r.failOps,
		Errors:          r.errCounts,
		Extra: map[string]any{
			"config":             cfg,
			"template_id":        templateID,
			"volume_ready_nodes": nodes,
			"scenarios":          results,
		},
	}
	return res, r.opSamples, firstErr
}

// ---------------------------------------------------------------------------
// Drill 1: Busy-Detached RWO Per-Volume Isolation (Cases A–D)
// ---------------------------------------------------------------------------

func (r *volumeFaultRunner) runBusyRWOIsolation(ctx context.Context) (map[string]any, error) {
	cases := make(map[string]any)

	// Case A: Busy open+unlink RWO unmount -> needsRecovery=true -> ROX 409 -> RWO auto-heal -> e2fsck=0 -> ROX OK
	claimA := fmt.Sprintf("%s-busy-a", r.tag)
	r.trackClaim(claimA)
	hA, err := r.createVol(ctx, []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, claimA, r.cfg.StorageClass, "1Gi", true, false, false)})
	if err != nil {
		return nil, fmt.Errorf("case A create: %w", err)
	}
	if _, err := r.client.ExecCommandWithRetry(ctx, hA.Execd, startBusyUnlinkCmd(r.cfg.MountPath, "durable-sentinel-a"), 3, 150*time.Millisecond); err != nil {
		r.client.BestEffortDelete(hA.SandboxID)
		return nil, fmt.Errorf("case A busy writer: %w", err)
	}
	if _, err := r.client.DeleteAndWaitGone(ctx, hA.SandboxID, 90*time.Second); err != nil {
		return nil, fmt.Errorf("case A delete: %w", err)
	}
	metaA1, err := r.hooks.VolumeOps.ReadClaimMeta(ctx, r.cfg.VolumeStoreRoot, claimA)
	if err != nil {
		return nil, err
	}
	ckA1, err := r.hooks.VolumeOps.RunE2fsck(ctx, r.cfg.VolumeStoreRoot, claimA)
	if err != nil {
		return nil, err
	}
	roxA1OK, roxA1Code, roxA1Msg := r.tryProbeAttach(ctx, claimA, true)

	// RWO auto-heal
	hAHeal, err := r.createVol(ctx, []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, claimA, "", "", false, false, false)})
	if err != nil {
		return nil, fmt.Errorf("case A heal create: %w", err)
	}
	outA, err := r.client.ExecCommandWithRetry(ctx, hAHeal.Execd, fmt.Sprintf("cat %s/keep.txt", r.cfg.MountPath), 3, 150*time.Millisecond)
	_, _ = r.client.DeleteAndWaitGone(ctx, hAHeal.SandboxID, 90*time.Second)
	if err != nil || !strings.Contains(outA.Stdout, "durable-sentinel-a") {
		return nil, fmt.Errorf("case A sentinel missing after heal: err=%v", err)
	}
	metaA2, err := r.hooks.VolumeOps.ReadClaimMeta(ctx, r.cfg.VolumeStoreRoot, claimA)
	if err != nil {
		return nil, err
	}
	ckA2, err := r.hooks.VolumeOps.RunE2fsck(ctx, r.cfg.VolumeStoreRoot, claimA)
	if err != nil {
		return nil, err
	}
	roxA2OK, _, _ := r.tryProbeAttach(ctx, claimA, true)
	passA := metaA1.NeedsRecovery && ckA1.ExitCode != 0 && !roxA1OK && (roxA1Code == 409 || strings.Contains(roxA1Msg, "409")) && !metaA2.NeedsRecovery && ckA2.ExitCode == 0 && roxA2OK
	cases["case_a_busy_rwo_recovery_fence"] = map[string]any{
		"pass":                    passA,
		"busy_needs_recovery":     metaA1.NeedsRecovery,
		"busy_e2fsck_exit":        ckA1.ExitCode,
		"rox_blocked_409":         !roxA1OK && (roxA1Code == 409 || strings.Contains(roxA1Msg, "409")),
		"healed_needs_recovery":   metaA2.NeedsRecovery,
		"healed_e2fsck_exit":      ckA2.ExitCode,
		"rox_admitted_after_heal": roxA2OK,
	}

	// Case B: Clean RWO unmount -> needsRecovery=false, e2fsck=0, immediate ROX OK
	claimB := fmt.Sprintf("%s-clean-b", r.tag)
	r.trackClaim(claimB)
	hB, err := r.createVol(ctx, []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, claimB, r.cfg.StorageClass, "1Gi", true, false, false)})
	if err != nil {
		return nil, fmt.Errorf("case B create: %w", err)
	}
	_, err = r.client.ExecCommandWithRetry(ctx, hB.Execd, fmt.Sprintf("echo clean-ok > %s/keep.txt && sync", r.cfg.MountPath), 3, 150*time.Millisecond)
	_, _ = r.client.DeleteAndWaitGone(ctx, hB.SandboxID, 90*time.Second)
	if err != nil {
		return nil, err
	}
	metaB, err := r.hooks.VolumeOps.ReadClaimMeta(ctx, r.cfg.VolumeStoreRoot, claimB)
	if err != nil {
		return nil, err
	}
	ckB, err := r.hooks.VolumeOps.RunE2fsck(ctx, r.cfg.VolumeStoreRoot, claimB)
	if err != nil {
		return nil, err
	}
	roxBOK, _, _ := r.tryProbeAttach(ctx, claimB, true)
	passB := !metaB.NeedsRecovery && ckB.ExitCode == 0 && roxBOK
	cases["case_b_clean_rwo"] = map[string]any{
		"pass":           passB,
		"needs_recovery": metaB.NeedsRecovery,
		"e2fsck_exit":    ckB.ExitCode,
		"rox_admitted":   roxBOK,
	}

	// Case C: Dual RWO volumes in one sandbox (vol-busy + vol-clean) -> per-volume isolation
	claimCB := fmt.Sprintf("%s-dual-busy", r.tag)
	claimCC := fmt.Sprintf("%s-dual-clean", r.tag)
	r.trackClaim(claimCB)
	r.trackClaim(claimCC)
	hC, err := r.createVol(ctx, []opensandbox.Volume{
		makePVCVolume("busy", "/mnt/busy", claimCB, r.cfg.StorageClass, "1Gi", true, false, false),
		makePVCVolume("clean", "/mnt/clean", claimCC, r.cfg.StorageClass, "1Gi", true, false, false),
	})
	if err != nil {
		return nil, fmt.Errorf("case C create: %w", err)
	}
	if _, err := r.client.ExecCommandWithRetry(ctx, hC.Execd, "echo clean-c > /mnt/clean/keep.txt && sync", 3, 150*time.Millisecond); err != nil {
		r.client.BestEffortDelete(hC.SandboxID)
		return nil, err
	}
	if _, err := r.client.ExecCommandWithRetry(ctx, hC.Execd, startBusyUnlinkCmd("/mnt/busy", "busy-c"), 3, 150*time.Millisecond); err != nil {
		r.client.BestEffortDelete(hC.SandboxID)
		return nil, err
	}
	_, _ = r.client.DeleteAndWaitGone(ctx, hC.SandboxID, 90*time.Second)

	metaCB, err := r.hooks.VolumeOps.ReadClaimMeta(ctx, r.cfg.VolumeStoreRoot, claimCB)
	if err != nil {
		return nil, err
	}
	metaCC, err := r.hooks.VolumeOps.ReadClaimMeta(ctx, r.cfg.VolumeStoreRoot, claimCC)
	if err != nil {
		return nil, err
	}
	ckCC, err := r.hooks.VolumeOps.RunE2fsck(ctx, r.cfg.VolumeStoreRoot, claimCC)
	if err != nil {
		return nil, err
	}
	roxCBOK, _, _ := r.tryProbeAttach(ctx, claimCB, true)
	roxCCOK, _, _ := r.tryProbeAttach(ctx, claimCC, true)
	passC := metaCB.NeedsRecovery && !roxCBOK && !metaCC.NeedsRecovery && ckCC.ExitCode == 0 && roxCCOK
	cases["case_c_per_volume_isolation"] = map[string]any{
		"pass":                 passC,
		"busy_needs_recovery":  metaCB.NeedsRecovery,
		"busy_rox_admitted":    roxCBOK,
		"clean_needs_recovery": metaCC.NeedsRecovery,
		"clean_e2fsck_exit":    ckCC.ExitCode,
		"clean_rox_admitted":   roxCCOK,
	}

	// Case D: Busy ROX reader unmount does NOT set needsRecovery=true
	claimD := fmt.Sprintf("%s-busy-rox", r.tag)
	r.trackClaim(claimD)
	hDW, err := r.createVol(ctx, []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, claimD, r.cfg.StorageClass, "1Gi", true, false, false)})
	if err != nil {
		return nil, fmt.Errorf("case D seed: %w", err)
	}
	_, err = r.client.ExecCommandWithRetry(ctx, hDW.Execd, fmt.Sprintf("echo rox-ok > %s/keep.txt && sync", r.cfg.MountPath), 3, 150*time.Millisecond)
	_, _ = r.client.DeleteAndWaitGone(ctx, hDW.SandboxID, 90*time.Second)
	if err != nil {
		return nil, err
	}
	hDR, err := r.createVol(ctx, []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, claimD, "", "", false, false, true)})
	if err != nil {
		return nil, fmt.Errorf("case D rox mount: %w", err)
	}
	roBusyCmd := fmt.Sprintf(`python3 - <<'PY'
import os, subprocess, sys, time
target = os.path.join(%q, "keep.txt")
code = "import sys, time\nf = open(sys.argv[1], 'rb')\ntime.sleep(600)\n"
proc = subprocess.Popen([sys.executable, "-c", code, target], stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, close_fds=True, start_new_session=True)
time.sleep(0.4)
assert proc.poll() is None, f"busy ROX reader exited early: {proc.returncode}"
PY`, r.cfg.MountPath)
	if _, err := r.client.ExecCommandWithRetry(ctx, hDR.Execd, roBusyCmd, 3, 150*time.Millisecond); err != nil {
		r.client.BestEffortDelete(hDR.SandboxID)
		return nil, fmt.Errorf("case D start busy ROX reader: %w", err)
	}
	_, _ = r.client.DeleteAndWaitGone(ctx, hDR.SandboxID, 90*time.Second)
	metaD, err := r.hooks.VolumeOps.ReadClaimMeta(ctx, r.cfg.VolumeStoreRoot, claimD)
	if err != nil {
		return nil, err
	}
	ckD, err := r.hooks.VolumeOps.RunE2fsck(ctx, r.cfg.VolumeStoreRoot, claimD)
	if err != nil {
		return nil, err
	}
	passD := !metaD.NeedsRecovery && ckD.ExitCode == 0
	cases["case_d_busy_rox_no_recovery"] = map[string]any{
		"pass":           passD,
		"needs_recovery": metaD.NeedsRecovery,
		"e2fsck_exit":    ckD.ExitCode,
	}

	out := map[string]any{"cases": cases}
	if !(passA && passB && passC && passD) {
		return out, fmt.Errorf("busy-rwo-isolation failed (A=%v B=%v C=%v D=%v)", passA, passB, passC, passD)
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Drill 2: Fastlet Force-Kill 0s Reclamation + Controller Restart Paused Fencing
// ---------------------------------------------------------------------------

func (r *volumeFaultRunner) runFastletKillRecovery(ctx context.Context) (map[string]any, error) {
	if len(r.readyNodes) < 2 || r.hooks.NodeResolver == nil {
		return nil, fmt.Errorf("fastlet-kill-recovery requires >=2 volume-ready nodes and NodeResolver (found %d nodes)", len(r.readyNodes))
	}

	type placed struct {
		claim string
		id    string
		uid   string
		node  string
		pod   string
		execd *opensandbox.ExecdClient
	}

	// ---- Phase A: 0s immediate reclamation after Fastlet --force kill ----
	var rwoList, autoList, roxList []placed
	defer func() {
		for _, p := range append(append(rwoList, autoList...), roxList...) {
			r.client.BestEffortDelete(p.id)
		}
	}()

	roxClaim := fmt.Sprintf("%s-fk-rox", r.tag)
	r.trackClaim(roxClaim)
	hSeed, err := r.createVol(ctx, []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, roxClaim, r.cfg.StorageClass, "1Gi", true, false, false)})
	if err != nil {
		return nil, fmt.Errorf("phase A seed rox: %w", err)
	}
	_, _ = r.client.ExecCommandWithRetry(ctx, hSeed.Execd, fmt.Sprintf("echo fk-rox-ok > %s/sentinel.txt && sync", r.cfg.MountPath), 3, 150*time.Millisecond)
	_, _ = r.client.DeleteAndWaitGone(ctx, hSeed.SandboxID, 90*time.Second)

	for i := 0; i < 8; i++ {
		c := fmt.Sprintf("%s-fk-rwo-%d", r.tag, i)
		r.trackClaim(c)
		h, err := r.createVol(ctx, []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, c, r.cfg.StorageClass, "1Gi", true, false, false)})
		if err != nil {
			return nil, fmt.Errorf("phase A rwo %d: %w", i, err)
		}
		node, _ := r.hooks.NodeResolver.SandboxNode(ctx, h.SandboxID)
		pod, pErr := r.hooks.VolumeOps.SandboxFastletPod(ctx, h.SandboxID)
		if pErr != nil {
			r.client.BestEffortDelete(h.SandboxID)
			return nil, fmt.Errorf("phase A rwo %d resolve assigned fastlet pod: %w", i, pErr)
		}
		if _, err := r.client.ExecCommandWithRetry(ctx, h.Execd, startBusyUnlinkCmd(r.cfg.MountPath, "fk-rwo-ok"), 3, 150*time.Millisecond); err != nil {
			r.client.BestEffortDelete(h.SandboxID)
			return nil, err
		}
		rwoList = append(rwoList, placed{claim: c, id: h.SandboxID, node: node, pod: pod, execd: h.Execd})
	}
	for i := 0; i < 8; i++ {
		c := fmt.Sprintf("%s-fk-auto-%d", r.tag, i)
		h, err := r.createVol(ctx, []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, c, r.cfg.StorageClass, "1Gi", true, true, false)})
		if err != nil {
			return nil, fmt.Errorf("phase A autoDelete %d: %w", i, err)
		}
		node, _ := r.hooks.NodeResolver.SandboxNode(ctx, h.SandboxID)
		pod, pErr := r.hooks.VolumeOps.SandboxFastletPod(ctx, h.SandboxID)
		if pErr != nil {
			r.client.BestEffortDelete(h.SandboxID)
			return nil, fmt.Errorf("phase A autoDelete %d resolve assigned fastlet pod: %w", i, pErr)
		}
		_, _ = r.client.ExecCommandWithRetry(ctx, h.Execd, fmt.Sprintf("echo auto > %s/a.txt && sync", r.cfg.MountPath), 3, 150*time.Millisecond)
		autoList = append(autoList, placed{claim: c, id: h.SandboxID, node: node, pod: pod, execd: h.Execd})
	}
	// Select killPodA dynamically from the exact Fastlet Pods hosting the seeded sandboxes
	// so multi-pool nodes or >=3-node clusters never target an unrelated Fastlet.
	rwoByPod := make(map[string]int)
	autoByPod := make(map[string]int)
	podNodeA := make(map[string]string)
	for _, p := range rwoList {
		if p.pod != "" {
			rwoByPod[p.pod]++
			podNodeA[p.pod] = p.node
		}
	}
	for _, p := range autoList {
		if p.pod != "" {
			autoByPod[p.pod]++
			podNodeA[p.pod] = p.node
		}
	}
	candidatePodsA := make([]string, 0, len(rwoByPod))
	for pod := range rwoByPod {
		candidatePodsA = append(candidatePodsA, pod)
	}
	slices.Sort(candidatePodsA)
	var killPodA string
	for i := len(candidatePodsA) - 1; i >= 0; i-- {
		pod := candidatePodsA[i]
		if rwoByPod[pod] > 0 && autoByPod[pod] > 0 && rwoByPod[pod] < len(rwoList) {
			killPodA = pod
			break
		}
	}
	if killPodA == "" {
		for i := len(candidatePodsA) - 1; i >= 0; i-- {
			pod := candidatePodsA[i]
			if rwoByPod[pod] > 0 && autoByPod[pod] > 0 {
				killPodA = pod
				break
			}
		}
	}
	if killPodA == "" {
		return nil, fmt.Errorf("phase A placement: no Fastlet Pod received both RWO and autoDelete sandboxes (rwo=%v auto=%v)", rwoByPod, autoByPod)
	}
	killNodeA := podNodeA[killPodA]

	// Spawn ROX readers until we have >=1 on killPodA and >=1 on a distinct peer Fastlet Pod.
	podsSeen := make(map[string]bool)
	for i := 0; i < 16; i++ {
		h, err := r.createVol(ctx, []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, roxClaim, "", "", false, false, true)})
		if err != nil {
			return nil, fmt.Errorf("phase A rox %d: %w", i, err)
		}
		node, _ := r.hooks.NodeResolver.SandboxNode(ctx, h.SandboxID)
		pod, pErr := r.hooks.VolumeOps.SandboxFastletPod(ctx, h.SandboxID)
		if pErr != nil {
			r.client.BestEffortDelete(h.SandboxID)
			return nil, fmt.Errorf("phase A rox %d resolve assigned fastlet pod: %w", i, pErr)
		}
		uid, uErr := r.hooks.VolumeOps.SandboxUID(ctx, h.SandboxID)
		if uErr != nil || uid == "" {
			r.client.BestEffortDelete(h.SandboxID)
			return nil, fmt.Errorf("phase A rox %d resolve sandbox uid: err=%v uid=%q", i, uErr, uid)
		}
		roxList = append(roxList, placed{claim: roxClaim, id: h.SandboxID, uid: uid, node: node, pod: pod, execd: h.Execd})
		if pod != "" {
			podsSeen[pod] = true
		}
		if podsSeen[killPodA] && len(podsSeen) >= 2 {
			break
		}
	}

	killedInfoA, err := r.hooks.VolumeOps.ForceDeleteFastletPod(ctx, killPodA)
	if err != nil {
		return nil, fmt.Errorf("phase A force-delete fastlet pod %s: %w", killPodA, err)
	}
	killedPodA := killPodA

	// Verify 0s immediate reclamation on killed RWO, survivor RWO, shared ROX, and autoDelete
	killedRWOCount, killedRWOPass := 0, 0
	survivorRWOCount, survivorRWOPass := 0, 0
	for _, p := range rwoList {
		if p.pod == killPodA {
			killedRWOCount++
			_, _ = r.client.DeleteAndWaitGone(ctx, p.id, 90*time.Second)
			leases, lErr := r.hooks.VolumeOps.ListClaimLeases(ctx, r.cfg.VolumeStoreRoot, p.claim)
			meta1, m1Err := r.hooks.VolumeOps.ReadClaimMeta(ctx, r.cfg.VolumeStoreRoot, p.claim)
			roxDirtyOK, roxCode, roxMsg := r.tryProbeAttach(ctx, p.claim, true)

			hHeal, hErr := r.createVol(ctx, []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, p.claim, "", "", false, false, false)})
			sentOK := false
			if hErr == nil {
				if out, eErr := r.client.ExecCommandWithRetry(ctx, hHeal.Execd, fmt.Sprintf("cat %s/keep.txt", r.cfg.MountPath), 3, 150*time.Millisecond); eErr == nil && strings.Contains(out.Stdout, "fk-rwo-ok") {
					sentOK = true
				}
				_, _ = r.client.DeleteAndWaitGone(ctx, hHeal.SandboxID, 90*time.Second)
			}
			meta2, m2Err := r.hooks.VolumeOps.ReadClaimMeta(ctx, r.cfg.VolumeStoreRoot, p.claim)
			ck, ckErr := r.hooks.VolumeOps.RunE2fsck(ctx, r.cfg.VolumeStoreRoot, p.claim)
			roxAfterOK, _, _ := r.tryProbeAttach(ctx, p.claim, true)
			if lErr == nil && len(leases) == 0 && m1Err == nil && meta1 != nil && meta1.NeedsRecovery && !roxDirtyOK && (roxCode == 409 || strings.Contains(roxMsg, "409")) && sentOK && m2Err == nil && meta2 != nil && !meta2.NeedsRecovery && ckErr == nil && ck != nil && ck.ExitCode == 0 && roxAfterOK {
				killedRWOPass++
			}
		} else {
			survivorRWOCount++
			out, eErr := r.client.ExecCommandWithRetry(ctx, p.execd, fmt.Sprintf("cat %s/keep.txt", r.cfg.MountPath), 3, 150*time.Millisecond)
			_, _ = r.client.DeleteAndWaitGone(ctx, p.id, 90*time.Second)
			leases, lErr := r.hooks.VolumeOps.ListClaimLeases(ctx, r.cfg.VolumeStoreRoot, p.claim)
			if eErr == nil && strings.Contains(out.Stdout, "fk-rwo-ok") && lErr == nil && len(leases) == 0 {
				survivorRWOPass++
			}
		}
	}
	rwoList = nil

	// Shared ROX: delete dead readers while live survivor still holds LOCK_SH
	var deadROX, liveROX []placed
	for _, p := range roxList {
		if p.pod == killPodA {
			deadROX = append(deadROX, p)
		} else {
			liveROX = append(liveROX, p)
		}
	}
	for _, p := range deadROX {
		_, _ = r.client.DeleteAndWaitGone(ctx, p.id, 90*time.Second)
	}
	leasesWhileLive, lLiveErr := r.hooks.VolumeOps.ListClaimLeases(ctx, r.cfg.VolumeStoreRoot, roxClaim)
	deadRemoved := lLiveErr == nil
	for _, p := range deadROX {
		if p.uid == "" || slices.Contains(leasesWhileLive, fmt.Sprintf("ro-%s.json", p.uid)) {
			deadRemoved = false
		}
	}
	livePreserved := lLiveErr == nil
	liveReadOK := true
	for _, p := range liveROX {
		if p.uid == "" || !slices.Contains(leasesWhileLive, fmt.Sprintf("ro-%s.json", p.uid)) {
			livePreserved = false
		}
		if out, err := r.client.ExecCommandWithRetry(ctx, p.execd, fmt.Sprintf("cat %s/sentinel.txt", r.cfg.MountPath), 3, 150*time.Millisecond); err != nil || !strings.Contains(out.Stdout, "fk-rox-ok") {
			liveReadOK = false
		}
		_, _ = r.client.DeleteAndWaitGone(ctx, p.id, 90*time.Second)
	}
	roxList = nil
	leasesAfterROX, lAfterErr := r.hooks.VolumeOps.ListClaimLeases(ctx, r.cfg.VolumeStoreRoot, roxClaim)
	rwoAfterROXOK, _, _ := r.tryProbeAttach(ctx, roxClaim, false)
	ckROX, ckROXErr := r.hooks.VolumeOps.RunE2fsck(ctx, r.cfg.VolumeStoreRoot, roxClaim)
	roxSharedPass := len(deadROX) > 0 && len(liveROX) > 0 && deadRemoved && livePreserved && liveReadOK && lAfterErr == nil && len(leasesAfterROX) == 0 && rwoAfterROXOK && ckROXErr == nil && ckROX != nil && ckROX.ExitCode == 0

	// autoDelete claims on killed Fastlet Pod
	killedAutoCount, killedAutoPass := 0, 0
	for _, p := range autoList {
		_, _ = r.client.DeleteAndWaitGone(ctx, p.id, 90*time.Second)
		if p.pod == killPodA {
			killedAutoCount++
			exists, exErr := r.hooks.VolumeOps.ClaimExists(ctx, r.cfg.VolumeStoreRoot, p.claim)
			if exErr == nil && !exists {
				killedAutoPass++
			} else {
				// Track leaked or indeterminate autoDelete claim so deferred cleanup removes it.
				r.trackClaim(p.claim)
			}
		}
	}
	autoList = nil

	if err := r.hooks.VolumeOps.WaitFastletReplacementReady(ctx, killedInfoA, 3*time.Minute); err != nil {
		return nil, fmt.Errorf("wait replacement fastlet ready before phase B: %w", err)
	}

	// ---- Phase B: Fastlet force-kill + controller rolling restart + Paused RWO 409 fencing ----
	var bRun, bPaused []placed
	defer func() {
		for _, p := range append(bRun, bPaused...) {
			r.client.BestEffortDelete(p.id)
		}
	}()
	for i := 0; i < 6; i++ {
		c := fmt.Sprintf("%s-fkb-run-%d", r.tag, i)
		r.trackClaim(c)
		h, err := r.createVol(ctx, []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, c, r.cfg.StorageClass, "1Gi", true, false, false)})
		if err != nil {
			return nil, fmt.Errorf("phase B running %d: %w", i, err)
		}
		node, _ := r.hooks.NodeResolver.SandboxNode(ctx, h.SandboxID)
		pod, pErr := r.hooks.VolumeOps.SandboxFastletPod(ctx, h.SandboxID)
		if pErr != nil {
			r.client.BestEffortDelete(h.SandboxID)
			return nil, fmt.Errorf("phase B running %d resolve assigned fastlet pod: %w", i, pErr)
		}
		activeWriterCmd := fmt.Sprintf(`python3 - <<'PY'
import os, subprocess, sys, time
mount_dir = %q
with open(os.path.join(mount_dir, "keep.txt"), "w") as f:
    f.write("fkb-run-ok\n")
    f.flush()
    os.fsync(f.fileno())
log_path = os.path.join(mount_dir, "active.log")
code = "import sys, time\nf = open(sys.argv[1], 'a')\ni = 0\nwhile True:\n    i += 1\n    f.write(f'tick-{i}\\n')\n    f.flush()\n    time.sleep(0.1)\n"
proc = subprocess.Popen([sys.executable, "-c", code, log_path], stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, close_fds=True, start_new_session=True)
time.sleep(0.3)
assert proc.poll() is None, f"phase B active writer exited early: {proc.returncode}"
PY`, r.cfg.MountPath)
		if _, err := r.client.ExecCommandWithRetry(ctx, h.Execd, activeWriterCmd, 3, 150*time.Millisecond); err != nil {
			r.client.BestEffortDelete(h.SandboxID)
			return nil, fmt.Errorf("phase B start active writer %d: %w", i, err)
		}
		bRun = append(bRun, placed{claim: c, id: h.SandboxID, node: node, pod: pod, execd: h.Execd})
	}
	for i := 0; i < 4; i++ {
		c := fmt.Sprintf("%s-fkb-pause-%d", r.tag, i)
		r.trackClaim(c)
		h, err := r.createVol(ctx, []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, c, r.cfg.StorageClass, "1Gi", true, false, false)})
		if err != nil {
			return nil, fmt.Errorf("phase B paused %d: %w", i, err)
		}
		node, _ := r.hooks.NodeResolver.SandboxNode(ctx, h.SandboxID)
		_, _ = r.client.ExecCommandWithRetry(ctx, h.Execd, fmt.Sprintf("echo fkb-pause-ok > %s/sentinel.txt && sync", r.cfg.MountPath), 3, 150*time.Millisecond)
		if _, err := r.client.Pause(ctx, h.SandboxID, r.poll, 120*time.Second); err != nil {
			return nil, fmt.Errorf("phase B pause %d: %w", i, err)
		}
		if r.hooks.PublishWaiter != nil {
			_ = r.hooks.PublishWaiter.WaitSandboxPublished(ctx, h.SandboxID, 50*time.Millisecond)
		}
		bPaused = append(bPaused, placed{claim: c, id: h.SandboxID, node: node})
	}

	bRunByPod := make(map[string]int)
	podNodeB := make(map[string]string)
	for _, p := range bRun {
		if p.pod != "" {
			bRunByPod[p.pod]++
			podNodeB[p.pod] = p.node
		}
	}
	candidatePodsB := make([]string, 0, len(bRunByPod))
	for pod := range bRunByPod {
		candidatePodsB = append(candidatePodsB, pod)
	}
	slices.Sort(candidatePodsB)
	var killPodB string
	for i := len(candidatePodsB) - 1; i >= 0; i-- {
		pod := candidatePodsB[i]
		if bRunByPod[pod] > 0 && bRunByPod[pod] < len(bRun) {
			killPodB = pod
			break
		}
	}
	if killPodB == "" {
		for i := len(candidatePodsB) - 1; i >= 0; i-- {
			pod := candidatePodsB[i]
			if bRunByPod[pod] > 0 {
				killPodB = pod
				break
			}
		}
	}
	if killPodB == "" {
		return nil, fmt.Errorf("phase B placement: no Fastlet Pod received any running RWO sandbox (placed=%v)", bRunByPod)
	}
	killNodeB := podNodeB[killPodB]

	killedInfoB, err := r.hooks.VolumeOps.ForceDeleteFastletPod(ctx, killPodB)
	if err != nil {
		return nil, fmt.Errorf("phase B force-delete fastlet pod %s: %w", killPodB, err)
	}
	killedPodB := killPodB
	if err := r.hooks.VolumeOps.RestartController(ctx, r.cfg.ControllerDeploymentName, 3*time.Minute); err != nil {
		return nil, fmt.Errorf("phase B controller restart: %w", err)
	}
	if err := r.hooks.VolumeOps.WaitFastletReplacementReady(ctx, killedInfoB, 3*time.Minute); err != nil {
		return nil, fmt.Errorf("phase B wait replacement fastlet ready: %w", err)
	}

	pausedFenced, pausedResumed := 0, 0
	for _, p := range bPaused {
		rwoOK, rwoCode, rwoMsg := r.tryProbeAttach(ctx, p.claim, false)
		roxOK, roxCode, roxMsg := r.tryProbeAttach(ctx, p.claim, true)
		if !rwoOK && (rwoCode == 409 || strings.Contains(rwoMsg, "409")) && !roxOK && (roxCode == 409 || strings.Contains(roxMsg, "409")) {
			pausedFenced++
		}
		rr, rErr := r.client.Resume(ctx, p.id, r.poll, 120*time.Second)
		sentOK := false
		if rErr == nil {
			if out, eErr := r.client.ExecCommandWithRetry(ctx, rr.Execd, fmt.Sprintf("cat %s/sentinel.txt", r.cfg.MountPath), 3, 150*time.Millisecond); eErr == nil && strings.Contains(out.Stdout, "fkb-pause-ok") {
				sentOK = true
			}
		}
		_, _ = r.client.DeleteAndWaitGone(ctx, p.id, 90*time.Second)
		ck, _ := r.hooks.VolumeOps.RunE2fsck(ctx, r.cfg.VolumeStoreRoot, p.claim)
		if sentOK && ck != nil && ck.ExitCode == 0 {
			pausedResumed++
		}
	}
	bPaused = nil

	bKilledOK, bKilledTotal := 0, 0
	bSurvOK, bSurvTotal := 0, 0
	for _, p := range bRun {
		if p.pod == killPodB {
			bKilledTotal++
			_, _ = r.client.DeleteAndWaitGone(ctx, p.id, 90*time.Second)
			hHeal, hErr := r.createVol(ctx, []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, p.claim, "", "", false, false, false)})
			sentOK := false
			if hErr == nil {
				if out, eErr := r.client.ExecCommandWithRetry(ctx, hHeal.Execd, fmt.Sprintf("cat %s/keep.txt", r.cfg.MountPath), 3, 150*time.Millisecond); eErr == nil && strings.Contains(out.Stdout, "fkb-run-ok") {
					sentOK = true
				}
				_, _ = r.client.DeleteAndWaitGone(ctx, hHeal.SandboxID, 90*time.Second)
			}
			ck, _ := r.hooks.VolumeOps.RunE2fsck(ctx, r.cfg.VolumeStoreRoot, p.claim)
			if sentOK && ck != nil && ck.ExitCode == 0 {
				bKilledOK++
			}
		} else {
			bSurvTotal++
			out, eErr := r.client.ExecCommandWithRetry(ctx, p.execd, fmt.Sprintf("cat %s/keep.txt", r.cfg.MountPath), 3, 150*time.Millisecond)
			_, _ = r.client.DeleteAndWaitGone(ctx, p.id, 90*time.Second)
			ck, _ := r.hooks.VolumeOps.RunE2fsck(ctx, r.cfg.VolumeStoreRoot, p.claim)
			if eErr == nil && strings.Contains(out.Stdout, "fkb-run-ok") && ck != nil && ck.ExitCode == 0 {
				bSurvOK++
			}
		}
	}
	bRun = nil

	out := map[string]any{
		"kill_node_a": killNodeA,
		"kill_node_b": killNodeB,
		"phase_a_immediate_reclaim": map[string]any{
			"kill_node":             killNodeA,
			"killed_pod":            killedPodA,
			"killed_rwo_passed":     fmt.Sprintf("%d/%d", killedRWOPass, killedRWOCount),
			"survivor_rwo_passed":   fmt.Sprintf("%d/%d", survivorRWOPass, survivorRWOCount),
			"shared_rox_passed":     roxSharedPass,
			"dead_rox_count":        len(deadROX),
			"live_rox_count":        len(liveROX),
			"killed_autodel_passed": fmt.Sprintf("%d/%d", killedAutoPass, killedAutoCount),
		},
		"phase_b_controller_restart_paused": map[string]any{
			"kill_node":            killNodeB,
			"killed_pod":           killedPodB,
			"paused_409_fenced":    fmt.Sprintf("%d/4", pausedFenced),
			"paused_resumed_clean": fmt.Sprintf("%d/4", pausedResumed),
			"killed_rwo_healed":    fmt.Sprintf("%d/%d", bKilledOK, bKilledTotal),
			"survivor_rwo_clean":   fmt.Sprintf("%d/%d", bSurvOK, bSurvTotal),
		},
	}

	phaseAOK := killedRWOCount > 0 && killedRWOPass == killedRWOCount &&
		survivorRWOPass == survivorRWOCount &&
		roxSharedPass &&
		killedAutoCount > 0 && killedAutoPass == killedAutoCount
	phaseBOK := pausedFenced == 4 && pausedResumed == 4 && bKilledTotal > 0 && bKilledOK == bKilledTotal && bSurvOK == bSurvTotal
	if !(phaseAOK && phaseBOK) {
		return out, fmt.Errorf("fastlet-kill-recovery failed (phaseA=%v phaseB=%v)", phaseAOK, phaseBOK)
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Drill 3: NodeJanitor Periodic 5m Orphan Sweep (Stale vs. Fresh Controls)
// ---------------------------------------------------------------------------

func (r *volumeFaultRunner) runJanitorOrphanSweep(ctx context.Context) (map[string]any, error) {
	staleClaim := fmt.Sprintf("%s-jan-stale", r.tag)
	freshClaim := fmt.Sprintf("%s-jan-fresh", r.tag)
	staleDel := fmt.Sprintf(".deleting-deadbeef00000001-%s-s", r.tag)
	freshDel := fmt.Sprintf(".deleting-deadbeef00000002-%s-f", r.tag)
	r.trackClaim(staleClaim)
	r.trackClaim(freshClaim)
	r.trackClaim(staleDel)
	r.trackClaim(freshDel)

	for _, c := range []string{staleClaim, freshClaim} {
		h, err := r.createVol(ctx, []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, c, r.cfg.StorageClass, "1Gi", true, false, false)})
		if err != nil {
			return nil, fmt.Errorf("janitor seed %s: %w", c, err)
		}
		_, _ = r.client.ExecCommandWithRetry(ctx, h.Execd, fmt.Sprintf("echo jan-ok > %s/keep.txt && sync", r.cfg.MountPath), 3, 150*time.Millisecond)
		_, _ = r.client.DeleteAndWaitGone(ctx, h.SandboxID, 90*time.Second)
	}

	staleAge := time.Duration(r.cfg.StaleAgeMinutes) * time.Minute
	freshAge := time.Duration(r.cfg.FreshAgeMinutes) * time.Minute
	if err := r.hooks.VolumeOps.InjectOrphanArtifacts(ctx, r.cfg.VolumeStoreRoot, staleClaim, freshClaim, staleDel, freshDel, "synthetic-dead-node.invalid", staleAge, freshAge); err != nil {
		return nil, err
	}

	t0 := time.Now()
	timeout := time.Duration(r.cfg.JanitorSweepTimeoutSeconds) * time.Second
	var staleLeaseReapedS, staleDirSweptS float64
	leaseGone, dirGone := false, false
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !leaseGone {
			leases, lErr := r.hooks.VolumeOps.ListClaimLeases(ctx, r.cfg.VolumeStoreRoot, staleClaim)
			if lErr == nil && !slices.Contains(leases, "rw.json") {
				leaseGone = true
				staleLeaseReapedS = math.Round(time.Since(t0).Seconds()*10) / 10
			}
		}
		if !dirGone {
			exists, exErr := r.hooks.VolumeOps.ClaimExists(ctx, r.cfg.VolumeStoreRoot, staleDel)
			if exErr == nil && !exists {
				dirGone = true
				staleDirSweptS = math.Round(time.Since(t0).Seconds()*10) / 10
			}
		}
		if leaseGone && dirGone {
			break
		}
		if err := sleepWithContext(ctx, 2*time.Second); err != nil {
			return nil, err
		}
	}

	freshLeases, flErr := r.hooks.VolumeOps.ListClaimLeases(ctx, r.cfg.VolumeStoreRoot, freshClaim)
	freshLeasePreserved := flErr == nil && slices.Contains(freshLeases, "rw.json")
	freshDirExists, fdErr := r.hooks.VolumeOps.ClaimExists(ctx, r.cfg.VolumeStoreRoot, freshDel)
	freshDirPreserved := fdErr == nil && freshDirExists

	staleMeta, smErr := r.hooks.VolumeOps.ReadClaimMeta(ctx, r.cfg.VolumeStoreRoot, staleClaim)
	staleNeedsRec := smErr == nil && staleMeta != nil && staleMeta.NeedsRecovery
	roxOK, roxCode, roxMsg := r.tryProbeAttach(ctx, staleClaim, true)
	staleROXBlocked := !roxOK && (roxCode == 409 || strings.Contains(roxMsg, "409"))

	healOK := false
	e2fsckAfter := -1
	if leaseGone {
		hHeal, hErr := r.createVol(ctx, []opensandbox.Volume{makePVCVolume("work", r.cfg.MountPath, staleClaim, "", "", false, false, false)})
		if hErr == nil {
			if out, eErr := r.client.ExecCommandWithRetry(ctx, hHeal.Execd, fmt.Sprintf("cat %s/keep.txt", r.cfg.MountPath), 3, 150*time.Millisecond); eErr == nil && strings.Contains(out.Stdout, "jan-ok") {
				healOK = true
			}
			_, _ = r.client.DeleteAndWaitGone(ctx, hHeal.SandboxID, 90*time.Second)
		}
		if ck, ckErr := r.hooks.VolumeOps.RunE2fsck(ctx, r.cfg.VolumeStoreRoot, staleClaim); ckErr == nil && ck != nil {
			e2fsckAfter = ck.ExitCode
		}
	}

	out := map[string]any{
		"stale_lease_reaped":           leaseGone,
		"stale_lease_reaped_s":         staleLeaseReapedS,
		"stale_deleting_dir_swept":     dirGone,
		"stale_deleting_dir_swept_s":   staleDirSweptS,
		"stale_claim_needs_recovery":   staleNeedsRec,
		"stale_claim_rox_blocked_409":  staleROXBlocked,
		"stale_claim_rwo_heal_ok":      healOK,
		"stale_claim_e2fsck_after":     e2fsckAfter,
		"fresh_foreign_lease_preserved": freshLeasePreserved,
		"fresh_deleting_dir_preserved":  freshDirPreserved,
	}
	pass := leaseGone && dirGone && staleNeedsRec && staleROXBlocked && healOK && e2fsckAfter == 0 && freshLeasePreserved && freshDirPreserved
	if !pass {
		return out, fmt.Errorf("janitor-orphan-sweep failed (leaseGone=%v dirGone=%v needsRec=%v roxBlocked=%v healOK=%v e2fsck=%d freshLease=%v freshDir=%v)",
			leaseGone, dirGone, staleNeedsRec, staleROXBlocked, healOK, e2fsckAfter, freshLeasePreserved, freshDirPreserved)
	}
	return out, nil
}
