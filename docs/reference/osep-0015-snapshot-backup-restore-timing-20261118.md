---
title: OSEP-0015 快照备份恢复计时阶段报告（2026-11-18）
description: 221 无共享文件系统真实 checkpoint、备份与完整 OCI 构建计时、制品校验结果及尚未通过的恢复环节。
---

# 快照备份恢复阶段报告

记录日期：2026-11-18。目标是在 221 使用已有 `kata-fc-restore-canary`，完成无共享文件系统的快照、备份及单节点 cold restore，测量从开始快照到恢复后 execd 就绪的时间。

**当前仅完成真实 checkpoint、备份、备份解压校验及完整 OCI 构建校验；恢复后的 execd 尚未就绪验收，端到端耗时暂缺。** 各阶段由不同轮次执行，不能把它们相加当作连续流水线的总延迟。checkpoint RPC 耗时也不能当作 VM 暂停时长。

## 实测结果

| 阶段                                  | 耗时（秒） | 结果与测量边界                                                                                       |
| ------------------------------------- | ----------:| ---------------------------------------------------------------------------------------------------- |
| checkpoint RPC                        | 125.494316 | 成功；2026-11-18 01:51:10.179413 UTC 开始，01:53:15.674001 UTC 返回，即北京时间 09:51:10 至 09:53:15 |
| GNU sparse tar.gz 备份                | 14.791954  | 成功；96,080,218 字节                                                                                |
| 备份 SHA-256                          | 0.186696   | 成功；归档摘要另有独立复核                                                                           |
| 校验摘要并解压                        | 10.505642  | 成功；使用 221 现场 GNU sparse 解压路径；生产 Go 路径的独立本地验证见下表                            |
| 解压后逐文件校验                      | 148.175972 | 9 个文件大小、SHA-256 全部匹配                                                                       |
| OpenSandbox 完整 OCI 构建             | 211.20     | 成功，退出码 0；/usr/bin/time 记录，不使用后台 job 观察时长                                          |
| 完整 OCI 独立校验                     | 179.734077 | PASS；全量读取 payload、比较 9 个成员，并核对两个 descriptor 的大小和摘要                            |
| 可信 manifest 自动发布与 OCI 自动导入 | 未验收     | 缺少生产可信证据 producer/publisher                                                                  |
| 标准恢复 Pod → execd 就绪             | 未验收     | 本轮没有启动新的恢复 Pod                                                                             |
| 快照开始 → 恢复 execd 就绪            | 暂缺       | 尚无本轮完整恢复成功时间点                                                                           |

OCI 校验开始于 2026-11-18 02:56:27.634876 UTC，结束于 02:59:27.368923 UTC。后台 job 的轮询 elapsed 含观察延迟，不用于计时。

早先另有手工 staged manifest、小型 adoption OCI 及导入记录；它们用于诊断，不是本报告的完整 OCI，也不能作为生产恢复完成证据。2026-11-17 的手工标准 Pod restore 曾观察到连续性，但同样不能替代本轮备份恢复和生产自动链路验收。

### 本地生产 Go 解包路径补充

从 221 下载上述原始备份，在本机 Windows 使用生产 `ExtractArtifact` 解包，并逐一核对 9 个文件的大小与 SHA-256，结果 PASS。不是重新生成的小型测试归档，也没有使用原始源目录；临时解包目录由测试自动清理。

| 本地阶段                            | 耗时（秒） | 结果                                                                 |
| ----------------------------------- | ----------:| -------------------------------------------------------------------- |
| FileArtifactStore + ExtractArtifact | 23.736473  | 已验证归档摘要和大小、GNU 根目录条目、两块 GNU sparse 磁盘和完整内容 |
| 解包后 9 个文件全量哈希             | 34.656372  | 全部匹配原始记录，逻辑内容约 22.55 GB                                |

该验证窗口为 2026-11-18 03:08:25.668474 至 03:09:24.061318 UTC。它是本机解包性能，不能当作 221 节点恢复延迟，也没有启动 VM。测试通过 Go overlay 调用现有生产函数，探针位于本地原始证据目录，未加入正式包源码。

## 制品与完整性

| 项目                          | 值                                                                                             |
| ----------------------------- | ---------------------------------------------------------------------------------------------- |
| 备份 SHA-256                  | `cc1342c92bca85df96d46be4c6242b9f1143bec343c7753338947601af8eb252`                             |
| 完整 OCI index digest         | `sha256:cb71f6dc22b2b7eb75bc17db346ad38a13930074887ab7ff55bab1e32c76d614`                      |
| checkpoint tar blob           | `sha256:3a0d78c8afa8292382fd874a87a103c953870636bd8d030de2df183f73bdc489`；22,548,626,944 字节 |
| checkpoint config blob        | `sha256:098b41b9ac2b8f1ced0e11fa42cb0e7fc0607795cc6a53a0db566b35572b1c24`；6,949 字节          |
| 本次 Linux 构建二进制 SHA-256 | `e99ad784608b39183782a17a4ec03291417147f5d21815c0c99a09d4d103c7ca`                             |

完整 payload 包含 `config.dump`、`memory`、`rootfs-diff.drive_0`、`rootfs-diff.drive_1`、`spec.dump`、`state`、`stats-dump`、`status`、`status.dump`。独立校验读取了全部 payload，没有用文件名或目录存在代替字节校验。

源 VM 为 2 vCPU、1024 MiB；memory 为 1 GiB，两个 raw disk 各为 10 GiB 逻辑大小。GNU sparse 压缩归档约 96 MB，而目前确定性未压缩 OCI tar 会展开稀疏洞，生成约 22.55 GB payload；这解释了构建和全量哈希开销，尚未优化稀疏 OCI 编码。

本次 OCI 构建输入是备份解压目录 `/data/osep0015-timing-20261118/from-backup`，只执行离线 build-oci-only，不连接 shim，不导入容器运行时，不创建 Pod。源 VM checkpoint 前后内存 nonce 相同，counter/journal 从 41 到 42，证明源 VM checkpoint 后恢复运行；这不是备份恢复后进程连续性的证明。

## 本轮修复和代码验证

真实 Kata shim 备份为根目录平铺结构，原 OCI builder 要求 `checkpoint/`，因此拒绝真实备份。现有 containerd 已支持平铺回退，无需修改上游源码。本轮只调整 OpenSandbox builder：

- 保留已有嵌套目录格式；拒绝名为 checkpoint 的普通文件。
- 平铺格式要求非空 memory、state、config.dump、status.dump、明确 source 身份，以及各属于 infra/workload 的两个唯一 raw drive。
- 校验 drive slot、文件名、source workload 绑定、文件类型及大小；打包时保留全部原始文件字节。
- 测试中从归档解包后删除原始源目录，再构建 OCI 并逐成员比较，避免隐式依赖原目录。

已观察原实现失败、修复后通过；缺少必需文件、source 身份、磁盘、重复 guest、路径越界和非 raw 格式均有拒绝用例。checkpoint-agent、入口、controller（排除 TestControllers envtest）、API 包测试及 scoped go vet 已通过；Linux binary 构建及 VitePress 构建通过。独立代码审查未发现 actionable 问题。

完整 controller envtest 仍受本机 Windows etcd 启动超时限制；没有把未执行的 envtest 或 Kind E2E 算作通过。

随后确认实际 GNU 备份还包含根目录 `.` 和磁盘类型 `S`，原 Go 解包器分别以 unsafe path、unsupported type 83 拒绝。新增独立用例观察到两种失败，再实施最小修复：仅跳过精确 `.`/`./` 的目录条目，使用 Go tar reader 解码 GNU sparse 文件。非目录根条目、非法 sparse map、路径穿越、链接及摘要/大小/CRC 拒绝逻辑保持有效。相关新旧解包测试和独立代码审查均通过，且已通过上述真实备份的全量本地验证。

## 未完成项与修复顺序

| 优先级 | 缺口                                                  | 下一步及验收条件                                                                                        |
| ------ | ----------------------------------------------------- | ------------------------------------------------------------------------------------------------------- |
| P0     | 可信证据 producer/publisher 未接线                    | 从实际 runtime/source 采集、校验并绑定 BOM 与磁盘所有权，完成 manifest/OCI 发布；保留 fail-closed       |
| P0     | runtime provenance                                    | 补足 Kata patch-set 来源；agent digest 必须来自真实 guest agent，不能用 rootfs 摘要代替                 |
| P0     | CPU 配置及恢复入口                                    | 221 实测 T2 返回 InvalidCpuModel，而 containerd resolver 写死 T2；需获准修复受信目标 profile 绑定 |
| P0     | 测试源启动失败                                        | 已实测定位 T2 的 CPU 不支持；此前 I/O 错误出现在停止 VM 后，不能将其当作启动失败根因 |
| P0     | 备份独立 cold restore                                 | 通过标准 Pod 恢复，验证内存 nonce/counter、execd、不同 Pod/VM 身份和可写磁盘独立性，补齐完整计时        |
| 后续   | 外部对象存储、WarmMapping/lease、跨节点、GC/finalizer | 分项实施与实机验收，当前单节点制品结果不能覆盖这些能力                                                  |

实测 guest `/usr/sbin/init` 摘要为 `683b1559f4d769d9ed8cc2fcad214d46acd0485a687555d375ad8306493fed2a`，Kata patch-set provenance 尚缺。源 DM UUID 确实为空，不能伪造 UUID 或把诊断 lease 当作生产 snapshot 所有权证明。

`Agent.ProcessSnapshot` 的 RestorePublisher 门禁保持关闭。手工 manifest 和测试 fixture 均不能冒充生产证据或开放 VM 功能。

## 恢复磁盘暂存与 221 CPU 根因（本次续验）

已修复 OpenSandbox `StageRestoreArtifacts` 遗漏两个 `rootfs-diff.*` 的问题。
暂存目录包含 memory、state、config.dump 和两个 raw 磁盘；校验 source、owner、slot
绑定，拒绝缺盘、空盘、越界文件名、错误格式和不一致声明。复制时校验 memory/state
摘要；重复使用已有目录前，核对完整文件集与各文件摘要。删除源目录后，测试仍能从
暂存目录读取原始字节。以上属于本地函数验证，不代表已经恢复 VM。

独立审查发现并发发布边界；32 个并发调用复现了原 manifest rename 的共享/覆盖竞争，
修复为完整临时文件的原子硬链接发布，仅接受字节相同的并发赢家。相关测试五轮通过。
checkpoint-agent、入口、controller（排除已记录的 Windows envtest 环境限制）、API
包和 scoped vet 均通过。最新 Linux 测试二进制在 221 跑完整 checkpoint-agent 包，
72 个顶层测试通过；SHA256 为
`d750cc0e3a9bdda4ecba85d091589928fec40e0d903d457a531d80d47dd8dee1`。

221 实机 CPU 对照探针使用当前 Firecracker v1.12.1、相同已安装内核、2 vCPU、
128 MiB、无网络、无磁盘、无共享文件。未设置 CPU template 时执行到 guest kernel
（无 root 磁盘造成预期 panic 后退出）；设置 T2 时在 guest 启动前返回
`GetCpuTemplate(InvalidCpuModel)`，提示当前 CPU 型号不允许应用该模板。两次探针
进程均已退出，临时配置已自动清理。这直接解释了当前 T2 配置的源启动失败，
不属于沙箱健康或备份恢复成功证据。

这里必须区分 save 和 restore 声明：原始备份的 Kata `CPUTemplate` 为空，
Firecracker `machine-config` 也没有 `cpu_template`。2026-11-17 的 CRI 成功恢复
使用了手工诊断 manifest，该 manifest 为恢复入口填写了 `T2`；这只是当时
恢复 profile 的诊断声明，不是 save 时使用 T2 的证据。该次 CRI 运行通过了
LoadSnapshot、guest 个性化、新 Pod/VM 身份和 execd `/ping`，但不等于生产
publisher 或自动备份恢复链路已经接通。

唯一优先阻塞是恢复 CPU profile 合同：旧备份未使用 T2，当前 CPU 也不能使用 T2，
但部署分支的 containerd `restoreintent.Resolve` 将目标写死为 T2。
仅改 Kata 配置无法同时满足真实 CPU 和该恢复校验。已向用户申请限于该入口的
containerd 源码修复授权；目标是从受信运行时配置绑定实际 profile，保留兼容性与
BOM 校验，绝不把旧备份改标为 T2。得到授权前不修改上游源码或部署运行时。
DM UUID 空值与缺失 patch-set 来源仍需真实证据闭合，不能用诊断 manifest 填值代替。

本次实机测试前后 35 个 Running Pod 的 UID、containerID、restartCount、Ready、phase
均未变化；Server 维持两个 Ready Pod，测试 namespace 无 Pod；containerd
PID 827841、NRestarts 0 未变。未创建/删除 Pod、修改运行时配置或重启服务。
原始证据：`.tmp-osep0015/verification-20261118-disk-staging/`；221 对应目录为
`/data/osep0015-timing-20261118/disk-staging-fix`。

## 集群与执行边界

本轮离线构建校验前后，基线中 35 个 Running Pod 的 UID、containerID、restartCount、Ready 和 phase 均未变化；Server 为 2/2，controller 为 1/1。node-221 containerd 保持 MainPID 827841、NRestarts 0、ActiveEnterTimestamp 2026-11-17 16:41:40 CST。该对比证明所采集字段未变，不代表未观测时段的所有瞬态均已排除。

经用户明确授权，误启动的 `osep0015-timing-20261118/snapshot-source` 已按 UID/标签边界删除；复核时该 namespace 无 Pod。本轮没有删除业务 Pod、缩放 Server、部署新服务、改变 runtime 配置或重启 containerd，也没有修改 containerd/Kata/Firecracker 源码。没有 commit、push、合并或发布。

## 证据位置

本地原始证据目录：`.tmp-osep0015/verification-20261118-flat-backup/`，包括 timings.json、verification.json、local-go-extract-verification.json、build.stdout、build.stderr、集群前后基线与源状态记录。备份含 VM 内存和磁盘原始数据，仅保留在验证目录，不作为文档发布资产。

221 原始目录：`/data/osep0015-timing-20261118`；完整 OCI 位于 `flat-oci-fix/oci`；校验记录为 `flat-oci-fix/verification.json`。

相关文档：[本地恢复执行器验收](/reference/osep-0015-local-restore-validation-20261118)、[VM 快照运维说明](/kubernetes/vm-snapshot-operations)。
