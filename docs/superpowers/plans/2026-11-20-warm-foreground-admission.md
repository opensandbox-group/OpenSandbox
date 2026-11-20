---
title: WarmMapping 前台请求调度实现计划
description: 单 worker 保留态只读复核让出、TDD 与节点回归计划
---

# WarmMapping 前台请求调度实现计划

> 使用 executing-plans，由当前执行者内联实现；仅独立审查使用审阅代理。用户禁止自动 commit/push/合并/发布。

**目标：** 新建/删除请求不再被正在执行的保留态完整读取长时间阻塞，且让出不改变旧 Ready 或触发清理。

**架构：** 保持单 worker，只在 Ready 的最终并行只读复核期间注册可取消 context；authoritative admission 与 watch 通知覆盖事件竞态。取消后 join 再处理前台，保留全部校验和原绝对 deadline。

**技术栈：** Go、现有 controller-runtime v0.21.0、现有 containerd gRPC 客户端。

**规格：** `docs/superpowers/specs/2026-11-20-warm-foreground-admission-design.md`，受 OSEP-0015 完整设计和第 56 份真实测试约束。

## 全局约束

- 不改 API/CRD/annotation/CLI/公开配置，不增加 worker 或前台并行 I/O。
- 完整 hash、原 900 秒、Ready 门禁、UID 锁和消费保护保留；历史不确定记录不回放导入。
- 仅 OpenSandbox 源码；不改上游，不操作业务 Pod、不缩放 Server。
- 归档报告到 Obsidian；不得把局部检查当作整体完成。

## 文件与职责

- `warm_admission.go`：本地保留态取消注册、前台判定、watch 通知与 authoritative admission。
- `warm_publication.go`：WarmAgent 的内部同步状态。
- `warm_executor.go`：只读组注册/让出识别；写入、恢复和清理保持原路径。
- `warm_reconcile.go`：注册 watch 通知，内部让出转为定时重试。
- `warm_admission_test.go`：调度和 executor 的确定性行为测试。
- `docs/kubernetes/vm-snapshot-operations.md`：部署后调度语义和边界。

## 审查重点

1. 让出不能走 failMapping/cleanup、不能改写 journal 或原 Ready 完成时间。
2. 必须 join publication/runtime 两条读取后才释放 worker；不能增加实际 I/O 并发。
3. 先注册后 List，覆盖 watch 事件与列举的竞态；List 错误不代表损坏。
4. v3 这类非删除历史 Failed 不得永久阻止 Ready 复核；外节点/外命名空间不能取消。
5. 新/Pending 和 recovery/runtime mutation/cleanup 不可被只读抢占逻辑取消；原 deadline 不续期。

## 任务 1：保留态调度与 executor 集成

- [ ] 建立新阶段输入快照、进度账本；保留本轮之前生产输入证据。
- [ ] 写 `TestWarmRetainedYieldsAndJoinsForForegroundEvent`：真实 executor Ready 后在 publication/runtime 读取处阻塞；触发前台事件，确认两者取消但未退出前 Reconcile 不返回；释放后 Ready/journal/归属资源不变，新请求原 deadline 下可 Ready。
- [ ] 写 admission 与事件范围测试：已有前台、注册/List竞态、List失败、无关事件、历史不确定 Failed；不得只断言源文本。
- [ ] 写前台 Pending 不被让出与真实损坏仍失败的测试。
- [ ] 运行 focused，Expected：新增调度行为尚未实现而失败；记录功能失败与编译缺失的区别。
- [ ] 实现最小内部注册/通知/admission 和 executor 读取上下文选择；不拆改其他协议路径。
- [ ] 运行 focused，Expected：全部通过；重复与 race 发现调度泄漏/数据竞争。

## 任务 2：回归、审查与阶段归档

- [ ] 更新 operations 文档，再执行相关包测试、race、vet、docs 构建；完整产品回归未跑或环境失败须明示。
- [ ] 独立审查本轮差异、设计与测试；Critical/Important 修复必须先写失败测试，Minor记账。
- [ ] 节点 Linux 相关包回归使用独立短 TMPDIR，禁止触发 live 测试环境变量；刷新 Pod 和历史资产基线。
- [ ] 根据回归决定部署新的单 agent 候选和 v13；实际等待/Prepare/复核/Ready/正常删除分别计时。未达到 Ready 时不得以 Failed 删除替代 Ready 后删除。
- [ ] 报告及证据哈希归档到 Vault，更新 README。总目标保持 active，直到原完整设计逐项验收。

## 预检接口

事件通知只携带 client.Object，不能授予写入权。返回的内部让出错误只被 Reconcile 转换，直接调用者仍可区分。已有 `runWarmPublicationChecks` 负责 cancel-and-join；新注册生命周期必须包住整个 Wait，但不包住 runtime Prepare、journal reconstruction 和 cleanup。
