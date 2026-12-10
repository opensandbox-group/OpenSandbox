# OpenSandbox Dev Image (Ubuntu 24.04 + Docker-in-Docker)

All-in-one Ubuntu 24.04 development and testing container image for the OpenSandbox monorepo (including `fast-sandbox`, `server`, `components/*`, `kubernetes`, `sdks/*`, `cli`, `console`, `docs`, and `manifests/charts`), with an entrypoint that starts `dockerd` automatically inside the container.

## Included Toolchains & Tools

| Category | Installed Components |
|---|---|
| Base OS | `ubuntu:24.04` (multi-arch `linux/amd64` & `linux/arm64`) |
| Source & Deps | OpenSandbox repo baked into `/workspace` + pinned `fast-sandbox` cloned into `/workspace/.fast-sandbox/src`; Go, Python (`uv`), Node (`pnpm`), Gradle, NuGet, and `envtest` dependencies pre-warmed into `/opt/cache/*` |
| Docker-in-Docker | `docker-ce`, `docker-ce-cli`, `containerd.io`, `docker-buildx-plugin`, `docker-compose-plugin`, `tini`, `entrypoint.sh` |
| Go & Codegen | Go `1.26.11`, `golangci-lint` `v2.13.2`, `controller-gen` `v0.20.1`, `kustomize` `v5.6.0`, `setup-envtest` `release-0.22`, `protoc` `29.3`, `protoc-gen-go` `v1.36.11`, `protoc-gen-go-grpc` `v1.6.0`, `dlv`, `goimports`, `ginkgo`, `crane`, `oras` |
| Python | System Python `3.12` + `uv` with preinstalled Python `3.10`, `3.11`, `3.12`, plus `ruff`, `pyright`, `pytest`, `ipython` |
| Node.js / Docs / Console | Node.js `22` LTS, `pnpm` `9.15.0` |
| Java / Kotlin | OpenJDK `17` (`JAVA_HOME` configured for `./gradlew`) |
| .NET / C# | .NET `10.0` SDK |
| C / C++ / eBPF | `build-essential`, `gcc`, `g++`, `cmake`, `clang`, `llvm`, `libbpf-dev`, `libelf-dev`, `linux-libc-dev` |
| Kubernetes / Helm | `kubectl` `v1.32.3`, `helm` `v3.21.3`, `helm-docs` `1.14.2`, `kind` `v0.31.0`, `yq` `v4.45.1` |
| fast-sandbox / Linux / Net | `xfsprogs`, `e2fsprogs`, `squashfs-tools`, `fuse3`, `iptables`, `nftables`, `iproute2`, `dnsutils`, `netcat-openbsd`, `socat`, `tcpdump`, `openssl`, `kmod` |
| Dev & Debug | `git`, `git-lfs`, `vim`, `nano`, `tmux`, `htop`, `lsof`, `strace`, `gdb`, `jq`, `ripgrep`, `fd`, `tree`, `fzf`, `zsh`, `bash-completion` |

## Build

```bash
# Default build (opensandbox/dev-studio:<git-short-sha>, linux/amd64 only, local only — does not push)
./scripts/dev-image/build.sh

# Build and push to a target registry
./scripts/dev-image/build.sh -t registry.example.com/opensandbox/dev-studio:$(git rev-parse --short HEAD) --push

# Skip pre-downloading project dependencies (faster build, toolchain + source only)
./scripts/dev-image/build.sh --no-prewarm

# Build with China mirrors
./scripts/dev-image/build.sh \
  --apt-mirror mirrors.aliyun.com \
  --docker-apt-mirror https://mirrors.aliyun.com/docker-ce/linux/ubuntu \
  --goproxy https://goproxy.cn,direct \
  --pip-index-url https://mirrors.aliyun.com/pypi/simple \
  --npm-registry https://registry.npmmirror.com
```

All pinned versions in `Dockerfile` can also be overridden via `--build-arg KEY=VAL` (for example `--build-arg GO_VERSION=1.26.11`).

## Run

### Standard Development & Testing (with built-in Docker-in-Docker)

Use the baked-in `/workspace` source and pre-warmed dependencies directly:

```bash
docker run --rm -it --privileged \
  -v opensandbox-dev-docker:/var/lib/docker \
  opensandbox/dev-studio:<commit-id>
```

Or bind-mount your host checkout (all dependency caches under `/opt/cache/*` remain warm):

```bash
docker run --rm -it --privileged \
  -v "$(pwd):/workspace" \
  -v opensandbox-dev-docker:/var/lib/docker \
  opensandbox/dev-studio:<commit-id>
```

To also auto-create a `kind` cluster on startup, pass `-e KIND_AUTO_CREATE=1`.

Mounting a named volume at `/var/lib/docker` avoids nested overlayfs issues (allowing `overlay2` instead of `vfs`) and preserves pulled/built images across container restarts.

### Detached Dev Container

```bash
docker run -d --name opensandbox-dev --privileged \
  -v "$(pwd):/workspace" \
  -v opensandbox-dev-docker:/var/lib/docker \
  opensandbox/dev-studio:<commit-id> sleep infinity

docker exec -it opensandbox-dev bash
```

### `fast-sandbox` / KVM / `kind` Integration Environment

On a bare-metal Linux host with KVM (`/dev/kvm`) and cgroup v2:

```bash
docker run --rm -it --privileged \
  --device /dev/kvm:/dev/kvm \
  -v "$(pwd):/workspace" \
  -v opensandbox-dev-docker:/var/lib/docker \
  -v /lib/modules:/lib/modules:ro \
  opensandbox/dev-studio:<commit-id>
```

### Entrypoint Environment Variables

| Variable | Default | Description |
|---|---|---|
| `SKIP_DOCKERD` | `0` | Set to `1` to skip starting `dockerd` |
| `FORCE_DOCKERD` | `0` | Set to `1` to start `dockerd` even if `/var/run/docker.sock` is already reachable |
| `DOCKERD_WAIT_TIMEOUT` | `60` | Seconds to wait for `docker info` to succeed |
| `DOCKERD_LOG` | `/var/log/dockerd.log` | Log file path for `dockerd` |
| `DOCKER_STORAGE_DRIVER` | auto | Explicit Docker storage driver (auto-falls back to `vfs` if `overlay2` is unsupported) |
| `DOCKER_MIRRORS` | — | Comma-separated `--registry-mirror` URLs passed to `dockerd` |
| `DOCKER_INSECURE_REGISTRIES` | — | Comma-separated `--insecure-registry` entries passed to `dockerd` |
| `DOCKERD_ARGS` | — | Extra raw CLI flags appended to `dockerd` |
| `KIND_AUTO_CREATE` | `0` | Set to `1` to automatically create a `kind` cluster once `dockerd` is ready |
| `KIND_CLUSTER_NAME` | `opensandbox-dev` | Cluster name used when `KIND_AUTO_CREATE=1` |
| `KIND_NODE_IMAGE` | — | Optional `kindest/node` image override when `KIND_AUTO_CREATE=1` |
| `KIND_CONFIG` | — | Optional `kind` cluster config YAML path when `KIND_AUTO_CREATE=1` |
