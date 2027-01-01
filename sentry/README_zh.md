[English](README.md) | [简体中文](README_zh.md)

# Sentry 宿主包

本构建模块为 gVisor 执行器锁定 Linux/amd64 用户态内核。Runtime Bundle 和
Guest SDK 独立构建。纯 KVM 部署可以省略 Sentry。运行沙箱时使用
`sandbox-ctl run --executor gvisor` 和 gVisor 支持的沙箱参数。

## 构建和验证

在 Linux/amd64 宿主准备 Go 1.27.5、GCC、binutils、Git、Python 3.11 及以上版本、
Bash、jq 和 GNU tar。在工作树干净的 guest-runtime 仓库根目录执行以下命令，
每次使用新的输出目录。

```bash
export GOWORK=off GOTOOLCHAIN=go1.27.5
bash scripts/release.sh package sentry sentry-v0.1.0 x86_64 build/sentry
python3 -B scripts/test-sentry.py build/sentry
```

打包命令自动验证归档，第二条命令额外验证错误组合会被拒绝。产物路径为
`build/sentry/assets/gvisor-sentry-x86_64-v0.1.0.tar.gz`。

Sentry 标签和 Go 模块独立编号。升级模块时，更新本目录下的 require，
执行 `go mod tidy`，检查全部依赖变更，并协调 sandbox-ctl 锁定相同版本。
构建脚本将模块内 `cmd/kuasar-build-id` 计算的身份链接到 Sentry，再从同一份
已校验的模块源码编译两个助手。`share/sentry.json` 记录协议、构建身份、
模块路径、版本、Go 校验和、链接依赖、助手源码和文件 SHA-256。
分发时保留 `share/licenses/sentry/` 下的许可证材料。

## 发布、安装与回退

在 main 上手动触发 **Sentry Release**，提供该提交的完整 SHA 和未使用过的
`sentry-vX.Y.Z` 标签。默认只演练，可使用锁定的候选模块。公开发布须锁定稳定版 gVisor 模块。
启用 **publish** 后会发布单份 x86_64 归档，
保持 Runtime 的 Go 模块标签和 Latest 不变。Sentry 独立发布，不参加每日预览。

先根据所选发行资产独立验证归档大小和 SHA-256，再将其与配套的 sandbox-ctl
解压到全新的暂存目录。按清单相对于 `bin/` 的路径校验三个文件的 SHA-256。
以下文件与 `bin/sandbox-ctl` 配套安装。

- `bin/gvisor-bin/gvisor_sentry`
- `bin/gvisor-bin/gvisor-sentry-prewarmer`
- `bin/gvisor-bin/gvisor-proc-umounter`

确保执行账号可以遍历安装路径的所有父目录。切换前在暂存目录运行
`bin/sandbox-ctl gvisor --check`，确认模块版本和校验和、工具链及构建身份一致。
校验失败时保留当前安装。仍有内存快照引用旧版本时，保留对应的完整安装目录，
使用原版本 CLI 和 Sentry 组合恢复。
