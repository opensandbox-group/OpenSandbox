---
title: Code Interpreter
description: Execute stateful Python, Java, Go, and TypeScript code using the OpenSandbox Code Interpreter SDK locally or from a Kubernetes Pool.
---

# Code Interpreter Example

Execute stateful multi-language code (Python, Java, Go, TypeScript) inside the official [`opensandbox/code-interpreter`](https://github.com/opensandbox-group/sandbox-images) image using `opensandbox-code-interpreter`.

## Option A: Local Docker Runtime

### 1. Pull Image & Start Server

```shell
# Also available on Docker Hub as opensandbox/code-interpreter:v1.1.0
docker pull sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/code-interpreter:v1.1.0

uv pip install opensandbox-server
opensandbox-server init-config ~/.sandbox.toml --example docker
opensandbox-server
```

### 2. Run Multi-Language Execution

```shell
uv pip install opensandbox opensandbox-code-interpreter
uv run python examples/code-interpreter/main.py
```

The script provisions a sandbox, creates language execution contexts via `CodeInterpreter`, runs Python, Java, Go, and TypeScript snippets, prints `stdout` and return values, and destroys the sandbox in a `finally` block.

## Option B: Pre-Warmed Kubernetes `Pool`

For sub-second allocation on Kubernetes, deploy a `Pool` whose warm pods stage `task-executor` (`:5758`) and `execd` (`/opt/opensandbox/`):

```yaml
apiVersion: sandbox.opensandbox.io/v1alpha1
kind: Pool
metadata:
  name: pool-sample
  namespace: opensandbox
spec:
  capacitySpec:
    bufferMin: 1
    bufferMax: 3
    poolMin: 0
    poolMax: 5
  template:
    spec:
      volumes:
        - name: sandbox-storage
          emptyDir: {}
        - name: opensandbox-bin
          emptyDir: {}
      initContainers:
        - name: task-executor-installer
          image: opensandbox/task-executor:release-1.3.0
          command: ["/bin/sh", "-c"]
          args: ["cp /workspace/server /opt/opensandbox/task-executor && chmod +x /opt/opensandbox/task-executor"]
          volumeMounts:
            - name: opensandbox-bin
              mountPath: /opt/opensandbox
        - name: execd-installer
          image: opensandbox/execd:release-1.3.0
          command: ["/bin/sh", "-c"]
          args: ["cp ./execd ./bootstrap.sh /opt/opensandbox/ && chmod +x /opt/opensandbox/execd /opt/opensandbox/bootstrap.sh"]
          volumeMounts:
            - name: opensandbox-bin
              mountPath: /opt/opensandbox
      containers:
        - name: sandbox
          image: sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/code-interpreter:v1.1.0
          command: ["/opt/opensandbox/task-executor", "-listen-addr=0.0.0.0:5758", "-log-dir=/tmp"]
          env:
            - name: EXECD
              value: /opt/opensandbox/execd
            - name: EXECD_ENVS
              value: /opt/opensandbox/.env
          volumeMounts:
            - name: sandbox-storage
              mountPath: /var/lib/sandbox
            - name: opensandbox-bin
              mountPath: /opt/opensandbox
```

Because pooled Pods are pre-created, per-request `entrypoint` and `env` values are dispatched at claim time via `BatchSandbox.spec.taskTemplate` to `task-executor` (`:5758`), which launches `/opt/opensandbox/bootstrap.sh`. Run the pooled client example against your Kubernetes OpenSandbox server:

```shell
uv run python examples/code-interpreter/main_use_pool.py
```

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `SANDBOX_DOMAIN` | `localhost:8080` | OpenSandbox server address |
| `SANDBOX_API_KEY` | *(optional)* | Server API key when authentication is enabled |
| `SANDBOX_IMAGE` | `sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/code-interpreter:v1.1.0` | Code Interpreter image (non-pooled example) |

## References

- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/code-interpreter)
- [Code Interpreter Image Repository](https://github.com/opensandbox-group/sandbox-images)
