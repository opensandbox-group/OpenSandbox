---
title: Ingress HTTP Connection Pool
description: Tune upstream idle HTTP connection pools on Ingress Gateway replicas for high-concurrency short-request workloads.
---

# Ingress HTTP Connection Pool

Each `opensandbox-ingress-gateway` replica shares one upstream HTTP connection pool across proxied sandbox HTTP, SSE, and gRPC requests (WebSocket upgrades use a separate transport). By default, each replica retains up to **1024** total idle connections and up to **128** per upstream sandbox endpoint for **90s**.

When each gateway replica frequently polls more distinct sandbox endpoints than `maxIdleConns`, idle connections are evicted and re-dialed — increasing upstream connect latency, `TIME_WAIT` sockets, and node `conntrack` table usage. Size the pool according to the **active distinct upstreams and per-upstream concurrency handled by each gateway replica** (remember that larger pools consume more file descriptors and memory per replica, and idle timeouts never cut active in-flight SSE streams).

## Helm and Flag Configuration

Configure `gateway.httpConnectionPool` on the standalone `ingress-gateway` chart (or nest under `ingress-gateway.gateway.httpConnectionPool` in the `opensandbox` umbrella chart):

```yaml
gateway:
  httpConnectionPool:
    maxIdleConns: 2048
    maxIdleConnsPerHost: 4
    idleConnTimeout: "90s"
```

| Helm Value (`gateway.httpConnectionPool.*`) | CLI Flag | Default | Zero (`0` / `"0s"`) Behavior |
|---|---|---|---|
| `maxIdleConns` | `--http-max-idle-conns` | `1024` | Unlimited total idle connections |
| `maxIdleConnsPerHost` | `--http-max-idle-conns-per-host` | `128` | Uses Go `net/http` default (`2` per host) |
| `idleConnTimeout` | `--http-idle-conn-timeout` | `"90s"` | No idle expiration (Go duration syntax, e.g., `"30s"`, `"2m"`) |

Negative values fail gateway startup.

## Verify Connection Reuse

Compare the rate of new upstream TCP dials (`ingress.upstream.connect.duration` count) against total HTTP requests (`ingress.http.request.count{proxy_type="http"}`) before and after tuning, alongside replica open file descriptors, `TIME_WAIT` sockets, and node `conntrack` utilization. See [Ingress Architecture](/architecture/network/ingress) and [Telemetry](/guides/telemetry#ingress-gateway).
