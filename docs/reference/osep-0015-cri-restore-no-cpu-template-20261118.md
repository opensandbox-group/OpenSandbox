# OSEP-0015 实机阶段验收（2026-11-18，221 无 CPU template CRI restore）

## 本阶段结论

221 的真实 `kata-fc-restore-canary` 已在移除 T2 配置后完成一次标准 Kubernetes Pod 恢复：

- Firecracker 日志：`VM snapshot loaded outcome=CONFIRMED`；
- Kata guest 个性化完成；
- containerd 日志：`CRI VM restore workload admitted`；
- 恢复 Pod Ready；
- Pod 内 execd `/ping` 返回 HTTP 200；
- containerd 未重启，`MainPID=827841`、`NRestarts=0`；
- 测试命名空间已删除，临时 shim 软链接已删除。

证据文件：

- [no-cpu-template-cri-restore.json](../../.tmp-osep0015/verification-20261118/no-cpu-template-cri-restore.json)

## 关键修复

221 当前 CPU（Firecracker 1.12.1）对 `T2`、`C3`、`T2S`、`T2CL` 均返回 `InvalidCpuModel`；`T2A` 返回 CPU 厂商不匹配。真实 source checkpoint 的 `CPUTemplate` 为空，因此对 canary 使用的 `/opt/kata/share/defaults/kata-containers/configuration-fc-noshare.toml` 做了最小配置修复：

1. 备份原文件：`/root/osep0015-configuration-fc-noshare.toml.before-no-cpu-template-20261118`
2. 只删除 `cpu_template = "T2"`；
3. 配置摘要从 `a15a5a...` 变为 `0d4495...`；
4. 默认 `kata-fc` 配置未修改；
5. Kata/Firecracker/containerd 源码未修改。

恢复阶段还临时建立了：

```text
/usr/local/bin/containerd-shim-kata-v2
  -> /opt/kata/bin/containerd-shim-kata-v2
```

这是 checkpoint 镜像运行时元数据要求的 shim 路径。恢复成功后已删除该软链接。

## 仍未闭合

本阶段使用的 manifest 和 checkpoint OCI image 仍是此前手工暂存的诊断制品，不能替代生产 publisher。生产链路仍需：

- checkpoint-agent 从真实 Kata checkpoint 和节点状态自动生成可信 manifest；
- OCI importer 将 agent 产物导入 containerd；
- Snapshot CR 状态写入 `RestoreManifestDigest` / `RestoreImageRef`；
- BatchSandbox restore executor 创建标准 Pod；
- 真实 source 的 DM UUID/设备所有权证据闭合；
- 删除源后 cold restore、可写盘隔离、连续性和 GC/finalizer 验收。

221 当前 `/dev/dm-16`、`/dev/dm-17` 的 `DM_UUID` 为空，只能看到 `DM_NAME` 和 major/minor。实现必须继续 fail-closed，不能把 `DM_NAME` 冒充 UUID。

## 下一步

先在 OpenSandbox checkpoint-agent 中实现节点测量型 manifest provider，读取真实 `persist.json`、checkpoint `config.dump`、运行时 BOM 和设备身份；缺少真实 DM UUID 时明确失败并把 `CAPABILITY_NOT_SUPPORTED` 写回 Snapshot，而不是生成伪造制品。
