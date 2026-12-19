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
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	slogger "github.com/alibaba/opensandbox/internal/logger"
	"github.com/alibaba/opensandbox/internal/version"
	"github.com/redis/go-redis/v9"
	"k8s.io/client-go/rest"
	"knative.dev/pkg/signals"

	"github.com/alibaba/opensandbox/ingress/pkg/activity"
	"github.com/alibaba/opensandbox/ingress/pkg/connectivity"
	"github.com/alibaba/opensandbox/ingress/pkg/flag"
	"github.com/alibaba/opensandbox/ingress/pkg/idlepolicy"
	"github.com/alibaba/opensandbox/ingress/pkg/proxy"
	"github.com/alibaba/opensandbox/ingress/pkg/renewintent"
	"github.com/alibaba/opensandbox/ingress/pkg/routescope"
	"github.com/alibaba/opensandbox/ingress/pkg/sandbox"
	"github.com/alibaba/opensandbox/ingress/pkg/signature"
	"github.com/alibaba/opensandbox/ingress/pkg/telemetry"
	"github.com/alibaba/opensandbox/ingress/pkg/wake"
)

const ingressReadHeaderTimeout = 30 * time.Second

func validateFastPathRouting(endpoint, namespace, mode, keys string) error {
	if strings.TrimSpace(endpoint) == "" {
		if namespace != "" {
			return errors.New("--fast-sandbox-namespace requires --fastpath-endpoint")
		}
		return nil
	}
	if strings.TrimSpace(keys) == "" && (namespace == "" || mode != "header") {
		return errors.New("FastPath routing requires --secure-access-keys or --mode header with --fast-sandbox-namespace for unsigned wildcard routes")
	}
	return nil
}

func validateHTTPConnectionPool(maxIdleConns, maxIdleConnsPerHost int, idleConnTimeout time.Duration) error {
	if maxIdleConns < 0 {
		return errors.New("--http-max-idle-conns must be non-negative")
	}
	if maxIdleConnsPerHost < 0 {
		return errors.New("--http-max-idle-conns-per-host must be non-negative")
	}
	if idleConnTimeout < 0 {
		return errors.New("--http-idle-conn-timeout must be non-negative")
	}
	return nil
}

func validateShutdownTimeout(shutdownTimeout time.Duration) error {
	if shutdownTimeout <= 0 {
		return errors.New("--shutdown-timeout must be positive")
	}
	return nil
}

func main() {
	version.EchoVersion("OpenSandbox Ingress")
	flag.InitFlags()

	logger, err := initLogger(flag.LogLevel)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to initialize logger: %v\n", err)
		os.Exit(1)
	}
	if err := run(logger); err != nil {
		logger.Errorf("%v", err)
		_ = logger.Sync()
		os.Exit(1)
	}
	_ = logger.Sync()
}

func run(logger slogger.Logger) error {
	if err := validateHTTPConnectionPool(flag.HTTPMaxIdleConns, flag.HTTPMaxIdleConnsPerHost, flag.HTTPIdleConnTimeout); err != nil {
		return err
	}
	if err := validateShutdownTimeout(flag.ShutdownTimeout); err != nil {
		return err
	}

	sigCtx := signals.NewContext()
	ctx, cancelBackground := context.WithCancel(context.Background())
	defer cancelBackground()
	stopStartupSignalBridge := bridgeSignalDuringStartup(sigCtx, cancelBackground)
	defer stopStartupSignalBridge()
	providerType := sandbox.ProviderType(flag.ProviderType)

	otelShutdown, otelErr := telemetry.Init(ctx)
	if otelErr != nil {
		logger.Warnf("OpenTelemetry metrics disabled (continuing without OTLP): %v", otelErr)
		otelShutdown = nil
	}
	if otelShutdown != nil {
		defer func() {
			shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer shutdownCancel()
			_ = otelShutdown(shutdownCtx)
		}()
	}

	secure, scopeVerifier, fastPathEnabled, err := buildRouteVerifiers()
	if err != nil {
		return err
	}

	var kubeConfig *rest.Config
	if providerType != sandbox.ProviderTypeFastSandbox || flag.WakeEnabled || flag.FastPathAuthEnabled {
		kubeConfig, err = flag.ClientConfig.GetRESTConfig()
		if err != nil {
			return fmt.Errorf("Error loading Kubernetes client config: %w", err)
		}
	}

	sandboxProvider, fsbProvider, err := buildSandboxProvider(kubeConfig, providerType, fastPathEnabled)
	if err != nil {
		return fmt.Errorf("Failed to create sandbox provider: %w", err)
	}
	if err := sandboxProvider.Start(ctx); err != nil {
		return fmt.Errorf("Failed to start sandbox provider: %w", err)
	}

	renewPublisher, renewCleanup, err := newRenewPublisher(ctx)
	if err != nil {
		return err
	}
	defer renewCleanup()
	defer cancelBackground()

	connectObserver, networkReadiness, err := newNetworkReadiness(connectivity.TrackerConfig{
		Window:                   flag.NetworkReadinessShadowWindow,
		MaxDistinctTargets:       flag.NetworkReadinessShadowMaxTargets,
		MinAttempts:              flag.NetworkReadinessShadowMinAttempts,
		MinDistinctTargets:       flag.NetworkReadinessShadowMinTargets,
		MinDistinctSignalTargets: flag.NetworkReadinessShadowMinSignalTargets,
		DegradedFailureRatio:     flag.NetworkReadinessShadowDegradedFailureRatio,
	})
	proxyOptions := []proxy.Option{
		proxy.WithFastSandboxNamespace(flag.FastSandboxNamespace),
		proxy.WithHTTPConnectionPool(flag.HTTPMaxIdleConns, flag.HTTPMaxIdleConnsPerHost, flag.HTTPIdleConnTimeout),
	}
	if err != nil {
		logger.Warnf("network readiness shadow assessment disabled (invalid configuration): %v", err)
	} else {
		proxyOptions = append(proxyOptions, proxy.WithConnectObserver(connectObserver))
	}

	activityRecorder, activityCleanup, activityOptions, err := newActivityRecorder(ctx)
	if err != nil {
		return err
	}
	defer activityCleanup()
	// Cancel ctx before deferred cleanups wait on background workers or close Redis/OTel.
	defer cancelBackground()
	proxyOptions = append(proxyOptions, activityOptions...)

	wakeOptions, err := newWakeOption(ctx, logger, fsbProvider, activityRecorder, kubeConfig)
	if err != nil {
		return err
	}
	proxyOptions = append(proxyOptions, wakeOptions...)
	if flag.WakeEnabled && !flag.ActivityEnabled {
		logger.Warnf("--wake-enabled without --activity-enabled: completed resumes are not recorded as activity, " +
			"so the server-side idle sweeper will re-pause freshly resumed sandboxes after the idle threshold; " +
			"enable activity recording for a stable wake loop")
	}

	reverseProxy := proxy.NewProxy(
		sandboxProvider,
		proxy.Mode(flag.Mode),
		renewPublisher,
		secure,
		scopeVerifier,
		proxyOptions...,
	)
	handler := newIngressHandler(reverseProxy, networkReadiness)

	server := newIngressServer(fmt.Sprintf(":%v", flag.Port), handler, flag.H2CEnabled)
	stopStartupSignalBridge()
	if ctx.Err() != nil {
		return fmt.Errorf("startup interrupted: %w", ctx.Err())
	}
	serveErr := runIngressServer(sigCtx, server, flag.ShutdownTimeout, reverseProxy.Shutdown)
	// Stop background workers before deferred Redis and OTel shutdowns run.
	cancelBackground()
	if serveErr != nil {
		return fmt.Errorf("Error starting http server: %w", serveErr)
	}
	return nil
}

// bridgeSignalDuringStartup forwards sigCtx cancellation to cancelBackground
// during initialization, then hands signal handling over to runIngressServer
// once disarmed so active HTTP requests drain before background workers stop.
func bridgeSignalDuringStartup(sigCtx context.Context, cancelBackground context.CancelFunc) func() {
	startupDone := make(chan struct{})
	bridgeExited := make(chan struct{})
	var once sync.Once
	go func() {
		defer close(bridgeExited)
		select {
		case <-sigCtx.Done():
			cancelBackground()
		case <-startupDone:
		}
	}()
	return func() {
		once.Do(func() {
			close(startupDone)
			<-bridgeExited
		})
	}
}

func buildRouteVerifiers() (*signature.Verifier, *routescope.Verifier, bool, error) {
	var secure *signature.Verifier
	var scopeVerifier *routescope.Verifier
	fastPathEnabled := strings.TrimSpace(flag.FastPathEndpoint) != ""
	if keyStr := strings.TrimSpace(flag.SecureAccessKeys); keyStr != "" {
		keys, err := signature.ParseKeys(keyStr)
		if err != nil {
			return nil, nil, false, fmt.Errorf("parse secure-access-keys: %w", err)
		}
		secure = &signature.Verifier{Keys: keys}
		if fastPathEnabled {
			scopeVerifier = &routescope.Verifier{Keys: keys}
		}
	}
	if err := validateFastPathRouting(flag.FastPathEndpoint, flag.FastSandboxNamespace, flag.Mode, flag.SecureAccessKeys); err != nil {
		return nil, nil, false, err
	}
	return secure, scopeVerifier, fastPathEnabled, nil
}

func buildSandboxProvider(kubeConfig *rest.Config, providerType sandbox.ProviderType, fastPathEnabled bool) (sandbox.Provider, *sandbox.FastSandboxProvider, error) {
	fastPathAuth := sandbox.FastPathAuthConfig{
		Disabled:   !flag.FastPathAuthEnabled,
		Kubernetes: kubeConfig,
		CAFile:     flag.FastPathTLSCAFile,
		ServerName: flag.FastPathTLSServerName,
	}

	var sandboxProvider sandbox.Provider
	var fsbProvider *sandbox.FastSandboxProvider
	var err error
	if providerType != sandbox.ProviderTypeFastSandbox {
		cfg := rest.CopyConfig(kubeConfig)
		cfg.UserAgent = "opensandbox-ingress/" + version.GitCommit
		providerFactory := sandbox.NewProviderFactory(cfg, 30*time.Second)
		sandboxProvider, err = providerFactory.CreateProvider(providerType)
		if err != nil {
			return nil, nil, err
		}
	}
	if providerType == sandbox.ProviderTypeFastSandbox || fastPathEnabled {
		fsbProvider, err = sandbox.NewFastSandboxProvider(
			flag.FastPathEndpoint,
			time.Duration(flag.FastPathWaitTimeoutMillis)*time.Millisecond,
			flag.FastPathAccessMode,
			fastPathAuth,
		)
		if err != nil {
			return nil, nil, err
		}
		if sandboxProvider == nil {
			sandboxProvider = fsbProvider
		} else {
			sandboxProvider = sandbox.NewCompositeProvider(sandboxProvider, fsbProvider)
		}
	}
	return sandboxProvider, fsbProvider, nil
}

// newIngressServer serves cleartext HTTP/1.1 (including WebSocket upgrades)
// and, when h2c is true, h2c prior-knowledge on the same port, so native
// gRPC clients can connect.
func newIngressServer(addr string, handler http.Handler, h2c bool) *http.Server {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(h2c)
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		Protocols:         protocols,
		ReadHeaderTimeout: ingressReadHeaderTimeout,
	}
}

func runIngressServer(sigCtx context.Context, server *http.Server, shutdownTimeout time.Duration, onShutdown func(context.Context) error) error {
	serveDone := make(chan struct{})
	shutdownDone := make(chan error, 1)
	go func() {
		select {
		case <-sigCtx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
			defer cancel()
			var wg sync.WaitGroup
			var httpErr, extraErr error
			wg.Add(1)
			go func() {
				defer wg.Done()
				httpErr = server.Shutdown(shutdownCtx)
			}()
			if onShutdown != nil {
				wg.Add(1)
				go func() {
					defer wg.Done()
					extraErr = onShutdown(shutdownCtx)
				}()
			}
			wg.Wait()
			shutdownDone <- errors.Join(httpErr, extraErr)
		case <-serveDone:
			close(shutdownDone)
		}
	}()
	err := server.ListenAndServe()
	close(serveDone)
	shutdownErr := <-shutdownDone
	if errors.Is(err, http.ErrServerClosed) {
		return shutdownErr
	}
	return err
}

func newRedisClient(dsn string) (*redis.Client, error) {
	options, err := redis.ParseURL(dsn)
	if err != nil {
		return nil, err
	}
	return redis.NewClient(options), nil
}

func newRenewPublisher(ctx context.Context) (renewintent.Publisher, func(), error) {
	if !flag.RenewIntentEnabled {
		return nil, func() {}, nil
	}
	redisClient, err := newRedisClient(flag.RenewIntentRedisDSN)
	if err != nil {
		return nil, nil, fmt.Errorf("Failed to create Redis client for renew-intent: %w", err)
	}
	publisher := renewintent.NewRedisPublisher(ctx, redisClient, renewintent.RedisPublisherConfig{
		QueueKey:    flag.RenewIntentQueueKey,
		QueueMaxLen: flag.RenewIntentQueueMaxLen,
		MinInterval: time.Duration(flag.RenewIntentMinIntervalSec) * time.Second,
		Logger:      proxy.Logger,
	})
	return publisher, func() {
		publisher.Wait()
		_ = redisClient.Close()
	}, nil
}

func newActivityRecorder(ctx context.Context) (activity.Recorder, func(), []proxy.Option, error) {
	if !flag.ActivityEnabled {
		return activity.Noop{}, func() {}, nil, nil
	}
	activityClient, err := newRedisClient(flag.ActivityRedisDSN)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("Failed to create Redis client for activity: %w", err)
	}
	recorder, err := activity.NewRedisRecorder(ctx, activityClient, activity.RedisConfig{
		TTL:         time.Duration(flag.ActivityTTLSeconds) * time.Second,
		MinInterval: flag.ActivityMinInterval,
		Logger:      proxy.Logger,
	})
	if err != nil {
		_ = activityClient.Close()
		return nil, nil, nil, fmt.Errorf("Invalid activity configuration: %w", err)
	}
	return recorder, func() {
		recorder.Wait()
		_ = activityClient.Close()
	}, []proxy.Option{proxy.WithActivityRecorder(recorder)}, nil
}

func newWakeOption(ctx context.Context, logger slogger.Logger, fsbProvider *sandbox.FastSandboxProvider, activityWriter wake.ActivityWriter, kubeConfig *rest.Config) ([]proxy.Option, error) {
	if !flag.WakeEnabled {
		return nil, nil
	}
	if fsbProvider == nil {
		return nil, errors.New("Wake-on-access requires a Fast Sandbox provider (set --provider-type=fast-sandbox or --fastpath-endpoint)")
	}
	policySource, err := idlepolicy.NewCRPolicySourceForConfig(ctx, kubeConfig)
	if err != nil {
		return nil, fmt.Errorf("Wake-on-access requires Kubernetes API access to read sandbox idle policies: %w", err)
	}
	waker, err := wake.NewWaker(wake.Config{
		ParkBudget:        flag.WakeParkBudget,
		ParkMax:           flag.WakeParkMax,
		RestoreMax:        flag.WakeRestoreMax,
		MaxFlightLifetime: flag.WakeMaxFlightLifetime,
		RetryInterval:     flag.WakeRetryInterval,
		RetryFactor:       flag.WakeRetryFactor,
		RetryJitter:       flag.WakeRetryJitter,
	}, fsbProvider, activityWriter, policySource)
	if err != nil {
		return nil, fmt.Errorf("Failed to create waker: %w", err)
	}
	if flag.WakeParkBudget <= time.Duration(flag.FastPathWaitTimeoutMillis)*time.Millisecond {
		logger.Warnf("wake-park-budget (%v) should exceed the FastPath wait timeout (%v) plus one GetSandbox RPC so at least one probe fits inside the budget",
			flag.WakeParkBudget, time.Duration(flag.FastPathWaitTimeoutMillis)*time.Millisecond)
	}
	return []proxy.Option{proxy.WithWaker(waker)}, nil
}

func newNetworkReadiness(config connectivity.TrackerConfig) (connectivity.Observer, http.Handler, error) {
	tracker, err := connectivity.NewTracker(config)
	if err != nil {
		telemetry.SetConnectivitySnapshotProvider(nil)
		return nil, http.NotFoundHandler(), err
	}

	observer := connectivity.ObserverFunc(func(observation connectivity.Observation) {
		tracker.Observe(observation)
		telemetry.RecordUpstreamConnect(
			string(observation.Result),
			observation.Protocol,
			float64(observation.Duration)/float64(time.Millisecond),
		)
	})
	var assessmentMu sync.Mutex
	var previousAssessment telemetry.ConnectivitySnapshot
	logger := proxy.Logger
	telemetry.SetConnectivitySnapshotProvider(func() telemetry.ConnectivitySnapshot {
		assessmentMu.Lock()
		defer assessmentMu.Unlock()
		snapshot := tracker.Snapshot(time.Now())
		assessment := telemetry.ConnectivitySnapshot{
			Qualified: snapshot.Qualified,
			Degraded:  snapshot.Degraded,
		}
		if assessment != previousAssessment {
			previousAssessment = assessment
			if logger != nil {
				logger.With(
					slogger.Field{Key: "qualified", Value: snapshot.Qualified},
					slogger.Field{Key: "degraded", Value: snapshot.Degraded},
					slogger.Field{Key: "attempts", Value: snapshot.Attempts},
					slogger.Field{Key: "signal_failures", Value: snapshot.SignalFailures},
					slogger.Field{Key: "distinct_targets", Value: snapshot.DistinctTargets},
					slogger.Field{Key: "distinct_signal_targets", Value: snapshot.DistinctSignalTargets},
				).Infof("network readiness shadow assessment changed")
			}
		}
		return assessment
	})
	return observer, connectivity.NewReadinessHandler(tracker), nil
}

// Match escaped paths directly: ServeMux would clean sandbox paths and redirect them.
func newIngressHandler(reverseProxy, networkReadiness http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/status.ok":
			proxy.Healthz(w, r)
		case "/status.ok/network-readiness":
			networkReadiness.ServeHTTP(w, r)
		default:
			reverseProxy.ServeHTTP(w, r)
		}
	})
}

func initLogger(logLevel string) (slogger.Logger, error) {
	base, err := slogger.New(slogger.Config{Level: logLevel})
	if err != nil {
		return nil, err
	}
	logger := base.Named("opensandbox.ingress")
	sandbox.Logger = logger
	wake.Logger = logger
	proxy.SetLogger(logger)
	return logger, nil
}
