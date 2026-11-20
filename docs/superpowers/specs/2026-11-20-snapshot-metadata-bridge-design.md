---
title: SnapshotRecord 兼容迁移设计
description: 在旧 CRD 上启动过渡版本，安全迁移消费者引用元数据。
---

# SnapshotRecord 兼容迁移设计

## 依据和目标

第60报告证明当前 Server 因旧 CRD 缺少可选 `activeRestoreReferences` 而不能启动；旧 Server 的 exact checker 和 strict codec 同样不支持直接扩展 CRD。需要能在旧 schema 上先滚动部署、再迁移 schema 的过渡版本，最后支持完整消费者引用功能。仅跳过检查或关闭引用保护不满足 OSEP-0015。

用户已授权持续修复、内联实现及自主安排部署；本设计是实施者在该范围内的选择，不声称用户单独批准了各项技术细节。保持正式 Server 两副本、业务 Pod 与历史资产；不改上游源码，不提交代码。

## 实施者选择

1. 启动检查接受两个精确定义的 schema：当前 contract，或仅缺少可选 `activeRestoreReferences` 的历史 contract。其他字段、required、enum、类型和结构约束仍严格核对；引用字段如果存在但结构不兼容，必须拒绝。禁止接受任意字段子集/超集。
2. 编码空引用集合时不写可选字段，解码缺省仍为空；非空引用必须完整写出，不得剥除。这让旧 schema 上的普通 metadata 写入继续被旧 codec 读取，而当前代码仍理解非空引用保护。
3. API create/replace 保持 `field_validation="Strict"`。旧 CRD 不支持非空引用时返回失败，不能允许恢复动作继续。repository 对成功写回的引用集合做精确核对；API 若裁剪/改变非空引用，必须报告 backend 错误而非成功认领。清空引用的回执同样核对，防止错误释放。
4. 不增加新的公开配置、不变更 CRD 字段或协议。旧 schema 与新 schema 的差异已由证据确认，因此不引入自动 schema patch、任意容错或未知字段忽略。
5. schema 检查递归验证数组 items，包括引用对象的字段、required、时间格式和字符串长度；不得仅验证数组类型。
6. runtime 状态刷新及恢复任务保留全部已有引用；任何处于 Deleting 且仍有引用的记录不得清理运行时资产。引用释放仅由消费者清理流程完成。
7. repository 在 Kubernetes revision CAS / SQLite 写事务内只允许 Ready 状态获取引用（包括幂等重试），防止 helper 首次读取 Ready 后发生删除转换仍能认领。两个存储后端遵守相同条件。

## 滚动迁移及回滚边界

先在旧 CRD 上通过测试/独立候选确认桥接版本。列出所有共享后端消费者和实际镜像/导入身份，滚动更新正式 Server 保持至少2个可用副本；此时不能扩展 CRD，不能产生非空引用。

确认旧 codec/checker 消费者全部退出后，才在保留完整 CRD 旧副本的前提下扩展到已生成的当前 schema。桥接版本同时理解两者，metadata CAS 保留已有引用，因此迁移期间不依赖进程重启重新选择模式。新 schema 下正常引用 acquisition、普通状态写入、删除阻断和 release 必须真实 API 验证。任何引用持久化失败都在启动恢复运行时前中止。

新 CRD 开始写入非空引用后，不允许直接回退旧 Server 或裁剪 schema。需要回滚时先保留桥接版本，审计并正常释放全部消费者，再证明兼容。没有消费者清单和完整引用证据时停止部署步骤，继续本地验证而不猜测。

## 验证

- 两种有效 schema 通过；两个 schema 上任意其他字段缺失、未知字段、引用结构坏损、权限失败均拒绝。
- 空引用创建/状态更新的持久数据不含新字段，可由实际旧 codec 解码；已有空数组也能读取。
- 旧 schema strict 拒绝非空引用，runtime 不得启动；防御性校验捕获被API裁剪或改写的引用回执。
- 新 schema 非空引用往返、幂等获取、多消费者、CAS冲突、正常状态更新保留引用、删除阻断及释放后删除全部覆盖。
- 使用第60报告实际旧 codec/CRD 做离线兼容矩阵，相关 Server 全量回归、lint、文档构建，独立审查后安排真实 API/HTTP 与部署验收。

本阶段不把 schema 兼容修复计为 checkpoint 源恢复、warm Ready 或 Guest restore 通过；后续依照总目标继续这几条链路。
