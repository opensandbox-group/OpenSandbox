# Warm publication 分项读取诊断实现计划

> **面向 AI 代理的工作者：** 使用 executing-plans 逐任务实现，保留本轮 before/diff/SHA 和 TDD 证据。用户已批准本地实现与测试，直接执行；禁止 commit、push、生产构建打包、节点负载测试、部署及 v9。

**目标：** 区分 resolver、archive、OCI 的调度入场、执行、已包装读取量与取消结果。

**架构：** executor 两处 publication 调用携带 owner/pass scope。文件编排在原两路调度内为每条已开始分支建立独立计数器，实际退出后结束日志，join 后列举未开始项。既有 reader 边界只在分支 scope 存在时计数。

**技术栈：** Go、context、atomic、现有 logr/errgroup 和标准 testing。

**规格：** `docs/superpowers/specs/2026-11-19-warm-publication-read-diagnostics-design.md`（2026-11-19 已批准）。

## 全局约束

- 原 900 秒绝对 deadline、完整 hash、sealed inventory、completion 前后校验、取消和 join、source/mapping/Ready 门禁保持。
- 保留现有两路文件校验及外层 publication/runtime 并发；不额外读取制品。
- 不修改 API/CRD/config/journal；不修改 containerd、Kata、Firecracker、GPU。
- `instrumentedReadBytes` 仅计包装 reader 的返回 n，含 n+error；不声称物理磁盘 I/O 或全部 OS read。
- archive 只计 gzip 之前的压缩读取；未包装 os.ReadFile、元数据及运行时 RPC 排除。
- 不输出原始错误、路径、内容或 token；无 scope 不计数、不发 warm 子阶段日志。

## 文件职责

- 新建 `kubernetes/internal/checkpoint-agent/warm_read_diagnostics.go`：scope、分支计数 reader、三分支编排诊断。
- 修改 `warm_timing.go`：复用原计时/错误分类，允许结束时附加动态统计字段。
- 修改 `warm_executor.go`：仅 initial/revalidate 两处附加 scope，runtime 使用原 context。
- 修改 `warm_publication.go`：三分支诊断编排、transport marker 读边界。
- 修改 `publication_inventory.go` 和 `restore_manifest.go`：现有 reader 内侧附加可选 wrapper。
- 新建 `warm_read_diagnostics_test.go`，调整 `warm_timing_test.go` 的阶段清单。
- 先更新 `docs/kubernetes/vm-snapshot-operations.md` 说明诊断字段。

## 审查重点（Review Focus）

1. 取消发生在排队期间：第三分支不执行、不伪造成功；已开始分支退出后才结束父阶段。
2. 多个 pass/operation 并行：计数独立，runtime Verify 不继承 publication counter。
3. reader 同时返回 n 和 error：数据/错误保留且统计 n；取消前不触发底层读。
4. gzip 和 tar 双层 reader：仅压缩层计数，OCI blob 不二次计数。
5. 无 scope 的清理与恢复调用：原 reader 及结果不变，不附加 warm 身份。

### 任务 1：分支日志与字节归属

- [x] 保存 Go/module 全量基线与本轮文件 before。
- [x] 更新运维文档。
- [x] 新建 `TestWarmReadDiagnosticsExecutorPasses`，完整 ProcessMapping 使用真实临时 publication、journal 与进程内 RPC；断言 initial/revalidate 三分支配对、正读取量、pass、身份、parent join 顺序以及 runtime 无 pass。
- [x] 运行 `go test -json ./internal/checkpoint-agent -run '^TestWarmReadDiagnosticsExecutorPasses$' -count=1`，确认因缺少子阶段失败。
- [x] 实现 `withWarmPublicationDiagnostics(context.Context, WarmOwner, string) context.Context`、`warmPublicationReader(context.Context, io.Reader) io.Reader`、`runWarmPublicationInventoryChecks(context.Context, ...func(context.Context) error) error`，固定三分支命名，保持原调度器。
- [x] 测试真实文件流程的压缩/OCI/resolver 计数，并补充 reader n+EOF/n+error/短读/取消/无 scope 用例；对每项新增能力保留 RED→GREEN。
- [x] focused 回归通过后记录账本，不提交。

### 任务 2：取消、等待、隔离与原门禁

- [x] 通过 channels 控制已占两路、第三路等候；断言第三项 admissionDelay 覆盖等待且不超两路。
- [x] 失败/父取消/超时/pre-cancel 测试：保留 cause、列举未开始项、已开始者恰好结束一次、join 后再 summary。
- [x] 验证不同 operation/pass 计数互不累积；真实 publication 直接无 scope 调用不输出子阶段。
- [x] `go test -json ./internal/checkpoint-agent -run '^TestWarm(ReadDiagnostics|Timing|Checks|Executor)' -count=1` 与重复验证。
- [x] 记录本轮 focused、四包 full、vet；本地 WSL race（仅本地）。保留任何 Windows rename/WSL 环境失败，不改无关断言。
- [x] docs build、精确差异/摘要/gofmt 检查。

### 任务 3：审查与阶段报告

- [x] 使用本轮 before/diff 审查包派发独立审查，禁止用整个 dirty HEAD diff 作为本轮范围。
- [x] Important/Critical 发现写复现测试，观察失败并修复，复跑适当回归；Minor 记录。
- [x] 更新 Obsidian 第 46 报告及索引，附原始日志、耗时、摘要和未完成项；验证链接及证据 SHA。
- [x] 明确本地实现通过不代表节点 Ready，未部署/未 v9；下一次生产候选编译部署单独确认。
