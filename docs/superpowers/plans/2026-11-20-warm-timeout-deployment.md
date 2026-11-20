---
title: 预热超时分类候选与新任务验收
description: 已回归分类修复的单节点部署、生命周期保护和原预算真实预热验证
---

# 预热超时分类候选与新任务验收

依据现有持续目标授权执行，不新增公开协议或读取窗口变更。第 52 报告已验证修复；第 53 报告未发现固定 16 MiB 窗口的全量收益。只将已测试的超时分类纳入候选。

1. 刷新 219/221 Pod、Server 2 副本、agent DaemonSet 完整 spec/UID、12 Snapshot/8 WarmMapping、源及稀疏源、v3～v10 journal/image/lease/snapshot 元数据。周期性 license DaemonSet 单列，禁止操作。
2. 校验第 52 报告测试输入仍匹配，交叉编译生产 agent，核对 OCI 所有层和实际启动路径。候选 `localhost/opensandbox/checkpoint-agent:osep0015-20261120-timeout-class-v1`，回滚保留 `osep0015-20261120-resolver-sparse-v1`。只在 221 no-unpack 导入候选，不修改任何历史制品。
3. 以 UID/RV/完整 spec CAS 仅更新 node-221 agent 的镜像，等待 1/1 Ready，并读取实际进程 executable SHA256 验证入口。失败时按同等 CAS 回滚，保留全部证据；不重启 containerd、不改 Kata、不操作业务 Pod。
4. 使用新 WarmMapping v11 和已有 Succeed 稀疏源，保持 creation+900 秒；通过正常 API 创建，不改历史 deadline/status。采集阶段、进程 CPU/I/O、节点负载、Pod 生命周期。等待真实终态和清理/保留态收敛，不用独立 blob 校验冒充 Ready。
5. 对照基线并归档 Obsidian 第 54 报告。若仍失败，根据生产阶段与独立读取差异制定最小修复；禁止通过延长预算或跳过 hash/fence 获得通过。整个 OSEP-0015 目标不因本阶段完成而标记完成。
