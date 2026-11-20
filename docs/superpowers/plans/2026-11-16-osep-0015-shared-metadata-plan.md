# OSEP-0015 共享快照元数据实现计划

> **面向 AI 代理的工作者：** 使用 executing-plans 逐任务实现；TDD 验证，不自动提交。

**目标：** 用可选 SnapshotRecord CRD 支持双 Server 一致的元数据与提交协调。
**架构：** 先统一带身份版本的仓库合同，再实现专用 fresh Kubernetes 仓库。
持久提交阶段阻止创建窗口内另一副本误判失败，最后接入配置、CRD、最小权限及独立 canary。
**技术栈：** Python、SQLite、Kubernetes Python client、Go CRD types、Helm。
**规格：** ../specs/2026-11-16-osep-0015-shared-metadata-design.md

## 全局约束

- 仅 OpenSandbox；VM gates 关闭，不再向共享 221 发 checkpoint。
- SQLite 仍默认；不自动迁移历史，不改现有 Service selector。
- metadata UID/revision 与 runtime UID/generation 分开；调用方必须携带观察版本。
- 单记录 256 KiB；List 每批 200、扫描上限 10,000、过期 continue 最多重扫两次。
- 不自动 commit、push、合并或发布；用户最新授权恢复现有 Server 至 2 Pod。

## 审查重点

- 迟到写者遇同名重建，不能覆盖或删除替代记录（任务 1、2）。
- 创建者崩溃或 API 超时，另一个 Server 不能重发 checkpoint（任务 3）。
- List 中途故障或过期 continuation，不能返回不完整成功（任务 2）。
- CRD/RBAC 不齐，不能静默回退本地 SQLite（任务 4）。
- canary 回滚不得删除已有共享记录或业务 Pod（任务 5）。

### 任务 1：调用方版本与 SQLite CAS

文件：snapshot_models.py、snapshot_repository.py、repositories/snapshots/sqlite.py、
snapshot_service.py；测试 test_snapshot_repository_cas.py、test_snapshot_service.py。

- [ ] 写真实双 SQLite 实例竞争、同状态更新、删除重建 ABA、旧 schema 升级测试；先运行确认失败。
- [ ] 新增内部不可变 SnapshotVersion(uid, revision)，记录携带 metadata_version。
  create/update/update_if_state 返回持久化新版本（条件写失败返回 None）；
  delete(id, *, expected_version) 返回 bool，缺记录幂等成功，版本冲突 False。
- [ ] SQLite 事务内初始化旧行 UUID/revision；写入按 id+uid+revision（和可选 state）条件更新。
  服务保留构造版本、接收仓库返回版本，删除贯穿旧观察版本；禁止 fresh-read 后采用替代身份。
- [ ] 运行 CAS + 服务/快照测试，预期全通过；再运行 Server 全套、Ruff、Pyright。

### 任务 2：专用 Kubernetes 仓库

文件：repositories/snapshots/kubernetes.py、kubernetes_api.py；
测试 test_snapshot_repository_kubernetes.py。

- [ ] 先写测试：两个实例 CRUD、409竞争、旧 UID 删除、404/403/429/500 区分、
  hash 名称和 source label、UTC/严格字段/256 KiB、批量排序过滤分页、410 两次重扫与扫描上限。
- [ ] 专用 API 包装保留 resourceVersion/continue，Get/List/Replace/Delete 直连 API；
  不复用 informer 包装。更新不自动重试旧完整记录；删除传 uid+resourceVersion preconditions。
- [ ] 全记录结构序列化，拒绝公开 ID 不符、无版本或损坏结构；失败不返回空/部分结果。
- [ ] focused tests 通过；真实 API server 的 CAS 留待任务 5，fake 不计验收。

### 任务 3：持久提交协议

文件：snapshot_models.py、snapshot_service.py、snapshot_runtime.py、
services/k8s/snapshot_runtime.py 及仓库存储；测试 test_snapshot_submission.py。

- [ ] 先写两个服务交错测试：A 保存暂停、B GET/恢复、A 建 CR/绑定；
  崩溃后按 token 接管、超时不重放、迟到绑定/同名替换拒绝。
- [ ] 创建元数据时原子保存 token、确定 CR 名、deadline、Submitting；
  runtime CR 携带 metadata UID/token，绑定 UID/generation 时 CAS 转 Bound。
- [ ] startup/background/get/list/delete 复用协议，超时不确定写诊断原因，绝不重发 checkpoint。
- [ ] focused + 全套 Server 通过后才允许配置启用共享后端。

### 任务 4：CRD、配置与最小 RBAC

文件：config.py、repository factory、main.py；apis/sandbox/v1alpha1/snapshotrecord_types.go、
生成物、Kustomize、Helm、docs/guides/vm-snapshot.md。

- [ ] 先写配置 fail-closed、默认兼容、schema/五种权限预检、Helm Role/Binding 渲染测试。
- [ ] store.type=kubernetes 只支持显式 Kubernetes namespace，默认 SQLite 不变；
  启动检验 CRD/schema 和 get/list/create/update/delete SelfSubjectAccessReview。
- [ ] CRD 结构化字段与专用 namespaced Role/Binding；生成 manifests/DeepCopy，
  不扩大已有 ClusterRole。Docs 先记录配置/迁移/回滚边界。
- [ ] 生成校验、相关 Go/API、Server 全套、Helm、Docs；不把依赖不可达记为通过。

### 任务 5：真实 API 与独立双实例 canary

- [ ] 独立 API server 验证 schema、真实 resourceVersion/UID CAS、旧版本删除拒绝。
- [ ] 219 只读基线、server-side dry-run，审核加法 diff；独立 namespace/SA/双实例验证。
- [ ] 跨进程创建、更新、删除；记录 UID/revision/响应、清理与业务基线，
  不迁移现有 SQLite，不替换现有 Server，不开启 VM。
- [ ] 更新仓库与 Obsidian 报告。整体 OSEP 仍需 P0 runtime、archive restore、
  warm/lease、restore-delete 原子协议；本计划完成不等于整体完成。
