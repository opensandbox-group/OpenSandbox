# OpenSandbox execd

Documentation: [docs/architecture/data-plane/execd.md](../../docs/architecture/data-plane/execd.md)

## Linux runtime requirement

Execd checks for `waitid(WNOWAIT)` and `wait4` at startup in both init and non-init modes. In init mode, it also checks that `waitid(P_PID, WEXITED | WNOHANG)` and `waitid(P_PID, WEXITED | WNOHANG | WNOWAIT)` are available to reap and observe individual children. Go uses `wait4` to clean up failed child launches even when pidfds are available. If any check fails, execd exits with an error. Allow both system calls in any custom seccomp profile for execd before upgrading.

## Known issue / TODO: execd-ebpf selection is not wired end to end

The default image ships both the minimal `execd` binary and the `execd-ebpf` observation variant (root `/execd` and `/execd-ebpf`), but the **server-side selection is not implemented yet**: nothing in the server injects the `EXECD` env var (which `bootstrap.sh` honors to pick a binary, defaulting to `/opt/opensandbox/execd`), and the Docker / K8s distribution paths only install `/execd` into `/opt/opensandbox`. Until that lands, using `execd-ebpf` requires manually staging the binary (or overriding `EXECD`) — do not rely on it in production.

