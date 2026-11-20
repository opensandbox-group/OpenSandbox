---
title: SnapshotRecord 兼容迁移实施计划
description: 精确双 schema、兼容编码、引用回执保护及节点验收。
---

# SnapshotRecord 兼容迁移实施计划

> 使用 executing-plans 内联实现，按 TDD 执行；复用只读审查者，不派实现代理，不 commit/push。

**目标：** 消除当前 Server 在现有共享 CRD 上的启动阻塞，并建立安全的消费者引用升级路径。

**架构：** 精确双 schema preflight；空引用字段缺省编码；非空引用严格写入与回执一致性保护；先更新消费者再扩 schema。

**技术栈：** 既有 Python repository、Pydantic codec、Kubernetes API，无新依赖。

**规格：** `docs/superpowers/specs/2026-11-20-snapshot-metadata-bridge-design.md`。

## 文件与职责

- `server/.../snapshots/preflight.py`：只接受两个精确版本的 schema。
- `server/.../snapshots/serialization.py`：空引用可选字段缺省，非空完整保留。
- `server/.../snapshots/kubernetes.py`：create/replace 引用回执一致性；保持 CAS。
- `server/.../snapshots/sqlite.py`：获取引用在写事务内约束 Ready。
- `server/.../services/snapshot_service.py`：状态同步保留引用，恢复清理尊重引用阻断。
- `server/tests/test_snapshot_restore_reference_guards.py`：两后端状态转换竞争、引用保留与完整生命周期。
- `server/tests/test_snapshot_metadata_startup.py`、`test_snapshot_repository_kubernetes.py`：失败回归及迁移矩阵。
- `docs/kubernetes/vm-snapshot-operations.md`：先消费者、后 schema 的顺序及回滚界限。

## 审查重点

旧 CRD 对未知字段 strict 拒绝不得误判成功；API裁剪引用不得启动runtime；已有引用在普通状态写入中保持；未知 schema 仍拒绝；正式迁移前必须核清旧消费者，无共享 CRD 偷改。

## 任务

- [x] 编写精确旧 schema 通过及两种schema腐坏拒绝的测试，运行确认旧 schema 正常用例因 properties mismatch 失败；实现最小兼容识别并复跑。
- [x] 编写空引用字段缺省、旧codec读取、旧schema严格拒绝非空引用及裁剪/改写回执拒绝的测试；确认失败后实现编码与写回保护。
- [x] 覆盖新schema的引用获取、状态更新保留、CAS冲突、多实例、多消费者和删除/释放；相关包及Server全量回归，文档构建。
- [x] 数组 items 递归校验；两后端原子 Ready 认领；Ready/Failed/缺少镜像状态同步保留引用；Deleting 引用存在时恢复清理不得触及运行时。全部先复现后修复。
- [x] 独立只读审查；冻结部署输入，刷新集群保护与工作负载消费者清单；在旧CRD独立候选验收HTTP和拒绝未持久化引用。
- [ ] 满足保护及兼容门禁后再自主安排正式Server滚动、共享schema迁移和真实API引用保护验收；阶段报告存Obsidian，未执行项保持开放。

每个实现任务先RED后GREEN。前一阶段报告保留不改写；迁移或当前源码HTTP通过也不等于整体快照功能完成。
