---
title: Windows Sandbox
description: Run KVM/QEMU-backed Windows guests on Docker and Kubernetes BatchSandbox through the OpenSandbox lifecycle API.
---

# Windows Sandbox

OpenSandbox runs Windows guests inside KVM/QEMU-enabled Linux containers (based on [`dockur/windows`](https://github.com/dockur/windows)) when a sandbox specifies `platform: {"os": "windows", "arch": "amd64"}`. The Lifecycle Server automatically wires `/dev/kvm`, `/dev/net/tun`, guest resource sizing, `execd`, and port forwarding so you can manage Windows instances through the standard SDKs and Lifecycle API.

## Backend Support and Prerequisites

| Backend / Feature | Supported | Notes |
|---|---|---|
| **Docker** | Yes | Linux host must expose `/dev/kvm` and `/dev/net/tun`. |
| **Kubernetes (`BatchSandbox`)** | Yes | Worker nodes must expose `/dev/kvm` and `/dev/net/tun` (Server adds `2 GiB` container memory overhead for QEMU). |
| **Fast Sandbox / `agent-sandbox`** | No (`400 Bad Request`) | Rejected at creation time. |
| **[Egress Forward Mode](/guides/egress-forward-mode) / [Scan Quarantine](/guides/scan-detection)** | No (`400 Bad Request`) | Incompatible with the Windows profile. |

### Resource and port rules

- **Minimum `resourceLimits`**: `cpu >= 2`, `memory >= 4G`, and `disk >= 64G` (requests below these minimums fail with `INVALID_PARAMETER`). The server translates `resourceLimits` into `CPU_CORES`, `RAM_SIZE`, and `DISK_SIZE` automatically — do not set those three environment variables manually.
- **Default exposed ports**: `44772` (`execd`), `8080`, `3389/tcp` & `3389/udp` (RDP), and `8006/tcp` (web VNC viewer), merged with any extra ports declared in `env["USER_PORTS"]`.
- **Host storage allowlist**: Any `Host` volume bind (`/storage` for persistent Windows disk or `/boot.iso` for a local install ISO) must reside under a prefix listed in `[storage].allowed_host_paths` on the server.

## Create and Connect to a Windows Sandbox

Windows first-boot installation takes several minutes unless you reuse a populated `/storage` directory or local `/boot.iso` image. Raise `ready_timeout` accordingly:

::: code-group

```python [Python]
from datetime import timedelta
from opensandbox import SandboxSync
from opensandbox.config import ConnectionConfigSync
from opensandbox.models.sandboxes import Host, PlatformSpec, Volume

config = ConnectionConfigSync(domain="localhost:8080", api_key="your-api-key")

sbx = SandboxSync.create(
    "dockurr/windows:latest",
    connection_config=config,
    timeout=timedelta(hours=12),
    ready_timeout=timedelta(minutes=30),
    resource={"cpu": "4", "memory": "8G", "disk": "64G"},
    platform=PlatformSpec(os="windows", arch="amd64"),
    env={
        "VERSION": "11",              # Or "11l", "10", or an https://... custom ISO URL
        "USERNAME": "Admin",
        "PASSWORD": "ChangeMe123!",
    },
    entrypoint=["cmd", "/c", "echo Windows ready"],
    # Optional: persist disk state and supply a local ISO (paths must be in allowed_host_paths)
    volumes=[
        Volume(
            name="win-storage",
            host=Host(path="/data/opensandbox/win-storage"),
            mount_path="/storage",
            read_only=False,
        ),
        Volume(
            name="win-iso",
            host=Host(path="/data/iso/Win11_23H2.iso"),
            mount_path="/boot.iso",
            read_only=True,
        ),
    ],
)
try:
    rdp = sbx.get_endpoint(3389)
    viewer = sbx.get_endpoint(8006)
    print("Web viewer:", viewer.endpoint, "RDP:", rdp.endpoint)
finally:
    sbx.destroy()
```

```ts [TypeScript]
import { ConnectionConfig, Sandbox } from "@alibaba-group/opensandbox";

const config = new ConnectionConfig({ domain: "localhost:8080", apiKey: "your-api-key" });

const sbx = await Sandbox.create({
  connectionConfig: config,
  image: "dockurr/windows:latest",
  timeoutSeconds: 43200,
  readyTimeoutSeconds: 1800,
  resource: { cpu: "4", memory: "8G", disk: "64G" },
  platform: { os: "windows", arch: "amd64" },
  env: { VERSION: "11" },
  entrypoint: ["cmd", "/c", "echo Windows ready"],
});
try {
  const viewer = await sbx.getEndpoint(8006);
  console.log("Web viewer:", viewer.endpoint);
} finally {
  await sbx.kill();
  await sbx.close();
}
```

:::

Additional [`dockur/windows` environment variables](https://github.com/dockur/windows) (such as `LANGUAGE`, `REGION`, `KEYBOARD`, or `ARGUMENTS` for extra QEMU flags) pass straight through `env`. When a local file is mounted at `/boot.iso`, `VERSION` is ignored in favor of that ISO.

## Troubleshooting

| Symptom | Common Cause | Resolution |
|---|---|---|
| `INVALID_PARAMETER` on `resourceLimits` | Requested resources below Windows minimums | Set `cpu >= 2`, `memory >= 4G`, and `disk >= 64G`. |
| Sandbox stays `Pending` or times out during readiness | Cold Windows installation or ISO download still running | Mount a local ISO to `/boot.iso`, reuse a warm `/storage` directory, and set `ready_timeout` to `30m+`. |
| Volume mount rejected on create | Host path outside `[storage].allowed_host_paths`, or `/boot.iso` points to a directory instead of a file | Add the parent directory to `allowed_host_paths` in `config.toml` and ensure `/boot.iso` targets an `.iso` file. |
| Custom guest port unreachable | Port not included in guest port forwarding | Pass `env={"USER_PORTS": "9000"}` (merged automatically with default ports `44772,8080,3389,8006`). |
