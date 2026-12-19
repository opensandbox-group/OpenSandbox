# Agentgateway Egress Example

Enforce centralized sandbox egress with [agentgateway](https://github.com/agentgateway/agentgateway) and OpenSandbox Egress Forward Mode ([OSEP-0030](../../oseps/0030-egress-upstream-proxy-forward-mode.md)) across Docker and Kubernetes.

> **Full documentation**: [docs/examples/agentgateway-egress.md](../../docs/examples/agentgateway-egress.md)

- `docker/` & `kubernetes/` + `main.py`: TLS SNI passthrough and HTTP `Host` routing walkthroughs.
- `dynamic-ca/`: Hermetic Docker verification (`./dynamic-ca/verify.sh`) for inner `dynamicCa` TLS termination, preserving `source.connectHeaders["opensandbox-sandbox-id"]`, and scoping `X-API-Key` injection by sandbox, host, method, and path.

> **Note:** The sample configurations under `docker/`, `kubernetes/`, and `dynamic-ca/` include demo credentials (`api_key`, `Proxy-Authorization` bearer tokens, and a demo upstream `X-API-Key`) for local walkthroughs. Replace them before exposing the server or gateway outside a local test environment.
