---
title: Code Interpreter Image Migration
description: Repository separation details and compatibility notes for the official opensandbox/code-interpreter container image.
---

# Code Interpreter Image Migration

Dockerfiles, Jupyter bootstrap scripts, and image release workflows for the official `opensandbox/code-interpreter` container image are maintained in a dedicated repository separate from the core OpenSandbox platform monorepo ([Issue #1764](https://github.com/opensandbox-group/OpenSandbox/issues/1764)):

- **Container image repository**: [opensandbox-group/sandbox-images](https://github.com/opensandbox-group/sandbox-images)
- **Platform, `execd`, & Code Interpreter SDKs**: Retained in [opensandbox-group/OpenSandbox](https://github.com/opensandbox-group/OpenSandbox)

## Backward Compatibility

This split is purely organizational — image coordinates, language selectors, and SDK APIs are unchanged:

| Aspect | Status |
|---|---|
| **Published registries** | Unchanged (`docker.io/opensandbox/code-interpreter`, `ghcr.io/opensandbox-group/opensandbox/code-interpreter`, and `sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/code-interpreter`) |
| **Entrypoint & language env vars** | Unchanged (`/opt/code-interpreter/code-interpreter.sh`; `PYTHON_VERSION`, `JAVA_VERSION`, `NODE_VERSION`, `GO_VERSION`) |
| **Code Interpreter SDKs** | Unchanged across Python, TypeScript/JavaScript, Kotlin/Java, Go, and C# |

### Per-Sandbox Jupyter Token Discovery

When `JUPYTER_TOKEN` is omitted, newer `code-interpreter` images generate a random per-sandbox token at startup in an owner-only (`0700`) `/tmp/opensandbox-jupyter.*/jpserver-*.json` runtime file, which current `execd` releases discover automatically. If pairing a newer `code-interpreter` image with an older `execd` binary that predates runtime token discovery, pass an explicit `JUPYTER_TOKEN` environment variable at sandbox creation.

### Cosign & Provenance Verification

- Legacy `code-interpreter` tags (`v1.1.0` and earlier) verify against the monorepo's historical `publish-components.yml` workflow identity ([Release Verification](/community/release-verification#verify-container-images)).
- Newer `code-interpreter` tags verify against the `release.yml` workflow identity in [opensandbox-group/sandbox-images](https://github.com/opensandbox-group/sandbox-images).
