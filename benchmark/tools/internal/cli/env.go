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
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/collector"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/provisioner"
)

const defaultStatusTimeout = 10 * time.Minute

func (a *App) newPreflightCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "preflight",
		Short: "Check cluster and node readiness (KVM, ublk_drv, XFS reflink, spill dir, Pod pids.max, CPU homogeneity)",
		Long: `Check cluster and node readiness (KVM, ublk_drv, XFS reflink, spill dir, Pod pids.max, CPU homogeneity).

Launches a short-lived privileged probe Pod on every candidate node. Exits 2 when any
node fails a required check; --json still prints the per-node fingerprint in that case.`,
	}
	cf := addClusterFlags(cmd, defaultProfileUsage)
	asJSON := addJSONFlag(cmd)
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		prov, prof, err := a.provisioner(cf.Profile)
		if err != nil {
			return err
		}
		kc, err := a.NewKubeClients(cf.Kubeconfig, cf.KubeContext)
		if err != nil {
			return err
		}
		res, err := prov.Preflight(cmd.Context(), prof, a.provisionerOptions(cf, kc))
		if res != nil {
			if *asJSON {
				if writeErr := writeJSON(cmd.OutOrStdout(), res); writeErr != nil {
					return writeErr
				}
			} else {
				renderPreflightSummary(cmd.OutOrStdout(), res)
			}
		}
		if err != nil && res != nil && !res.Passed {
			return VerificationError(err)
		}
		return err
	}
	return cmd
}

func (a *App) newEnvCmd() *cobra.Command {
	envCmd := &cobra.Command{
		Use:   "env",
		Short: "Plan, provision, inspect, audit, or tear down the benchmark stack",
		Long: `Plan, provision, inspect, audit, or tear down the benchmark stack.

` + "`env up`" + ` runs a fixed pipeline of idempotent steps in this order:
namespaces, runner-rbac, logging-config, secure-access-secret, prepare-nodes,
registry, registry-config, redis, otel, kernel, helm, controller-cidr, otel-wiring,
wait-ready, pull-secrets, overlaybd-creds, template, pool. Use --only/--skip to run or skip
individual steps; ` + "`env plan`" + ` shows which steps apply to a profile.`,
	}
	envCmd.AddCommand(
		a.newEnvPlanCmd(),
		a.newEnvStatusCmd(),
		a.newEnvUpCmd(),
		a.newEnvAuditCmd(),
		a.newEnvDownCmd(),
	)
	return envCmd
}

// addJSONOnlyFlag registers --json for a command whose only output format is JSON, so
// every command accepts the same flag. Passing --json=false explicitly is an error rather
// than a silently ignored request.
func addJSONOnlyFlag(cmd *cobra.Command) {
	cmd.Flags().Bool("json", true, "Print the result as JSON on stdout (this command only produces JSON)")
	prev := cmd.PreRunE
	cmd.PreRunE = func(cmd *cobra.Command, args []string) error {
		if cmd.Flags().Changed("json") && cmd.Flags().Lookup("json").Value.String() != "true" {
			return fmt.Errorf("--json=false is not supported: %s only produces JSON", cmd.CommandPath())
		}
		if prev != nil {
			return prev(cmd, args)
		}
		return nil
	}
}

func addStepSelectionFlags(cmd *cobra.Command, opts *provisioner.Options) {
	cmd.Flags().StringArrayVar(&opts.Only, "only", nil, "Run only these env up steps (comma-separated or repeated; pipeline order applies); mutually exclusive with --skip")
	cmd.Flags().StringArrayVar(&opts.Skip, "skip", nil, "Skip these env up steps (comma-separated or repeated)")
	cmd.Flags().StringArrayVar(&opts.ValuesFiles, "values", nil, "Extra Helm values YAML file(s) merged on top of stack.helmValues; later files win")
	cmd.Flags().BoolVar(&opts.ShowSecrets, "show-secrets", false, "Print credential-like Helm values (passwords, tokens, API keys) unredacted in the plan")
}

// mergeCSVFlags folds repeated and comma-separated flag values into one flat list.
func mergeCSVFlags(values []string) []string {
	var out []string
	for _, v := range values {
		out = append(out, splitCSV(v)...)
	}
	return out
}

func (a *App) newEnvPlanCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "plan",
		Short: "Show which env up steps would run and the resolved Helm values, without touching the cluster (JSON)",
		Long: `Show which env up steps would run and the resolved Helm values, without touching the cluster (JSON).

helm_values is printed with credential-like keys redacted (see --show-secrets). Redaction is
by key name only, so free-form strings such as configToml appear verbatim.`,
	}
	cf := addClusterFlags(cmd, defaultProfileUsage)
	var opts provisioner.Options
	addStepSelectionFlags(cmd, &opts)
	cmd.Flags().BoolVar(&opts.PrepareNodes, "prepare-nodes", false, "Treat host node preparation as enabled when planning")
	addJSONOnlyFlag(cmd)
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		prov, prof, err := a.provisioner(cf.Profile)
		if err != nil {
			return err
		}
		plan, err := prov.Plan(prof, normalizeStepOptions(opts))
		if err != nil {
			return err
		}
		return writeJSON(cmd.OutOrStdout(), plan)
	}
	return cmd
}

func normalizeStepOptions(opts provisioner.Options) provisioner.Options {
	opts.Only = mergeCSVFlags(opts.Only)
	opts.Skip = mergeCSVFlags(opts.Skip)
	return opts
}

func (a *App) newEnvStatusCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Inspect the deployed benchmark stack without changing it (JSON); exits 2 when it is not ready",
		Long: `Inspect the deployed benchmark stack without changing it (JSON); exits 2 when it is not ready.

Reports namespaces, the Helm release, every Deployment/DaemonSet with ready counts and
the image digests actually running, the golden template, the SandboxPool, runner RBAC,
residual Sandbox CRs, and any node still carrying the bench isolation taint.
--wait polls until the stack is ready or --timeout elapses.`,
	}
	cf := addClusterFlags(cmd, defaultProfileUsage)
	var waitReady bool
	var timeout time.Duration
	cmd.Flags().BoolVar(&waitReady, "wait", false, "Poll until the stack is ready or --timeout elapses")
	cmd.Flags().DurationVar(&timeout, "timeout", defaultStatusTimeout, "Give up waiting after this duration (with --wait)")
	addJSONOnlyFlag(cmd)
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		prov, prof, err := a.provisioner(cf.Profile)
		if err != nil {
			return err
		}
		kc, err := a.NewKubeClients(cf.Kubeconfig, cf.KubeContext)
		if err != nil {
			return err
		}
		opts := a.provisionerOptions(cf, kc)
		if !waitReady {
			status, err := prov.Status(cmd.Context(), prof, opts)
			if err != nil {
				return err
			}
			if err := writeJSON(cmd.OutOrStdout(), status); err != nil {
				return err
			}
			return readyError(status, "")
		}
		status, waitErr := prov.WaitReady(cmd.Context(), prof, opts, timeout)
		if status == nil {
			if waitErr != nil && errors.Is(waitErr, context.DeadlineExceeded) {
				return VerificationError(fmt.Errorf("stack not ready after %s: no status could be obtained (%w)", timeout, waitErr))
			}
			return waitErr
		}
		if err := writeJSON(cmd.OutOrStdout(), status); err != nil {
			return err
		}
		if waitErr != nil && !errors.Is(waitErr, context.DeadlineExceeded) {
			return waitErr
		}
		return readyError(status, fmt.Sprintf(" after %s", timeout))
	}
	return cmd
}

// readyError turns a "not ready" status into exit code 2; after describes a --wait timeout.
func readyError(status *provisioner.StackStatus, after string) error {
	if status.Ready {
		return nil
	}
	return VerificationError(fmt.Errorf("stack not ready%s (failed checks: %s)", after, strings.Join(status.FailedChecks, ", ")))
}

func (a *App) newEnvUpCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "up",
		Short: "Provision the OverlayBD benchmark stack (registry, Redis, Helm charts, template, pool) step by step",
	}
	cf := addClusterFlags(cmd, defaultProfileUsage)
	var selection provisioner.Options
	var dryRun bool
	cmd.Flags().BoolVar(&selection.PrepareNodes, "prepare-nodes", false, "Opt-in host node preparation (XFS reflink StateRoot / modprobe ublk_drv)")
	addStepSelectionFlags(cmd, &selection)
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print the plan (same as 'opensandbox-bench env plan') without touching the cluster")
	asJSON := addJSONFlag(cmd)
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		prov, prof, err := a.provisioner(cf.Profile)
		if err != nil {
			return err
		}
		selection = normalizeStepOptions(selection)
		if dryRun {
			selection.Kubeconfig, selection.KubeContext = cf.Kubeconfig, cf.KubeContext
			plan, err := prov.Plan(prof, selection)
			if err != nil {
				return err
			}
			if *asJSON {
				return writeJSON(cmd.OutOrStdout(), plan)
			}
			renderPlan(cmd.OutOrStdout(), plan)
			return nil
		}
		kc, err := a.NewKubeClients(cf.Kubeconfig, cf.KubeContext)
		if err != nil {
			return err
		}
		opts := a.provisionerOptions(cf, kc)
		opts.Only, opts.Skip, opts.ValuesFiles, opts.PrepareNodes = selection.Only, selection.Skip, selection.ValuesFiles, selection.PrepareNodes
		res, err := prov.Up(cmd.Context(), prof, opts)
		if res != nil {
			if *asJSON {
				if writeErr := writeJSON(cmd.OutOrStdout(), res); writeErr != nil {
					return writeErr
				}
			} else {
				renderStepResults(cmd.OutOrStdout(), res.Steps)
			}
		}
		return err
	}
	return cmd
}

// renderStepResults prints one line per step for humans; JSON consumers get the same data
// from the --json document.
func renderStepResults(w io.Writer, steps []provisioner.StepResult) {
	for _, step := range steps {
		mark := "✓"
		if step.Status == "failed" {
			mark = "✗"
		} else if step.Status == "skipped" {
			mark = "-"
		}
		_, _ = fmt.Fprintf(w, "%s %s (%dms)\n", mark, step.Name, step.DurationMS)
		for _, warning := range step.Warnings {
			_, _ = fmt.Fprintf(w, "  ! %s\n", warning)
		}
		if step.Error != "" {
			_, _ = fmt.Fprintf(w, "  %s\n", step.Error)
		}
	}
}

func renderPlan(w io.Writer, plan *provisioner.UpPlan) {
	_, _ = fmt.Fprintf(w, "Profile %q (runtime=%s)\n", plan.Profile, plan.Runtime)
	if plan.ChartExists {
		_, _ = fmt.Fprintf(w, "Helm chart: %s\n", plan.ChartPath)
	} else {
		_, _ = fmt.Fprintf(w, "Helm chart: %s (NOT FOUND: stack.chartPath is resolved relative to the working directory)\n", plan.ChartPath)
	}
	for _, step := range plan.Steps {
		marker := "-" // enabled but deselected by --only/--skip
		switch {
		case step.Selected:
			marker = "+"
		case !step.Enabled:
			marker = "~" // disabled by profile or flags
		}
		_, _ = fmt.Fprintf(w, "%s %s\n", marker, step.Name)
	}
}

func (a *App) newEnvAuditCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "audit",
		Short: "Check the cluster for leaks (JSON); exits 2 when any leak gate fails",
		Long: `Check the cluster for leaks (JSON); exits 2 when any leak gate fails.

While the benchmark stack is running this is the same audit as ` + "`worker leak-audit check`" + `:
it subtracts the warm ublk pool and the pre-run counters recorded in --baseline. Without
--baseline the counters are captured immediately before the audit, so the OOM-kill,
ublk-device, and clean-slot gates compare the cluster with itself and are reported as
not_evaluated (incomplete=true) with a warning. Once the stack is torn down it runs the
post-teardown audit instead, where any ublk device or Firecracker PID is a leak.`,
	}
	cf := addClusterFlags(cmd, defaultProfileUsage)
	var opts provisioner.Options
	var auditBaselinePath string
	cmd.Flags().StringVar(&auditBaselinePath, "baseline", "", "Leak-audit baseline JSON written by 'worker leak-audit baseline'; without it the delta-based gates are reported as not_evaluated while the stack is running")
	cmd.Flags().DurationVar(&opts.LeakAuditGrace, "grace", collector.DefaultLeakAuditGracePeriod, "How long to wait for async CR finalizer cleanup before judging residual CRs")
	addJSONOnlyFlag(cmd)
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		prov, prof, err := a.provisioner(cf.Profile)
		if err != nil {
			return err
		}
		if auditBaselinePath != "" {
			baseline, err := loadLeakAuditBaseline(auditBaselinePath)
			if err != nil {
				return err
			}
			opts.LeakAuditBaseline = &baseline
		}
		kc, err := a.NewKubeClients(cf.Kubeconfig, cf.KubeContext)
		if err != nil {
			return err
		}
		auditOpts := a.provisionerOptions(cf, kc)
		auditOpts.LeakAuditBaseline, auditOpts.LeakAuditGrace = opts.LeakAuditBaseline, opts.LeakAuditGrace
		audit, err := prov.Audit(cmd.Context(), prof, auditOpts)
		if audit != nil {
			if writeErr := writeJSON(cmd.OutOrStdout(), audit); writeErr != nil {
				return writeErr
			}
		}
		if err != nil {
			return err
		}
		if !audit.Passed {
			return VerificationError(fmt.Errorf("leak audit failed (%d failure(s))", len(audit.Failures)))
		}
		return nil
	}
	return cmd
}

func (a *App) newEnvDownCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "down",
		Short: "Tear down benchmark-provisioned resources and run the post-teardown leak check",
	}
	cf := addClusterFlags(cmd, defaultProfileUsage)
	var skipAudit bool
	cmd.Flags().BoolVar(&skipAudit, "skip-audit", false, "Skip the post-teardown leak audit (run 'opensandbox-bench env audit' separately instead)")
	asJSON := addJSONFlag(cmd)
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		prov, prof, err := a.provisioner(cf.Profile)
		if err != nil {
			return err
		}
		kc, err := a.NewKubeClients(cf.Kubeconfig, cf.KubeContext)
		if err != nil {
			return err
		}
		downOpts := a.provisionerOptions(cf, kc)
		downOpts.SkipAudit = skipAudit
		res, err := prov.Down(cmd.Context(), prof, downOpts)
		if res != nil {
			if *asJSON {
				if writeErr := writeJSON(cmd.OutOrStdout(), res); writeErr != nil {
					return writeErr
				}
			} else {
				renderStepResults(cmd.OutOrStdout(), res.Steps)
				if res.LeakAudit != nil {
					renderLeakAuditSummary(cmd.OutOrStdout(), res.LeakAudit)
				}
			}
		}
		if err != nil {
			return err
		}
		if res.LeakAudit != nil && !res.LeakAudit.Passed {
			return VerificationError(fmt.Errorf("post-teardown leak audit failed (%d failure(s))", len(res.LeakAudit.Failures)))
		}
		return nil
	}
	return cmd
}
