# WarmMapping 最终只读复核并行实现计划

> 执行方式：executing-plans 当前会话内联执行；用户已批准第 41 报告方案及本地代码、测试范围。

**目标：** Prepare 成功后并行执行 publication revalidation 和 runtime Verify，全部通过后才允许最终门禁和 Ready CAS。

**架构：** 复用 runWarmPublicationChecks 的两路并发、失败取消及 join 行为。sealed inventory 比对放在 publication 分支，失败即取消 runtime 分支；成功后最终 source、mapping 和 Ready 使用原父 context。

**技术栈：** Go、现有 errgroup、临时文件与 bufconn RPC 测试。

**规格：** Obsidian `05-OSEP-0015/41-阶段计时部署与v7预热验收-2026-11-19.md` 的判断与修复建议及本次用户确认。

## 全局约束

- 保留 900 秒原始绝对截止时间、完整 hash、completion 前后检查、retained Ready 语义。
- publication 内最多两路文件读取，外层两路复核合计最多三路读取。
- 仅本地代码、测试及报告；不编译生产候选、不部署、不创建 v8、不修改上游源码、不操作集群、不提交或推送。
- 历史未提交变更与全部证据保留；本轮用独立 before 副本区分变更。

## 文件与审查重点

- `kubernetes/internal/checkpoint-agent/warm_executor.go`：仅替换最后两条串行只读复核。
- `warm_executor_parallel_test.go`：执行器级并发屏障、失败双向取消及等待退出、父取消/截止时间、单分支完成不得 Ready。
- `warm_timing_test.go`：日志 sink 同步及局部顺序断言，两个分支结束后才允许最终门禁。
- 复用既有 sealed inventory、late source/mapping、CAS 冲突、retained、cleanup 回归。
- 审查重点：一条分支失败但另一条仍运行；子 context 成功后取消影响最终门禁；deadline 被延长；inventory mismatch 未取消；并发日志 sink 数据竞争。

## 任务 1：并行最终复核

- [x] 保存当前源文件与 SHA 基线及工作树状态。
- [x] 先写执行器并发屏障测试，旧串行实现两个子场景按预期失败，RED 证据保留。
- [x] 复用两路检查 helper，publication 分支内完成 sealed inventory 比对，保留原错误与门禁。
- [x] 更新计时测试的线程安全 sink 和局部顺序断言，最终 focused 24 pass / 1 skip。
- [x] 执行四包回归、vet、Linux 测试入口交叉编译及本地 WSL、focused race、文档构建。全量存在未修改路径的 Windows rename 与 WSL 缺失计数器失败，未报告全绿。
- [x] requesting-code-review 独立审查通过，无有效问题。
- [x] Obsidian 第 42 报告与 README 索引已归档；证据 SHA 和链接校验通过。全量限制与未部署边界明确记录。

不执行 commit/push。生产候选编译部署和 v8 在本阶段交付后另行申请。
