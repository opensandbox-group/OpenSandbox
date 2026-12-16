---
title: Harbor Evaluation
description: Run Harbor agent benchmark evaluations on OpenSandbox with one isolated sandbox provisioned per trial.
---

# Harbor Evaluation Example

Run [Harbor](https://github.com/harbor-framework/harbor) agent evaluations backed by OpenSandbox (`harbor[opensandbox]`). Harbor provisions a dedicated OpenSandbox container for each trial, runs the agent and task verifier, collects `/logs/artifacts` and `reward.txt`, and destroys the sandbox.

## 1. Start the Local Server & Install Harbor

```shell
uv pip install opensandbox-server
opensandbox-server init-config ~/.sandbox.toml --example docker
opensandbox-server
```

Install Harbor with the `opensandbox` extra (from PyPI once released, or directly from Harbor's Git repository):

```shell
uv pip install "harbor[opensandbox] @ git+https://github.com/harbor-framework/harbor"
```

## 2. Run the Evaluation

```shell
export OPENSANDBOX_DOMAIN="localhost:8080"
export OPENSANDBOX_API_KEY="" # set when server authentication is enabled

cd examples/harbor-evaluation
harbor run -c config.yaml
```

The bundled offline sample task (`hello-opensandbox`) runs the reference `oracle` agent in `ubuntu:24.04` and writes trial logs, `ctrf.json`, and `reward = 1.0` under `jobs/opensandbox/<job-id>/<trial-id>/`.

### Running custom tasks and real agents

```shell
# Evaluate an external Harbor registry task or local task directory
harbor run -c config.yaml --task <org>/<task>@latest
harbor run -c config.yaml --path /path/to/task

# Evaluate a real coding agent and model
harbor run -c config.yaml -a claude-code -m "anthropic/claude-sonnet-4-5"
```

## OpenSandbox Backend Notes

- **Prebuilt images required**: Tasks must declare `[environment].docker_image` in `task.toml` (single-container tasks only; `docker-compose.yaml` tasks and on-the-fly Dockerfile builds are not supported).
- **Resource mapping**: `cpus`, `memory_mb`, and `gpus` / `gpu_types` map to sandbox `resourceLimits` (`storage_mb` is ignored). Set `[environment].workdir` explicitly so agent and verifier paths align.

## References

- [Harbor Repository](https://github.com/harbor-framework/harbor)
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/harbor-evaluation)
