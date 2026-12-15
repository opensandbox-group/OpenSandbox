---
title: Execd Path Migration
description: Migrate custom Pool templates, custom execd images, and code-interpreter images from /opt/opensandbox/bin/ to /opt/opensandbox/.
---

# Execd Path Migration

OpenSandbox installs `execd`, `bootstrap.sh`, and `task-executor` directly under `/opt/opensandbox/` instead of `/opt/opensandbox/bin/`, and uses the full `bootstrap.sh` launcher across both Docker and Kubernetes runtimes ([PR #1014](https://github.com/opensandbox-group/OpenSandbox/pull/1014)):

| Legacy Path (Removed) | Current Path |
|---|---|
| `/opt/opensandbox/bin/execd` | `/opt/opensandbox/execd` |
| `/opt/opensandbox/bin/bootstrap.sh` | `/opt/opensandbox/bootstrap.sh` |
| `/opt/opensandbox/bin/task-executor` | `/opt/opensandbox/task-executor` |

## Who Needs to Take Action

| Deployment Profile | Required Action |
|---|---|
| **Default Docker or Server-rendered Kubernetes sandboxes** | **None** — handled automatically by the server and official `opensandbox/execd` image |
| **`opensandbox/code-interpreter` image `<= v1.0.2`** | **Upgrade image to `>= v1.1.0`** (earlier images stored scripts directly in `/opt/opensandbox/`, which is now shadowed by the `emptyDir` mount; `v1.1.0+` moved them to `/opt/code-interpreter/`) |
| **Custom Kubernetes `Pool` or `BatchSandbox` YAML templates** | Update `initContainers` copy targets, `EXECD` env var, and `opensandbox-bin` `mountPath` from `/opt/opensandbox/bin` to `/opt/opensandbox` |
| **Custom `[runtime].execd_image` builds** | Include `/bootstrap.sh` alongside `/execd` at the image root (`COPY bootstrap.sh /bootstrap.sh`) |

## Updating Custom `Pool` / Pod Templates

Update both the `execd-installer` (and optional `task-executor`) init container and the main container mount:

```yaml
initContainers:
  - name: execd-installer
    image: opensandbox/execd:release-1.3.0
    args:
      - |
        cp ./execd /opt/opensandbox/execd &&
        cp ./bootstrap.sh /opt/opensandbox/bootstrap.sh &&
        chmod +x /opt/opensandbox/execd /opt/opensandbox/bootstrap.sh
    volumeMounts:
      - name: opensandbox-bin
        mountPath: /opt/opensandbox

containers:
  - name: sandbox
    env:
      - name: EXECD
        value: /opt/opensandbox/execd
    volumeMounts:
      - name: opensandbox-bin
        mountPath: /opt/opensandbox
```

## Verification

Inside a running sandbox, verify that both binaries exist directly under `/opt/opensandbox/`:

```bash
ls -l /opt/opensandbox/execd /opt/opensandbox/bootstrap.sh
```
