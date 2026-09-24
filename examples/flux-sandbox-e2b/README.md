# Flux-sandbox E2B Example

Create an E2B-mode sandbox, run commands, and move files in and out of it.

A sandbox running under the `flux` runtime in E2B mode exposes **envd** on port 49983,
which speaks Connect RPC rather than the REST contract the SDK's `commands` / `files`
APIs target. This example uses the OpenSandbox SDK for the control plane (create,
endpoint resolution, destroy) and talks to envd directly for the data plane, using
only the standard library.

> **Full documentation**: [docs/examples/flux-sandbox-e2b.md](../../docs/examples/flux-sandbox-e2b.md)
