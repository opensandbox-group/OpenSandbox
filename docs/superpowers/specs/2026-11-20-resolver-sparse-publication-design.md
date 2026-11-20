---
title: Resolver 制品发布保留零区稀疏存储设计
description: 根据 v9 与节点文件分配证据修复新发布 resolver 文件的物理膨胀，保持完整内容身份及 Ready 门禁
---

# Resolver 制品发布保留零区稀疏存储设计

状态：按用户 2026-11-20 更新的自主执行目标推进。第 48 报告保留此前调查时点；本地实现、验证与后续实机步骤见配套计划。

## 目标与当前证据

目标仍是约 21 GiB 制品在原 900 秒内通过完整 Ready，随后继续真实恢复以外的剩余验收；本设计只解决其中一个已定位的发布问题，不代表总目标完成。S3/GCS、T2、vsock 延续暂缓边界。

v9 第一轮 resolver 206.767 秒成功，读取 22,548,614,393 B。第二轮 resolver 无明显入场等待，却执行 342.679 秒后 deadline_exceeded，仅读取 8,984,956,153 B；第二轮 archive、OCI 和 runtime Verify 均成功，runtime Verify 完成时尚余 37.471 秒。最终 source/mapping/Ready 未执行。

2026-11-20 节点只读核查证明：

- resolver 的两个 rootfs-diff 文件各为 10 GiB 逻辑大小，也各占 10 GiB 实际分配；memory 为 1 GiB，实际同样占 1 GiB。
- OCI 源 blob 逻辑 22,548,626,944 B，实际分配 337,010,688 B；containerd content 同一 digest 的文件实际分配 22,548,627,456 B。
- 以上均在 `/data` 的 XFS 文件系统，底层为 sda（ROTA=1）；共享机械盘上的两份大数据分别由 resolver 和 runtime 校验读取。
- agent 当前 cgroup cpu.max 为 max，nr_throttled 为 0，io.max 为空，memory.max 为 max。此证据只描述当前 cgroup，并不排除其他竞争或历史瞬时状态。

源码确认 `copyRestoreObject` 用 `io.MultiWriter(out, hash)` 顺序写出所有逻辑零字节，丢失稀疏性。现有 OCI 发布使用 `sparsePayloadWriter`，将全零 write 转成 Seek，并在结束时 Truncate，哈希仍接收完整原始字节。两条路径对同类零区的处理不一致，直接对应当前文件分配差异。

可以确认 resolver 发布产生了不必要的物理膨胀；它对 v9 总超时的贡献有强证据，但尚未用同条件对照证明唯一根因，也不能承诺修复后一定 Ready。v9 进程读盘与稀疏差异足以选择优先修复方向，不再仅凭并发耗时猜测加大并发或延长预算。

## 范围、约束及实施选择

先完成本地 OpenSandbox 代码、TDD、相关包回归、race、vet、文档构建及审查。用户随后更新目标，授权执行者自主安排运行时组件编译、部署及测试；本地验证完成后按配套计划刷新基线，再推进候选、新合法源快照及新 WarmMapping。修改 Kata 源码仍须另行授权，上游源码边界保持。

只改变今后新发布 resolver 文件的物理布局，不改逻辑字节、路径、文件名、权限、manifest/journal/digest、API/CRD/config、原 deadline、完整 hash、sealed inventory、completion 前后检查或最终 source/mapping/Ready CAS。不改现有 publication/runtime 并发与读取名额。

不原地稀疏化、覆盖、迁移或重发历史源及 v3～v9 的文件、CR、finalizer、journal、镜像、lease，不改任何上游源码或 Kata 配置，不 commit/push。**这项修复不会改变旧 dense 源，使用旧源再跑 v10 不能验收新发布路径。**

实现者决定复用现有 `sparsePayloadWriter`，不引入新抽象、extent API、平台 syscall、全局缓存或配置：

1. `copyRestoreObject` 保留现有 source 校验、destination O_EXCL 和 0640。
2. 将输出文件 writer 替换为包装同一文件的 `sparsePayloadWriter`，hash 仍通过 MultiWriter 接收完整逻辑字节，输入仍经过原 contextReader。
3. 只有复制成功后才 Truncate 到实际复制的完整逻辑长度，以正确表达尾部零区及全零文件；Truncate 失败作为复制失败返回。
4. 无论复制或 Truncate 成败都关闭文件；保留复制/Truncate 错误优先于 Close 错误的顺序。关闭失败不得返回成功 descriptor。
5. 不替换目录发布、现有原子 Rename、失败临时目录清理或成功复用逻辑。新文件独立于源，不使用硬链接、reflink 或 symlink；删除源后仍可验证新 resolver。
6. 仅在必要时调整 sparse writer 的注释以涵盖 resolver；不重构其实现，不修改 OCI 已有行为。

物理稀疏验收以 Linux 支持稀疏文件的测试文件系统为准；Windows 保持逻辑正确性，不承诺 NTFS 分配减少。不对不支持稀疏的文件系统伪造性能通过。

## 验证条件

先保存当前输入摘要及精确增量基线，避免把历史 dirty 变更当作本轮修改。每项结果保留命令、退出码、起止与日志。

- RED：Linux 构造具有头/中/尾非零数据和大片零区的源文件，通过真实 StageRestoreArtifacts 或 copyRestoreObject 发布；验证完整 bytes/size/hash 后，当前实现因分配接近逻辑大小失败。
- GREEN：新实现下完整 bytes、logical size、descriptor digest 与旧密集表示相同，Linux allocatedBytes 显著小于 logical size；不能用仅创建稀疏测试 fixture 代替测试真实发布出口。
- 独立覆盖全零、尾部零区、非块对齐尾部、短文件、完全非零文件，确保无截断、额外字节或未哈希数据；physical allocation 不用于替代完整内容验证。
- 通过完整 StageRestoreArtifacts 发布并删除源，resolver 仍独立完整且能被 verifyCompleteResolverPublication 验证；必要时沿用现有 fixture 来构造真实 record。
- 预取消和中途取消不发布成功 manifest；复制/结束错误必须传播，原有损坏、链接、特殊文件、重复路径、并发相同发布与复用拒绝测试保持。
- 新旧布局具有相同 manifest/digest；保留对逻辑零区中篡改数据的拒绝验证，不能把零区跳过哈希。
- Windows focused 逻辑回归；WSL Linux focused、physical allocation、race、相关包回归与 vet；文档构建。现有 Windows rename、WSL `/proc/self/io` 环境失败单独保留，不放宽或跳过既有断言。
- 使用小型本地 fixture 验证机制，不在共享 221 反复读写 21 GiB，不将小文件测试速度外推成节点 Ready 成功。

## 后续实机门禁（本次不执行）

本地实现、测试和审查完成后，明确具体候选与独立源快照方案。优先用 221 现有 restore-canary handler 及专用测试源 `device-source` 产生新的合法 SandboxSnapshot，让 controller/agent 正常建立新 UID、claim、sealed publication 和 lease。创建前必须复核该测试 Pod UID/状态、源快照创建的现有入口、保护资源与业务 Pod 基线；不能克隆旧 journal 或手工伪造 Succeed 来替代新发布。

2026-11-20 只读查询时 `device-source` 为 Running、restartCount 0；这不是下一阶段操作时的授权或新鲜基线。若其状态改变、无法合法创建独立快照，或需要改变生命周期范围，先报告具体阻碍并重新确定方案。

新候选部署及新源创建完成后，先检验新 resolver logical bytes/digest 和物理分配，再从创建前启动 Pod/I/O 采样，以新 WarmMapping 的原 900 秒执行完整 Ready，保留旧源及所有历史资产。失败仍保留 CR/finalizer/journal；只核验自动回收专属资源，不手动清理历史对象。

后续节点验收还需覆盖新 importer 分支、正常 API 删除与消费者保护等，不将本地复制修复或 Prepare 成功等同 OSEP-0015 完成。

## 其他选择与风险

单改更大 buffer 或共享读取名额没有消除物理零区写入，不作为这次首选。搬迁到 NVMe 涉及路径、空间与部署配置，且掩盖新发布的物理膨胀，留作后续独立选择。原地 hole punching/缓存淘汰会触及受保护历史资产或共享缓存，不采用。

复用 writer 每次会扫描写入缓冲区判断全零，增加有限 CPU 工作；应对小型全非零 fixture 做逻辑及性能记录，但不以微基准承诺生产性能。存在非零字节的 chunk 仍完整落盘，实际节约量取决于数据与 chunk 分布。即使所有 hash 相同，真实 Guest 对新 sparse 文件的恢复仍需后续单独验收，目前 T2/vsock 限制保持，不能提前声称 Guest 连续性通过。

原始调查证据归档至 Obsidian 第 48 报告。2026-11-20 后续实施依据用户更新的自主执行目标推进，具体步骤和状态记入配套计划与验收报告。
