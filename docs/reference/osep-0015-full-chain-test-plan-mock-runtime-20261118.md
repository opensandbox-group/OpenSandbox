---
title: OSEP-0015 完整链路测试方案（Mock 底座）
description: 在不依赖 T2、containerd 或 Kata 真实快照能力的前提下，验证 OpenSandbox 上层 API、CRD、Controller、checkpoint-agent、artifact、restore 和 execd 门禁的完整链路。
---

# OSEP-0015 完整链路测试方案（Mock 底座）

## 1. 目的与结论边界

本方案用于先验证 OSEP-0015 的完整上层业务链路，底层 containerd、Kata、Firecracker 由 OpenSandbox 内可注入的 Mock 适配器替代，以绕过当前真实环境的 T2 CPU profile 和 device-mapper 证据阻塞。

测试必须证明以下链路真实执行：

    客户端/API
      → OpenSandbox Server
      → SandboxSnapshot CR
      → Controller reconcile
      → checkpoint-agent claim
      → Mock runtime checkpoint
      → artifact store / digest
      → restore manifest
      → BatchSandbox restore owner
      → 标准 restore Pod 模板
      → Mock CRI restore
      → Pod Ready
      → execd health gate
      → Sandbox Running / endpoint

Mock 只替代底层运行时边界，不得替代上层状态机。Mock 返回 Running、Ready 或 Succeed 之前，必须满足真实上层代码已经完成身份校验、CAS、artifact 校验、资源校验和健康检查。

本方案通过后，只能声明 OpenSandbox 上层完整链路和失败边界已验证；不能声明真实 containerd checkpoint、真实 Kata/Firecracker VM 恢复、真实节点 CPU profile/DM UUID/lease 或生产 CRI 恢复已经验收。

## 2. 测试范围

### 2.1 必须覆盖

| 层次 | 验证内容 | 证据 |
| --- | --- | --- |
| API | 创建、查询、删除快照；创建恢复沙箱；HTTP 状态码和错误码 | 请求/响应原文 |
| Server | 快照类型、VM gate、SnapshotRecord/SQLite 对账、重启恢复 | 日志、数据库、CR 状态 |
| CRD | SandboxSnapshot 和 BatchSandbox 字段、UID、generation、finalizer、owner reference | kubectl get -o yaml |
| Controller | Pending → Committing → Succeed/Failed；restore owner；幂等 reconcile | CR status 和事件 |
| checkpoint-agent | claim、超时、CAS、checkpoint、artifact 发布、状态回写 | agent 日志和 CR status |
| artifact | 内容、大小、SHA-256、OCI media type、重复发布、删除 | artifact 清单和 digest |
| restore | restore gate、fingerprint/resource 校验、Pod 模板、Pod UID 绑定 | Pod YAML 和 BatchSandbox status |
| CRI Mock | 模拟 import/restore/start，不接受错误 manifest 或身份 | Mock 调用记录 |
| execd | Pod Ready 后仍必须通过 execd 健康探针 | HTTP 200 和探针日志 |
| 安全边界 | 旧 Pod/业务 Pod 不被删除或替换；晚到结果不能覆盖新 generation | Pod UID、CR UID/generation |

### 2.2 本轮不覆盖

- 真实 containerd Container.Checkpoint；
- 真实 Kata/Firecracker snapshot load；
- T2/C3 等 CPU template 的硬件兼容性；
- 真实 device-mapper UUID、lease、跨节点 warm；
- S3/GCS 网络和权限实现；
- 真实节点 containerd 重启恢复。

这些能力另列为真实数据面验收项，不能由 Mock 结果代替。

## 3. Mock 边界和实现要求

### 3.1 MockRuntimeCheckpoint

Mock runtime 必须实现 OpenSandbox 已定义的 runtime-facing port，而不是让 Server 直接写成功状态。至少提供：

    Checkpoint(sourceRef, operationIdentity)
      → checkpoint descriptor
      → source continuity proof

    Import(artifact, targetRef, operationIdentity)
      → imported content handle

    Restore(importedHandle, targetRef, operationIdentity)
      → target container/task handle

    Delete(artifact)

每个调用都必须记录 snapshotId、CR UID、generation、operation ID、source Pod UID、target Pod UID、runtime class、artifact URI/digest/size、调用顺序、调用次数和错误码。

Mock 不得接受空 digest、伪造 URI、空 runtime fingerprint、过期 claim 或不匹配的 CR UID/generation。

### 3.2 MockArtifactStore

使用临时目录或内存实现，但行为必须与生产契约一致：

- 临时文件完成后原子 rename；
- digest 按实际字节计算；
- size 与实际字节数一致；
- 重复发布同一 key 幂等；
- 篡改、截断、尾随字节、路径逃逸拒绝；
- 删除可重复调用；
- 读取再次校验 digest 和 size。

### 3.3 MockCRI / MockPod runtime

Mock CRI 只模拟 kubelet/CRI 对标准 Pod 的执行结果：

- 读取 restore Pod 的 RuntimeClass、image、restore manifest 和身份 annotation；
- 校验它们与 Snapshot CR、BatchSandbox、restore manifest 一致；
- 成功后写入 Pod UID、PodIP、Ready condition；
- 为 execd probe 提供可控 HTTP endpoint；
- 可注入 Pod Ready 但 execd 不健康的中间状态；
- 不得直接修改 BatchSandbox 为 Succeed，最终状态必须由 Controller 观察并推进。

### 3.4 Mock 开关

建议配置为显式测试配置，不改变真实默认值：

    SNAPSHOT_RUNTIME=mock
    CHECKPOINT_AGENT_RUNTIME=mock
    ARTIFACT_STORE=file://<temporary-root>
    ENABLE_VM_SNAPSHOT=true
    RESTORE_EXECUTOR=mock-cri

测试开关必须限定 namespace、测试 tenant 或独立 Server 实例，不能通过全局配置影响业务 Pod。真实环境默认仍保持 disabled 或 fail-closed。

## 4. 测试数据和隔离

建议命名：

    namespace: osep0015-mock-<date>
    source sandbox: source-<run-id>
    snapshot: snap-<run-id>
    restore sandbox: restore-<run-id>
    artifact key: vm-snapshot/<snapshot-uid>

源沙箱使用单 Pod、单业务容器、预装 execd 的最小模板，记录 source Pod UID、source container ID、source node、runtime class、初始 execd health、进程内存 nonce 和递增计数器。

测试只操作独立 namespace；不得删除、驱逐、cordon、drain 或缩容业务 Pod，不修改 GPU webhook/controller，不重启共享 containerd。结束时只清理本次创建的 CR、Pod、artifact 和临时 namespace。

## 5. 测试阶段和用例

### T0：静态契约和构建门禁

目标：确认 Mock 适配器接在既有接口边界，不绕过上层。

检查：

1. OpenAPI、CRD、SDK 模型字段一致；
2. SnapshotArtifact、RuntimeFingerprint、restore manifest 必填字段完整；
3. runtime port、artifact store、restore executor 均可注入；
4. 真实 runtime 默认仍为 disabled/fail-closed；
5. Mock 代码不引用 containerd/Kata 私有类型；
6. 代码不修改根目录 containerd/ 或 kata-containers/。

建议命令：

    go test ./internal/checkpoint-agent ./cmd/checkpoint-agent -count=1
    go test ./internal/controller/... -run 'Snapshot|Restore' -count=1
    go vet ./internal/checkpoint-agent ./cmd/checkpoint-agent
    git diff --check

通过条件：focused tests 通过，无编译或 schema 漂移。

### T1：API 和元数据生命周期

步骤：

1. 创建 Running 源沙箱；
2. POST /v1/sandboxes/{sandboxId}/snapshots，显式 snapshotType=VMSnapshot；
3. 断言返回 202、稳定 snapshot ID、Location 和 Creating；
4. 查询 SnapshotRecord/SandboxSnapshot，确认 source sandbox、runtime class、CR UID、generation；
5. 重复提交相同请求，验证幂等或明确冲突；
6. 对不存在、非 Running、非 VM、拓扑不支持的源沙箱验证拒绝；
7. Creating/Committing 阶段删除，验证 409；
8. Ready/Failed 阶段删除，验证 finalizer 和 artifact 清理；
9. 重启 Server，验证 SQLite/CR 对账不会把 Creating 伪装为 Ready。

通过条件：API、CR phase、SQLite 映射一致；缺少 artifact 或 fingerprint 的记录不能成为 Ready。

### T2：Controller reconcile 和 checkpoint-agent

步骤：

1. Controller 读取 Pending CR 并推进到 Committing；
2. agent 使用 operation identity claim；
3. 注入正常 Mock checkpoint；
4. agent 生成实际 archive/OCI bytes；
5. 计算 digest/size 并发布 artifact；
6. 只有 artifact 和 fingerprint 完整后才写回 Succeed；
7. 重复 reconcile，确认 checkpoint 调用次数不增加；
8. 让 claim 过期，确认晚到结果不能写回；
9. 修改 CR generation，确认旧 operation 被拒绝；
10. 模拟 agent 重启，确认 claim/状态可以收敛。

通过条件：调用顺序为 claim → checkpoint → publish → verify → status write；任一步骤失败都不会出现 Succeed。

### T3：artifact 完整性和失败注入

| 用例 | 注入点 | 预期 |
| --- | --- | --- |
| A01 | checkpoint 返回错误 | CHECKPOINT_FAILED，不发布 artifact |
| A02 | checkpoint 超时 | CHECKPOINT_TIMEOUT，不写 Ready |
| A03 | 发布中断 | ARTIFACT_UPLOAD_FAILED，临时文件清理 |
| A04 | digest 改变 | ARTIFACT_DIGEST_MISMATCH，禁止 Succeed |
| A05 | size 截断 | artifact 校验失败 |
| A06 | OCI index 缺 required layer | import 前拒绝 |
| A07 | artifact 路径逃逸 | 读取和删除均拒绝 |
| A08 | 重复发布 | 返回同一 digest，不能产生语义不同的第二份制品 |
| A09 | 删除重试 | 最终收敛，不能卡死 CR finalizer |

每个用例都记录 CR phase、errorCode、artifact 是否残留和重试次数。

### T4：restore gate 和 Mock CRI

步骤：

1. 使用 Succeed 快照创建 BatchSandbox.restoreFromSnapshot；
2. Controller 从 Snapshot CR 读取权威状态，而不是只读 SQLite；
3. 校验 artifact、restore manifest、runtime fingerprint、CPU/memory、RuntimeClass；
4. 创建标准 restore Pod；
5. Mock CRI 校验 Pod annotation、image、RuntimeClass、snapshot UID/generation；
6. 只设置 Pod Running，不设置 Ready，BatchSandbox 必须保持 Pending；
7. 设置 Pod Ready，但 execd 返回 503，仍必须 Pending；
8. execd 返回 200 后，Controller 再次读取 Pod UID、PodIP 和 Snapshot CR；
9. 所有二次校验通过后，才写 BatchSandbox Succeed/Running 和 endpoint；
10. 删除并重建同名 Pod，旧 Pod 的健康响应不能被采纳；
11. 修改 snapshot generation 或 manifest digest，restore 必须失败；
12. 注入 restore timeout，必须得到 RESTORE_TIMEOUT 且不写 Running。

通过条件：Pod Ready、execd health、身份和 manifest 四项同时满足才成功；恢复实例拥有新的 workload identity。

### T5：端到端主场景

场景 E2E-001：正常 checkpoint → restore。

1. API 创建源沙箱并等待 Running；
2. API 创建 VMSnapshot；
3. 等待 CR：Pending → Committing → Succeed；
4. 验证 artifact URI、digest、size、media type、fingerprint、资源和 source identity；
5. API 以 snapshot ID 创建新沙箱；
6. 等待 BatchSandbox 和 restore Pod；
7. 验证 Pod Ready、execd HTTP 200、endpoint；
8. 查询恢复沙箱为 Running；
9. 记录 source/target Pod UID、container ID、snapshot UID、CR generation 和 operation ID；
10. 删除恢复沙箱和快照，验证 artifact/finalizer 收敛。

必备证据：

    api-request-response.jsonl
    snapshot-cr-before-after.yaml
    batchsandbox-before-after.yaml
    agent-structured-log.jsonl
    artifact-manifest.json
    mock-runtime-calls.jsonl
    restore-pod.yaml
    execd-health.json
    cleanup-result.json

## 6. 并发、重启和一致性场景

| 编号 | 场景 | 预期 |
| --- | --- | --- |
| C01 | 两个 Server Pod 同时创建同一快照 | 单一权威 CR，最多一个有效 claim |
| C02 | 两个 agent 同时 claim | 只有一个 claim 成功 |
| C03 | controller 在 Committing 重启 | 状态继续收敛，不重复 checkpoint |
| C04 | agent 在 artifact 发布后重启 | 通过 digest 对账继续完成 |
| C05 | restore reconcile 重复执行 | Pod 和 restore 调用幂等 |
| C06 | source Pod 在 checkpoint 前消失 | SNAPSHOT_SOURCE_NOT_FOUND |
| C07 | snapshot 在 restore 中删除 | restore 停止，不创建 Running |
| C08 | 同一 artifact 恢复两个实例 | 两个 target identity 独立 |
| C09 | 旧 Pod 健康响应延迟到达 | 不能覆盖新 Pod |
| C10 | artifact 被 GC 后请求恢复 | SNAPSHOT_NOT_FOUND 或 artifact missing，fail-closed |

## 7. 观测和证据格式

所有日志和证据必须携带 snapshotId、sandboxId、sourcePodUID、targetPodUID、nodeName、crUID、generation、operationID、claimID、artifactDigest。

每次测试生成 run-summary.json：

    {
      "run_id": "osep0015-mock-20261118-001",
      "backend": "mock",
      "source": {},
      "snapshot": {},
      "restore": {},
      "artifact": {},
      "calls": [],
      "assertions": [],
      "result": "PASS|FAIL|BLOCKED|NOT_RUN"
    }

状态定义：

- PASS：有完整可复核证据；
- FAIL：代码或行为不符合预期；
- BLOCKED：依赖能力缺失，不能用 Mock 伪造；
- NOT_RUN：尚未执行。

## 8. 验收门槛

### Mock 完整链路通过条件

- T0～T5 必选用例全部通过；
- E2E-001 通过；
- artifact digest/size 校验通过；
- identity、generation、CAS 测试通过；
- restore 经过 Pod Ready 和 execd health；
- 至少覆盖 checkpoint、artifact、restore、health 四类失败；
- 至少一个 controller 重启和一个 agent 重启场景通过；
- 业务 Pod 基线无变化；
- 报告明确标注底层为 Mock。

### 真实数据面通过条件

另行完成真实节点证据后，才可追加声明真实 checkpoint-and-continue、artifact export/import、CRI restore、execd continuity、CPU profile、DM UUID、lease、跨节点和 warm。

## 9. 执行顺序和停止规则

执行顺序固定为：

    T0 → T1 → T2 → T3 → T4 → T5 → 并发/重启 → 证据汇总

出现以下任一情况立即停止后续阶段并记录 BLOCKED：

- Mock 适配器绕过上层状态机；
- 没有 CR UID/generation/CAS 校验；
- artifact 没有实际 digest/size；
- Pod Ready 未经过 execd health；
- 旧 Pod 或旧 operation 可以覆盖新状态；
- 测试需要修改 containerd/Kata/Firecracker 源码；
- 测试会影响业务 Pod 或共享运行时。

## 10. 交付物

实现和执行本方案后，应提交：

    docs/reference/osep-0015-full-chain-test-plan-mock-runtime-20261118.md
    tests/api/osep0015/mock-full-chain-*.json
    kubernetes/test/vm_snapshot/mock_runtime_*.go
    kubernetes/test/vm_snapshot/mock_full_chain_test.go
    .tmp-osep0015/mock-full-chain/<run-id>/*

执行报告写入 Obsidian：

    C:\Users\PC\Documents\Obsidian Vault\BoCloud\OpenSandBox\05-OSEP-0015\
    11-Mock底座完整链路验收-YYYY-MM-DD.md

报告必须列出通过项、失败项、阻塞项、未执行项，以及 Mock 与真实数据面之间的证据边界。
