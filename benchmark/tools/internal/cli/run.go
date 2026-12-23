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
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/collector"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/provisioner"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/report"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/runner"
)

// runEvent is one JSON Lines record emitted by `run --json`. The worker's own result
// summary is the last line.
type runEvent struct {
	Type string `json:"type"`
	// runner
	Namespace       string `json:"namespace,omitempty"`
	Pod             string `json:"pod,omitempty"`
	RemoteBundleDir string `json:"remote_bundle_dir,omitempty"`
	OutputDir       string `json:"output_dir,omitempty"`
	// preflight / env up / env down
	Passed    bool                     `json:"passed,omitempty"`
	Fatal     []string                 `json:"fatal,omitempty"`
	Steps     []provisioner.StepResult `json:"steps,omitempty"`
	LeakAudit *report.LeakAudit        `json:"leak_audit,omitempty"`
	Error     string                   `json:"error,omitempty"`
}

func (a *App) newRunCmd() *cobra.Command {
	var kubeconfig, kubeContext, profilePath, suitesFlag, outputDir string
	var workerBinary, moduleDir, serverDomain, apiKey, runID, runnerPod, templateID string
	var provision, teardown, keepRunner, allowDegradedTelemetry, noLeakAudit, asJSON bool
	var cycles, warmup int
	var leakAuditGrace, interSuiteCooldown time.Duration

	cmd := &cobra.Command{
		Use:   "run",
		Short: "Inject the static worker binary into an in-cluster Runner Pod and execute benchmark suites",
		Long: `Inject the static worker binary into an in-cluster Runner Pod and execute benchmark suites.

By default the worker resolves (and may create) the golden template and runs a post-run
leak audit. Pass --template-id to pin a template without touching the catalog and
--no-leak-audit to skip the audit (run ` + "`worker leak-audit`" + ` around several runs
instead). With --json, stdout carries one JSON object per line (runner, env up/down,
then the worker result); the worker's exit code is propagated (2 = suite or audit failure).`,
	}
	cmd.RunE = func(cmd *cobra.Command, _ []string) (retErr error) {
		ctx := cmd.Context()
		if cycles < 1 {
			return fmt.Errorf("--cycles must be >= 1, got %d", cycles)
		}
		if warmup < 0 {
			return fmt.Errorf("--warmup must be >= 0, got %d", warmup)
		}
		if leakAuditGrace < 0 {
			return fmt.Errorf("--leak-audit-grace must be >= 0, got %s", leakAuditGrace)
		}
		if interSuiteCooldown < 0 {
			return fmt.Errorf("--inter-suite-cooldown must be >= 0, got %s", interSuiteCooldown)
		}
		prof, profileBytes, err := loadProfileWithRaw(profilePath)
		if err != nil {
			return err
		}
		selected, err := a.Suites.Resolve(splitCSV(suitesFlag), prof.Runtime)
		if err != nil {
			return err
		}
		suiteNames := make([]string, 0, len(selected))
		for _, s := range selected {
			suiteNames = append(suiteNames, s.Name())
		}
		needAutoEcho, echoPort, err := resolveAutoEgressEchoPort(prof, suiteNames)
		if err != nil {
			return err
		}

		emit := func(event runEvent) {
			if asJSON {
				if err := writeJSONLine(cmd.OutOrStdout(), event); err != nil {
					a.Logger.Warn("failed to write JSON event", "error", err)
				}
			}
		}

		rem, kc, err := a.NewRemoteRunner(kubeconfig, kubeContext)
		if err != nil {
			return err
		}

		if provision || teardown {
			prov, err := a.Provisioners.Get(prof.Runtime)
			if err != nil {
				return err
			}
			provOpts := provisioner.Options{
				Kubeconfig:  kubeconfig,
				KubeContext: kubeContext,
				Logger:      a.Logger,
			}
			if kc != nil {
				provOpts.Client = kc.Clientset
				provOpts.RestConfig = kc.RestConfig
			}
			if teardown {
				defer func() {
					// Use an independent bounded context so cancellation/timeout still tears down the environment.
					downCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
					defer cancel()
					res, downErr := prov.Down(downCtx, prof, provOpts)
					if asJSON {
						event := runEvent{Type: "env_down", Steps: []provisioner.StepResult{}}
						if res != nil {
							event.Steps, event.LeakAudit = res.Steps, res.LeakAudit
						}
						if downErr != nil {
							event.Error = downErr.Error()
						}
						emit(event)
					} else if res != nil {
						renderLeakAuditSummary(cmd.OutOrStdout(), res.LeakAudit)
					}
					if downErr != nil {
						if retErr == nil {
							retErr = fmt.Errorf("env down: %w", downErr)
						} else {
							a.Logger.Warn("failed to tear down environment after run error", "error", downErr)
						}
						return
					}
					if res == nil || res.LeakAudit == nil {
						return
					}
					if !res.LeakAudit.Passed {
						auditErr := fmt.Errorf("post-teardown leak audit failed (%d failure(s))", len(res.LeakAudit.Failures))
						if retErr == nil {
							retErr = VerificationError(auditErr)
						} else {
							a.Logger.Warn("post-teardown leak audit failed after run error", "failures", len(res.LeakAudit.Failures))
						}
					}
				}()
			}
			if provision {
				pre, err := prov.Preflight(ctx, prof, provOpts)
				if pre != nil {
					emit(runEvent{Type: "preflight", Passed: pre.Passed, Fatal: pre.Fatal})
				}
				if err != nil {
					return fmt.Errorf("preflight: %w", err)
				}
				up, err := prov.Up(ctx, prof, provOpts)
				if up != nil {
					emit(runEvent{Type: "env_up", Passed: up.Passed, Steps: up.Steps})
				}
				if err != nil {
					return fmt.Errorf("env up: %w", err)
				}
			}
		}

		ns := prof.Environment.BenchNamespace
		if ns == "" {
			ns = "opensandbox-bench"
		}
		runnerPod = strings.TrimSpace(runnerPod)
		var podName string
		if runnerPod != "" {
			podName, err = rem.EnsureNamedRunnerPod(ctx, prof, runnerPod)
		} else {
			podName, err = rem.EnsureRunnerPod(ctx, prof)
		}
		if err != nil {
			return err
		}

		shouldDeleteRunner := !keepRunner
		if runnerPod != "" {
			// Preserve reused/named runner pods across suites unless the caller explicitly passed --keep-runner=false.
			if cmd.Flags().Changed("keep-runner") {
				shouldDeleteRunner = !keepRunner
			} else {
				shouldDeleteRunner = false
			}
		}
		if shouldDeleteRunner {
			defer func() {
				// Use an independent bounded context so Ctrl-C or worker timeout still cleans up the Runner Pod.
				delCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				if delErr := rem.DeleteRunnerPod(delCtx, ns, podName); delErr != nil {
					a.Logger.Warn("failed to delete runner pod", "namespace", ns, "pod", podName, "error", delErr)
				}
			}()
		} else {
			a.Logger.Info("preserving runner pod on exit for reuse", "namespace", ns, "pod", podName)
		}

		binPath := workerBinary
		if binPath == "" {
			arch, err := rem.DetectClusterArch(ctx, ns, podName)
			if err != nil {
				return err
			}
			resolvedDir, err := resolveToolsModuleDir(moduleDir)
			if err != nil {
				return err
			}
			tmpDir, err := os.MkdirTemp("", "opensandbox-bench-worker-*")
			if err != nil {
				return fmt.Errorf("create temp build dir: %w", err)
			}
			defer os.RemoveAll(tmpDir)
			binPath = filepath.Join(tmpDir, "opensandbox-bench-linux-"+arch)
			a.Logger.Info("cross-compiling static linux worker binary", "arch", arch, "moduleDir", resolvedDir)
			if err := runner.CrossCompileLinuxBinary(ctx, resolvedDir, arch, binPath); err != nil {
				return err
			}
		}

		if err := rem.InjectBinary(ctx, ns, podName, binPath, runner.DefaultRemoteBinaryPath); err != nil {
			return err
		}
		if err := rem.InjectBytes(ctx, ns, podName, profileBytes, runner.DefaultRemoteProfilePath, 0o644); err != nil {
			return err
		}

		remoteBundleDir := runner.DefaultRemoteBundleDir
		if runnerPod != "" {
			remoteBundleDir = uniqueRemoteBundleDir()
		}

		effectiveServer := serverDomain
		if effectiveServer == "" {
			effectiveServer = defaultServerDomain(prof)
		}
		var egressEchoHost string
		if needAutoEcho {
			if echoCreator, ok := rem.(interface {
				EnsureEgressEchoService(ctx context.Context, ns, podName string, targetPort int) (string, func(context.Context) error, error)
			}); ok {
				host, cleanupEcho, echoErr := echoCreator.EnsureEgressEchoService(ctx, ns, podName, echoPort)
				if echoErr != nil {
					a.Logger.Warn("failed to provision egress echo service; dataplane echo verification will be skipped", "error", echoErr)
				} else {
					egressEchoHost = host
					a.Logger.Info("provisioned egress echo service", "host", host, "targetPort", echoPort, "suites", strings.Join(suiteNames, ","))
					defer func() {
						delCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
						defer cancel()
						if delErr := cleanupEcho(delCtx); delErr != nil {
							a.Logger.Warn("failed to delete egress echo service", "host", host, "error", delErr)
						}
					}()
				}
			}
		}

		workerArgs := []string{
			"worker", "run",
			"--profile", runner.DefaultRemoteProfilePath,
			"--suite", strings.Join(suiteNames, ","),
			"--output", remoteBundleDir,
			"--server", effectiveServer,
		}
		if egressEchoHost != "" {
			workerArgs = append(workerArgs, "--egress-echo-host", egressEchoHost)
		}
		if apiKey != "" {
			if err := rem.InjectBytes(ctx, ns, podName, []byte(apiKey), runner.DefaultRemoteAPIKeyPath, 0o600); err != nil {
				return err
			}
			workerArgs = append(workerArgs, "--api-key-file", runner.DefaultRemoteAPIKeyPath)
		}
		if runID != "" {
			workerArgs = append(workerArgs, "--run-id", runID)
		}
		if cycles > 1 {
			workerArgs = append(workerArgs, "--cycles", strconv.Itoa(cycles))
		}
		if cmd.Flags().Changed("leak-audit-grace") {
			workerArgs = append(workerArgs, "--leak-audit-grace", leakAuditGrace.String())
		}
		if cmd.Flags().Changed("inter-suite-cooldown") {
			workerArgs = append(workerArgs, "--inter-suite-cooldown", interSuiteCooldown.String())
		}
		if cmd.Flags().Changed("warmup") {
			workerArgs = append(workerArgs, "--warmup", strconv.Itoa(warmup))
		}
		if templateID != "" {
			workerArgs = append(workerArgs, "--template-id", templateID)
		}
		if noLeakAudit {
			workerArgs = append(workerArgs, "--no-leak-audit")
		}
		if allowDegradedTelemetry {
			workerArgs = append(workerArgs, "--allow-degraded-telemetry")
		}
		if asJSON {
			workerArgs = append(workerArgs, "--json")
			emit(runEvent{Type: "runner", Namespace: ns, Pod: podName, RemoteBundleDir: remoteBundleDir, OutputDir: outputDir})
		}
		localProv := DetectLocalProvenance("")
		if localProv.OpenSandboxCommit != "" {
			workerArgs = append(workerArgs, "--opensandbox-commit", localProv.OpenSandboxCommit)
		}
		if localProv.OpenSandboxTag != "" {
			workerArgs = append(workerArgs, "--opensandbox-tag", localProv.OpenSandboxTag)
		}
		if localProv.FastSandboxCommit != "" {
			workerArgs = append(workerArgs, "--fast-sandbox-commit", localProv.FastSandboxCommit)
		}
		if localProv.FastSandboxTag != "" {
			workerArgs = append(workerArgs, "--fast-sandbox-tag", localProv.FastSandboxTag)
		}
		if localProv.BenchGitCommit != "" {
			workerArgs = append(workerArgs, "--bench-git-commit", localProv.BenchGitCommit)
		}

		execErr := rem.ExecWorker(ctx, ns, podName, runner.DefaultRemoteBinaryPath, workerArgs, cmd.OutOrStdout(), cmd.ErrOrStderr())

		if outputDir != "" {
			// Use an independent bounded context so partial bundles are still pulled on caller cancellation/timeout.
			pullCtx, pullCancel := context.WithTimeout(context.Background(), 2*time.Minute)
			pullErr := rem.PullBundle(pullCtx, ns, podName, remoteBundleDir, outputDir)
			pullCancel()
			if pullErr != nil {
				if execErr == nil {
					return pullErr
				}
				a.Logger.Warn("failed to pull partial bundle after worker error", "error", pullErr)
			}
		} else {
			a.Logger.Warn("no --output directory specified; run bundle inside runner pod will not be pulled locally", "remoteBundleDir", remoteBundleDir)
		}
		return propagateWorkerExit(execErr)
	}
	cmd.Flags().StringVar(&kubeconfig, "kubeconfig", "", "Path to kubeconfig file")
	cmd.Flags().StringVar(&kubeContext, "context", "", "Kubeconfig context to use (defaults to current-context)")
	cmd.Flags().StringVar(&profilePath, "profile", "", "Path to BenchmarkProfile YAML")
	cmd.Flags().StringVar(&suitesFlag, "suite", "all", "Comma-separated suite names or 'all'")
	cmd.Flags().StringVar(&outputDir, "output", "", "Output directory for run bundle (report.json, summary.md, traces/)")
	cmd.Flags().StringVar(&workerBinary, "worker-binary", "", "Optional pre-built static Linux opensandbox-bench binary (skips local cross-compilation)")
	cmd.Flags().StringVar(&moduleDir, "module-dir", "", "Path to benchmark/tools Go module when auto cross-compiling")
	cmd.Flags().StringVar(&serverDomain, "server", "", "Override in-cluster opensandbox-server host:port passed to worker")
	cmd.Flags().StringVar(&apiKey, "api-key", "", "OpenSandbox API key passed to worker")
	cmd.Flags().StringVar(&runID, "run-id", "", "Benchmark run identifier passed to worker")
	cmd.Flags().StringVar(&runnerPod, "runner-pod", "", "Reuse (or create) a named Runner Pod in benchNamespace across runs; skips worker upload when SHA-256 matches and preserves the pod on exit unless --keep-runner=false is explicitly passed")
	cmd.Flags().StringVar(&templateID, "template-id", "", "Use this server-catalog template ID as-is; the worker will not list or create templates")
	cmd.Flags().IntVar(&warmup, "warmup", 2, "Unmeasured warmup sandbox creations per suite (0 disables warmup)")
	cmd.Flags().BoolVar(&noLeakAudit, "no-leak-audit", false, "Skip the post-run leak audit inside the worker (combine with 'worker leak-audit' to audit several runs together)")
	cmd.Flags().BoolVar(&provision, "provision", false, "Run preflight + env up before executing suites")
	cmd.Flags().BoolVar(&teardown, "teardown", false, "Run env down after executing suites (preserving bundle on failure)")
	cmd.Flags().BoolVar(&keepRunner, "keep-runner", false, "Keep the in-cluster Runner Pod after execution for debugging (defaults to true when --runner-pod is set)")
	cmd.Flags().IntVar(&cycles, "cycles", 1, "Number of consecutive benchmark cycles to run and aggregate")
	cmd.Flags().DurationVar(&leakAuditGrace, "leak-audit-grace", collector.DefaultLeakAuditGracePeriod, "Grace period to wait for async CR finalizer cleanup during LeakAudit (e.g. 30s, 0s)")
	cmd.Flags().DurationVar(&interSuiteCooldown, "inter-suite-cooldown", defaultInterSuiteCooldown, "Cooldown duration after pool replenishment between consecutive suites (e.g. 15s, 0s)")
	cmd.Flags().BoolVar(&allowDegradedTelemetry, "allow-degraded-telemetry", false, "Allow benchmark execution when Telemetry Preflight detects missing RBAC or runtime pods (marks report telemetry_status=degraded)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print one JSON object per line on stdout (runner, env up/down, worker result)")
	return cmd
}

// propagateWorkerExit re-raises a failed worker process with its own exit code so `run`
// and the in-cluster `worker run` agree on what a failure means.
func propagateWorkerExit(execErr error) error {
	if code, ok := runner.RemoteExitCode(execErr); ok && code != ExitSuccess {
		return ExitWrap(code, execErr)
	}
	return execErr
}

func uniqueRemoteBundleDir() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err == nil {
		return fmt.Sprintf("%s-%s", runner.DefaultRemoteBundleDir, hex.EncodeToString(b[:]))
	}
	return fmt.Sprintf("%s-%d", runner.DefaultRemoteBundleDir, time.Now().UTC().UnixNano())
}

// resolveAutoEgressEchoPort checks every selected suite that relies on the auto-provisioned
// in-cluster Runner echo Service (i.e. its own echoServiceHost is empty) and fails fast when
// combined suites configure conflicting echoListenPort values.
func resolveAutoEgressEchoPort(prof *profile.BenchmarkProfile, suiteNames []string) (needAuto bool, port int, err error) {
	const defaultPort = 18088
	var (
		firstSuite string
		firstPort  int
	)
	for _, sn := range suiteNames {
		var (
			usesEcho   bool
			configured string
			listenPort int
		)
		switch sn {
		case "egress-scale":
			usesEcho = true
			if prof != nil && prof.Suites.EgressScale != nil {
				configured = strings.TrimSpace(prof.Suites.EgressScale.EchoServiceHost)
				listenPort = prof.Suites.EgressScale.EchoListenPort
			}
		case "mixed-workload":
			usesEcho = true
			if prof != nil && prof.Suites.MixedWorkload != nil {
				configured = strings.TrimSpace(prof.Suites.MixedWorkload.EchoServiceHost)
				listenPort = prof.Suites.MixedWorkload.EchoListenPort
			}
		case "mixed-oom-isolation":
			usesEcho = true
			if prof != nil && prof.Suites.MixedOOMIsolation != nil {
				configured = strings.TrimSpace(prof.Suites.MixedOOMIsolation.EchoServiceHost)
				listenPort = prof.Suites.MixedOOMIsolation.EchoListenPort
			}
		case "rollout-disruption":
			if prof == nil || prof.Suites.RolloutDisruption == nil || prof.Suites.RolloutDisruption.EgressVerify == nil || *prof.Suites.RolloutDisruption.EgressVerify {
				usesEcho = true
				if prof != nil && prof.Suites.RolloutDisruption != nil {
					configured = strings.TrimSpace(prof.Suites.RolloutDisruption.EchoServiceHost)
					listenPort = prof.Suites.RolloutDisruption.EchoListenPort
				}
			}
		}
		if !usesEcho || configured != "" {
			continue
		}
		if listenPort <= 0 {
			listenPort = defaultPort
		}
		if !needAuto {
			needAuto = true
			firstSuite = sn
			firstPort = listenPort
			continue
		}
		if listenPort != firstPort {
			return false, 0, fmt.Errorf(
				"selected suites %q (echoListenPort=%d) and %q (echoListenPort=%d) share the auto-provisioned egress echo Service with mismatched listen ports; align echoListenPort or configure explicit echoServiceHost per suite",
				firstSuite, firstPort, sn, listenPort,
			)
		}
	}
	return needAuto, firstPort, nil
}
