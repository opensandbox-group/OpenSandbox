---
title: 节点 HTTP 快照与模板清理验收计划
description: 真实节点 HTTP 创建、快照预热与模板级联清理验收。
---

# 节点 HTTP 快照与模板清理验收计划

> 使用 executing-plans 内联执行，现有只读审查者复核验收边界与最终证据。禁止 commit/push。

**目标：** 补齐真实 HTTP 创建、预热与模板级联删除到节点清理的验收证据。

**架构：** master-219 独立 loopback 候选 Server；复用既有 agent 的测试 namespace，以 UUID/UID 白名单隔离新对象；真实已有 Kubernetes controller/agent；node-221 独立新源沙箱。

**技术栈：** 当前 Server Python 源码、既有 Server 依赖镜像、HTTP、Kubernetes CR、现有 Firecracker handler。

**规格：** `docs/superpowers/specs/2026-11-20-snapshot-http-cleanup-acceptance-design.md`。

## 审查重点

- 候选源码与配置身份是否可复现，是否误报为既有 Server 部署成功。
- 新源是否正常 HTTP 创建，是否真实单容器且满足 snapshot admission。
- HTTP 删除是否等待 CR/归属清理，失败/超时是否保留真实状态。
- 测试删除是否严格 UID 白名单、是否碰到历史共享 content 或业务 Pod。
- 普通新建与预热结果是否被误当成 Guest restore 或缺失导入完成。

## 任务

- [x] 冻结候选 Server 输入、检查依赖镜像和独立端口；刷新集群/节点与历史资产基线，启动离散保护采样。
- [ ] 在现有 execd installer 镜像上增加预装路径，记录独立本地镜像 digest；启动独立候选 HTTP，正常创建 UID 白名单内的预装 execd 单容器沙箱，保存请求/对象/Ready 与源 /ping 证据。派生镜像与旧入口创建已有证据；当前源码因共享 schema 不兼容未启动，不能勾选当前源码 HTTP 验收。
- [ ] 正常 POST snapshot、轮询实际终态，采集原始 CR、metadata、publication journal 与阶段耗时；Creating DELETE 应 409。
- [ ] 正常 POST warm，原 900 秒内观察终态；实际 Ready 时再通过 HTTP DELETE 模板，核对级联 mapping 和源归属清理及公共 metadata 删除顺序。
- [ ] 验证幂等/重复删除，正常删除本轮新源，停止候选与采样；保留失败记录与历史资产，归档报告到 Obsidian 并核验哈希、链接及独立审查。

无产品修改时，实际 HTTP 与节点断言即为验收；若发现行为 bug，先保存失败、按 TDD 修复后重跑相应验证。

## 本轮终态（2026-11-20）

原 PYTHONPATH 候选实际从 `/app` 导入依赖镜像旧包；119 项挂载文件 SHA 不证明执行身份。旧入口创建源、源 ping 与两次 Creating DELETE409 可作旧镜像观察；两次快照分别 Failed（70.747650 秒、195.992054 秒）。修正版工作目录指向冻结源码后，因 CRD 缺 `activeRestoreReferences` 而在 preflight 失败。未更新共享 CRD/正式 Server；未执行新 WarmMapping、Ready、成功模板级联删除。

所有候选与采样任务已退出，`/run` 临时容量恢复原参数。275 次 Pod 采样、50 次节点进程采样及历史资产对照已归档。测试源 Pod Failed、BatchSandbox Pending，两份失败记录和节点文件保留。报告见 Obsidian `05-OSEP-0015/60-HTTP链路验证与节点快照阻塞诊断-2026-11-20.md`；以上未完成勾选保持，不代表阶段成功验收。
