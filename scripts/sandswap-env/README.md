# Sandswap environment checks

End-to-end verification for the `sandswap` runtime ([guide](../../docs/guides/sandswap.md), [OSEP-0037](../../oseps/0037-sandswap-runtime-support.md)). It needs a running Sandswap deployment, a lifecycle server configured with `runtime.type = "sandswap"`, and the `sandswap-adapter` next to it.

## Verify through the Python SDK

`verify.py` drives only the public SDK: create, foreground and background commands, files, the explicit pause refusal, list/metadata/renew and kill, printing the wall time of each step.

```bash
python -m venv .venv && . .venv/bin/activate
pip install -e sdks/sandbox/python

export OPENSANDBOX_API_KEY=<server api key>
export OPENSANDBOX_DOMAIN=127.0.0.1:8080          # lifecycle server host:port
export SANDSWAP_IMAGE=python:3.12                  # an image mapped in [sandswap].template_map
export SANDSWAP_CPU=2 SANDSWAP_MEMORY=256Mi        # must fit the sandlot pool spec
python scripts/sandswap-env/verify.py
```

The run passes when every step prints its result and the last line is `OK: sandswap runtime passed every step through the Python SDK`.

::: warning Resource limits select the VM
Sandswap schedules a sandbox onto a pooled VM whose spec must satisfy `resourceLimits`; a request that fits no pooled spec still creates the sandbox but every command answers `503 NO_AVAILABLE_SANDBOX`. Match `SANDSWAP_CPU`/`SANDSWAP_MEMORY` to the `specs:` and `pool:` entries of your `sandlot.yaml`.
:::
