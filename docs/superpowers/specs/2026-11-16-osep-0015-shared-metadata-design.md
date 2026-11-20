---
title: OSEP-0015 可选 Kubernetes 共享快照元数据后端
description: 已批准继续实施的跨副本快照元数据、条件更新和提交阶段协调方案
---

# OSEP-0015 可选 Kubernetes 共享快照元数据后端

状态：已批准继续实施，尚未完成或切换业务后端。2026-11-16 用户先授权
Server 2→1，随后明确选择“恢复 2 Pod，继续此前共享元数据方案”。
21:30 核实 Server 2/2 Ready；此批准取代此前暂缓决定，不表示共享后端已部署。

## 问题与目标

219 原有两个 Server 使用各自容器内 SQLite，快照 create/get/list 无跨副本
可见性。临时单 Pod 已按最新授权恢复为双 Pod；这不构成共享持久层或多副本一致性的验收。
恢复多副本并开放快照前仍须有跨实例一致的持久层；修复范围仅为 OpenSandbox。

建议复用已有 Kubernetes API/etcd，增加命名空间级 `SnapshotRecord` CRD，
作为显式选择的 Server metadata 后端。无需额外数据库、宿主服务或上游修改。
现有 SQLite 默认和业务 Deployment 不变，不自动迁移旧记录，不自动启用 VM。

## 为什么选择这个方案

- PostgreSQL 适合更大规模的通用数据库，但当前没有已批准实例/凭据，需要
  新依赖和运维部署；本方案避免把新的数据库变成 VM Alpha 的前置条件。
- ConfigMap 存记录会要求 Server 获取通用 ConfigMap 写权限，且缺少领域
  schema；独立 CRD 可把 RBAC 限定到 `snapshotrecords`。
- 已有 `SandboxSnapshot` 是 runtime 任务对象；它的 UID/generation、终态和
  finalizer 有独立意义。不能将其同时当作 Server repository 并让两方覆盖。

用户已明确选择继续本方案；旧 SQLite 默认、历史迁移与业务切换边界仍按下文执行。

## 数据模型与所有权

新增 `sandbox.opensandbox.io/v1alpha1` 的 `SnapshotRecord`：

- `spec` 保存 Server `SnapshotRecord` 模型的完整、结构化内容，包括公开 ID、
  source ID、name/description、snapshotType、restoreConfig、state/reason/
  errorCode 和时间戳。归属于 Server repository，不由 snapshot controller
  写入。运行时 CR 身份仍保存在 restoreConfig 中，不能用 metadata CR 的 UID
  代替 runtime UID。
- 仅保存 archive URI/digest/size 和指纹等小型 metadata；禁止存放 archive、
  内存内容、访问密钥或 kubeconfig。
- 对象名使用固定前缀加公开 ID 的 SHA-256，避免任意 ID 超出 DNS 限制或
  name 相撞。读取后再次校验 spec.id 与请求 ID 一致。
- 系统 label 标识 repository 记录，并为 source/state 过滤提供索引；labels
  与 spec 在同一次资源更新中改变。不得依赖标签作授权边界。
- 不设置业务 Pod 的 ownerReference，也不随源沙箱删除而级联删除模板。
- Kubernetes 对象 resourceVersion 作为内部 revision；公开 API 不新增字段。

## 仓库合同与并发

保留 create/get/list 的业务用途，修订内部 update/update_if_state/delete 合同，
显式传递调用方观察到的 metadata UID/revision，避免只比较状态的 ABA 问题。
版本是内部字段，不进入公开快照响应；所有 replace/记录重构必须保留它，
create/update 返回的持久化版本必须由调用方接收。SQLite 使用事务与附加版本列
实现相同的条件写合同，兼容旧行，不能仅在 Kubernetes 后端防止丢失更新。

- create：Kubernetes Create，重复 ID 返回确定的冲突；不采用其他 UID 的对象。
- get：fresh API Get。404 表示无记录；403/429/5xx/网络错误必须作为后端不可用
  上报，不能当作 404 或空列表。
- update/update_if_state：必须携带调用方读取的 expected UID/revision；后者再
  检查 expected state。fresh Get 只验证这组条件，不能用新版本替换调用方的
  条件；随后带 resourceVersion Replace。409 不覆盖对方更新，返回 CAS 失败。重新读取的
  调用方决定是否重试；不在仓库中重放旧完整对象。
- delete：从开始清理时读取的记录贯穿传递 expected UID/resourceVersion，
  最终 DeleteOptions 使用这组前置条件，禁止 fresh Get 后采用同名新对象。
  不存在时幂等成功；身份或版本冲突交回服务重新对账。runtime 清理完成前
  仍保留 Deleting，所有中途 CAS 更新都接收并传递新的 revision。
- list：过滤行为、排序和分页保持 SQLite 合同。Kubernetes List 使用有限
  limit/continue 批次并处理过期 continuation；失败不得返回伪造的完整结果。
  初版需明确全局排序的内存/规模边界，不把未测的大规模性能写为已支持。
- 不复用会走 informer、丢失 List metadata 或把集合 404 当作空列表的通用
  wrapper；新增 repository 专用的 fresh Get/List/Replace/Delete 边界，保留
  resourceVersion/continue。集合 404 作为缺 CRD 失败处理。
- 单独证明两个 repository 对象以及两个独立进程能观察彼此的创建/更新/
  删除，并覆盖竞争更新；共享文件的 SQLite 测试不算共享后端验收。

## 跨副本提交与恢复

仅共享记录不足以协调“Creating 已写入，runtime CR 尚未创建或绑定”的窗口。
当前进程内 `_submitting_snapshots` 不能作为跨 Server 保护。实现必须增加持久化
提交阶段，且通过交错执行的服务层测试后才能启用共享后端：

- 首次 create 原子保存提交 token、确定的 runtime CR 名、提交期限和
  `Submitting` 阶段；metadata UID 与提交 token 共同标识本次提交。
- runtime CR 创建携带提交身份；创建者绑定已观察的 runtime UID/generation
  时，用 metadata CAS 原子转入 `Bound`。其他副本在 Submitting 阶段不能仅因
  CR 暂时不存在或尚未绑定而写 Failed，也不能发起 checkpoint。
- 创建者崩溃后，其他副本只允许 fresh 读取确定名称的 CR，核验提交身份并 CAS
  接管绑定；同名不同 UID/token 必须拒绝。读取错误不等同于缺对象。
- 提交期限后仍无法确认 CR/操作是否存在时，记录可诊断的失败/不确定原因，
  不自动重发 checkpoint。超时后到达的旧绑定不能覆盖终态或另一提交。
- 启动恢复、后台 reconcile、get/list 和删除均执行同一提交阶段规则。
  覆盖 A 写记录暂停、B 读取/重启、A 建 CR/绑定、期限到期、旧提交迟到、
  同名重建等服务级交错；仓库 CAS 测试不能替代这些测试。

共享 metadata 不能独自解决 runtime archive 删除与进行中 restore 的竞争。
后续 active restore 引用/finalizer 必须在共同权威资源上原子化；本方案不得
宣称已经完成该能力，也不以本地进程锁替代它。

## 配置、兼容和部署

- 新增可选 `store.type="kubernetes"`，只允许 Kubernetes runtime；复用现有
  kubeconfig/in-cluster 身份和显式 `kubernetes.namespace`，拒绝隐式 default。
  缺少配置或 CRD/RBAC 时启动
  失败，不能退回本地 SQLite。
- 默认仍 `store.type="sqlite"`，旧 path、schema 和 Rootfs 行保持兼容。
- 后端切换不自动搬迁历史记录。须先导出/对比记录、备份并停用快照写入口，
  在独立 canary 验证，再另行批准迁移/业务切换；不缩容已有服务。
- 新 CRD 源类型、DeepCopy、Kustomize/Helm schema 同步生成。Server 专用
  namespaced Role/RoleBinding 仅对 snapshotrecords 授予 get/list/create/update/delete，
  不扩大现有 ClusterRole，不增加 Secret、Node、
  ConfigMap 或 runtime socket 权限。
- 先本地生成/测试，再在 219 对新增资源 server-side dry-run；评审明确 diff
  后只做加法部署。VM create/restore gates 全程保持 off。
- 真实跨实例验收优先用独立 namespace 和 canary Server，不改现有 Service
  selector，不替换现有 Server Pod，不重启 containerd。
- 回滚 canary 可回到 SQLite 配置，但不删除有记录的新 CRD；保留共享记录
  和备份，避免数据丢失。不存在自动回写旧数据库的回滚动作。
- 启动先校验 CRD/schema，再以 SelfSubjectAccessReview 校验全部五种权限；
  403 或无法判定时失败。独立 canary 的真实 CRUD 才是端到端权限证据，
  仅 get/list 不能证明可写。权限预检不创建测试快照或触发 runtime 操作。
- source 标签保存安全哈希，原 source ID 保存在 spec；时间统一 RFC3339 UTC。
  spec map 使用明确 schema，未知字段拒绝。单记录上限 256 KiB，初版全量扫描
  上限 10,000 条、每批 200 条；continue 过期最多从头重扫两次。超限或重试耗尽
  返回后端错误，不静默截断；这些是初版保护界限，并非性能承诺。

## 实施与验证

1. TDD：写两个独立实例的读写、CAS/ABA、携带旧版本的删除、标签/序列化、缺对象与后端错误区分、
   ID 超长/非法字符、分页/重试边界、旧 SQLite 兼容和配置 fail-closed 测试；
   补齐上述跨副本提交窗口的服务层交错测试。
2. 最小实现 repository、factory/启动 wiring，不重构 unrelated repositories。
3. 新增 CRD 源类型、生成物和最小 RBAC；检查 Helm/Kustomize 渲染差异。
4. 跑 focused + Server 全套、相关 Go/API/生成校验、Ruff/Pyright 和 Docs。
5. 专用 API server 验证 CRD schema 和 resourceVersion/UID 前置条件；fake
   测试不能替代真实 Kubernetes CAS。
6. 219 只读基线与 dry-run；获准的加法部署后做双实例交叉检查，记录对象 UID/
   revision、请求结果、清理和业务基线。任何 admission 失败停止，不改 GPU
   webhook/controller。

完成标准：有可配置、跨实例一致且无 SQLite 降级的后端，真实 API server
证明 CAS/删除前置条件，旧默认回归通过，部署和回滚证据完整。它仍不代表 P0
checkpoint、真实 restore、WarmMapping 或 OSEP-0015 全量完成。
