# Warm Prepare 输入完整校验重叠实现计划

> 工作者使用 executing-plans 内联执行，TDD 后由现有独立审查者复核。

**目标：** 保留全部完整哈希、原 900 秒预算和完成证明，将 Prepare 两项只读输入校验并行。

**架构：** 初次运行时只读 inspect 后重叠 transport 与 existing content 完整哈希；错误取消并 join，成功后重新 inspect，再进入原 mutation 和 completion 流程。

**技术栈：** Go、现有 gRPC content API、runWarmPublicationChecks。

**规格：** `docs/superpowers/specs/2026-11-20-warm-prepare-input-overlap-design.md`。

## 约束与审查重点

- 不减少完整 hash 次数，不延长 900 秒，不修改公开接口或上游源码。
- 未 join 的读分支不得与后续写或 cleanup 重叠。
- 校验后 metadata 漂移必须再次检查；合法 completion 不授权新 mutation。
- 已有损坏 content 不得通过 importer 覆盖。
- 失败/取消不能被转为 missing 或成功；父 ctx 仍用于 join 后的操作。
- 保留原 dirty 工作树，不 commit/push；不删除历史资产或操作业务 Pod。

## 任务 1：输入只读校验重叠及完整门禁

文件：`kubernetes/internal/checkpoint-agent/warm_runtime.go`、新增 `warm_prepare_inputs_test.go`、更新 `warm_timing_test.go` 与 `docs/kubernetes/vm-snapshot-operations.md`。

- [x] 写 `TestWarmPrepareInputsOverlapBeforeMutation`：阻塞 transport 起始，只有 content Info 开始才释放，证明两条真实 Prepare 分支并行且均完成后才创建 lease/image。
- [x] 运行该测试，确认旧实现因无法启动 content 分支失败，保存 RED。
- [x] 最小调整 Prepare：runtime readonly inspect；无 completion 时用两分支 helper 完成带原计时的完整校验；join 后重新 inspect，再进入原 mutation。
- [x] 写并运行取消/join、metadata 漂移、损坏 content 不导入的确定性回归；必要修复前保存 RED。
- [x] 更新计时测试允许 preflight 交错，保持后续事件与完整 hash 次数断言；相关包 focused 与 race 通过。
- [x] 内联自查与独立审查，修复真实成立的问题；更新 docs，运行 vet、文档构建和 Linux 包回归。Windows 环境失败如实单列。

## 任务 2：候选部署与实机验收

- [x] 冻结实际测试输入、编译候选、记录二进制和镜像 digest，刷新 219/221 保护基线。
- [x] 仅替换 221 agent，保存旧镜像并检查实际运行二进制，观察 Pod 生命周期。
- [x] 新建完整样本，在原 900 秒预算内观测真实 Ready；同一样本正常 DELETE，核对精确归属清理和共享 content 保留。
- [x] 未达到 Ready 时保存实际失败和可定位分项，不计为成功；所有 job 收尾。
- [x] 报告与证据归档 Obsidian、验证 hashes 与链接；总体未完成项保持 active。
