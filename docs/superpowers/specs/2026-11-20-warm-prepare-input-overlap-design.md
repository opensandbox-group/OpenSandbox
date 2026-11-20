---
title: Warm Prepare 输入完整校验重叠设计
description: 在不减少完整哈希和完成证明检查的前提下重叠两个只读输入校验
---

# Warm Prepare 输入完整校验重叠设计

## 依据与目标

第 57 报告中 v13 首轮 publication 156.270 秒，Prepare 502.351 秒；其中 transport 完整读取 53.554 秒、已有 runtime content 完整读取 232.539 秒、completion 完整读取 215.887 秒顺序执行。最终 Verify 到原 900 秒 deadline 仍未结束。下一阶段保留同一约 21 GiB 制品及所有完整校验，验证是否能通过重叠输入校验减少串行等待。

只读范围实验保存于 `.tmp-osep0015/content-stream-pipeline-20261120`。有界接收流水仅有约 2.7% 汇总差异，4 组中 2 组更快，顺序/缓存影响远大于该差异，不采用该实现。实际节点进程采样显示明显 I/O 停顿，不能将全部耗时认定为 CPU 瓶颈。

## 设计决定

沿用现有 Go、gRPC 和两分支取消/join helper；不新增公开配置、CRD、协议或依赖。仅调整新的 Prepare 路径。已完成、恢复和保留态 Verify 的完整读取保持。

1. 先校验 durable record、runtime 地址/namespace、ctx 和原 deadline；创建相同运行时客户端，用只读 inspect 拒绝外来或冲突 image/lease/completion。
2. 如已有合法 completion，保持 transport 完整校验后完整 verifyCompletion 的路径，不重复创建任何资源。
3. 无 completion 时，最多两分支并行：`verifyWarmRuntimeTransport` 检查确切本地 OCI 布局、每个完整 digest；`rpc.verifyContent` 对所有已有运行时对象执行完整哈希，积累 missing 标记。损坏的已有对象始终报错，不能被当作缺失覆盖。
4. 任一失败或父取消/超时，取消另一分支并等待两条退出；在 join 之前和任何错误之后都不创建 image、lease、AddResource、import 或 completion，不修改 journal。
5. 两分支成功后，用原父 ctx 重新 inspect，拒绝校验期间发生的外来 ownership/target/resource 漂移；如出现合法 completion，必须完整 verifyCompletion 后返回。
6. 之后沿用现有 image/lease 建立、按需无 unpack 导入、导入后完整读取、AddResource、metadata 前后门禁、最后 completion Create 以及完成后的完整哈希。最后 publication + runtime Verify、source/mapping fence、Ready CAS、原 900 秒期限保持。

运行时只读检查可在本地 transport 哈希完成前开始，但 digest/size/runtime 来自已验证 durable record，不接收未经校验的新 descriptor。所有写操作仍须等本地 transport 与运行时完整校验同时成功；该选择由本阶段实现者作出。

## 反目标与风险

不以扩大预算、减少哈希、跨操作缓存、稀疏化既有 CAS、改变旧制品、压缩/重编码、直接读取 containerd 私有文件来换取通过。不会把少量范围读取计为完整对象验证。

并行可能增加瞬时 CPU/内存/I/O 竞争，收益须由实际节点样本证明。理论上只重叠 transport 的时间，不保证稳定 SLO。新路径将 runtime content 的完整只读检查放到创建归属对象之前；最终 completion 完整读取与两次 metadata inspect 仍负责发现其后的漂移。初次 inspect 可提早报运行时错误，错误文本顺序不是公开契约。

## 验证与部署

先用确定性门控测试证明两条输入读取重叠、任何一条未完成时没有写操作；失败/父取消后等待 peer 退出，错误保留且没有写操作；成功后 metadata 漂移拒绝写入；损坏已有内容不触发 importer；完成与 final Verify 的完整 hash 次数不减少。更新阶段计时测试，允许两个 preflight span 交错，但后续写/metadata/completion/final fences 有序。

按现有授权内联实现，不 commit/push/合并/发布。通过相关包、race、vet、Linux 节点回归及独立审查后才编译候选并更新 221 agent；部署前刷新 Pod、历史资产、containerd 身份基线。随后新建完整 WarmMapping 样本，保留原 900 秒并验证终态及正常删除。部署与实机结果另行报告，不能以局部测试替代。
