---
title: Desktop (VNC)
description: Launch an XFCE Linux desktop with Xvfb, x11vnc, and browser noVNC inside OpenSandbox.
---

# Desktop (VNC) Example

Launch a full Linux desktop (`Xvfb` + `XFCE` + `x11vnc` + `noVNC`) inside OpenSandbox, accessible from both native VNC clients and web browsers.

## 1. Pull or Build the Desktop Image

```shell
docker pull opensandbox/desktop:latest
# Or build locally: cd examples/desktop && docker build -t opensandbox/desktop:latest .
```

## 2. Start the Local Server & Run

```shell
uv pip install opensandbox-server opensandbox
opensandbox-server init-config ~/.sandbox.toml --example docker
opensandbox-server
```

In a second terminal:

```shell
uv run python examples/desktop/main.py
```

The script boots the XFCE desktop stack and prints both the native VNC endpoint (password: `VNC_PASSWORD`, default `opensandbox`) and the browser `noVNC` `/vnc.html?...` URL (kept alive for 5 minutes or until `Ctrl+C`).

![Desktop shell](../public/images/desktop-screenshot-shell.jpg) ![noVNC connect](../public/images/desktop-screenshot-connect.jpg) ![noVNC password](../public/images/desktop-screenshot-password.jpg) ![Desktop UI](../public/images/desktop-screenshot-desktop.jpg)

## Embedding noVNC over HTTPS

Browsers block `http://` iframes and `ws://` sockets inside `https://` pages. For production HTTPS deployments, deploy on Kubernetes behind the [Ingress Gateway](/architecture/network/ingress) with an L7 TLS terminator forwarding HTTP/1.1 WebSocket upgrades (see [Fronting ingress with TLS](/architecture/network/ingress#fronting-ingress-with-tls)) so both the `noVNC` page and its WebSocket share the same HTTPS origin.

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `SANDBOX_DOMAIN` | `localhost:8080` | OpenSandbox server address |
| `SANDBOX_PROTOCOL` | `http` | `http` or `https` |
| `SANDBOX_API_KEY` / `OPEN_SANDBOX_API_KEY` | *(optional)* | Server API key when authentication is enabled |
| `SANDBOX_IMAGE` | `opensandbox/desktop:latest` | Desktop container image |
| `VNC_PASSWORD` | `opensandbox` | VNC session password |

## References

- [noVNC](https://github.com/novnc/noVNC) / [x11vnc](https://github.com/LibVNC/x11vnc)
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/desktop)
