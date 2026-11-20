---
title: OSEP-0015 全量实现流程与实施计划
description: 覆盖运行时能力门、控制面收口、真实快照恢复、预热调度、219 发布和验收回滚
---

# OSEP-0015 全量实现计划

> **面向 AI 代理的工作者：** 必需子技能：使用 subagent-driven-development（推荐）或 executing-plans 逐任务实现此计划。步骤使用复选框（`- [ ]`）语法来跟踪进度。

**目标：** 只修改 OpenSandbox，在现成运行时能力允许的前提下完成 OSEP-0015 四个用户故事：创建全量 VM 快照、恢复新沙箱、制品预热、兼容节点亲和调度。

**架构：** Server 通过 SandboxSnapshot/BatchSandbox/WarmMapping CR 驱动控制面；Go checkpoint-agent 通过经过真实验证的 containerd 集成执行数据面。VM 状态以 CR 为权威，SQLite 为公共 ID/展示缓存；Rootfs 路径保留，VM 创建与恢复默认关闭。

**技术栈：** 当前仓库的 Python/FastAPI/Pydantic、SQLite、Go/controller-runtime、CRD、Helm/Kustomize；containerd client、S3/GCS SDK 的确切版本必须在能力验证后锁定，不能先假定可用。

**规格：** `oseps/0015-kata-vm-snapshot-pause-resume.md`；`specs/sandbox-lifecycle.yml`；配套设计 `/superpowers/specs/2026-11-16-osep-0015-full-implementation-design`。

**状态：** 本文是执行前流程，不是实现完成报告。本次只写文档，不编写业务代码、不部署、不提交、不推送。Phase 1 已有代码不得重复实现，应先验证并仅补缺口。未经批准不执行本文中的发布、高权限部署或故障注入。

## 全局约束

- 所有变更仅限 OpenSandbox；不得修改、fork、重构或替换 containerd、kata-containers、Firecracker 源码。现成能力不足时报告 Blocked，不越界补上游功能。
- 不直连 Firecracker snapshot API，不解析私有 VM 快照格式，不用 rootfs commit、应用重新启动或 Mock 状态冒充 VM 恢复。
- `kubernetes.enable_vm_snapshot=false`、`kubernetes.enable_vm_snapshot_restore=false` 默认值保持不变。独立 canary 可受控开启，不能直接打开现有业务 Server 全局开关。
- Alpha：1 Pod = 1 主容器 = 1 microVM；不支持 sidecar、init container、多容器共享 VM、PVC、hostPath、设备直通、嵌套 VM 快照。源 checkpoint 后继续运行，不实现释放资源式 VM pause。
- 任务间使用 CR 至少一次交付和幂等对账；不宣称 runtime RPC exactly-once。无法确认旧执行是否完成时不盲目重放。
- 修改 CRD 类型后运行 `make manifests generate`，同步客户端、RBAC、Helm/Kustomize 派生输出。修改公共 API 先改 source spec，再更新 Server/SDK/CLI 消费者。
- 默认超时：checkpoint/warm/restore 各 15m，Pod Pending 10m，agent 心跳 TTL 5m；导入磁盘余量不小于 artifact 大小的 2 倍。集中配置，不在各分支重复写死。
- 219/221 是有业务的共享环境：不删除、驱逐、cordon、drain 或中断业务 Pod，不重启宿主 containerd，不修改 GPU webhook/controller。危险故障注入只能在专用可销毁环境。
- 不自动 commit/push。各任务的提交点只是审阅边界；只有用户要求提交时才提交，提交信息按会话归属规则附 `Co-Authored-By: AIOS <noreply@bocloud.com>`。

## 审查重点（Review Focus）

1. 旧 claim 的 agent 在超时后回写成功，不得将 Failed/Deleting 变回 Ready，也不能影响另一 Pod/CR UID。由任务 3、4 的 claim/late-result 测试覆盖。
2. SQLite 缓存仍 Ready、CR 已删除或删除中，必须拒绝恢复；两个 Server Pod 不共享本地 SQLite 时不能随机 404。由任务 2 的权威读取/跨副本测试覆盖。
3. 默认 provider 注入 execd init container 与 Alpha 拓扑冲突，不能把“请求未传 volumes/sidecar”当作最终 Pod 合规。由任务 1、5 的渲染后拓扑测试覆盖。
4. 只保留文件内容或重新跑 entrypoint 不是 VM 恢复；必须验证仅存内存的随机状态、进程连续性和新身份。由任务 0、5、11 的真实 canary 覆盖。
5. 模板删除与 restore 准入交错时，不能删除正在导入的 archive；对象存储清理失败也不能丢掉残留记录。由任务 8 的删除/恢复竞态测试覆盖。

## 1. 阶段与依赖

本文沿用 OSEP 的 Phase 0–4，不另立冲突编号。

| OSEP 阶段 | 任务 | 输入 | 输出与退出条件 | 不通过时 |
| --- | --- | --- | --- | --- |
| P0 能力门 | 0 | 现成 BOM、隔离验证环境 | 运行时/Pod 集成 canary、证据、精确 adapter binding | Blocked；只能继续控制面与 Mock |
| P1 控制面收口 | 1–2 | 当前代码、source spec | 语义矩阵、CRD/Server 对账、权限/拓扑门禁、回归 | 不启用真实 VM |
| P2 真实单节点链路 | 3–5 | P0 通过、P1 收口 | agent、archive、真实恢复、进程连续性、重启对账 | 关闭 canary 门禁，保留证据 |
| P3 预热与亲和 | 6–8 | P2、同构节点池 | S3/GCS、WarmMapping、lease、亲和、删除/GC | 不宣称四故事完成 |
| P4 发布与验收 | 9–11 | P0–P3 证据 | 消费者对齐、219 受控发布、故障/性能/回滚报告 | 不开放现有业务流量 |

**执行顺序：** 0 → 1 → 2 → 3 → 4 → 5 → 6 → 7 → 8 → 9 → 10 → 11。

P0 失败时，任务 1–2 的本地控制面工作可以继续；任务 3 的契约测试可使用 fake，但任务 3–8 的真实 adapter 不得无条件启动。每个条件任务的开始都要核实门禁证据，不凭前一个人的口头结论放行。

## 2. 文件落点

以下新增路径是**计划产物**，不是当前已经存在的组件；未涉及目录不重构。

| 文件/目录 | 动作 | 职责 |
| --- | --- | --- |
| `docs/guides/vm-snapshot.md` | 新增 | 用户合同、约束、四故事、错误和证据等级 |
| `docs/kubernetes/vm-snapshot-operations.md` | 新增 | 发布、检查、回滚、安全边界 |
| `docs/reference/vm-snapshot-runtime-binding.md` | 新增 | P0 真实 BOM/API/Pod 启动接入方式 |
| `server/opensandbox_server/services/snapshot_service.py` | 修改 | 周期/读取对账、异步删除状态 |
| `server/opensandbox_server/services/snapshot_restore.py` | 修改 | 权威模板校验、资源继承/拒绝 |
| `server/opensandbox_server/services/k8s/snapshot_runtime.py` | 修改 | 类型自动分流、CR 生命周期、删除确认 |
| `server/opensandbox_server/services/k8s/batchsandbox_provider.py` | 修改 | VM 专属合法 Pod 模板，不影响普通路径 |
| `server/opensandbox_server/main.py`、`config.py` | 修改 | 对账生命周期、门禁和配置来源 |
| `server/opensandbox_server/api/schema.py`、`api/lifecycle.py` | 修改 | warm API、错误/异步合同；不堆业务逻辑 |
| `server/tests/test_*snapshot*.py`、`tests/k8s/test_batchsandbox_provider.py` | 修改 | 复用现有 fixtures，补回归 |
| `kubernetes/apis/sandbox/v1alpha1/` | 修改/新增 | snapshot/restore status、WarmMapping 类型 |
| `kubernetes/internal/controller/sandboxsnapshot_*.go`、`batchsandbox_controller.go` | 修改 | 分流、任务路由、最终状态、生命周期 owner |
| `kubernetes/internal/controller/restore.go`、`warmmapping_controller.go` | 新增 | restore 与兼容节点选择、Warm reconcile |
| `kubernetes/internal/checkpoint-agent/{contracts,claim,checkpoint,artifact,restore,warm,fingerprint}.go` | 新增 | 小文件稳定边界和执行流程；相邻 `_test.go` 为测试 |
| `kubernetes/cmd/checkpoint-agent/main.go`、`Dockerfile.checkpoint-agent` | 新增 | 进程入口、健康检查、镜像 |
| `kubernetes/test/vm_snapshot/` | 新增 | P0 harness、真实数据面 canary 和证据收集 |
| `kubernetes/Makefile` | 修改 | 构建/本地验证/显式上下文部署入口 |
| `kubernetes/config/`、`charts/opensandbox-controller/` | 修改 | CRD/RBAC 生成与可选 agent 部署 |
| `specs/sandbox-lifecycle.yml`、`sdks/`、`cli/` | 修改或验证 | source spec、模型、异步轮询、warm 消费者 |
| `tests/api/osep0015/` | 新增 | 脱敏 Apifox 导入请求、断言与环境说明 |

任何外部 artifact、测试证据和配置备份不得提交 API key、kubeconfig、Secret、真实内存快照或存储凭据。

## 3. 任务

### 任务 0：验证现成运行时和标准 Pod 集成（P0，阻塞门）

**文件：** 新增 `kubernetes/test/vm_snapshot/capability_test.go`、`continuity_test.go`、`evidence.go`；新增 `docs/reference/vm-snapshot-runtime-binding.md`；修改 `kubernetes/Makefile`。

**接口产出：** binding 文档必须记录 containerd/Kata/Firecracker/guest kernel/rootfs/agent/config 的版本和 digest、RuntimeClass/handler、snapshotter、CRI namespace、archive content 闭包、checkpoint-and-continue 参数、CRI 管理的 restore 启动挂接、源恢复确认方法及错误表。**没有真实参数前，不批准生产 adapter 的确切签名/依赖。**

- [ ] 步骤 1：编写 `TestCapabilityProbeDoesNotTreatGuestBootAsSnapshotSupport`、`TestContinuityRequiresMemoryOnlyNonce`，断言仅 guest boot 或普通 image 启动不能生成 PASS 证据。canary 程序保有未写盘随机 nonce、单调内存计数和磁盘日志；恢复后 nonce 相同、计数续行而非重置。
- [ ] 步骤 2：先运行上述测试看到证据校验缺失导致 FAIL，不用“无法连接节点”冒充预期红灯。
- [ ] 步骤 3：实现 OpenSandbox 侧 capability harness 与证据模型；只使用现成 runtime API。在获授权的独立资源执行六项 OSEP canary：源继续、一致性点、标准 Pod 闭环、移除源后仅凭 archive 恢复、多实例新身份、专用环境重启对账。
- [ ] 步骤 4：运行 `make -C kubernetes test-vm-capability`（本任务新增，默认只运行本地 probe 逻辑）和显式 opt-in 的真实 canary。PASS 需每项真实证据；不支持/无环境必须 FAIL/Blocked，CI SKIP 不计真实通过。P0 harness 中断证明不能替代 P2 生产 agent 重启补验。
- [ ] 步骤 5：保存 binding 和脱敏报告作为审阅点，不自动提交。任一项需要上游源码修改、绕过 CRI 或删除业务资源，立即停止，报告准确缺失接口与失败输出。

### 任务 1：收口 API、运行时类型与 Alpha Pod 合同（P1）

**文件：** 修改 `docs/guides/vm-snapshot.md`（新增）、source spec、`snapshot_service.py`、`k8s/snapshot_runtime.py`、`snapshot_restore.py`、`k8s/batchsandbox_provider.py` 及现有 snapshot/provider 测试。

**决策矩阵：** 普通源省略类型 → Rootfs；受支持 VM 源省略类型 → VMSnapshot（门禁关闭则拒绝）；普通源显式 VM / VM 源显式 Rootfs → `CAPABILITY_NOT_SUPPORTED`。RuntimeClass 必须由配置+BOM 允许列表识别，不按字符串前缀推断。Rootfs 终态保留 201，VM 受理为 202。资源/runtimeClass 显式不等按 OSEP 400；非法/Failed/Deleting 模板恢复按 OSEP 404；Creating 模板 409。当前 409/缺省 Rootfs 的差异须在发布说明列出，变更有兼容影响时先批准，不直接改消费者。

- [ ] 步骤 1：补 `test_snapshot_type_defaults_from_source_runtime` 参数矩阵、`test_disabled_vm_gate_submits_no_cr`、`test_vm_restore_rejects_missing_frozen_metadata`、`test_final_vm_pod_has_one_container_and_no_init`。CPU=1000m/memory=1024Mi 与 1/1Gi 等价；资源缺失/非法不能 fail open。渲染后的 Pod 不能包含默认 execd init、extra volumes、sidecars。
- [ ] 步骤 2：运行 `uv run --directory server pytest tests/test_k8s_snapshot_runtime.py tests/test_snapshot_restore.py tests/k8s/test_batchsandbox_provider.py tests/test_routes_snapshots.py -q`；新增约束正确失败，记录已通过的现有行为，不人为让旧测试变红。
- [ ] 步骤 3：只补矩阵缺口。真实单容器 canary 使用预置 execd 的专用镜像，不向通用 provider 全局删除 init。保留 request.image=None 的 VM resolver，Pod 的 checkpoint 导入引用不是普通冷启动镜像。禁止用户 env/entrypoint 覆盖恢复的内存现场。
- [ ] 步骤 4：重跑同一 focused suite 和 Rootfs 回归，核对 source spec、Server schema、状态码与文档一致。
- [ ] 步骤 5：保存最小 diff 为审阅点；若 P0 尚未过，只提交控制面/Mock 证据，不开放真实能力。

### 任务 2：权威模板读取、周期对账与多副本前置检查（P1）

**文件：** 修改 `snapshot_service.py`、`snapshot_restore.py`、`k8s/snapshot_runtime.py`、`main.py`、`config.py`、对应 repository/service/restore 测试；必要时新增 `services/k8s/snapshot_reconciler.py`，不重构无关 worker。

**接口：** `reconcile_vm_snapshots_once() -> None` 可重入、有限分页；FastAPI lifespan 启停并取消周期任务。恢复前读取 CR 的 UID/generation/phase/deletionTimestamp、完整 artifact/fingerprint/resources。404 和 API 暂时不可读必须区分；任何查询失败不得准入恢复。

- [ ] 步骤 1：补 `test_list_eventually_reflects_cr_terminal_without_get`、`test_cached_ready_but_deleted_cr_cannot_restore`、`test_transient_cr_read_failure_does_not_mark_failed`、`test_recovery_never_resubmits_vm_checkpoint`、`test_shutdown_stops_periodic_reconcile`。附两个 Server 实例交叉 create/get 的 repository 可见性检查。
- [ ] 步骤 2：运行 `uv run --directory server pytest tests/test_snapshot_service.py tests/test_snapshot_restore.py tests/test_snapshot_repository_sqlite.py -q`，确认缺失的后台/权威读取行为 FAIL。
- [ ] 步骤 3：实现状态 CAS、分页和 bounded retry；保留旧 Rootfs 行迁移。核实实际部署数据库卷/路径；Alpha canary 用独立单写者 Server。若现有多副本 repository 无共享一致性，现有业务 Deployment 保持 VM 关闭；不得静默改成 NFS SQLite 或缩容业务。
- [ ] 步骤 4：重跑 focused suite，加 Server 重启/CR 删除/读取失败/跨实例测试；无共享 backend 时多副本验收明确 Blocked。
- [ ] 步骤 5：记录验证命令、schema 兼容和部署限制为审阅点。面向现有多副本开放前，另行批准共享 repository 设计并通过同一交叉实例测试。

### 任务 3：节点任务协议、claim 和最小 agent（P2）

**前置：** P0 binding 可复现；高权限 socket/hostPath 部署须单独授权。

**文件：** 新增 `internal/checkpoint-agent/contracts.go`、`claim.go`、`claim_test.go`（均位于 `kubernetes/`）；修改 snapshot/BatchSandbox CRD status 与 controller；新增 agent 入口和 Dockerfile；同步生成物/RBAC。

**接口：** Go 端口接受 context 与自有 SourceRef/ArtifactRef/TargetRef，不泄漏第三方 SDK 类型。SourceRef/TargetRef 携带 namespace、CR UID、Pod UID、nodeName、container ID；ArtifactRef 携带对象 URI、SHA-256、size；操作身份使用 CR UID+generation+操作种类。Claim 以 resourceVersion CAS 写入 agent Pod UID、操作 ID、开始/截止时间。controller 路由/终态写入，agent claim/result 写入分字段协调，不互相覆盖整个 status。

- [ ] 步骤 1：写 `TestOnlySourceNodeClaimsCheckpoint`、`TestConflictingClaimRunsOnce`、`TestLateResultCannotReviveFailedSnapshot`、`TestRecreatedCRRejectsOldClaim`、`TestUncertainClaimRequiresReconcileBeforeRetry`，使用真实 reconcile/fake runtime 调用边界，不只断言 fake 调用次数。
- [ ] 步骤 2：运行 `go -C kubernetes test ./internal/checkpoint-agent/... ./apis/sandbox/v1alpha1/...` 看新合同约束 FAIL。
- [ ] 步骤 3：实现 watch 过滤、CAS、context deadline、signal shutdown、结果校验、健康检查；runtime adapter 仅连接 P0 binding，未绑定则稳定 unsupported，不能返回假 artifact。agent 不承担 CRI 沙箱/网络创建。
- [ ] 步骤 4：运行 Go focused、`make -C kubernetes manifests generate`、`make -C kubernetes test`；构建测试镜像只用 Make target，不自动 push/deploy。
- [ ] 步骤 5：审阅 CRD 向后兼容、claim 语义、host socket 权限和无上游变更。

### 任务 4：真实 checkpoint、archive 与对象存储（P2）

**文件：** 新增 `checkpoint.go`、`artifact.go`、`fingerprint.go`、相邻测试；新增 `artifact_s3.go`、`artifact_gcs.go`（逐 provider 合同测试）；修改 snapshot controller/result 合并与错误映射。

**接口：** `Checkpoint(ctx, SourceRef) -> CheckpointContent` 与 `Export(ctx, CheckpointContent) -> ArtifactRef` 的确切 client binding 由任务 0 冻结；`Put/Get/Delete` 使用流式 reader、快照独占键 `vm-snapshots/<snapshotName>/archive.tar`、规范 `sha256:<64 hex>`、实际字节数。禁止未完成上传成为 Ready。archive 是包含恢复所需全部 content 的闭包，不只是 memory 文件。

- [ ] 步骤 1：写 `TestCheckpointFailureConfirmsSourceBeforeCleanup`、`TestUploadFailureNeverPublishesReady`、`TestDigestMismatchFailsClosed`、`TestFingerprintContainsAllBOMFields`、`TestExpiredClaimCannotPublishArchive`；S3/GCS 使用同一个 contract suite。磁盘不足时不开始导出。
- [ ] 步骤 2：运行 `go -C kubernetes test ./internal/checkpoint-agent/... -run 'Checkpoint|Artifact|Fingerprint'`，观察缺失流程的正确 FAIL。
- [ ] 步骤 3：实现 checkpoint/export/流式校验/上传/result；agent 从真实节点采集完整 fingerprint 与源资源。超时先确认源状态；未知时告警，不杀源、不重建源、不重跑 checkpoint。上传后源及时继续，不把上传时长当 VM 必须暂停时间。
- [ ] 步骤 4：本地 contract suite 绿后在独立 canary 真实采集，逐项核对 URI、size、digest、内容闭包、源 nonce/计数继续、CR/GET 最终 Ready。损坏/断网/空间不足只在隔离环境注入。
- [ ] 步骤 5：保存真实 artifact 的访问受控位置和脱敏证据；真实内存/凭据不进入 Git/Apifox。

### 任务 5：真实恢复与 BatchSandbox 生命周期接入（P2）

**文件：** 新增 `internal/checkpoint-agent/restore.go`、`restore_test.go`、`internal/controller/restore.go`、`restore_test.go`；修改 BatchSandbox controller/status/provider；新增真实 continuity e2e。

**接口：** BatchSandbox controller 是唯一生命周期 owner。模板校验 → 固化兼容节点 → agent 准备 artifact/CRI 可见引用 → **P0 验证的 CRI 启动接入** → 新 Task → execd 检查。不能仅把 `osb-vm-snap/<snapshotName>` 写入 Pod 就假定 CRI 自动恢复；没有挂接机制立即 Blocked。

- [ ] 步骤 1：写 `TestRestoreMarkerNeverUsesNormalColdStartPath`、`TestTaskRunningWithoutExecdIsNotSandboxRunning`、`TestRestoreFailureLeavesTemplateReady`、`TestRestoredPodUsesNewIdentity`、`TestNoNestedVMSnapshot`；memory-only nonce canary 必须分辨“进程恢复”和“重新运行入口”。
- [ ] 步骤 2：运行 Go restore focused 和 `uv run --directory server pytest tests/test_snapshot_restore.py tests/test_vm_snapshot_mock_flow.py tests/k8s/test_batchsandbox_provider.py -q`；新增真实 owner/health 条件正确 FAIL。
- [ ] 步骤 3：只接入 binding 已证实流程；预置 execd 镜像满足单容器约束。目标 Pod/container/task/hostname/IP/MAC 重新分配，CPU/memory 严格继承；禁止沿用源连接/认证身份。新实例失败时按 owner 仅清理本实例，不影响源和模板，不自动降级冷启动。
- [ ] 步骤 4：真实单节点验证同一 archive 恢复两份：内存 nonce 一致、计数续行、新身份互异、execd 可用；源继续运行，删除仅测试源后仍能恢复。在专用环境补验生产 agent/controller 重启对账与 runtime 重启测试。
- [ ] 步骤 5：记录 P2 canary、清理、TTL/续期/终止回归为审阅点；VM `/pause` 继续不支持，不能套用 Rootfs 释放资源语义。

### 任务 6：WarmMapping、预热 API 与 content lease（P3）

**文件：** 新增 `warmmapping_types.go`、`warmmapping_controller.go`、agent `warm.go` 与测试；修改 CRD scheme/controller manager wiring/生成物、source spec、Server warm service/schema/route/tests。

**接口：** WarmMapping `spec={snapshotName,nodeName}`；`status={state:Pending|Ready|Failed,archiveSha256,sizeBytes,errorCode}`。POST warm 请求必须提供非空 `targetNodes` 或 `nodeSelector`；目标不是允许节点池则整单 400。控制器解析合法 DNS 长度名称，避免直接拼接长 nodeName/snapshotName 超限。固定 `(snapshotUID,nodeUID,digest)` 幂等身份，不能把同名重建节点旧映射当有效。

- [ ] 步骤 1：写 `TestWarmNeverCreatesTaskOrVM`、`TestWarmReadyRequiresDigestAndLease`、`TestRepeatedWarmSameDigestDoesNotDownload`、`TestWarmRejectsInsufficientDisk`、`TestWarmAPIRejectsNonRuntimePoolNode` 和命名长度测试。
- [ ] 步骤 2：Go Warm focused 与新增 Server `tests/test_routes_snapshot_warm.py` 先 FAIL；OpenAPI 缺 schema/route 断言必须失败。
- [ ] 步骤 3：实现下载校验、导入、lease、15m 超时、WarmMapping result；复用任务 4 的 artifact adapter，不在 controller 放存储 SDK/Secret。S3/GCS 两 provider 均跑传输合同，若只交付一种须明确另一种未完成。
- [ ] 步骤 4：生成 CRD、envtest、Server contract suite；真实 Warm 证据包含 content/lease 存在且没有新增 Container/Task/VM。
- [ ] 步骤 5：审阅 API/SDK 变更和权限；未更新消费者不宣称对外 warm 功能完整。

### 任务 7：真实节点指纹、Warm 优先与跨节点恢复（P3）

**文件：** 修改 agent `fingerprint.go`、controller `restore.go`、WarmMapping controller；新增节点候选/调度测试。

**接口：** 完整 fingerprint 用规范键排序序列化后 SHA-256；只比较实际采集字段，不比较调用方自报值。候选节点必须 Ready、可调度、心跳≤5m、指纹完全匹配；还须满足既有 taint/资源/租户约束。Warm Ready 为软偏好，兼容性为硬约束；选点结果固化 nodeAffinity，不让 scheduler 选择另一不兼容节点。

- [ ] 步骤 1：写 `TestEmptyOrIncompleteFingerprintRejectsRestore`、`TestExpiredHeartbeatExcludesNode`、`TestWarmIncompatibleNodeNeverWins`、`TestMissingWarmContentFallsBackToDownload`、`TestConflictingTenantPlacementDoesNotExpandCandidates`。空候选集返回 `RUNTIME_INCOMPATIBLE`，不冷启动。
- [ ] 步骤 2：运行 controller restore/scheduling focused，确认新规则 FAIL。
- [ ] 步骤 3：实现全等指纹过滤、Warm 优先、兼容候选轮询及 CR 固化；运行中不自动跨节点重试，避免孤儿 Task。调用方亲和与系统恢复选点冲突时不得扩大可访问节点集合，按授权范围拒绝而非绕过。
- [ ] 步骤 4：至少两台同构兼容节点验证 Warm/cold 路径；一台受控不兼容环境验证拒绝。不能通过修改业务节点运行时/标签制造失配；无合适节点时跨节点项 Blocked。
- [ ] 步骤 5：记录节点 fingerprint、选点理由、artifact 下载量和身份隔离证据；不承诺“秒级”指标。

### 任务 8：删除、进行中恢复保护和孤儿清理（P3）

**文件：** 修改 snapshot finalizer/controller、BatchSandbox restore owner、agent artifact/warm、Server delete/reconcile 及相邻测试；新增残留 artifact 持久记录/告警。

**接口：** Finalizer `sandbox.opensandbox.io/vm-snapshot-artifact-cleanup`。模板级 restore 准入与 deletionTimestamp 检查必须有一致的串行化点：先持久化 active restore 引用再启动导入，删除方复查引用后才能清对象。只做“先 list 再 delete”不能保证无竞态。保留 CR UID 和资源版本检查；需要新 active-reference 字段时加法修改类型并生成。

- [ ] 步骤 1：写 `TestDeleteDuringRestoreAdmissionReturnsConflict`、`TestConcurrentRestoreAndDeleteCannotLoseArchive`、`TestDeleteObject404IsSuccess`、`TestDeleteTimeoutKeepsDeletingRecord`、`TestArtifactOnlyCleanupDoesNotRequireImage`、`TestCleanupFailurePersistsResidualBeforeRemovingFinalizer`。
- [ ] 步骤 2：Go finalizer/agent tests、Server delete/recovery focused 先 FAIL，覆盖两种交错顺序与重复请求。
- [ ] 步骤 3：实现 409 保护、WarmMapping 级联/lease 清理、快照独占 artifact 幂等删。S3/GCS 删除失败有限重试，残留对象写入独立、持久可审计记录后才可按政策释放 finalizer；不可只留将随 CR 删除的 condition。SQLite 仅在确认 CR 不存在后删行/返回 204。
- [ ] 步骤 4：验证 controller/agent 重启、节点消失、对象存储不可用、删除中恢复拒绝、已 Running 实例不受模板删除影响；GC 限定本系统对象前缀/UID，不扫描删除其他工作负载 content。
- [ ] 步骤 5：审阅无泄漏/不误删证据和人工残留处置 runbook。

### 任务 9：公共消费者、Apifox 和四故事可复现测试（P4）

**文件：** `specs/sandbox-lifecycle.yml`、受影响 `sdks/`/`cli/`、`tests/api/osep0015/`、用户与运维文档。先读 `sdks/AGENTS.md`、CLI README，再选择已有生成/测试命令，不凭空编造各语言命令。

- [ ] 步骤 1：补 contract 断言：VM 202 不被 SDK 当错误；轮询 Creating→Ready/Failed；artifact/sizeBytes/errorCode 可解码；Rootfs 201、普通 create 202 保持；warm API 可调用。
- [ ] 步骤 2：运行受影响语言 focused 测试，确认未支持字段/202/warm 的真实缺口 FAIL；已有绿项不重写。
- [ ] 步骤 3：更新 source spec 后生成消费者；Apifox 导入完整 bundle，验证 paths 非空、所有 `$ref` 可展开、auth header 正确。环境包含 baseUrl、snapshotId、sourceSandboxId；key 用 secret，不提交。推送/导入共享 Apifox 项目需明确授权；默认交付本地可导入文件。
- [ ] 步骤 4：输出 Apifox 断言：202+Location+类型、轮询终态、digest 格式、资源失配400、模板删除/失败404、恢复 Running、Warm Ready、删除竞态409。API 200/202/Ready 只是控制面证据，进程 nonce/Task/lease 必须由真实 harness 补证。若只能 Pod 内 HTTP 测试，报告“live HTTP”，不能写“Apifox 已通过”。
- [ ] 步骤 5：交付每种受影响 SDK/CLI 的已测/未测清单，不因 Server 测试绿就宣称全语言兼容。

### 任务 10：219 安全发布与 canary 隔离（P4）

**文件：** 新增 `docs/kubernetes/vm-snapshot-operations.md`；修改 Helm values/templates、Kustomize、Makefile；新增 `kubernetes/test/vm_snapshot/deployment_test.go`。

**目标 Make 入口（本任务新增，不是现有命令）：** `vm-snapshot-preflight` 只读并备份；`vm-snapshot-render` 本地渲染；`vm-snapshot-dry-run` 显式指定 kubecontext/namespace；`vm-snapshot-deploy-canary` 必须显式 opt-in，不设默认集群；`vm-snapshot-verify-baseline` 对比资源。镜像构建使用 Make target，tag+digest 固定，push 需要授权。不能直接对 219 执行通用 `make deploy`/`helm-install` 覆盖既有配置。

- [ ] 步骤 1：写 `TestDefaultChartDoesNotDeployAgentOrEnableVM`、`TestAgentSecretNotMountedIntoServerOrController`、`TestDeploymentRequiresExplicitContextAndCanaryNamespace`、`TestAdmissionFailureStopsFurtherSteps`；shell/Make 用测试 kube client/fake command 验证调用序列。
- [ ] 步骤 2：运行 chart/部署逻辑测试看到缺失门禁 FAIL；Helm 渲染不能访问真实集群。
- [ ] 步骤 3：实现并在授权后严格按以下 runbook 执行：
  1. 确认 kubecontext 指向 219，记录 namespace、组件 selector 与全部目标对象；不使用猜测 selector。
  2. 保存 Deployment/ReplicaSet/DaemonSet/Pod UID、imageID、restartCount、readiness、CRD、RBAC、ConfigMap、Helm revision/values；Secret 仅记录引用，备份加密受控，不输出明文。
  3. 核实实际 RuntimeClass/BOM、containerd socket、存储、镜像拉取、webhook endpoints、节点容量、repository 多副本可见性。
  4. 本地 render 与 diff；CRD/普通对象分别 server-side dry-run；检查 schema、RBAC 与 admission。新 CRD 尚未 Established 时不能声称对应 CR 已 server dry-run。
  5. 加法升级 SandboxSnapshot/BatchSandbox/WarmMapping CRD，等待 Established；再 dry-run 新字段样例和 status schema，确认无 pruning/unknown field。
  6. 仅在批准范围更新 OpenSandbox controller，默认 VM off；健康/admission 失败立即停止。agent 用独立 SA/RBAC，仅允许节点池部署，验证健康/任务禁用状态。
  7. 创建隔离测试 namespace、独立单写者 VM canary Server、专用 Service/配置；不修改既有业务 Server Service selector，不缩容业务 Deployment。
  8. canary Server 显式开启两个 VM 开关；仅创建本次测试源和恢复资源，运行任务 11。
  9. 验收通过不等于获准全量开放；现有多副本 Server 仍 off，待共享 repository、授权与发布门禁完成再逐步放行。
- [ ] 步骤 4：对照基线确认未授权业务 Pod UID/restartCount 不变；获准滚动更新的 OpenSandbox 组件单独列出预期 Pod 更换。不触碰 GPU webhook；任何 admission 失败终止流程，不改 failurePolicy 逃过检查。
- [ ] 步骤 5：保存镜像 digest、CRD schema hash、部署 diff、时间窗口、执行者、授权、回滚目标和验证输出为审阅/发布证据。

**回滚顺序：** 禁止新 VM 请求（create 与 restore 开关均关）→ 对正在执行任务先查源/新实例状态，不能直接杀 agent → 导出 CR/claim/result/残留 artifact 证据 → 仅回收此次创建且 UID 匹配的测试资源 → 按已保存版本回滚获准修改的 OpenSandbox 组件 → health/readiness/Rootfs/业务基线验证。**不删除或回退扩展 CRD schema**，避免丢失新字段/对象；不强删 finalizer，不删除业务 Pod，不回滚上游运行时。若回滚组件不认识新 CR，先保留新 controller 的清理能力，等任务静止后再回滚。

### 任务 11：完整验收、故障恢复与性能基线（P4）

**文件：** 完善 `kubernetes/test/vm_snapshot/` 真实 e2e、`tests/api/osep0015/`、运维指南；报告输出到访问受控的证据目录，不把内存 archive 入库。

- [ ] 步骤 1：先为证据汇总器写 `TestMockEvidenceCannotPassRealAcceptance`、`TestSkippedCanaryBlocksCompletion`、`TestMissingWarmOrCrossNodeEvidenceBlocksFullOSEP`、`TestBusinessBaselineChangeFailsRelease`。报告状态只允许 PASS/FAIL/BLOCKED/NOT_RUN，不能将 SKIP 算 PASS。
- [ ] 步骤 2：运行汇总器测试看到上述不完整证据被错误接受的 FAIL，再实现严格判定。
- [ ] 步骤 3：执行验收矩阵并记录命令、目标、退出码、断言数、CR UID、Pod UID、runtime/agent 日志、URI/digest/size、进程 nonce 与时间：

| 类别 | 必测项 | 合格证据 |
| --- | --- | --- |
| 兼容 | Rootfs snapshot/pause/resume、普通 create、旧 DB migration | focused + 全套回归，旧行为不变 |
| 创建 | VM 202→Creating→Ready、失败、15m 超时、源消失、重复 claim | live API+CR+agent+runtime+archive；源继续运行 |
| 恢复 | 模板 Ready 检查、资源继承/不等、runtime 不等、缺失 metadata | 失败前不创建运行中实例，稳定错误码 |
| 连续性 | 内存 nonce、计数续行、可写层、源删除后恢复、多实例 | 非磁盘重建的状态、标准 Pod、独立身份、execd 正常 |
| 存储 | S3/GCS 上传下载、损坏/缺失 archive、磁盘不足 | digest/size、稳定失败、源无损 |
| 预热 | Warm、重复 Warm、lease、缺 content 自愈 | 无 VM 启动；恢复跳过下载可观测 |
| 调度 | Warm 优先、cold 兼容节点、空/失配候选、跨节点 | 指纹/选点记录；不兼容不冷启动 |
| 删除 | 创建中/恢复中冲突、级联清理、残留记录、重复删除 | finalizer 收敛；不依赖 image 字段清 artifact |
| 恢复力 | Server/controller/agent 重启、runtime 重启、GC | 专用环境真实状态对账，不重复启动/误写终态 |
| 发布 | admission 失败停止、开关关闭、版本回滚 | 业务 Pod UID/restartCount 不变；无上游修改 |

- [ ] 步骤 4：性能只在专用/批准容量执行 ≥4GB 单实例：记录 VM 实际停顿、checkpoint 总时长、上传下载量、cold/warm restore 到 execd 的延迟、峰值磁盘/内存。先建基线，不承诺未测“秒级”。禁止对共享 219 盲目压测或重启运行时。
- [ ] 步骤 5：汇总每个用户故事/每个阶段结果及阻塞。任一 required 项 Blocked/Not Run 不得宣称全量完成；带独立审查、故障/回滚、Rootfs 与消费者证据才允许发布结论。

## 4. 验证命令与使用规则

以下为现有命令；在仓库 worktree 根执行（或从当前 `server/` 使用相应父目录路径），不要切回原始 checkout。

```bash
# Server focused / full
uv run --directory server pytest tests/test_snapshot_models.py tests/test_snapshot_repository_sqlite.py tests/test_k8s_snapshot_runtime.py tests/test_snapshot_service.py tests/test_snapshot_restore.py tests/test_routes_snapshots.py -q
uv run --directory server ruff check
uv run --directory server pytest

# Kubernetes focused / generation / envtest full
# 若 Go 版本不支持 -C，从 worktree 的 kubernetes/ 内执行等价命令
go -C kubernetes test ./apis/sandbox/v1alpha1/...
go -C kubernetes test ./internal/controller/ -run 'Snapshot|Restore' -count=1
make -C kubernetes manifests generate
make -C kubernetes test

# docs，需已安装 pnpm 与 frozen-lockfile 对应依赖
pnpm --dir docs docs:build

# diff 与边界（必须同时检查 untracked 文件，diff 不包含它们）
git diff --check
git status --short
git diff --name-only -- containerd kata-containers firecracker
```

`test-vm-capability`、agent build、真实 e2e、发布与 baseline Make target 在各任务完成前不存在，**不得把它们写成已运行/已通过命令**。完整 `go test ./...` 会涉及环境型 e2e，使用 envtest/独立 Kind 测试目标并分开报告真实集群测试。缺 WSL/envtest/Docker/节点/凭据时标记环境阻塞，不能改测试断言绕过。

每个实施任务保留 RED → 最小实现 → GREEN 证据；最终跑全量 Server 与适用 Kubernetes 套件。测试失败先定位代码/环境边界，不混修 unrelated baseline。生成物校验应对比生成前后，不能用“工作树已有预期新 CRD diff”误报生成漂移。

## 5. 覆盖映射与交付门

| OSEP 章节/能力 | 本计划任务 |
| --- | --- |
| 四故事/标准 Pod/现成 runtime 边界 | 0、1、5、6、7 |
| SandboxSnapshot/BatchSandbox/WarmMapping 合同 | 1、3、5、6 |
| API/SQLite/周期对账 | 1、2、9 |
| checkpoint-agent/真实 archive | 0、3、4 |
| 真实恢复/新身份/源独立/嵌套拒绝 | 0、1、5 |
| Warm lease/磁盘防线/幂等/漂移 | 4、6、7、8 |
| 指纹/心跳/亲和/跨节点 | 0、4、7 |
| 删除/finalizer/进行中 restore 保护 | 2、8 |
| 稳定错误/集中超时/配置/凭据 | 1、3、4、5、6、10 |
| SDK/CLI/文档/Apifox | 9 |
| 迁移/219/业务安全/回滚 | 2、10、11 |
| 六项 canary/性能/故障 | 0、5、11 |

**明确的暂停点：** P0 无合法标准 Pod restore 集成；需要改上游；高权限或对外发布未获授权；多副本持久化不一致而准备全量启用；无法在隔离环境做危险故障测试。这些都应报告阻塞，不把尚未确定的 runtime API 伪装成完整可执行代码计划。

**最终交付包：** source spec + 实现/生成物 + 单元/合约/Mock/live/真实 VM 分层报告 + BOM binding + 四故事 API 用例 + 镜像 digest + 219 基线/部署/回滚记录 + 所有未验收项。本文不是一张“全部勾完即可成功”的清单；每个勾选必须对应可检查证据。
