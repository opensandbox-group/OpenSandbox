---
title: 真实制品隔离导入与归属清理验证
description: 在独立运行时验证真实大制品 missing-content 分支，并明确组件与集群验收边界
---

# 真实制品隔离导入与归属清理验证

依据持续目标授权，使用 executing-plans 原生执行。规格为 `docs/superpowers/specs/2026-11-16-osep-0015-full-implementation-design.md` §3.3、§3.4。

选择：在 node-221 新建独立 root/state/socket 的 containerd，禁用 CRI 与业务 snapshotter。通过生产 `ContainerdWarmRuntime.Prepare/Verify/Cleanup` 读取 v11 同一真实 OCI layout。测试单独生成组件操作身份和 journal；原 v11 journal 只读，不冒充真实 CR claim。保留 artifact/source 描述符，明确不覆盖源 publication/BOM 复核或集群 finalizer。

不采用共享 socket 删除 content、仅换 namespace 或第二个全 namespace agent，前者会破坏共享源，后两者不能隔离 CAS 或已有任务。

## 任务及验证

1. 新增 Linux 显式 opt-in 测试 `TestWarmRuntimeLiveRealArtifactImportAndCleanup`。首先执行已有 socket 守卫；拒绝复用 namespace；每个 descriptor 在实际目标 runtime 返回 NotFound 后才能导入。记录源 journal SHA、独立身份、真实导入次数、阶段耗时及完整校验结果。
2. 使用原 900 秒 Prepare deadline，执行生产完整 hash、no-unpack importer、completion、独立 Verify。完成后持久化清理意图，调用生产 Cleanup 两次验证幂等，确认 owned image/completion/lease 消失且无 Task/Container。清理失败保留独立运行时及证据，不对共享运行时做补偿。
3. 只编译测试二进制，生产代码不变。先运行 socket 守卫和未 opt-in 测试，预期守卫通过且实机测试跳过。实机启动前刷新 219/221 生命周期和源/v3～v11 资产基线，运行期间采样，结束复核。
4. 归档第 55 报告、时间、证据和 SHA256 索引，独立审查测试与报告。明确本阶段属于真实制品与运行时组件验收，不能替代实际集群缺失导入 Ready、正常 CR 删除、Guest 恢复或稳定 SLO。

## 审查重点

- socket/root/state 必须与共享 containerd 分离；namespace 不提供 CAS 隔离。
- 原 source/v3～v11 journal、image、lease、CR/finalizer 只读保留。
- 所有 content 导入前确实不存在；不能只凭 importer 调用推断缺失。
- 新身份、runtime 上下文与 journal 一致；重建的组件身份不能描述为集群 CR。
- 失败保留不确定运行时效果；不伪造完成标记以强行清理。

不 commit/push；不改上游源码、Kata 配置、共享部署或业务 Pod。生产代码未修改，因此本阶段新增的是真实依赖集成验收，不声称生产行为的 RED→GREEN 修复。
