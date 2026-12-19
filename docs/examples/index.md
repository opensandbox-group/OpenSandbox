---
title: Examples
description: Ready-to-run OpenSandbox examples covering coding agents, browser automation, remote desktops, Kubernetes runtimes, and persistent storage.
---

# Examples

Ready-to-run examples demonstrating SDK workflows, coding agents, browser/desktop environments, Kubernetes runtimes, and storage integrations. All runnable source code lives under [`examples/`](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples).

## Coding Agents

| Example | Description |
|---------|-------------|
| [Claude Code](/examples/claude-code) | Run `@anthropic-ai/claude-code` in headless and multi-turn resume modes |
| [Gemini CLI](/examples/gemini-cli) | Run `@google/gemini-cli` inside a sandbox |
| [Codex CLI](/examples/codex-cli) | Run `@openai/codex` (`codex exec`) with JSONL sessions and resume |
| [GitHub Copilot CLI](/examples/github-copilot-cli-sandbox) | Run GitHub Copilot CLI non-interactively (`copilot -sp`) |
| [Apply Model Patches](/examples/apply-patch) | Apply Codex-style contextual file patches using a custom sandbox image |
| [OpenCode](/examples/opencode) | Run the OpenCode CLI (`opencode run`) inside a sandbox |
| [Qwen Code](/examples/qwen-code) | Run Qwen Code CLI against an OpenAI-compatible endpoint |
| [Kimi CLI](/examples/kimi-cli) | Run Moonshot AI's Kimi Code CLI inside a sandbox |
| [LangGraph](/examples/langgraph) | State-machine agent workflow orchestrating sandbox tasks and retries |
| [Deep Agents](/examples/deep-agents) | LangChain Deep Agents backed by `langchain-sandbox-opensandbox` |
| [Google ADK](/examples/google-adk) | Google Agent Development Kit native `OpenSandboxEnvironment` toolset |
| [Microsoft Agent Framework](/examples/microsoft-agent-framework) | Microsoft Agent Framework functional workflow executing sandbox jobs |
| [OpenClaw](/examples/openclaw) | Host an OpenClaw Gateway inside a network-restricted sandbox |
| [DeerFlow](/examples/deer-flow) | Deep-research agent turns using DeerFlow's built-in `OpenSandboxProvider` |

## Browser & Desktop

| Example | Description |
|---------|-------------|
| [Chrome](/examples/chrome) | Chromium with VNC (`5901`) and remote DevTools (`9222`) |
| [Playwright](/examples/playwright) | Headless Chromium scraping and full-page screenshot capture |
| [Desktop](/examples/desktop) | XFCE Linux desktop accessible via native VNC and browser noVNC |
| [VS Code](/examples/vscode) | Browser-based `code-server` IDE running inside a sandbox |

## Core Usage

| Example | Description |
|---------|-------------|
| [Code Interpreter](/examples/code-interpreter) | Multi-language Jupyter execution via the Code Interpreter SDK (local & K8s Pool) |
| [Scheduled Client Pool](/examples/client-pool-schedule) | Time-of-day idle capacity scaling with Go `SandboxPool.Resize` |
| [BatchSandbox Pool Budget Replay](/examples/batchsandbox-pool-budget-replay) | Compare warm-capacity budgets against the same workload offline |
| [AIO Sandbox](/examples/aio-sandbox) | Run and connect to `agent-infra/sandbox` via custom port resolution |
| [Agent Sandbox](/examples/agent-sandbox) | Kubernetes `kubernetes-sigs/agent-sandbox` (`v1beta1`) workload provider |
| [Agentgateway Egress](/examples/agentgateway-egress) | Centralized outbound control with `agentgateway` and Egress Forward Mode |
| [AKS + Kata](/examples/aks-kata) | Azure AKS deployment combining Kata VMs, Ingress Secure Access, Egress, and Credential Vault |
| [ACK + PeerPods](/examples/ack-peerpods) | Confidential Containers Intel TDX PodVMs (`kata-remote`) on Alibaba Cloud ACK |
| [Windows](/examples/windows) | Windows 11 guest VM inside OpenSandbox via KVM/QEMU (`dockur/windows`) |
| [Harbor Evaluation](/examples/harbor-evaluation) | Run Harbor agent benchmarks with one isolated sandbox per trial |

## Storage

| Example | Description |
|---------|-------------|
| [Host Volume Mount](/examples/host-volume-mount) | Read-write, read-only, and `subPath` host directory bind mounts |
| [Docker PVC Volume](/examples/docker-pvc-volume-mount) | Share data across Docker sandboxes using named volumes (`pvc` model) |
| [Docker OSSFS Volume](/examples/docker-ossfs-volume-mount) | Mount Alibaba Cloud OSS buckets on demand via FUSE (`ossfs`) |
| [rclone Volume Mount](/examples/rclone-volume-mount) | Attach rclone-backed Docker volumes or Kubernetes CSI PVCs |
| [Kubernetes PVC](/examples/kubernetes-pvc-volume-mount) | Bring-your-own, server-provisioned persistent, and auto-cleaned ephemeral PVCs |

## General Setup

1. Start an OpenSandbox server locally (see [Quick Start](/getting-started/)).
2. Configure the server address and API key (`SANDBOX_DOMAIN` / `SANDBOX_API_KEY` for standalone Python scripts, or SDK-standard `OPEN_SANDBOX_DOMAIN` / `OPEN_SANDBOX_API_KEY` where noted).
3. Export any model-provider credentials required by the example and run its entry point from a repository checkout.
