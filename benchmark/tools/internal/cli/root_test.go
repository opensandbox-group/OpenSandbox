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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/collector"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/report"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/runner"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/suite"
)

type stubWorkerSuite struct {
	name   string
	result *report.SuiteResult
	runErr error
}

func (s *stubWorkerSuite) Name() string                { return s.name }
func (s *stubWorkerSuite) Description() string         { return "stub suite" }
func (s *stubWorkerSuite) SupportedRuntimes() []string { return []string{profile.RuntimeFastSandboxOverlayBD} }
func (s *stubWorkerSuite) Run(_ context.Context, _ suite.RunContext) (*report.SuiteResult, []suite.OperationSample, error) {
	return s.result, nil, s.runErr
}

type multiCycleStubSuite struct {
	name    string
	calls   int
	results []*report.SuiteResult
}

func (s *multiCycleStubSuite) Name() string                { return s.name }
func (s *multiCycleStubSuite) Description() string         { return "multi-cycle stub" }
func (s *multiCycleStubSuite) SupportedRuntimes() []string { return nil }
func (s *multiCycleStubSuite) Run(_ context.Context, _ suite.RunContext) (*report.SuiteResult, []suite.OperationSample, error) {
	idx := s.calls
	s.calls++
	if idx >= len(s.results) {
		idx = len(s.results) - 1
	}
	return s.results[idx], nil, nil
}

func TestCLIWorkerRunMultiCycleWritesPerCycleAndAggregateBundle(t *testing.T) {
	outDir := t.TempDir()
	stub := &multiCycleStubSuite{
		name: "schedule-burst",
		results: []*report.SuiteResult{
			{
				Name:          "schedule-burst",
				Status:        "passed",
				TotalOps:      10,
				SucceededOps:  10,
				ThroughputRPS: 12.0,
				Latencies: map[string]report.LatencyDist{
					"t_api_ack":    {Count: 10, P50Ms: 10, P95Ms: 20, P99Ms: 30},
					"t_first_ping": {Count: 10, P50Ms: 100, P95Ms: 200, P99Ms: 300},
				},
			},
			{
				Name:          "schedule-burst",
				Status:        "passed",
				TotalOps:      10,
				SucceededOps:  10,
				ThroughputRPS: 18.0,
				Latencies: map[string]report.LatencyDist{
					"t_api_ack":    {Count: 10, P50Ms: 20, P95Ms: 30, P99Ms: 40},
					"t_first_ping": {Count: 10, P50Ms: 120, P95Ms: 220, P99Ms: 320},
				},
			},
			{
				Name:          "schedule-burst",
				Status:        "failed",
				TotalOps:      10,
				SucceededOps:  8,
				FailedOps:     2,
				ThroughputRPS: 6.0,
				Latencies: map[string]report.LatencyDist{
					"t_api_ack":    {Count: 8, P50Ms: 30, P95Ms: 40, P99Ms: 50},
					"t_first_ping": {Count: 8, P50Ms: 140, P95Ms: 240, P99Ms: 340},
				},
			},
		},
	}

	reg := suite.NewRegistry()
	reg.MustRegister(stub)

	app := NewDefaultApp()
	app.Suites = reg
	app.NewCollectorClients = func() (*collector.Clients, error) {
		return nil, errors.New("sdk-only")
	}

	cmd := app.RootCmd()
	cmd.SetArgs([]string{
		"worker", "run",
		"--suite", "schedule-burst",
		"--output", outDir,
		"--run-id", "multi-run",
		"--cycles", "3",
		"--allow-degraded-telemetry",
	})
	err := cmd.Execute()
	require.Error(t, err)
	require.Contains(t, err.Error(), "1 of 3 cycles failed")
	require.Equal(t, 3, stub.calls)

	for _, c := range []string{"cycle-1", "cycle-2", "cycle-3"} {
		_, statErr := os.Stat(filepath.Join(outDir, c, "report.json"))
		require.NoError(t, statErr)
	}

	rawAgg, readErr := os.ReadFile(filepath.Join(outDir, "cycles-report.json"))
	require.NoError(t, readErr)
	var agg report.CycleSummaryReport
	require.NoError(t, json.Unmarshal(rawAgg, &agg))
	require.Equal(t, 3, agg.TotalCycles)
	require.Equal(t, 2, agg.PassedCycles)
	require.InDelta(t, 12.0, agg.Suites["schedule-burst"].MeanRPS, 1e-6)
}

func TestCLIPlotSubcommand(t *testing.T) {
	dir := t.TempDir()
	rep := report.New(report.Provenance{RunID: "cli-plot-test", Runtime: "fast-sandbox-overlaybd"})
	rep.Suites["schedule-burst"] = report.SuiteResult{
		Name:         "schedule-burst",
		Status:       "passed",
		TotalOps:     10,
		SucceededOps: 10,
		Latencies: map[string]report.LatencyDist{
			"t_api_ack":    {Count: 10, MinMs: 50, P50Ms: 100, P90Ms: 140, P95Ms: 150, P99Ms: 180, MaxMs: 190},
			"t_first_ping": {Count: 10, MinMs: 60, P50Ms: 110, P90Ms: 150, P95Ms: 160, P99Ms: 190, MaxMs: 200},
		},
	}
	require.NoError(t, rep.WriteBundle(dir))

	outHTML := filepath.Join(dir, "custom.html")
	var out bytes.Buffer
	cmd := NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"plot", filepath.Join(dir, "report.json"), "--output", outHTML, "--title", "CLI Plot Smoke"})
	require.NoError(t, cmd.Execute())
	require.Contains(t, out.String(), outHTML)

	raw, err := os.ReadFile(outHTML)
	require.NoError(t, err)
	require.Contains(t, string(raw), "CLI Plot Smoke")
	require.Contains(t, string(raw), "t_api_ack")
	require.Contains(t, string(raw), "t_first_ping")
	require.NotContains(t, string(raw), "t_first_exec")
}

func TestCLIWorkerTelemetryPreflightFailFastAndDegradedFlag(t *testing.T) {
	stub := &stubWorkerSuite{
		name: "schedule-burst",
		result: &report.SuiteResult{
			Name:            "schedule-burst",
			Status:          "passed",
			StartedAt:       time.Now().UTC(),
			DurationSeconds: 1.0,
			TotalOps:        5,
			SucceededOps:    5,
			Latencies: map[string]report.LatencyDist{
				"t_api_ack":          {Count: 5, P50Ms: 50, P99Ms: 90},
				"t_endpoint_resolve": {Count: 5, P50Ms: 70, P99Ms: 110},
				"t_first_ping":       {Count: 5, P50Ms: 150, P99Ms: 220},
			},
		},
	}
	reg := suite.NewRegistry()
	reg.MustRegister(stub)

	badCS := fake.NewSimpleClientset()
	badCS.PrependReactor("list", "nodes", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("403 forbidden")
	})

	app := NewDefaultApp()
	app.Suites = reg
	app.NewCollectorClients = func() (*collector.Clients, error) {
		return &collector.Clients{Clientset: badCS}, nil
	}

	// Default mode fails fast when telemetry preflight detects missing RBAC/exec/dynamic capabilities.
	cmd := app.RootCmd()
	cmd.SetArgs([]string{
		"worker", "run",
		"--suite", "schedule-burst",
		"--output", t.TempDir(),
	})
	err := cmd.Execute()
	require.Error(t, err)
	require.Contains(t, err.Error(), "telemetry preflight failed")

	// Explicit --allow-degraded-telemetry permits execution and stamps telemetry_status=degraded.
	outDir := t.TempDir()
	cmd2 := app.RootCmd()
	cmd2.SetArgs([]string{
		"worker", "run",
		"--suite", "schedule-burst",
		"--output", outDir,
		"--allow-degraded-telemetry",
	})
	require.NoError(t, cmd2.Execute())

	rep, loadErr := report.Load(filepath.Join(outDir, "report.json"))
	require.NoError(t, loadErr)
	require.Equal(t, collector.TelemetryStatusDegraded, rep.TelemetryStatus)
	require.NotEmpty(t, rep.TelemetryMissing)
	require.NotEmpty(t, rep.Suites["schedule-burst"].StageAttribution)
	require.NotNil(t, rep.LeakAudit)
	require.False(t, rep.LeakAudit.Passed, "degraded telemetry must never produce LeakAudit PASS")
	require.True(t, rep.LeakAudit.Incomplete)
	require.NotEmpty(t, rep.LeakAudit.Checks)
}

func TestCLIBuildList(t *testing.T) {
	var out bytes.Buffer
	cmd := NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{
		"build",
		"--list",
		"--registry", "opensandbox-registry-vpc.ap-southeast-1.cr.aliyuncs.com",
		"--tag", "rc5-test",
	})
	require.NoError(t, cmd.Execute())
	got := out.String()
	require.Contains(t, got, "oci-tools")
	require.Contains(t, got, "opensandbox-registry-vpc.ap-southeast-1.cr.aliyuncs.com/opensandbox/server:rc5-test")
	require.Contains(t, got, "opensandbox-registry-vpc.ap-southeast-1.cr.aliyuncs.com/opensandbox/fsb-firecracker-runtime:rc5-test")
}

func TestCLIContextAndBuildFlagsRegistered(t *testing.T) {
	root := NewRootCmd()
	for _, path := range [][]string{
		{"build"},
		{"preflight"},
		{"env", "up"},
		{"env", "down"},
		{"run"},
	} {
		cmd, _, err := root.Find(path)
		require.NoError(t, err, "find %v", path)
		require.NotNil(t, cmd.Flags().Lookup("kubeconfig"), "%v missing --kubeconfig", path)
		require.NotNil(t, cmd.Flags().Lookup("context"), "%v missing --context", path)
	}

	buildCmd, _, err := root.Find([]string{"build"})
	require.NoError(t, err)
	require.NotNil(t, buildCmd.Flags().Lookup("toleration"))
	require.NotNil(t, buildCmd.Flags().Lookup("image-pull-secret"))
	require.NotNil(t, buildCmd.Flags().Lookup("base-values"))
	require.NotNil(t, buildCmd.Flags().Lookup("cache-memory"))

	cmd := NewRootCmd()
	cmd.SetArgs([]string{
		"build",
		"--components", "server",
		"--opensandbox-dir", t.TempDir(),
		"--toleration", "bad=val:InvalidEffect",
	})
	err = cmd.Execute()
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid --toleration")

	cmd2 := NewRootCmd()
	cmd2.SetArgs([]string{
		"build",
		"--components", "server",
		"--opensandbox-dir", t.TempDir(),
		"--cache-memory",
		"--cache-host-path", "/dev/shm/buildkit",
	})
	err = cmd2.Execute()
	require.Error(t, err)
	require.Contains(t, err.Error(), "mutually exclusive")

	runCmd, _, err := root.Find([]string{"run"})
	require.NoError(t, err)
	require.NotNil(t, runCmd.Flags().Lookup("runner-pod"))
}

type fakeRemoteRunner struct {
	ensureCalls      int
	ensureNamedCalls []string
	deleteCalls      []string
	injectBinCalls   []string
	execArgs         []string
	pullRemoteDirs   []string
}

func (f *fakeRemoteRunner) EnsureRunnerPod(_ context.Context, _ *profile.BenchmarkProfile) (string, error) {
	f.ensureCalls++
	return "opensandbox-bench-runner-ephemeral", nil
}

func (f *fakeRemoteRunner) EnsureNamedRunnerPod(_ context.Context, _ *profile.BenchmarkProfile, podName string) (string, error) {
	f.ensureNamedCalls = append(f.ensureNamedCalls, podName)
	return podName, nil
}

func (f *fakeRemoteRunner) DeleteRunnerPod(_ context.Context, _, podName string) error {
	f.deleteCalls = append(f.deleteCalls, podName)
	return nil
}

func (f *fakeRemoteRunner) DetectClusterArch(_ context.Context, _, _ string) (string, error) {
	return "amd64", nil
}

func (f *fakeRemoteRunner) InjectBinary(_ context.Context, _, podName, localPath, _ string) error {
	f.injectBinCalls = append(f.injectBinCalls, podName+":"+localPath)
	return nil
}

func (f *fakeRemoteRunner) InjectBytes(_ context.Context, _, _ string, _ []byte, _ string, _ int64) error {
	return nil
}

func (f *fakeRemoteRunner) ExecWorker(_ context.Context, _, _, _ string, args []string, _, _ io.Writer) error {
	f.execArgs = append([]string(nil), args...)
	return nil
}

func (f *fakeRemoteRunner) PullBundle(_ context.Context, _, _, remoteBundleDir, _ string) error {
	f.pullRemoteDirs = append(f.pullRemoteDirs, remoteBundleDir)
	return nil
}

func TestCLIRunRunnerPodReusePreservationAndMultiSuite(t *testing.T) {
	binFile := filepath.Join(t.TempDir(), "worker-linux-amd64")
	require.NoError(t, os.WriteFile(binFile, []byte("fake-worker"), 0o755))

	t.Run("reused runner pod preserved by default with multi-suite and unique bundle dir", func(t *testing.T) {
		fakeRem := &fakeRemoteRunner{}
		app := NewDefaultApp()
		app.NewRemoteRunner = func(_, _ string) (runner.RemoteRunner, *runner.KubeClients, error) {
			return fakeRem, nil, nil
		}

		cmd := app.RootCmd()
		cmd.SetArgs([]string{
			"run",
			"--runner-pod", "opensandbox-bench-runner-shared",
			"--worker-binary", binFile,
			"--suite", "schedule-burst,steady-churn",
			"--output", t.TempDir(),
		})
		require.NoError(t, cmd.Execute())

		require.Equal(t, 0, fakeRem.ensureCalls)
		require.Equal(t, []string{"opensandbox-bench-runner-shared"}, fakeRem.ensureNamedCalls)
		require.Empty(t, fakeRem.deleteCalls, "reused --runner-pod must be preserved on exit by default")
		require.Len(t, fakeRem.pullRemoteDirs, 1)
		require.NotEqual(t, runner.DefaultRemoteBundleDir, fakeRem.pullRemoteDirs[0], "reused pod should use a per-run remote bundle dir")
		require.True(t, strings.HasPrefix(fakeRem.pullRemoteDirs[0], runner.DefaultRemoteBundleDir+"-"))

		joined := strings.Join(fakeRem.execArgs, " ")
		require.Contains(t, joined, "--suite schedule-burst,steady-churn")
		require.Contains(t, joined, "--output "+fakeRem.pullRemoteDirs[0])
	})

	t.Run("explicit --keep-runner=false deletes named runner pod on exit", func(t *testing.T) {
		fakeRem := &fakeRemoteRunner{}
		app := NewDefaultApp()
		app.NewRemoteRunner = func(_, _ string) (runner.RemoteRunner, *runner.KubeClients, error) {
			return fakeRem, nil, nil
		}

		cmd := app.RootCmd()
		cmd.SetArgs([]string{
			"run",
			"--runner-pod", "opensandbox-bench-runner-temp",
			"--keep-runner=false",
			"--worker-binary", binFile,
			"--suite", "schedule-burst",
		})
		require.NoError(t, cmd.Execute())
		require.Equal(t, []string{"opensandbox-bench-runner-temp"}, fakeRem.deleteCalls)
	})
}

func TestCLIWorkerRunMultiSuiteCommaSeparated(t *testing.T) {
	outDir := t.TempDir()
	reg := suite.NewRegistry()
	reg.MustRegister(&stubWorkerSuite{
		name: "schedule-burst",
		result: &report.SuiteResult{
			Name:         "schedule-burst",
			Status:       "passed",
			TotalOps:     10,
			SucceededOps: 10,
		},
	})
	reg.MustRegister(&stubWorkerSuite{
		name: "steady-churn",
		result: &report.SuiteResult{
			Name:         "steady-churn",
			Status:       "passed",
			TotalOps:     20,
			SucceededOps: 20,
		},
	})

	app := NewDefaultApp()
	app.Suites = reg
	app.NewCollectorClients = func() (*collector.Clients, error) {
		return nil, errors.New("sdk-only")
	}

	cmd := app.RootCmd()
	cmd.SetArgs([]string{
		"worker", "run",
		"--suite", "schedule-burst,steady-churn",
		"--output", outDir,
		"--allow-degraded-telemetry",
	})
	require.NoError(t, cmd.Execute())

	rep, err := report.Load(filepath.Join(outDir, "report.json"))
	require.NoError(t, err)
	require.Contains(t, rep.Suites, "schedule-burst")
	require.Contains(t, rep.Suites, "steady-churn")
	require.Equal(t, 10, rep.Suites["schedule-burst"].SucceededOps)
	require.Equal(t, 20, rep.Suites["steady-churn"].SucceededOps)
}

func TestEnsureWorkerTemplate_ReusesGoldenWaitsPendingAndCreatesFallback(t *testing.T) {
	prof := &profile.BenchmarkProfile{}
	prof.Runtime = profile.RuntimeFastSandboxOverlayBD
	prof.Environment.BenchNamespace = "opensandbox-bench-run"
	prof.Stack.Template.BaseImage = "python:3.12-bookworm"
	prof.Stack.Template.VCPUs = 2
	prof.Stack.Template.MemoryMiB = 2048
	prof.Stack.Template.DiskGiB = 10

	t.Run("reuses pre-built golden template from env up without POST", func(t *testing.T) {
		var postCalls int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/templates":
				_ = json.NewEncoder(w).Encode(opensandbox.ListTemplatesResponse{
					Items: []opensandbox.TemplateInfo{
						{
							TemplateID: "tpl-other",
							Image:      "python:3.12-bookworm",
							Format:     opensandbox.TemplateFormatOverlayBD,
							Status:     opensandbox.TemplateStatus{Phase: opensandbox.TemplatePhaseSucceeded},
						},
						{
							TemplateID: "tpl-env-up-golden",
							Image:      "python:3.12-bookworm",
							Format:     opensandbox.TemplateFormatOverlayBD,
							Status:     opensandbox.TemplateStatus{Phase: opensandbox.TemplatePhaseSucceeded},
							Metadata: map[string]string{
								suite.TemplateManagedByKey: suite.TemplateManagedByValue,
								suite.TemplateRoleKey:      suite.TemplateRoleGolden,
							},
						},
					},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/v1/templates":
				atomic.AddInt32(&postCalls, 1)
				w.WriteHeader(http.StatusInternalServerError)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		id, err := ensureWorkerTemplate(context.Background(), prof, opensandbox.ConnectionConfig{
			Domain:     strings.TrimPrefix(srv.URL, "http://"),
			Protocol:   "http",
			HTTPClient: srv.Client(),
		}, nil, time.Millisecond)
		require.NoError(t, err)
		require.Equal(t, "tpl-env-up-golden", id)
		require.Zero(t, atomic.LoadInt32(&postCalls), "must not rebuild duplicate template when golden template already exists")
	})

	t.Run("waits on in-progress Building golden template instead of duplicating", func(t *testing.T) {
		var postCalls int32
		var getCalls int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/templates":
				_ = json.NewEncoder(w).Encode(opensandbox.ListTemplatesResponse{
					Items: []opensandbox.TemplateInfo{
						{
							TemplateID: "tpl-building-golden",
							Image:      "python:3.12-bookworm",
							Format:     opensandbox.TemplateFormatOverlayBD,
							Status:     opensandbox.TemplateStatus{Phase: opensandbox.TemplatePhaseBuilding},
							Metadata: map[string]string{
								suite.TemplateManagedByKey: suite.TemplateManagedByValue,
								suite.TemplateRoleKey:      suite.TemplateRoleGolden,
							},
						},
					},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/v1/templates/tpl-building-golden":
				n := atomic.AddInt32(&getCalls, 1)
				phase := opensandbox.TemplatePhaseBuilding
				if n >= 2 {
					phase = opensandbox.TemplatePhaseSucceeded
				}
				_ = json.NewEncoder(w).Encode(opensandbox.TemplateInfo{
					TemplateID: "tpl-building-golden",
					Image:      "python:3.12-bookworm",
					Format:     opensandbox.TemplateFormatOverlayBD,
					Status:     opensandbox.TemplateStatus{Phase: phase, ManifestRef: "oci://reg/opensandbox/templates@sha256:abc"},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/v1/templates":
				atomic.AddInt32(&postCalls, 1)
				w.WriteHeader(http.StatusInternalServerError)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		id, err := ensureWorkerTemplate(context.Background(), prof, opensandbox.ConnectionConfig{
			Domain:     strings.TrimPrefix(srv.URL, "http://"),
			Protocol:   "http",
			HTTPClient: srv.Client(),
		}, nil, time.Millisecond)
		require.NoError(t, err)
		require.Equal(t, "tpl-building-golden", id)
		require.Zero(t, atomic.LoadInt32(&postCalls))
		require.GreaterOrEqual(t, atomic.LoadInt32(&getCalls), int32(2))
	})

	t.Run("creates golden template with matching metadata when catalog is empty", func(t *testing.T) {
		var gotReq opensandbox.CreateTemplateRequest
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/templates":
				_ = json.NewEncoder(w).Encode(opensandbox.ListTemplatesResponse{})
			case r.Method == http.MethodPost && r.URL.Path == "/v1/templates":
				require.NoError(t, json.NewDecoder(r.Body).Decode(&gotReq))
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(opensandbox.TemplateInfo{
					TemplateID: "tpl-created-golden",
					Image:      gotReq.Image,
					Format:     gotReq.Format,
					Status:     opensandbox.TemplateStatus{Phase: opensandbox.TemplatePhaseSucceeded},
					Metadata:   gotReq.Metadata,
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		id, err := ensureWorkerTemplate(context.Background(), prof, opensandbox.ConnectionConfig{
			Domain:     strings.TrimPrefix(srv.URL, "http://"),
			Protocol:   "http",
			HTTPClient: srv.Client(),
		}, nil, time.Millisecond)
		require.NoError(t, err)
		require.Equal(t, "tpl-created-golden", id)
		require.Equal(t, suite.TemplateManagedByValue, gotReq.Metadata[suite.TemplateManagedByKey])
		require.Equal(t, suite.TemplateRoleGolden, gotReq.Metadata[suite.TemplateRoleKey])
	})
}
