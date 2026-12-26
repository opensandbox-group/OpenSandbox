---
title: Implementation Compatibility
description: Contract boundaries, SDK endpoint expectations, and backend-dependent capabilities for custom OpenSandbox runtimes and workload services.
---

# Implementation Compatibility

OpenSandbox decouples **control-plane lifecycle orchestration**, **in-sandbox `execd` execution**, **outbound `egress` controls**, and **custom workload services**. Use this guide when building an alternative runtime backend or integrating an image that exposes its own HTTP/WebSocket API.

## Contract Boundaries

Pin the exact [`specs/`](/api/) revision and SDK version you target — implementing one OpenAPI file does not automatically satisfy every high-level SDK method:

| Contract | Scope and Replacement Boundary |
| --- | --- |
| [`sandbox-lifecycle.yml`](https://github.com/opensandbox-group/OpenSandbox/blob/main/specs/sandbox-lifecycle.yml) | **Control plane**: sandbox lifecycle, endpoint resolution, snapshots, templates, and server-routed policy/vault APIs. Does **not** execute commands or read files inside sandboxes. |
| [`diagnostic-api.yml`](https://github.com/opensandbox-group/OpenSandbox/blob/main/specs/diagnostic-api.yml) | **Control-plane troubleshooting**: optional backend context, container logs, and runtime event descriptors. |
| [`execd-api.yaml`](https://github.com/opensandbox-group/OpenSandbox/blob/main/specs/execd-api.yaml) | **In-sandbox data plane**: `/ping`, commands, sessions, files, Jupyter code contexts, isolated sessions, and metrics. An alternative implementation need not run the Go `execd` binary, provided it matches wire schemas, auth headers, and SSE completion semantics. *(Note: `/pty` WebSocket terminals and `/v1/filesystem/{uid}/{gid}/*` are reference `execd` extensions outside `execd-api.yaml`.)* |
| [`egress-api.yaml`](https://github.com/opensandbox-group/OpenSandbox/blob/main/specs/egress-api.yaml) | **Outbound policy & Credential Vault**: sidecar `/policy` and `/credential-vault` routes (or control-plane equivalents for template-backed sandboxes). |

## Custom Workload APIs vs. `execd`

`GET /v1/sandboxes/{sandboxId}/endpoints/{port}` resolves HTTP/SSE/WebSocket routing and access headers for **any** listening HTTP port inside the sandbox — it does not impose `execd` schemas on that port or provide an arbitrary raw TCP/UDP tunnel.

For example, in the [AIO Sandbox example](/examples/aio-sandbox), OpenSandbox manages container creation and resolves port `8080`, while `AioSandboxClient` talks directly to the image's own browser/shell API using the resolved URL and headers.

## Pause optimization

`POST /v1/sandboxes/{sandboxId}/pause` accepts an optional JSON body `{"optimize": true}` requesting best-effort pre-pause memory reclamation for that single pause call. Omit the body or pass `{}`, `{"optimize": false}`, or `{"optimize": null}` for standard pause behavior; non-boolean values return `400 Bad Request`. Fast Sandbox forwards `optimize: true` to FastPath/Fastlet (and legacy templates or VMs without Free Page Reporting degrade gracefully); Docker and Kubernetes backends accept `optimize: true` and perform a standard pause as a no-op.

## Resume timeout

`POST /v1/sandboxes/{sandboxId}/resume` accepts an optional JSON body with a `timeout` in seconds on runtimes that support setting a new lifetime during resume. For example, `{"timeout": 3600}` requests a one-hour lifetime starting when the sandbox resumes. Omit the body or leave `timeout` unset or null to use the runtime's resume defaults. On Create, omitting `timeout` or setting it to null requests a sandbox without automatic expiration. Resume accepts positive seconds and uses the runtime's resume-specific limits. The Create limits do not automatically apply. Fast Sandbox accepts an explicit lifetime with a FastPath controller that supports resume deadlines. Docker and Kubernetes BatchSandbox return `400 Bad Request` before resuming if a lifetime is supplied.

## High-Level SDK Startup Assumptions

When using the high-level `Sandbox` SDK wrappers (rather than calling `LifecycleClient` directly), SDK constructors eagerly resolve data-plane endpoints before running readiness checks — even if you pass a custom `health_check` or `skip_health_check=True`:

| SDK Entry Point | Endpoints Resolved at Initialization |
| --- | --- |
| `create()` (image or snapshot) | Resolves `execd` port `44772` and egress port `18080` |
| `create_from_template()` | Resolves `execd` port `44772` (routes policy/vault via lifecycle API) |
| `connect()` / `resume()` | Resolves `44772`; inspects `OPEN-SANDBOX-ORIGIN` (`template` uses lifecycle policy/vault; other origins also resolve `18080`) |

If your backend or image only exposes a custom application port and does not provide port `44772`, use `SandboxManager` / low-level `LifecycleClient` for lifecycle + `get_endpoint(port)` rather than the `execd`-coupled `Sandbox` wrapper.

## Backend-Dependent Capabilities

OpenSandbox does not use a single global capability-negotiation endpoint; unsupported features must fail explicitly with actionable HTTP errors rather than silent no-ops:

| Feature | Availability Boundary |
| --- | --- |
| **Pause/resume & snapshots** | Depends on runtime and storage setup (e.g., Kubernetes rootfs snapshots reject `gVisor`; `rootfsOnly` mode requires Fast Sandbox; Fast Sandbox `full` snapshots reject sandboxes with attached `volumes`). Unsupported runtimes fail preflight (`409` / `501`). |
| **Persistent volumes (`volumes`)** | Docker and non-pooled Kubernetes container providers support `host`, `pvc`, and `ossfs` (rejected with `extensions.poolRef`). Fast Sandbox experimentally supports [`Volume.pvc`](/guides/fast-sandbox-volumes) (`ReadWriteOnce` and `ReadOnlyMany` `virtio-blk` volumes on volume-enabled Firecracker pools with VirtIO-PCI templates or `rootfsOnly` snapshots; `host`, `ossfs`, `ReadWriteMany`, and `full` snapshot restores with `volumes` return `400`; configuration and API semantics may change). |
| **Templates (`/v1/templates`)** | Requires Kubernetes with Fast Sandbox enabled; Docker servers return `501 Not Implemented`. |
| **Egress policy & Credential Vault** | Requires `[egress]` configuration (`bridge` on Docker, non-pooled or pre-wired Pool on Kubernetes, or Fastlet egress on Fast Sandbox). |
| **Jupyter code execution (`/code`)** | Requires Jupyter and language kernels installed in the sandbox image (such as the official `code-interpreter` image). |
| **Isolated sessions (`/v1/isolated`)** | Requires Linux namespace/bubblewrap support inside the sandbox; probe `GET /v1/isolated/capabilities` at runtime (`503 NOT_SUPPORTED` when unavailable). |
