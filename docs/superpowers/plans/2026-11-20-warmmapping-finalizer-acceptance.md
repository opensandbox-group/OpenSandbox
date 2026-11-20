---
title: WarmMapping 正常删除与 finalizer 验收计划
description: 通过新建真实集群样本验证归属清理，保留全部历史源和 v3 至 v11
---

# WarmMapping 正常删除与 finalizer 验收计划

使用 executing-plans 在当前隔离工作树内执行。规格为 `docs/superpowers/specs/2026-11-16-osep-0015-full-implementation-design.md` §3.3、§3.4；持续目标授权自主决定测试与部署，本阶段不需要部署。

**目标：** 在已有 221 agent 上，经正常 Kubernetes 创建新样本 `osep0015-device-20261118/warm-device-20261120-v12-cleanup`，验证 Ready 后正常删除、归属 image/completion/lease 清理、持久化 cleanupComplete 和 CR finalizer 收敛。

**决定：** 复用真实稀疏源 `snapshot-device-sparse-20261120`，不改源 UID/BOM/制品，不改状态、不移除 finalizer，不人为删除共享 content。v12 使用创建起算的原 900 秒预算，排队时间计入。单 worker 被 v11 现场复核占用造成的等待属于真实结果；失败须保存结果与 journal，不把失败样本表述成 Ready 删除验收。

## 文件与接口

- 本计划描述验收边界。
- `.tmp-osep0015/warm-finalizer-20261120/cluster.py`：基线、创建、观察、带 UID/resourceVersion 前置条件的正常 DELETE、删除收敛与最终对照。
- 同目录 `watch-pods.py`、`node_audit.py`：复用前阶段只读采样与历史资产对照逻辑，写入本阶段独立目录。
- 本阶段不修改产品代码、不编译/部署组件；实机测试验证现有行为，不声称生产修复的 RED→GREEN。

## 任务

- [ ] 刷新 219/221 Pod、21 个历史 CR、原始源/稀疏源及 v3～v11 journal/image/lease 基线，核对 Server 2/2、agent 身份/镜像及共享 containerd。
- [ ] 运行 Pod 采样；新建 v12，记录创建时间、UID、claim、deadline、状态变化及 agent 阶段日志。Ready 必须在原 900 秒内；观察超时只停止观察，不视为任务失败或重建依据。
- [ ] 仅 Ready 后读取 v12 的持久化 journal 和 runtime metadata，确认 mutationsFinished、精确归属 image/completion/lease。通过普通 Kubernetes DELETE（UID/resourceVersion 前置条件）发起删除，保留 DELETE 响应和过程。禁止强制删除或手动移除 finalizer。
- [ ] 确认同 UID CR 已消失、journal cleanupStarted/cleanupComplete 为真、v12 image/completion/lease 全消失。重复 GET/DELETE 返回 NotFound；不将 namespace/content 查询为空推断为全局物理 CAS 回收。
- [ ] 复核历史资产与 Pod 生命周期，归档第 56 报告、完整时间/结果、原始证据及哈希。独立审查本阶段脚本和报告；总目标保持未完成。

## 审查重点

- 唯一新样本的真实 UID 和 DELETE 前置条件必须匹配；不得操作历史 CR、源或业务 Pod。
- 删除验收必须包含真实 runtime 效果清理；未 claim/未 mutationsFinished 的对象消失不能替代 Ready 后清理。
- 等待、900 秒执行 deadline 与删除收敛时间分别计时，不重置或延长原预算。
- 历史 journal SHA、runtime 元数据和 CR 原文前后对照；license DaemonSet 周期性 Pod 单列。
- 现场 hash 会占用工作队列。发生超时须记录 claim 等待与当前执行阶段，并据证据决定后续修复；不启动另一个争抢相同对象的 worker。

保持 containerd/Kata/Firecracker/GPU 源码、Server 副本和既有部署不变。不 commit/push/merge/release；不接入 S3/GCS，不推进 T2/vsock。

## 实测后的执行裁决

v12 在原 deadline 返回 WARM_TIMEOUT，没有 Ready；此前只读观察已捕获 mutationsFinished 和完整归属 image/completion/lease。按 §3.4 继续验收 **Failed 对象的正常删除**：删除前再次校验相同 UID/operation、正向完成回执及全部归属资源，只使用 UID/RV 前置条件的正常 DELETE。不得把该结果称为 Ready 后删除通过，原计划的 Ready 删除项继续未完成。若已自动清理或归属证据不足则停止该删除步骤并记录实际状态，不修改 journal 或 finalizer。
