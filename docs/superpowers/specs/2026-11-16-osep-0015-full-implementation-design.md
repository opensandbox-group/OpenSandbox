---
title: OSEP-0015 全量实现详细设计
description: 从现有 Phase 1 控制面到真实 VM 快照、恢复、预热和亲和调度的门控实施设计
---

# OSEP-0015 全量实现详细设计

## 1. 概述

### 1.1 文档信息

| 项目 | 内容 |
| --- | --- |
| 文档 | OSEP-0015 Kata/Firecracker VM 快照与恢复全量实现设计 |
| 版本 | v1.0 |
| 日期 | 2026-11-16 |
| 状态 | 待实施；Phase 1 控制面部分已存在，真实数据面未完成 |
| 规范依据 | `oseps/0015-kata-vm-snapshot-pause-resume.md` |
| 实施范围 | 仅 OpenSandbox 仓库；不修改 containerd、kata-containers、Firecracker |

### 1.2 当前实现与缺口

| 能力 | 当前状态 | 证据/落点 | 结论 |
| --- | --- | --- | --- |
| Rootfs snapshot | 已实现 | `server/opensandbox_server/services/snapshot_service.py`、既有 controller | 保持同步兼容，不重构语义 |
| VMSnapshot API 字段 | 已实现 | `server/opensandbox_server/api/schema.py`、`specs/sandbox-lifecycle.yml` | 继续保持加法兼容 |
| `202 + Creating` 合同 | 已实现于 Server 路由/模型 | `server/tests/test_routes_snapshots.py` | 仅表示受理，不表示 VM checkpoint 成功 |
| VMSnapshot CR 提交 | 已实现 | `server/opensandbox_server/services/k8s/snapshot_runtime.py` | 依赖线上 CRD 接受新字段 |
| CR → Server 状态映射 | 已实现 | `inspect_snapshot`、`_vm_snapshot_status_from_cr` | 需补齐周期对账与并发语义 |
| SQLite metadata | 已实现 | `server/opensandbox_server/repositories/snapshots/sqlite.py` | 作为展示/映射缓存，CR 是 VM 状态权威 |
| SandboxSnapshot VM 字段 | 已存在于本地类型 | `kubernetes/apis/sandbox/v1alpha1/sandboxsnapshot_types.go` | 必须生成并部署 CRD |
| Mock restore | 有独立控制面模型 | `server/opensandbox_server/services/k8s/mock_restore.py` | 不证明生产 controller 已接入恢复，更不证明真实 Pod/Task 恢复 |
| checkpoint-agent | 未实现 | 无 `cmd/checkpoint-agent` | 真实数据面阻塞 |
| artifact exporter/object storage | 未实现 | 无 S3/GCS adapter | 真实 archive 阻塞 |
| containerd/Kata/Firecracker checkpoint | 未验证 | 当前仓库无上游改动 | 必须先通过 Phase 0 canary |
| 真实 restore | 未实现 | 无 `RestoreTask` adapter | 不能宣称真实恢复 |
| WarmMapping/预热/亲和 | 未实现 | 现有 chart 无 agent/CR | 放到真实数据面后续阶段 |
| 219 线上 CRD/controller | 不匹配 | 线上 CRD 拒绝 `spec.policy`、`spec.runtimeClassName` | 先升级 OpenSandbox CRD/controller，不能直接启用 VM |

以上“已实现”仅指本次已读源码存在相应分支，不是本轮测试通过结论。219 状态来自此前会话的现场记录，实施前必须重新采集，不能当作实时集群状态。

Phase 1 仍需收口：周期对账、恢复前权威 CR 读取、异步删除完成确认、默认 execd init container/emptyDir 与 Alpha 单容器约束冲突、生产 controller 对 restore marker 的消费，以及多副本 Server 的 SQLite 可见性。不能把这些列为已完成。

### 1.3 设计目标

1. 保持 Rootfs/OCI snapshot、普通 sandbox、现有 pause/resume 的既有行为。
2. 让 VMSnapshot 从 API、CRD、controller、agent、artifact、restore 形成可观测且可回滚的状态链路。
3. 任何 `Ready` 或 `Running` 的真实 VM 结论都必须有真实 checkpoint archive、runtime API、Task restore 和进程健康检查证据。
4. 真实 VM 能力默认关闭；Phase 0、CRD、RBAC、agent、存储和恢复门禁未全部满足时，稳定失败而不是伪成功。
5. 所有代码、测试、CRD、Helm、文档变更仅位于 OpenSandbox 仓库。

### 1.4 关键决策

| 决策 | 方案 | 原因/影响 |
| --- | --- | --- |
| 上游边界 | 只通过现成 containerd/Kata/Firecracker API 或配置适配 | 不修改、fork 或重构上游；若现成 API 不足，流程停在阻塞门 |
| 控制面权威 | `SandboxSnapshot` CR 是 VM 状态权威；SQLite 保存公共 ID 和展示缓存 | Server 重启或缓存延迟不应把 Creating 误报成 Failed/Ready |
| 创建语义 | VMSnapshot 请求返回 `202 + Creating`；Rootfs 保持既有终态响应 | GB 级 archive 不阻塞 API，也不破坏旧客户端 |
| 执行边界 | checkpoint-agent 运行在 Kata 节点，通过 containerd 客户端操作运行时 | agent 不直连 Firecracker，不解析私有快照格式 |
| artifact | 不可变、按 digest 标识的 OCI checkpoint archive；对象存储由 agent 访问 | controller/server 不持有对象存储凭据 |
| restore owner | BatchSandbox controller 的 `restoreFromSnapshot` 分支拥有恢复实例 | 避免 Snapshot controller 与 workload controller 双重创建 Pod |
| 真实开关 | `enable_vm_snapshot=false` 默认值；restore 另设独立门禁 | 允许控制面部署而不暴露未验证数据面 |
| 回滚 | 先关闭开关，再停止新请求，最后回滚 OpenSandbox Deployment/controller/agent | 不删除业务 Pod，不修改上游运行时 |

## 2. 系统架构

### 2.1 目标架构（不是当前已部署拓扑）

```mermaid
flowchart LR
    Client[SDK / CLI / API 调用方]
    Server[OpenSandbox Server\nFastAPI + Snapshot Service]
    SQLite[(SQLite\n公共 ID / metadata cache)]
    SnapshotCR[SandboxSnapshot CR\nVM 状态权威]
    BatchCR[BatchSandbox CR\n恢复实例 owner]
    Controller[OpenSandbox Controller\n快照/恢复 reconcile]
    Agent[checkpoint-agent\n节点 DaemonSet]
    Runtime[containerd API\nKata shim / Firecracker]
    Store[(S3 / GCS\nOCI checkpoint archive)]
    Pod[Kata Pod / microVM]

    Client -->|HTTP| Server
    Server --> SQLite
    Server -->|create / inspect / delete| SnapshotCR
    Server -->|restoreFromSnapshot| BatchCR
    SnapshotCR --> Controller
    BatchCR --> Controller
    Controller -->|CR status / claim| Agent
    Agent -->|Checkpoint / Import / RestoreTask| Runtime
    Runtime --> Pod
    Agent -->|upload / download / digest| Store
    Controller -.->|状态回写| SnapshotCR
    Server -.->|周期对账| SQLite
```

### 2.2 真实与 Mock 边界

- **Mock/控制面证据**：API 请求、`202 + Creating`、CR 状态迁移、SQLite 对账、restore marker、资源/指纹拒绝、Mock restore 状态机。
- **真实数据面证据**：containerd `Container.Checkpoint` 返回成功、archive 实体存在且 digest/size 一致、兼容节点 `Import` 成功、`RestoreTask(WithTaskCheckpoint)`/等价现成 API 启动成功、恢复进程继续运行、execd 健康检查通过。
- Mock backend 不得填充真实 artifact URI、真实 digest、真实 runtime fingerprint，也不得把 Mock `Running` 作为真实 VM 恢复证明。

### 2.3 部署单元

| 部署单元 | 位置 | 职责 | 阶段 |
| --- | --- | --- | --- |
| Server Deployment | `opensandbox-system` | API、SQLite、CR 提交和对账 | Phase 1 起 |
| Controller Deployment | `opensandbox-system` | SandboxSnapshot/BatchSandbox reconcile | Phase 1 起 |
| checkpoint-agent DaemonSet | Kata/Firecracker 节点池 | checkpoint/export/import/restore/warm | Phase 2 起，默认不接收真实任务 |
| Object storage | S3/GCS | 保存不可变 archive | Phase 2/3 |
| SandboxSnapshot CRD | Kubernetes API | 快照期望/状态合同 | Phase 1 起 |
| WarmMapping CRD | Kubernetes API | 节点预热映射 | Phase 3 |

## 3. 功能设计

### 3.1 创建快照流程

1. Server 查询源 sandbox，只有 `Running` 且满足 Alpha 拓扑约束（1 Pod、1 主容器、无 sidecar/init/PVC/hostPath/设备直通）才能继续。
2. 普通 sandbox 保持 Rootfs 路径。当前代码缺省按 Rootfs 处理；本流程在运行时验证阶段显式发送 `snapshotType=VMSnapshot`。OSEP 原文要求缺省按源 runtimeClass 自动选择，这是未完成的合同对齐项，不是已批准的规格变更。门禁关闭时 VM 请求不得提交 CR；同步 HTTP 语义须在任务 1 中与 source spec、Server 和测试统一，不能把“返回 Failed 对象”描述成“已经返回 HTTP 400”。
3. Server 生成稳定 CR 名 `osb-snap-<stable-hex(snapshotId)>`，创建 `SandboxSnapshot`，写入 `policy.type=VMSnapshot`、源 sandbox 和 runtime class。
4. Server 立即返回 `202`、`Location` 和 `status.state=Creating`。
5. controller 将 `Pending` 推进到 `Committing`，解析源 Pod/node，等待 agent 认领。
6. agent 通过 containerd API checkpoint，导出 archive，计算 SHA-256/size，上传对象存储并回写 status。
7. 只有 archive 上传和校验通过后才能置 `Succeed`；失败置 `Failed + errorCode`。
8. Server GET 或周期对账读取 CR 终态并更新 SQLite；CR 缺失、删除中、状态不合法必须保守处理。

```mermaid
sequenceDiagram
    participant C as Client
    participant S as Server
    participant CR as SandboxSnapshot CR
    participant O as Controller
    participant A as checkpoint-agent
    participant R as containerd/Kata
    participant B as S3/GCS

    C->>S: POST /sandboxes/{id}/snapshots
    S->>S: validate Running + VM gate + topology
    S->>CR: create policy=VMSnapshot
    S-->>C: 202 Creating + Location
    O->>CR: Pending -> Committing
    A->>CR: claim(node/source)
    A->>R: Container.Checkpoint
    R-->>A: checkpoint content
    A->>B: upload archive + sha256
    A->>CR: Succeed + artifact + fingerprint + resources
    C->>S: GET /snapshots/{id}
    S->>CR: inspect/reconcile
    S-->>C: Ready or stable Failed
```

### 3.2 恢复流程

1. Server 根据 `snapshotId` 读取 CR，而不是只信 SQLite。
2. 只有 `phase=Succeed` 且未删除的 VMSnapshot 才可恢复；`Pending/Committing/Failed/Deleting` 统一拒绝，不创建普通 image 恢复。
3. CPU、memory、runtimeClassName 缺省继承模板固化值；缺失、非法、负值或不完整的固化元数据必须拒绝。显式资源/runtimeClass 不等依 OSEP 返回 HTTP 400；目标节点完整指纹不等返回 `RUNTIME_INCOMPATIBLE`。当前 resolver 使用 HTTP 409，需在任务 1 中按规格收口并记录兼容影响。调用方提交的 expected fingerprint 不能代替 agent 采集的目标节点指纹。
4. Server 创建新的 BatchSandbox，写入 `restoreFromSnapshot=<snapshotId>` 和恢复元数据；实例拥有新的 sandbox/container/task/hostname/network identity。
5. controller 选择指纹兼容节点；WarmMapping 仅作为软偏好，不能绕过 digest/指纹校验。
6. agent 下载/导入 archive，经 Phase 0 已证明的现成启动集成调用 restore；不得调用 Firecracker snapshot API。直接旁路 kubelet 创建/替换 Task 可能与 CRI 状态冲突：若没有可复现的标准 Pod 启动衔接机制，本流程立即 Blocked，不将裸 containerd 实例替代为产品沙箱。
7. Task 启动后执行 execd 健康检查；成功才将 sandbox 置 `Running`，否则清理新实例并置 `Failed`。

### 3.3 预热与亲和调度

- WarmMapping 是 Phase 3 能力，创建 `(snapshot, node)` 映射，状态为 `Pending|Ready|Failed`。
- Warm 只下载、校验、导入和建立 content lease，不创建容器或启动 microVM。
- 恢复节点必须满足 runtime fingerprint 全量相等；Warm Ready 是优先级，不是兼容性替代物。
- 标记 Ready 但 content 已被 GC 时，agent 现场校验失败并回退到兼容节点冷下载路径；若无法下载则失败。

### 3.4 删除流程

- Creating/Committing 中删除返回 `409`，避免与 checkpoint 竞态。
- Ready/Failed 删除由 CR finalizer 协调 artifact 和 WarmMapping 清理；删除是幂等的。
- controller 不持有对象存储凭据；删除任务由 agent 执行，失败记录残留对象并告警，不能让 CR 永久卡死。
- 进行中的恢复实例尚未 Running 时删除模板返回 `409`；已 Running 实例不依赖 archive。

### 3.5 状态映射

| CR 状态 | 公共 Snapshot 状态 | 允许恢复 |
| --- | --- | --- |
| 无 phase/Pending | Creating | 否 |
| Committing | Creating | 否 |
| Succeed + artifact 完整 | Ready | 是 |
| Failed | Failed | 否 |
| deletionTimestamp | Deleting | 否 |
| CR 确认不存在但 SQLite 为 Creating | Failed，记录关联对象丢失，不自动重新 checkpoint | 否 |
| Kubernetes 暂时不可读 | 不推进终态；保留最后状态并告警/重试 | 否；恢复准入 fail closed |

### 3.6 稳定错误码

| 错误码 | 触发条件 | HTTP/状态 |
| --- | --- | --- |
| `CAPABILITY_NOT_SUPPORTED` | 开关关闭、运行时/拓扑不支持 | 创建失败；不重试 |
| `RUNTIME_INCOMPATIBLE` | 目标 runtime fingerprint、CPU 特性不匹配 | 不选点 / Restore Failed；同步可判定时按规格/API 合同映射 |
| 参数不匹配 | 显式 CPU/memory/runtimeClass 与固化值不同 | OSEP 要求 HTTP 400；当前 HTTP 409 差异在任务 1 对齐 |
| `CHECKPOINT_FAILED` | containerd checkpoint 失败 | Snapshot Failed |
| `CHECKPOINT_TIMEOUT` | Committing 超过 15 分钟 | Snapshot Failed |
| `ARTIFACT_UPLOAD_FAILED` | 对象存储上传失败 | Snapshot Failed |
| `ARTIFACT_DIGEST_MISMATCH` | 上传/下载校验不一致 | Failed；告警 |
| `IMPORT_FAILED` | containerd 导入失败 | Restore Failed |
| `RESTORE_FAILED` | Task restore/start 失败 | Restore Failed |
| `RESTORE_HEALTH_CHECK_FAILED` | execd 不健康 | Restore Failed |
| `SNAPSHOT_SOURCE_NOT_FOUND` | 源 Pod/沙箱消失 | Snapshot Failed |
| `SNAPSHOT_NOT_FOUND` | 不存在、Failed 或删除中模板 | API 404 |

## 4. 数据结构与核心 Interface

### 4.1 VM snapshot metadata

```python
@dataclass(frozen=True)
class SnapshotArtifact:
    uri: str
    digest: str          # sha256:<hex>
    size_bytes: int

@dataclass(frozen=True)
class RuntimeFingerprint:
    runtime_class_name: str
    kata_commit: str
    kata_patch_set_digest: str
    firecracker_version: str
    guest_kernel_digest: str
    guest_rootfs_digest: str
    kata_agent_digest: str
    containerd_version: str
    runtime_config_digest: str
    cpu_feature_set: str

@dataclass(frozen=True)
class SnapshotRestoreTemplate:
    snapshot_id: str
    artifact: SnapshotArtifact
    runtime_fingerprint: dict[str, str]
    resources: dict[str, str]
    runtime_class_name: str
```

字段必须由 agent/CR status 固化；Server 不允许调用方伪造 digest、fingerprint 或资源基线。

### 4.2 OpenSandbox 侧稳定端口

节点执行器采用 Go，Server 仍通过 CR 协作，不新增 Python executor 或自定义远程 RPC。以下为目标协议语义；确切 containerd 导入路径、调用参数和归档闭包由 Phase 0 的 `runtime-binding.md` 锁定，不能在未知时写出伪实现。

| 端口 | 输入 | 输出/责任 |
| --- | --- | --- |
| Runtime checkpoint | context、源 Pod UID、container ID、runtime namespace、操作 ID | 返回 checkpoint content descriptor；确认源继续运行；不直接写业务终态 |
| Runtime restore | context、新 Pod UID、由 CRI 管理的目标身份、descriptor、操作 ID | 通过已验证启动集成恢复；失败不自动冷启动 |
| Artifact put/get/delete | context、快照专属对象键、reader/descriptor、预期 SHA-256/size | 流式上传/下载/删除；上传未完成不发布；404 删除成功；网络错误可有限重试 |
| Warm | context、完整模板元数据、节点、操作 ID | 校验、导入并持有 lease；不创建 Container/Task/VM |

实现这些端口的类型放在 `kubernetes/internal/checkpoint-agent/contracts.go`。端口不得泄漏第三方私有类型；具体客户端只存在于 agent adapter 中。每个操作接收可取消 context、持久化的操作身份；完成回写必须验证 CR UID、generation 和 claim 仍匹配。CR 是至少一次交付，不是 exactly-once runtime RPC；claim 过期但执行结果未知时先对账，禁止盲目重放 checkpoint/restore。

### 4.3 CRD 合同

`SandboxSnapshot.spec`：

- `sandboxName`：源 BatchSandbox。
- `policy.type`：省略按 Rootfs 兼容；`VMSnapshot` 显式启用 VM 轨道。
- `runtimeClassName`：源 runtime class，作为校验输入。

`SandboxSnapshot.status`：

- `phase`、`conditions`、`sourcePodName`、`sourceNodeName`；
- `artifactUri`、`artifactSizeBytes`、`archiveSha256`；
- `runtimeFingerprint`、`resources`、`errorCode`。

所有字段均为加法扩展；修改 `kubernetes/apis/` 后必须运行 `make manifests generate`。

## 5. 数据库设计

### 5.1 SQLite 角色

SQLite 不是 VM checkpoint 的权威存储，只保存公共 API 所需的 snapshot record、CR 映射和最近一次状态。VM artifact 内容不写入 SQLite。

### 5.2 逻辑字段

| 字段 | 说明 |
| --- | --- |
| `id` | 公共 snapshot ID，唯一 |
| `source_sandbox_id` | 源 sandbox |
| `snapshot_type` | Rootfs/VMSnapshot |
| `status` | Creating/Ready/Failed/Deleting |
| `restore_config` | JSON；保存 artifact、fingerprint、resources、runtime class |
| `error_code` | 稳定机器错误码 |
| `created_at/updated_at` | 展示和对账时间 |

旧 Rootfs 数据缺少 VM 字段时按兼容默认值读取；迁移采用启动时检查列并 `ALTER TABLE`，不重建旧表。

### 5.3 事务与对账

- 创建：先写 Creating record，再提交 CR；CR 提交失败时同一请求将记录置 Failed。
- 对账：读取 CR 后以 `update_if_state(current=Creating)` 写终态，避免旧 worker 覆盖新状态。
- 删除：先标记 Deleting，再请求删除 CR；只有确认 CR finalizer 清理收敛、对象已不存在后才删除 SQLite 行并返回 204。当前 runtime 仅发起删除、不等待 CR 消失，这是待实现项。请求等待超时不返回伪 204，保留 Deleting 供后续 GET/重入/后台对账。
- 服务重启：恢复任务不重复提交已存在的 VM CR；周期 reconcile 继续观察。
- SQLite 状态和 CR 冲突时，VM 轨道优先信任 CR；无法读取 CR 时保持保守状态并告警。
- 多副本：实施前核实每个 Server Pod 的 repository 类型、数据库路径及卷。禁止假定两个 Pod 的本地 SQLite 自动共享，也不把 SQLite 文件放到未经验证的共享网络盘。验收使用隔离、单写者的 VM canary Server，不缩容现有业务 Server。面向现有多副本发布前，必须证明既有共享 repository 能力或通过评审增加共享持久化实现；否则多副本 VM 能力保持关闭，不宣称高可用完成。

## 6. API 设计

| 方法 | 路径 | 语义 | 关键响应 |
| --- | --- | --- | --- |
| POST | `/v1/sandboxes/{sandboxId}/snapshots` | 创建 Rootfs 或 VMSnapshot | Rootfs `201`；VM 受理 `202 + Creating` |
| GET | `/v1/snapshots/{snapshotId}` | 查询状态和 metadata | `200`；Creating 可实时查 CR |
| GET | `/v1/snapshots` | 列表/过滤/分页 | `200` |
| DELETE | `/v1/snapshots/{snapshotId}` | 删除模板 | `204`；Creating/恢复竞态 `409` |
| POST | `/v1/sandboxes` | `snapshotId` 恢复 | `202`；显式资源/runtimeClass 不匹配 `400`，非法模板按 OSEP 映射 |
| POST | `/v1/snapshots/{snapshotId}/warm` | Phase 3 预热 | `202` |
| GET | `/v1/snapshots/{snapshotId}/warm` | Phase 3 查询预热 | `200` |

请求/响应规则：

- `snapshotType` 为可选枚举 `Rootfs|VMSnapshot`；最终按 OSEP 缺省自动识别源 runtimeClass，普通源仍为 Rootfs。识别必须基于配置/BOM 的允许列表，不能仅判断 RuntimeClass 名字包含 kata。Kata 显式 Rootfs、普通源显式 VM 均拒绝，不依赖 15 分钟超时兜底。
- `image` 与 VM `snapshotId` 互斥；VM restore 不把 checkpoint 当普通 OCI image 传给调用方。
- `artifact`、`runtimeFingerprint`、`errorCode` 仅在适用状态返回。
- 所有 API 仍使用 `OPEN-SANDBOX-API-KEY`；不新增旁路认证。

## 7. 非功能设计

### 7.1 安全

- agent 只调度到标记的 Kata/Firecracker 节点；containerd socket、临时目录和对象存储 Secret 最小挂载。
- Server/controller 不持有 S3/GCS Secret；agent 使用独立 ServiceAccount/RBAC。
- tenant/source sandbox/snapshot ID 在 Server 与 CR 层均校验，禁止跨源复用已有 CR。
- agent 挂载 containerd socket 与专属 scratch hostPath 是目标方案的高权限边界，必须单独部署审查并授权，不能因为已有设计就视为已授权。socket 的文件只读挂载并不使 containerd API 只读。不得挂载宿主根目录、旁路 webhook 或影响其他容器。

### 7.2 可观测性

所有 API、CR、agent 日志携带 `snapshotId`、`sandboxId`、`nodeName`、`claimId`。至少提供：

- checkpoint/上传/下载/import/restore/warm 延迟和结果计数；
- artifact size、digest mismatch、timeout、runtime incompatible；
- agent claim 冲突、CR 对账延迟、孤儿临时文件；
- restore health check 失败和源 VM 状态未确认告警。

### 7.3 容量与超时默认值

| 配置 | 默认值 | 说明 |
| --- | --- | --- |
| committing timeout | 15m | checkpoint + export + upload |
| restore timeout | 15m | download/import/restore/start |
| warm timeout | 15m | 单节点预热 |
| pod pending timeout | 10m | 恢复 Pod 调度等待 |
| heartbeat TTL | 5m | 节点 fingerprint 有效期 |
| disk headroom ratio | 2.0 | 导入前剩余空间至少为 artifact 2 倍 |

### 7.4 兼容与回滚

- 先部署 CRD/controller/agent，再升级 Server；Server 开关仍为 false。
- 任一 admission、readiness、image pull、RBAC、CRD schema 失败立即停止，不继续滚动更新。
- 回滚顺序：关闭 VM snapshot/restore 开关 → 停止新 VM 请求 → 保存并核对现有 Deployment/ReplicaSet/Pod UID/imageID/restartCount → 回滚 OpenSandbox Server/controller/agent → 验证 Rootfs/业务资源。
- 不删除、驱逐、cordon、drain 或重启现有业务 Pod；不修改 containerd/Kata/Firecracker。

## 8. 分阶段实现与验收

本节为工作包拆分，不重新定义 OSEP 原有 Phase 0–4：本节 Phase 2/3 对应 OSEP Phase 2，本节 Phase 4 对应 OSEP Phase 3，本节 Phase 5 的故障/性能验收对应 OSEP Phase 4。实施计划使用 P0–P4 保持与 OSEP 对齐。

### Phase 0：下游能力与 BOM 门禁

**目标**：只验证现成运行时，不改上游源码。

**必须证明**：

1. checkpoint-and-continue 后源 VM、进程和内存状态继续运行；
2. checkpoint 与可写层的并发一致性边界；
3. checkpoint → export → import → restore → start → execd health 的完整链路；
4. 清理源后仅凭 archive 在兼容节点恢复；
5. 同一模板恢复多个独立实例无身份冲突；
6. 在专用可销毁环境验证 controller/agent/containerd 重启后任务对账和收敛；不得在 219/221 共享业务节点重启 containerd。

此处存在原规格的前后依赖：agent 尚未开发时不能要求生产 agent 的重启验收。Phase 0 使用 OpenSandbox 侧最小 capability harness 证明运行时/Pod 集成并模拟执行器中断；真实 agent/controller 重启恢复须在 Phase 2 补验。缺少专用故障环境时第 6 项标记 Blocked，不以 Mock 替代。

**退出条件**：可复现 BOM、API/版本清单、归档格式和六项 canary 全部通过。任一失败为 `Blocked`，不进入真实 agent 开发。

### Phase 1：控制面（部分实现，待验证与收口）

交付 API、SQLite、CRD、VMSnapshot Creating/状态映射、restore marker、Mock restore、默认关闭门禁及测试。当前源码已有其中若干分支，但周期对账、权威 CR 读取、删除完成确认、Alpha Pod 拓扑、生产 restore marker 消费和多副本 SQLite 可见性仍需收口。退出条件是本地 server/controller focused suite、生成物检查和 Mock envtest 通过；不得写成真实 VM 验收。

### Phase 2：checkpoint-agent 与 artifact adapter

仅在 Phase 0 通过后实施。agent 通过稳定端口调用 containerd client，负责 source 定位、claim、checkpoint、runtime fingerprint、archive 上传、digest/size、状态回写、超时、取消、重试和孤儿清理。先实现本地/受控 artifact store contract，再接 S3/GCS；不把凭据放入 controller。

退出条件：真实节点单次 checkpoint archive 可验证、源继续运行、CR Succeed metadata 完整，agent 重启/重复 claim/超时可收敛。

### Phase 3：真实 restore

实现下载/校验/import、runtime/resource 兼容门禁、BatchSandbox restore owner、RestoreTask adapter、execd health、失败清理与重试边界。恢复失败不得将 sandbox 置 Running；模板保持 Ready。

退出条件：真实 archive 在兼容节点恢复进程状态并通过 execd；资源/指纹不匹配、损坏/缺失 archive、runtime 不可用均稳定失败。

### Phase 4：WarmMapping、对象存储生命周期与亲和调度

新增 WarmMapping CRD/controller、agent warm/import/lease、artifact GC/finalizer、节点 fingerprint heartbeat、Warm 优先调度与漂移自愈。退出条件：Warm/cold 双路径、digest 校验、GC/节点重装、跨节点兼容和不兼容拒绝均通过。

### Phase 5：219 受控集成与真实验收

按“基线采集 → server-side dry-run → CRD → controller → RBAC → agent → Server → 测试资源 → 清理”的顺序部署。所有测试资源必须使用独立名称/namespace；保留 `enable_vm_snapshot=false` 直到前置检查完成。验收同时记录 API、CR、agent、containerd、artifact、Pod、进程和健康检查证据。

## 9. 失败处理与回滚流程

```mermaid
flowchart TD
    Start[发现失败] --> Classify{失败边界}
    Classify -->|API/CRD/admission| Stop[停止后续部署]
    Classify -->|Controller/agent not Ready| Stop
    Classify -->|真实 checkpoint/restore| Disable[关闭 VM snapshot/restore 开关]
    Disable --> Quiesce[停止新 VM 请求，保留既有业务]
    Stop --> Baseline[核对 Deployment/RS/Pod UID/imageID/restartCount]
    Quiesce --> Cleanup[仅清理本次测试资源和临时 artifact]
    Baseline --> Rollback[回滚 OpenSandbox 组件]
    Cleanup --> Rollback
    Rollback --> Verify[health/readiness + Rootfs 回归 + 业务资源核对]
    Verify --> Report[报告根因、证据、未完成能力和下一步门禁]
```

回滚不得通过修改上游运行时、删除业务 Pod 或把失败状态改写为 Ready/Running 来“恢复”。

## 10. 代码目录与职责

仓库一级范围：

```text
opensandbox/
├── oseps/                         # 规格与设计依据
├── specs/                         # 公共 OpenAPI 合同
├── server/                        # FastAPI 控制面、SQLite、K8s adapter
├── kubernetes/                    # CRD、controller、Helm、envtest/Kind
├── docs/                          # 用户/运维文档与本实现计划
├── sdks/                          # 生成/手写客户端，需按合同验证
└── tests/                         # 跨语言 e2e
```

方案涉及目录：

```text
server/opensandbox_server/
├── api/                           #【修改】snapshot/restore schema 与路由状态码
├── config.py                      #【修改】VM/restore 开关与 timeout
├── repositories/snapshots/        #【修改】SQLite metadata migration
├── services/
│   ├── snapshot_models.py         #【修改】类型、artifact、fingerprint、resources
│   ├── snapshot_runtime.py        #【修改】稳定 runtime port
│   ├── snapshot_service.py        #【修改】CR 对账与状态转换
│   ├── snapshot_restore.py        #【修改】Ready 模板校验与 restore metadata
│   └── k8s/
│       ├── snapshot_runtime.py    #【修改】SandboxSnapshot API adapter
│       ├── kubernetes_service.py  #【修改】restoreFromSnapshot 入口
│       └── batchsandbox_provider.py #【修改】恢复 manifest

server/tests/                      #【修改】Server focused/contract tests，非包内子目录

kubernetes/
├── apis/sandbox/v1alpha1/
│   ├── sandboxsnapshot_types.go   #【修改】VM spec/status
│   ├── batchsandbox_types.go      #【修改】restore marker/status
│   └── warmmapping_types.go       #【新增】Phase 4 WarmMapping
├── internal/controller/
│   ├── sandboxsnapshot_*.go       #【修改】Rootfs/VM 分流与超时
│   ├── batchsandbox_*.go           #【修改】restore owner
│   └── warmmapping_controller.go  #【新增】Warm reconcile
├── cmd/checkpoint-agent/          #【新增】Phase 2 agent 入口
├── internal/checkpoint-agent/     #【新增】containerd/artifact/fingerprint adapter
├── charts/opensandbox-controller/ #【修改】agent、RBAC、配置
├── config/                        #【修改】生成 CRD/RBAC/Kustomize
└── test/                          #【新增/修改】Mock envtest 与真实前置验证
```

禁止出现的变更路径：`containerd/`、`kata-containers/`、`firecracker/`。

## 11. 风险与待确认事项

1. 当前 219 线上 CRD 仍为旧版本，不能接受本地 VM 字段；必须先完成 OpenSandbox CRD/controller 升级和 dry-run。
2. 当前没有 checkpoint-agent、artifact backend、真实 restore adapter；Phase 1 不能替代这些组件。
3. Kata/Firecracker 的 `Container.Checkpoint` 和 Task restore 支持必须由 Phase 0 BOM 证明；若需要修改上游才可实现，则本项目停在 Blocked，并向负责人报告。
4. Apifox 顶层 Spec 当前存在断链 `$ref`，正式 API 验收应先修复文档导出或以 219 `/openapi.json` 和可复现请求作为临时证据。
5. 真正启用前必须补齐 219/221 的非破坏性部署基线、admission 检查、回滚演练和业务 Pod 不变性证据。

## 12. 完成定义

只有同时满足以下条件，才能称为“OSEP-0015 全量完成”：

- Phase 0 六项真实运行时 canary 全通过且 BOM 可复现；
- Phase 1 API/CRD/controller/SQLite/Mock 回归通过；
- checkpoint-agent 在真实 Kata 节点生成并校验 archive；
- artifact 上传、下载、digest、GC 和失败清理可验证；
- 真实 restore 使用现成 containerd/Kata API，恢复进程并通过 execd health；
- 资源/runtime fingerprint/节点兼容性门禁生效；
- WarmMapping/预热/亲和调度与跨节点测试通过；
- 219 受控部署和回滚证据完整；
- Rootfs、普通 sandbox、现有业务资源无回归。

在上述任一项未完成时，只按证据逐项报告：Phase 1 尚有缺口则写“Phase 1 部分实现”；控制面验证齐备后可写“Phase 1 控制面已验证，真实 VM 数据面仍阻塞/未验收”；真实单节点通过而 Warm 未完成则分别列出。不能笼统写成全量完成。
