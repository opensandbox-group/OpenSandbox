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
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/trace"
)

func (a *App) newTraceCmd() *cobra.Command {
	var traceID string
	var topSlow int

	cmd := &cobra.Command{
		Use:   "trace <run-bundle-dir>",
		Short: "Inspect saved OTel traces offline, or pull/probe live traces from the cluster",
		Long: `Inspect saved OTel trace waterfalls offline from a run bundle, or use the
subcommands to pull traces locally from in-cluster Jaeger (` + "`trace pull`" + `) and
run a lightweight E2E lifecycle trace probe (` + "`trace probe`" + `).`,
		Args: cobra.ExactArgs(1),
	}
	cmd.Flags().StringVar(&traceID, "trace-id", "", "Specific trace ID to render")
	cmd.Flags().IntVar(&topSlow, "top-slow", 5, "Number of slowest traces to render when --trace-id is omitted")
	asJSON := addJSONFlag(cmd)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		bundleDir := args[0]
		if traceID != "" {
			t, err := trace.LoadTraceFile(filepath.Join(bundleDir, "traces", traceID+".json"))
			if err != nil {
				return err
			}
			if *asJSON {
				return writeJSON(cmd.OutOrStdout(), t)
			}
			_, _ = fmt.Fprint(cmd.OutOrStdout(), trace.RenderWaterfall(t))
			return nil
		}
		traces, err := trace.LoadBundleTraces(bundleDir)
		if err != nil {
			return err
		}
		limit := topSlow
		if limit <= 0 || limit > len(traces) {
			limit = len(traces)
		}
		traces = traces[:limit]
		if *asJSON {
			if traces == nil {
				traces = []*trace.Trace{}
			}
			return writeJSON(cmd.OutOrStdout(), traces)
		}
		if len(traces) == 0 {
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "No saved traces found in bundle.")
			return nil
		}
		for i := range traces {
			if i > 0 {
				_, _ = fmt.Fprintln(cmd.OutOrStdout())
			}
			_, _ = fmt.Fprint(cmd.OutOrStdout(), trace.RenderWaterfall(traces[i]))
		}
		return nil
	}

	cmd.AddCommand(
		a.newTracePullCmd(),
		a.newTraceProbeCmd(),
	)
	return cmd
}

func (a *App) newTracePullCmd() *cobra.Command {
	var outputDir, operation, namespace, jaegerService string
	var services, traceIDs []string
	var lookback time.Duration
	var limit, port int
	var writeRaw bool

	cmd := &cobra.Command{
		Use:   "pull",
		Short: "Pull OTel traces from in-cluster Jaeger to a local bundle directory",
		Long: `Pull OTel traces from the in-cluster Jaeger query API via the Kubernetes API
Server Service Proxy (no manual port-forward required).

Writes normalized traces to <output>/traces/<trace_id>.json so they can be inspected
offline with ` + "`opensandbox-bench trace <output>`" + `. Pass --raw to also save the
unmodified Jaeger JSON response as <output>/jaeger-raw.json.`,
	}
	cf := addClusterFlags(cmd, defaultProfileUsage)
	cmd.Flags().StringVarP(&outputDir, "output", "o", "./traces-dump", "Local directory to write pulled traces (<output>/traces/*.json)")
	cmd.Flags().StringArrayVar(&services, "service", nil, "Service name(s) to query (comma-separated or repeated; defaults to all services in Jaeger)")
	cmd.Flags().StringVar(&operation, "operation", "", "Optional operation name filter")
	cmd.Flags().StringArrayVar(&traceIDs, "trace-id", nil, "Pull specific trace ID(s) directly (comma-separated or repeated)")
	cmd.Flags().DurationVar(&lookback, "lookback", time.Hour, "Time window to query backwards from now")
	cmd.Flags().IntVar(&limit, "limit", 50, "Maximum traces to fetch per queried service")
	cmd.Flags().StringVar(&namespace, "namespace", trace.DefaultOTelNamespace, "Namespace hosting the Jaeger Service")
	cmd.Flags().StringVar(&jaegerService, "jaeger-service", trace.DefaultJaegerService, "Jaeger Kubernetes Service name")
	cmd.Flags().IntVar(&port, "port", trace.DefaultJaegerPort, "Jaeger Query HTTP port")
	cmd.Flags().BoolVar(&writeRaw, "raw", false, "Also write raw Jaeger JSON to <output>/jaeger-raw.json")
	asJSON := addJSONFlag(cmd)

	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		kc, err := a.NewKubeClients(cf.Kubeconfig, cf.KubeContext)
		if err != nil {
			return err
		}
		client, err := trace.NewJaegerProxyClient(kc.RestConfig, namespace, jaegerService, port)
		if err != nil {
			return err
		}
		res, err := client.PullTraces(cmd.Context(), trace.PullOptions{
			OutputDir: outputDir,
			Services:  mergeCSVFlags(services),
			Operation: operation,
			TraceIDs:  mergeCSVFlags(traceIDs),
			Lookback:  lookback,
			Limit:     limit,
			WriteRaw:  writeRaw,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return writeJSON(cmd.OutOrStdout(), res)
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Pulled %d trace(s) (%d spans) from %s/%s into %s\n",
			res.TracesPulled, res.TotalSpans, res.Namespace, res.JaegerService, res.Output)
		if len(res.ServicesQueried) > 0 {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Services: %s\n", strings.Join(res.ServicesQueried, ", "))
		}
		if res.RawFile != "" {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Raw Jaeger JSON: %s\n", res.RawFile)
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Inspect offline with: opensandbox-bench trace %s\n", res.Output)
		return nil
	}
	return cmd
}

func (a *App) newTraceProbeCmd() *cobra.Command {
	var templateID, apiKey, outputDir, namespace, jaegerService string
	var full, writeRaw bool
	var port int
	var flushWait time.Duration

	cmd := &cobra.Command{
		Use:   "probe",
		Short: "Run a lightweight E2E lifecycle trace probe against the cluster (optionally pulling traces locally)",
		Long: `Run a lightweight E2E lifecycle trace probe over the Kubernetes API Server Service Proxy:
Create Sandbox -> sampled GetSandbox -> Endpoint -> Ingress /ping -> Egress policy ->
RootfsOnly Snapshot -> Delete (add --full for Full Snapshot, Pause/Resume, and Wake-on-Access).

When --output is provided, waits --flush-wait for OTLP batch export and automatically
pulls the probed trace IDs into <output>/traces/<trace_id>.json.`,
	}
	cf := addClusterFlags(cmd, defaultProfileUsage)
	cmd.Flags().StringVar(&templateID, "template-id", "", "Existing Succeeded server template ID (auto-detected if omitted)")
	cmd.Flags().StringVar(&apiKey, "api-key", "", "Optional OpenSandbox API key (OPEN-SANDBOX-API-KEY header)")
	cmd.Flags().BoolVar(&full, "full", false, "Also run Full Snapshot, Pause/Resume, and Ingress Wake-on-Access")
	cmd.Flags().StringVarP(&outputDir, "output", "o", "", "Optional local directory to pull the probed traces into after the probe finishes")
	cmd.Flags().BoolVar(&writeRaw, "raw", false, "When --output is set, also save raw Jaeger JSON")
	cmd.Flags().StringVar(&namespace, "namespace", trace.DefaultOTelNamespace, "Namespace hosting the Jaeger Service (used with --output)")
	cmd.Flags().StringVar(&jaegerService, "jaeger-service", trace.DefaultJaegerService, "Jaeger Kubernetes Service name (used with --output)")
	cmd.Flags().IntVar(&port, "port", trace.DefaultJaegerPort, "Jaeger Query HTTP port (used with --output)")
	cmd.Flags().DurationVar(&flushWait, "flush-wait", 7*time.Second, "Wait duration after probe finishes for all services' OTLP batch exporters to flush into Jaeger before pulling (used with --output)")
	asJSON := addJSONFlag(cmd)

	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		prof, err := profile.Load(cf.Profile)
		if err != nil {
			return err
		}
		kc, err := a.NewKubeClients(cf.Kubeconfig, cf.KubeContext)
		if err != nil {
			return err
		}
		systemNS := strings.TrimSpace(prof.Environment.SystemNamespace)
		if systemNS == "" {
			systemNS = "opensandbox-system"
		}
		probeOpts := trace.ProbeOptions{
			SystemNamespace: systemNS,
			TemplateID:      templateID,
			APIKey:          apiKey,
			Full:            full,
		}
		runner, err := trace.NewProxyProbeRunner(kc.RestConfig, probeOpts)
		if err != nil {
			return err
		}
		res, probeErr := runner.Run(cmd.Context(), probeOpts)

		if res != nil && strings.TrimSpace(outputDir) != "" && len(res.TraceIDs) > 0 {
			if flushWait > 0 {
				timer := time.NewTimer(flushWait)
				select {
				case <-cmd.Context().Done():
					timer.Stop()
					return cmd.Context().Err()
				case <-timer.C:
				}
			}
			jc, err := trace.NewJaegerProxyClient(kc.RestConfig, namespace, jaegerService, port)
			if err != nil {
				res.Passed = false
				msg := fmt.Sprintf("init Jaeger client for trace pull: %v", err)
				if res.Error == "" {
					res.Error = msg
				}
				if probeErr == nil {
					probeErr = fmt.Errorf("%s", msg)
				}
			} else {
				pulled, pullErr := jc.PullTraces(cmd.Context(), trace.PullOptions{
					OutputDir:   outputDir,
					TraceIDs:    res.TraceIDs,
					WriteRaw:    writeRaw,
					WaitTimeout: 5 * time.Second,
				})
				if pullErr != nil {
					res.Passed = false
					msg := fmt.Sprintf("pull probed traces from Jaeger: %v", pullErr)
					if res.Error == "" {
						res.Error = msg
					}
					if probeErr == nil {
						probeErr = fmt.Errorf("%s", msg)
					}
				} else {
					res.PulledTraces = pulled
					if len(pulled.MissingTraceIDs) > 0 {
						res.Passed = false
						msg := fmt.Sprintf("missing %d/%d probed trace(s) in Jaeger: %s", len(pulled.MissingTraceIDs), len(res.TraceIDs), strings.Join(pulled.MissingTraceIDs, ", "))
						if res.Error == "" {
							res.Error = msg
						}
						if probeErr == nil {
							probeErr = fmt.Errorf("%s", msg)
						}
					}
				}
			}
		}

		if res != nil {
			if *asJSON {
				if writeErr := writeJSON(cmd.OutOrStdout(), res); writeErr != nil {
					return writeErr
				}
			} else {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Template: %s\n", res.TemplateID)
				for _, op := range res.Operations {
					mark := "✓"
					if op.Error != "" || op.Status < 200 || op.Status >= 300 {
						mark = "✗"
					}
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s %-26s HTTP %-3d %8.2fms  trace_id=%s\n",
						mark, op.Op, op.Status, op.ElapsedMS, op.TraceID)
					if op.Error != "" {
						_, _ = fmt.Fprintf(cmd.OutOrStdout(), "    error: %s\n", op.Error)
					}
				}
				if res.PulledTraces != nil {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Pulled %d/%d trace(s) (%d spans) into %s\n",
						res.PulledTraces.TracesPulled, len(res.TraceIDs), res.PulledTraces.TotalSpans, res.PulledTraces.Output)
					if len(res.PulledTraces.MissingTraceIDs) > 0 {
						_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Missing trace ID(s): %s\n", strings.Join(res.PulledTraces.MissingTraceIDs, ", "))
					}
				}
			}
		}
		if probeErr != nil {
			return VerificationError(probeErr)
		}
		if res != nil && !res.Passed {
			msg := res.Error
			if msg == "" {
				msg = "trace probe failed"
			}
			return VerificationError(fmt.Errorf("%s", msg))
		}
		return nil
	}
	return cmd
}
