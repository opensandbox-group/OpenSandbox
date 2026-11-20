---
title: OSEP-0015 Postman 接口验证
description: 使用本地 Postman 集合和 Newman 对现有部署执行只读契约与鉴权探测
---

# OSEP-0015 Postman 接口验证

仓库的 `tests/api/osep0015/read-only.postman_collection.json` 可导入 Postman。
设置 `baseUrl` 为已核实的 Server 地址后，运行健康检查、OpenAPI 快照路径、
缺失 API key 和无效 API key 四个请求。鉴权断言要求部署已配置 API key。
集合不携带真实凭据，不创建或删除资源，也不调用 checkpoint/restore。

在仓库根目录用 PowerShell 执行：

```powershell
./tests/api/osep0015/run-newman.ps1 `
  -BaseUrl http://127.0.0.1:8080 `
  -OutputDirectory .tmp-osep0015/api-evidence
```

运行器使用 Node/npm 与固定版本 Newman 6.2.1，写出本地 JSON 结果，退出码
跟随 Newman；不会修改项目依赖。子进程移除可能继承的
`NODE_TLS_REJECT_UNAUTHORIZED` 覆盖，使用默认 TLS 验证。

Postman MCP 的集合发现和 Newman 执行是不同操作。报告须分别说明；未通过
MCP 直接执行请求时，不写成“MCP 接口执行通过”。无需把内部地址、凭据或
测试结果上传到 Postman 云端。

现有部署需要端口转发时，使用有期限的独立转发，测试后结束自己创建的进程。
单 Pod Server 可作为本地 SQLite 的临时验证前提；缩容不能证明共享存储已实现，
也不代表重建 Pod 后数据仍存在。部署变更须沿用该环境的明确授权。

上述通过只证明基础 API 和已发布契约，不证明 OSEP-0015 的真实 VM 快照、
archive 完整性、标准 Pod 恢复、内存连续性、预热或跨节点调度。完整验收见
[阶段记录](/reference/osep-0015-validation-20261116)。
