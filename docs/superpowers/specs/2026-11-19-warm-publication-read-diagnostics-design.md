---
title: Warm publication 分项读取诊断设计
description: 在保持现有完整校验、调度与绝对截止时间的前提下区分 resolver、archive、OCI 的执行与等待成本
---

# Warm publication 分项读取诊断设计

状态：2026-11-19 用户已批准本地实现与测试；实现及验收记录见同日对应计划与 Obsidian 第 46 报告。实机诊断、生产候选编译打包、部署及 v9 尚未执行。

## 背景与意图

第 44 报告的 v8 在 900 秒原预算后 Failed。第一轮 publication 为 207.439 秒，Prepare 为 345.158 秒；之后第二轮 publication 与 runtime Verify 同时启动，runtime Verify 298.988 秒成功，publication_files 在 346.958 秒被 deadline 取消，最终 source/mapping fence 和 Ready CAS 未执行。

已有日志只记录 publication_files 整体。内部按 resolver、archive、OCI 顺序提交三个校验，共用两路名额；外层同时运行 runtime Verify，最终阶段最多存在三路读取。现有日志无法区分哪个文件校验仍在运行或等待，进程级 `/proc/self/io` 也无法把并行读取量分配给各分支。不能仅据两个运行窗口就断言 CPU、存储或 gRPC 是根因。

本次先使同一次请求的三条读取路径可归属、可计时、可识别取消，不调整读取调度或减少校验。诊断证据将用于后续选择有效的性能修复，而不是把诊断本身算作 Ready 验收。

## 已确定的约束

- 仅本地 OpenSandbox 代码、测试、文档与审查。不得改 containerd、Kata、Firecracker 或 GPU 组件。
- 不新增公开配置、API/CRD、journal 字段或状态语义，不提交推送。
- 不改变原创建时间加 900 秒的 deadline、完整 hash、sealed inventory、completion 前后检查、失败取消和 join，以及最终 source/mapping/Ready 门禁。
- 原两路文件校验和外层 publication/runtime 并发保持；不增加读取并发、不额外打开或扫描制品、不将旧 hash 当最终证据。
- 本轮不编译生产候选、不打包部署、不访问节点做新的负载测试，也不创建 v9。运行时组件的下一次编译部署须另行确认。
- T2、vsock、真实 Guest restore、S3/GCS 的既有边界保持。源及 v3～v8 的 CR/finalizer/journal 和历史证据保持。

## 实现方向与选择

本设计选择由既有 publication 编排建立只在该次文件校验内生效的诊断 context；每条分支获得独立计数器和子阶段标识，包装现有文件读取边界。没有诊断 context 时直接返回原 reader，不启用计数。此方案已于 2026-11-19 获用户批准，本地实现遵循此边界。

具体接线由 `warm_executor.go` 的 initial 与 revalidate 两个 publication 调用点分别传入 owner/pass 诊断 scope，只包围相应 `verifyPublication` 调用；runtime Verify 使用未附加该 scope 的原分支 context。通过 `context.WithValue` 派生的 scope 保留父 deadline 和取消，不替换 operation context。直接 verifier 调用者未显式设置 scope 时不输出 warm 子阶段日志。这些是实现者确定的最小接线选择。

与只添加三个计时相比，分支计数能区分“尚未开始读”“已读到部分内容”和“完整读取后在解析或结束检查处失败”。不使用 `/proc/self/io` 的分支差值，因为各分支及 runtime Verify 会重叠。暂不引入进程级 I/O 调度器：在尚不知道慢分支之前同时改变调度会削弱证据。

### 三条命名子阶段

在 `verifyWarmPublicationFiles` 的 resolver、archive、OCI 三个闭包真正开始执行时，分别记录：

- `publication_resolver_inventory`；
- `publication_archive_inventory`；
- `publication_oci_inventory`。

命名子阶段使用既有 warm stage 身份字段（namespace、mappingUID、generation、operationID、sourceSnapshotUID、node、reconcileID），并新增 `publicationPass`，明确为 `initial` 或 `revalidate`。不能用 `.ts` 秒级时间戳区分同名子阶段，应结合原有 `startedAtUTC` 和身份。

每个已开始子阶段记录开始、结束、elapsedSeconds、原 deadline 剩余量、outcome、`admissionDelaySeconds` 和 `instrumentedReadBytes`。原始错误、文件路径、内容、token 不写入日志。错误分类沿用既有 succeeded/failed/canceled/deadline_exceeded。

`admissionDelaySeconds` 定义为从本轮 `verifyWarmPublicationFiles` 开始提交这组三项工作，到闭包真正进入执行的墙钟差值，包含调度与等待名额时间；不能声称它是纯 I/O 等待或磁盘排队。三个闭包未被调度时没有 started/finished 日志，父阶段结束时另记录已开始和未开始的分支名，避免把未开始误读为无耗时成功。

保持 `runWarmPublicationChecks` 的现有两路限制和取消前检查。不要为了补日志而执行已取消分支的真实 verifier；每个已开始闭包必须在 verifier 实际退出后恰好记录一次结束。父 publication_files 日志仍在全部 reader join 后结束。

### 读取计数语义

字段名使用 `instrumentedReadBytes`，语义是“本分支已包装的 reader 真实返回的累计字节数”，不是制品声明大小、解压后总大小、物理磁盘读取量或全进程 I/O。读取同时返回 `n > 0` 与 error 时也计入这 n 字节；EOF 和返回零字节不凭空计数，错误与数据必须原样交给调用者。

按以下读取边界归属：

| 分支 | 计数的实际返回字节 |
| --- | --- |
| resolver | restore manifest 的流式读取，以及 `restoreObject` 对 `.manifest` 和 resolver 各对象的完整读取 |
| archive | gzip 解码之前的压缩文件 reader 返回值；不将解压后的 tar 再计入同一计数器 |
| OCI | index、config、checkpoint tar blob、transport marker 的现有 reader 返回值；重复的小 metadata 读取如确实发生则如实累计 |

`os.ReadFile` 的配置解析、目录项/文件元数据、运行时 RPC 和其他不经过这些已包装 reader 的读取不在本字段内。文档明确这一覆盖范围，不声称其覆盖了全部 OS read。诊断不改变未计数读取的实现，也不为统计而重复读取它们。

包装 reader 保持输入缓冲区、返回 n/error、context 取消、大小限制、哈希和路径/符号链接校验原语义；在原有 contextReader 内侧包装底层 reader，取消发生时不主动触发一次新读。每条分支一个独立原子计数器，禁止用进程级差值，禁止把别的 operation 或另一轮 publication 计入该分支。runtime Verify 不继承任何 publication 分支计数器。

不修改所有 contextReader 的公共行为。仅在 `readPublicationObject`、`verifyPublicationTar`、`VerifyArchiveInventory`、`restoreObject`、`inspectWarmOCITransport` 的既有文件读边界接入可选 wrapper；没有 scope 时保持原 reader 路径。底层 verifier 直接调用者（清理、恢复或测试）没有该 scope 时不产生 warm 身份日志。开发时若发现需要新增其他大范围改动，暂停实现并更新设计。

## 本地验收

采用现有临时真实 publication、durable journal 与进程内 RPC fixture，按 TDD 先验证旧实现缺少诊断，再最小实现。需要覆盖：

1. 同一次 initial/revalidate 各自产生三条具名子阶段，身份和 pass 正确，已开始项一一对应结束；父阶段在所有子读者退出后才结束。
2. 已占用两路时第三项的 admissionDelay 有可观察的等待；不能把缺少第三项开始日志报告为零耗时成功。
3. reader 原样传递数据与 error；n+EOF、n+普通错误、零字节、多个短读和取消均正确统计；未设置 scope 无统计副作用。
4. resolver/archive/OCI 不串账，不跨 pass/operation 累积，runtime 分支不串入；archive 统计压缩字节，OCI 对大 blob 只计文件 reader 一次。
5. 任一子阶段失败或父取消/超时，保留实际错误、取消其他 reader、等待退出，不改变原 deadline，不提前 Ready；未开始分支的诊断准确。
6. 原有损坏、晚到 source/mapping、sealed inventory、Ready CAS、retained 与清理测试继续成立；focused race 无数据竞争。
7. 精确 before/diff/SHA 保存本轮范围；focused、相关包回归、vet、文档构建和独立审查。环境失败必须如实保留，不能通过删除或跳过失败测试制造全绿。

涉及文件预计为 `warm_executor.go` 的两处诊断 context 接线、`warm_publication.go`、`warm_timing.go` 或新的专用诊断文件、上述五处读取边界所在文件、新增 focused 测试，以及 `docs/kubernetes/vm-snapshot-operations.md`。这些是最小接线位置，不允许顺带重构其他 verifier。

## 后续决策边界

本地诊断实现通过后，另行提出只读节点分项诊断或候选编译部署申请。未来需要实机验证新增日志确实能区分 resolver/archive/OCI 与读取入场等待，统计开销是否可接受，再决定是否统一两路读取额度或采用其他优化。不能预先承诺 21 GiB 在 900 秒内 Ready，也不自动扩展到 v9、删除 v8 或重新尝试 Guest restore。
