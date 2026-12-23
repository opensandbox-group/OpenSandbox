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
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/collector"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/provisioner"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/runner"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/suite"
)

// App holds the extensible registries and client factories used by the CLI.
// Callers can register additional Provisioner or Suite implementations before executing.
type App struct {
	Suites       *suite.Registry
	Provisioners *provisioner.Registry
	Logger       *slog.Logger
	// NewKubeClients builds the clients used by commands that talk to the API server directly.
	NewKubeClients func(kubeconfig, kubeContext string) (*runner.KubeClients, error)
	// NewRemoteRunner builds the Runner Pod transport used by `run`.
	NewRemoteRunner func(kubeconfig, kubeContext string) (runner.RemoteRunner, *runner.KubeClients, error)
	// NewCollectorClients builds the in-cluster telemetry clients used by `worker` commands.
	NewCollectorClients func() (*collector.Clients, error)
}

func NewDefaultApp() *App {
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	return &App{
		Suites:       suite.DefaultRegistry(),
		Provisioners: provisioner.DefaultRegistry(),
		Logger:       log,
		NewKubeClients: func(kubeconfig, kubeContext string) (*runner.KubeClients, error) {
			return runner.LoadKubeClientsWithContext(kubeconfig, kubeContext)
		},
		NewRemoteRunner: func(kubeconfig, kubeContext string) (runner.RemoteRunner, *runner.KubeClients, error) {
			kc, err := runner.LoadKubeClientsWithContext(kubeconfig, kubeContext)
			if err != nil {
				return nil, nil, err
			}
			return runner.NewK8sRunner(kc, log), kc, nil
		},
		NewCollectorClients: func() (*collector.Clients, error) {
			return defaultInClusterCollectorClients(log)
		},
	}
}

func NewRootCmd() *cobra.Command {
	return NewDefaultApp().RootCmd()
}

// ExecuteContext runs the root command for main. When the executed command was asked for
// JSON but failed before writing anything to stdout (usage or infrastructure error), it
// prints a single {"error":…,"exit_code":…} object so a JSON consumer never sees empty
// output. Verification failures already print their document and are left untouched.
func ExecuteContext(ctx context.Context) error {
	root := NewDefaultApp().RootCmd()
	out := &countingWriter{w: os.Stdout}
	root.SetOut(out)

	var jsonRequested bool
	root.PersistentPreRun = func(cmd *cobra.Command, _ []string) {
		if f := cmd.Flags().Lookup("json"); f != nil {
			jsonRequested = f.Value.String() == "true"
		}
	}
	err := root.ExecuteContext(ctx)
	if err != nil && out.written == 0 && (jsonRequested || jsonFlagInArgs(os.Args[1:]) || jsonOnlyTarget(root, os.Args[1:])) {
		_ = writeJSONLine(os.Stdout, struct {
			Error    string `json:"error"`
			ExitCode int    `json:"exit_code"`
		}{Error: err.Error(), ExitCode: ExitCode(err)})
	}
	return err
}

func (a *App) RootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:           "opensandbox-bench",
		Short:         "Standalone OpenSandbox benchmark harness (OSEP-0034)",
		SilenceUsage:  true,
		SilenceErrors: false,
		Long: `Standalone OpenSandbox benchmark harness (OSEP-0034).

Every command accepts --json and then prints exactly one JSON document on stdout
(` + "`run --json`" + ` prints JSON Lines); logs always go to stderr. A command that fails
before producing its document prints {"error":…,"exit_code":…} instead. Exit codes:
0 = success, 1 = usage or infrastructure error, 2 = a check ran and failed
(preflight, readiness, suite, leak audit), 3 = regression detected by
` + "`compare --fail-on-regression`" + `, 130 = interrupted.`,
	}

	root.AddCommand(
		a.newPreflightCmd(),
		a.newBuildCmd(),
		a.newEnvCmd(),
		a.newRunCmd(),
		a.newTraceCmd(),
		a.newCompareCmd(),
		a.newPlotCmd(),
		a.newProfileCmd(),
		a.newSuitesCmd(),
		a.newWorkerCmd(),
		a.newVersionCmd(),
	)
	return root
}

// jsonOnlyTarget reports whether the command the arguments address is JSON-only, so a flag
// error on it (which happens before PersistentPreRun runs) still yields a JSON document.
func jsonOnlyTarget(root *cobra.Command, args []string) bool {
	cmd, _, err := root.Find(args)
	if err != nil || cmd == nil {
		return false
	}
	f := cmd.Flags().Lookup("json")
	return f != nil && f.DefValue == "true"
}

// jsonFlagInArgs reports whether the command line asked for JSON even when flag parsing
// failed before the root's PersistentPreRun could record it.
func jsonFlagInArgs(args []string) bool {
	for _, arg := range args {
		switch {
		case arg == "--":
			return false
		case arg == "--json", strings.HasPrefix(arg, "--json=") && arg != "--json=false":
			return true
		}
	}
	return false
}

// clusterFlags holds the --kubeconfig/--context/--profile flags shared by cluster commands.
type clusterFlags struct {
	Kubeconfig  string
	KubeContext string
	Profile     string
}

func addClusterFlags(cmd *cobra.Command, profileUsage string) *clusterFlags {
	var cf clusterFlags
	cmd.Flags().StringVar(&cf.Kubeconfig, "kubeconfig", "", "Path to kubeconfig file")
	cmd.Flags().StringVar(&cf.KubeContext, "context", "", "Kubeconfig context to use (defaults to current-context)")
	cmd.Flags().StringVar(&cf.Profile, "profile", "", profileUsage)
	return &cf
}

const defaultProfileUsage = "Path to BenchmarkProfile YAML (defaults to embedded reference profile)"

// provisioner loads the profile and resolves the runtime provisioner that owns it.
func (a *App) provisioner(profilePath string) (provisioner.Provisioner, *profile.BenchmarkProfile, error) {
	prof, err := profile.Load(profilePath)
	if err != nil {
		return nil, nil, err
	}
	prov, err := a.Provisioners.Get(prof.Runtime)
	if err != nil {
		return nil, nil, err
	}
	return prov, prof, nil
}

func (a *App) provisionerOptions(cf *clusterFlags, kc *runner.KubeClients) provisioner.Options {
	opts := provisioner.Options{
		Kubeconfig:  cf.Kubeconfig,
		KubeContext: cf.KubeContext,
		Logger:      a.Logger,
	}
	if kc != nil {
		opts.Client = kc.Clientset
		opts.RestConfig = kc.RestConfig
	}
	return opts
}

func loadProfileWithRaw(path string) (*profile.BenchmarkProfile, []byte, error) {
	if strings.TrimSpace(path) == "" {
		raw, err := profile.EmbeddedRaw(profile.DefaultProfileName)
		if err != nil {
			return nil, nil, err
		}
		p, err := profile.Parse(raw)
		return p, raw, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("read profile %q: %w", path, err)
	}
	p, err := profile.Parse(raw)
	return p, raw, err
}

func resolveToolsModuleDir(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	for _, candidate := range []string{".", filepath.Join("benchmark", "tools")} {
		if _, err := os.Stat(filepath.Join(candidate, "cmd", "opensandbox-bench", "main.go")); err == nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("could not locate benchmark/tools module directory; pass --module-dir or --worker-binary")
}

func defaultServerDomain(prof *profile.BenchmarkProfile) string {
	ns := prof.Environment.SystemNamespace
	if ns == "" {
		ns = "opensandbox-system"
	}
	return fmt.Sprintf("opensandbox-server.%s.svc.cluster.local:80", ns)
}

func splitCSV(v string) []string {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
