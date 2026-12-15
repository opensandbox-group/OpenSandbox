---
title: VS Code
description: Launch code-server (VS Code Web) inside an OpenSandbox container for browser-based IDE access.
---

# VS Code Example

Run `code-server` (VS Code Web, non-root `vscode` user with `/workspace`) inside OpenSandbox and expose its web IDE endpoint.

## 1. Pull or Build the VS Code Image

```shell
docker pull sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/vscode:latest
# Or build locally: cd examples/vscode && docker build -t opensandbox/vscode:latest .
```

## 2. Start the Local Server & Run

```shell
uv pip install opensandbox-server opensandbox
opensandbox-server init-config ~/.sandbox.toml --example docker
opensandbox-server
```

In another terminal:

```shell
uv run python examples/vscode/main.py
```

The script launches `code-server` inside the sandbox and prints the resolved browser URL.

![VS Code screenshot shell](../public/images/vscode-screenshot-shell.jpg) ![VS Code screenshot vscode](../public/images/vscode-screenshot-vscode.jpg)

## References

- [code-server Repository](https://github.com/coder/code-server)
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/vscode)
