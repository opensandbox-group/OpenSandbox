---
title: Single-Host Network (Docker)
description: How the Docker runtime multiplexes all sandbox ports over a single host-mapped port per sandbox using execd's built-in reverse proxy.
---

# Single-Host Network (Docker)

On Kubernetes, the [Ingress Gateway](/architecture/network/ingress) routes client traffic to ClusterIP sandbox Pods across nodes. On a single host, the **Docker runtime** (`[ingress] mode = "direct"`) achieves multi-sandbox port isolation without deploying a separate gateway by multiplexing every container port through `execd`'s built-in reverse proxy.

*(Note: The legacy lifecycle-server proxy path `/sandboxes/{id}/proxy/{port}` is deprecated; SDKs talk directly to the resolved sandbox endpoint.)*

![Single-host sandbox routing](../../public/images/single-host-network.svg)

## Single-Port Multiplexing Model

1. Inside every sandbox container, `execd` listens on port `44772` and serves a built-in HTTP/SSE/WebSocket reverse proxy under `/proxy/{port}`, forwarding requests to `127.0.0.1:{port}` inside the container's loopback interface.
2. In isolated network modes, the Docker runtime publishes **only one host port** per sandbox (mapped to `44772`, plus an optional direct port `8080` mapping when requested).
3. Calling `get_endpoint(port=X)` returns `{public_host}:{host_proxy_port}/proxy/{X}`. Clients preserve the `/proxy/{X}` path prefix, allowing dozens of sandboxes on one machine to run services on identical internal ports (Jupyter, VS Code, dev servers, VNC) with zero host-port collisions or firewall churn.

When the caller runs on the same host network and can route directly to Docker bridge IPs, passing `resolve_internal=True` returns the raw container `IP:port` instead.

## Docker Network Modes

| `[docker].network_mode` | Topology and Trade-Offs |
|---|---|
| **`bridge`** *(recommended for multi-sandbox & egress)* | Isolates each sandbox in its own network namespace behind single-port `/proxy/{port}` host mapping. **Required** when attaching an egress sidecar (`networkPolicy` or `forward` mode). |
| **`host`** | Shares the host's network stack directly (`get_endpoint` returns `{public_host}:{port}`). Lowest overhead, but lacks network isolation and causes port collisions if multiple sandboxes bind the same port. |
| **`pasta` / `slirp4netns`** *(rootless Podman)* | User-mode network namespace with no host-routable bridge IP. Reached exclusively through the published `execd` host proxy port (even when `resolve_internal=True` is requested). |
| **`none` / custom network** | Completely offline (`none`) or attached to an operator-managed Docker bridge network. |
