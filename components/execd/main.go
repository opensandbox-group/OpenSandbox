// Copyright 2025 The OpenSandbox Authors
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

package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/alibaba/opensandbox/internal/version"

	_ "github.com/alibaba/opensandbox/internal/safego"
	_ "go.uber.org/automaxprocs/maxprocs"

	"github.com/alibaba/opensandbox/execd/pkg/cabundle"
	"github.com/alibaba/opensandbox/execd/pkg/clone3compat"
	"github.com/alibaba/opensandbox/execd/pkg/ebpf"
	"github.com/alibaba/opensandbox/execd/pkg/flag"
	"github.com/alibaba/opensandbox/execd/pkg/isolation"
	"github.com/alibaba/opensandbox/execd/pkg/lifecycle"
	"github.com/alibaba/opensandbox/execd/pkg/log"
	"github.com/alibaba/opensandbox/execd/pkg/resources"
	"github.com/alibaba/opensandbox/execd/pkg/runtime"
	"github.com/alibaba/opensandbox/execd/pkg/telemetry"
	"github.com/alibaba/opensandbox/execd/pkg/web"
	"github.com/alibaba/opensandbox/execd/pkg/web/controller"
)

const (
	// Only retry fast, retained namespace cleanup. Process teardown is
	// synchronous and may already consume its own bounded wait.
	isolatedRunnerCloseRetryTimeout  = 5 * time.Second
	isolatedRunnerCloseRetryInterval = 100 * time.Millisecond
	resourceSnapshotStartupTimeout   = 250 * time.Millisecond
	resourceSamplerShutdownTimeout   = 250 * time.Millisecond
)

var errStartupShutdown = errors.New("startup interrupted by shutdown")

type isolatedRunnerCloser interface {
	Close() error
}

func main() {
	os.Exit(run(resources.StartSampler))
}

func runInternalSubcommand(args []string) (int, bool) {
	if len(args) < 2 {
		return 0, false
	}
	switch args[1] {
	case web.FilesystemWorkerArg:
		if err := web.RunFilesystemWorker(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1, true
		}
		return 0, true
	case runtime.CgroupProbeArg:
		return 0, true
	case runtime.CgroupWaitArg:
		if err := runtime.RunCgroupWaitHelper(args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1, true
		}
		return 0, true
	default:
		return 0, false
	}
}

func run(startSampler func(context.Context) <-chan struct{}) int {
	if code, handled := runInternalSubcommand(os.Args); handled {
		return code
	}

	clone3Compat := clone3compat.MaybeApply()

	version.EchoVersion("OpenSandbox Execd")

	flag.InitFlags()
	log.Init(flag.ServerLogLevel)

	if err := runtime.CheckProcessWaitSupport(flag.InitMode); err != nil {
		log.Error("startup: %v", err)
		return 1
	}

	isoCfg, err := isolation.LoadConfig(flag.IsolationConfigPath)
	if err != nil {
		log.Error("isolation: config: %v", err)
		return 1
	}

	// Activate the pre-exec hardening floor ([hardening] enabled, OSEP-0018).
	// Config errors (unknown capability, reserved execve) are fatal; missing
	// runtime support degrades and is reported on the capabilities endpoint.
	if err := runtime.InitHardening(isoCfg); err != nil {
		log.Error("hardening: %v", err)
		return 1
	}

	if err := runtime.InitQoS(isoCfg); err != nil {
		log.Error("qos: %v", err)
		return 1
	}
	if err := runtime.InitCgroupQoS(isoCfg, flag.InitMode, clone3Compat); err != nil {
		log.Error("qos.cgroup: %v", err)
		return 1
	}
	sampleCtx, stopSampling := context.WithCancel(context.Background())
	samplingDone := startSampler(sampleCtx)
	stopAndWaitForSampling := func() {
		stopSampling()
		select {
		case <-samplingDone:
		case <-time.After(resourceSamplerShutdownTimeout):
			log.Warn("resources: sampler did not stop before shutdown deadline")
		}
	}
	defer stopAndWaitForSampling()
	if (isoCfg.QoS.Enabled || isoCfg.QoS.Cgroup.Enabled) && !flag.InitMode {
		log.Warn("qos: init mode is off (EXECD_INIT unset); the bootstrap ENTRYPOINT is outside QoS coverage")
	}

	// Materialize the internal environment transport before the HTTP server
	// can launch user code, then remove it from execd's process environment.
	lifecycleConfig, err := lifecycle.LoadConfig()
	if err != nil {
		log.Error("lifecycle: config: %v", err)
		return 1
	}
	// The environment is cleared below. What it delivered stays known for a
	// sandbox that is initialized later while the loaded config is a
	// replacement for another one.
	transportLifecycle, _ := lifecycle.TransportConfig()
	lifecycle.ClearConfigEnv()

	// Start the eBPF observation layer ([ebpf] enabled, OSEP-0018 §5).
	// The stub build reports disabled; the execd-ebpf variant attaches the
	// exec/connect/privilege hooks.
	{
		ebpfState, ebpfMessage := ebpf.Init(isoCfg.Ebpf, os.Getenv("OPENSANDBOX_ID"))
		runtime.SetEbpfState(runtime.LayerState{State: ebpfState, Message: ebpfMessage})
	}

	isolationProbe := isolation.Probe(isolation.ProbeConfig{
		UpperRoot:     isoCfg.UpperRoot,
		UpperMaxBytes: isoCfg.UpperMaxBytes,
	})
	log.Info("isolation: available=%v isolator=%s version=%s",
		isolationProbe.Available, isolationProbe.Isolator, isolationProbe.Version)

	var startInitEntrypoint func([]string) error
	var initStartupCtx context.Context
	var stopInitStartupSignals context.CancelFunc
	if flag.InitMode {
		// Start after the startup probes (which run short-lived cmd.Run
		// children) so the reaper is the only wait4 caller from here on.
		initStartupCtx, stopInitStartupSignals = signal.NotifyContext(
			context.Background(), os.Interrupt, syscall.SIGTERM,
		)
		startInitEntrypoint = runtime.PrepareInitMode(func(code int) {
			stopAndWaitForSampling()
			os.Exit(code)
		})
		defer stopInitStartupSignals()
	}

	ctrl := controller.InitCodeRunner()
	controller.InitFileWatches()
	commandJanitorCtx, stopCommandJanitor := context.WithCancel(context.Background())
	defer stopCommandJanitor()
	if err := ctrl.StartCommandOutputJanitor(commandJanitorCtx); err != nil {
		log.Error("command output: %v", err)
		return 1
	}

	// Always store probe result for capabilities endpoint.
	controller.InitIsolatedProbe(&isolationProbe)

	var isolatedRunner *runtime.IsolatedRunner
	if isolationProbe.Available {
		iso := isolation.NewBwrapWithProbe(isoCfg, isolationProbe)
		runner, err := runtime.NewIsolatedRunner(ctrl, iso, isoCfg)
		if err != nil {
			log.Error("isolation: runner init failed (continuing without isolation): %v", err)
		} else {
			isolatedRunner = runner
			controller.InitIsolatedRunner(runner)
			defer func() {
				if err := closeIsolatedRunnerWithRetry(
					runner,
					isolatedRunnerCloseRetryTimeout,
					isolatedRunnerCloseRetryInterval,
					func(err error) {
						log.Warn(
							"isolation: runner shutdown cleanup failed; retrying: %v",
							err,
						)
					},
				); err != nil {
					log.Error("isolation: runner shutdown failed: %v", err)
				}
			}()
			log.Info("isolation: runner ready, upper_root=%s", isoCfg.UpperRoot)
		}
	}
	if clone3Compat {
		log.Warn("clone3: compatibility mode enabled (seccomp returns ENOSYS for clone3)")
	}
	otelShutdown, err := telemetry.Init(context.Background())
	if err != nil {
		log.Warn("otel: metrics disabled (continuing without OTLP): %v", err)
		otelShutdown = nil
	}
	if otelShutdown != nil {
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = otelShutdown(shutdownCtx)
		}()
	}

	// Watch the sandbox cgroup for OOM kills (metric + troubleshooting logs,
	// see components/execd/docs/opentelemetry.md). Runs independently of
	// OTLP export so OOM logs work even when metrics are disabled.
	oomWatchStop := telemetry.StartOOMWatch(context.Background())
	defer oomWatchStop()

	waitForResourceSnapshot := func() {
		ctx, cancel := context.WithTimeout(sampleCtx, resourceSnapshotStartupTimeout)
		defer cancel()
		if err := resources.WaitForSnapshot(ctx); errors.Is(err, context.DeadlineExceeded) {
			log.Warn("resources: initial snapshot unavailable at startup: %v", err)
		}
	}
	initManager := controller.InitRuntimeInitManager(&controller.RuntimeInitConfig{
		Ctrl:                    ctrl,
		IsolatedResetter:        isolatedRunner,
		LaunchEntrypoint:        entryLauncher(startInitEntrypoint),
		EntrypointArgs:          flag.Args(),
		TemplateLifecycle:       lifecycleConfig,
		TransportLifecycle:      transportLifecycle,
		CABundleManager:         cabundle.NewManager(cabundle.DefaultConfig()),
		InitialSandboxID:        os.Getenv("OPENSANDBOX_ID"),
		TriggerResourceSnapshot: resources.TriggerSample,
		AppendStartupStatus: func(status string) error {
			return appendLifecycleStartupStatus(flag.LifecycleStartupStatusFile, status)
		},
	})
	defer initManager.StopPeriodic()
	if flag.InitMode {
		// In init mode SIGTERM belongs to the init lifecycle (forward + graceful
		// shutdown with the entrypoint's exit status), so the hook runs there: it
		// starts with the entrypoint's own shutdown and gates the exit.
		runtime.SetTerminateHook(func() <-chan struct{} {
			done := make(chan struct{})
			go func() {
				defer close(done)
				if hook := initManager.PreTerminateHook(); hook != nil {
					lifecycle.RunPreTerminate(*hook)
				}
			}()
			return done
		})
	}

	engine := web.NewRouter(flag.ServerAccessToken)
	if !flag.RuntimeInit {
		// The default SDK starts issuing business requests after /ping succeeds.
		waitForResourceSnapshot()
	}
	if err := runHTTPServer(
		engine,
		startInitEntrypoint,
		initStartupCtx,
		stopInitStartupSignals,
		lifecycleConfig,
		initManager,
	); err != nil {
		if errors.Is(err, errStartupShutdown) {
			log.Info("execd: shutdown requested before user entrypoint started: %v", err)
			return 0
		}
		log.Error("execd: server stopped with error: %v", err)
		return 1
	}
	return 0
}

// entryLauncher adapts a nil init-mode launcher (classic mode) into the
// manager's optional entrypoint relauncher.
func entryLauncher(startInitEntrypoint func([]string) error) func([]string) error {
	if !flag.InitMode || startInitEntrypoint == nil {
		return nil
	}
	return startInitEntrypoint
}

func runHTTPServer(
	engine http.Handler,
	startInitEntrypoint func([]string) error,
	initStartupCtx context.Context,
	stopInitStartupSignals context.CancelFunc,
	lifecycleConfig *lifecycle.Config,
	initManager *controller.RuntimeInitManager,
) error {
	addr := fmt.Sprintf(":%d", flag.ServerPort)
	listener, err := net.Listen("tcp4", addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", addr, err)
	}
	log.Info("execd: listening on %s (IPv4)", addr)
	// In init mode SIGTERM belongs to the init lifecycle (forward + graceful
	// shutdown with the entrypoint's exit status); only SIGINT cancels the
	// HTTP server there.
	ctxSignals := []os.Signal{os.Interrupt}
	if !flag.InitMode || len(flag.Args()) == 0 {
		ctxSignals = append(ctxSignals, syscall.SIGTERM)
	}
	serverCtx, cancelServer := context.WithCancel(context.Background())
	// SIGTERM runs preTerminate before anything else happens (OSEP-0020 R3): main
	// returns as soon as the server stops, so a hook started after that would
	// race the exit of the process.
	stopSignals := watchShutdownSignals(ctxSignals, cancelServer, func() {
		if hook := initManager.PreTerminateHook(); hook != nil {
			lifecycle.RunPreTerminate(*hook)
		}
	})
	defer stopSignals()
	// Watch streams never end on their own, so end them when shutdown starts.
	stopWatchesOnShutdown := context.AfterFunc(serverCtx, controller.StopFileWatches)
	defer stopWatchesOnShutdown()
	startup := func() error {
		if flag.RuntimeInit {
			// Runtime-init mode: preStart and the entrypoint are applied by
			// POST /internal/init; only the lifecycle/startup probe surface is set up
			// here.
			log.Info("execd: runtime-init mode: waiting for POST /internal/init before starting user workloads")
			return nil
		}
		preStartCtx := serverCtx
		if flag.InitMode {
			preStartCtx = initStartupCtx
			if initStartupCtx.Err() != nil {
				return errStartupShutdown
			}
		}
		manager, startErr := startLifecycle(
			preStartCtx,
			lifecycleConfig,
			flag.LifecycleStartupStatusFile,
			initManager.Startup(),
		)
		if startErr != nil {
			return startErr
		}
		initManager.SetPeriodic(manager)
		if flag.InitMode {
			stopInitStartupSignals()
			if err := startInitEntrypoint(flag.Args()); err != nil {
				return err
			}
		}
		initManager.MarkReady()
		return nil
	}
	return serveHTTPUntilShutdown(serverCtx, listener, engine, startup)
}

// watchShutdownSignals cancels the server context once one of signals arrives.
// SIGTERM runs preTerminate to completion first (OSEP-0020 R3); the other
// signals only cancel. The returned function stops watching and waits for a
// signal that is already being handled.
func watchShutdownSignals(signals []os.Signal, cancel context.CancelFunc, preTerminate func()) func() {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, signals...)
	watchDone := make(chan struct{})
	handled := make(chan struct{})
	go func() {
		defer close(handled)
		select {
		case sig := <-sigCh:
			if sig == syscall.SIGTERM {
				preTerminate()
			}
		case <-watchDone:
		}
		cancel()
	}()
	var stopOnce sync.Once
	return func() {
		stopOnce.Do(func() {
			signal.Stop(sigCh)
			close(watchDone)
			<-handled
		})
	}
}

func startLifecycle(
	ctx context.Context,
	cfg *lifecycle.Config,
	statusFile string,
	startup *lifecycle.Startup,
) (*lifecycle.PeriodicManager, error) {
	if cfg != nil && cfg.PreStart != nil {
		if err := appendLifecycleStartupStatus(
			statusFile,
			fmt.Sprintf("running %d", int64(cfg.PreStartTimeout()/time.Second)),
		); err != nil {
			return nil, err
		}
	}
	if err := startup.RunPreStart(ctx, cfg); err != nil {
		reportErr := appendLifecycleStartupStatus(statusFile, "done 1")
		if ctxErr := ctx.Err(); reportErr == nil && ctxErr != nil && errors.Is(err, ctxErr) {
			return nil, errors.Join(
				errStartupShutdown,
				fmt.Errorf("lifecycle preStart: %w", err),
			)
		}
		return nil, errors.Join(
			fmt.Errorf("lifecycle preStart: %w", err),
			reportErr,
		)
	}

	periodicManager, err := lifecycle.StartPeriodic(cfg)
	if err != nil {
		log.Error("lifecycle: periodic hooks disabled: %v", err)
		periodicManager = nil
	}
	if err := appendLifecycleStartupStatus(statusFile, "done 0"); err != nil {
		if periodicManager != nil {
			periodicManager.Stop()
		}
		return nil, err
	}
	return periodicManager, nil
}

func appendLifecycleStartupStatus(path string, status string) error {
	if path == "" {
		return nil
	}
	// Bootstrap creates and owns this private channel. Do not recreate a
	// missing file: its disappearance must fail startup closed on both sides.
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open lifecycle startup status: %w", err)
	}
	if _, err := fmt.Fprintln(file, status); err != nil {
		_ = file.Close()
		return fmt.Errorf("write lifecycle startup status: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close lifecycle startup status: %w", err)
	}
	return nil
}

func closeIsolatedRunnerWithRetry(
	runner isolatedRunnerCloser,
	retryTimeout time.Duration,
	retryInterval time.Duration,
	reportRetry func(error),
) error {
	err := runner.Close()
	if !isRetryableIsolatedRunnerCloseError(err) {
		return err
	}

	retryCtx, cancelRetry := context.WithTimeout(
		context.Background(),
		retryTimeout,
	)
	defer cancelRetry()
	for {
		if reportRetry != nil {
			reportRetry(err)
		}
		timer := time.NewTimer(retryInterval)
		select {
		case <-retryCtx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return errors.Join(
				err,
				fmt.Errorf(
					"retry isolated runner cleanup: %w",
					retryCtx.Err(),
				),
			)
		case <-timer.C:
		}

		err = runner.Close()
		if !isRetryableIsolatedRunnerCloseError(err) {
			return err
		}
	}
}

func isRetryableIsolatedRunnerCloseError(err error) bool {
	return errors.Is(err, runtime.ErrSessionNamespaceCleanup)
}

func serveHTTPUntilShutdown(
	ctx context.Context,
	listener net.Listener,
	handler http.Handler,
	startup func() error,
) error {
	server := &http.Server{Handler: handler}
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(listener)
	}()
	if err := startup(); err != nil {
		closeErr := server.Close()
		serveErr := <-serveDone
		if errors.Is(serveErr, http.ErrServerClosed) {
			serveErr = nil
		}
		return errors.Join(err, closeErr, serveErr)
	}

	select {
	case err := <-serveDone:
		if err == nil || errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(
		context.Background(),
		5*time.Second,
	)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		closeErr := server.Close()
		serveErr := <-serveDone
		return errors.Join(
			fmt.Errorf("gracefully shut down execd server: %w", err),
			closeErr,
			serveErr,
		)
	}
	if err := <-serveDone; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
