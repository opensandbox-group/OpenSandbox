---
title: Kata 运行时 VM 快照与完整快照平台
authors:
  - "@advengong"
creation-date: 2026-08-27
last-updated: 2026-08-27
status: provisional
---

# OSEP-0015: Kata 运行时 VM 快照与完整快照平台

<!-- toc -->
- [概述](#概述)
- [动机](#动机)
  - [用户故事](#用户故事)
  - [目标](#目标)
  - [非目标](#非目标)
- [需求](#需求)
- [方案总览](#方案总览)
  - [API 概览](#api-概览)
  - [Kubernetes 资源概览](#kubernetes-资源概览)
  - [系统架构图](#系统架构图)
  - [模块职责](#模块职责)
  - [与 OSEP-0008 的关系](#与-osep-0008-的关系)
  - [风险与应对](#风险与应对)
- [详细设计](#详细设计)
  - [1. 运行时链路](#1-运行时链路)
  - [2. SandboxSnapshot CR 扩展](#2-sandboxsnapshot-cr-扩展)
  - [3. WarmMapping CR](#3-warmmapping-cr)
  - [4. 公共 API 变更](#4-公共-api-变更)
  - [5. Server 侧变更](#5-server-侧变更)
  - [6. checkpoint-agent 节点执行器](#6-checkpoint-agent-节点执行器)
  - [7. 用户故事 1：创建快照](#7-用户故事-1创建快照)
  - [8. 用户故事 2：从快照恢复](#8-用户故事-2从快照恢复)
  - [9. 用户故事 3：快照预热](#9-用户故事-3快照预热)
  - [10. 用户故事 4：亲和调度](#10-用户故事-4亲和调度)
  - [11. 删除模板](#11-删除模板)
  - [12. 运行时指纹与能力探测](#12-运行时指纹与能力探测)
  - [13. 稳定错误分类](#13-稳定错误分类)
  - [14. 部署与配置](#14-部署与配置)
  - [15. 代码落点与目录树](#15-代码落点与目录树)
- [测试计划](#测试计划)
- [缺点](#缺点)
- [备选方案](#备选方案)
- [基础设施需求](#基础设施需求)
- [升级与迁移](#升级与迁移)
- [实施阶段与工时估算](#实施阶段与工时估算)
- [参考资料](#参考资料)
<!-- /toc -->

## 概述

本提案为 OpenSandbox 引入基于 Kata Containers / Firecracker microVM 的**全量 VM 快照能力**（进程 + 内存 + CPU/设备状态 + 可写层），围绕 4 个用户故事建设快照平台：创建快照（产模板）、从模板恢复新沙箱、制品预热、恢复时亲和调度。它是 OSEP-0008 预留的 `VMSnapshot` 后端的落地：制品改为 S3/GCS 上的 OCI checkpoint archive，节点执行改为经 containerd Checkpoint/Restore API 的专用 agent，状态承载扩展既有 `SandboxSnapshot` CR。

## 动机

OpenSandbox 的 AI 沙箱冷启动开销大（拉镜像、装依赖、`import torch` 可达几十秒到几分钟）。OSEP-0008 的 rootfs 快照只保留文件系统状态，对长时间运行的 agent 任务，需要把进程与内存中的**运行现场**完整存下来并在兼容节点快速恢复。现状缺口：

1. `specs/sandbox-lifecycle.yml` 已定义快照创建与 `snapshotId` 恢复，但只有 rootfs 一种实现，没有"模板复用 + 预热 + 亲和调度"的平台能力。
2. 快照制品（含 GB 级内存镜像）不适合 registry 的 tag 模型；且 Firecracker checkpoint 跨节点恢复对运行时版本、guest 内核、CPU 特性高度敏感，需要对象存储分发与兼容性门禁。

### 用户故事

以下 4 个故事是本提案的主线，详细设计按故事组织（§7–§10）：

1. **创建快照**：作为调用方，我对一个运行中的沙箱调用快照接口，拿到一个 templateId；目标是在一次经 Phase 0 验证的 checkpoint-and-continue 窗口中保存可恢复的进程、内存与可写层状态，形成 SandboxSnapshot CR。源沙箱能否仅短暂停顿后继续运行，以及 Task/RW 是否同一一致性点，均取决于下游 Kata POC，不是当前已具备能力。
2. **从快照恢复**：作为调用方，我拿 templateId 和 OpenSandbox Server 提供的新 sandboxId 创建沙箱；目标是在兼容节点恢复快照时的进程与内存状态并通过健康检查。秒级恢复是待 Phase 0/性能阶段验证的目标，不是当前承诺。
3. **快照预热**：作为管理员，我对高频使用的 templateId 发起预热，指定目标节点池；预热把制品提前下载导入各节点，完成后 WarmMapping 全部 READY——之后从该模板恢复不再付下载等待。
4. **亲和调度**：作为调用方，我发起恢复时不用指定节点；系统自动优先选择已预热且运行时兼容的节点，让"从快照恢复"的快速收益真正兑现。

### 目标

1. **故事 1**：checkpoint-and-continue 保存全量运行态并上传 S3/GCS；`phase=Succeed` 的 SandboxSnapshot 即模板（templateId）。
2. **故事 2**：`POST /sandboxes`（`snapshotId=templateId`）在兼容节点恢复进程与内存，通过 execd 健康检查后置 Running。
3. **故事 3**：WarmMapping 记录各节点预热状态；预热只落制品，不建容器不启 VM。
4. **故事 4**：恢复调度自动优先选择 Warm Ready 且指纹兼容的节点。
5. 扩展而非替换 OSEP-0008 资产；rootfs 轨道行为不变；公共 API 复用既有端点形状。

### 非目标

1. 不做并发控制与安全（同范围声明；Alpha 假设调用方自律：同一源不并发快照、快照期间不 exec/delete 源）。
2. 不修改或 fork containerd、Kata、Firecracker；不直连 Firecracker snapshot API，不解析 VM 快照文件格式。
3. 不保证恢复后 TCP/WebSocket/PTY 等外部连接存活；Alpha 不支持跨运行时版本、跨 CPU 模型、跨内核版本恢复。
4. 不实现资源释放式暂停（那是 rootfs 轨道的 pause 语义）；本轨道快照后源继续运行，两轨并存分流。
5. 恢复产物是 Kubernetes Pod 之上的沙箱（区别于 oFEP-0006 的裸 containerd 容器），复用现有网络、端点、execd 通道；不支持 sidecar、init container、多容器共享 VM、持久卷、hostPath、设备直通（1 Pod = 1 容器 = 1 microVM）。

## 方案总览

### API 概览

复用 `specs/sandbox-lifecycle.yml` 已有端点，语义按本提案扩展：

```text
POST /sandboxes/{sandboxId}/snapshots      -> 用户故事 1：创建 VM 快照（模板），202 + Snapshot(Creating)
GET  /snapshots/{snapshotId}               -> 查询 phase / 制品摘要 / 运行时指纹
DELETE /snapshots/{snapshotId}             -> 删除模板（finalizer 异步收敛）
POST /sandboxes  (snapshotId=...)          -> 用户故事 2：从模板恢复新沙箱，202
POST /snapshots/{snapshotId}/warm          -> （新增）用户故事 3：预热制品到节点池，202
GET  /snapshots/{snapshotId}/warm          -> （新增）查询预热分布
```

用户故事 4（亲和调度）不新增端点，是恢复链路内部的调度行为（§10）。

### Kubernetes 资源概览

```text
SandboxSnapshot（扩展）— 快照任务即模板
  spec:   sandboxName（既有） | policy.type=VMSnapshot（新增，Rootfs 为存量默认） | runtimeClassName（新增）
  status: phase 四相不变 | containers[].imageUri 扩展承载 S3 uri
          | artifactUri / artifactSizeBytes / archiveSha256 / runtimeFingerprint / resources / errorCode（新增）
WarmMapping（新增 CRD）— (snapshotName, nodeName) 预热映射
  spec: snapshotName, nodeName | status: state(Pending|Ready|Failed), archiveSha256, sizeBytes, errorCode
BatchSandbox（既有）— 运行沙箱与恢复产物的 workload
  spec 增加标注: restoreFromSnapshot=<snapshotName>（server 写入，controller 读，唯一恢复触发器）
```

对象命名与归属：公共 snapshotId（UUID）经既有 `osb-snap-<hex>` 映射为 CR 名；S3 对象键 `vm-snapshots/<snapshotName>/archive.tar`（快照独占）；WarmMapping 名 `warm-<snapshotName>-<nodeName>`。

### 系统架构图

```mermaid
flowchart TB
    CLIENT(("调用方<br/>SDK / CLI"))

    subgraph CP["OpenSandbox Server（FastAPI，既有进程扩展）"]
        API["Lifecycle API<br/>/sandboxes /snapshots（既有+扩展）"]
        SNAPRT["KubernetesSnapshotRuntime<br/>扩展 VMSnapshot 分支"]
        METASTORE[("Snapshot Repository<br/>SQLite 快照元数据（既有）")]
    end

    subgraph K8S["Kubernetes 控制面"]
        CTRL["opensandbox-controller<br/>（既有进程扩展）"]
        subgraph CRS["CR · sandbox.opensandbox.io"]
            SBCR["BatchSandbox CR<br/>（既有）"]
            SNAP["SandboxSnapshot CR<br/>（扩展 VMSnapshot）"]
            WARM["WarmMapping CR<br/>（新增）"]
        end
    end

    subgraph NODE["Worker 节点（kata-firecracker 池）"]
        CKPT["checkpoint-agent<br/>（新增 DaemonSet）<br/>Ckpt/Export/Import/Restore/Warm"]
        CTRD["containerd<br/>k8s.io namespace"]
        KATA["shim-kata<br/>Firecracker microVM"]
    end

    S3[("S3 / GCS<br/>OCI checkpoint archive")]

    CLIENT -->|"故事1: POST /snapshots"| API
    CLIENT -->|"故事2: POST /sandboxes"| API
    CLIENT -->|"故事3: POST warm"| API
    API --> SNAPRT
    SNAPRT -->|"写 CR"| SNAP
    SNAP -->|"watch 认领"| CTRL
    SBCR -->|"查源 Pod/节点"| CTRL
    CTRL -->|"下发 checkpoint/restore"| CKPT
    CKPT -->|"Ckpt+Export"| CTRD
    CTRD --> KATA
    CKPT -->|"上传 archive"| S3
    CKPT -.->|"回填"| SNAP
    CTRL -.->|"故事4: Warm 亲和选点"| WARM
    CKPT -->|"Import / RestoreTask"| CTRD
    CKPT -.->|"故事3: 预热回填"| WARM
    API -.-> METASTORE

    style CLIENT fill:#E3F2FD,stroke:#1565C0
    style CP fill:#FAFAFA,stroke:#616161
    style K8S fill:#FAFAFA,stroke:#616161
    style CRS fill:#EDE7F6,stroke:#4527A0
    style NODE fill:#FFF3E0,stroke:#E65100
    style S3 fill:#ECEFF1,stroke:#546E7A
    style CKPT fill:#C8E6C9,stroke:#2E7D32
    style WARM fill:#E8EAF6,stroke:#283593
```

读图：实线 = 驱动/执行，虚线 = 查询/回填。绿色（checkpoint-agent、SNAPRT 扩展）为本提案新增，靛蓝（WarmMapping）为新增 CR，其余为既有设施的扩展。各用户故事的详细链路见 [详细设计](#详细设计) 时序图。

### 模块职责

| 模块 | 负责 | 是否自研 |
| --- | --- | --- |
| OpenSandbox Server（Lifecycle API + Snapshot Service） | 4 个故事的公共入口、请求校验、错误码映射；快照元数据持久化（公共 id ↔ CR 名） | **是。** 复用既有 FastAPI 服务与 SQLite repository，加字段 |
| KubernetesSnapshotRuntime（VM 分支） | 快照 CRUD 到 SandboxSnapshot CR 的映射、终态等待 | **部分自研。** 复用既有 `SnapshotRuntime` Protocol 骨架，新增 VM 分支 |
| SandboxSnapshot Controller（扩展，含亲和选点） | 认领快照 CR、解析源 Pod/节点、下发 checkpoint/restore、按 Warm Ready + 指纹选点 | **部分自研。** 复用既有 controller-runtime 骨架与状态机；新增 VM 与恢复分支 |
| WarmMapping Controller（新增） | 预热映射的创建、下发、回填、finalizer 清理 | **是。** |
| checkpoint-agent（新增 DaemonSet） | 节点侧 checkpoint/export/upload/import/restore/warm 执行器 | **是。** 无现成开源组件；依赖 containerd Go client 与 S3 SDK |
| containerd + Kata + Firecracker | Container/Task/Content/Lease 管理；Checkpoint/Restore 承接给 microVM | **否。** containerd 21198★、Kata 8610★、Firecracker 36310★，均 Apache-2.0（2026-08-27 查询）；Kata 社区版 Checkpoint 未实现，须定制 BOM |
| S3/GCS | 不可变 checkpoint archive 大对象存储 | **否。** 复用既有对象存储 |

### 与 OSEP-0008 的关系

| 维度 | OSEP-0008（rootfs，已实现） | 本提案（VMSnapshot） |
| --- | --- | --- |
| 语义 | pause = commit + push + 删源释放资源 | 快照后源继续运行；恢复产生新沙箱 |
| 保存内容 | 容器文件系统 | 进程 + 内存 + vCPU/设备 + 可写层 |
| 制品与执行 | OCI image → registry；commit Job | S3/GCS archive；checkpoint-agent |
| 模板复用与预热 | 无（单快照单恢复） | 模板可恢复多个沙箱；WarmMapping + 亲和调度 |

两轨**并存**，按沙箱 `runtimeClassName` 分流：`kata-firecracker` 沙箱的 `/pause` 依旧 501（非目标 4），`/snapshots` 走 VM 轨道；普通沙箱走 rootfs 轨道不变。

### 风险与应对

Phase 0 通过前，本文所有运行时链路均为**目标设计**。

| 风险 | 影响 | 应对 |
| --- | --- | --- |
| Kata shim 未实现 Checkpoint/Restore（已确认 3.9.0–4.1.0） | 高 | 社区版生产 No-Go；Phase 0 锁定可复现下游 BOM（patch 集、制品 digest、维护方），缺任一项保持 Blocked |
| Task Checkpoint 与 RW diff 非原子（containerd 分离操作） | 高 | Phase 0 canary 用并发写入证明同一暂停窗口；未证明不得宣称一致性点，按 crash-consistent 处理 |
| VM 恢复与 Pod 启动路径冲突（本设计特有，区别于 oFEP-0006） | 高 | Phase 0 canary 必须证明 RestoreTask 可挂载在 K8s Pod 容器启动路径上 |
| checkpoint 跨节点不兼容 | 高 | 单一同构节点池 + 指纹等值门禁（§12）；Phase 0 验证 |
| containerd GC 清理 Warm 制品 | 高 | content lease 保护 + 恢复时现场确认存在 |
| archive 过大（GB 级内存镜像） | 中 | Warm 预热、sha256 校验、带宽与磁盘容量规划 |

## 详细设计

### 1. 运行时链路

containerd 是唯一节点运行时边界，checkpoint-agent 经 containerd 客户端 API 操作，不直接调用 Kata/Firecracker：

```text
Server -> SandboxSnapshot CR -> Controller -> checkpoint-agent -> containerd RPC -> Kata shim -> Firecracker microVM
```

沙箱拓扑约束（Alpha）：1 Pod = 1 主容器 = 1 microVM。`Container.Checkpoint` 是容器级入口，实际落盘语义是**整个 Kata VM** 的状态。

### 2. SandboxSnapshot CR 扩展

在既有 `sandbox.opensandbox.io/v1alpha1` 上加法扩展：

```go
type SnapshotPolicyType string // "Rootfs"（存量默认） | "VMSnapshot"

type SandboxSnapshotSpec struct {
    SandboxName      string         `json:"sandboxName"`                // 既有
    Policy           SnapshotPolicy `json:"policy,omitempty"`           // 新增
    RuntimeClassName string         `json:"runtimeClassName,omitempty"` // 新增
}

type SandboxSnapshotStatus struct {
    // 既有：Phase / Containers（imageUri 扩展承载 S3 uri）/ SourcePodName / SourceNodeName / Conditions
    // 新增：
    ArtifactSizeBytes  int64               `json:"artifactSizeBytes,omitempty"`
    ArchiveSha256      string              `json:"archiveSha256,omitempty"`
    RuntimeFingerprint *RuntimeFingerprint `json:"runtimeFingerprint,omitempty"`
    Resources          *ResourceSpec       `json:"resources,omitempty"` // 固化的 CPU/内存（源 Pod spec 读取）
    ArtifactUri        string              `json:"artifactUri,omitempty"` // S3 对象键
    ErrorCode          string              `json:"errorCode,omitempty"`
}
```

状态机复用既有四相：

```mermaid
stateDiagram-v2
    [*] --> Pending: API 受理
    Pending --> Committing: Controller 认领并下发 checkpoint-agent
    Committing --> Succeed: 制品上传且 sha256 校验通过
    Committing --> Failed: checkpoint / 上传失败
    Succeed --> [*]: 删除（finalizer 异步收敛）
    Failed --> [*]: 删除（同步）
```

- `Pending`：已受理未认领，不可被恢复引用；源 Pod 已消失时直接置 Failed（`SNAPSHOT_SOURCE_NOT_FOUND`）。
- `Committing`：agent 执行 checkpoint → export → upload，细粒度进度以 conditions 表达；15min 超时置 Failed（§13 `CHECKPOINT_TIMEOUT`），agent 崩溃由该超时兜底。
- `Succeed`：archive 上传且校验通过，此后 CR 即模板（templateId = snapshotId）。
- `Failed`：终态，记 `errorCode`；**Failed 后恢复引用**：调用方对 Failed 的 snapshotId 发起恢复时，公共 API 返回 404 + `SNAPSHOT_NOT_FOUND`——Failed CR 不是模板，不参与任何恢复路径（与 §8 规则 1 的 Succeed 校验同一实现）。
- `policy.type=Rootfs` 走既有 controller 分支，行为不变。
- 恢复引用校验：仅 `phase=Succeed` 且无 deletionTimestamp 的 CR 可被 `snapshotId` 引用。

### 3. WarmMapping CR

```go
type WarmMapping struct {
    // metadata.name = warm-<snapshotName>-<nodeName>
    Spec:   { SnapshotName string; NodeName string }
    Status: { State string /* Pending|Ready|Failed */; ArchiveSha256 string; SizeBytes int64; ErrorCode string }
}
```

状态机：`Pending`（创建即入，agent 认领）→ `Ready / Failed`（终态）。Warm 真值不依赖 WarmMapping：恢复时 agent 现场查询 containerd content store 确认制品存在，映射漂移（被 GC、节点重装）自然暴露并按未预热路径现场下载。磁盘水位与 LRU 淘汰列为产品化扩展。

节点池收缩的边界：WarmMapping 的 finalizer 保证模板删除时级联清理；节点本身下线/重装后遗留的 WarmMapping 由 controller 对账（节点对象消失即删映射），不阻塞模板删除。

### 4. 公共 API 变更

`specs/sandbox-lifecycle.yml` 加法扩展（可选字段，客户端向后兼容）：

```yaml
CreateSnapshotRequest:
  + snapshotType: enum [Rootfs, VMSnapshot]   # 缺省按源沙箱 runtimeClass 自动选择

Snapshot:
  + snapshotType: string                       # 回显
  + artifact: { uri, digest, sizeBytes }       # 新增可选块
  + runtimeFingerprint: {...}                  # VMSnapshot 专有

CreateSandboxRequest:
  snapshotId: string                           # 既有字段，语义扩展支持 VMSnapshot 模板
                                               # VM 模板：CPU/内存缺省继承模板固化值；显式传入必须与固化值严格相等（vmstate 固化布局，不设放宽开关）

# 新增端点（用户故事 3）
POST /snapshots/{snapshotId}/warm   # body: { targetNodes?: [nodeName], nodeSelector?: {label} } -> 202
GET  /snapshots/{snapshotId}/warm   # -> 200 { mappings: [{nodeName, state, sizeBytes}] }

Sandbox.status.error: { code, message }        # 失败态回显稳定错误码（§13），调用方按 code 分支处理
```

### 5. Server 侧变更

`KubernetesSnapshotRuntime`（`services/k8s/snapshot_runtime.py`）扩展 VM 分支：

| 既有方法 | VM 轨道行为 |
| --- | --- |
| `create_snapshot` | kata 系源 → 写 SandboxSnapshot CR（`policy.type=VMSnapshot` + label `opensandbox.io/snapshot-type=vm`）。**受理即返回 202 Creating，不内联等待终态**（GB 级上传耗时长）；重入幂等（CR 已存在则校验源一致后返回 Creating）；rootfs 轨道维持同步内联现状 |
| `get_snapshot_status` | phase 映射公共 `SnapshotState`：Pending/Committing→Creating，Succeed→Ready，Failed→Failed；CR 带 deletionTimestamp→Deleting。VM 轨道 Creating 态的 GET **实时穿透查询 CR**（复用 `inspect_snapshot`），终态回写 SQLite 由周期对齐任务完成（把既有 `recover_unfinished_snapshots` 从启动一次性扩展为定时执行）——否则元数据永远停在 Creating |
| `delete_snapshot` | 发起 finalizer 删除，等待 CR 消失（幂等重入） |

SQLite 元数据继续作为公共 id ↔ CR 名的映射与展示层，CR 是权威状态。

- 恢复入口（故事 2）：`CreateSandboxRequest.snapshotId` 解析为 `restoreFromSnapshot` 写入新 BatchSandbox spec；CPU/内存**缺省继承模板固化值**，显式传入且不等返回 400；`runtimeClassName` 缺省取模板指纹值，显式指定且不等返回 400；与 `image` 字段互斥，同传返回 400。校验在 server 写 CR 前同步完成，读的是快照 CR status（非 SQLite 缓存）。**恢复 Pod 的镜像引用**：Pod spec 的 `image` 填 checkpoint 导入后的镜像引用 `osb-vm-snap/<snapshotName>`——warm/restore 下载导入时以该引用注册进 containerd CRI image store，kubelet 按标准路径创建容器，RestoreTask 挂在该容器启动路径上（Phase 0 验证项 ③）。
- 分流完整性：kata 系源**显式**指定 `snapshotType=Rootfs` 同样拒绝（`CAPABILITY_NOT_SUPPORTED`）——Alpha 中 kata 源只有 VM 一条轨道，避免两轨在 kata 上语义不明；普通沙箱显式指定 `VMSnapshot` 亦拒绝。
- 列表端点：`GET /sandboxes/{sandboxId}/snapshots` 对 VM 快照同样生效——Creating 项由周期对齐任务补终态（与 GET 单查同一机制），无单独穿透逻辑。
- 预热入口（故事 3）：`POST /snapshots/{id}/warm` 校验模板为 VMSnapshot 且 `phase=Succeed` 后，按 targetNodes/nodeSelector 为每个目标节点创建 WarmMapping CR；目标节点不属于 kata-firecracker 池（缺 `opensandbox.io/runtime` 标签）时整单返回 400。
- **恢复沙箱的沙箱池/配额归属**：恢复走既有 BatchSandbox 创建路径，天然纳入既有配额与池管理，无新增旁路。

### 6. checkpoint-agent 节点执行器

新增 DaemonSet 部署在 kata-firecracker 节点池（每节点一个 Pod），挂载 containerd socket；S3 凭证经 Secret 注入 env：

```yaml
apiVersion: apps/v1
kind: DaemonSet
metadata: { name: opensandbox-checkpoint-agent, namespace: opensandbox-system }
spec:
  template:
    spec:
      serviceAccountName: checkpoint-agent
      nodeSelector: { opensandbox.io/runtime: kata-firecracker }
      containers:
        - name: agent
          image: <checkpoint-agent-image>
          args: ["--containerd-socket", "/run/containerd/containerd.sock", "--namespace", "k8s.io"]
          volumeMounts:
            - { name: containerd-sock, mountPath: /run/containerd/containerd.sock }
            - { name: checkpoint-tmp, mountPath: /var/lib/opensandbox/checkpoint }
      volumes:
        - name: containerd-sock
          hostPath: { path: /run/containerd/containerd.sock, type: Socket }
        - name: checkpoint-tmp
          hostPath: { path: /var/lib/opensandbox/checkpoint, type: DirectoryOrCreate }
```

职责（全部经 containerd API）：

| 操作 | containerd API | 服务于 |
| --- | --- | --- |
| checkpoint | `Container.Checkpoint`（含 RW） | 故事 1 |
| export + upload | `Content Store` 读 blob → OCI archive → S3（sha256） | 故事 1 |
| warm | 下载 + `Content Store Import` + lease | 故事 3 |
| restore | `Import` + `RestoreTask(WithTaskCheckpoint)` + `Task.Start` | 故事 2 |
| 心跳上报 | —（CR/label 写回） | 故事 4（候选集与指纹来源） |

选 DaemonSet 而非 Job：warm 与任意目标节点 restore 需要稳定节点执行通道，节点路由即 `nodeName → 该节点 agent Pod`。

**任务下发与认领机制**：agent watch 带标签 `opensandbox.io/vm-task` 的 CR 按本节点过滤执行——checkpoint/warm 任务载体是 SandboxSnapshot / WarmMapping CR，restore 任务载体是带 `restoreFromSnapshot` 标注 + 选中节点 nodeAffinity 的 BatchSandbox CR；开始执行时在 CR status 写入 `claimTimestamp + agentPodName`（乐观并发，写失败即他人已认领、放弃）；执行结果直接回填 CR status（含 errorCode）。controller 只读该 status 做状态机推进，不经 agent 的自定义 gRPC/HTTP 通道——控制面与数据面唯一的耦合是 CR 本身，agent 重启后靠 CR 里的 claim 记录判断续跑还是重派（超时兜底见 §2）。

**agent 与 kubelet 的角色边界**（restore 场景）：Pod 的容器创建/网络注入由 kubelet+CRI 照常执行（agent 不代建 Sandboxes/容器）；agent 只做**制品准备**（warm 或现场下载导入到 CRI image store）与**Task 恢复**（RestoreTask 替换标准 start 流程的 VM 启动部分）。若 Phase 0 证明该衔接不可行，回退方案是 agent 全托管容器创建（脱离 kubelet 启动路径），此时恢复产物不再是标准 Pod——该回退方案会推翻 §8 规则 4，作为 Phase 0 的决策点而非默认路径。

### 7. 用户故事 1：创建快照

```mermaid
sequenceDiagram
    participant C as 调用方
    participant S as Server (API)
    participant R as KubernetesSnapshotRuntime
    participant O as Snapshot Controller
    participant A as checkpoint-agent
    participant D as containerd / Kata
    participant S3 as S3/GCS

    C->>S: POST /sandboxes/{id}/snapshots (snapshotType=VMSnapshot)
    S->>R: create_snapshot()
    R->>R: 校验源 runtimeClass=kata 且 RUNNING
    R->>R: 写 SandboxSnapshot CR (policy=VMSnapshot, phase=Pending)
    R-->>C: 202 snapshotId=templateId（state=Creating）
    O->>O: 认领 Pending→Committing，informer 解析源 Pod/节点
    O->>A: 下发 checkpoint 任务（podName/containerName/nodeName）
    A->>D: Container.Checkpoint(WithCheckpointRW)
    Note over D: VM 短暂停顿：暂停 → 保存内存/vCPU/设备/可写层 → 恢复运行
    D-->>A: OCI checkpoint image（源 VM 已继续运行）
    A->>S3: 上传 archive（记录 sha256 与 size）
    A-->>O: 制品 uri/sha256/size + 运行时指纹
    O->>O: 回填 CR：phase=Succeed + artifact + fingerprint
    S->>S: 周期对齐任务：CR 到终态 -> 元数据回写
    C->>S: GET /snapshots/{id} 确认 Ready
```

关键规则：

1. 前置校验：源沙箱 runtimeClass 为 kata 系且 RUNNING，否则 `CAPABILITY_NOT_SUPPORTED`；VM 轨道一次只对**主容器**（`sandbox`）checkpoint，多容器场景不适用（非目标 5）。
2. checkpoint-and-continue：源短暂停顿后继续运行（内存越大停顿越久）；是否同一一致性点须 Phase 0 canary 证明，证明前不得对外宣称。
3. 失败优先恢复源：任何阶段失败先确认源 VM 恢复运行、再清理本地临时制品，源状态不可确认时打人工对账标记，不得静默重建；制品上传且 sha256 校验通过前 phase 不得 Succeed。
4. timeout=15min（对齐既有 `DEFAULT_WAIT_TIMEOUT_SECONDS`，配置键见 §14 `committing_timeout`）：Committing 超时由 controller 置 Failed 并与 agent 对账（见 §13 `CHECKPOINT_TIMEOUT`）。
5. checkpoint 落盘的本地临时制品（`/var/lib/opensandbox/checkpoint`）在 phase 进入终态后由 agent 异步清理，节点重启后启动扫描同目录清理孤儿文件；磁盘防线同 §9 规则 6。

### 8. 用户故事 2：从快照恢复

```mermaid
sequenceDiagram
    participant C as 调用方
    participant S as Server (API)
    participant O as Snapshot Controller
    participant SCH as K8s Scheduler
    participant A as checkpoint-agent
    participant D as containerd / Kata
    participant S3 as S3/GCS

    C->>S: POST /sandboxes (snapshotId=templateId)
    S->>S: 校验模板 phase=Succeed；CPU/内存继承固化值或校验相等
    S->>O: 创建新 BatchSandbox (restoreFromSnapshot=templateId)
    S-->>C: 202 新 sandboxId（state=Creating）
    O->>O: reconcile：亲和选点（见 §10，优先 Warm Ready 节点）
    O->>SCH: 创建 Pod（nodeAffinity 指向选中节点）
    SCH->>D: Pod 调度到选中节点，infra 容器启动
    O->>A: Restore(sandboxId, templateId, nodeName)
    alt WarmMapping=Ready 且 content 确认存在
        A->>D: 查本地 content（跳过下载）
    else 未预热
        A->>S3: 下载 archive（sha256 校验）
        A->>D: Import OCI image
    end
    A->>D: RestoreTask(WithTaskCheckpoint) + Task.Start
    Note over A: 身份重建：新 container/task ID、hostname、网络注入
    D-->>A: Task Running
    A->>A: 健康检查（execd ping）
    A-->>O: endpoint / status
    O-->>C: GET /sandboxes/{id} -> Running
```

关键规则：

1. 模板必须 `phase=Succeed` 且未进入删除；CPU/内存**缺省继承模板固化值**，显式传入必须与固化值严格相等（vmstate 固化 vCPU 数与内存布局，比对基准是 CR status 固化的 `resources` 块），不等返回 400。
2. 恢复的生命周期所有者是 BatchSandbox controller 的 `restoreFromSnapshot` 分支（唯一 owner），快照 controller 不并行创建同一沙箱；恢复进度写入该 BatchSandbox status。
3. 恢复沙箱的 runtimeClassName 缺省取模板指纹中的 `runtimeClassName`；调用方显式传入时不等值返回 400。
4. 产物是标准 K8s Pod：网络、端点、execd 通道复用现有机制；VM 现场恢复挂载在 Pod 容器启动路径上（Phase 0 验证项 ③）。
5. 恢复链路的**可见超时与重试边界**：单次 restore（含下载导入）超时 15min（§14 `restore_timeout`），超时置 BatchSandbox Failed（`RESTORE_FAILED`）；restore Pod 卡 Pending（节点资源不足）超时 10min（§14 `pod_pending_timeout`）后由调用方决定是否重建——controller 不自动换节点重试（无并发控制前提下换点重试可能产生孤儿 Task）。调用方重试 = 发一个新的 `POST /sandboxes`（新 sandboxId，重新选点）。
6. 身份重建边界：

| 类别 | 恢复策略 |
| --- | --- |
| VM 内存、进程、设备状态、可写层内容 | Phase 0 证明 archive 闭包后从 checkpoint 恢复 |
| sandboxId、container/task ID、hostname | sandboxId 为 server 分配的新 ID；其余按新实例创建 |
| IP、MAC、网络命名空间、路由 | 按 K8s 标准新 Pod 网络重建（CNI 分配），不复用源 |
| CPU、内存大小 | 必须与快照固化值严格相等 |

7. 健康检查失败：清理新 Task/Container 后记失败，模板保持 Succeed，由调用方决定重试；不自动回退冷启动。
8. 源沙箱生命周期独立：模板 Succeed 后源沙箱被暂停/删除不影响后续恢复（archive 自包含）；源在 Committing 中被删则该次快照按失败处理（`SNAPSHOT_SOURCE_NOT_FOUND`）。
9. 恢复沙箱的 TTL/续期/暂停语义与普通沙箱完全一致（restore 不引入新的生命周期维度）；对恢复沙箱再次做快照 = 嵌套快照，Alpha 不支持，返回 `CAPABILITY_NOT_SUPPORTED`。

### 9. 用户故事 3：快照预热

```mermaid
sequenceDiagram
    participant C as 管理员
    participant S as Server (API)
    participant O as WarmMapping Controller
    participant A as checkpoint-agent
    participant S3 as S3/GCS
    participant D as containerd

    C->>S: POST /snapshots/{id}/warm (目标节点池)
    S->>S: 校验模板 phase=Succeed
    S->>O: 对每个目标节点创建 WarmMapping CR
    O->>A: Warm(templateId, archiveSha256, nodeName)
    A->>S3: 下载 archive 并校验 sha256
    A->>D: Import OCI image
    A->>D: 创建 lease 保留引用，查询确认导入
    A-->>O: Warm Ready
    O->>O: 回填 WarmMapping CR state=Ready
    C->>S: GET /snapshots/{id}/warm 确认全部 READY
```

关键规则：

1. Warm 只执行下载、校验、导入、建 lease 四步——**不创建 Container、不创建 Task、不启动 microVM**；lease 保证制品不被 containerd GC 清理。
2. Warm 失败只影响该节点（WarmMapping=Failed），可对该节点重发；Failed 节点在亲和调度中视为未预热。WarmMapping 同样受超时兜底：Pending 超 15min（§14 `warm_timeout`）未认领或执行超时置 Failed。
3. 目标节点集由 `targetNodes`（显式列表）或 `nodeSelector`（标签选择）指定，两者都缺省时报 400。
4. 幂等：对已 Ready 的 (snapshot, node) 重发 warm 时，agent 先比 archiveSha256——相同则直接确认 Ready 不重下载，不同（模板重建）则重新导入并更新 WarmMapping。
5. 模板被删除时级联删除全部 WarmMapping（§11），避免留下指向已删对象的 Ready 映射。
6. **节点磁盘水位防线**（产品化 LRU 之前的安全阀）：agent 导入前检查 checkpoint-tmp 挂载点剩余空间 ≥ `2 × artifactSizeBytes`，不足则 Warm 置 Failed（errorCode=`WARM_FAILED`，message 注明磁盘不足），不挤占节点运行盘。

### 10. 用户故事 4：亲和调度

恢复时调用方不指定节点，controller 的恢复分支按以下决策选点：

```mermaid
flowchart TD
    START(["恢复请求<br/>restoreFromSnapshot=templateId"]) --> FP{"候选节点指纹<br/>与快照指纹等值？"}
    FP -->|"不等"| REJECT(["RUNTIME_INCOMPATIBLE<br/>拒绝调度"])
    FP -->|"等值"| WARM{"WarmMapping=Ready<br/>且 content 确认存在？"}
    WARM -->|"是"| PICKWARM(["选该节点<br/>跳过下载，秒级导入"])
    WARM -->|"否"| PICKCOLD(["选任一兼容节点<br/>现场下载+导入（慢路径）"])

    style START fill:#E3F2FD,stroke:#1565C0
    style FP fill:#FFF3E0,stroke:#E65100
    style WARM fill:#FFF3E0,stroke:#E65100
    style PICKWARM fill:#C8E6C9,stroke:#2E7D32
    style PICKCOLD fill:#ECEFF1,stroke:#546E7A
    style REJECT fill:#FFCDD2,stroke:#C62828
```

关键规则：

1. **指纹过滤是硬门禁**：候选节点指纹与快照固化指纹整体等值，不等即拒绝（`RUNTIME_INCOMPATIBLE`），不退化为跨版本恢复。Alpha 单一同构池中若**全部**候选节点失配或候选集为空，恢复请求失败并报 `RUNTIME_INCOMPATIBLE`——不静默退化为冷启动新沙箱。
2. **Warm 优先是软偏好**：兼容节点中优先选 WarmMapping=Ready 的；多个 Ready 节点轮询选择（Alpha 简化）。
3. **无 Ready 节点不阻塞**：全部未预热时走现场下载慢路径，功能正确但快速收益不成立。
4. **映射漂移自愈**：WarmMapping 标 Ready 但制品实际缺失时，agent 自动降级为现场下载；选点结果通过 BatchSandbox 的 `nodeAffinity` 固化，交由 K8s 调度器执行。
5. **候选集来源**：指纹采集自 kata-firecracker 池各节点的 agent（心跳上报）；agent 心跳缺失的节点不进候选集。选点在恢复 BatchSandbox 创建 Pod **之前**完成。
6. **调用方指定节点的语义**：`CreateSandboxRequest` 若带既有节点亲和字段，恢复请求忽略之并以系统选点为准（亲和调度是故事 4 的核心承诺）；Alpha 不提供"指定节点恢复"旁路。

### 11. 删除模板

```mermaid
sequenceDiagram
    participant C as 调用方
    participant S as Server (API)
    participant O as Snapshot Controller
    participant A as checkpoint-agent
    participant S3 as S3/GCS

    C->>S: DELETE /snapshots/{id}
    S->>S: 校验终态（Committing 中返回 409）
    O->>O: 删除 CR（finalizer 挂起，deletionTimestamp）
    O->>A: 下发删 archive 任务（任一 kata 节点）
    A->>S3: 幂等删 archive（404 按成功）
    A-->>O: 结果回填
    O->>O: 级联删全部 WarmMapping（撤 lease 尽力而为）
    O->>O: 移除 finalizer，CR 正式消失
    S-->>C: 204
```

Finalizer `sandbox.opensandbox.io/vm-snapshot-artifact-cleanup` 幂等清理 S3 对象与 WarmMapping 后移除；S3 删除**经 agent 执行**（controller 无 S3 客户端，见 §14 凭据设计）；控制面崩溃后 reconcile 重入完成收敛。快照独占 S3 对象，删除即删对象；已恢复运行的历史沙箱不依赖 archive 持续存在。**进行中恢复的边界**：已有 BatchSandbox 正从该模板恢复（Pod 未 Running）时，删除请求返回 409；已 Running 的恢复实例不受删除影响（其 VM 状态在恢复完成时已脱离 archive）。S3 删除失败不阻塞 CR 删除：finalizer 记录残留对象键并告警，人工清理（bucket 生命周期策略兜底），避免 CR 永挂 finalizer。

### 12. 运行时指纹与能力探测

快照创建时固化节点池 runtime fingerprint，恢复调度要求整体等值匹配（§10 第一道门）：

```yaml
runtimeFingerprint:
  runtimeClassName: kata-firecracker
  kataCommit: "<approved-bom-kata-commit>"
  kataPatchSetDigest: "sha256:<approved-bom-patch-set>"
  firecrackerVersion: "<approved-bom-fc-version>"
  guestKernelDigest: "sha256:<approved-bom-guest-kernel>"
  guestRootfsDigest: "sha256:<approved-bom-guest-rootfs>"
  kataAgentDigest: "sha256:<approved-bom-kata-agent>"
  containerdVersion: "2.2.x+"        # 具体下限由 Phase 0 BOM 锁定
  runtimeConfigDigest: "sha256:<approved-bom-runtime-config>"
  cpuFeatureSet: x86_64-avx2-pool
```

固化值来源：除 `runtimeClassName`（随源 Pod spec 读出）与 `cpuFeatureSet`（池级标签，Alpha 单池恒等）外，其余 8 项在 checkpoint 完成时由 **agent 从本节点运行时环境采集**（Kata/Firecracker 版本、containerd version RPC、配置文件 sha256），随制品元数据回填 CR——不是调用方或 controller 传入。**快照的固化资源**（CPU millicores / 内存 MiB）同理由 agent 读取源 Pod spec 一并写入 CR status（`resources` 块），供恢复校验使用（§8 规则 1 的比对基准不是调用方记忆，是 CR 固化值）。

**比对物**：候选节点指纹存于 controller 维护的 `NodeRuntimeInfo`（agent 心跳写入的 node label/annotation，如 `opensandbox.io/runtime-fingerprint=<sha256>`——整份指纹的哈希，等值比较退化为一个标量比对，避免逐字段序列化对齐）；快照侧固化整份指纹 + 其哈希。心跳 TTL 5min（§14 `heartbeat_ttl`），过期节点出候选集（§10 规则 5）。

Alpha 为单一同构节点池，整体等值比较。能力探测：controller 启动时用 canary 沙箱验证 runtime handler 支持完整 checkpoint+restore 闭环；定时复测与 per-node 探测留待产品化。

### 13. 稳定错误分类

| 错误码 | 语义 | 处理 |
| --- | --- | --- |
| `CAPABILITY_NOT_SUPPORTED` | 运行时不支持 VM checkpoint（含社区 Kata） | snapshot=Failed / API 400，不重试 |
| `RUNTIME_INCOMPATIBLE` | 目标节点指纹与快照不匹配 | 拒绝调度，不重试 |
| `CHECKPOINT_FAILED` | runtime 执行 checkpoint 失败 | snapshot=Failed；源状态按现场对账 |
| `CHECKPOINT_TIMEOUT` | Committing 超时（15min）无终态 | controller 置 Failed 并与 agent 对账，防 CR 卡死 |
| `ARTIFACT_UPLOAD_FAILED` / `ARTIFACT_DOWNLOAD_FAILED` | 上传 / 下载 S3/GCS 失败 | snapshot=Failed / 恢复沙箱记失败 |
| `ARTIFACT_DIGEST_MISMATCH` | sha256 校验失败 | 记失败 + 告警 |
| `IMPORT_FAILED` / `RESTORE_FAILED` | containerd 导入 / Task 恢复失败 | 恢复沙箱记失败；不回退冷启动 |
| `RESTORE_HEALTH_CHECK_FAILED` | Task 启动但健康检查失败 | 清理新 Task 后记失败 |
| `WARM_FAILED` | 预热失败 | WarmMapping=Failed；可对该节点重发 |
| `SNAPSHOT_SOURCE_NOT_FOUND` | 源 Pod/沙箱在快照完成前已消失（Pending 期 controller 检测 / Committing 期 agent 检测） | snapshot=Failed，不重试 |
| `SNAPSHOT_NOT_FOUND` | 恢复请求引用了不存在、Failed 或删除中的模板 | API 404，不重试 |

### 14. 部署与配置

Server 配置新增段（TOML）：

```toml
[vm_snapshot]
enabled = false                          # Phase 0 未通过时保持 false
artifact_store_endpoint = "s3://opensandbox-vm-snapshots"
artifact_store_region = "us-east-1"
artifact_store_credentials_secret = "opensandbox-vm-snapshot-credentials"  # K8s Secret
```

Controller / agent 启动参数：`--vm-snapshot-enabled`、`--checkpoint-agent-image`、`--containerd-socket`、`--artifact-store-endpoint`。

**超时/阈值单一来源**（散布在 §2/§7/§8/§9 的数值均为以下默认值的引用，不各处硬编码）：

```toml
[vm_snapshot.timeouts]                   # controller 与 agent 共用同一配置段
committing_timeout  = "15m"              # §2/§7：checkpoint 上传全流程
warm_timeout        = "15m"              # §9：单节点 warm
restore_timeout     = "15m"              # §8：单次 restore 含下载导入
pod_pending_timeout = "10m"              # §8：restore Pod 卡 Pending
heartbeat_ttl       = "5m"               # §12：指纹心跳有效期
disk_headroom_ratio = 2.0                # §9 规则 6：导入前剩余空间 ≥ 2× 制品大小
```

**S3 凭据的单一引用**：server（周期对齐任务不碰 S3，仅 agent 上传/下载）——实际只有 checkpoint-agent 需要 S3 凭据，经 §6 的 Secret 注入 env；`artifact_store_credentials_secret` 配置仅为 Helm 渲染 agent DaemonSet 的唯一来源，server 进程本身不持有 S3 凭据（攻击面更小）。删除流程（§11）中 controller 删 S3 对象同样**经 agent 执行**（下发删除任务到任一 kata 节点），controller 自身无 S3 客户端。

Helm chart（`charts/opensandbox-controller`）新增 DaemonSet 与 RBAC（agent 需 list/watch 两类 CR + BatchSandbox、读写 node label、访问节点 containerd socket）。

### 15. 代码落点与目录树

```
opensandbox/
├── specs/
│   └── sandbox-lifecycle.yml                      #【修改】Snapshot schema 加 snapshotType/artifact/runtimeFingerprint；Sandbox.status.error 回显稳定错误码；新增 warm 端点
├── server/opensandbox_server/
│   ├── services/
│   │   ├── k8s/snapshot_runtime.py                #【修改】KubernetesSnapshotRuntime 增加 VMSnapshot 分支
│   │   ├── snapshot_service.py                    #【修改】按 runtimeClass 分流；warm 入口
│   │   ├── snapshot_models.py                     #【修改】扩展 snapshotType/artifact/fingerprint 字段
│   │   └── k8s/kubernetes_service.py              #【修改】CreateSandbox(snapshotId) 的 restoreFromSnapshot 标注路径
│   └── repositories/snapshots/                    #【修改】元数据模型加字段（SQLite 迁移，加列）
├── kubernetes/
│   ├── apis/sandbox/v1alpha1/
│   │   ├── sandboxsnapshot_types.go               #【修改】Spec 加 Policy/RuntimeClassName；Status 加 ArtifactUri/ArtifactSizeBytes/ArchiveSha256/RuntimeFingerprint/Resources/ErrorCode
│   │   └── warmmapping_types.go                   #【新增】WarmMapping CRD 类型
│   ├── internal/controller/
│   │   ├── sandboxsnapshot_controller.go          #【修改】VMSnapshot 分支：下发 checkpoint-agent（与 rootfs commit Job 分支并存）
│   │   ├── warmmapping_controller.go              #【新增】Warm reconcile 与 finalizer
│   │   └── restore.go                             #【新增】restoreFromSnapshot 分支与亲和选点（§10）
│   ├── cmd/checkpoint-agent/                      #【新增】节点执行器入口
│   ├── internal/checkpoint-agent/                 #【新增】containerd 客户端封装、S3 传输、指纹采集
│   ├── charts/opensandbox-controller/             #【修改】DaemonSet、RBAC、新 CRD 引用
│   └── test/e2e/                                  #【修改】Kind e2e 增加 VM 快照用例（Mock runtime 起步）
└── docs/
    └── guides/vm-snapshot.md                      #【新增】用户指南（VitePress）
```

## 测试计划

### 单元 / 集成测试（envtest / Kind + Mock Runtime）

- 分流与映射：`policy.type=VMSnapshot` CR 字段齐全；kata 源走 VM 分支、普通源走 rootfs 分支不回归；CR phase → 公共 SnapshotState 映射。
- 四故事全链路（mock agent）：快照到 Succeed、恢复到 Running、Warm 全 Ready、预热节点优先被选中。
- 边界：CPU/内存不等 400；模板非 Succeed 404/409；Failed/删除中模板恢复 404；未预热现场下载；映射漂移自愈；指纹失配拒绝（含全部候选失配与候选集为空）；删除 finalizer 收敛（S3 经 agent 幂等删、WarmMapping 级联删、崩溃重入）；Pending 期源消失置 Failed；Committing 超时置 Failed；对 Ready 节点重发 warm 幂等（sha256 相同不重下载）；恢复进行中删模板返回 409。

### Phase 0 canary（真实下游 BOM，阻塞门）

1. checkpoint-and-continue 后源 VM、进程、内存状态继续运行。
2. 跨 Task/RW 边界的并发写入 canary：证明内存与可写层同一一致性点。
3. 创建→Checkpoint→Export→Import→Restore→Start→execd 健康检查→K8s Pod 生命周期完整闭环——重点验证 RestoreTask 挂载在 K8s Pod 容器启动路径上。
4. 删除源沙箱并清理镜像/content/snapshot 后，在干净兼容节点仅凭 archive 恢复。
5. 同一模板恢复多个独立实例：container/task/hostname/IP/MAC 无冲突。
6. 重启 controller/agent/containerd 后 reconcile、删除与 GC 收敛。

### 手工验证

- S3 制品存在性与 sha256 一致；Warm 后 content store lease 可查。
- 大内存沙箱（≥4GB）快照停顿窗口与恢复时长记录；指纹失配后恢复被拒并告警。

## 缺点

- 强依赖下游 Kata 定制 BOM，锁定前不可交付；RestoreTask 与 Pod 启动路径兼容性是新的未知风险。
- 无并发控制意味着错误使用（并发快照/快照中删源）产生未定义行为，产品化前必须补齐 fencing。
- GB 级 archive 的存储与带宽成本，S3/GCS 引入新运维面；与 rootfs 双轨并存推高认知成本。

## 备选方案

- **oFEP-0006 的裸 containerd 方案**：被否，需重建网络栈与节点执行通道，与 BatchSandbox/Pod 体系割裂；本提案把未知风险收敛到"RestoreTask 挂载 Pod 启动路径"一个验证点。
- **扩展 OSEP-0008 的 commit Job**：被否，Job 一次性生命周期不适合 warm 与任意目标节点 restore 的稳定执行通道。
- **制品走 OCI registry**：被否，GB 级内存 blob 与 registry 的 tag/manifest 模型不匹配，S3/GCS 对象模型（不可变、按 digest、生命周期策略）更契合。
- **在 Docker 轨道实现**：被否，Docker 运行时无 Kata/Firecracker microVM 语义。

## 基础设施需求

- kata-firecracker 节点池：定制 BOM 的 Kata + Firecracker + containerd（版本由 Phase 0 BOM 锁定）。
- S3/GCS bucket + 凭证 Secret（server 与 agent 共用引用）；checkpoint-agent 镜像构建与分发。
- Kind e2e 环境扩展：Mock checkpoint runtime（`ErrNotSupported` 桩）用于无真实 Kata 的 CI。

## 升级与迁移

- 纯加法变更：新 CRD、既有 CRD 可选字段、公共 API 可选字段、新配置段（缺省 disabled）。
- `vm_snapshot.enabled=false`（缺省）时 API 返回 `CAPABILITY_NOT_SUPPORTED`，rootfs 轨道行为不变。
- 发布顺序：WarmMapping CRD → controller 扩展 → checkpoint-agent DaemonSet（仅 kata 池）→ server 开启配置；回滚即关闭配置，无 schema 不可逆变更。

## 实施阶段与工时估算

Phase 0 是**前置决策门**：未通过时不进入 agent 真实实现、不承诺性能指标，controller/server 只能以 Mock Runtime 开发。

| 阶段 | 工作内容 | 退出条件 |
| --- | --- | --- |
| Phase 0 | 锁定可复现下游 Kata BOM；执行六项 canary | BOM 可复现 + canary 全过；任一失败保持 Blocked |
| Phase 1 | CRD 扩展、controller 状态机与 Mock Runtime、公共 API 与 server 分流（故事 1 骨架） | CRD/状态机测试通过；Kind e2e Mock 链路绿 |
| Phase 2 | checkpoint-agent + 单节点端到端（故事 1、2 真实链路） | 真实 runtime 单节点恢复通过 + containerd 对账 |
| Phase 3 | S3/GCS 接入、Warm 与亲和调度（故事 3、4） | Warm/非 Warm 双路径通过 |
| Phase 4 | 同版本节点池、性能/故障测试 | Beta 门禁通过；性能假设冻结为指标 |

### 工时估算（常规一档）

| 工作包 | 主要角色 | 常规估算（人日） |
| --- | --- | --- |
| Phase 0 BOM 锁定与 canary | 平台/内核 | 15 |
| Phase 1 CRD + controller + server | 后端 | 18 |
| Phase 2 checkpoint-agent | 后端 | 15 |
| Phase 3 S3 + Warm + 亲和调度 | 后端 | 10 |
| Phase 4 性能与故障测试 | 测试/后端 | 8 |
| 文档与 SDK 对齐 | 后端/文档 | 5 |

前提：下游 BOM 由外部团队提供可复现构建；估算含开发自测与联调，不含生产部署与等待下游的自然时间。置信度中等（下游 Kata 能力未定是最大不确定项），Phase 0 结束后复估。

## 参考资料

- [OSEP-0008 Pause and Resume via Rootfs Snapshot](./0008-pause-resume-rootfs-snapshot.md)
- [containerd Checkpoint 客户端实现](https://github.com/containerd/containerd/blob/main/client/container_checkpoint_opts.go)
- [containerd Task Checkpoint/Restore Options](https://github.com/containerd/containerd/blob/main/client/task_opts.go)
- [Kata Containers with Firecracker](https://github.com/kata-containers/kata-containers/blob/main/docs/how-to/how-to-use-kata-containers-with-firecracker.md)
- [Kata PR #13276：抽象 hypervisor save/restore（未合并）](https://github.com/kata-containers/kata-containers/pull/13276)
- [Firecracker Snapshotting 设计](https://github.com/firecracker-microvm/firecracker/blob/main/docs/snapshotting/design.md)
