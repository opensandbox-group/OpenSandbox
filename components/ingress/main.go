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
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	slogger "github.com/alibaba/opensandbox/internal/logger"
	"github.com/alibaba/opensandbox/internal/version"
	"github.com/redis/go-redis/v9"
	"k8s.io/apimachinery/pkg/runtime"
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

func main() {
	version.EchoVersion("OpenSandbox Ingress")

	flag.InitFlags()
	if err := validateHTTPConnectionPool(flag.HTTPMaxIdleConns, flag.HTTPMaxIdleConnsPerHost, flag.HTTPIdleConnTimeout); err != nil {
		log.Fatal(err)
	}

	sigCtx := signals.NewContext()
	// Providers, publishers and the proxy run on their own context, canceled only
	// after the server has drained, so requests admitted before the signal can
	// still resolve routes and wake sandboxes.
	ctx, stopComponents := context.WithCancel(context.WithoutCancel(sigCtx))
	defer stopComponents()
	ctx = withLogger(ctx, flag.LogLevel)
	providerType := sandbox.ProviderType(flag.ProviderType)

	otelShutdown, otelErr := telemetry.Init(ctx)
	if otelErr != nil {
		log.Printf("OpenTelemetry metrics disabled (continuing without OTLP): %v", otelErr)
		otelShutdown = nil
	}
	if otelShutdown != nil {
		defer func() {
			shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer shutdownCancel()
			_ = otelShutdown(shutdownCtx)
		}()
	}

	var secure *signature.Verifier
	var scopeVerifier *routescope.Verifier
	fastPathEnabled := strings.TrimSpace(flag.FastPathEndpoint) != ""
	if keyStr := strings.TrimSpace(flag.SecureAccessKeys); keyStr != "" {
		keys, parseErr := signature.ParseKeys(keyStr)
		if parseErr != nil {
			log.Panicf("parse secure-access-keys: %v", parseErr)
		}
		secure = &signature.Verifier{Keys: keys}
		if fastPathEnabled {
			scopeVerifier = &routescope.Verifier{Keys: keys}
		}
	}
	if err := validateFastPathRouting(flag.FastPathEndpoint, flag.FastSandboxNamespace, flag.Mode, flag.SecureAccessKeys); err != nil {
		log.Panic(err)
	}

	var kubeConfig *rest.Config
	var err error
	if providerType != sandbox.ProviderTypeFastSandbox || flag.WakeEnabled || flag.FastPathAuthEnabled {
		kubeConfig, err = flag.ClientConfig.GetRESTConfig()
		if err != nil {
			log.Panicf("Error loading Kubernetes client config: %v", err)
		}
	}
	fastPathAuth := sandbox.FastPathAuthConfig{
		Disabled:   !flag.FastPathAuthEnabled,
		Kubernetes: kubeConfig,
		CAFile:     flag.FastPathTLSCAFile,
		ServerName: flag.FastPathTLSServerName,
	}

	var sandboxProvider sandbox.Provider
	var fsbProvider *sandbox.FastSandboxProvider
	if providerType != sandbox.ProviderTypeFastSandbox {
		cfg := rest.CopyConfig(kubeConfig)
		cfg.ContentType = runtime.ContentTypeProtobuf
		cfg.UserAgent = "opensandbox-ingress/" + version.GitCommit
		providerFactory := sandbox.NewProviderFactory(cfg, time.Second*30)
		sandboxProvider, err = providerFactory.CreateProvider(providerType)
	}
	if err == nil && (providerType == sandbox.ProviderTypeFastSandbox || fastPathEnabled) {
		fsbProvider, err = sandbox.NewFastSandboxProvider(
			flag.FastPathEndpoint,
			time.Duration(flag.FastPathWaitTimeoutMillis)*time.Millisecond,
			flag.FastPathAccessMode,
			fastPathAuth,
		)
		if sandboxProvider == nil {
			sandboxProvider = fsbProvider
		} else if err == nil {
			sandboxProvider = sandbox.NewCompositeProvider(sandboxProvider, fsbProvider)
		}
	}
	if err != nil {
		log.Panicf("Failed to create sandbox provider: %v", err)
	}

	if err := sandboxProvider.Start(ctx); err != nil {
		log.Panicf("Failed to start sandbox provider: %v", err)
	}

	var renewPublisher renewintent.Publisher
	if flag.RenewIntentEnabled {
		redisClient, err := newRedisClient(flag.RenewIntentRedisDSN)
		if err != nil {
			log.Panicf("Failed to create Redis client for renew-intent: %v", err)
		}
		renewPublisher = renewintent.NewRedisPublisher(ctx, redisClient, renewintent.RedisPublisherConfig{
			QueueKey:    flag.RenewIntentQueueKey,
			QueueMaxLen: flag.RenewIntentQueueMaxLen,
			MinInterval: time.Duration(flag.RenewIntentMinIntervalSec) * time.Second,
			Logger:      proxy.Logger,
		})
	}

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
		log.Printf("network readiness shadow assessment disabled (invalid configuration): %v", err)
	} else {
		proxyOptions = append(proxyOptions, proxy.WithConnectObserver(connectObserver))
	}
	activityRecorder, activityOptions := newActivityRecorder(ctx)
	proxyOptions = append(proxyOptions, activityOptions...)
	proxyOptions = append(proxyOptions, newWakeOption(ctx, fsbProvider, activityRecorder, kubeConfig)...)
	if flag.WakeEnabled && !flag.ActivityEnabled {
		log.Printf("--wake-enabled without --activity-enabled: completed resumes are not recorded as activity, " +
			"so the server-side idle sweeper will re-pause freshly resumed sandboxes after the idle threshold; " +
			"enable activity recording for a stable wake loop")
	}

	reverseProxy := proxy.NewProxy(
		ctx,
		sandboxProvider,
		proxy.Mode(flag.Mode),
		renewPublisher,
		secure,
		scopeVerifier,
		proxyOptions...,
	)
	handler := newIngressHandler(reverseProxy, networkReadiness)

	server := newIngressServer(fmt.Sprintf(":%v", flag.Port), handler, flag.H2CEnabled)
	if err := listenAndServeUntilDone(sigCtx, server, shutdownDrainTimeout); err != nil {
		log.Panicf("Error starting http server: %v", err)
	}
	stopComponents()
}

func listenAndServeUntilDone(ctx context.Context, server *http.Server, drainTimeout time.Duration) error {
	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		return err
	}
	return serveUntilDone(ctx, server, listener, drainTimeout)
}

// shutdownDrainTimeout bounds how long a stopping gateway waits for in-flight
// requests. With the 5s telemetry flush it stays inside the default 30s
// Kubernetes termination grace period.
const shutdownDrainTimeout = 20 * time.Second

// serveUntilDone serves on listener until ctx is done, then stops accepting
// connections, closes idle keep-alive connections, and waits up to drainTimeout
// for in-flight requests before closing the rest. http.Server.Shutdown does not
// track hijacked connections, so handlers are counted as well: WebSocket relays
// get the same deadline and end when the process exits after it.
func serveUntilDone(ctx context.Context, server *http.Server, listener net.Listener, drainTimeout time.Duration) error {
	var handlers sync.WaitGroup
	next := server.Handler
	if next == nil {
		next = http.DefaultServeMux
	}
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlers.Add(1)
		defer handlers.Done()
		next.ServeHTTP(w, r)
	})

	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	}

	log.Printf("ingress: shutdown signal received, draining in-flight requests for up to %s", drainTimeout)
	drainCtx, cancel := context.WithTimeout(context.Background(), drainTimeout)
	defer cancel()
	if err := server.Shutdown(drainCtx); err != nil {
		log.Printf("ingress: drain did not finish, closing remaining connections: %v", err)
		_ = server.Close()
	} else {
		// Shutdown has stopped new requests; wait for hijacked handlers too.
		handlersDone := make(chan struct{})
		go func() {
			handlers.Wait()
			close(handlersDone)
		}()
		select {
		case <-handlersDone:
		case <-drainCtx.Done():
			log.Printf("ingress: drain deadline reached with hijacked connections still open")
		}
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// newIngressServer serves cleartext HTTP/1.1 (including WebSocket upgrades)
// and, when h2c is true, h2c prior-knowledge on the same port, so native
// gRPC clients can connect.
func newIngressServer(addr string, handler http.Handler, h2c bool) *http.Server {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(h2c)
	return &http.Server{Addr: addr, Handler: handler, Protocols: protocols}
}

func newRedisClient(dsn string) (*redis.Client, error) {
	options, err := redis.ParseURL(dsn)
	if err != nil {
		return nil, err
	}
	return redis.NewClient(options), nil
}

func newActivityRecorder(ctx context.Context) (activity.Recorder, []proxy.Option) {
	if !flag.ActivityEnabled {
		return activity.Noop{}, nil
	}
	activityClient, err := newRedisClient(flag.ActivityRedisDSN)
	if err != nil {
		log.Panicf("Failed to create Redis client for activity: %v", err)
	}
	recorder, err := activity.NewRedisRecorder(ctx, activityClient, activity.RedisConfig{
		TTL:         time.Duration(flag.ActivityTTLSeconds) * time.Second,
		MinInterval: flag.ActivityMinInterval,
		Logger:      proxy.Logger,
	})
	if err != nil {
		log.Panicf("Invalid activity configuration: %v", err)
	}
	return recorder, []proxy.Option{proxy.WithActivityRecorder(recorder)}
}

func newWakeOption(ctx context.Context, fsbProvider *sandbox.FastSandboxProvider, activityWriter wake.ActivityWriter, kubeConfig *rest.Config) []proxy.Option {
	if !flag.WakeEnabled {
		return nil
	}
	if fsbProvider == nil {
		log.Panic("Wake-on-access requires a Fast Sandbox provider (set --provider-type=fast-sandbox or --fastpath-endpoint)")
	}
	policySource, err := idlepolicy.NewCRPolicySourceForConfig(ctx, kubeConfig)
	if err != nil {
		log.Panicf("Wake-on-access requires Kubernetes API access to read sandbox idle policies: %v", err)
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
		log.Panicf("Failed to create waker: %v", err)
	}
	if flag.WakeParkBudget <= time.Duration(flag.FastPathWaitTimeoutMillis)*time.Millisecond {
		log.Printf("wake-park-budget (%v) should exceed the FastPath wait timeout (%v) plus one GetSandbox RPC so at least one probe fits inside the budget",
			flag.WakeParkBudget, time.Duration(flag.FastPathWaitTimeoutMillis)*time.Millisecond)
	}
	return []proxy.Option{proxy.WithWaker(waker)}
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

func withLogger(ctx context.Context, logLevel string) context.Context {
	logger := slogger.MustNew(slogger.Config{Level: logLevel}).Named("opensandbox.ingress")
	wake.Logger = logger
	return proxy.WithLogger(ctx, logger)
}
