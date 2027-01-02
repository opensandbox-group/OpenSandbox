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

package flag

import (
	"errors"
	"flag"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/alibaba/opensandbox/ingress/pkg/wake"
)

// deprecatedNamespace is kept so old command lines with --namespace still parse.
// Ingress watches sandbox resources across all namespaces.
var deprecatedNamespace string

func InitFlags() {
	ClientConfig.InitFlags(flag.CommandLine)

	// Core server options.
	flag.StringVar(&LogLevel, "log-level", "info", "Server log level")
	flag.IntVar(&Port, "port", 28888, "Server listening port")
	flag.StringVar(&deprecatedNamespace, "namespace", "opensandbox", "Deprecated compatibility flag (ingress now watches sandbox resources across all namespaces)")
	flag.StringVar(&ProviderType, "provider-type", "batchsandbox", "The sandbox provider type (batchsandbox, agent-sandbox, openkruise-agents, fast-sandbox)")
	flag.StringVar(&Mode, "mode", "header", "The sandbox service discovery mode")
	flag.BoolVar(&H2CEnabled, "h2c-enabled", false, "Accept cleartext HTTP/2 (h2c prior knowledge) alongside HTTP/1.1 on the listener port, for native gRPC")
	flag.DurationVar(&ShutdownTimeout, "shutdown-timeout", 45*time.Second, "Maximum time to drain active HTTP and WebSocket connections during graceful shutdown")

	// HTTP upstream connection pooling.
	flag.IntVar(&HTTPMaxIdleConns, "http-max-idle-conns", 1024, "Maximum idle upstream HTTP connections across all hosts per ingress replica (0 = no limit)")
	flag.IntVar(&HTTPMaxIdleConnsPerHost, "http-max-idle-conns-per-host", 128, "Maximum idle upstream HTTP connections per host (0 = Go default of 2)")
	flag.DurationVar(&HTTPIdleConnTimeout, "http-idle-conn-timeout", 90*time.Second, "Maximum time an upstream HTTP connection remains idle (0 = no idle timeout)")

	// Renew-intent publishing.
	flag.BoolVar(&RenewIntentEnabled, "renew-intent-enabled", false, "Enable publishing renew-intent events to Redis")
	flag.StringVar(&RenewIntentRedisDSN, "renew-intent-redis-dsn", "redis://127.0.0.1:6379/0", "Redis DSN for renew-intent queue")
	flag.StringVar(&RenewIntentQueueKey, "renew-intent-queue-key", "opensandbox:renew:intent", "Redis List key for renew-intent payloads")
	flag.IntVar(&RenewIntentQueueMaxLen, "renew-intent-queue-max-len", 0, "Max renew-intent queue length (0 = no cap)")
	flag.IntVar(&RenewIntentMinIntervalSec, "renew-intent-min-interval", 60, "Min seconds between publishing intents for the same sandbox (client-side throttle)")

	// Activity tracking and wake-on-access (OSEP-0024).
	flag.BoolVar(&ActivityEnabled, "activity-enabled", false, "Enable recording per-sandbox activity observations in Redis")
	flag.StringVar(&ActivityRedisDSN, "activity-redis-dsn", "redis://127.0.0.1:6379/0", "Redis DSN for activity keys")
	flag.DurationVar(&ActivityMinInterval, "activity-min-interval", 5*time.Second, "Min interval between activity writes for the same sandbox (per-replica write coalescing; N replicas produce at most N writes per sandbox per interval)")
	flag.IntVar(&ActivityTTLSeconds, "activity-ttl-seconds", 1800, "TTL for activity keys; must match the server's activity_ttl_seconds and stay >= the largest accepted idle threshold")
	flag.BoolVar(&WakeEnabled, "wake-enabled", false, "Enable wake-on-access: park requests routed to paused fast sandboxes while they resume")
	flag.DurationVar(&WakeParkBudget, "wake-park-budget", wake.DefaultParkBudget, "Shared wait budget per wake flight; must exceed FastPath wait timeout plus one GetSandbox RPC")
	flag.IntVar(&WakeParkMax, "wake-park-max", wake.DefaultParkMax, "Parking lot capacity: max concurrently parked requests per replica")
	flag.IntVar(&WakeRestoreMax, "wake-restore-max", wake.DefaultRestoreMax, "Max concurrent resume flights per replica, held until terminal outcome (must be <= --wake-park-max)")
	flag.DurationVar(&WakeMaxFlightLifetime, "wake-max-flight-lifetime", wake.DefaultFlightLifetime, "Max wake flight lifetime; expiry releases its permit but does not cancel server-side resume (must exceed --wake-park-budget)")
	flag.DurationVar(&WakeRetryInterval, "wake-retry-interval", wake.DefaultRetryInterval, "First readiness-poll interval of a wake flight")
	flag.Float64Var(&WakeRetryFactor, "wake-retry-factor", wake.DefaultRetryFactor, "Exponential growth factor of the wake poll interval")
	flag.Float64Var(&WakeRetryJitter, "wake-retry-jitter", wake.DefaultRetryJitter, "Relative jitter applied to the wake poll interval")

	// Secure access (stateless static tokens, signed routes) and FastPath (Fast Sandbox) routing.
	flag.StringVar(&SecureAccessKeys, "secure-access-keys", "", "Verification keys for signed ingress routes, stateless Kubernetes Pod/Fast Sandbox secureAccess static tokens, and Fast Sandbox route scopes: a=base64,b=base64 (comma-separated; key_id is 1 char [0-9a-z])")
	flag.StringVar(&FastPathEndpoint, "fastpath-endpoint", "", "FastPath v2 gRPC endpoint; a non-empty value enables Fast Sandbox routing")
	FastSandboxNamespace = ""
	namespaceSet := false
	flag.Func("fast-sandbox-namespace", "Restrict Fast Sandbox routes to one namespace and enable unsigned wildcard routing in header mode (requires external access control)", func(value string) error {
		if namespaceSet {
			return errors.New("--fast-sandbox-namespace may only be specified once")
		}
		if errs := validation.IsDNS1123Label(value); len(errs) != 0 {
			return fmt.Errorf("--fast-sandbox-namespace must be one Kubernetes namespace: %s", strings.Join(errs, "; "))
		}
		FastSandboxNamespace = value
		namespaceSet = true
		return nil
	})
	flag.BoolVar(&FastPathAuthEnabled, "fastpath-auth-enabled", false, "Enable FastPath caller authentication over TLS")
	flag.StringVar(&FastPathTLSCAFile, "fastpath-tls-ca-file", "", "FastPath serving CA bundle; empty uses system roots")
	flag.StringVar(&FastPathTLSServerName, "fastpath-tls-server-name", "", "Expected FastPath certificate DNS identity")
	flag.StringVar(&FastPathAccessMode, "fastpath-access-mode", "direct-fastlet-proxy", "FastPath Fast Sandbox data-plane mode: central-proxy or direct-fastlet-proxy")
	flag.IntVar(&FastPathWaitTimeoutMillis, "fastpath-wait-timeout-millis", 2000, "FastPath ResolveEndpoint RPC timeout for one ingress request")

	// Network-readiness shadow assessment.
	flag.DurationVar(&NetworkReadinessShadowWindow, "network-readiness-shadow-window", time.Minute, "Shadow connectivity assessment window")
	flag.IntVar(&NetworkReadinessShadowMaxTargets, "network-readiness-shadow-max-targets", 1024, "Maximum distinct upstream targets retained per shadow window")
	flag.Uint64Var(&NetworkReadinessShadowMinAttempts, "network-readiness-shadow-min-attempts", 20, "Minimum connection attempts required for a shadow assessment")
	flag.IntVar(&NetworkReadinessShadowMinTargets, "network-readiness-shadow-min-targets", 5, "Minimum distinct upstream targets required for a shadow assessment")
	flag.IntVar(&NetworkReadinessShadowMinSignalTargets, "network-readiness-shadow-min-signal-targets", 2, "Minimum distinct upstream targets with timeout or unreachable results required for a degraded shadow assessment")
	flag.Float64Var(&NetworkReadinessShadowDegradedFailureRatio, "network-readiness-shadow-failure-ratio", 0.2, "Timeout or unreachable ratio reported as degraded in shadow mode")

	flag.Parse()
}
