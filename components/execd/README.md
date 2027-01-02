# OpenSandbox execd

Documentation: [docs/architecture/data-plane/execd.md](../../docs/architecture/data-plane/execd.md)

## Linux runtime requirement

Execd checks for `waitid(WNOWAIT)` and `wait4` at startup in both init and non-init modes. In init mode, it also checks that `waitid(P_PID, WEXITED | WNOHANG)` is available to reap individual children. Go uses `wait4` to clean up failed child launches even when pidfds are available. If any check fails, execd exits with an error. Allow both system calls in any custom seccomp profile for execd before upgrading.

## Known issue / TODO: execd-ebpf selection is not wired end to end

The default image ships both the minimal `execd` binary and the `execd-ebpf` observation variant (root `/execd` and `/execd-ebpf`), but the **server-side selection is not implemented yet**: the server has no setting to choose between them, and the Docker / K8s distribution paths only install `/execd` into `/opt/opensandbox`. `bootstrap.sh` runs the binary named by the `EXECD` env var (default `/opt/opensandbox/execd`), but the server already sets `EXECD` to that default for non-pooled Kubernetes sandboxes. Until server-side selection lands, run `execd-ebpf` by setting `[runtime] execd_image` to a custom execd image whose `/execd` is the eBPF binary (for pooled sandboxes, use that image in the Pool template instead). Pointing `EXECD` at a binary you staged yourself works only for Docker and pooled Kubernetes sandboxes; for non-pooled ones the server's own value wins. Do not rely on `execd-ebpf` in production.

