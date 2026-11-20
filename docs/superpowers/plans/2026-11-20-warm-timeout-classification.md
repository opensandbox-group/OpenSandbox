---
title: 预热超时错误分类一致性修复
description: 统一节点 agent 与控制器的超时原因，保持原始预算、身份和清理门禁
---

# 预热超时错误分类一致性修复

已批准的完整设计要求预热采用原始 15 分钟截止时间和显式失败原因；现有控制器已使用 `WARM_TIMEOUT`。第 50、51 报告记录 agent 的差异。本次修复沿用既有错误码，不改变公开 schema、配置或协议。

## 行为与边界

- 节点 agent 将 Go `context.DeadlineExceeded`、gRPC DeadlineExceeded 及其包装错误映射为既有 `WARM_TIMEOUT`，固定文案与控制器一致。
- `errWarmUncertain` 优先于超时，继续保留 `WARM_OPERATION_UNCERTAIN`，不授权清理或重放。
- 普通错误与取消维持 `WARM_FAILED`；不根据错误文本、当前时间或被取消的旁支推断超时。
- Runtime Prepare 与最终 mapping fence 的已过期分支返回可识别的 deadline 原因；缺失 deadline 仍是无效状态，不能伪装成超时。
- 不改变 creation+900s、状态更新的独立短预算、parent cancellation、owner/spec/phase 检查、Ready CAS、completion 证据或清理行为。
- 已 Failed 的历史资源不迁移或改写。

## 执行与验证

1. 保存受影响源码与输入身份，写定时失败测试和 gRPC/包装/不确定优先级/普通错误矩阵，先观测目标失败。
2. 更新运维说明，再实现最小分类修正。最终期限 fence 和 Prepare 直接调用也须可被 `errors.Is` 识别。
3. 运行 focused、相关完整包、Linux/race/vet、文档构建及审查；环境失败单独保留，不计作通过。
4. 在 221 私有测试入口补验，不操作历史 CR。后续候选部署与正常 API 验收使用新资源，并记录集群 Pod 与历史资产生命周期。

本阶段不调整读取并发或减免任何完整 hash，不修改 containerd/Kata 源码，不缩放 Server，不提交或推送。
