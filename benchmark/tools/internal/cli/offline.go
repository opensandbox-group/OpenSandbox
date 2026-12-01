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
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/plot"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/report"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/suite"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/trace"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/version"
)

type versionInfo struct {
	Name      string `json:"name"`
	Version   string `json:"version"`
	GitCommit string `json:"git_commit"`
	BuildTime string `json:"build_time"`
	GoVersion string `json:"go_version"`
	Platform  string `json:"platform"`
}

func (a *App) newVersionCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print opensandbox-bench build version metadata",
	}
	asJSON := addJSONFlag(cmd)
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		if !*asJSON {
			version.Print(cmd.OutOrStdout(), "opensandbox-bench")
			return nil
		}
		return writeJSON(cmd.OutOrStdout(), versionInfo{
			Name:      "opensandbox-bench",
			Version:   version.Version,
			GitCommit: version.GitCommit,
			BuildTime: version.BuildTime,
			GoVersion: runtime.Version(),
			Platform:  runtime.GOOS + "/" + runtime.GOARCH,
		})
	}
	return cmd
}

type suiteInfo struct {
	Name              string   `json:"name"`
	Description       string   `json:"description"`
	SupportedRuntimes []string `json:"supported_runtimes"`
	OptIn             bool     `json:"opt_in,omitempty"`
}

func (a *App) newSuitesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "suites",
		Short: "List registered benchmark suites and supported runtimes",
	}
	asJSON := addJSONFlag(cmd)
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		var infos []suiteInfo
		for _, name := range a.Suites.Names() {
			s, _ := a.Suites.Get(name)
			infos = append(infos, suiteInfo{
				Name:              s.Name(),
				Description:       s.Description(),
				SupportedRuntimes: suiteRuntimes(s),
				OptIn:             suite.IsOptIn(s),
			})
		}
		if *asJSON {
			return writeJSON(cmd.OutOrStdout(), infos)
		}
		for _, info := range infos {
			optTag := ""
			if info.OptIn {
				optTag = " (opt-in)"
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%-22s [%s]%s  %s\n", info.Name, strings.Join(info.SupportedRuntimes, ","), optTag, info.Description)
		}
		return nil
	}
	return cmd
}

// suiteRuntimes returns the runtimes a suite supports; an empty declaration means all.
func suiteRuntimes(s suite.Suite) []string {
	rts := s.SupportedRuntimes()
	if len(rts) == 0 {
		return []string{"all"}
	}
	return rts
}

type profileValidation struct {
	Valid   bool                      `json:"valid"`
	Errors  []string                  `json:"errors,omitempty"`
	Profile *profile.BenchmarkProfile `json:"profile,omitempty"`
}

func (a *App) newProfileCmd() *cobra.Command {
	profileCmd := &cobra.Command{
		Use:   "profile",
		Short: "Inspect, export, or validate BenchmarkProfile YAML files",
	}

	var initName, initOut string
	initCmd := &cobra.Command{
		Use:   "init",
		Short: "Write an embedded reference BenchmarkProfile YAML to stdout or a file (--json: the same profile with defaults applied, as JSON)",
	}
	initAsJSON := addJSONFlag(initCmd)
	initCmd.RunE = func(cmd *cobra.Command, _ []string) error {
		raw, err := profile.EmbeddedRaw(initName)
		if err != nil {
			return err
		}
		if *initAsJSON {
			prof, err := profile.Parse(raw)
			if err != nil {
				return err
			}
			if initOut == "" || initOut == "-" {
				return writeJSON(cmd.OutOrStdout(), prof)
			}
			data, err := json.MarshalIndent(prof, "", "  ")
			if err != nil {
				return fmt.Errorf("encode profile: %w", err)
			}
			return os.WriteFile(initOut, append(data, '\n'), 0o644)
		}
		if initOut == "" || initOut == "-" {
			_, err := cmd.OutOrStdout().Write(raw)
			return err
		}
		return os.WriteFile(initOut, raw, 0o644)
	}
	initCmd.Flags().StringVar(&initName, "name", profile.DefaultProfileName, "Embedded profile name")
	initCmd.Flags().StringVarP(&initOut, "output", "o", "-", "Output path ('-' for stdout)")

	var validatePath string
	validateCmd := &cobra.Command{
		Use:   "validate",
		Short: "Validate a BenchmarkProfile YAML against OSEP-0034 invariants",
	}
	validateCmd.Flags().StringVar(&validatePath, "profile", "", defaultProfileUsage)
	asJSON := addJSONFlag(validateCmd)
	validateCmd.RunE = func(cmd *cobra.Command, _ []string) error {
		prof, err := profile.Load(validatePath)
		if *asJSON {
			res := profileValidation{Valid: err == nil}
			if err != nil {
				res.Errors = []string{err.Error()}
			} else {
				res.Profile = prof
			}
			if writeErr := writeJSON(cmd.OutOrStdout(), res); writeErr != nil {
				return writeErr
			}
			return err
		}
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Profile %q (runtime=%s) is valid.\n", prof.Metadata.Name, prof.Runtime)
		return nil
	}

	profileCmd.AddCommand(initCmd, validateCmd)
	return profileCmd
}

func (a *App) newCompareCmd() *cobra.Command {
	var failOnRegression bool
	th := report.DefaultCompareThresholds()

	cmd := &cobra.Command{
		Use:   "compare <baseline.json> <candidate.json>",
		Short: "Compare two benchmark reports offline and detect regressions",
		Args:  cobra.ExactArgs(2),
	}
	cmd.Flags().BoolVar(&failOnRegression, "fail-on-regression", false, "Exit 3 if any regression threshold is breached")
	cmd.Flags().Float64Var(&th.MaxLatencyRegressionPct, "max-latency-regression-pct", th.MaxLatencyRegressionPct, "Max allowed P95/P99 latency increase (%)")
	cmd.Flags().Float64Var(&th.MaxThroughputDropPct, "max-throughput-drop-pct", th.MaxThroughputDropPct, "Max allowed throughput drop (%)")
	cmd.Flags().Float64Var(&th.MaxPerSandboxOverheadPct, "max-overhead-regression-pct", th.MaxPerSandboxOverheadPct, "Max allowed per-sandbox memory overhead increase (%)")
	asJSON := addJSONFlag(cmd)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		base, err := report.Load(args[0])
		if err != nil {
			return err
		}
		cand, err := report.Load(args[1])
		if err != nil {
			return err
		}
		res := report.Compare(base, cand, th)
		if *asJSON {
			if err := writeJSON(cmd.OutOrStdout(), res); err != nil {
				return err
			}
		} else {
			_, _ = fmt.Fprint(cmd.OutOrStdout(), res.MarkdownSummary)
		}
		if failOnRegression && res.HasRegression {
			return ExitWrap(ExitRegression, fmt.Errorf("detected %d benchmark regression(s)", len(res.Regressions)))
		}
		return nil
	}
	return cmd
}

func (a *App) newPlotCmd() *cobra.Command {
	var outputPath, title, hostMemoryPath string
	var baselinePath, baselineHostMemoryPath, baselineLabel, candidateLabel string

	cmd := &cobra.Command{
		Use:   "plot <report.json> [candidate.json]",
		Short: "Render a self-contained interactive HTML report (single run or two-version comparison)",
		Args:  cobra.RangeArgs(1, 2),
	}
	cmd.Flags().StringVarP(&outputPath, "output", "o", "", "Output HTML path (defaults to report.html / compare.html; '-' for stdout)")
	cmd.Flags().StringVar(&title, "title", "", "Custom title for the generated HTML report")
	cmd.Flags().StringVar(&hostMemoryPath, "host-memory", "", "Optional path to host-memory-profile.json (candidate in comparison mode)")
	cmd.Flags().StringVar(&baselinePath, "baseline", "", "Optional baseline report.json path to render a two-version comparison report")
	cmd.Flags().StringVar(&baselineHostMemoryPath, "baseline-host-memory", "", "Optional baseline host-memory-profile.json path in comparison mode")
	cmd.Flags().StringVar(&baselineLabel, "baseline-label", "", "Custom display label for baseline version (defaults to provenance tag/commit)")
	cmd.Flags().StringVar(&candidateLabel, "candidate-label", "", "Custom display label for candidate version (defaults to provenance tag/commit)")
	asJSON := addJSONFlag(cmd)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if len(args) == 2 && strings.TrimSpace(baselinePath) != "" {
			return fmt.Errorf("cannot specify both two positional report files and --baseline")
		}
		if *asJSON && outputPath == "-" {
			return fmt.Errorf("--json cannot be combined with --output - (stdout already carries the HTML document)")
		}

		// Two-version comparison mode:
		//   plot <baseline.json> <candidate.json> --output compare.html
		//   plot <candidate.json> --baseline <baseline.json> --output compare.html
		if len(args) == 2 || strings.TrimSpace(baselinePath) != "" {
			var baseFile, candFile string
			if len(args) == 2 {
				baseFile, candFile = args[0], args[1]
			} else {
				baseFile, candFile = baselinePath, args[0]
			}
			baseRep, err := report.Load(baseFile)
			if err != nil {
				return err
			}
			candRep, err := report.Load(candFile)
			if err != nil {
				return err
			}
			cmpOpts := plot.CompareOptions{
				Title:                   title,
				BaselineLabel:           baselineLabel,
				CandidateLabel:          candidateLabel,
				BaselineHostMemoryPath:  baselineHostMemoryPath,
				CandidateHostMemoryPath: hostMemoryPath,
			}
			if outputPath == "-" {
				htmlDoc, err := plot.RenderCompareHTML(baseRep, candRep, cmpOpts)
				if err != nil {
					return err
				}
				_, err = fmt.Fprint(cmd.OutOrStdout(), htmlDoc)
				return err
			}
			if strings.TrimSpace(outputPath) == "" {
				outputPath = filepath.Join(filepath.Dir(candFile), "compare.html")
			}
			if err := plot.WriteCompareHTML(baseRep, candRep, outputPath, cmpOpts); err != nil {
				return err
			}
			return reportWritten(cmd, "comparison", outputPath, *asJSON)
		}

		rep, err := report.Load(args[0])
		if err != nil {
			return err
		}
		opts := plot.Options{
			Title:          title,
			HostMemoryPath: hostMemoryPath,
		}
		if outputPath == "-" {
			htmlDoc, err := plot.RenderHTML(rep, opts)
			if err != nil {
				return err
			}
			_, err = fmt.Fprint(cmd.OutOrStdout(), htmlDoc)
			return err
		}
		if strings.TrimSpace(outputPath) == "" {
			outputPath = filepath.Join(filepath.Dir(args[0]), "report.html")
		}
		if err := plot.WriteHTML(rep, outputPath, opts); err != nil {
			return err
		}
		return reportWritten(cmd, "single", outputPath, *asJSON)
	}
	return cmd
}

// reportWritten prints the final "written to" line in whichever format was requested.
// reportWritten prints where the HTML landed: {"mode": "single|comparison", "output": path}
// with --json, otherwise the historical one-line message.
func reportWritten(cmd *cobra.Command, mode, outputPath string, asJSON bool) error {
	if asJSON {
		return writeJSON(cmd.OutOrStdout(), struct {
			Mode   string `json:"mode"`
			Output string `json:"output"`
		}{Mode: mode, Output: outputPath})
	}
	if mode == "comparison" {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Wrote comparison HTML report to %s\n", outputPath)
		return nil
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Wrote HTML report to %s\n", outputPath)
	return nil
}

func (a *App) newTraceCmd() *cobra.Command {
	var traceID string
	var topSlow int

	cmd := &cobra.Command{
		Use:   "trace <run-bundle-dir>",
		Short: "Inspect saved OTel trace waterfalls offline from a run bundle",
		Args:  cobra.ExactArgs(1),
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
	return cmd
}
