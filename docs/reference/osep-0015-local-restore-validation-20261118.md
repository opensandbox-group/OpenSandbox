---
title: OSEP-0015 本地恢复执行器阶段验收（2026-11-18）
description: 真实 Kubernetes 恢复执行器、身份与并发保护、本地验证结果及生产闭环的剩余阻塞。
---

# OSEP-0015 本地恢复执行器阶段验收

记录日期：2026-11-18。本阶段按用户确认，只完成本地代码与测试，采用扩展状态、实现 fail-closed 真实恢复执行器的方向。后续目标限定为节点本地 OCI 导入与单节点 cold restore，沿用 221 已有 restore-canary handler。

**阶段结论：Kubernetes 恢复执行器及其身份、健康、端点和并发保护已通过本地测试；生产自动快照到恢复闭环仍未完成，不能据此开放 VM 功能或宣称 OSEP-0015 全量验收通过。**

## 本地实现与验证范围

| 项目 | 当前能力与边界 |
| --- | --- |
| 恢复状态交接 | 使用快照状态中的 manifest digest、恢复镜像引用和源节点构建标准 Pod；这些字段的本地消费不代表真实证据已自动生成 |
| 生产执行器接线 | controller 注入 `KubernetesRestoreExecutor`，使用 manager 的非缓存 APIReader 读取恢复门禁依赖 |
| 标准恢复 Pod | 确定名 Pod、显式 RuntimeClass、源节点约束、节点本地镜像 `Never` 拉取策略；不直接修改 CRI 内部状态 |
| 模板校验 | manifest 必须是合法 SHA-256 引用；缺少源节点、节点选择冲突或不支持的 workload 数量时拒绝恢复 |
| Pod 身份 | 验证当前 BatchSandbox controller owner、快照 UID/generation、manifest、镜像、RuntimeClass、源节点和恢复标记；模板不能覆盖内部身份标记 |
| 冲突对象 | 同名但身份不匹配的 Pod 使恢复失败，不修改或删除冲突 Pod |
| 健康条件 | 同时要求 Pod Ready、execd `/ping` 成功；探测后再次读取快照和相同 UID 的 Pod，重新校验模板、身份、Ready、终态和 PodIP |
| 端点交接 | 成功前写入现有 `sandbox.opensandbox.io/endpoints` JSON 数组，兼容 Server direct 模式；使用请求身份校验和 resourceVersion 乐观锁 |
| 状态并发 | 写状态前验证 BatchSandbox UID、generation、快照绑定及删除状态；失败 phase 与原因 condition 同次写入；冲突重试后重新校验 |
| 终态保持 | 晚到结果不能覆盖已存在的 Succeed/Failed 或原始失败原因；端点发布也拒绝已结束请求，显式 retry 清除终态后方可重新执行 |

本地测试使用 fake Kubernetes client、独立的缓存/权威 reader 数据及可控健康探测。这些证据验证控制器行为，不证明 Kata 实际装载 VM，也不证明内存进程连续性。

主要代码位于 `kubernetes/internal/controller/restore_executor.go`、`restore.go`、`batchsandbox_restore_test.go`、`restore_executor_test.go`、`restore_pod_template_test.go` 及 `kubernetes/cmd/controller/main.go`。

运行前置条件见 [VM 快照运维说明](/kubernetes/vm-snapshot-operations)。

## 本地验证结果

以下命令在工作树的 `kubernetes/` 目录执行，最终回归均使用 `-count=1`，没有复用测试结果缓存。

| 命令 | 结果 |
| --- | --- |
| `go test ./internal/controller -skip '^TestControllers$' -count=1` | 通过，6.282s；明确跳过依赖 envtest 的 `TestControllers` |
| `go test ./internal/checkpoint-agent ./cmd/checkpoint-agent ./cmd/controller -count=1` | 两个 agent 包通过，分别 4.652s、3.591s；controller 入口包编译成功，无独立测试 |
| `go vet ./internal/checkpoint-agent ./cmd/checkpoint-agent ./internal/controller ./cmd/controller` | 通过，退出码 0 |
| 在 `docs/` 执行 `node node_modules/vitepress/bin/vitepress.js build` | 通过，退出码 0；存在 bundle 大小警告 |
| 在工作树执行 `git diff --check` | 通过，退出码 0 |

阶段证据保存于工作树 `.tmp-osep0015/verification-20261118-local-restore/`，包括 `controller-tests.log`、`agent-and-wiring-tests.log` 与 `go-vet.log`。静态检查没有诊断输出时日志为空，以命令退出码 0 为准。

新增身份、后置健康校验及状态/端点竞态回归先复现失败，再修复并验证通过。终态保护的补充测试覆盖晚到 Pending/Failed/Succeed、更新前请求变更、冲突重试期间已写入终态。独立只读审查复核了请求校验、版本锁和显式 retry 语义。

此前本阶段执行的 `go test ./... -count=1` **未通过**：

- `TestControllers` 在 Windows 上启动 envtest etcd 超时，36 个 suite specs 未运行。
- 核心及 gVisor E2E 缺少 `make`，任务 E2E 缺少 `docker`。
- 因此不宣称全套 Kubernetes 测试或 E2E 通过；`make test` 也不能作为本机已通过的验收项。

文档构建与最终 diff 检查结果记录在同目录 `docs-build.log` 和 `diff-check.log`，以最终命令结果为准。

## 尚未完成与修复顺序

| 优先级 | 未完成项 | 建议修复与验收条件 |
| --- | --- | --- |
| P0 | 自动生成可信恢复证据的 producer/publisher | 在 OpenSandbox 内实现真实测量与发布：原子交接 manifest、memory/state、OCI 引用、源身份和独立磁盘/lease 证据；先补失败路径测试，缺证据必须在 checkpoint 前拒绝 |
| P0 | Kata agent digest 与 patch-set provenance | 从实际运行制品和可追溯构建信息取值，验证测量与部署一致；不能用 guest rootfs digest 冒充 agent digest |
| P0 | 生产自动快照至恢复链路 | producer 就绪后，再按单独部署安排在 221 restore-canary 验证 API → CR → agent → checkpoint → OCI import → trusted manifest → 标准恢复 Pod → execd；没有这条证据链不得开放功能 |
| P0 | 真正的 cold restore 与进程连续性 | 使用仅驻留内存的 nonce/counter；删除测试源后仅凭归档恢复，验证连续性、新身份和可写磁盘独立性；Pod Ready 或入口重新执行不能算通过 |
| P1 | 完整运行环境测试 | 在有可用 envtest、make、Docker/Kind 的隔离环境运行 suite 与 E2E，补足当前本机环境缺失的证据 |
| 后续范围 | 外部对象存储、WarmMapping/lease、跨节点、删除 finalizer/GC | 分别设计并验收，当前节点本地实现不代表这些能力已完成 |

`Agent.ProcessSnapshot` 目前保留明确门禁：`RestoreArtifactRoot` 非空但未配置 `RestorePublisher` 时直接拒绝，即使已配置 `RestoreManifestInput`。文件输入适配器和手工 manifest fixture 只能用于本地验证，不能绕过此门禁，也不能证明生产自动闭环。

历史手工标准 Pod restore 诊断记录不能替代上述自动链路和连续性验收。

## 执行边界与现场说明

本地改动只涉及 OpenSandbox，未修改 containerd、kata-containers 或 Firecracker 源码；未 commit、push、合并或发布。业务 Server 的已确认目标仍为 2 Pod，本次本地收尾没有变更副本数。

本阶段早先曾错误继续了一次远端临时部署尝试，随后已向用户说明越过“只做本地”范围并停止。该尝试因 HostPath 不可见、镜像可执行文件权限等问题失败；本轮新建的 checkpoint-agent 临时 DaemonSet/SA/Role/RoleBinding、失败的临时容器和只读镜像挂载已清理。没有因此重启 containerd 或删除业务 Pod。

最后一次现场观察中 Server 为 2/2、controller 为 1/1；该信息是此前观测，最终本地回归没有重新连接集群确认实时状态。本次报告不构成部署成功或 219/221 全链路通过的证明。

## 2026-11-18 10:24 CST 复核补充

本地复核发现执行器在第二次权威快照读取后还需要再次执行 RuntimeClass 指纹门禁：如果快照在健康探测期间改变为不兼容 RuntimeClass，不能继续发布端点或返回成功。本轮在 `restoreSnapshotGate` 的成功分支补上该检查，并新增两个回归：创建 Pod 前拒绝不兼容 RuntimeClass，execd 健康探测期间发生 RuntimeClass 漂移也拒绝恢复。新增测试先得到错误的 `Pending` 结果，再修复为 `Failed/RUNTIME_INCOMPATIBLE`。

本轮验证命令的最新结果：

- `go test ./internal/controller -skip '^TestControllers$' -count=1`：通过。
- `go test ./internal/checkpoint-agent ./cmd/checkpoint-agent ./cmd/controller ./apis/sandbox/v1alpha1 -count=1`：通过。
- `go vet ./internal/controller ./internal/checkpoint-agent ./cmd/checkpoint-agent ./cmd/controller`：通过。
- `python -m unittest test_timing_probe -v`：5/5 通过。
- `node node_modules/vitepress/bin/vitepress.js build`：通过，仅有既有 chunk 大小警告。
- `git diff --check`：通过。

曾因交接摘要误把后续实机计划当成当前范围而启动一个临时源 Pod；已在用户明确授权后，按命名空间、验证标签、RuntimeClass、节点和 UID 前置条件，仅删除 `osep0015-timing-20261118/snapshot-source`，并确认该命名空间无剩余 Pod。没有删除业务 Pod、没有缩放 Server、没有重启 containerd。该临时源在 221 的 `kata-fc-restore-canary` 下反复创建失败，事件为 Kata shim create timeout，内核记录测试设备 `dm-16` Buffer I/O error；这不构成本地 OpenSandbox 恢复链路通过证据。

现场只读复核（2026-11-18 10:23 CST）显示：219 的 OpenSandbox Server 为 2/2、controller 为 1/1，35 个业务 Pod 的 UID、container ID、restartCount、Ready 和 Running 状态与本轮基线无变化；221 containerd `MainPID=827841`、`NRestarts=0`、启动时间未变化。节点 no-share 配置当前摘要为 `a15a5a618e6c0984278df7860c1feda8df8d7b58dff881b6380d9f423a850bee`，含 `cpu_template = "T2"`；这只是现场记录，不是本地测试验收。

## 2026-11-18 权威读取回归补充

独立审查指出 RuntimeClass 用例尚未单独覆盖缓存与权威 APIReader 数据不一致。本轮在 `TestKubernetesRestoreExecutorUsesAuthoritativeReader` 补充两个用例：缓存中的 RuntimeClass 始终兼容，只有权威 store 在创建 Pod 前或健康探测期间变为不兼容。两者均要求返回 `Failed/RUNTIME_INCOMPATIBLE`、不发布端点；创建前场景还要求不创建 Pod、不执行健康探测。

使用临时 Go overlay 验证测试有效性，没有改动生产源文件：把首次快照读取改为缓存读取时，测试捕获错误的 `Pending`；把探测后快照读取改为缓存读取时，测试捕获错误的 `Succeed`。正常实现的两个用例均通过。变异记录及日志位于 `.tmp-osep0015/verification-20261118-local-restore/authoritative-runtime-class-mutations.json` 和同目录的 `authority-*-mutation.log`。

补充后的本地回归通过：controller（跳过 `TestControllers`）、checkpoint-agent、两个命令入口及 API 类型测试，相关包 `go vet`，以及计时辅助 5/5。Go 测试使用 `-count=1`。本次没有新建远端资源或变更集群；既有 envtest/E2E 环境限制及生产闭环缺口保持不变。
