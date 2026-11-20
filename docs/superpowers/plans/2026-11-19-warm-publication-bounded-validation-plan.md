---
title: Warm publication 有界并行校验实现计划
description: 两路校验的 TDD、节点性能测量、部署及验收执行记录。
---

# Warm publication 有界并行校验实现计划

目标：在完整性和 900 秒截止时间不变的前提下缩短发布文件验证。

规格：`../specs/2026-11-19-warm-publication-bounded-validation-design.md`。

执行：当前会话使用 executing-plans；不 commit/push，保留历史证据。

## 审查重点

- 单项损坏必须阻止运行时写入和 Ready。
- 取消必须停止其他读取，并等待它们退出。
- 并发上限为两路，排队任务在取消后不读文件。
- group 取消不能使后续父 context 校验意外失败。
- 准备后重新验证及空根/late source/mapping 门禁不能丢失。

## 任务

- [x] 保存原源码并通过现有 publication 基线；提取组合入口。Windows 提取阶段两次遇到 fixture OCI rename 拒绝访问，记录保留；最终 Linux 全包覆盖入口。
- [x] channel 控制的并发、限流、取消和等待退出测试得到真实行为 RED。
- [x] 使用现有 errgroup 实现最多两路，完成 GREEN；父 context 和完整校验保留。
- [x] 增加生产组合入口只读计时；Linux 最终全包 213 通过/9 跳过，并发测试 100 轮通过。Windows 最终全包两项 fixture rename 失败；race 缺少 gcc，未通过。
- [x] 独立审查无 P0–P2 生产问题；取消测试增加 join 后断言，并以移除 admission guard 的破坏验证得到 RED，恢复后 GREEN。上限负向观察与全局超时兜底的测试限制保留。
- [x] 221 同制品局部校验 351.527 s → 182.466 s；Obsidian 第 37 报告及证据已完成。
- [x] 部署 parallel-v1，新建 v6。原 900 秒预算后 Failed，自动清理已验证，源/v3/v4/v5 保留，49 个非替换基线 Pod 不变；第 38 报告已完成。大制品 Ready 未通过。

## 后续

- [x] 为完整执行器的 publication、Prepare、准备后 publication 和 runtime Verify 增加阶段耗时证据，再评估整体预算与读取组织；不得以局部加速推断 Ready。
  - [x] 第 39 阶段完成只读 transport/content/publication 分段实测，生产与历史资产不变。
  - [x] 先写真实执行器日志缺失的失败测试，再接入阶段开始/结束、身份与耗时日志；验证成功、运行时失败、取消/超时及敏感错误不出日志。
  - [x] 执行 focused、Linux 全包、相关包 vet、文档构建及独立审查；原始失败日志保留。最终 Windows 四包 217 通过/8 跳过，221 Linux checkpoint-agent 全包 217 通过/11 跳过；race 工具链限制及 Windows 早期子进程边界偶发失败原因未定位，均不作扩大结论。
  - [x] 用户明确授权后编译、打包并仅滚动更新 node-221 为 stage-timing-v1，新建 v7。两轮 publication 和 Prepare 成功，最终 runtime_verify 用完原预算后 deadline_exceeded；自动精确清理通过，源/v3～v6、49 个非替换 Pod 与 containerd 保持。
- [ ] 评估 Prepare 后两条独立只读复核的有界并行方案；完整描述写入第 41 报告，方案确认前不实施该调度变更。原截止时间、两轮完整性、completion 前后检查、取消等待及最终 source/mapping/Ready 门禁必须保留。
- [ ] 大制品 Ready、成功后正常删除和消费者保护仍需实机验收。T2/vsock 及真实 Guest restore 维持暂缓边界。

## 执行裁决

- Ruling: 取消后排队读取是明确验收要求，将审查提出的测试缺口纳入必要验证；增加 join 后断言并做破坏验证。若忽略，测试可能漏过取消后继续读取大制品的回归。
- Ruling: 遵守用户禁止 commit/push 的边界，保留工作树、阶段证据和原始失败日志，不按技能模板提交或清理工作区。

## 第 40 阶段验证账本

新增 beginWarmStage 与执行器/发布/运行时插桩，仅输出身份、阶段、单调耗时、原 deadline 剩余预算和结果分类，不输出原始错误，不改变 context、调用顺序、完成权限或清理权限。日志缺失先得到 RED，接入后 GREEN。

独立审查发现 exec.CommandContext 杀死子进程时返回 ExitError，单查错误链会丢失取消/超时分类；真实子进程测试复现两分支 RED，增加 ctx.Err() 分类后四项 focused 测试通过，原错误继续返回。新增测试改用 time.Equal 比较同一时刻，允许单调耗时为零。修改前三个生产文件与第 38 阶段历史摘要逐字节匹配，独立审查确认变更为日志及等价 err 展开。

最终 focused 23.420 s；Windows 四包 107.001 s；221 Linux 全包 51.387 s；四包 vet 2.792 s。Linux 测试二进制 SHA256 为 3eb29f587850d104b8c1c264ff87533b2b1e7ad8c1b4a8236282e1269f38c8f4，所有实机写入测试开关关闭。早期 Windows full 的 TestAgentPublicationSurvivesTransportProcessExit 未到达 child crash boundary，最终同用例通过；原因未定位，不能归因 OCI rename 或宣称平台稳定性已修复。

节点前后审计：50 个基线 Pod、DaemonSet spec、containerd PID/重启计数/启动时间、源及 v3～v6 资源/保护状态/日志和运行时元数据不变。本阶段没有生产二进制编译、打包、部署或新 WarmMapping，约 21 GiB 完整 Ready 仍待验收。

## 第 41 阶段部署及 v7 账本

用户授权 stage-timing-v1 编译部署及 v7 测试后，核验 339 份 Go 源码/模块输入不变，五份计时改动文件与第 40 报告逐字节一致。编译 20.960 s、打包 12.835 s、no-unpack 导入 3.274 s、仅 image 字段滚动更新 3.831 s。运行中二进制 SHA256 为 9dabda797f83f261c0e97f23f780801530f785e357b635bce211460c35ea7118，与候选一致。

v7 UID 9b1fe11d-b105-4c40-9908-b5b293b099ae，operationID 6004c2a8-2c83-4d20-97da-852844be648f。原截止时间为 2026-11-19T12:21:27Z。publication_initial 211.003 s、runtime_prepare 355.732 s、publication_revalidate 215.852 s 均成功；runtime_verify 116.966 s 后因 deadline_exceeded 失败，剩余预算 -0.054 s，最终 source/mapping fence 和 Ready 提交未执行。API 观察进程 900.708 s 后取得 Failed；不能报告大制品 Ready。

运行时元数据证明 v7 专属 image/completion image/lease 自动回收，共享 content 保留，CR/finalizer/journal 保留。49 个非替换基线 Pod 无变化，唯一替换为授权 agent Pod；containerd 和源/v3～v6 保护状态、CR、journal 与运行时元数据不变。保留 stage-timing-v1 作为当前诊断部署，没有后续候选或 v8。

Ruling: 第 41 阶段只完成已获授权的候选部署与 v7 验收；提出 Prepare 后只读复核并行的调度方案，但不把既有授权扩展为未描述的新调度实现或下一次编译部署。该方案可能提高瞬时读取并发，须在完整描述确认后先做本地 TDD，再根据测试结果申请节点验证。
