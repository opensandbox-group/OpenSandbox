---
title: WarmMapping 前台请求与保留态复核调度
description: 保持单 worker 和完整校验，通过只读复核让出减少新建请求的预算排队
---

# WarmMapping 前台请求与保留态复核调度

## 依据与目标

第 56 报告的真实 v12 在创建后等待 claim 166 秒；原 900 秒预算内 Prepare 耗时 495.390 秒，最终两条只读复核到期，未达到 Ready。当前 `WarmAgent.SetupWithManager` 使用单 worker；`Reconcile` 每隔 30 秒重新验证 Ready，对相同约 21 GiB 制品进行完整 publication/runtime 读取。不能以独立运行时的组件耗时推断生产请求一定能达到 Ready。

本改动使新建/Pending 请求和明确删除或 spec 变更请求，能够令正在执行的 **Ready 保留态只读复核** 让出工作队列。继续保留单 worker、完整 hash、所有 source/mapping/completion 门禁和创建后 900 秒绝对 deadline。用户已授权自主修复、编译和部署；本方案的具体内部调度由执行者决定，无新增公开配置或协议。

## 实现决定

1. 在已有 Ready 映射进入最终 publication/runtime 并行只读复核前，注册可取消子 context。注册只覆盖这段读取，不能包住 Prepare、journal 恢复、runtime mutation 或 cleanup。
2. 注册后使用 authoritative APIReader 列出 ownership 同域映射：配置 Namespace 非空时只列配置命名空间，空配置时列全部命名空间，再按本节点筛选。若已有前台请求，返回内部让出结果。先注册后读取，覆盖“事件先到、复核后注册”的竞态；List 失败时仅返回错误重试，不因调度读取错误把旧 Ready 标为 Failed。
3. WarmMapping watch 的 predicate 在正常入队前通知当前复核。Create/Update/Delete/Generic 均保持原有入队行为，通知只同步 cancel，不持注册锁等待 reader。仅本节点和配置命名空间内的前台对象触发取消；空 Namespace 配置拥有全部命名空间。Update 同时检查旧/新 ownership，覆盖 spec 迁出原节点；是否为前台按新状态判断，Ready 自身状态事件、其他节点、配置范围外命名空间、已终止 Failed 历史记录不触发。
4. 前台请求定义为：未终止的新建/Pending；带 consumer finalizer 的删除；已绑定但 generation/spec 与 operation 不同的变更。**非删除、spec 未变的 Failed 即便 cleanupPending 也不作为持续抢占理由**：v3 是保留的历史不确定操作，永久据此阻止复核会造成饥饿；其既有 cleanup/recovery reconciliation 仍正常执行。
5. 取消子 context 后必须等两条读取及其内部 reader 全部退出，再注销并返回让出。该结果在 Reconcile 转为 30 秒后重试，不记录 WARM_FAILED，不调用 cleanup，不改变 Ready、完成时间、operation、deadline 或 journal。全量复核会从头重新执行，不将部分 hash 缓存为通过。
6. 若不是主动调度取消，保留现有错误和生命周期行为；真正的内容/归属损坏仍使验证失败。父 context 取消和超时保持原有语义。只读复核结束后仍使用原 operation context 执行最新 source/mapping fence 和 Ready CAS。

## 边界与风险

这不是增设 worker、并行执行多个导入、延长预算或缩减完整校验。前台 FIFO、其他前台操作、恢复/cleanup 与 reader 取消退出仍会消耗等待时间，不保证 900 秒稳定 SLO。持续前台负载可能延后保留态完整复核；GET 仍只是最后已验证状态，不能承诺实时运行时可用。事件通知只影响本进程，UID 文件锁与原所有权校验继续保护跨进程操作。

保留态检查真实失败与抢占同时到达时不发布新的 Ready；让出维持上次状态，下一轮从头复核。损坏检测延迟与通常排队相同，不把取消当作完成证据。部署前必须用确定性阻塞测试证明 cancel-and-join、状态/journal 不变及前台原 deadline。

## 验证与验收

- 测试必须观察真实 executor、临时文件/journal、API 状态和 runtime RPC 状态；只在慢读取边界阻塞。
- 两条保留态读取开始后触发新建/删除事件，分别证明取消、等待双方退出、资源保护、原 Ready/operation/deadline/completion/journal 不变，随后新请求可完整 Ready。
- 已排队前台、注册后/列举期间到达、List 失败、无关事件、历史不确定 Failed、父取消、真实损坏及前台 Pending 不被抢占均有覆盖。
- focused RED→GREEN、相关包回归、race、vet 和 docs 构建；节点 Linux 回归后再决定候选部署与新建 v13。刷新 Pod/资产基线，保留源和 v3～v11，不重启共享 containerd、不操作业务 Pod。
- 新实机 Ready 与 Ready 后删除必须来自同一独立样本；若失败记录实际阶段，不降低验收标准。
