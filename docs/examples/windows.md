---
title: Windows
description: Run a Windows 11 guest VM inside OpenSandbox via KVM/QEMU using dockur/windows.
---

# Windows Sandbox Example

Run a Windows 11 guest VM inside an OpenSandbox container via KVM/QEMU (`dockurr/windows:latest`) using the built-in Windows platform profile (`platform.os = "windows"`). For production runtime details and constraints, see the [Windows Sandbox guide](/guides/windows-sandbox).

## Prerequisites

- Host or Kubernetes worker node exposing `/dev/kvm` and `/dev/net/tun`
- Minimum resources per sandbox: **`cpu >= 2`, `memory >= 4G`, `disk >= 64G`** (do not set `CPU_CORES`, `RAM_SIZE`, or `DISK_SIZE` manually in `env` — OpenSandbox derives them from `resourceLimits`)
- `[storage].allowed_host_paths` configured if bind-mounting a local `/boot.iso` or persistent `/storage` directory

## Option A: Local Docker Runtime

```shell
uv pip install opensandbox-server opensandbox
opensandbox-server init-config ~/.sandbox.toml --example docker
opensandbox-server
```

In a second terminal:

```shell
uv run python examples/windows/main.py
```

The script boots Windows 11 (4 CPU, 8G RAM, 64G disk; initial installation takes several minutes), prints endpoints for `execd` (`44772`), RDP (`3389`), HTTP (`8080`), and browser noVNC (`8006`), executes a PowerShell/CMD test command, and cleans up.

### Optional: Persistent disk, local ISO, and guest locale

Mount a host directory to `/storage` or a local ISO to `/boot.iso` via `volumes`, and pass `dockur/windows` guest options via `env`:

```python
from opensandbox.models.sandboxes import Host, Volume

volumes = [
    Volume(name="win-storage", host=Host(path="/data/opensandbox/win-disk"), mount_path="/storage"),
    Volume(name="win-iso", host=Host(path="/data/iso/Win11_23H2.iso"), mount_path="/boot.iso", read_only=True),
]
env = {"VERSION": "11l", "USERNAME": "Docker", "PASSWORD": "your-secure-password"}
```

## Option B: Pre-Warmed Kubernetes `Pool` & ACK Terway ENI Workaround

To claim pre-booted Windows VMs on Kubernetes, apply `examples/windows/pool-win-example.yaml` and run `examples/windows/main_use_pool.py` against a Kubernetes-configured `opensandbox-server`.

::: tip Alibaba Cloud ACK Terway ENI Workaround
On ENI-based CNIs (such as ACK Terway ENI mode), `dockur/windows`'s `ethtool -i` check misidentifies PCI ENI interfaces as unsupported `host` networking. Run [`examples/windows/main_fix_net.py`](https://github.com/opensandbox-group/OpenSandbox/blob/main/examples/windows/main_fix_net.py), which switches QEMU to user-mode SLIRP NAT (`NETWORK=slirp`) without requiring `hostNetwork` or a custom image build.
:::

## References

- [Windows Sandbox Guide](/guides/windows-sandbox)
- [dockur/windows Repository](https://github.com/dockur/windows)
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/windows)
