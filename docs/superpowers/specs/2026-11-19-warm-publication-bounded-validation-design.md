---
title: Warm publication 有界并行校验设计
description: 保留两轮完整验证与原始截止时间的文件校验调度设计。
---

# Warm publication 有界并行校验设计

## 依据与目标

第 36 阶段 v5 在 900 秒预算内完成 Prepare，但后续完整复核超时。第 35 阶段同一约 21 GiB 制品的 archive、OCI、resolver 串行读取分别约 51、98、203 秒。此次只优化同一轮内独立文件表示的调度，不改变校验语义和绝对截止时间。

## 方案

路径、归属、UID、完成 journal 和空 resolver 根门禁先串行验证。随后优先调度 resolver，另一路依次执行 archive 和 OCI，最多同时运行两个校验。每项仍完整校验大小、摘要、目录和 inventory。任何错误取消同批其他校验，等待所有读取退出后返回原始错误；已取消请求不开始新读取。返回后使用父 context 执行逻辑模板、磁盘 lease、BOM/profile 和最新 source fence。

保留 Prepare 前与 Ready 前两轮完整验证、运行时 content/completion 验证以及最终 mapping CAS。不缓存校验结果，不延长 15 分钟预算，不新增公开配置。并发只能减少墙钟时间，不能预先保证 Ready。

## 备选与取舍

继续串行无法消除现有累计耗时；跳过第二轮可能接受准备期间被改动的源；扩大预算改变现有行为。选择最多两路并行以控制共享节点负载。若 CPU 或磁盘竞争使其无效，保留实测结论，再评估读取路径，不能把性能假设写成验收结果。

## 验证

以 channel 屏障检查两项同时开始、第三项等待、错误取消、父取消、等待退出和父 context 保持可用。用现有真实文件损坏、空根、late fence 和读取量测试保护完整性。221 只读测试必须调用与生产相同的组合校验入口；原串行分段测试仅用于历史对照。节点测试前后记录 Pod 和 containerd 生命周期。

范围限 OpenSandbox；不修改 Kata/containerd/Firecracker，不接入 S3/GCS，不处理 T2/vsock，不修改业务 Pod，不提交或推送。

## v6 后的完整执行器计时

第 39 阶段只读诊断分别测得 transport 52.344 s、containerd content 144.306 s、组合发布文件 212.515 s；这些独立计时不能还原 v6 的真实最后断点。继续执行现有后续任务，为同一操作记录阶段开始和结束，不改变调度或门禁。

使用现有 controller-runtime context logger，按 namespace、mapping、UID、generation、operationID、source UID 和 node 关联。覆盖初始 publication、Prepare、准备后 publication、runtime Verify、最后 source/mapping fence、Ready 状态提交，以及 publication 文件/节点测量、Prepare 内 transport、content、import、metadata 和 completion 验证。开始日志用于辨认进程中断时尚未结束的阶段；结束日志含单调时钟耗时、原始 deadline 剩余秒数及成功/失败/取消/超时分类。阶段日志不记录原始错误、制品内容或凭据，也不作为完成回执或清理权限。

这是执行者为既有诊断任务选择的实现方式；没有新增公开配置、CRD 字段或运行时协议。测试须覆盖真实执行器的成功和失败分支、取消/超时结果、身份关联与原始错误不出现在日志中；保留全部既有完整性和生命周期测试。完成本地测试和审查后再申请新候选编译部署，不自动新建集群请求。
