---
title: Chrome
description: Run Chromium with VNC and remote DevTools debugging inside OpenSandbox.
---

# Chrome Browser Example

Run Chromium inside OpenSandbox with a VNC display (`Xtigervnc :1`, port `5901`) and Chrome DevTools Protocol remote debugging (`9222`).

## 1. Pull or Build the Chrome Image

```shell
docker pull opensandbox/chrome:latest
# ACR mirror: docker pull sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/chrome:latest
# Or build locally: cd examples/chrome && docker build -t opensandbox/chrome .
```

## 2. Start the Local Server & Run

```shell
uv pip install opensandbox-server opensandbox
opensandbox-server init-config ~/.sandbox.toml --example docker
opensandbox-server
```

In another terminal:

```shell
uv run python examples/chrome/main.py
```

The script boots `opensandbox/chrome:latest` and resolves the host-mapped endpoints for `execd` (`44772`), VNC (`5901`), and DevTools (`9222/json`), which you can attach to from a VNC viewer, Puppeteer/CDP client, or [`chrome-devtools-mcp`](https://github.com/ChromeDevTools/chrome-devtools-mcp).

## References

- [chrome-devtools-mcp](https://github.com/ChromeDevTools/chrome-devtools-mcp)
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/chrome)
