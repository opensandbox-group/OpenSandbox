---
title: Agent Sandbox
description: Run OpenSandbox on Kubernetes using the kubernetes-sigs/agent-sandbox (v1beta1) workload provider.
---

# Agent Sandbox (`kubernetes-sigs/agent-sandbox`) Example

Run sandboxes on Kubernetes backed by [`kubernetes-sigs/agent-sandbox`](https://github.com/kubernetes-sigs/agent-sandbox) (`agents.x-k8s.io/v1beta1`, controller `>= v0.5.0`) instead of the default `BatchSandbox` CRD.

## Prerequisites

- Kubernetes cluster with `agent-sandbox >= v0.5.0` CRDs and controller installed (`agents.x-k8s.io/v1beta1`; `v1alpha1` is not supported).
- Custom `agent-sandbox` YAML templates (if configured via `[agent_sandbox].template_file`) must use `apiVersion: agents.x-k8s.io/v1beta1` without `spec.replicas`; the server automatically sets `spec.operatingMode: Running` and `spec.service: true` (required for Ingress Gateway routing via `status.serviceFQDN`).

## 1. Configure & Start `opensandbox-server`

```shell
uv pip install opensandbox-server
opensandbox-server init-config ~/.sandbox.toml --example k8s
```

Set `workload_provider = "agent-sandbox"` in `~/.sandbox.toml`:

```toml
[runtime]
type = "kubernetes"
execd_image = "opensandbox/execd:release-1.3.0"

[kubernetes]
namespace = "default"
workload_provider = "agent-sandbox"

[agent_sandbox]
shutdown_policy = "Delete"
```

```shell
opensandbox-server
```

## 2. Run the Example

```shell
uv pip install opensandbox
uv run python examples/agent-sandbox/main.py
# → command output: hello world
```

## Pause & Resume Semantics on `agent-sandbox`

`pause()` and `resume()` patch `Sandbox.spec.operatingMode` between `Suspended` and `Running` (terminating the Pod on pause and recreating it from the original image on resume):

| State Aspect | Preserved Across Pause / Resume? |
|---|---|
| `sandboxId`, metadata, and mounted **PVC** data | **Yes** |
| Running processes, RAM, and non-PVC container rootfs writes | **No** (Pod is recreated from the base image) |

## References

- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/agent-sandbox)
