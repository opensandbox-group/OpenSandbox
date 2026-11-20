---
title: 消费者删除门禁部署与验收计划
description: 补齐当前控制器部署缺口并保护既有 Pod 与快照资产
---

# 消费者删除门禁部署与验收计划

问题、失败 trace 和旧二进制身份见 Obsidian 第 50 报告。本地实现已存在，本阶段优先验证与部署，不增加公开协议或修改上游源码。

1. 保存旧 Deployment、运行二进制身份、全量 BatchSandbox / Snapshot / WarmMapping 以及 Pod 基线。确认不存在会被新代码继续删除的存量资源；存量恢复请求均为无到期时间的终态。
2. 核对现有本地删除门禁回归。运行控制器相关包完整 Windows 回归和 Linux 原生测试；明确记录 envtest、历史时间精度测试等限制。编译前后校验输入 hash。
3. 独立审查当前控制器启动与生命周期路径，关闭重要发现后再部署。保留现有 Deployment spec、flags、replicas，仅 UID/RV/spec 条件替换镜像。保留旧 image 作为回滚，检查 CRD/RBAC 依赖。
4. 新名字执行正常 CR 测试：缺失源的 VM Snapshot、已 pin UID 的 Pending/Failed consumer；错误 UID DELETE 返回 Conflict；正确 DELETE 后 source finalizer 保留，删除测试 consumer 后 source 正常删除，全程无 owned Pod。
5. 归档部署与测试耗时、运行二进制身份、全程 Pod 和历史 CR/资产对照。第 50 报告保留原始失败事实，新增后续报告记录修复。

不得缩放 Server、删除业务 Pod、删除历史源或 v3～v10、变更 containerd/Kata 配置、commit/push。已授权由执行者安排运行时编译部署决策，无需重复申请。
