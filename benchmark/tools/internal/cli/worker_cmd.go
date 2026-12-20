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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"
	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/collector"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/runner"
)

// workerTarget holds the flags that point a worker command at the in-cluster server.
type workerTarget struct {
	ProfilePath string
	Server      string
	APIKey      string
	APIKeyFile  string
}

func addWorkerTargetFlags(cmd *cobra.Command) *workerTarget {
	var t workerTarget
	cmd.Flags().StringVar(&t.ProfilePath, "profile", "", defaultProfileUsage)
	cmd.Flags().StringVar(&t.Server, "server", "", "In-cluster opensandbox-server host:port (defaults to opensandbox-server.<systemNamespace>.svc.cluster.local:80)")
	cmd.Flags().StringVar(&t.APIKey, "api-key", "", "OpenSandbox API key")
	cmd.Flags().StringVar(&t.APIKeyFile, "api-key-file", "", "Path to file containing OpenSandbox API key (preferred over --api-key)")
	return &t
}

// sdkConfig loads the profile and builds the SDK connection config the target describes.
func (t *workerTarget) sdkConfig() (*profile.BenchmarkProfile, opensandbox.ConnectionConfig, error) {
	prof, err := profile.Load(t.ProfilePath)
	if err != nil {
		return nil, opensandbox.ConnectionConfig{}, err
	}
	apiKey, err := resolveAPIKey(t.APIKey, t.APIKeyFile)
	if err != nil {
		return nil, opensandbox.ConnectionConfig{}, err
	}
	server := t.Server
	if server == "" {
		server = defaultServerDomain(prof)
	}
	return prof, opensandbox.ConnectionConfig{Domain: server, Protocol: "http", APIKey: apiKey}, nil
}

func resolveAPIKey(apiKey, apiKeyFile string) (string, error) {
	if apiKeyFile == "" {
		return apiKey, nil
	}
	rawKey, err := os.ReadFile(apiKeyFile)
	if err != nil {
		return "", fmt.Errorf("read api-key-file %q: %w", apiKeyFile, err)
	}
	return strings.TrimSpace(string(rawKey)), nil
}

// workerClients builds the in-cluster telemetry clients and collector config for a profile.
func (a *App) workerClients(prof *profile.BenchmarkProfile) (*collector.Clients, collector.Config, error) {
	if a.NewCollectorClients == nil {
		return nil, collector.Config{}, fmt.Errorf("worker commands require in-cluster telemetry clients")
	}
	clients, err := a.NewCollectorClients()
	if err != nil {
		return nil, collector.Config{}, fmt.Errorf("in-cluster Kubernetes client unavailable (worker commands run inside the Runner Pod): %w", err)
	}
	return clients, collector.ConfigFromProfile(prof), nil
}

func (a *App) newWorkerCmd() *cobra.Command {
	workerCmd := &cobra.Command{
		Use:   "worker",
		Short: "In-cluster worker subcommands executed inside the Bench Runner Pod",
		Long: `In-cluster worker subcommands executed inside the Bench Runner Pod.

` + "`worker run`" + ` composes telemetry preflight, template resolution, the suites, and a
post-run leak audit. The other subcommands expose each of those steps on its own (all
JSON on stdout) so callers can sequence them explicitly.`,
	}
	workerCmd.AddCommand(
		a.newWorkerRunCmd(),
		a.newWorkerPreflightCmd(),
		a.newWorkerTemplateCmd(),
		a.newWorkerCacheCmd(),
		a.newWorkerNodeCmd(),
		a.newWorkerEgressEchoCmd(),
		a.newWorkerRolloutCmd(),
		a.newWorkerRegistryGCCmd(),
		a.newWorkerLeakAuditCmd(),
	)
	return workerCmd
}

func (a *App) newWorkerRunCmd() *cobra.Command {
	var opts workerRunOptions
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Execute benchmark suites directly inside the cluster network",
	}
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		opts.LeakAuditGraceSet = cmd.Flags().Changed("leak-audit-grace")
		opts.InterSuiteCooldownSet = cmd.Flags().Changed("inter-suite-cooldown")
		summary, err := a.runWorker(cmd.Context(), opts)
		if summary != nil && err != nil {
			summary.Status = "failed"
			summary.Error = err.Error()
		}
		if opts.AsJSON && summary != nil {
			if writeErr := writeJSONLine(cmd.OutOrStdout(), summary); writeErr != nil {
				return writeErr
			}
		}
		return err
	}
	cmd.Flags().StringVar(&opts.ProfilePath, "profile", "", defaultProfileUsage)
	cmd.Flags().StringVar(&opts.SuitesFlag, "suite", "all", "Comma-separated suite names or 'all'")
	cmd.Flags().StringVar(&opts.OutputDir, "output", "/tmp/run-bundle", "Output directory inside Runner Pod")
	cmd.Flags().StringVar(&opts.ServerDomain, "server", "", "In-cluster opensandbox-server host:port (defaults to opensandbox-server.<systemNamespace>.svc.cluster.local:80)")
	cmd.Flags().StringVar(&opts.APIKey, "api-key", "", "OpenSandbox API key")
	cmd.Flags().StringVar(&opts.APIKeyFile, "api-key-file", "", "Path to file containing OpenSandbox API key (preferred over --api-key)")
	cmd.Flags().StringVar(&opts.RunID, "run-id", "", "Benchmark run identifier")
	cmd.Flags().IntVar(&opts.Cycles, "cycles", 1, "Number of consecutive benchmark cycles to execute")
	cmd.Flags().IntVar(&opts.Warmup, "warmup", 2, "Unmeasured warmup sandbox creations per suite (0 disables warmup)")
	cmd.Flags().StringVar(&opts.TemplateID, "template-id", "", "Use this server-catalog template ID as-is; the worker will not create templates")
	cmd.Flags().StringVar(&opts.EgressEchoHost, "egress-echo-host", "", "In-cluster Service DNS host (port 80) for egress-scale dataplane verification")
	cmd.Flags().BoolVar(&opts.NoLeakAudit, "no-leak-audit", false, "Skip the post-run leak audit (run 'worker leak-audit' around several runs instead)")
	cmd.Flags().DurationVar(&opts.LeakAuditGrace, "leak-audit-grace", collector.DefaultLeakAuditGracePeriod, "Grace period to wait for async CR finalizer cleanup during LeakAudit")
	cmd.Flags().DurationVar(&opts.InterSuiteCooldown, "inter-suite-cooldown", defaultInterSuiteCooldown, "Cooldown duration after pool replenishment between consecutive suites (0 disables cooldown)")
	cmd.Flags().BoolVar(&opts.AllowDegradedTelemetry, "allow-degraded-telemetry", false, "Allow degraded telemetry when RBAC or runtime pod probes are unavailable")
	cmd.Flags().StringVar(&opts.OpenSandboxCommit, "opensandbox-commit", "", "OpenSandbox git commit SHA stamped into report provenance")
	cmd.Flags().StringVar(&opts.OpenSandboxTag, "opensandbox-tag", "", "OpenSandbox git tag stamped into report provenance")
	cmd.Flags().StringVar(&opts.FastSandboxCommit, "fast-sandbox-commit", "", "fast-sandbox git commit SHA stamped into report provenance")
	cmd.Flags().StringVar(&opts.FastSandboxTag, "fast-sandbox-tag", "", "fast-sandbox git tag stamped into report provenance")
	cmd.Flags().StringVar(&opts.BenchGitCommit, "bench-git-commit", "", "Benchmark harness git commit SHA stamped into report provenance")
	cmd.Flags().BoolVar(&opts.AsJSON, "json", false, "Print the run summary as one JSON line on stdout")
	return cmd
}

func (a *App) newWorkerPreflightCmd() *cobra.Command {
	target := &workerTarget{}
	cmd := &cobra.Command{
		Use:   "preflight",
		Short: "Verify the worker's RBAC, CRD, and firecracker-runtime exec access (JSON); exits 2 when degraded",
	}
	var timeout time.Duration
	cmd.Flags().StringVar(&target.ProfilePath, "profile", "", defaultProfileUsage)
	cmd.Flags().DurationVar(&timeout, "timeout", 20*time.Second, "Give up probing after this duration")
	addJSONOnlyFlag(cmd)
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		prof, err := profile.Load(target.ProfilePath)
		if err != nil {
			return err
		}
		clients, cfg, err := a.workerClients(prof)
		if err != nil {
			return err
		}
		probeCtx, cancel := context.WithTimeout(cmd.Context(), timeout)
		defer cancel()
		res := collector.RunTelemetryPreflight(probeCtx, cfg, clients)
		if err := writeJSON(cmd.OutOrStdout(), res); err != nil {
			return err
		}
		if !res.OK() {
			return VerificationError(fmt.Errorf("telemetry preflight failed (%s)", strings.Join(res.Missing, "; ")))
		}
		return nil
	}
	return cmd
}

type templateInfo struct {
	ID          string            `json:"id"`
	Phase       string            `json:"phase"`
	Format      string            `json:"format,omitempty"`
	Image       string            `json:"image,omitempty"`
	ManifestRef string            `json:"manifest_ref,omitempty"`
	Message     string            `json:"message,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

func (a *App) newWorkerTemplateCmd() *cobra.Command {
	templateCmd := &cobra.Command{
		Use:   "template",
		Short: "Inspect or resolve the golden OverlayBD template in the opensandbox-server catalog (JSON)",
	}

	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List every template in the server catalog",
	}
	listTarget := addWorkerTargetFlags(listCmd)
	addJSONOnlyFlag(listCmd)
	listCmd.RunE = func(cmd *cobra.Command, _ []string) error {
		_, sdkCfg, err := listTarget.sdkConfig()
		if err != nil {
			return err
		}
		all, err := listAllServerTemplates(cmd.Context(), newWorkerTemplateClient(sdkCfg))
		if err != nil {
			return err
		}
		infos := make([]templateInfo, 0, len(all))
		for _, tpl := range all {
			infos = append(infos, templateInfo{
				ID:          tpl.TemplateID,
				Phase:       string(tpl.Status.Phase),
				Format:      string(tpl.Format),
				Image:       tpl.Image,
				ManifestRef: tpl.Status.ManifestRef,
				Message:     tpl.Status.Message,
				Metadata:    tpl.Metadata,
			})
		}
		return writeJSON(cmd.OutOrStdout(), infos)
	}

	ensureCmd := &cobra.Command{
		Use:   "ensure",
		Short: "Resolve (creating or adopting when needed) the golden OverlayBD template; prints the template ID and how it was obtained",
	}
	ensureTarget := addWorkerTargetFlags(ensureCmd)
	var templateID string
	var pollInterval time.Duration
	ensureCmd.Flags().StringVar(&templateID, "template-id", "", "Return this template ID as-is after checking it is Succeeded; nothing is listed or created")
	ensureCmd.Flags().DurationVar(&pollInterval, "poll-interval", 2*time.Second, "Poll interval while waiting for a template build")
	addJSONOnlyFlag(ensureCmd)
	ensureCmd.RunE = func(cmd *cobra.Command, _ []string) error {
		prof, sdkCfg, err := ensureTarget.sdkConfig()
		if err != nil {
			return err
		}
		res, err := resolveWorkerTemplate(cmd.Context(), prof, sdkCfg, templateID, a.Logger, pollInterval)
		if err != nil {
			res.Error = err.Error()
		}
		if res.Action != "none" {
			if writeErr := writeJSON(cmd.OutOrStdout(), res); writeErr != nil {
				return writeErr
			}
		}
		return err
	}

	templateCmd.AddCommand(listCmd, ensureCmd)
	return templateCmd
}

func (a *App) newWorkerCacheCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cache",
		Short: "Manipulate node-side OverlayBD caches",
	}
	evictCmd := &cobra.Command{
		Use:   "evict",
		Short: "Wipe OverlayBD blob/manifest/block caches on --node (or every runtime node) and wait for the ublk pool to re-warm (JSON)",
		Long: `Wipe OverlayBD blob/manifest/block caches on --node (or every runtime node) and wait for the ublk pool to re-warm (JSON).

Evicting restarts the firecracker-runtime DaemonSet pods on the target nodes so
overlaybd-ublkd drops its in-memory cache index. The pause-resume and
rootfs-only-restore suites do this themselves for their cache-evicted modes.`,
	}
	var profilePath, node string
	var poolLow int
	var noRewarm bool
	var rewarmTimeout, pollInterval time.Duration
	evictCmd.Flags().StringVar(&profilePath, "profile", "", defaultProfileUsage)
	evictCmd.Flags().StringVar(&node, "node", "", "Restrict eviction to this Kubernetes node (defaults to every runtime node)")
	evictCmd.Flags().IntVar(&poolLow, "pool-low", 0, "Minimum idle /v1/pool devices to wait for per node (defaults to stack.fastSandbox.runtime.overlaybd.poolLow)")
	evictCmd.Flags().BoolVar(&noRewarm, "no-rewarm", false, "Return right after eviction instead of waiting for the ublk pool to re-warm")
	evictCmd.Flags().DurationVar(&rewarmTimeout, "rewarm-timeout", 2*time.Minute, "How long to wait for restarted runtime pods and the ublk pool to re-warm")
	evictCmd.Flags().DurationVar(&pollInterval, "poll-interval", time.Second, "Poll cadence while waiting for restarted runtime pods and the ublk pool")
	addJSONOnlyFlag(evictCmd)
	evictCmd.RunE = func(cmd *cobra.Command, _ []string) error {
		prof, err := profile.Load(profilePath)
		if err != nil {
			return err
		}
		clients, cfg, err := a.workerClients(prof)
		if err != nil {
			return err
		}
		effectivePoolLow := poolLow
		if effectivePoolLow <= 0 {
			effectivePoolLow = cfg.PoolLow
		}
		ops := collector.NewClusterOps(cfg, clients)
		err = ops.EvictOverlayBDCaches(cmd.Context(), collector.EvictCacheOptions{
			NodeName:      node,
			PoolLow:       poolLow,
			RewarmTimeout: rewarmTimeout,
			PollInterval:  pollInterval,
			SkipRewarm:    noRewarm,
		})
		if err != nil {
			return err
		}
		target := node
		if target == "" {
			target = "*"
		}
		return writeJSON(cmd.OutOrStdout(), struct {
			Node    string `json:"node"`
			Rewarm  bool   `json:"rewarm"`
			PoolLow int    `json:"pool_low"`
		}{Node: target, Rewarm: !noRewarm, PoolLow: effectivePoolLow})
	}

	cmd.AddCommand(evictCmd)
	return cmd
}

func (a *App) newWorkerNodeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "node",
		Short: "Toggle the bench isolation taint that keeps fastlets off a source node for cross-node suites",
	}

	isolateCmd := &cobra.Command{
		Use:   "isolate",
		Short: "Add the bench NoSchedule taint to --node and delete its fastlet pods so restores land on another node (JSON)",
	}
	var profilePath, node string
	isolateCmd.Flags().StringVar(&profilePath, "profile", "", defaultProfileUsage)
	isolateCmd.Flags().StringVar(&node, "node", "", "Node to isolate (required)")
	_ = isolateCmd.MarkFlagRequired("node")
	addJSONOnlyFlag(isolateCmd)
	isolateCmd.RunE = func(cmd *cobra.Command, _ []string) error {
		prof, err := profile.Load(profilePath)
		if err != nil {
			return err
		}
		clients, cfg, err := a.workerClients(prof)
		if err != nil {
			return err
		}
		state, err := collector.NewClusterOps(cfg, clients).IsolateFastletNode(cmd.Context(), node)
		if state != nil {
			if writeErr := writeJSON(cmd.OutOrStdout(), struct {
				Node        string   `json:"node"`
				TaintAdded  bool     `json:"taint_added"`
				DeletedPods []string `json:"deleted_pods"`
			}{Node: state.NodeName, TaintAdded: state.TaintAdded, DeletedPods: append([]string{}, state.DeletedPods...)}); writeErr != nil {
				return writeErr
			}
		}
		return err
	}

	restoreCmd := &cobra.Command{
		Use:   "restore",
		Short: "Remove the bench isolation taint from --node so fastlets can be scheduled there again (JSON)",
	}
	var restoreProfilePath, restoreNode string
	restoreCmd.Flags().StringVar(&restoreProfilePath, "profile", "", defaultProfileUsage)
	restoreCmd.Flags().StringVar(&restoreNode, "node", "", "Node to restore (required)")
	_ = restoreCmd.MarkFlagRequired("node")
	addJSONOnlyFlag(restoreCmd)
	restoreCmd.RunE = func(cmd *cobra.Command, _ []string) error {
		prof, err := profile.Load(restoreProfilePath)
		if err != nil {
			return err
		}
		clients, cfg, err := a.workerClients(prof)
		if err != nil {
			return err
		}
		hadTaint := false
		if clients.Clientset != nil {
			if n, getErr := clients.Clientset.CoreV1().Nodes().Get(cmd.Context(), restoreNode, metav1.GetOptions{}); getErr == nil {
				hadTaint = slices.ContainsFunc(n.Spec.Taints, func(t corev1.Taint) bool {
					return t.Key == collector.IsolationTaintKey
				})
			}
		}
		if err := collector.NewClusterOps(cfg, clients).RestoreFastletNode(cmd.Context(), restoreNode); err != nil {
			return err
		}
		return writeJSON(cmd.OutOrStdout(), struct {
			Node         string `json:"node"`
			TaintRemoved bool   `json:"taint_removed"`
		}{Node: restoreNode, TaintRemoved: hadTaint})
	}

	cmd.AddCommand(isolateCmd, restoreCmd)
	return cmd
}

func (a *App) newWorkerEgressEchoCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "egress-echo",
		Short: "Provision or clean up the ClusterIP echo Service targeting a Runner Pod for egress-scale dataplane checks (JSON)",
	}

	resolvePod := func(explicit string) (string, error) {
		p := strings.TrimSpace(explicit)
		if p == "" {
			p = strings.TrimSpace(os.Getenv("HOSTNAME"))
		}
		if p == "" {
			return "", fmt.Errorf("--pod is required when HOSTNAME is empty")
		}
		return p, nil
	}

	ensureCmd := &cobra.Command{
		Use:   "ensure",
		Short: "Ensure the Runner Pod selector label and ClusterIP echo Service exist and match --port (JSON)",
	}
	var ensureProfile, ensurePod string
	var ensurePort int
	ensureCmd.Flags().StringVar(&ensureProfile, "profile", "", defaultProfileUsage)
	ensureCmd.Flags().StringVar(&ensurePod, "pod", "", "Target Runner Pod name in environment.benchNamespace (defaults to $HOSTNAME)")
	ensureCmd.Flags().IntVar(&ensurePort, "port", 0, "Target echo HTTP port inside the Runner Pod (defaults to suites.egressScale.echoListenPort or 18088)")
	addJSONOnlyFlag(ensureCmd)
	ensureCmd.RunE = func(cmd *cobra.Command, _ []string) error {
		if ensurePort < 0 || ensurePort > 65535 {
			return fmt.Errorf("--port must be in [0, 65535], got %d", ensurePort)
		}
		prof, err := profile.Load(ensureProfile)
		if err != nil {
			return err
		}
		podName, err := resolvePod(ensurePod)
		if err != nil {
			return err
		}
		effectivePort := ensurePort
		if effectivePort == 0 && prof.Suites.EgressScale != nil && prof.Suites.EgressScale.EchoListenPort > 0 {
			effectivePort = prof.Suites.EgressScale.EchoListenPort
		}
		if effectivePort == 0 {
			effectivePort = 18088
		}
		clients, cfg, err := a.workerClients(prof)
		if err != nil {
			return err
		}
		svcName, host, err := runner.EnsureEgressEchoServiceWithClient(cmd.Context(), clients.Clientset, cfg.BenchNamespace, podName, effectivePort, a.Logger)
		if err != nil {
			return err
		}
		return writeJSON(cmd.OutOrStdout(), struct {
			Namespace  string `json:"namespace"`
			Pod        string `json:"pod"`
			Service    string `json:"service"`
			Host       string `json:"host"`
			TargetPort int    `json:"target_port"`
		}{
			Namespace:  cfg.BenchNamespace,
			Pod:        podName,
			Service:    svcName,
			Host:       host,
			TargetPort: effectivePort,
		})
	}

	deleteCmd := &cobra.Command{
		Use:   "delete",
		Short: "Delete the ClusterIP echo Service for --pod (idempotent on NotFound) (JSON)",
	}
	var deleteProfile, deletePod string
	deleteCmd.Flags().StringVar(&deleteProfile, "profile", "", defaultProfileUsage)
	deleteCmd.Flags().StringVar(&deletePod, "pod", "", "Target Runner Pod name in environment.benchNamespace (defaults to $HOSTNAME)")
	addJSONOnlyFlag(deleteCmd)
	deleteCmd.RunE = func(cmd *cobra.Command, _ []string) error {
		prof, err := profile.Load(deleteProfile)
		if err != nil {
			return err
		}
		podName, err := resolvePod(deletePod)
		if err != nil {
			return err
		}
		clients, cfg, err := a.workerClients(prof)
		if err != nil {
			return err
		}
		svcName, deleted, err := runner.DeleteEgressEchoServiceWithClient(cmd.Context(), clients.Clientset, cfg.BenchNamespace, podName)
		if err != nil {
			return err
		}
		return writeJSON(cmd.OutOrStdout(), struct {
			Namespace string `json:"namespace"`
			Pod       string `json:"pod"`
			Service   string `json:"service"`
			Deleted   bool   `json:"deleted"`
		}{
			Namespace: cfg.BenchNamespace,
			Pod:       podName,
			Service:   svcName,
			Deleted:   deleted,
		})
	}

	cmd.AddCommand(ensureCmd, deleteCmd)
	return cmd
}

type workerRolloutResult struct {
	*collector.RolloutTriggerResult
	Error string `json:"error,omitempty"`
}

func (a *App) newWorkerRolloutCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "rollout",
		Short: "Trigger a single cluster upgrade/co-location disruption primitive with safety guards (JSON)",
		Long: `Trigger a single cluster upgrade or co-location disruption primitive (JSON on stdout).

Each subcommand exposes one of the cluster mutations composed by the rollout-disruption
suite so agents or scripts can invoke them independently, inspect structured stall
diagnostics, and compose custom upgrade tests alongside steady-churn or leak-audit.
Exits 2 when the rollout stalls, times out, or trips the pending-pod storm circuit breaker.`,
	}

	execRollout := func(cmd *cobra.Command, profilePath, scenario string, opts collector.RolloutTriggerOptions) error {
		if scenario == collector.RolloutScenarioPoolBlocked {
			if opts.BlockedObserve <= 30*time.Second {
				return fmt.Errorf("--observe must be > 30s (exceeding poolUnschedulableWindow), got %s", opts.BlockedObserve)
			}
		} else if opts.Timeout <= 0 {
			return fmt.Errorf("--timeout must be > 0, got %s", opts.Timeout)
		}
		if opts.PollInterval <= 0 {
			return fmt.Errorf("--poll-interval must be > 0, got %s", opts.PollInterval)
		}
		if (scenario == collector.RolloutScenarioMultiFastlet || scenario == collector.RolloutScenarioNodeDrain) && opts.ColocationHold <= 0 {
			return fmt.Errorf("--hold must be > 0, got %s", opts.ColocationHold)
		}
		prof, err := profile.Load(profilePath)
		if err != nil {
			return err
		}
		if prof.Suites.RolloutDisruption != nil {
			if opts.PoolName == "" {
				opts.PoolName = prof.Suites.RolloutDisruption.PoolName
			}
			if opts.DaemonSetName == "" {
				opts.DaemonSetName = prof.Suites.RolloutDisruption.DaemonSetName
			}
			if opts.DeploymentName == "" {
				opts.DeploymentName = prof.Suites.RolloutDisruption.ControllerDeploymentName
			}
		}
		clients, cfg, err := a.workerClients(prof)
		if err != nil {
			return err
		}
		res, trigErr := collector.NewClusterOps(cfg, clients).TriggerRollout(cmd.Context(), scenario, opts)
		if res != nil {
			out := workerRolloutResult{RolloutTriggerResult: res}
			if trigErr != nil {
				out.Error = trigErr.Error()
			}
			if writeErr := writeJSON(cmd.OutOrStdout(), out); writeErr != nil {
				return writeErr
			}
		}
		if trigErr != nil {
			if errors.Is(trigErr, context.Canceled) {
				return trigErr
			}
			if errors.Is(trigErr, collector.ErrRolloutVerification) {
				return VerificationError(trigErr)
			}
			return trigErr
		}
		return nil
	}

	// pool subcommand
	poolCmd := &cobra.Command{
		Use:   "pool",
		Short: "Trigger a SandboxPool fastletTemplate rollout (in-place by default, or surge with --relax-anti-affinity) (JSON)",
	}
	var poolProfile, poolName string
	var poolTimeout, poolPoll time.Duration
	var poolRelaxAA bool
	poolCmd.Flags().StringVar(&poolProfile, "profile", "", defaultProfileUsage)
	poolCmd.Flags().StringVar(&poolName, "pool", "", "Target SandboxPool name (defaults to profile or first non-temp pool)")
	poolCmd.Flags().BoolVar(&poolRelaxAA, "relax-anti-affinity", false, "Relax podAntiAffinity during rollout to allow same-node surge pods (false = in-place rollout with podAntiAffinity intact)")
	poolCmd.Flags().DurationVar(&poolTimeout, "timeout", 3*time.Minute, "Max wait for replacement Fastlet Pods to become Ready")
	poolCmd.Flags().DurationVar(&poolPoll, "poll-interval", time.Second, "Poll cadence while waiting for rollout completion")
	addJSONOnlyFlag(poolCmd)
	poolCmd.RunE = func(cmd *cobra.Command, _ []string) error {
		scenario := collector.RolloutScenarioPoolInPlace
		if poolRelaxAA {
			scenario = collector.RolloutScenarioPool
		}
		return execRollout(cmd, poolProfile, scenario, collector.RolloutTriggerOptions{
			PoolName:          poolName,
			Timeout:           poolTimeout,
			PollInterval:      poolPoll,
			RelaxAntiAffinity: poolRelaxAA,
		})
	}

	// daemonset subcommand
	dsCmd := &cobra.Command{
		Use:   "daemonset",
		Short: "Trigger a RollingUpdate on the firecracker-runtime DaemonSet and wait for all pods Ready (JSON)",
	}
	var dsProfile, dsName string
	var dsTimeout, dsPoll time.Duration
	dsCmd.Flags().StringVar(&dsProfile, "profile", "", defaultProfileUsage)
	dsCmd.Flags().StringVar(&dsName, "daemonset", "", "Target runtime DaemonSet name (defaults to profile or firecracker-runtime)")
	dsCmd.Flags().DurationVar(&dsTimeout, "timeout", 3*time.Minute, "Max wait for DaemonSet RollingUpdate completion")
	dsCmd.Flags().DurationVar(&dsPoll, "poll-interval", time.Second, "Poll cadence while waiting for DaemonSet rollout")
	addJSONOnlyFlag(dsCmd)
	dsCmd.RunE = func(cmd *cobra.Command, _ []string) error {
		return execRollout(cmd, dsProfile, collector.RolloutScenarioDaemonSet, collector.RolloutTriggerOptions{
			DaemonSetName: dsName,
			Timeout:       dsTimeout,
			PollInterval:  dsPoll,
		})
	}

	// colocation subcommand
	colocCmd := &cobra.Command{
		Use:   "colocation",
		Short: "Temporarily deploy a co-located sibling SandboxPool on an active node, hold, and clean up (JSON)",
	}
	var colocProfile, colocPool, colocNode string
	var colocHold, colocTimeout, colocPoll time.Duration
	colocCmd.Flags().StringVar(&colocProfile, "profile", "", defaultProfileUsage)
	colocCmd.Flags().StringVar(&colocPool, "pool", "", "Primary SandboxPool to clone (defaults to profile or first non-temp pool)")
	colocCmd.Flags().StringVar(&colocNode, "node", "", "Explicit node to co-locate on (defaults to first Ready Fastlet node)")
	colocCmd.Flags().DurationVar(&colocHold, "hold", 10*time.Second, "Duration to keep the co-located Fastlet Pod running before cleanup")
	colocCmd.Flags().DurationVar(&colocTimeout, "timeout", 3*time.Minute, "Max wait for the co-located Fastlet Pod to become Ready")
	colocCmd.Flags().DurationVar(&colocPoll, "poll-interval", time.Second, "Poll cadence while waiting for readiness and cleanup")
	addJSONOnlyFlag(colocCmd)
	colocCmd.RunE = func(cmd *cobra.Command, _ []string) error {
		return execRollout(cmd, colocProfile, collector.RolloutScenarioMultiFastlet, collector.RolloutTriggerOptions{
			PoolName:       colocPool,
			NodeName:       colocNode,
			ColocationHold: colocHold,
			Timeout:        colocTimeout,
			PollInterval:   colocPoll,
		})
	}

	// controller subcommand
	ctrlCmd := &cobra.Command{
		Use:   "controller",
		Short: "Roll only the fast-sandbox-controller Deployment (without touching SandboxPool) and verify Fastlet Pods stay unchanged (JSON)",
	}
	var ctrlProfile, ctrlDeploy, ctrlPool string
	var ctrlTimeout, ctrlPoll time.Duration
	ctrlCmd.Flags().StringVar(&ctrlProfile, "profile", "", defaultProfileUsage)
	ctrlCmd.Flags().StringVar(&ctrlDeploy, "deployment", "", "Target controller Deployment name (defaults to profile or fast-sandbox-controller)")
	ctrlCmd.Flags().StringVar(&ctrlPool, "pool", "", "SandboxPool to watch for unexpected Fastlet churn (defaults to profile or first non-temp pool)")
	ctrlCmd.Flags().DurationVar(&ctrlTimeout, "timeout", 3*time.Minute, "Max wait for controller Deployment rollout completion")
	ctrlCmd.Flags().DurationVar(&ctrlPoll, "poll-interval", time.Second, "Poll cadence while waiting for controller rollout")
	addJSONOnlyFlag(ctrlCmd)
	ctrlCmd.RunE = func(cmd *cobra.Command, _ []string) error {
		return execRollout(cmd, ctrlProfile, collector.RolloutScenarioController, collector.RolloutTriggerOptions{
			DeploymentName: ctrlDeploy,
			PoolName:       ctrlPool,
			Timeout:        ctrlTimeout,
			PollInterval:   ctrlPoll,
		})
	}

	// pool-blocked subcommand
	blockedCmd := &cobra.Command{
		Use:   "pool-blocked",
		Short: "Stamp SandboxPool fastletTemplate with podAntiAffinity intact, observe Blocked/draining state, and roll back cleanly (JSON)",
	}
	var blockedProfile, blockedPool string
	var blockedObserve, blockedPoll time.Duration
	blockedCmd.Flags().StringVar(&blockedProfile, "profile", "", defaultProfileUsage)
	blockedCmd.Flags().StringVar(&blockedPool, "pool", "", "Target SandboxPool name (defaults to profile or first non-temp pool)")
	blockedCmd.Flags().DurationVar(&blockedObserve, "observe", 45*time.Second, "Observation window before rolling back (must exceed 30s poolUnschedulableWindow)")
	blockedCmd.Flags().DurationVar(&blockedPoll, "poll-interval", time.Second, "Poll cadence while observing upgrade phase")
	addJSONOnlyFlag(blockedCmd)
	blockedCmd.RunE = func(cmd *cobra.Command, _ []string) error {
		return execRollout(cmd, blockedProfile, collector.RolloutScenarioPoolBlocked, collector.RolloutTriggerOptions{
			PoolName:       blockedPool,
			BlockedObserve: blockedObserve,
			PollInterval:   blockedPoll,
		})
	}

	// node-drain subcommand
	drainCmd := &cobra.Command{
		Use:   "node-drain",
		Short: "Cordon a Firecracker node, gracefully evict its Fastlet Pod (SIGTERM), hold, uncordon, and wait for Fastlet restore (JSON)",
	}
	var drainProfile, drainPool, drainNode string
	var drainHold, drainTimeout, drainPoll time.Duration
	drainCmd.Flags().StringVar(&drainProfile, "profile", "", defaultProfileUsage)
	drainCmd.Flags().StringVar(&drainPool, "pool", "", "Target SandboxPool name (defaults to profile or first non-temp pool)")
	drainCmd.Flags().StringVar(&drainNode, "node", "", "Explicit Firecracker node to cordon/drain (defaults to first Ready Fastlet node)")
	drainCmd.Flags().DurationVar(&drainHold, "hold", 10*time.Second, "Duration to keep the node cordoned and drained before uncordoning")
	drainCmd.Flags().DurationVar(&drainTimeout, "timeout", 3*time.Minute, "Max wait for graceful Fastlet eviction and restore")
	drainCmd.Flags().DurationVar(&drainPoll, "poll-interval", time.Second, "Poll cadence while waiting for eviction and restore")
	addJSONOnlyFlag(drainCmd)
	drainCmd.RunE = func(cmd *cobra.Command, _ []string) error {
		return execRollout(cmd, drainProfile, collector.RolloutScenarioNodeDrain, collector.RolloutTriggerOptions{
			PoolName:       drainPool,
			NodeName:       drainNode,
			ColocationHold: drainHold,
			Timeout:        drainTimeout,
			PollInterval:   drainPoll,
		})
	}

	cmd.AddCommand(ctrlCmd, poolCmd, blockedCmd, dsCmd, colocCmd, drainCmd)
	return cmd
}

func (a *App) newWorkerRegistryGCCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "registry-gc",
		Short: "Run garbage-collect --delete-untagged inside the ephemeral registry in environment.benchNamespace (JSON)",
		Long: `Run garbage-collect --delete-untagged inside the ephemeral registry in environment.benchNamespace (JSON).

The target namespace comes from the profile on purpose: the bench registry is the only one
this command is allowed to prune, so it cannot be pointed at a registry anyone else owns.`,
	}
	var profilePath string
	cmd.Flags().StringVar(&profilePath, "profile", "", defaultProfileUsage)
	addJSONOnlyFlag(cmd)
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		prof, err := profile.Load(profilePath)
		if err != nil {
			return err
		}
		clients, cfg, err := a.workerClients(prof)
		if err != nil {
			return err
		}
		gcCtx, cancel := context.WithTimeout(cmd.Context(), 2*time.Minute)
		defer cancel()
		if err := collector.NewClusterOps(cfg, clients).TriggerRegistryGC(gcCtx, cfg.BenchNamespace); err != nil {
			return err
		}
		return writeJSON(cmd.OutOrStdout(), struct {
			Namespace string `json:"namespace"`
		}{Namespace: cfg.BenchNamespace})
	}
	return cmd
}

func (a *App) newWorkerLeakAuditCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "leak-audit",
		Short: "Capture a pre-run baseline, then check the cluster for leaks after one or more runs (JSON)",
		Long: `Capture a pre-run baseline, then check the cluster for leaks after one or more runs (JSON).

` + "`baseline`" + ` records OOM-kill, ublk-device, and admission-slot counters;
` + "`check --baseline`" + ` diffs against it and exits 2 when any gate fails. Use these
around several ` + "`worker run --no-leak-audit`" + ` invocations to audit them together.`,
	}

	baselineCmd := &cobra.Command{
		Use:   "baseline",
		Short: "Capture pre-run leak counters into a file ('-' for stdout)",
	}
	var baselineProfilePath, baselineOutput string
	baselineCmd.Flags().StringVar(&baselineProfilePath, "profile", "", defaultProfileUsage)
	baselineCmd.Flags().StringVar(&baselineOutput, "output", "", "File to write the baseline JSON to, or '-' for stdout (required)")
	_ = baselineCmd.MarkFlagRequired("output")
	addJSONOnlyFlag(baselineCmd)
	baselineCmd.RunE = func(cmd *cobra.Command, _ []string) error {
		prof, err := profile.Load(baselineProfilePath)
		if err != nil {
			return err
		}
		clients, cfg, err := a.workerClients(prof)
		if err != nil {
			return err
		}
		baseCtx, cancel := context.WithTimeout(cmd.Context(), 20*time.Second)
		defer cancel()
		baseline := collector.NewLeakAuditor(cfg, clients).CaptureFullBaseline(baseCtx)
		if baselineOutput == "-" {
			return writeJSON(cmd.OutOrStdout(), baseline)
		}
		raw, err := json.MarshalIndent(baseline, "", "  ")
		if err != nil {
			return fmt.Errorf("encode leak-audit baseline: %w", err)
		}
		if err := os.MkdirAll(filepath.Dir(baselineOutput), 0o755); err != nil {
			return fmt.Errorf("create leak-audit baseline directory: %w", err)
		}
		if err := os.WriteFile(baselineOutput, append(raw, '\n'), 0o644); err != nil {
			return fmt.Errorf("write leak-audit baseline %s: %w", baselineOutput, err)
		}
		return writeJSON(cmd.OutOrStdout(), struct {
			BaselineFile string `json:"baseline_file"`
		}{BaselineFile: baselineOutput})
	}

	checkCmd := &cobra.Command{
		Use:   "check",
		Short: "Run the leak audit, optionally diffing against a saved baseline; exits 2 when any gate fails",
	}
	var checkProfilePath, baselinePath string
	var grace time.Duration
	checkCmd.Flags().StringVar(&checkProfilePath, "profile", "", defaultProfileUsage)
	checkCmd.Flags().StringVar(&baselinePath, "baseline", "", "Baseline JSON written by 'worker leak-audit baseline' (without it, cumulative counters are reported as-is)")
	checkCmd.Flags().DurationVar(&grace, "grace", collector.DefaultLeakAuditGracePeriod, "How long to wait for async CR finalizer cleanup before judging residual CRs")
	addJSONOnlyFlag(checkCmd)
	checkCmd.RunE = func(cmd *cobra.Command, _ []string) error {
		prof, err := profile.Load(checkProfilePath)
		if err != nil {
			return err
		}
		clients, cfg, err := a.workerClients(prof)
		if err != nil {
			return err
		}
		auditOpts := collector.LeakAuditOptions{GracePeriod: grace, DegradedTelemetry: false}
		if prof.Suites.HighDensitySoak != nil && prof.Suites.HighDensitySoak.MinStateRootFreeGiB > 0 {
			auditOpts.MinStateRootFreeGiB = float64(prof.Suites.HighDensitySoak.MinStateRootFreeGiB)
		}
		if baselinePath != "" {
			baseline, err := loadLeakAuditBaseline(baselinePath)
			if err != nil {
				return err
			}
			auditOpts.BaselineHostOOMKills = baseline.HostOOMKills
			auditOpts.BaselineCgroupOOMKills = baseline.CgroupOOMKills
			auditOpts.BaselineCleanSlots = baseline.CleanSlots
			auditOpts.BaselineNonIdleUblk = baseline.BaselineNonIdleUblk
		}
		auditCtx, cancel := context.WithTimeout(cmd.Context(), grace+45*time.Second)
		defer cancel()
		audit, err := collector.NewLeakAuditor(cfg, clients).Audit(auditCtx, auditOpts)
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

	cmd.AddCommand(baselineCmd, checkCmd)
	return cmd
}

func loadLeakAuditBaseline(path string) (collector.LeakAuditBaseline, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return collector.LeakAuditBaseline{}, fmt.Errorf("read leak-audit baseline %q: %w", path, err)
	}
	var baseline collector.LeakAuditBaseline
	if err := json.Unmarshal(raw, &baseline); err != nil {
		return collector.LeakAuditBaseline{}, fmt.Errorf("parse leak-audit baseline %q: %w", path, err)
	}
	return baseline, nil
}
