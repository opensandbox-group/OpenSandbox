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

package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/collector"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/report"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/suite"
)

const defaultInterSuiteCooldown = 15 * time.Second

type workerRunOptions struct {
	ProfilePath            string
	SuitesFlag             string
	OutputDir              string
	ServerDomain           string
	APIKey                 string
	APIKeyFile             string
	RunID                  string
	Cycles                 int
	Warmup                 int
	TemplateID             string
	EgressEchoHost         string
	NoLeakAudit            bool
	LeakAuditGrace         time.Duration
	LeakAuditGraceSet      bool
	InterSuiteCooldown     time.Duration
	InterSuiteCooldownSet  bool
	AllowDegradedTelemetry bool
	AsJSON                 bool
	OpenSandboxCommit      string
	OpenSandboxTag         string
	FastSandboxCommit      string
	FastSandboxTag         string
	BenchGitCommit         string
}

type suiteRunSummary struct {
	Status          string  `json:"status"`
	TotalOps        int     `json:"total_ops"`
	SucceededOps    int     `json:"succeeded_ops"`
	FailedOps       int     `json:"failed_ops"`
	DurationSeconds float64 `json:"duration_seconds"`
}

type leakAuditSummary struct {
	Skipped    bool `json:"skipped,omitempty"`
	Passed     bool `json:"passed"`
	Incomplete bool `json:"incomplete,omitempty"`
}

type cyclesSummary struct {
	Total  int `json:"total"`
	Passed int `json:"passed"`
	Failed int `json:"failed"`
}

// workerRunSummary is the single JSON line `worker run --json` prints on stdout. The
// bundle on disk keeps the full detail; this is what an agent needs to branch on.
type workerRunSummary struct {
	Type            string                     `json:"type"` // always "worker_run": the JSON Lines `type` consumers dispatch on
	RunID           string                     `json:"run_id"`
	Status          string                     `json:"status"` // passed | failed
	Error           string                     `json:"error,omitempty"`
	OutputDir       string                     `json:"output_dir,omitempty"`
	TemplateID      string                     `json:"template_id,omitempty"`
	TemplateAction  string                     `json:"template_action"`
	TelemetryStatus string                     `json:"telemetry_status,omitempty"`
	LeakAudit       *leakAuditSummary          `json:"leak_audit"`
	Suites          map[string]suiteRunSummary `json:"suites,omitempty"`
	Cycles          *cyclesSummary             `json:"cycles,omitempty"`
}

func (s *workerRunSummary) addReport(rep *report.Report) {
	if rep == nil {
		return
	}
	s.Suites = make(map[string]suiteRunSummary, len(rep.Suites))
	for name, sr := range rep.Suites {
		s.Suites[name] = suiteRunSummary{
			Status:          sr.Status,
			TotalOps:        sr.TotalOps,
			SucceededOps:    sr.SucceededOps,
			FailedOps:       sr.FailedOps,
			DurationSeconds: sr.DurationSeconds,
		}
	}
	if rep.LeakAudit == nil {
		// No audit ran (no telemetry clients); say so instead of reporting a bogus failure.
		s.LeakAudit = &leakAuditSummary{Skipped: true}
		return
	}
	s.LeakAudit = &leakAuditSummary{Passed: rep.LeakAudit.Passed, Incomplete: rep.LeakAudit.Incomplete}
}

func defaultInClusterCollectorClients(log *slog.Logger) (*collector.Clients, error) {
	restCfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}
	return collector.NewClientsFromConfig(restCfg, log)
}

// runWorker executes the selected suites (once per cycle) against the in-cluster server.
// Verification failures (suite, telemetry preflight, leak audit) return exit code 2 so
// callers can tell them apart from infrastructure errors.
func (a *App) runWorker(ctx context.Context, opts workerRunOptions) (*workerRunSummary, error) {
	cycles := opts.Cycles
	if cycles == 0 {
		cycles = 1
	}
	if cycles < 1 {
		return nil, fmt.Errorf("--cycles must be >= 1, got %d", cycles)
	}
	if opts.Warmup < 0 {
		return nil, fmt.Errorf("--warmup must be >= 0, got %d", opts.Warmup)
	}

	prof, err := profile.Load(opts.ProfilePath)
	if err != nil {
		return nil, err
	}

	gracePeriod := opts.LeakAuditGrace
	if !opts.LeakAuditGraceSet {
		if prof.Environment.LeakAuditGraceSeconds != nil {
			gracePeriod = time.Duration(*prof.Environment.LeakAuditGraceSeconds) * time.Second
		} else if gracePeriod == 0 {
			gracePeriod = collector.DefaultLeakAuditGracePeriod
		}
	}
	if gracePeriod < 0 {
		return nil, fmt.Errorf("--leak-audit-grace must be >= 0, got %s", gracePeriod)
	}

	selected, err := a.Suites.Resolve(splitCSV(opts.SuitesFlag), prof.Runtime)
	if err != nil {
		return nil, err
	}

	resolvedAPIKey, err := resolveAPIKey(opts.APIKey, opts.APIKeyFile)
	if err != nil {
		return nil, err
	}

	resolvedServer := opts.ServerDomain
	if resolvedServer == "" {
		resolvedServer = defaultServerDomain(prof)
	}

	runID := opts.RunID
	if strings.TrimSpace(runID) == "" {
		runID = fmt.Sprintf("bench-%s", time.Now().UTC().Format("20060102-150405"))
	}

	summary := &workerRunSummary{
		Type:           "worker_run",
		Status:         "failed", // flipped to passed only when every cycle completes cleanly
		RunID:          runID,
		OutputDir:      opts.OutputDir,
		TemplateAction: "none",
	}

	var (
		clients          *collector.Clients
		collCfg          collector.Config
		clusterOps       *collector.ClusterOps
		promScraper      *collector.PrometheusScraper
		obdProbe         *collector.OverlayBDProbe
		leakAuditor      *collector.LeakAuditor
		hooks            suite.BenchHooks
		telemetryStatus  string
		telemetryMissing []string
	)

	baseEnv := report.EnvironmentFingerprint{
		PoolMode:        prof.Stack.FastSandbox.Pool.Mode,
		ReadinessPollMs: 10,
		OverlayBD: map[string]any{
			"enabled":              prof.Stack.FastSandbox.Runtime.OverlayBD.Enabled,
			"cache_size_gb":        prof.Stack.FastSandbox.Runtime.OverlayBD.CacheSizeGB,
			"pool_low":             prof.Stack.FastSandbox.Runtime.OverlayBD.PoolLow,
			"pool_high":            prof.Stack.FastSandbox.Runtime.OverlayBD.PoolHigh,
			"pool_size_gb":         prof.Stack.FastSandbox.Runtime.OverlayBD.PoolSizeGB,
			"template_disk_gib":    prof.Stack.Template.DiskGiB,
			"spill_dir":            prof.Stack.FastSandbox.Pool.SpillDir,
			"blob_cache_max_bytes": prof.Stack.FastSandbox.Pool.BlobCacheMaxBytes,
		},
	}

	if a.NewCollectorClients != nil {
		c, cErr := a.NewCollectorClients()
		if cErr != nil {
			a.Logger.Info("in-cluster kubernetes client unavailable; running in SDK-only mode", "reason", cErr)
			telemetryStatus = collector.TelemetryStatusUnavailable
		} else if c != nil {
			clients = c
			collCfg = collector.ConfigFromProfile(prof)

			preflightCtx, preflightCancel := context.WithTimeout(ctx, 20*time.Second)
			preflight := collector.RunTelemetryPreflight(preflightCtx, collCfg, clients)
			preflightCancel()
			telemetryStatus = preflight.Status
			telemetryMissing = preflight.Missing
			if !preflight.OK() {
				if !opts.AllowDegradedTelemetry {
					return summary, VerificationError(fmt.Errorf("telemetry preflight failed (%s); provision opensandbox-bench-runner RBAC and ensure firecracker-runtime pods are running, or pass --allow-degraded-telemetry to proceed in degraded mode",
						strings.Join(preflight.Missing, "; ")))
				}
				a.Logger.Warn("telemetry preflight degraded; continuing due to --allow-degraded-telemetry", "missing", preflight.Missing)
			}

			clusterOps = collector.NewClusterOps(collCfg, clients)
			promScraper = collector.NewPrometheusScraper(collCfg, clients)
			obdProbe = collector.NewOverlayBDProbe(collCfg, clients)
			leakAuditor = collector.NewLeakAuditor(collCfg, clients)

			populateWorkerEnvironment(ctx, clients, &baseEnv)
			hooks = buildClusterBenchHooks(ctx, collCfg, clients, clusterOps, promScraper)
		}
	}
	if strings.TrimSpace(opts.EgressEchoHost) != "" {
		hooks.EgressEchoHost = strings.TrimSpace(opts.EgressEchoHost)
	}
	summary.TelemetryStatus = telemetryStatus
	summary.LeakAudit = &leakAuditSummary{Skipped: opts.NoLeakAudit || clients == nil}

	sdkCfg := opensandbox.ConnectionConfig{
		Domain:   resolvedServer,
		Protocol: "http",
		APIKey:   resolvedAPIKey,
	}

	if prof.Runtime == profile.RuntimeFastSandboxOverlayBD {
		resolution, tplErr := resolveWorkerTemplate(ctx, prof, sdkCfg, opts.TemplateID, a.Logger, 2*time.Second)
		summary.TemplateID, summary.TemplateAction = resolution.TemplateID, resolution.Action
		if tplErr != nil {
			return summary, fmt.Errorf("ensure overlaybd template in server catalog: %w", tplErr)
		}
		summary.TemplateID, summary.TemplateAction = resolution.TemplateID, resolution.Action
		if resolution.TemplateID != "" {
			hooks.TemplateID = resolution.TemplateID
			if prof.Extensions == nil {
				prof.Extensions = make(map[string]any)
			}
			prof.Extensions["templateId"] = resolution.TemplateID
			a.Logger.Info("using server catalog template for benchmark suites", "templateId", resolution.TemplateID)
		}
	}

	runCycle := func(cycleRunID, cycleOutDir string) (*report.Report, error) {
		rep := report.New(report.Provenance{
			RunID:             cycleRunID,
			ProfileName:       prof.Metadata.Name,
			Runtime:           prof.Runtime,
			OpenSandboxTag:    opts.OpenSandboxTag,
			OpenSandboxCommit: opts.OpenSandboxCommit,
			FastSandboxTag:    opts.FastSandboxTag,
			FastSandboxCommit: opts.FastSandboxCommit,
			BenchGitCommit:    opts.BenchGitCommit,
			Timestamp:         time.Now().UTC(),
		})
		rep.Environment = baseEnv
		rep.TelemetryStatus = telemetryStatus
		rep.TelemetryMissing = telemetryMissing

		var leakBaseline collector.LeakAuditBaseline
		if !opts.NoLeakAudit && leakAuditor != nil {
			baseCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			leakBaseline = leakAuditor.CaptureFullBaseline(baseCtx)
			cancel()
		}

		rc := suite.RunContext{
			RunID:      cycleRunID,
			Profile:    prof,
			SDKConfig:  sdkCfg,
			Logger:     a.Logger,
			OutputDir:  cycleOutDir,
			WarmupRuns: opts.Warmup,
		}

		var (
			firstErr                     error
			cyclePeakSandboxes           int
			cycleExpectedSandboxOOMKills int
		)
		for idx, s := range selected {
			suiteName := s.Name()
			if idx > 0 {
				if clusterOps != nil {
					waitStart := time.Now()
					a.Logger.Info("waiting for pool drain and slot replenishment before next suite", "nextSuite", suiteName)
					if wErr := clusterOps.WaitForPoolReplenished(ctx, 120*time.Second); wErr != nil {
						if ctx.Err() != nil {
							return nil, ctx.Err()
						}
						a.Logger.Warn("inter-suite pool replenishment did not fully converge; proceeding", "nextSuite", suiteName, "elapsedSeconds", fmt.Sprintf("%.2f", time.Since(waitStart).Seconds()), "error", wErr)
					} else {
						a.Logger.Info("pool replenished before next suite", "nextSuite", suiteName, "elapsedSeconds", fmt.Sprintf("%.2f", time.Since(waitStart).Seconds()))
					}
				}
				cooldown := defaultInterSuiteCooldown
				if opts.InterSuiteCooldownSet {
					cooldown = opts.InterSuiteCooldown
				}
				if cooldown > 0 {
					a.Logger.Info("waiting inter-suite cooldown", "nextSuite", suiteName, "cooldown", cooldown.String())
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(cooldown):
					}
				}
			}
			suiteStart := time.Now().UTC()
			a.Logger.Info("starting benchmark suite", "suite", suiteName, "index", idx+1, "total", len(selected))

			var (
				promBefore  *collector.PromSnapshot
				obdBefore   *collector.OverlayBDSnapshot
				loadSampler *collector.LoadSampler
			)

			suiteHooks := hooks
			if clients != nil {
				if snap, sErr := promScraper.Snapshot(ctx); sErr == nil {
					promBefore = snap
				}
				if snap, oErr := obdProbe.Snapshot(ctx); oErr == nil {
					obdBefore = snap
				}
				if shouldRunLoadSampler(suiteName) {
					interval := loadSamplerInterval(prof)
					loadSampler = collector.NewLoadSampler(collCfg, clients, interval)
					loadSampler.Start(ctx)
					suiteHooks.ActiveSandboxReporter = loadSampler.SetActiveSandboxes
					suiteHooks.StepTelemetrySampler = newCollectorStepTelemetrySampler(loadSampler)
					suiteHooks.NodeLiveSampler = newCollectorNodeLiveSampler(loadSampler)
					if suiteName == "high-density-soak" {
						suiteHooks.SoakLoadSampler = newCollectorSoakSampler(loadSampler, promScraper)
					}
				}
			}

			suiteCtx := suite.WithBenchHooks(ctx, suiteHooks)
			res, opSamples, runErr := s.Run(suiteCtx, rc)

			var sampledProfiles *report.LoadProfiles
			if loadSampler != nil {
				sampledProfiles = loadSampler.Stop()
			}

			if res == nil && runErr != nil {
				res = &report.SuiteResult{
					Name:            suiteName,
					Status:          "failed",
					StartedAt:       suiteStart,
					DurationSeconds: time.Since(suiteStart).Seconds(),
					Errors:          map[string]int{"suite_error": 1},
					Extra:           map[string]any{"error": runErr.Error()},
				}
			}

			if res != nil {
				if p := resolvePeakActiveSandboxes(res, opSamples, loadSampler, nil); p > cyclePeakSandboxes {
					cyclePeakSandboxes = p
				}
				if res.Extra != nil {
					switch v := res.Extra["expected_sandbox_oom_kills"].(type) {
					case int:
						if v > 0 {
							cycleExpectedSandboxOOMKills += v
						}
					case int64:
						if v > 0 {
							cycleExpectedSandboxOOMKills += int(v)
						}
					case float64:
						if v > 0 {
							cycleExpectedSandboxOOMKills += int(math.Round(v))
						}
					}
				}
				if clients != nil {
					if promAfter, sErr := promScraper.Snapshot(ctx); sErr == nil {
						if deltas := collector.ComputeDeltas(promBefore, promAfter); len(deltas) > 0 {
							if res.PromMetricDeltas == nil {
								res.PromMetricDeltas = deltas
							} else {
								for k, v := range deltas {
									if _, exists := res.PromMetricDeltas[k]; !exists {
										res.PromMetricDeltas[k] = v
									}
								}
							}
						}
					}
					if obdAfter, oErr := obdProbe.Snapshot(ctx); oErr == nil && res.OverlayBDMetrics == nil {
						peakActive := resolvePeakActiveSandboxes(res, opSamples, loadSampler, obdAfter)
						res.OverlayBDMetrics = collector.ComputeOverlayBDMetrics(obdBefore, obdAfter, -1, peakActive)
					}
				}
				if len(res.StageAttribution) == 0 {
					if stages := collector.BuildStageAttribution(res.PromMetricDeltas, res.Latencies); len(stages) > 0 {
						res.StageAttribution = stages
					}
				}
				rep.Suites[suiteName] = *res
				mergeLoadProfiles(rep, sampledProfiles, res)
			} else if sampledProfiles != nil {
				mergeLoadProfiles(rep, sampledProfiles, nil)
			}

			if runErr != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("suite %q: %w", suiteName, runErr)
				}
			} else if res != nil && res.Status == "failed" {
				if firstErr == nil {
					firstErr = fmt.Errorf("suite %q failed (%d/%d ops failed)", suiteName, res.FailedOps, res.TotalOps)
				}
			}

			if res != nil {
				a.Logger.Info("completed benchmark suite",
					"suite", suiteName,
					"status", res.Status,
					"durationSeconds", math.Round(res.DurationSeconds*100)/100,
					"succeededOps", res.SucceededOps,
					"failedOps", res.FailedOps,
					"error", runErr,
				)
			} else {
				a.Logger.Info("completed benchmark suite", "suite", suiteName, "error", runErr)
			}

			if clients != nil && idx < len(selected)-1 && ctx.Err() == nil {
				gcCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				if gcErr := clusterOps.TriggerRegistryGC(gcCtx, prof.Environment.BenchNamespace); gcErr != nil {
					a.Logger.Debug("best-effort registry GC skipped", "suite", suiteName, "error", gcErr)
				}
				cancel()
			}

			if ctx.Err() != nil {
				break
			}
		}

		degradedRun := telemetryStatus == collector.TelemetryStatusDegraded
		if !opts.NoLeakAudit {
			switch {
			case clients != nil && leakAuditor != nil:
				var minStateRootFreeGiB float64
				if _, ok := rep.Suites["high-density-soak"]; ok && prof.Suites.HighDensitySoak != nil && prof.Suites.HighDensitySoak.MinStateRootFreeGiB > 0 {
					minStateRootFreeGiB = max(minStateRootFreeGiB, float64(prof.Suites.HighDensitySoak.MinStateRootFreeGiB))
				}
				if _, ok := rep.Suites["mixed-oom-isolation"]; ok && prof.Suites.MixedOOMIsolation != nil && prof.Suites.MixedOOMIsolation.MinStateRootFreeGiB > 0 {
					minStateRootFreeGiB = max(minStateRootFreeGiB, float64(prof.Suites.MixedOOMIsolation.MinStateRootFreeGiB))
				}
				if _, ok := rep.Suites["mixed-workload"]; ok && prof.Suites.MixedWorkload != nil && prof.Suites.MixedWorkload.MinStateRootFreeGiB > 0 {
					minStateRootFreeGiB = max(minStateRootFreeGiB, float64(prof.Suites.MixedWorkload.MinStateRootFreeGiB))
				}
				effectiveGrace := collector.AdaptiveLeakAuditGrace(gracePeriod, cyclePeakSandboxes)
				auditTimeout := effectiveGrace + 45*time.Second
				auditCtx, cancel := context.WithTimeout(context.Background(), auditTimeout)
				audit, auditErr := leakAuditor.Audit(auditCtx, collector.LeakAuditOptions{
					MinStateRootFreeGiB:     minStateRootFreeGiB,
					BaselineHostOOMKills:    leakBaseline.HostOOMKills,
					BaselineCgroupOOMKills:  leakBaseline.CgroupOOMKills,
					ExpectedSandboxOOMKills: cycleExpectedSandboxOOMKills,
					BaselineCleanSlots:      leakBaseline.CleanSlots,
					BaselineNonIdleUblk:     leakBaseline.BaselineNonIdleUblk,
					GracePeriod:             effectiveGrace,
					DegradedTelemetry:       degradedRun,
				})
				cancel()
				if auditErr != nil {
					a.Logger.Warn("post-run leak audit encountered an error", "error", auditErr)
					if firstErr == nil {
						firstErr = fmt.Errorf("post-run leak audit: %w", auditErr)
					}
				} else if audit != nil {
					rep.LeakAudit = audit
					if !audit.Passed && firstErr == nil && !(opts.AllowDegradedTelemetry && degradedRun && audit.Incomplete && !hasObservedLeak(audit)) {
						firstErr = fmt.Errorf("post-run leak audit failed (%d failure(s))", len(audit.Failures))
					}
				}
			case degradedRun:
				rep.LeakAudit = collector.EvaluateLeakAudit(collector.LeakAuditMeasurements{
					DegradedTelemetry: true,
					Checks: map[string]string{
						"sandbox_crs":        "skipped_degraded",
						"snapshot_crs":       "skipped_degraded",
						"admission_slots":    "skipped_degraded",
						"host_oom":           "skipped_degraded",
						"pod_cgroup_oom":     "skipped_degraded",
						"ublk_devices":       "skipped_degraded",
						"firecracker_pids":   "skipped_degraded",
						"stateroot_headroom": "skipped_degraded",
					},
				}, 0)
			}
		}

		if cycleOutDir != "" {
			if writeErr := rep.WriteBundle(cycleOutDir); writeErr != nil {
				if firstErr == nil {
					return rep, writeErr
				}
				a.Logger.Warn("failed to write partial report bundle", "outputDir", cycleOutDir, "error", writeErr)
			}
		}

		return rep, firstErr
	}

	if cycles == 1 {
		rep, cycleErr := runCycle(runID, opts.OutputDir)
		summary.addReport(rep)
		if cycleErr != nil {
			summary.Status = "failed"
			return summary, VerificationError(cycleErr)
		}
		summary.Status = "passed"
		return summary, nil
	}

	cycleInputs := make([]report.CycleRunInput, 0, cycles)
	var (
		firstCycleErr error
		failedCycles  int
	)
	for c := 1; c <= cycles; c++ {
		if ctx.Err() != nil {
			break
		}
		cycleRunID := fmt.Sprintf("%s-cycle-%d", runID, c)
		var cycleOutDir string
		if opts.OutputDir != "" {
			cycleOutDir = filepath.Join(opts.OutputDir, fmt.Sprintf("cycle-%d", c))
		}
		a.Logger.Info("starting benchmark cycle", "cycle", c, "totalCycles", cycles, "runID", cycleRunID)
		rep, cycleErr := runCycle(cycleRunID, cycleOutDir)
		if cycleErr != nil {
			failedCycles++
			if firstCycleErr == nil {
				firstCycleErr = fmt.Errorf("cycle %d: %w", c, cycleErr)
			}
		}
		cycleInputs = append(cycleInputs, report.CycleRunInput{
			Cycle:  c,
			Report: rep,
			Err:    cycleErr,
		})
	}

	agg := report.AggregateCycles(runID, prof.Metadata.Name, prof.Runtime, cycleInputs)
	if opts.OutputDir != "" {
		if writeErr := agg.WriteBundle(opts.OutputDir); writeErr != nil {
			if firstCycleErr == nil {
				return summary, writeErr
			}
			a.Logger.Warn("failed to write multi-cycle aggregate bundle", "outputDir", opts.OutputDir, "error", writeErr)
		}
	}
	summary.Cycles = &cyclesSummary{Total: len(cycleInputs), Passed: len(cycleInputs) - failedCycles, Failed: failedCycles}
	if summary.LeakAudit != nil && !summary.LeakAudit.Skipped {
		// Multi-cycle runs audit per cycle; summarize them as one verdict.
		audited, allPassed := false, true
		for _, in := range cycleInputs {
			if in.Report != nil && in.Report.LeakAudit != nil {
				audited = true
				allPassed = allPassed && in.Report.LeakAudit.Passed
			}
		}
		summary.LeakAudit = &leakAuditSummary{Passed: allPassed, Skipped: !audited}
	}
	if failedCycles > 0 {
		summary.Status = "failed"
		return summary, VerificationError(fmt.Errorf("%d of %d cycles failed: %w", failedCycles, len(cycleInputs), firstCycleErr))
	}
	summary.Status = "passed"
	return summary, nil
}

func shouldRunLoadSampler(suiteName string) bool {
	switch suiteName {
	case "high-density-soak", "schedule-burst", "steady-churn", "density-ramp", "rollout-disruption", "egress-scale", "soft-memory-reclaim", "mixed-workload", "mixed-oom-isolation", "runtime-init-overhead", "volume-benchmark":
		return true
	default:
		return false
	}
}

func hasObservedLeak(a *report.LeakAudit) bool {
	if a == nil {
		return false
	}
	return max(0, a.HostOOMKills-a.ExpectedSandboxOOMKills) > 0 ||
		a.PodCgroupOOMKills > 0 ||
		a.ResidualSandboxCRs > 0 ||
		a.ResidualSnapshotCRs > 0 ||
		a.StuckDeletingSlots > 0 ||
		a.LostCleanSlots > 0 ||
		a.NonCleanResidualSlots > 0 ||
		a.OrphanedUblkDevices > 0 ||
		a.LeakedFirecrackerPIDs > 0
}

func loadSamplerInterval(prof *profile.BenchmarkProfile) time.Duration {
	if prof != nil && prof.Suites.HighDensitySoak != nil && prof.Suites.HighDensitySoak.SamplerIntervalSeconds > 0 {
		return time.Duration(prof.Suites.HighDensitySoak.SamplerIntervalSeconds) * time.Second
	}
	return collector.DefaultSamplerInterval
}

func mergeLoadProfiles(rep *report.Report, sampled *report.LoadProfiles, res *report.SuiteResult) {
	if rep == nil {
		return
	}
	if sampled != nil {
		if rep.LoadProfiles == nil {
			cp := *sampled
			rep.LoadProfiles = &cp
		} else {
			if rep.LoadProfiles.Host == nil {
				rep.LoadProfiles.Host = sampled.Host
			}
			if rep.LoadProfiles.Fastlet == nil {
				rep.LoadProfiles.Fastlet = sampled.Fastlet
			}
			if rep.LoadProfiles.Egress == nil {
				rep.LoadProfiles.Egress = sampled.Egress
			}
			if rep.LoadProfiles.FastletProxy == nil {
				rep.LoadProfiles.FastletProxy = sampled.FastletProxy
			}
			if rep.LoadProfiles.FirecrackerRuntime == nil {
				rep.LoadProfiles.FirecrackerRuntime = sampled.FirecrackerRuntime
			}
			if rep.LoadProfiles.OpenSandboxServer == nil {
				rep.LoadProfiles.OpenSandboxServer = sampled.OpenSandboxServer
			}
			if rep.LoadProfiles.IngressGateway == nil {
				rep.LoadProfiles.IngressGateway = sampled.IngressGateway
			}
		}
	}
	if res == nil || res.Extra == nil {
		return
	}
	if lp, ok := res.Extra["load_profiles"].(*report.LoadProfiles); ok && lp != nil {
		if rep.LoadProfiles == nil {
			cp := *lp
			rep.LoadProfiles = &cp
		} else if len(lp.DensityFrontier) > 0 && len(rep.LoadProfiles.DensityFrontier) == 0 {
			rep.LoadProfiles.DensityFrontier = lp.DensityFrontier
		}
	}
	if df, ok := res.Extra["density_frontier"].([]report.DensityTierRow); ok && len(df) > 0 {
		if rep.LoadProfiles == nil {
			rep.LoadProfiles = &report.LoadProfiles{}
		}
		rep.LoadProfiles.DensityFrontier = df
	}
}

func populateWorkerEnvironment(ctx context.Context, clients *collector.Clients, env *report.EnvironmentFingerprint) {
	if clients == nil || clients.Clientset == nil || env == nil {
		return
	}
	if sv, err := clients.Clientset.Discovery().ServerVersion(); err == nil && sv != nil {
		env.KubernetesVersion = sv.GitVersion
	}
	nodeList, err := clients.Clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return
	}
	nodes := make([]report.NodeInfo, 0, len(nodeList.Items))
	for i := range nodeList.Items {
		n := &nodeList.Items[i]
		if env.ClusterArch == "" {
			if arch := n.Labels[corev1.LabelArchStable]; arch != "" {
				env.ClusterArch = arch
			} else if n.Status.NodeInfo.Architecture != "" {
				env.ClusterArch = n.Status.NodeInfo.Architecture
			}
		}
		nodes = append(nodes, report.NodeInfo{
			Name:             n.Name,
			KernelVersion:    n.Status.NodeInfo.KernelVersion,
			OSImage:          n.Status.NodeInfo.OSImage,
			ContainerRuntime: n.Status.NodeInfo.ContainerRuntimeVersion,
			CPUCapacity:      n.Status.Capacity.Cpu().String(),
			MemoryCapacity:   n.Status.Capacity.Memory().String(),
		})
	}
	env.Nodes = nodes
}

func buildClusterBenchHooks(
	ctx context.Context,
	cfg collector.Config,
	clients *collector.Clients,
	ops *collector.ClusterOps,
	scraper *collector.PrometheusScraper,
) suite.BenchHooks {
	resolver := &collectorNodeResolver{clients: clients, resourceNS: cfg.ResourceNamespace}
	hooks := suite.BenchHooks{
		CacheEvictor:         &collectorCacheEvictor{ops: ops, poolLow: cfg.PoolLow},
		NodeIsolator:         &collectorNodeIsolator{ops: ops},
		NodeResolver:         resolver,
		PublishWaiter:        resolver,
		RolloutTrigger:       &collectorRolloutTrigger{ops: ops},
		EgressScaleTelemetry: &collectorEgressScaleTelemetry{probe: collector.NewEgressPodProbe(cfg, clients, scraper)},
		SoftReclaimOps:       &collectorSoftReclaimOps{ops: ops, clients: clients, scraper: scraper},
		VolumeOps:            &collectorVolumeOps{ops: collector.NewVolumeOps(cfg, clients)},
		OOMBlastRadiusInspector: func(rCtx context.Context, fastletNS, fastletPodName, nodeName string) (*suite.OOMBlastRadiusSnapshot, error) {
			if ops == nil {
				return nil, fmt.Errorf("cluster ops unavailable")
			}
			snap, err := ops.InspectOOMBlastRadius(rCtx, fastletNS, fastletPodName, nodeName)
			if snap == nil {
				return nil, err
			}
			ctrs := make([]suite.DaemonContainerHealth, 0, len(snap.Containers))
			for _, c := range snap.Containers {
				ctrs = append(ctrs, suite.DaemonContainerHealth{
					PodName:               c.PodName,
					ContainerName:         c.ContainerName,
					Ready:                 c.Ready,
					State:                 c.State,
					RestartCount:          c.RestartCount,
					LastTerminationReason: c.LastTerminationReason,
					OOMKilled:             c.OOMKilled,
				})
			}
			return &suite.OOMBlastRadiusSnapshot{
				Timestamp:                snap.Timestamp,
				NodeName:                 snap.NodeName,
				NodeReady:                snap.NodeReady,
				NodeMemoryPressure:       snap.NodeMemoryPressure,
				FastletPodName:           snap.FastletPodName,
				FastletPodPhase:          snap.FastletPodPhase,
				FastletPodReady:          snap.FastletPodReady,
				RuntimePodName:           snap.RuntimePodName,
				RuntimePodReady:          snap.RuntimePodReady,
				Containers:               ctrs,
				TotalRestarts:            snap.TotalRestarts,
				AnyContainerOOMKilled:    snap.AnyContainerOOMKilled,
				SandboxCgroupMemMiB:      snap.SandboxCgroupMemMiB,
				SandboxCgroupLimitMiB:    snap.SandboxCgroupLimitMiB,
				SandboxCgroupMaxEvents:   snap.SandboxCgroupMaxEvents,
				SandboxCgroupOOMEvents:   snap.SandboxCgroupOOMEvents,
				SandboxCgroupOOMKills:    snap.SandboxCgroupOOMKills,
				SiblingContainerOOMKills: snap.SiblingContainerOOMKills,
				PodOuterLocalOOMKills:    snap.PodOuterLocalOOMKills,
				HostVmstatOOMKills:       snap.HostVmstatOOMKills,
				HostMemTotalMiB:          snap.HostMemTotalMiB,
				HostMemAvailableMiB:      snap.HostMemAvailableMiB,
				CgroupProbeSucceeded:     snap.CgroupProbeSucceeded,
				Warnings:                 append([]string(nil), snap.Warnings...),
			}, err
		},
		WakeResumeCounter: func(rCtx context.Context) (int64, error) {
			snap, err := scraper.Snapshot(rCtx)
			if err != nil || snap == nil || snap.Merged == nil {
				return 0, fmt.Errorf("scrape ingress wake flights counter: %w", err)
			}
			// Query real OSEP-0010 ingress OTLP wake-flights counter exported via OTel Collector (:8889/metrics).
			triggeredFilter := map[string]string{"outcome": "triggered"}
			for _, metricName := range []string{"ingress_wake_flights_total", "ingress_wake_flights"} {
				if len(snap.Merged.Samples[metricName]) > 0 {
					return int64(math.Round(snap.Merged.Sum(metricName, triggeredFilter))), nil
				}
			}
			return 0, fmt.Errorf("ingress wake flights metric unavailable")
		},
		SoakNodeMemoryMiB:    detectSoakNodeMemoryMiB(ctx, clients),
		SoakNodeMemorySource: "k8s_node_allocatable",
		RequireNodeMemory:    true,
		WaitForPoolReplenished: func(rCtx context.Context) error {
			return ops.WaitForPoolReplenished(rCtx, 120*time.Second)
		},
	}
	return hooks
}

func detectSoakNodeMemoryMiB(ctx context.Context, clients *collector.Clients) int {
	if clients == nil || clients.Clientset == nil {
		return 0
	}
	nodes, err := clients.Clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil || len(nodes.Items) == 0 {
		return 0
	}
	var fcMemBytes, allMemBytes int64
	for i := range nodes.Items {
		n := &nodes.Items[i]
		mem := n.Status.Allocatable.Memory().Value()
		if mem <= 0 {
			mem = n.Status.Capacity.Memory().Value()
		}
		allMemBytes += mem
		if n.Labels["fast-sandbox.io/firecracker-node"] == "true" {
			fcMemBytes += mem
		}
	}
	target := fcMemBytes
	if target <= 0 {
		target = allMemBytes
	}
	if target <= 0 {
		return 0
	}
	return int(target / (1024 * 1024))
}

type collectorCacheEvictor struct {
	ops     *collector.ClusterOps
	poolLow int
}

func (e *collectorCacheEvictor) EvictOverlayBDCaches(ctx context.Context, nodeName string) error {
	return e.ops.EvictOverlayBDCaches(ctx, collector.EvictCacheOptions{
		NodeName: nodeName,
		PoolLow:  e.poolLow,
	})
}

type collectorNodeIsolator struct {
	ops *collector.ClusterOps
}

func (i *collectorNodeIsolator) IsolateNodeFastlets(ctx context.Context, nodeName string) (func(context.Context) error, error) {
	state, err := i.ops.IsolateFastletNode(ctx, nodeName)
	if err != nil {
		return nil, err
	}
	return func(restoreCtx context.Context) error {
		if err := i.ops.RestoreFastletNode(restoreCtx, nodeName); err != nil {
			return err
		}
		if state != nil && len(state.DeletedPods) > 0 {
			return i.ops.WaitForFastletOnNodeReady(restoreCtx, nodeName)
		}
		return nil
	}, nil
}

type collectorRolloutTrigger struct {
	ops *collector.ClusterOps
}

func toSuiteRolloutResult(res *collector.RolloutTriggerResult) *suite.RolloutTriggerResult {
	if res == nil {
		return nil
	}
	return &suite.RolloutTriggerResult{
		Scenario:                    res.Scenario,
		Target:                      res.Target,
		TargetNode:                  res.TargetNode,
		DurationSeconds:             res.DurationSeconds,
		AffectedPods:                res.AffectedPods,
		RolloutCompleted:            res.RolloutCompleted,
		Detail:                      res.Detail,
		UpgradePhases:               res.UpgradePhases,
		FinalUpgradePhase:           res.FinalUpgradePhase,
		SurgeReadySeconds:           res.SurgeReadySeconds,
		DrainCompleteSeconds:        res.DrainCompleteSeconds,
		PoolFastletPodsUnchanged:    res.PoolFastletPodsUnchanged,
		PoolRevisionUnchanged:       res.PoolRevisionUnchanged,
		UnexpectedFastletPodChanges: res.UnexpectedFastletPodChanges,
		OldPodsDraining:             res.OldPodsDraining,
		BlockedLivelockDetected:     res.BlockedLivelockDetected,
		ControllerPatchAt:           res.ControllerPatchAt,
		ControllerTermAt:            res.ControllerTermAt,
		ControllerReadyAt:           res.ControllerReadyAt,
		OldFastletPods:              res.OldFastletPods,
		NewFastletPods:              res.NewFastletPods,
		DrainingOldPods:             res.DrainingOldPods,
	}
}

type collectorPoolRolloutSession struct {
	handle *collector.PoolRolloutHandle
}

func (s *collectorPoolRolloutSession) Target() string           { return s.handle.Target() }
func (s *collectorPoolRolloutSession) OldFastletPods() []string { return s.handle.OldFastletPods() }
func (s *collectorPoolRolloutSession) WaitDraining(ctx context.Context, timeout time.Duration) (*suite.RolloutTriggerResult, error) {
	res, err := s.handle.WaitDraining(ctx, timeout)
	return toSuiteRolloutResult(res), err
}
func (s *collectorPoolRolloutSession) OldPodsAlive(ctx context.Context) (int, error) {
	return s.handle.OldPodsAlive(ctx)
}
func (s *collectorPoolRolloutSession) PodAlive(ctx context.Context, podName string) (bool, error) {
	return s.handle.PodAlive(ctx, podName)
}
func (s *collectorPoolRolloutSession) WaitPodsDeleted(ctx context.Context, podNames []string, timeout time.Duration) error {
	return s.handle.WaitPodsDeleted(ctx, podNames, timeout)
}
func (s *collectorPoolRolloutSession) WaitCompleted(ctx context.Context, timeout time.Duration) (*suite.RolloutTriggerResult, error) {
	res, err := s.handle.WaitCompleted(ctx, timeout)
	return toSuiteRolloutResult(res), err
}
func (s *collectorPoolRolloutSession) Finish(rollback bool) error {
	return s.handle.Finish(rollback)
}

func (t *collectorRolloutTrigger) TriggerRollout(ctx context.Context, scenario string, opts suite.RolloutTriggerOptions) (*suite.RolloutTriggerResult, error) {
	res, err := t.ops.TriggerRollout(ctx, scenario, collector.RolloutTriggerOptions{
		PoolName:          opts.PoolName,
		DaemonSetName:     opts.DaemonSetName,
		DeploymentName:    opts.DeploymentName,
		NodeName:          opts.NodeName,
		Timeout:           opts.Timeout,
		ColocationHold:    opts.ColocationHold,
		BlockedObserve:    opts.BlockedObserve,
		PollInterval:      opts.PollInterval,
		RelaxAntiAffinity: opts.RelaxAntiAffinity,
		AllowPreDrain:     opts.AllowPreDrain,
		OnBeforePatch:     opts.OnBeforePatch,
		OnColocationReady: opts.OnColocationReady,
	})
	return toSuiteRolloutResult(res), err
}

func (t *collectorRolloutTrigger) PreparePoolRolloutTarget(ctx context.Context, opts suite.RolloutTriggerOptions) (string, bool, func() error, error) {
	return t.ops.PreparePoolRolloutTarget(ctx, collector.RolloutTriggerOptions{
		PoolName:          opts.PoolName,
		NodeName:          opts.NodeName,
		Timeout:           opts.Timeout,
		PollInterval:      opts.PollInterval,
		RelaxAntiAffinity: opts.RelaxAntiAffinity,
	})
}

func (t *collectorRolloutTrigger) PrepareColocationNode(ctx context.Context, poolName, nodeName string) (func() error, error) {
	return t.ops.PrepareColocationNode(ctx, poolName, nodeName)
}

func (t *collectorRolloutTrigger) PoolFastletPods(ctx context.Context, poolName string) ([]string, error) {
	return t.ops.ListPoolFastletPodNames(ctx, poolName)
}

func (t *collectorRolloutTrigger) BeginPoolRollout(ctx context.Context, opts suite.RolloutTriggerOptions) (suite.PoolRolloutSession, error) {
	handle, err := t.ops.BeginPoolRollout(ctx, collector.RolloutTriggerOptions{
		PoolName:          opts.PoolName,
		Timeout:           opts.Timeout,
		PollInterval:      opts.PollInterval,
		RelaxAntiAffinity: opts.RelaxAntiAffinity,
		AllowPreDrain:     opts.AllowPreDrain,
	})
	if err != nil {
		return nil, err
	}
	return &collectorPoolRolloutSession{handle: handle}, nil
}

type collectorNodeDrainSession struct {
	handle *collector.NodeDrainHandle
}

func (s *collectorNodeDrainSession) TargetNode() string    { return s.handle.TargetNode() }
func (s *collectorNodeDrainSession) FastletPods() []string { return s.handle.FastletPods() }
func (s *collectorNodeDrainSession) PodAlive(ctx context.Context, podName string) (bool, error) {
	return s.handle.PodAlive(ctx, podName)
}
func (s *collectorNodeDrainSession) EvictFastletPods(ctx context.Context, timeout time.Duration) error {
	return s.handle.EvictFastletPods(ctx, timeout)
}
func (s *collectorNodeDrainSession) Finish(ctx context.Context) error {
	return s.handle.Finish(ctx)
}

func (t *collectorRolloutTrigger) BeginNodeDrain(ctx context.Context, poolName, nodeName string) (suite.NodeDrainSession, error) {
	handle, err := t.ops.BeginNodeDrain(ctx, poolName, nodeName)
	if err != nil {
		return nil, err
	}
	return &collectorNodeDrainSession{handle: handle}, nil
}

func (t *collectorRolloutTrigger) SandboxPlacement(ctx context.Context, sandboxID string) (*suite.SandboxPlacement, error) {
	podName, podUID, nodeName, err := t.ops.ResolveSandboxPlacement(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	return &suite.SandboxPlacement{
		FastletPodName: podName,
		FastletPodUID:  podUID,
		NodeName:       nodeName,
	}, nil
}

type collectorNodeResolver struct {
	clients    *collector.Clients
	resourceNS string
}

func (r *collectorNodeResolver) SandboxNode(ctx context.Context, sandboxID string) (string, error) {
	if r.clients == nil || r.clients.DynamicClient == nil {
		return "", fmt.Errorf("dynamic client unavailable")
	}
	for _, gvr := range []struct {
		res func() (*unstructured.Unstructured, error)
	}{
		{res: func() (*unstructured.Unstructured, error) {
			return r.clients.DynamicClient.Resource(collector.SandboxGVRV1Alpha2).Namespace(r.resourceNS).Get(ctx, sandboxID, metav1.GetOptions{})
		}},
		{res: func() (*unstructured.Unstructured, error) {
			return r.clients.DynamicClient.Resource(collector.SandboxGVRV1Alpha1).Namespace(r.resourceNS).Get(ctx, sandboxID, metav1.GetOptions{})
		}},
	} {
		u, err := gvr.res()
		if err != nil {
			continue
		}
		if node := extractNodeNameFromSandbox(u); node != "" {
			return node, nil
		}
		if podName := extractFastletPodNameFromSandbox(u); podName != "" && r.clients.Clientset != nil {
			podNS := r.resourceNS
			if podNS == "" {
				podNS = u.GetNamespace()
			}
			pod, pErr := r.clients.Clientset.CoreV1().Pods(podNS).Get(ctx, podName, metav1.GetOptions{})
			if pErr == nil && pod != nil && strings.TrimSpace(pod.Spec.NodeName) != "" {
				return strings.TrimSpace(pod.Spec.NodeName), nil
			}
		}
	}
	return "", fmt.Errorf("could not resolve node for sandbox %q", sandboxID)
}

func (r *collectorNodeResolver) SandboxNodes(ctx context.Context, sandboxIDs []string) (map[string]string, error) {
	if len(sandboxIDs) == 0 {
		return nil, nil
	}
	if r.clients == nil || r.clients.DynamicClient == nil {
		return nil, fmt.Errorf("dynamic client unavailable")
	}
	sandboxes, err := r.clients.DynamicClient.Resource(collector.SandboxGVRV1Alpha2).Namespace(r.resourceNS).List(ctx, metav1.ListOptions{})
	if apierrors.IsNotFound(err) {
		sandboxes, err = r.clients.DynamicClient.Resource(collector.SandboxGVRV1Alpha1).Namespace(r.resourceNS).List(ctx, metav1.ListOptions{})
	}
	if err != nil {
		return nil, fmt.Errorf("list Sandbox CRs: %w", err)
	}
	wanted := make(map[string]struct{}, len(sandboxIDs))
	for _, id := range sandboxIDs {
		wanted[id] = struct{}{}
	}
	nodes := make(map[string]string, len(wanted))
	podSandboxes := make(map[types.NamespacedName][]string)
	for i := range sandboxes.Items {
		sbx := &sandboxes.Items[i]
		id := sbx.GetName()
		if _, ok := wanted[id]; !ok {
			continue
		}
		if node := extractNodeNameFromSandbox(sbx); node != "" {
			nodes[id] = node
		} else if pod := extractFastletPodNameFromSandbox(sbx); pod != "" {
			key := types.NamespacedName{Namespace: sbx.GetNamespace(), Name: pod}
			podSandboxes[key] = append(podSandboxes[key], id)
		}
	}
	if len(podSandboxes) == 0 {
		return nodes, nil
	}
	if r.clients.Clientset == nil {
		return nodes, fmt.Errorf("Kubernetes client unavailable for Fastlet Pod placements")
	}
	pods, err := r.clients.Clientset.CoreV1().Pods(r.resourceNS).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nodes, fmt.Errorf("list Pods for Fastlet placements: %w", err)
	}
	for _, pod := range pods.Items {
		if node := strings.TrimSpace(pod.Spec.NodeName); node != "" {
			for _, id := range podSandboxes[types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}] {
				nodes[id] = node
			}
		}
	}
	return nodes, nil
}

func (r *collectorNodeResolver) WaitSandboxPublished(ctx context.Context, sandboxID string, pollInterval time.Duration) error {
	_, _, err := r.waitSandboxPublished(ctx, sandboxID, pollInterval, nil)
	return err
}

func (r *collectorNodeResolver) WaitSandboxPublishedWithObserver(
	ctx context.Context,
	sandboxID string,
	pollInterval time.Duration,
	probePodAlive func(context.Context) (alive bool, checked bool),
) (bool, bool, error) {
	return r.waitSandboxPublished(ctx, sandboxID, pollInterval, probePodAlive)
}

func (r *collectorNodeResolver) waitSandboxPublished(
	ctx context.Context,
	sandboxID string,
	pollInterval time.Duration,
	probePodAlive func(context.Context) (alive bool, checked bool),
) (preserved bool, checkedAny bool, err error) {
	preserved = true
	if r.clients == nil || r.clients.DynamicClient == nil || strings.TrimSpace(sandboxID) == "" {
		return preserved, false, nil
	}
	if pollInterval < 200*time.Millisecond {
		pollInterval = 200 * time.Millisecond
	}
	for {
		// Sample Pod liveness strictly BEFORE reading the Sandbox CR: monotonic state
		// transitions guarantee that (!podAlive && CR != Published) proves premature Pod
		// deletion, whereas a Pod deleted immediately after Published will not false-fail.
		var podAlive, podChecked bool
		if probePodAlive != nil {
			podAlive, podChecked = probePodAlive(ctx)
		}
		var runtimeState string
		var checkpointPublishState string
		var foundCR bool
		var hasTransientErr bool
		var lastGetErr error
		for _, fetch := range []func() (*unstructured.Unstructured, error){
			func() (*unstructured.Unstructured, error) {
				return r.clients.DynamicClient.Resource(collector.SandboxGVRV1Alpha2).Namespace(r.resourceNS).Get(ctx, sandboxID, metav1.GetOptions{})
			},
			func() (*unstructured.Unstructured, error) {
				return r.clients.DynamicClient.Resource(collector.SandboxGVRV1Alpha1).Namespace(r.resourceNS).Get(ctx, sandboxID, metav1.GetOptions{})
			},
		} {
			u, getErr := fetch()
			if getErr != nil {
				lastGetErr = getErr
				if !apierrors.IsNotFound(getErr) {
					hasTransientErr = true
				}
				continue
			}
			foundCR = true
			if v, ok, _ := unstructured.NestedString(u.Object, "status", "runtime", "state"); ok {
				runtimeState = strings.TrimSpace(v)
			}
			if v, ok, _ := unstructured.NestedString(u.Object, "status", "runtime", "checkpoint", "publishState"); ok {
				checkpointPublishState = strings.TrimSpace(v)
			}
			break
		}
		if !foundCR {
			if !hasTransientErr {
				return preserved, checkedAny, fmt.Errorf("sandbox %s CR not found while waiting for checkpoint publish: %w", sandboxID, lastGetErr)
			}
			select {
			case <-ctx.Done():
				return preserved, checkedAny, fmt.Errorf("wait for sandbox %s checkpoint publish (last get error: %v): %w", sandboxID, lastGetErr, ctx.Err())
			case <-time.After(pollInterval):
			}
			continue
		}
		if runtimeState == "" && checkpointPublishState == "" {
			if podChecked {
				checkedAny = true
				if !podAlive {
					preserved = false
				}
			}
			select {
			case <-ctx.Done():
				return preserved, checkedAny, fmt.Errorf("wait for sandbox %s checkpoint publish (empty runtime status): %w", sandboxID, ctx.Err())
			case <-time.After(pollInterval):
			}
			continue
		}
		if strings.EqualFold(checkpointPublishState, "failed") || strings.EqualFold(checkpointPublishState, "lost") {
			if podChecked {
				checkedAny = true
				if !podAlive {
					preserved = false
				}
			}
			return preserved, checkedAny, fmt.Errorf("sandbox %s checkpoint publish entered state=%s", sandboxID, checkpointPublishState)
		}
		if strings.EqualFold(checkpointPublishState, "published") {
			if podChecked && podAlive {
				checkedAny = true
			}
			return preserved, checkedAny, nil
		}
		if strings.EqualFold(checkpointPublishState, "publishing") {
			if podChecked {
				checkedAny = true
				if !podAlive {
					preserved = false
				}
			}
			select {
			case <-ctx.Done():
				return preserved, checkedAny, fmt.Errorf("wait for sandbox %s checkpoint publish (checkpoint.publishState=%s): %w", sandboxID, checkpointPublishState, ctx.Err())
			case <-time.After(pollInterval):
			}
			continue
		}
		switch strings.ToLower(runtimeState) {
		case "publishing", "pausing", "running", "ready", "creating", "pending", "starting":
			if podChecked {
				checkedAny = true
				if !podAlive {
					preserved = false
				}
			}
			select {
			case <-ctx.Done():
				return preserved, checkedAny, fmt.Errorf("wait for sandbox %s checkpoint publish (last runtime.state=%s): %w", sandboxID, runtimeState, ctx.Err())
			case <-time.After(pollInterval):
			}
		case "failed", "stopped", "unavailable":
			if podChecked {
				checkedAny = true
				if !podAlive {
					preserved = false
				}
			}
			return preserved, checkedAny, fmt.Errorf("sandbox %s entered runtime.state=%s while waiting for checkpoint publish", sandboxID, runtimeState)
		default:
			if podChecked && podAlive {
				checkedAny = true
			}
			return preserved, checkedAny, nil
		}
	}
}

func extractNodeNameFromSandbox(u *unstructured.Unstructured) string {
	if u == nil {
		return ""
	}
	for _, path := range [][]string{
		{"status", "nodeName"},
		{"status", "assignment", "nodeName"},
		{"status", "assignedNode"},
		{"spec", "nodeName"},
	} {
		if v, found, _ := unstructured.NestedString(u.Object, path...); found && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func extractFastletPodNameFromSandbox(u *unstructured.Unstructured) string {
	if u == nil {
		return ""
	}
	for _, path := range [][]string{
		{"status", "placement", "fastletName"},
		{"status", "assignment", "fastletPod"},
		{"status", "assignment", "fastletName"},
		{"status", "fastletName"},
		{"status", "podName"},
		{"status", "assignedPod"},
	} {
		if v, found, _ := unstructured.NestedString(u.Object, path...); found && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func resolvePeakActiveSandboxes(res *report.SuiteResult, samples []suite.OperationSample, loadSampler *collector.LoadSampler, obdAfter *collector.OverlayBDSnapshot) int {
	peak := 0
	if loadSampler != nil {
		if p := loadSampler.PeakActiveSandboxes(); p > peak {
			peak = p
		}
	}
	if res != nil && res.Extra != nil {
		if df, ok := res.Extra["density_frontier"].([]report.DensityTierRow); ok {
			for _, row := range df {
				if row.ActiveSandboxes > peak {
					peak = row.ActiveSandboxes
				}
			}
		}
		if fs, ok := res.Extra["fleet_size"].(int); ok && fs > peak {
			peak = fs
		}
		if pa, ok := res.Extra["peak_active_sandboxes"].(int); ok && pa > peak {
			peak = pa
		}
	}
	if peak > 0 {
		return peak
	}
	if obdAfter != nil {
		inUse := 0
		for _, n := range obdAfter.Nodes {
			if n.Pool != nil {
				inUse += n.Pool.InUse
			}
		}
		if inUse > peak {
			peak = inUse
		}
	}
	if peak > 0 {
		return peak
	}
	if len(samples) > 0 {
		uniq := make(map[string]struct{})
		for _, sm := range samples {
			if sm.SandboxID != "" {
				uniq[sm.SandboxID] = struct{}{}
			}
		}
		if len(uniq) > peak {
			peak = len(uniq)
		}
	}
	return peak
}

type collectorStepTelemetrySampler struct {
	sampler *collector.LoadSampler
}

func (c *collectorStepTelemetrySampler) Snapshot(ctx context.Context) (*suite.StepTelemetrySnapshot, error) {
	return c.SnapshotNodes(ctx, nil, nil)
}

func (c *collectorStepTelemetrySampler) SnapshotNodes(ctx context.Context, targetNodes, memoryNodes []string) (*suite.StepTelemetrySnapshot, error) {
	snap, err := c.sampler.TakeHostMemoryAndProcessSnapshot(ctx, targetNodes, memoryNodes)
	if err != nil {
		return nil, err
	}
	return &suite.StepTelemetrySnapshot{
		MemTotalMiB:            snap.MemTotalMiB,
		MemAvailableMiB:        snap.MemAvailableMiB,
		CachedMiB:              snap.CachedMiB,
		BuffersMiB:             snap.BuffersMiB,
		SlabMiB:                snap.SlabMiB,
		SReclaimableMiB:        snap.SReclaimableMiB,
		SUnreclaimMiB:          snap.SUnreclaimMiB,
		FCPIDCount:             snap.FCPIDCount,
		FCPssTotalMiB:          snap.FCPssTotalMiB,
		FCPssAvgMiB:            snap.FCPssAvgMiB,
		FCRssTotalMiB:          snap.FCRssTotalMiB,
		FCRssAvgMiB:            snap.FCRssAvgMiB,
		FastletRSSMiB:          snap.FastletRSSMiB,
		EgressRSSMiB:           snap.EgressRSSMiB,
		UblkdRSSMiB:            snap.UblkdRSSMiB,
		ProxyRSSMiB:            snap.ProxyRSSMiB,
		CPUUtilPct:             snap.CPUUtilPct,
		Load1m:                 snap.Load1m,
		CPUPressureSomeAvg60:   snap.CPUPressureSomeAvg60,
		MemPressureFullAvg60:   snap.MemPressureFullAvg60,
		PerNodeMemAvailableMiB: snap.PerNodeMemAvailableMiB,
		PerNodeSlabMiB:         snap.PerNodeSlabMiB,
		PerNodeSUnreclaimMiB:   snap.PerNodeSUnreclaimMiB,
	}, nil
}

func newCollectorStepTelemetrySampler(sampler *collector.LoadSampler) suite.StepTelemetrySampler {
	return &collectorStepTelemetrySampler{sampler: sampler}
}

func newCollectorNodeLiveSampler(sampler *collector.LoadSampler) func(string) (suite.NodeLiveSample, bool) {
	return func(nodeName string) (suite.NodeLiveSample, bool) {
		if sampler == nil {
			return suite.NodeLiveSample{}, false
		}
		h, ok := sampler.LatestNodeSnapshot(nodeName)
		if !ok {
			return suite.NodeLiveSample{}, false
		}
		return suite.NodeLiveSample{
			NodeName:             h.NodeName,
			CPUUtilPct:           h.CPUUtilPct,
			CPUIOWaitPct:         h.CPUIOWaitPct,
			Load1m:               h.Load1m,
			MemTotalMiB:          h.MemTotalMiB,
			MemAvailableMiB:      h.MemAvailableMiB,
			SlabMiB:              h.SlabMiB,
			SUnreclaimMiB:        h.SUnreclaimMiB,
			CPUPressureSomeAvg10: h.CPUPSI.SomeAvg10,
			CPUPressureSomeAvg60: h.CPUPSI.SomeAvg60,
			MemPressureFullAvg10: h.MemoryPSI.FullAvg10,
			MemPressureFullAvg60: h.MemoryPSI.FullAvg60,
			IOPressureFullAvg10:  h.IOPSI.FullAvg10,
			HostOOMKills:         h.OOMKillTotal,
			PodCgroupOOMKills:    sampler.LatestPodCgroupOOMDelta(),
			StateRootFreeGiB:     h.StateRootFreeGiB,
			ActiveUblkDevices:    h.ActiveUblkDevices,
			FirecrackerPIDCount:  h.FirecrackerPIDCount,
		}, true
	}
}

type collectorEgressScaleTelemetry struct {
	probe *collector.EgressPodProbe
}

func (c *collectorEgressScaleTelemetry) ListFastletPods(ctx context.Context) ([]suite.FastletPodRef, error) {
	pods, err := c.probe.ListFastletPods(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]suite.FastletPodRef, 0, len(pods))
	for _, p := range pods {
		out = append(out, suite.FastletPodRef{
			Namespace: p.Namespace,
			PodName:   p.PodName,
			NodeName:  p.NodeName,
			PodIP:     p.PodIP,
		})
	}
	return out, nil
}

func (c *collectorEgressScaleTelemetry) SnapshotPod(ctx context.Context, namespace, podName string) (*suite.EgressPodTelemetrySnapshot, error) {
	snap, err := c.probe.SnapshotPod(ctx, namespace, podName)
	if snap == nil {
		return nil, err
	}
	convert := func(in collector.ContainerProcTelemetry) suite.EgressContainerTelemetry {
		return suite.EgressContainerTelemetry{
			Timestamp:       in.Timestamp,
			CPUUsageUsec:    in.CPUUsageUsec,
			CPUUserUsec:     in.CPUUserUsec,
			CPUSystemUsec:   in.CPUSystemUsec,
			NrPeriods:       in.NrPeriods,
			NrThrottled:     in.NrThrottled,
			ThrottledUsec:   in.ThrottledUsec,
			CgroupMemMiB:    in.CgroupMemMiB,
			PrimaryRSSMiB:   in.PrimaryRSSMiB,
			PrimaryOpenFDs:  in.PrimaryOpenFDs,
			PrimaryThreads:  in.PrimaryThreads,
			MitmRSSMiB:      in.MitmRSSMiB,
			MitmOpenFDs:     in.MitmOpenFDs,
			MitmThreads:     in.MitmThreads,
			MitmPIDCount:    in.MitmPIDCount,
			Goroutines:      in.Goroutines,
			PromCPUSeconds:  in.PromCPUSeconds,
			NftFastLines:    in.NftFastLines,
			NftMitmLines:    in.NftMitmLines,
			NftGatewayLines: in.NftGatewayLines,
		}
	}
	return &suite.EgressPodTelemetrySnapshot{
		Timestamp: snap.Timestamp,
		Namespace: snap.Namespace,
		PodName:   snap.PodName,
		NodeName:  snap.NodeName,
		Egress:    convert(snap.Egress),
		Fastlet:   convert(snap.Fastlet),
		Warnings:  snap.Warnings,
	}, err
}

func (c *collectorEgressScaleTelemetry) ReadDenyFirstLogs(ctx context.Context, namespace, podName string, since time.Time) ([]suite.EgressDenyFirstTiming, error) {
	entries, err := c.probe.ReadDenyFirstLogs(ctx, namespace, podName, since)
	if err != nil {
		return nil, err
	}
	out := make([]suite.EgressDenyFirstTiming, 0, len(entries))
	for _, e := range entries {
		out = append(out, suite.EgressDenyFirstTiming{
			SubjectUID:    e.SubjectUID,
			TotalMs:       e.TotalMs,
			DenyFirstMs:   e.DenyFirstMs,
			DNSRedirectMs: e.DNSRedirectMs,
			MitmMs:        e.MitmMs,
		})
	}
	return out, nil
}

type collectorSoftReclaimOps struct {
	ops     *collector.ClusterOps
	clients *collector.Clients
	scraper *collector.PrometheusScraper
}

func (c *collectorSoftReclaimOps) PrepareNode(ctx context.Context) (string, func(context.Context) error, error) {
	return c.ops.PrepareSoftReclaimNode(ctx, c.scraper)
}

func (c *collectorSoftReclaimOps) CreateTempPool(ctx context.Context, cfg suite.SoftReclaimPoolConfig) (*suite.SoftReclaimPoolInfo, func(context.Context) error, error) {
	h, err := c.ops.CreateTempSoftReclaimPool(ctx, collector.SoftReclaimPoolSpec{
		Mode:                  cfg.Mode,
		EnableSoftReclaim:     cfg.EnableSoftReclaim,
		TargetBudgetMiB:       cfg.TargetBudgetMiB,
		MinSlots:              cfg.MinSlots,
		TemplateVCPUs:         cfg.TemplateVCPUs,
		TemplateMemoryMiB:     cfg.TemplateMemoryMiB,
		OvercommitMemoryRatio: cfg.OvercommitMemoryRatio,
		FastletImage:          cfg.FastletImage,
		TargetNode:            cfg.TargetNode,
	})
	if err != nil {
		return nil, nil, err
	}
	beforeSnap, _ := collector.ScrapeFastletPromSnapshot(ctx, c.clients, c.scraper, h.Namespace, h.FastletPodName)
	info := &suite.SoftReclaimPoolInfo{
		PoolName: h.PoolName, Namespace: h.Namespace, FastletPodName: h.FastletPodName,
		NodeName: h.NodeName, KernelVersion: h.KernelVersion, FastletImage: h.FastletImage,
		BudgetMiB: h.BudgetMiB, SandboxMemoryMiB: h.SandboxMemoryMiB, MaxSlots: h.MaxSlots,
		CollectPromDeltas: func(snapCtx context.Context) (map[string]float64, error) {
			afterSnap, sErr := collector.ScrapeFastletPromSnapshot(snapCtx, c.clients, c.scraper, h.Namespace, h.FastletPodName)
			if sErr != nil {
				return nil, sErr
			}
			return collector.ComputeDeltas(beforeSnap, afterSnap), nil
		},
	}
	return info, func(cleanCtx context.Context) error { return c.ops.DeleteTempSoftReclaimPool(cleanCtx, h) }, nil
}

func (c *collectorSoftReclaimOps) ScrapeFastlet(ctx context.Context, namespace, podName string, includeEffectiveMem bool) (*suite.SoftReclaimMetrics, error) {
	s, err := collector.ScrapeFastletSoftReclaimMetrics(ctx, c.clients, c.scraper, namespace, podName, includeEffectiveMem)
	if err != nil || s == nil {
		return nil, err
	}
	return &suite.SoftReclaimMetrics{
		AggregateMemoryMiB: s.AggregateMemoryMiB, AggregateLimitMiB: s.AggregateLimitMiB,
		BalloonInflatedMiB: s.BalloonInflatedMiB, ReclaimedBytesBalloon: s.ReclaimedBytesBalloon,
		ReclaimedBytesCgroup: s.ReclaimedBytesCgroup, GuestOOMEvents: s.GuestOOMEvents,
		HostOOMEvents: s.HostOOMEvents, WaitDeflateTimeouts: s.WaitDeflateTimeouts,
		MetricsPresent: s.MetricsPresent, EffectiveMemory: s.EffectiveMemory, AdmissionBlocked: s.AdmissionBlocked,
	}, nil
}

func newCollectorSoakSampler(sampler *collector.LoadSampler, scraper *collector.PrometheusScraper) suite.SoakLoadSampler {
	var (
		baseMu              sync.Mutex
		baselineMemAvailMiB float64
	)
	if host, ok := sampler.LatestHostSnapshot(); ok && host.MemAvailableMiB > 0 {
		baselineMemAvailMiB = host.MemAvailableMiB
	}

	return suite.SoakLoadSamplerFunc(func(sampleCtx context.Context) (*suite.SoakLoadSample, error) {
		out := &suite.SoakLoadSample{
			LoadProfiles: sampler.Aggregate(),
		}
		baseMu.Lock()
		baseMem := baselineMemAvailMiB
		baseMu.Unlock()

		if host, ok := sampler.LatestHostSnapshot(); ok {
			out.CPUPressureSomeAvg60 = host.CPUPSI.SomeAvg60
			out.MemPressureFullAvg60 = host.MemoryPSI.FullAvg60
			out.MemAvailableMiB = host.MemAvailableMiB
			out.StateRootFreeGiB = host.StateRootFreeGiB
			out.OOMKills = int(host.OOMKillTotal)
			if baseMem <= 0 && host.MemAvailableMiB > 0 {
				baseMu.Lock()
				if baselineMemAvailMiB <= 0 {
					baselineMemAvailMiB = host.MemAvailableMiB
				}
				baseMem = baselineMemAvailMiB
				baseMu.Unlock()
			}
		}
		out.OOMKills += int(sampler.LatestPodCgroupOOMDelta())

		if snap, err := sampler.TakeHostMemoryAndProcessSnapshot(sampleCtx, nil, nil); err == nil && snap != nil {
			if snap.MemAvailableMiB > 0 {
				out.MemAvailableMiB = snap.MemAvailableMiB
				if baseMem <= 0 {
					baseMu.Lock()
					if baselineMemAvailMiB <= 0 {
						baselineMemAvailMiB = snap.MemAvailableMiB
					}
					baseMem = baselineMemAvailMiB
					baseMu.Unlock()
				}
			}
			if snap.CPUPressureSomeAvg60 > out.CPUPressureSomeAvg60 {
				out.CPUPressureSomeAvg60 = snap.CPUPressureSomeAvg60
			}
			if snap.MemPressureFullAvg60 > out.MemPressureFullAvg60 {
				out.MemPressureFullAvg60 = snap.MemPressureFullAvg60
			}
			out.FCPssMiBPerSandbox = snap.FCPssAvgMiB
			out.FCRssMiBPerSandbox = snap.FCRssAvgMiB
			activeCount := snap.FCPIDCount
			if peak := sampler.PeakActiveSandboxes(); activeCount <= 0 && peak > 0 {
				activeCount = peak
			}
			if activeCount > 0 && baseMem > 0 && snap.MemAvailableMiB > 0 {
				delta := baseMem - snap.MemAvailableMiB
				if delta > 0 {
					out.ResidentMiBPerSandbox = delta / float64(activeCount)
				}
			}
			if out.ResidentMiBPerSandbox <= 0 && snap.FCPssAvgMiB > 0 {
				out.ResidentMiBPerSandbox = snap.FCPssAvgMiB
			}
		}

		if deleting, ok := sampler.LatestDeletingSlots(); ok {
			out.DeletingSlots = deleting
		} else if scraper != nil {
			if snap, err := scraper.Snapshot(sampleCtx); err == nil && snap != nil && snap.Merged != nil {
				out.DeletingSlots = int(math.Round(snap.Merged.Sum("fast_sandbox_fastlet_admission_slots", map[string]string{"state": "deleting"})))
			}
		}
		return out, nil
	})
}

// templateResolution records how the golden template used by a worker run was obtained.
type templateResolution struct {
	TemplateID string `json:"template_id"`
	// Action is one of: explicit, profile, reused, adopted_pending, created, unsupported
	// (server without /v1/templates), unavailable (catalog unreachable; Err is set), none.
	// Error carries the detail for the unsupported / unavailable outcomes.
	Action      string `json:"action"`
	Image       string `json:"image,omitempty"`
	ManifestRef string `json:"manifest_ref,omitempty"`
	Error       string `json:"error,omitempty"`
}

// resolveWorkerTemplate honors an explicit --template-id (verifying it when the catalog is
// reachable) and otherwise resolves the golden template from the server catalog.
func resolveWorkerTemplate(
	ctx context.Context,
	prof *profile.BenchmarkProfile,
	sdkCfg opensandbox.ConnectionConfig,
	explicitID string,
	log *slog.Logger,
	pollInterval time.Duration,
) (templateResolution, error) {
	if prof == nil {
		return templateResolution{Action: "none"}, nil
	}
	if log == nil {
		log = slog.Default()
	}
	if explicitID != "" {
		res := templateResolution{TemplateID: explicitID, Action: "explicit", Image: prof.Stack.Template.BaseImage}
		lc := newWorkerTemplateClient(sdkCfg)
		info, err := lc.GetTemplate(ctx, explicitID)
		switch {
		case err == nil:
			if info == nil {
				return res, fmt.Errorf("template %q: server returned an empty response", explicitID)
			}
			res.ManifestRef = info.Status.ManifestRef
			if info.Status.Phase != opensandbox.TemplatePhaseSucceeded {
				return res, fmt.Errorf("template %q is in phase %s, not Succeeded", explicitID, info.Status.Phase)
			}
		case isUnsupportedTemplateAPI(err):
			// 404/405/501 is ambiguous: the catalog API may be absent, or the ID may be unknown.
			// Only a server that answers ListTemplates can vouch that the catalog exists.
			_, listErr := lc.ListTemplates(ctx, opensandbox.ListTemplatesOptions{PageSize: 1})
			switch {
			case listErr == nil:
				return res, fmt.Errorf("template %q not found in the server catalog", explicitID)
			case isUnsupportedTemplateAPI(listErr):
				log.Warn("server does not expose /v1/templates; using --template-id without verification",
					"templateId", explicitID, "error", err)
			default:
				return res, fmt.Errorf("verify template %q: %w", explicitID, listErr)
			}
		default:
			return res, fmt.Errorf("get template %q: %w", explicitID, err)
		}
		return res, nil
	}
	return ensureWorkerTemplate(ctx, prof, sdkCfg, log, pollInterval)
}

func newWorkerTemplateClient(sdkCfg opensandbox.ConnectionConfig) *opensandbox.LifecycleClient {
	baseURL := sdkCfg.GetBaseURL() + "/" + opensandbox.APIVersion
	var opts []opensandbox.Option
	if sdkCfg.HTTPClient != nil {
		opts = append(opts, opensandbox.WithHTTPClient(sdkCfg.HTTPClient))
	}
	return opensandbox.NewLifecycleClient(baseURL, sdkCfg.GetAPIKey(), opts...)
}

func isUnsupportedTemplateAPI(err error) bool {
	var apiErr *opensandbox.APIError
	return errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusNotFound ||
		apiErr.StatusCode == http.StatusMethodNotAllowed ||
		apiErr.StatusCode == http.StatusNotImplemented)
}

// ensureWorkerTemplate resolves a Succeeded OverlayBD template from opensandbox-server's
// catalog (honoring prof.Extensions["templateId"] when already set). If the server is
// reachable and has no Succeeded template yet, it creates one via POST /v1/templates and
// polls until Succeeded so all suites launch fast-sandbox microVMs rather than falling back
// to BatchSandbox container pods.
func ensureWorkerTemplate(
	ctx context.Context,
	prof *profile.BenchmarkProfile,
	sdkCfg opensandbox.ConnectionConfig,
	log *slog.Logger,
	pollInterval time.Duration,
) (templateResolution, error) {
	if log == nil {
		log = slog.Default()
	}
	if pollInterval <= 0 {
		pollInterval = 2 * time.Second
	}
	res := templateResolution{Action: "none", Image: prof.Stack.Template.BaseImage}
	if prof.Extensions != nil {
		if existing, ok := prof.Extensions["templateId"].(string); ok && strings.TrimSpace(existing) != "" {
			res.TemplateID, res.Action = strings.TrimSpace(existing), "profile"
			return res, nil
		}
	}

	lc := newWorkerTemplateClient(sdkCfg)

	allTemplates, err := listAllServerTemplates(ctx, lc)
	if err != nil {
		if isUnsupportedTemplateAPI(err) {
			log.Info("server does not expose /v1/templates; skipping automatic template resolution")
			res.Action, res.Error = "unsupported", err.Error()
			return res, nil
		}
		// Every other failure (unreachable server, 5xx, RBAC) means the catalog could not be
		// consulted; continuing without a template would only move the failure into the suites.
		res.Action, res.Error = "unavailable", err.Error()
		return res, fmt.Errorf("list server templates: %w", err)
	}

	wantDiskGiB := prof.Stack.Template.DiskGiB
	if wantDiskGiB <= 0 {
		wantDiskGiB = prof.Stack.FastSandbox.Runtime.OverlayBD.PoolSizeGB
	}
	if id := pickSucceededTemplate(allTemplates, prof.Stack.Template.BaseImage, wantDiskGiB); id != "" {
		log.Info("reusing existing Succeeded template from server catalog",
			"templateId", id, "image", prof.Stack.Template.BaseImage, "diskGiB", wantDiskGiB)
		res.TemplateID, res.Action = id, "reused"
		return res, nil
	}

	if pendingID := suite.PickPendingOverlayBDTemplate(allTemplates, prof.Stack.Template.BaseImage, wantDiskGiB); pendingID != "" {
		log.Info("found in-progress OverlayBD template in server catalog; waiting for completion instead of creating duplicate",
			"templateId", pendingID, "image", prof.Stack.Template.BaseImage)
		if info, waitErr := waitForServerTemplate(ctx, lc, pendingID, pollInterval, log); waitErr == nil {
			res.TemplateID, res.Action, res.ManifestRef = info.TemplateID, "adopted_pending", info.Status.ManifestRef
			return res, nil
		} else {
			log.Warn("in-progress catalog template did not succeed; falling back to creating a fresh template",
				"templateId", pendingID, "error", waitErr)
		}
	}

	publish := strings.TrimSpace(prof.Stack.Template.Publish)
	if publish == "" {
		benchNS := prof.Environment.BenchNamespace
		if benchNS == "" {
			benchNS = "opensandbox-bench"
		}
		publish = fmt.Sprintf("oci://opensandbox-bench-registry.%s.svc:5000/opensandbox/templates", benchNS)
	}
	vcpus := prof.Stack.Template.VCPUs
	if vcpus <= 0 {
		vcpus = 1
	}
	memMiB := prof.Stack.Template.MemoryMiB
	if memMiB <= 0 {
		memMiB = 2048
	}
	diskGiB := prof.Stack.Template.DiskGiB
	if diskGiB <= 0 {
		diskGiB = prof.Stack.FastSandbox.Runtime.OverlayBD.PoolSizeGB
	}
	if diskGiB <= 0 {
		diskGiB = 2
	}

	req := opensandbox.CreateTemplateRequest{
		Image:   prof.Stack.Template.BaseImage,
		Publish: publish,
		Format:  opensandbox.TemplateFormatOverlayBD,
		ResourceLimits: opensandbox.ResourceLimits{
			"cpu":    strconv.Itoa(vcpus),
			"memory": fmt.Sprintf("%dMi", memMiB),
			"disk":   fmt.Sprintf("%dGi", diskGiB),
		},
		Metadata: map[string]string{
			suite.TemplateManagedByKey: suite.TemplateManagedByValue,
			suite.TemplateRoleKey:      suite.TemplateRoleGolden,
		},
	}

	log.Info("no Succeeded template in server catalog; creating OverlayBD template via /v1/templates",
		"image", req.Image, "publish", req.Publish)
	created, err := lc.CreateTemplate(ctx, req)
	if err != nil {
		if isUnsupportedTemplateAPI(err) {
			log.Info("server does not support POST /v1/templates; skipping")
			res.Action, res.Error = "unsupported", err.Error()
			return res, nil
		}
		return res, fmt.Errorf("create template: %w", err)
	}
	res.TemplateID, res.Action = created.TemplateID, "created"
	if created.Status.Phase == opensandbox.TemplatePhaseSucceeded {
		res.ManifestRef = created.Status.ManifestRef
		return res, nil
	}
	info, err := waitForServerTemplate(ctx, lc, created.TemplateID, pollInterval, log)
	if err != nil {
		res.Error = err.Error()
		return res, err
	}
	res.ManifestRef = info.Status.ManifestRef
	return res, nil
}

func listAllServerTemplates(ctx context.Context, lc *opensandbox.LifecycleClient) ([]opensandbox.TemplateInfo, error) {
	const (
		pageSize = 200
		maxPages = 10
	)
	var all []opensandbox.TemplateInfo
	for page := 1; page <= maxPages; page++ {
		resp, err := lc.ListTemplates(ctx, opensandbox.ListTemplatesOptions{
			Page:     page,
			PageSize: pageSize,
		})
		if err != nil {
			return nil, err
		}
		all = append(all, resp.Items...)
		if !resp.Pagination.HasNextPage || len(resp.Items) == 0 {
			break
		}
	}
	return all, nil
}

func waitForServerTemplate(ctx context.Context, lc *opensandbox.LifecycleClient, templateID string, pollInterval time.Duration, log *slog.Logger) (*opensandbox.TemplateInfo, error) {
	var ready *opensandbox.TemplateInfo
	err := wait.PollUntilContextTimeout(ctx, pollInterval, 10*time.Minute, false, func(ctx context.Context) (bool, error) {
		info, err := lc.GetTemplate(ctx, templateID)
		if err != nil {
			// Transient catalog errors keep polling until the deadline.
			return false, nil
		}
		switch info.Status.Phase {
		case opensandbox.TemplatePhaseSucceeded:
			log.Info("server catalog template build succeeded", "templateId", info.TemplateID, "manifestRef", info.Status.ManifestRef)
			ready = info
			return true, nil
		case opensandbox.TemplatePhaseFailed:
			return false, fmt.Errorf("template %q build failed: %s", info.TemplateID, info.Status.Message)
		}
		return false, nil
	})
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return nil, fmt.Errorf("timed out waiting for template %q to reach Succeeded: %w", templateID, err)
	}
	return ready, err
}

func pickSucceededTemplate(items []opensandbox.TemplateInfo, preferredImage string, wantDiskGiB int) string {
	return suite.PickBestSucceededTemplate(items, preferredImage, wantDiskGiB)
}

type collectorVolumeOps struct {
	ops *collector.VolumeOps
}

func (v *collectorVolumeOps) VolumeReadyNodes(ctx context.Context) ([]string, error) {
	return v.ops.VolumeReadyNodes(ctx)
}

func (v *collectorVolumeOps) SandboxUID(ctx context.Context, sandboxID string) (string, error) {
	return v.ops.SandboxUID(ctx, sandboxID)
}

func (v *collectorVolumeOps) SandboxFastletPod(ctx context.Context, sandboxID string) (string, error) {
	return v.ops.SandboxFastletPod(ctx, sandboxID)
}

func (v *collectorVolumeOps) RunE2fsck(ctx context.Context, storeRoot, claim string) (*suite.VolumeE2fsckResult, error) {
	res, err := v.ops.RunE2fsck(ctx, storeRoot, claim)
	if res == nil {
		return nil, err
	}
	return &suite.VolumeE2fsckResult{ExitCode: res.ExitCode, Output: res.Output}, err
}

func (v *collectorVolumeOps) ReadClaimMeta(ctx context.Context, storeRoot, claim string) (*suite.VolumeClaimMeta, error) {
	res, err := v.ops.ReadClaimMeta(ctx, storeRoot, claim)
	if res == nil {
		return nil, err
	}
	return &suite.VolumeClaimMeta{Missing: res.Missing, NeedsRecovery: res.NeedsRecovery, RawJSON: res.RawJSON}, err
}

func (v *collectorVolumeOps) ListClaimLeases(ctx context.Context, storeRoot, claim string) ([]string, error) {
	return v.ops.ListClaimLeases(ctx, storeRoot, claim)
}

func (v *collectorVolumeOps) ClaimExists(ctx context.Context, storeRoot, name string) (bool, error) {
	return v.ops.ClaimExists(ctx, storeRoot, name)
}

func (v *collectorVolumeOps) RemoveClaimDir(ctx context.Context, storeRoot, name string) error {
	return v.ops.RemoveClaimDir(ctx, storeRoot, name)
}

func (v *collectorVolumeOps) StoreHealth(ctx context.Context, storeRoot string) (*suite.VolumeStoreHealth, error) {
	h, err := v.ops.StoreHealth(ctx, storeRoot)
	if h == nil {
		return nil, err
	}
	return &suite.VolumeStoreHealth{ClaimCount: h.ClaimCount, DeletingDirCount: h.DeletingDirCount, Seeds: h.Seeds}, err
}

func (v *collectorVolumeOps) InjectOrphanArtifacts(ctx context.Context, storeRoot, staleClaim, freshClaim, staleDeleting, freshDeleting, fakeNode string, staleAge, freshAge time.Duration) error {
	return v.ops.InjectOrphanArtifacts(ctx, storeRoot, staleClaim, freshClaim, staleDeleting, freshDeleting, fakeNode, staleAge, freshAge)
}

func (v *collectorVolumeOps) ForceDeleteFastletPod(ctx context.Context, podName string) (*suite.DeletedFastletInfo, error) {
	info, err := v.ops.ForceDeleteFastletPod(ctx, podName)
	if info == nil {
		return nil, err
	}
	return &suite.DeletedFastletInfo{
		PodName:         info.PodName,
		PoolName:        info.PoolName,
		NodeName:        info.NodeName,
		UID:             info.UID,
		ExistingPodUIDs: info.ExistingPodUIDs,
	}, err
}

func (v *collectorVolumeOps) WaitFastletReplacementReady(ctx context.Context, killed *suite.DeletedFastletInfo, timeout time.Duration) error {
	var cKilled *collector.DeletedFastletInfo
	if killed != nil {
		cKilled = &collector.DeletedFastletInfo{
			PodName:         killed.PodName,
			PoolName:        killed.PoolName,
			NodeName:        killed.NodeName,
			UID:             killed.UID,
			ExistingPodUIDs: killed.ExistingPodUIDs,
		}
	}
	return v.ops.WaitFastletReplacementReady(ctx, cKilled, timeout)
}

func (v *collectorVolumeOps) RestartController(ctx context.Context, deploymentName string, timeout time.Duration) error {
	return v.ops.RestartController(ctx, deploymentName, timeout)
}

func (v *collectorVolumeOps) ScrapeNodeMetrics(ctx context.Context, port int) map[string]string {
	return v.ops.ScrapeNodeMetrics(ctx, port)
}
