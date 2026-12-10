[English](lifecycle-hooks.md) | [简体中文](lifecycle-hooks_zh.md)

# Application lifecycle hooks

A snapshot can contain an application whose writes are paused and whose in-flight operations have drained. A subscriber controls that boundary in its own process. A foreground systemd helper can also perform bounded preparation before freeze. The two mechanisms may run concurrently.

## Subscribe from the primary or a plugin

```yaml
launch:
  exec: /usr/local/bin/writer
  lifecycle_hook: true
  plugin:
    - exec: /usr/local/bin/lease-agent
      lifecycle_hook: true
```

Each declaration authorizes that exact supervised process incarnation. The default is false. With no declarations the runtime opens no lifecycle socket. A shell wrapper must use `exec` to let its replacement program subscribe under the same PID. A child, an independent systemd service or a process running as the same user has no implicit access. A cold derivation from E inherits an omitted primary field, explicit false clears it, and a supplied plugin list replaces the entire list. A memory restore continues the captured policy and runtime.

Go applications import `github.com/kuasar-sandbox/guest-runtime/pkg/lifecyclehook`. Call `Subscribe(ctx, handler)` from the declared process before enabling work that requires the capture barrier. A successful return confirms registration. Preserve a quiesce that races startup. Keep the subscription context alive while serving and observe `sub.Wait()` for termination. See the [compilable application example](../pkg/lifecyclehook/example_test.go).

| Callback | Application action before returning success |
| --- | --- |
| `Quiesce` | Block new writes and drain in-flight work. Flush application-owned buffers as needed. Keep the fence after returning. |
| `Resume` | Release this round's fence on the original VM, including after a partially completed or failed capture. |
| `Restore` | Refresh resources that must belong to this particular restored instance, then release its fence. Multiple restores of one snapshot each run this operation. |

The SDK serializes callbacks. A release can arrive while preparation is still running. Respond to context cancellation, stop and join work started by the handler, and allow cleanup after partial preparation. A round ID correlates packets within an instance. Independent clones can have the same ID. An EOF, process-local timer or time spent in storage does not release the application fence. Required release errors keep the operation from reporting success. Support bounded, repeatable callbacks that do not need Host exec, MUX or forwarding.

The local hook budget starts when outer reads the corresponding request. Preparation and source attach each have up to 3 seconds, and restored-instance release has up to 5 seconds. Earlier drain or thaw work consumes part of that time. A shorter Host timeout still applies. After successful preparation the subscription can remain idle across an arbitrarily long snapshot interval. Each release gets a fresh budget.

## Use a systemd preparation helper

Install the following service in the application image and enable it. The runtime supplies `sandbox-quiesce.target` outside the boot chain and restarts it on each capture.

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

Use `RequiredBy=` plus `Before=` when failure must fail capture. Use `WantedBy=` plus `Before=` when failure is optional but completion must be awaited. Keep all preparation work in the foreground. The manager job must finish within the Guest preparation budget. A failed transaction must settle its remaining work before the source may resume. Use the subscription if a component must hold a fence until an explicit release.

If an application rejects capture after the runtime has sent a systemd job request, the runtime still waits for the list of submitted jobs within the original preparation deadline. The source can resume once those jobs settle and the application confirms release. A lost transaction reply leaves the outcome unknown and prevents a successful resume.

## Guest-local protocol

The Linux abstract address `@sandbox.lifecycle.v1` uses Unix `SOCK_SEQPACKET` (a leading NUL in the kernel address). Each record contains one UTF-8 JSON object of at most 4096 bytes. The server checks `SO_PEERCRED` on accept and kernel-supplied sender credentials on each client packet. Roles and PIDs in application data confer no authority.

1. Client sends `{"type":"subscribe"}`. It echoes the server's fresh `challenge.nonce` as `{"type":"confirm","nonce":"…"}` and awaits `{"type":"subscribed"}`. A new subscriber that loses a race with capture may receive `busy`.
2. Server sends `{"type":"quiesce","id":"…"}`. Client replies `{"type":"quiesced","id":"…"}` after preparation, keeping the connection open. A declaration alone does not enroll a process. Loss of an enrolled live process's connection cannot silently reduce the wait set.
3. After thaw, server sends `resume` or `restore` with the same ID. Client returns `{"type":"ready","id":"…","event":"resume"}` or the corresponding restore reply. Report a failed event with `{"type":"error","id":"…","event":"quiesce","message":"…"}`. A reconnected enrolled instance authenticates again. A repeated release must be safe if its earlier receipt was lost.

These exchanges remain inside the guest. Host capture still waits for public `quiesced` and EOF. Attach and restore still require their public acknowledgments before MUX traffic. Existing `restore_signal` and `sandbox-restore.target` apply on true memory restore. See the [Guest ABI](guest-abi.md#quiesce).
