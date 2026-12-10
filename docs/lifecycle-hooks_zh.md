[English](lifecycle-hooks.md) | [简体中文](lifecycle-hooks_zh.md)

# 应用生命周期钩子

应用可在快照冻结前停止接收写入、排空在途操作，把停写状态保存在快照中。需要在冻结前执行一次有界前台任务的组件，也可使用 systemd helper。两种机制可以并行执行。

## 在主程序或 plugin 中订阅

```yaml
launch:
  exec: /usr/local/bin/writer
  lifecycle_hook: true
  plugin:
    - exec: /usr/local/bin/lease-agent
      lifecycle_hook: true
```

每项声明只授权对应的受管主进程实例，默认 false。所有声明均为 false 时，运行时不打开套接字。使用 shell 包装时，可通过 `exec` 保留 PID 并由业务进程订阅。子进程、独立 systemd 服务和相同 UID 的其他进程均无隐式权限。从 E 冷派生时，省略主程序字段继承源配置，显式 false 关闭，提供 plugin 列表则整表替换。从 S 恢复沿用捕获时的策略与运行时。

Go 应用导入 `github.com/kuasar-sandbox/guest-runtime/pkg/lifecyclehook`。受管进程先调用 `Subscribe(ctx, handler)`，成功返回代表注册完成，然后才开放需要该屏障的业务。若首轮 quiesce 与启动并发，启动流程应保留已生效的停写状态。在整个服务期保持订阅 context 有效，通过 `sub.Wait()` 取得订阅的最终结果。[可编译的应用示例](../pkg/lifecyclehook/example_test.go)展示了写路径与回调如何共享同一把锁。

| 回调 | 成功返回前应完成的工作 |
| --- | --- |
| `Quiesce` | 阻止新写、排空在途操作，按业务需要刷出应用缓冲。返回后继续维持停写。 |
| `Resume` | 在原 VM 解除本轮限制，兼容捕获失败或准备只完成了一部分的情况。 |
| `Restore` | 刷新属于当前恢复实例的资源，再解除限制。同一份快照每次独立恢复都要执行。 |

SDK 串行运行业务回调。准备过程中收到结束事件时，回调应响应 context 取消并收束派生的工作，以便安全处理部分准备。轮次 ID 只关联本实例内的消息，多个克隆可能共享同一 ID。EOF、进程内定时器和快照离线时长均不能解除停写。必需的结束动作失败会阻止相应操作报告成功。回调应有界、可重复，且能在 Host exec、MUX 和转发尚未开放时完成。

本地钩子预算从 outer 收到对应请求时开始。捕获准备和原机 attach 各最多 3 秒，恢复实例的结束动作最多 5 秒，之前的排空或解冻会消耗这段预算。Host 配置的更短超时仍然生效。准备成功后，订阅可跨任意快照保存时长保持空闲。每次恢复从新请求重新计时。

## 配置 systemd 捕获准备

在应用镜像中安装并启用下列服务。运行时提供的 `sandbox-quiesce.target` 不接入启动链，每轮捕获都会 restart。

```ini
[Unit]
Description=Flush application buffers before sandbox capture
Before=sandbox-quiesce.target
PartOf=sandbox-quiesce.target

[Service]
Type=oneshot
ExecStart=/usr/local/libexec/flush-application
TimeoutStartSec=1s
RemainAfterExit=yes

[Install]
RequiredBy=sandbox-quiesce.target
```

`RequiredBy=` 配合 `Before=` 使必需 helper 失败时本轮捕获失败。可选 helper 使用 `WantedBy=` 配合 `Before=`，允许失败但仍等待完成。helper 的全部准备操作都必须在前台结束，manager job 须在 Guest 准备预算内完成。失败事务中剩余的工作也要收束后才能恢复原机。需要保持停写直到收到结束指令的组件使用订阅。

如果运行时已经向 systemd 发送任务请求，应用在此期间拒绝捕获，运行时仍会在本轮准备截止时间内等待任务清单。确认提交的任务已收束、应用已解除停写后，原机才能恢复。事务回执丢失导致结果无法确认时，恢复仍会失败。

## Guest 本地协议

Linux abstract 地址 `@sandbox.lifecycle.v1` 使用 Unix `SOCK_SEQPACKET`，内核地址首字节为 NUL。每条记录为单个 UTF-8 JSON 对象，上限 4096 字节。服务端在 accept 时读取 `SO_PEERCRED`，每个客户端报文还会核验内核提供的发送者凭据。应用报文中的角色或 PID 不参与授权。

1. 客户端发送 `{"type":"subscribe"}`，收到随机的 `challenge.nonce` 后回复 `{"type":"confirm","nonce":"…"}`，等待 `{"type":"subscribed"}`。捕获与新订阅并发时，客户端可能收到 `busy`。
2. 服务端发送 `{"type":"quiesce","id":"…"}`。客户端完成准备后回复 `{"type":"quiesced","id":"…"}`，保留连接。只声明、尚未订阅的进程不加入本轮。已订阅的存活进程断开连接，不能静默从必需集合剔除。
3. 解冻后服务端发送同一 ID 的 `resume` 或 `restore`。客户端回复 `{"type":"ready","id":"…","event":"resume"}` 或对应的 restore 回执。失败示例为 `{"type":"error","id":"…","event":"quiesce","message":"…"}`。已订阅实例重连时重新认证。上次回执丢失时，重复结束事件应可安全处理。

上述报文仅在 Guest 内传递。Host 捕获仍等待公开的 `quiesced` 和 EOF，attach/restore 仍先确认成功再开放 MUX。已有 `restore_signal` 和 `sandbox-restore.target` 在真正的内存恢复时执行。详见 [Guest ABI](guest-abi_zh.md#quiesce)。
