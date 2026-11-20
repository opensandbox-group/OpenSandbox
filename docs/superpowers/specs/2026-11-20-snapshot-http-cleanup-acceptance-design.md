---
title: 节点 HTTP 快照与模板清理验收设计
description: 真实节点 HTTP 创建、快照预热与模板级联清理验收。
---

# 节点 HTTP 快照与模板清理验收设计

依据 OSEP-0015 删除模板及用户故事 1、3，以及完整实现设计 §3.4、§6 的异步删除完成确认要求。本阶段验收已有实现，沿用已授权的节点自主测试范围；不引入新的产品接口或运行时语义。

## 目标与成功标准

在真实 Kubernetes API、现有 controller 和 node-221 checkpoint-agent 上，从候选 Server HTTP 接口正常创建独立预装 execd 的源沙箱、创建 VM 快照并轮询终态、请求预热，最终通过 HTTP DELETE 删除该新模板。只在节点归属清理及 CR finalizer 收敛后，允许公共元数据消失；删除未收敛时须保持 Deleting/409，不能伪报 204。已存在的源、稀疏源、v3～v11、Server 2 Pod 与业务 Pod 全部保护。现有 agent 的 watch namespace 固定为 `osep0015-device-20261118`，本轮复用该 namespace，所有新建对象以本轮 UUID/UID 白名单和独立标签隔离，不扩展既有 agent 作用域。

本阶段使用现有 Server 镜像提供依赖，当前 OpenSandbox Server 源码以只读目录挂载到独立容器，HTTP 仅监听 master-219 loopback 的独立端口。配置指向现有 agent 允许的测试 namespace，启用 Kubernetes SnapshotRecord 后端及 VM snapshot；请求使用当前已实现的 preinstalled execd 模式。独立源沙箱通过正常 HTTP 创建，不把历史裸 Pod 冒充 BatchSandbox，不预填成功状态、元数据或制品。

## 边界与安全条件

- 不修改 containerd/Kata/Firecracker/GPU 源码；不变更现有运行时配置，不重启共享 containerd。
- 不缩容或替换现有 Server。候选 HTTP 的结论只适用于此明确记录源码哈希的候选入口，不能宣称既有 Server 镜像已更新。
- 新源使用 kata-fc-restore-canary、node-221、单容器、无卷/设备/init/sidecar；资源申请符合现有容量，并通过 readiness 的 execd /ping。
- 生成独立 API key，仅存放私有本地配置，报告和证据不包含密钥、kubeconfig 或 token。
- 原 900 秒预热预算不变，完整 hash/BOM/claim/finalizer 门禁不变。当前源发布与预热运行时强绑定，缺失 content 的集群导入验收仍单列；本轮不通过删除共享 content 制造缺失。
- 若创建、checkpoint 或预热失败，保存原始失败；不得修改状态让链路继续。仅正常删除本轮 UID 白名单内的对象，失败资产保留以排查。

## 实施者的选择

优先复用 master-219 现有 nerdctl、Server 依赖镜像、管理员本地 kubeconfig；容器只挂载本阶段目录和 kubeconfig，只绑定 loopback 端口。候选限制 1 CPU、768 MiB。当前 execd installer 镜像的二进制与 bootstrap 位于根目录，需要生成独立本地派生镜像，将二者预装到既有 provider 要求的 `/opt/opensandbox/` 路径；不改 execd 源码，不使用共享卷。候选代码、依赖镜像和源镜像 digest、配置的脱敏副本、HTTP 请求结果与耗时、Pod/CR/节点前后保护证据均归档。

不从假设推断完整功能通过。测试若暴露 bug，先定位并写失败回归，再只修改 OpenSandbox 对应代码，经过相关包测试和独立审查后重新验证。

## 验收证据

HTTP create sandbox 与实际 BatchSandbox/owned Pod UID、HTTP snapshot 202 与 SnapshotRecord/submission/CR UID、真实 publication journal/OCI/BOM、HTTP warm 202 与 mapping Ready、DELETE HTTP 状态序列、同 UID mapping/source CR 消失、归属 image/lease/路径清理、共享历史资产保持。所有阶段记录 UTC 与耗时，区分 API 秒级时间戳、墙钟及离散观察时间。

T2/vsock、Guest restore 与 S3/GCS 保持当前后置范围；普通新建源的 /ping 成功不计为恢复后 /ping 成功。

## 执行中已确认的环境条件

启动前 SnapshotRecord 权威列表为空，collection RV 为 `45353657`；正式 Server 配置使用 `opensandbox` namespace。本轮候选从空列表 RV 启动连续 watch，全部元数据必须关联本轮已绑定的 HTTP 源沙箱 ID，保留请求与最终 ID/UID 的关联；遇到外来记录、watch 错误或无法重放的断档立即停止。该条件用于本次受控验收，不代表产品新增了 namespace 内的白名单隔离能力。

首次 checkpoint 因 `/run` tmpfs 仅余约 425 MiB、无法分配 1 GiB VM memory 而真实失败。保留首次记录、CR、journal 和失败响应；在 MemAvailable 大于 6 GiB（实测约 10.4 GiB）的条件下，仅把 tmpfs 容量上限临时从 `1619448k` 扩到 `3G`，不删除旧 memory、不重启运行时。重试须通过新的正常 HTTP 请求创建独立快照。测试完成、仅本轮新源 memory 已释放且使用量低于原上限后，恢复原容量参数；如不能恢复，必须单列遗留变更及原因。

## 执行结果与后续门禁

`/run` 已精确恢复原参数。第二次正常请求确实完成 SaveVM 确认，但源 workload resume 返回 `ttrpc: closed`，公共状态 Failed；源 Pod Failed，BatchSandbox 仍 Pending。不能据部分 shim 成功日志宣布 checkpoint Ready。

原验收候选存在导入路径错误，实际调用旧镜像 `/app` 包；修正版以 `/acceptance/code` 为工作目录，真实当前源码在 schema preflight 即拒绝启动。当前 CRD 缺 `activeRestoreReferences`；旧 checker 同样 exact、旧 codec 拒绝该未知字段，不能仅为候选 patch 全局 CRD。后续先单列消费者及读写兼容迁移方案，保留引用删除保护语义，再重跑当前源码 HTTP。

本轮未执行成功 warm、模板级联及 Guest restore。完整失败、耗时和保护证据归档到 Obsidian 第60报告，未完成验收项保持开放。
