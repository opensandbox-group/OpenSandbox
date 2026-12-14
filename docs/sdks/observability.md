---
title: SDK Observability
description: Configure OpenTelemetry pool warmup traces and SDK sandbox creation latency metrics.
---

# SDK Observability

OpenSandbox SDKs provide two complementary client-side telemetry signals with independent controls:

| Signal | Purpose | Supported SDKs | Default | Export Path |
| --- | --- | --- | --- | --- |
| **[Pool Warmup Traces](#pool-warmup-tracing)** | Break down `SandboxPool` warmup latency across creation, readiness, preparation, renewal, and commit phases | Python, JavaScript/TypeScript, Kotlin/Java | **Off** (`enable_tracing=True` / `enableTracing: true`) | Your application's global OpenTelemetry `TracerProvider` |
| **[Creation Metrics](#creation-metrics)** | Measure end-to-end `Sandbox.create` latency and success rates by SDK language and version | All 5 SDKs | **On** (opt out via `disable_metrics` or `OPENSANDBOX_DISABLE_METRICS=1`) | Fire-and-forget `POST /v1/metrics/events` to the lifecycle server (exported when server `[otel]` is enabled) |

For server, controller, ingress, execd, and egress cluster telemetry, see the [Telemetry guide](/guides/telemetry).

## Pool warmup tracing

When running a [Client Pool](/guides/client-pool), enabling tracing emits one OpenTelemetry trace per background warmup task with child spans for each stage so you can pinpoint slow image pulls, health probes, custom preparers, or Redis commits. Tracing uses the OpenTelemetry API only (a zero-overhead no-op unless your application configures an OpenTelemetry SDK and exporter).

### 1. Configure OpenTelemetry and enable pool tracing

Register a global OpenTelemetry `TracerProvider` (and W3C `traceparent` propagator if you want spans correlated into the lifecycle server) at application startup, then enable tracing on `ConnectionConfig`:

::: code-group

```python [Python]
# pip install opentelemetry-sdk opentelemetry-exporter-otlp-proto-http
from opentelemetry import trace
from opentelemetry.exporter.otlp.proto.http.trace_exporter import OTLPSpanExporter
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import BatchSpanProcessor

from opensandbox.config import ConnectionConfig

provider = TracerProvider()
provider.add_span_processor(BatchSpanProcessor(OTLPSpanExporter()))
trace.set_tracer_provider(provider)

config = ConnectionConfig(domain="localhost:8080", enable_tracing=True)
# Pass `config` when constructing SandboxPoolAsync / SandboxPoolSync
```

```ts [JavaScript / TypeScript]
import { ConnectionConfig } from "@alibaba-group/opensandbox";

// Register your NodeTracerProvider with @opentelemetry/api before starting the pool
const config = new ConnectionConfig({
  domain: "localhost:8080",
  enableTracing: true,
});
```

```java [Kotlin / Java]
// Add io.opentelemetry:opentelemetry-sdk and opentelemetry-exporter-otlp
import com.alibaba.opensandbox.sandbox.config.ConnectionConfig;
import io.opentelemetry.api.GlobalOpenTelemetry;
import io.opentelemetry.api.trace.propagation.W3CTraceContextPropagator;
import io.opentelemetry.context.propagation.ContextPropagators;
import io.opentelemetry.exporter.otlp.trace.OtlpGrpcSpanExporter;
import io.opentelemetry.sdk.OpenTelemetrySdk;
import io.opentelemetry.sdk.trace.SdkTracerProvider;
import io.opentelemetry.sdk.trace.export.BatchSpanProcessor;

SdkTracerProvider tracerProvider = SdkTracerProvider.builder()
    .addSpanProcessor(BatchSpanProcessor.create(
        OtlpGrpcSpanExporter.builder().setEndpoint("http://otel-collector:4317").build()))
    .build();

GlobalOpenTelemetry.set(OpenTelemetrySdk.builder()
    .setTracerProvider(tracerProvider)
    .setPropagators(ContextPropagators.create(W3CTraceContextPropagator.getInstance()))
    .build());

ConnectionConfig config = ConnectionConfig.builder()
    .domain("localhost:8080")
    .enableTracing(true)
    .build();
```

:::

::: tip Sampling & Log Correlation
Use `parentbased_traceidratio` (for example `0.1`) on high-throughput pools to bound trace volume while keeping client and server spans aligned. On Kotlin/Java, active warmup spans also populate SLF4J MDC keys `trace_id` and `span_id` automatically.
:::

### 2. Warmup spans and attributes

Each warmup task emits a root `pool.warmup` span with up to six sibling phase spans:

| Span Name | Stage Measured |
|-----------|----------------|
| `pool.warmup` *(root)* | Full warmup lifecycle from queue submission to idle-buffer publication |
| `pool.warmup.create` | Control-plane `POST /v1/sandboxes` creation request |
| `pool.warmup.readiness` | Pre-prepare readiness checks (`warmupHealthCheck` or `execd` ping) across polling attempts |
| `pool.warmup.prepare` | User-defined `warmupSandboxPreparer` callback execution |
| `pool.warmup.post_prepare_readiness` | Optional post-prepare health check stage |
| `pool.warmup.renew` | Pre-commit TTL renewal request |
| `pool.warmup.commit` | State-store lock verification and idle-slot publication (e.g., Redis round-trip) |

Python and Kotlin/Java attach `pool.name`, `pool.owner`, `pool.run.generation`, `pool.leader.epoch`, `sandbox.id`, `sandbox.image`, `warmup.stage`, `warmup.result` (`success`, `failure`, `dropped`, `cancelled`), `warmup.reason`, `warmup.error.category`, and readiness attempt counters (`warmup.health.attempt_count`). JavaScript attaches the four `pool.*` attributes plus `warmup.result` and `warmup.error.type`.

### 3. Diagnosing bottlenecks

| Trace Symptom | Likely Bottleneck |
|---------------|-------------------|
| Delay between `pool.warmup` start and `pool.warmup.create` | Executor queue saturation — compare `warmupCreateQps` and `warmupConcurrency` against create duration |
| Long `pool.warmup.create` | Server-side provisioning delay (cold image pull or cluster scheduling) |
| Long `pool.warmup.readiness` with high `attempt_count` | Container/VM boot latency or slow custom health probe |
| Long `pool.warmup.prepare` | Heavy setup commands inside `warmupSandboxPreparer` (consider baking static files into an image/template) |
| Long `pool.warmup.commit` | Redis network latency or lock contention |

## Creation metrics

By default, standalone `Sandbox.create` calls across all five SDKs send a best-effort, fire-and-forget `POST /v1/metrics/events` event (`eventType: "sandbox.create"`, `createDurationMs`, `success`, and `User-Agent` SDK version) to the lifecycle server. Failures or timeouts on this background report are silently ignored and never affect `Sandbox.create` (Kotlin staged pool warmup omits this event because warmup decouples creation from readiness polling). When `[otel].enabled = true` on the server, events are aggregated into the `opensandbox.sandbox.create.duration` histogram.

### Disabling creation metrics

Opt out globally via environment variable in any language:

```bash
export OPENSANDBOX_DISABLE_METRICS=1
```

Or disable per client in `ConnectionConfig`:

::: code-group

```python [Python]
config = ConnectionConfig(disable_metrics=True)
```

```ts [JavaScript / TypeScript]
const config = new ConnectionConfig({ disableMetrics: true });
```

```kotlin [Kotlin / Java]
val config = ConnectionConfig.builder().disableMetrics(true).build()
```

```go [Go]
config := opensandbox.ConnectionConfig{DisableMetrics: true}
```

```csharp [C#]
var config = new ConnectionConfig(new ConnectionConfigOptions { DisableMetrics = true });
```

:::
