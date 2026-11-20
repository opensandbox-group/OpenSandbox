---
title: Resolver 稀疏发布实现计划
description: 保持完整内容身份并降低新 resolver 发布的物理占用
---

# Resolver 稀疏发布实现计划

> 使用 executing-plans 在当前会话逐任务执行；用户已将实施计划与运行时编译部署决策交由执行者安排。保持禁止自动提交和禁止修改上游源码的约束。

**目标：** 新 resolver 发布保留大段零区，完整 bytes、size、SHA256 和恢复门禁保持。

**架构：** `copyRestoreObject` 复用现有 `sparsePayloadWriter`，完整输入同时进入哈希器。复制成功后 Truncate 到完整逻辑长度，然后关闭文件；任何写入、截断或关闭失败都不返回成功 descriptor。

**技术栈：** Go、Linux/XFS 稀疏文件、现有原子发布与 sealed inventory。

**规格：** `/docs/superpowers/specs/2026-11-20-resolver-sparse-publication-design`。

## 全局约束

- 只修改 OpenSandbox；保留所有历史源及 v3～v9 资产。
- 不放宽 900 秒、完整哈希、inventory、completion、source/mapping/Ready CAS。
- 本地实现完成后才安排候选和新合法快照，不复用旧密集源证明新路径。
- 不 commit/push，不修改 Kata/containerd/Firecracker 源码。
- 现有工作树含大量未提交历史变更，用任务前逐文件副本界定本次增量。

## 审查重点

1. 全零或尾部零区：截断必须保留逻辑长度，不得漏字节。
2. 零区中的篡改：完整哈希必须拒绝。
3. 删源后：resolver 必须是独立文件且完整验证通过。
4. 取消和 O_EXCL 冲突：不能返回成功或覆盖现有目标。
5. 非零负载：内容与摘要不变，不能引入不受控内存增长。

## 任务 1：实现并验证稀疏复制

文件：`kubernetes/internal/checkpoint-agent/restore_manifest.go`、新逻辑和 Linux 测试文件、`docs/kubernetes/vm-snapshot-operations.md`。

- [x] 保存精准输入和文件副本；先更新操作文档。
- [x] 添加 `TestCopyRestoreObjectLogicalContents`：全零、尾零、非对齐、短文件和非零文件的完整内容、size、digest。
- [x] 添加 Linux `TestStageRestoreArtifactsPreservesSparseObjects`：真实 Stage 出口分配小于逻辑的一半，删源后经 `verifyCompleteResolverPublication` 校验；修改零区后拒绝。
- [x] 运行 Linux focused，Expected: 当前密集写入导致物理分配断言失败。
- [x] 最小修改 `copyRestoreObject`：复用 writer，成功后 Truncate，错误优先级为 copy/Truncate/Close。
- [x] 重跑 focused，Expected: 全部通过；保存实际分配数。
- [x] Windows 逻辑 focused；Linux 相关包、race、vet、文档构建。环境失败原样报告。
- [x] 独立审查精准增量；任何重要发现先 RED 再修复。

## 任务 2：实机候选与新源验收

- [x] 本地结果合格后读取最新 219/221 资源、Pod、进程与资产基线。
- [x] 仅更新 checkpoint-agent；回滚为当前 read-diagnostics-v1。
- [x] 用现有测试源正常创建独立 SandboxSnapshot，等待正常 claim/sealed publication，核对完整内容身份和分配量。
- [x] 从创建前启动采样，创建新 WarmMapping，在原 900 秒内核对 Ready 或完整失败原因。
- [x] 保留所有旧资产，归档节点测试证据与耗时，继续删除保护、导入及 cold 路径剩余验收。

本计划不把 Warm Ready 当作 Guest restore、跨节点亲和或 OSEP-0015 全量完成。
