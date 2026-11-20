---
title: OSEP-0015 底座完整链路验收与耗时报告（2026-11-18）
description: 在不依赖 T2、containerd、Kata 和 Firecracker 真实快照数据面的前提下，验证 OpenSandbox 上层快照保存与恢复链路，并记录本轮测试耗时。
---

# OSEP-0015 底座完整链路验收与耗时报告

- 测试日期：2026-11-18
- 测试范围：OpenSandbox 上层完整链路
- 底层策略：使用隔离运行时适配、隔离制品发布器和 fake Kubernetes client 绕过当前真实 T2/CRI 阻塞
- 代码工作区：`D:/BoCloud/Sand_box/opensandbox/.claude/worktrees/osep-0015-vm-snapshot`
- 本轮没有修改 `containerd/`、`kata-containers/`、Firecracker 或 GPU webhook/controller，没有重启共享 containerd，也没有操作业务 Pod。

## 结论

本轮 OpenSandbox 上层完整链路通过。测试覆盖了 checkpoint-agent claim、checkpoint、artifact 归档、SHA-256/size 校验、SandboxSnapshot 状态写回、restore manifest 和镜像引用传播、标准 restore Pod 创建、Pod Ready、execd health gate、BatchSandbox 成功状态和 endpoint 发布。

隔离底座链路单测内的业务阶段耗时约 **15 ms**；Go 测试进程耗时 **3.758 s**。Server 回归为 **1587 passed, 1 skipped, 28 warnings**，pytest 进程耗时 **42.829 s**（pytest 自报测试执行时间 38.38 s）。

这不能证明真实 containerd checkpoint、Kata/Firecracker VM restore、T2 CPU profile、device-mapper UUID/lease、跨节点 warm restore 或真实 CRI restore 已验收。219/221 真实数据面仍受既有 CPU profile 和 provenance/lease 证据缺口阻塞。

## 测试结果

| 编号 | 命令/场景 | 结果 | 耗时 | 证据 |
| --- | --- | --- | ---: | --- |
| M01 | 完整 checkpoint→restore 链路测试 | PASS | 3.758 s（测试进程）；业务链路 15 ms | `kubernetes/.tmp-osep0015/rerun-20261118/` |
| M02 | `go test ./internal/checkpoint-agent ./cmd/checkpoint-agent -count=1` | PASS | 9.106 s | `kubernetes/.tmp-osep0015/rerun-20261118/checkpoint-agent.timing` |
| M03 | controller Snapshot/Restore 聚焦回归 | PASS | 9.544 s | `kubernetes/.tmp-osep0015/rerun-20261118/controller.timing` |
| M04 | `go test ./test/vm_snapshot/... -count=1` | PASS | 4.130 s | `kubernetes/.tmp-osep0015/rerun-20261118/vm-snapshot.timing` |
| M05 | `go vet ./internal/checkpoint-agent ./cmd/checkpoint-agent ./internal/controller` | PASS | 3.849 s | `kubernetes/.tmp-osep0015/rerun-20261118/go-vet.timing` |
| M06 | `uv run pytest -q`（使用临时 SQLite 配置） | PASS：1587 passed, 1 skipped, 28 warnings | 42.829 s（pytest 自报 38.38 s） | `server/.tmp-osep0015/rerun-20261118/server.timing` |
| M07 | `gofmt` + `git diff --check` | PASS | — | 工作树检查输出；仅有 Git 的 LF/CRLF 提示 |

## 完整链路阶段耗时

来自本轮完整链路日志：

| 阶段 | 耗时 |
| --- | ---: |
| checkpoint-agent claim + checkpoint + 状态写回 | 11 ms |
| artifact digest/size 校验 | 0 ms |
| restore Pod 创建和 manifest/image 传播 | 0 ms |
| Pod Ready + execd health gate + BatchSandbox 成功 | 1 ms |
| 从测试开始到最终 endpoint 发布 | 15 ms |

该表是 fake client 和进程内隔离适配层的执行耗时，不是 219/221 节点上的 VM 启动或恢复延迟。

## 已验证的上层断言

- Snapshot CR 只有在 artifact digest、size、URI、runtime fingerprint 和 source identity 完整后才进入 `Succeed`。
- restore Pod 继承快照的 runtime class、restore image 和 manifest digest，并设置 `imagePullPolicy=Never`。
- Pod 只有同时满足 Ready 和 execd health gate 后，BatchSandbox 才进入成功状态并发布 endpoint。
- restore 使用新的目标 workload identity，不复用 source Pod UID。
- restore manifest 不匹配时 health gate 失败，不能推进到成功状态。
- 代码格式、聚焦 Go vet、VM snapshot 测试和 Server 全量回归通过。

## 未完成、阻塞和未运行项目

| 状态 | 项目 | 说明 | 修复建议 |
| --- | --- | --- | --- |
| BLOCKED | 真实 containerd checkpoint/restore | 当前真实数据面仍有 T2 `InvalidCpuModel`、旧备份 `CPUTemplate` 为空、restore resolver 固定 T2 的问题；本轮按授权没有修改 containerd/Kata 源码 | 在单独变更中让 restore 入口读取受信 runtime profile，并保留 BOM、CPU、资源和 artifact 完整性校验；先在隔离 handler 上验证 |
| BLOCKED | 真实 Kata/Firecracker VM restore | 缺少可核验的 DM UUID、lease 和完整 runtime provenance，不能把隔离适配结果或手工 manifest 当作生产证据 | 补采集 source/target VM、DM、lease、Kata patch-set、guest agent digest，并完成真实 CRI cold restore |
| NOT_RUN | 219/221 真实端到端 checkpoint→restore | 本轮目标是先验证上层完整链路，避免再次触碰共享业务运行时 | 真实数据面阻塞解除后执行 T5 用例 |
| NOT_RUN | 外部对象存储、跨节点 warm restore、GC/finalizer 长周期验证 | 不属于本轮底座验收 | 在真实 artifact publisher 和独立 handler 就绪后单独执行 |

## 证据目录

- Go 证据：`D:/BoCloud/Sand_box/opensandbox/.claude/worktrees/osep-0015-vm-snapshot/kubernetes/.tmp-osep0015/rerun-20261118/`
- Server 证据：`D:/BoCloud/Sand_box/opensandbox/.claude/worktrees/osep-0015-vm-snapshot/server/.tmp-osep0015/rerun-20261118/`
- 完整链路测试源码：`kubernetes/internal/controller` 测试目录
- 测试方案：本轮测试方案文档

## 复现命令

```powershell
cd D:/BoCloud/Sand_box/opensandbox/.claude/worktrees/osep-0015-vm-snapshot/kubernetes
go test ./internal/controller -run 'Snapshot|Restore' -count=1 -v
go test ./internal/checkpoint-agent ./cmd/checkpoint-agent -count=1
go test ./internal/controller -run 'Snapshot|Restore' -count=1
go test ./test/vm_snapshot/... -count=1
go vet ./internal/checkpoint-agent ./cmd/checkpoint-agent ./internal/controller

cd ../server
$env:SANDBOX_CONFIG_PATH=(Resolve-Path '.tmp-osep0015/test-run-config.toml')
uv run pytest -q
```

## 变更边界

本轮只验证和记录 OpenSandbox 工作区中的实现；没有自动 commit、push、merge 或发布。真实节点验收仍需在得到明确运行时入口和 CPU profile 修复授权后另行执行。
