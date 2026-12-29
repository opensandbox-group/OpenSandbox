---
title: VM snapshot implementation status
description: Current OSEP-0015 control-plane behavior, safety gates, and deployment prerequisites.
---

The node agent connects to the Pod sandbox's Kata shim, but checkpoints the
single workload container ID. These identities differ for CRI Pods. It checks
the workload state and pauses a running container before capturing the VM;
the current Kata restore path expects that paused guest state. After capture,
it resumes only a container that it paused, using an independent 30-second
recovery deadline even when the capture request was cancelled. A resume failure
is returned with the checkpoint error and must be investigated before retrying.
An already paused workload remains paused. This orchestration does not add
checkpoint support to a runtime that rejects filesystem sharing or lacks other
required capabilities.

## 可选共享快照元数据（实施中）

默认 `store.type = "sqlite"` 仍使用本地数据库。多副本 Server 可显式选择
`store.type = "kubernetes"`，以独立 `SnapshotRecord` CR 保存元数据；它与执行
快照任务的 `SandboxSnapshot` 分开，不能用元数据 UID 代替 runtime UID。

```toml
[store]
type = "kubernetes"

[runtime]
type = "kubernetes"
execd_image = "your-existing-execd-image"

[kubernetes]
namespace = "snapshot-canary"
enable_vm_snapshot = false
enable_vm_snapshot_restore = false
```

必须显式配置合法 namespace。启动通过 API discovery/OpenAPI 检查资源及结构化
schema，并检查该 namespace 的 get、list、create、update、delete 五种权限。
检查失败会阻止启动，不会回退 SQLite；此检查不创建快照、不触发 checkpoint。
使用 API discovery 避免授予 Server 读取集群 CRD 对象的额外权限。

部署需先安装生成的 SnapshotRecord CRD，并为 Server 身份在元数据 namespace
配置专用 Role/RoleBinding。Helm 的 `snapshotMetadata.enabled` 默认关闭，开启时
必须显式填写 `snapshotMetadata.namespace`，且与 TOML namespace 相同。
该选项只增加命名空间权限，不自动修改 TOML、迁移记录或开启 VM。

元数据更新和删除携带调用方观察的 UID/resourceVersion，冲突不重放旧记录。
创建先持久化提交 token、确定 runtime CR 名、期限及 Submitting 阶段，再创建
runtime CR；核验 metadata UID/token 后 CAS 绑定 runtime UID/generation。
其他副本可接管观察与绑定，但不会重发 checkpoint。超过期限仍未知时标记
`SUBMISSION_UNCERTAIN`，迟到结果不能恢复已失败记录。

单条元数据上限 256 KiB，仅存制品 URI、摘要等小型字段。List 每批 200 条，
全量排序扫描上限 10,000 条；过期 continuation 最多重扫两次，失败不返回部分成功。
此规模限制不表示已完成大规模性能验收。

切换前须另行完成独立双实例 canary、历史 SQLite 导出备份和迁移审批。
当前实现阶段不切换现有业务后端。回滚 canary 保留共享记录和 CRD；不自动回写
SQLite，也不能删除仍保存记录的 CRD。共享元数据不代表 restore/delete 引用原子性
或真实 VM checkpoint/restore 已完成。

# VM snapshot implementation status

The current OSEP-0015 implementation provides snapshot metadata, Kubernetes
contracts, and a mock restore executor for control-plane tests. A production
checkpoint agent, artifact backend, and real restore executor are still required
before VM snapshot or restore can be enabled.

Snapshot creation checks the source sandbox through the synchronous runtime
service, including when the lifecycle API uses an async adapter. A Running
source must reach the snapshot runtime; a Paused source still returns
`409 SNAPSHOT::INVALID_SOURCE_STATE`.

With `kubernetes.enable_vm_snapshot=false`, an explicit `VMSnapshot` request
from a Running source returns a persisted Failed snapshot with
`status.errorCode=CAPABILITY_NOT_SUPPORTED`. It submits no `SandboxSnapshot` CR.
For enabled requests, admission reads the source BatchSandbox and actual Pods
from the API, bypassing the informer. The Pod RuntimeClass must match the exact
class configured by `secure_runtime`: Kata/Firecracker sources cannot enter the
Rootfs committer, and an ordinary source cannot request VMSnapshot. Unknown
RuntimeClasses fail closed; names such as `kata-*` do not establish capability.
The default Pod runtime (no RuntimeClass) and an explicitly configured gVisor
class retain the Rootfs path. A failed source read submits no snapshot CR.

VM source admission also requires one standalone Running and Ready Pod owned by the
current BatchSandbox UID, one `sandbox` container, and no init/ephemeral
containers, volumes, device resources, privileged mode or shared host/process
namespaces. execd must already be installed in the source image. Pool sources
and a source restored from another VM snapshot are rejected. These checks
establish source identity and topology at admission; they do not establish
runtime/BOM compatibility or replace the downstream agent's identity checks.

This repair preserves the published default of Rootfs when `snapshotType` is
omitted. Omitting it for a configured VM source now fails with
`CAPABILITY_NOT_SUPPORTED` rather than entering the Rootfs committer. Automatic
source-based selection and the OSEP HTTP status migration remain pending a
compatible API rollout. The VM create/restore flags must remain disabled until
the BOM allowlist and real runtime binding pass acceptance.

## Creating a source with preinstalled execd

For a dedicated Linux Firecracker source, set
`extensions["bootstrap.execd.mode"]="preinstalled"` on an image-based create
request. The Server must use the BatchSandbox provider and a configured
`secure_runtime.type="firecracker"` with its exact RuntimeClass. Omitting the
extension, or setting it to `init`, keeps the existing installer behavior.
Other values return HTTP 400.

The source image must contain executable `/opt/opensandbox/execd`,
`/opt/opensandbox/bootstrap.sh` and `/opt/opensandbox/opensandbox-supervisor`,
plus a POSIX shell and the requested workload command. Use an immutable image
digest in the deployment BOM. The source still runs the normal bootstrap and
entrypoint, with the requested environment and CPU/memory limits, but has no
execd installer, runtime emptyDir or runtime mount. Service-account token
automount is disabled to avoid an injected projected volume.
A readiness probe checks execd `/ping` on port 44772; an explicit
`EXECD_ACCESS_TOKEN` environment value is included in the probe header. An image
without a working execd remains unready. The readiness probe does not restart
the source container.

The repository includes `sandboxes/vm-snapshot-source/Dockerfile`. Choose a
trusted Linux execd assets image and a compatible Linux base image, both by
digest, and build from the repository root:

```sh
docker build -f sandboxes/vm-snapshot-source/Dockerfile \
  --build-arg EXECD_IMAGE=registry.example/execd@sha256:<assets-digest> \
  --build-arg BASE_IMAGE=registry.example/base@sha256:<base-digest> \
  -t vm-snapshot-source:local .
```

The assets image must expose `/execd`, `/bootstrap.sh` and
`/opensandbox-supervisor`. The base must provide `/bin/sh` and `/usr/bin/tail`.
Record the resulting source image digest and verify authenticated execd ping
and command execution before creating a VM source. Image build and cold-boot
checks alone do not establish checkpoint compatibility.

This mode rejects poolRef, snapshot restore, Windows, caller volumes,
sidecar network policy, credential proxy, bootstrap isolation and device
resources. The merged Pod template is validated before creating a CR; template
extras cannot silently add init containers or volumes. It creates a cold source
only; it does not enable checkpoint/restore, attest the image contents or prove
runtime/BOM compatibility. Keep the VM snapshot gates off until P0 passes.

Keep `enable_vm_snapshot` and `enable_vm_snapshot_restore` disabled until the
real runtime capability checks and artifact restore tests pass. Local SQLite
files in different Server Pods do not share snapshot metadata; use an isolated
single-writer canary for validation and verify a shared repository before
enabling VM snapshots across replicas.

## Persisting metadata with one Server Pod

A single replica avoids routing requests to different private SQLite files,
but it does not preserve the database across Pod replacement. Mount an existing
PVC at the directory containing `[store].path`, and retain one replica with a
`Recreate` deployment strategy. The normal rolling strategy may temporarily
start a second Pod even when `replicaCount` is one. `ReadWriteOnce` alone does
not enforce one writer when Pods share a node.

The server chart accepts `server.strategy`; leaving it empty preserves the
existing Kubernetes rolling-update default. An example overlay is provided at
`kubernetes/config/samples/opensandbox-server-single-writer.values.yaml`. It
uses the existing `server.volumes` and `server.volumeMounts` fields and assumes
an already provisioned claim named `opensandbox-metadata`. Its mount path
matches the root user's default `[store].path` of
`/root/.opensandbox/opensandbox.db`. For another user or a configured database
path, update the mount to cover that actual directory.

Use local or block-backed storage with SQLite-compatible locking; do not place
the WAL database on NFS. A local claim survives Pod replacement on its node,
but does not provide recovery after node or disk loss. Verify the claim's
storage class, topology and retention policy before using it. The chart does
not create, migrate, delete or back up this claim.

Before changing an existing Server, quiesce metadata mutations and capture a
consistent SQLite backup with the SQLite backup API. Preserve all tables and
verify the restored database before replacing the Pod; copying only the main
database file while WAL is active can lose committed records. Merge any old
replica databases as a separate migration. Mounting an empty claim is not a
migration. `Recreate` causes API downtime during the update, so schedule the
cutover within the authorized maintenance scope. Keep sandbox business Pods
running and both VM gates disabled throughout. This single-writer setup does
not implement shared metadata, active restore references or real VM restore.

Upgrade the OpenSandbox CRDs and controller together before enabling new
fields. Check both the Kustomize and Helm schemas for `spec.policy`,
`spec.runtimeClassName`, VM artifact status, and
`BatchSandbox.spec.restoreFromSnapshot`. Schema acceptance alone does not prove
that the controller can checkpoint or restore a VM. Preserve existing deployments
and business Pods during validation; runtime daemon restarts are not required
for this control-plane fix.

VM restore requires complete frozen CPU/memory, runtime class, runtime
fingerprint and archive metadata. A Ready display state alone does not make an
incomplete template restorable. Missing or invalid metadata, or an explicit
resource/runtime class/fingerprint mismatch, returns
`400 SNAPSHOT::RUNTIME_INCOMPATIBLE`; snapshot state conflicts remain `409`.
VM restore inherits the frozen runtime class into the Pod template. An explicit
`extensions.runtimeClassName` must match it; the merged template is checked
again before submitting the workload.

The experimental VM restore Pod contains one workload container with a local
checkpoint image reference (`imagePullPolicy: Never`). It does not inject the
execd installer, runtime emptyDir, bootstrap command or environment overrides.
execd must already exist in the captured VM. The final merged template must
contain no init/ephemeral containers, volumes, mounts or shared host namespaces.
These checks validate the control-plane template only; the production CRI
restore binding and execd continuity still require live acceptance.

VM restore reads the current CR before admission, even when SQLite still shows
Ready. A missing, deleting or unfinished CR is rejected. API read failures
return retryable `503 SNAPSHOT::RUNTIME_UNAVAILABLE` without rewriting the
cached terminal state. Snapshot CR reads bypass the informer cache; a Succeed
CR must have a UID and a current observedGeneration.

The synchronous repository and CR reads run in a worker thread during async
sandbox creation, so a slow Kubernetes API response leaves the API event loop
responsive. Repeated Ready observations preserve `lastTransitionAt`.

VM records persist the CR UID and generation when creation is accepted.
Restore rejects a changed identity; reconciliation does not adopt a replacement
CR. Deletion verifies the UID and submits UID/resourceVersion preconditions.
Older VM records without a saved identity cannot be restored or used to delete
an existing CR automatically. Inspect them before creating a new template;
Rootfs records retain their previous behavior.

New Kubernetes submissions persist their intent before creating a runtime CR.
All replicas follow the stored submission identity and deadline, and can bind
an existing matching CR without resubmitting work. Older records without
submission metadata retain the earlier recovery path; switching backends does
not migrate them. Independent real API acceptance is required before rollout.

The Kubernetes Server starts a reconciliation worker with its application
lifespan. It scans one page of at most 200 metadata records per pass, resumes
the next page after five seconds and stops on shutdown. It does not resubmit
VM checkpoint requests. DELETE returns `409 SNAPSHOT::INVALID_STATE` while CR
cleanup is pending and retains the Deleting row; retry until removal is
confirmed and the API returns 204.

## Node agent operation ownership

The checkpoint agent checks the live source Pod's node before claiming a VM
snapshot. An agent on another node leaves the operation available for the
source node. A persisted checkpoint claim is an execution boundary: repeated
watch events, agent restarts and expired claims do not trigger another
checkpoint. A partial claim also requires reconciliation; it is not replaced
with a fresh attempt whose earlier runtime outcome is unknown.

Runtime results may update status only while the original CR UID, generation,
operation ID, agent owner and deadline still match, the claim has not expired,
and the CR is still Committing and not being deleted. This prevents a late
runtime response from publishing into a newer operation. An ambiguous or
expired operation remains subject to the controller's existing timeout; these
checks do not establish that the underlying runtime has checkpoint support.

### Source lookup and archive integrity

When `SandboxSnapshot.status.sourcePodName` is recorded, the node agent must
read that Pod successfully and find it Running on its own node before claiming
the operation. Missing, unreadable or stopped sources remain unclaimed and
retryable. Label-based source discovery applies only when no source Pod name
has been recorded.

The experimental local artifact store streams archive creation, hashing and
extraction. Restore stages files in a temporary directory and checks the exact
compressed byte count, SHA-256 digest and gzip checksum before publishing it.
The archive contains one gzip member; extra members, trailing bytes and
truncated streams are rejected. Cancellation is checked during archive and
verification reads and before publication. Export rejects symlinks and special
files that the extractor cannot restore, and normalizes tar ownership fields.
These local checks do not establish S3/GCS support, real checkpoint content
completeness or VM restore capability on any deployed runtime.

## Node-local artifact prewarming

The additive public interface is POST /snapshots/{snapshotId}/warm (202) and
GET /snapshots/{snapshotId}/warm (200). Both use the normal API key authentication
and resolve a public UUID through the shared snapshot metadata. Only a Ready,
non-deleting VMSnapshot with its original CR UID/generation can be warmed.

POST accepts either targetNodes or an equality-based nodeSelector. Omitting both
returns 400, as required by OSEP-0015 section 9. Explicit empty selections,
duplicate nodes, unknown fields and selector syntax are rejected. All targets
are validated before any mapping mutation: every node must be Ready and carry
opensandbox.io/runtime=kata-firecracker. The recorded source node is provenance,
not a placement constraint, so any Ready pool node may be selected. Warming on a
non-source node requires that the agent's artifact, scratch, resolver and lease
evidence roots are shared and mounted at the same absolute paths on both nodes;
otherwise publication verification fails closed. RESTORE remains source-node
bound until the target preparation protocol is reviewed and implemented.

A mapping records the admitted snapshot UID/generation and a consumer finalizer
at creation. The agent checks those pins before claiming it. Repeated POST for
the same live mapping preserves its UID and generation. Repeating a Failed
request asks for UID/resource-version-preconditioned deletion and returns 409
until owned cleanup and finalizer removal finish; a later POST can create a new
attempt. No request strips finalizers or replays an uncertain import.

GET returns mappings with nodeName, state, sizeBytes, cleanupPending and optional
error fields. Ready requires current observed/operation generations and the
original source/content binding; deleting or stale mappings never project Ready.
This is the last agent observation, refreshed by reconciliation, rather than
a synchronous node probe. Prewarming prepares content and leases only; it does
not create a Pod, container, task or VM, and does not establish Guest restoration.
