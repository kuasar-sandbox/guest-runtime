[English](vmlinux.md) | [简体中文](vmlinux_zh.md)

# Guest 内核：能力、启动与发行身份

本篇定义选定 Guest 内核的能力、配置决策、架构/启动 ABI 和交付身份。[构建](build_zh.md)定义源选择与生产步骤，[使用 guest-runtime](using-guest-runtime_zh.md)提供已安装产物的检查和消费流程。编译成功本身不是 Guest 行为证据。

平台为每个 sandbox 提供一份**最小化、固定版本**的 Linux 内核镜像
(`bin/<arch>/vmlinux`).本文档定义这份镜像的构建方式、启用/禁用的功能集合,
以及这些选择对启动、设备、资源控制和 Guest 安全边界的影响.

vmlinux 是平台资产,**不**向租户提供通用内核版本/配置接口。冷启动需要不同 kernel 时,
可通过 `boot.kernel: file://...` 选择自带 vmlinux,仍由同一内核路径入口传给
Cloud Hypervisor。必须用选定的 sandboxer/runtime/VMM 组合验证自带内核的启动协议、
必需设备、Guest ABI 与快照兼容性;平台不保证任意自带内核的功能或兼容性。

## 概述

### 设计目标

| 目标 | 实现方式 |
|---|---|
| 镜像小、启动快 | 稀疏平台 defconfig 显式保留所需子系统,由 Kbuild 解析;HZ=100;最小控制台配置 |
| 版本与 ABI 可检查 | 固定 upstream 版本、LOCALVERSION、config fragments 和平台补丁;发布时校验精确资产 |
| 单 VM = 单 app 模型 | 关闭 user/net/uts/ipc/time namespace、in-guest userfaultfd(完整 nested 容器运行时非目标,[当前最小配置的禁用项](#当前最小配置的禁用项)) |
| host 控制 guest 内存 | 启用 virtio-balloon(host-driven inflate via vm.resize);virtio-mem 驱动保留作扩展点 |
| Runtime 根与应用磁盘 | Runtime 根：virtio-pmem + DAX + 只读 EROFS；应用根盘/数据盘：可写 ext4 single 或 EROFS + ext4 overlay |
| 沙箱内资源隔离 + 存储挂载 | cgroup v2 freezer + cpu/memory/io/pids 控制器(由 launch.cgroup_control 选择应用侧委派,[cgroup v2:freezer + cpu/memory/io/pids 控制器](#cgroup-v2freezer--cpumemoryiopids-控制器));NFS 客户端 v3/v4 + FUSE(s3fs)挂载([关键启用项](#关键启用项)) |

### 内核版本

- 上游:`linux-6.1.169` (LTS),源 `cdn.kernel.org`
- 编译器:host gcc(原生)/ `${CROSS_PREFIX}gcc`(交叉)
- 优化:`CC_OPTIMIZE_FOR_SIZE=y`(-Os),不为 sandbox 启动场景做 -O2
- LOCALVERSION:`-sandbox`(让 `uname -r` 在所有 sandbox 上一致,辅助调试)

### 输出

```
bin/x86_64/vmlinux        ELF 内核,PVH 启动协议,按大小优化且不含 debug-info
bin/aarch64/vmlinux       带 PE/EFI header 的 Linux Image；CH 使用 FDT 直接启动
```

文件名两 arch 都叫 `vmlinux`,内部格式按 arch 不同。cloud-hypervisor 自动检测
格式选择所支持的启动路径——sandbox-ctl 上层使用相同内核路径接口。应测量实际构建或
发布文件的大小;本文不设普遍镜像大小或启动耗时结果。

本仓通过 `main` 上受信任的 `Vmlinux Release` workflow 从调度器钉住的源码分支
和精确 SHA 独立发布 `vmlinux-vX.Y.Z`,制品名为
`vmlinux-<arch>-vX.Y.Z.tar.gz`。该版本线与 `runtime-vX.Y.Z` 独立,
两者版本号不要求一致;平台聚合版本显式选择各自版本。这里 `<arch>` 为所选发布版声明的 `x86_64` 或 `aarch64`。
应核对该版本的实际资产大小、摘要和包的目标架构。历史版本保留原有架构集合；消费不要求旧验收记录。

两个架构新生成的 Stable 和 Preview kernel 包均包含这一对文件：

```text
bin/vmlinux
bin/vmlinux.sha256
```

打包时根据最终暂存的原始 kernel 生成 `vmlinux.sha256`，不使用压缩包摘要，也不复制
构建输入旁可能过期的 checksum。sidecar 权限为 0644，内容严格为
`<64 个小写十六进制字符>  vmlinux`，末尾带 LF 换行。各压缩包使用 GitHub 原生资产大小和摘要校验，
不替代这一内核身份文件。解包后可执行
`(cd bin && sha256sum --check vmlinux.sha256)` 校验文件对。

验包流程重新计算原始 kernel 的摘要，并校验包内存在的 sidecar；仍接受没有 sidecar
的历史包，但新生成的包一定携带它。Sandboxer 可以直接使用安装后的 sidecar 作为可信
部署元数据，避免 Runtime 启动时重新扫描 kernel。部署时必须一起安装和保留 kernel
与 sidecar，并在启动期间保持绑定稳定；sidecar 不是签名或运行时证明。该打包步骤
不改变单独执行 `make vmlinux` 的构建输出。

冷启动使用目标 kernel 的有效 sidecar；缺少 sidecar 时，对该原始 kernel 计算一次哈希。
从来源派生的冷启动在新 C0 中记录目标 boot 身份，不要求匹配 E 的旧 kernel 身份。
内存恢复则继续执行 S 已捕获的 kernel。兼容接收旧 host `boot.kernel` 字段但忽略它：
无需外部 kernel 文件、sidecar 或重新计算 kernel 哈希，并保留原 S/E/C0 身份。
外部 runtime PMEM backing 仍需要兼容的本地绑定。
消费契约见[启动身份](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/runtime_zh.md#runtime-sdk)
与[恢复](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/runtime_zh.md#restore)；
验包校验不是恢复时的 kernel 检查。

## 配置体系

defconfig 由 `native-deps/deps/vmlinux/` 中的**两段拼接**:

```
sandbox-common.config           跨 arch 通用(子系统启用、基础数据结构、virtio)
+ sandbox-x86_64.config         用于 x86_64 目标
  或 sandbox-arm64.config      用于 aarch64 目标(KERNEL_ARCH=arm64)
= sandbox_defconfig             给 kbuild 的最终输入
```

脚本实际执行 `sandbox_defconfig` 和 `olddefconfig`,没有执行 `allnoconfig` 目标。
应检查包含 Kconfig 默认值与依赖闭包的最终 `.config`,不能假定所有未写出的符号都已关闭。

### 关键启用项

子系统 / 设备驱动:

```
PCI=y, PCI_MSI=y                CH 呈现 virtio-pci 设备;MSI-X 是
                                现代 virtio-pci 的中断路径,必须启用
NETDEVICES=y                    网络驱动伞;依赖缺失可使请求的 VIRTIO_NET 被静默移除
NET=y, INET=y                   网络与 AF_INET 支持;同时保留 AF_VSOCK/AF_NETLINK 的依赖
INET_DIAG=y, INET_TCP_DIAG=y,   真正内存恢复时诊断并释放符合条件的旧平台 TCP socket
INET_DIAG_DESTROY=y
VIRTIO=y, VIRTIO_PCI=y          virtio 总线
VIRTIO_BLK=y                    根盘/数据盘：single 为一个可写设备，
                                overlay 为只读 base 加可写 upper
VIRTIO_NET=y                    eth0(连到 host TAP)
VIRTIO_PMEM=y                   sandbox-runtime.bundle 通过 virtio-pmem 挂入
VIRTIO_VSOCKETS=y               sandbox-init ↔ sandbox-ctl 控制面
VIRTIO_BALLOON=y                host 内存回收(host 通过 vm.resize 推 inflate;
                                内核编译了 free-page reporting,但 CH balloon 配置不协商启用,见 free_page_reporting 未协商原因)
VIRTIO_MEM=y                    host 主动 unplug 内存块
LIBNVDIMM + ZONE_DEVICE +       virtio-pmem FS DAX 直接映射 host page cache;
FS_DAX                          最终配置在 olddefconfig 后强制校验
ARM64_PMEM=y(aarch64)           选入 PMEM 缓存维护 API 和 WB page mapping;
                                仅有 FS_DAX 不足以使 ARM 原始 PMEM 支持 DAX
EROFS_FS=y                      只读 runtime 根与应用 overlay base
EXT4_FS=y                       可写 single 磁盘与 overlay upper
OVERLAY_FS=y                    组装使用 overlay 布局的应用根盘/数据盘
TMPFS=y                         /tmp 等运行时挂载点
AUTOFS_FS=y                     预留数据盘 slot 的首次访问挂载
NETWORK_FILESYSTEMS=y           NFS 伞门;须保留依赖使 NFS_FS 在最终配置中生效
NFS_FS=y + NFS_V3 + NFS_V4(.1/.2) 沙箱挂载 NFS(SUNRPC/LOCKD 自动选入;KEYS=y
                                供 v4 idmap,DNS_RESOLVER=y 供 v4 referral)
FUSE_FS=y                       沙箱经 s3fs 挂载 S3(用户态 FUSE;/dev/fuse 由
                                devtmpfs 自动创建)。mount.nfs / s3fs 等用户态
                                工具在沙箱镜像内,内核只提供能力
```

两个架构都在 Guest 内启用 System V 共享内存、信号量和消息队列。构建脚本在
`olddefconfig` 后检查 `CONFIG_SYSVIPC=y` 和 `CONFIG_SYSVIPC_SYSCTL=y`。
嵌套 IPC 命名空间保持关闭。即使动态共享内存使用 POSIX 对象，PostgreSQL 初始化时
仍会调用 `shmget`。POSIX 共享内存对象还需要 Guest 运行时提供可写的 `/dev/shm`。

Runtime 的 pmem 启动根与应用根盘/数据盘不同。后者的 single/overlay 设备顺序及
挂载组装由 [Guest 根与磁盘契约](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/guest-abi_zh.md#base-and-root)定义。

TCP 诊断能力用于[平台网络恢复](network-restore_zh.md)。捕获的旧内核缺少 socket 销毁能力时仍可恢复，
清理失败记录日志且不致命。更换外部 Kernel 文件不会升级内存快照中的内核；采用新能力需要冷启动后重新捕获。

对随附 runtime，既要检查最终配置，也要检查 Guest 的实际挂载：
`/opt/sandbox-runtime` 必须是带 `dax=always` 的只读 EROFS。仅传入
`rootflags=dax=always` 不足以证明生效；EROFS 可能记录块设备不支持并回退。
内核配置变化必须经过现有输入跟踪目标重新构建，不能把旧发布内核当作
新配置的验证结果。

启动 / 时间 / 调度:

```
SMP=y, NR_CPUS=4                随附内核最多支持 4 个 vCPU。未启用 SMP 时,
                                NR_CPUS 可回到 1,无法提供所请求的多 vCPU 拓扑
X86_X2APIC=y(x86_64)            CH 以 MADT type 9 描述 vCPU;关闭时 guest 会忽略
                                全部表项并退化为单个 fallback boot CPU
HZ_100, NO_HZ_IDLE              低 tick 频率 + idle 时不 tick,密度场景关键
HIGH_RES_TIMERS                 hrtimer 子系统(应用 epoll/timerfd 依赖)
HW_RANDOM=y, RANDOM_TRUST_CPU=y 信任可用的 CPU 熵来源,减少对较慢启动熵收集的依赖;
                                实际耗时须测量
RTC_CLASS=y, RTC_HCTOSYS=y      启动时钟同步
PARAVIRT=y, KVM_GUEST=y         (x86_64) PV 优化:tlb shootdown / spinlock
```

应用隔离使用 PID、mount 和 cgroup namespace:

```
NAMESPACES=y, PID_NS=y          sandbox-init 建立 PID/mount 隔离,使主应用看到自己 PID=1
CGROUPS=y                       应用 cgroup namespace 以真实 /app 为根(cgroup v2 控制)
# UTS_NS, TIME_NS, IPC_NS,       1-VM = 1-app preset 未启用这些额外嵌套隔离
# USER_NS, NET_NS not set
```

cgroup(v2 freezer 核心 + cpu/memory/io/pids 控制器):

```
CGROUPS=y                       cgroup v2 层级。v2 freezer 属核心(无独立
                                Kconfig):sandbox-init 在 quiesce 前原子冻结
                                应用进程树、restore 环境就绪后解冻,消除
                                resume-vs-env-init 竞态(机制见
                                sandboxer/docs/guest-abi_zh.md#quiesce;详见 cgroup v2 控制)
MEMCG=y                         memory.{high,max,min,low}
CGROUP_SCHED + FAIR_GROUP_SCHED cpu.weight(+ CFS_BANDWIDTH 给 cpu.max)
BLK_CGROUP + BLK_CGROUP_IOCOST  io.weight(io.cost 模型;+ BLK_DEV_THROTTLING
                                给 io.max)
CGROUP_PIDS=y                   pids.max
                                launch.cgroup_control=true 时,sandbox-init 向空的
                                真实 /app 委派可用控制器,受管理应用在 /app/init 启动,
                                用户子 cgroup 全部留在 /app 内。host cgroup + balloon
                                仍框定整台 VM(cgroup v2 控制)
# CGROUP_FREEZER(v1 旧冻结器)/ RT_GROUP_SCHED / CPUSETS / CGROUP_DEVICE /
# CGROUP_PERF / CGROUP_BPF / CGROUP_HUGETLB / CGROUP_MISC / NET_CLS /
# NET_PRIO not set —— 未用
```

### 当前最小配置的禁用项

当前平台 preset 没有启用以下随机化或 hardening 选项.这是发布内核的配置事实和
显式安全取舍,不是模板父层共享或快照恢复成立的前提:

```
# RANDOMIZE_BASE not set         当前 preset 未启用 KASLR
# RANDOMIZE_MEMORY not set       当前 x86_64 preset 未启用内核物理映射随机偏移
# SLAB_FREELIST_RANDOM not set   当前 preset 未启用 freelist 随机化
# SLAB_FREELIST_HARDENED not set 当前 preset 未启用 freelist hardening
# SHUFFLE_PAGE_ALLOCATOR not set 当前 preset 未启用 page allocator shuffle
```

这些随机化和 hardening 能力可以增加 Guest kernel 的纵深防御.生产部署必须按威胁模型评估该 preset;
需要不同 hardening、审计或 Guest 功能时,通过 `boot.kernel: file://...` 使用经过验证的
自带内核.快照复用依赖显式父层关系,不以关闭这些机制换取跨虚机内存去重.

仓库的 `scripts/guest-inspect.py` 假设当前非随机化 x86_64 Guest 布局，包括固定的
`KERNEL_IMAGE_BASE`/`PAGE_OFFSET` 与物理 PCI hole。必须关闭 `CONFIG_RANDOMIZE_BASE`
和 `CONFIG_RANDOMIZE_MEMORY`，但仅关闭这两项并不保证其他架构或内存布局兼容。
发生重定位、布局不同或非 x86_64 的内核都需要适配 inspector。这些是调试工具约束，
不是快照恢复约束。

当前 preset 还关闭 `CONFIG_SLUB_CPU_PARTIAL`.该选项控制 per-CPU partial slab,
属于分配性能与内存占用的权衡,不作为安全 hardening 能力描述.

不需要的子系统(直接砍 + 减小镜像):

```
# MODULES not set                 平台 kernel 单一 vmlinux,无可加载模块
# SOUND / DRM / FB / INPUT / HID  无显示音频
# USB_SUPPORT / I2C / SPI / GPIO  无外设
# WATCHDOG / THERMAL / CPU_FREQ   host 管;guest 看到 fixed-spec
# SCSI / ATA / NVME / LOOP        块设备只走 virtio-blk
# MD / BCACHE                     软 RAID / 缓存层
# BTRFS / F2FS / XFS / CIFS /    本地只用 EROFS + ext4 + tmpfs + overlayfs;
# VFAT / NTFS / AUTOFS4          网络/对象挂载用 NFS + FUSE(已开,见 关键启用功能)
# HUGETLBFS                       Guest HugeTLBFS 不属于当前 4 KiB preset
# BRIDGE / VLAN / BONDING / TUN   guest 内不需要二层桥接
# VETH / VXLAN / GENEVE / WLAN
# IP_PNP                          网络由 sandbox-init netlink 配置,
                                  不走内核 cmdline ip=... 的 DHCP/BOOTP 路径
# BPF_JIT not set                 BPF_SYSCALL=y 但当前 Guest workload 不要求 JIT;
                                  需要 JIT 的应用使用自带 kernel
```

平台 ABI 边界(关闭 = guest app 看不到这些功能):

```
# USERFAULTFD not set             CH 对 Host RAM 映射注册 userfaultfd；
                                  sandbox-ctl 通过交接的 fd 处理缺页。
                                  Guest 调用 userfaultfd() 返回 ENOSYS
# UTS_NS / TIME_NS / IPC_NS /     1-VM = 1-app 模型不需要 nested 隔离
# USER_NS / NET_NS not set
NUMA not set                      关闭 Guest NUMA 支持;不能据此推导内核只有一个 memory zone
```

调试 / 跟踪重型设施关闭。实际镜像大小变化依赖具体构建,不作为发布保证:

```
# DEBUG_INFO / FTRACE / KASAN / UBSAN / KMSAN / KFENCE / DEBUG_FS
# PROFILING / DEBUG_OBJECTS / DEBUG_KMEMLEAK / PROVE_LOCKING
# RUNTIME_TESTING_MENU / KGDB
DEBUG_INFO_NONE=y                 显式无 debug-info(默认即此,固化避免回归)
LOG_BUF_SHIFT=14                  printk ring 的基础 shift;SMP 部分还由
                                  LOG_CPU_MAX_BUF_SHIFT=12 控制
```

例外是一组轻量诊断探测器,当前启用,在 config 中显式标注为临时诊断项
(全部 print-only,不设任何 `*_PANIC`):

```
DEBUG_KERNEL=y                    诊断项的 Kconfig 伞(hung-task 等依赖)
DETECT_HUNG_TASK=y                D 状态卡死打印(timeout 20 s,含锁/IO 等待栈)
LOCKUP_DETECTOR=y                 CPU 困于内核态探测(+SOFTLOCKUP_DETECTOR)
WQ_WATCHDOG=y                     workqueue 停转探测
PSI=y                             内存 / IO 压力量化
MAGIC_SYSRQ=y                     按需 sysrq-t/-w/-m
```

当前未启用的审计 / 安全框架:

```
# AUDIT not set                   当前发布内核不提供 Guest audit 子系统
# SECURITY not set                LSM 框架(SELinux / AppArmor 等)
# INTEGRITY not set               IMA / EVM
# HARDENED_USERCOPY not set       未启用 userspace 拷贝边界 hardening
# FORTIFY_SOURCE not set          未启用内核 fortify checks
```

## 架构差异

### 启动协议

| 项 | x86_64 | aarch64 |
|---|---|---|
| 镜像格式 | 含 PVH entry note 的 ELF | 带 PE/EFI header 支持的 Linux Image |
| 启动入口 | PVH（`PARAVIRT=y` + `XEN_PVH=y` + `PVH=y`） | CH PE loader 直接进入 Linux Image；X0 指向 FDT |
| BIOS / 固件 | 无；CH 使用 ELF PVH entry | 当前选择的直接内核路径不使用固件，CH 不进入 EFI stub |
| 启动结构 | `%rbx` 指向 `hvm_start_info`，含 PVH memory map、cmdline 和 ACPI RSDP 引用 | 描述内存、CPU、cmdline 和设备的 FDT |
| SMP 副 CPU 拉起 | APIC INIT-SIPI | PSCI(`ARM_PSCI=y`),不用 x86 INIT-SIPI |
| 内核镜像 subpath | `vmlinux` | `arch/arm64/boot/Image` |
| make target | `vmlinux` | `Image` |

这是选定的 Cloud Hypervisor v51.1 直接内核启动路径。x86 zero page 属于独立的 bzImage
路径，不属于 PVH。arm64 fragment 仍启用 `EFI=y`、`EFI_STUB=y` 和 `ACPI=y`，CH 也构造
ACPI 表，但这不代表当前 Image/FDT 启动调用 EFI stub 或使用 UEFI memory map。
固件启动是另一条 VMM 路径。参见固定版本的
[PVH 初始化](https://github.com/cloud-hypervisor/cloud-hypervisor/blob/v51.1/arch/src/x86_64/mod.rs#L1079-L1178)、
[ARM Image 加载](https://github.com/cloud-hypervisor/cloud-hypervisor/blob/v51.1/vmm/src/vm.rs#L1428-L1441)、
[FDT 构造](https://github.com/cloud-hypervisor/cloud-hypervisor/blob/v51.1/arch/src/aarch64/mod.rs#L138-L157)
和 [ARM 入口寄存器](https://github.com/cloud-hypervisor/cloud-hypervisor/blob/v51.1/hypervisor/src/kvm/mod.rs#L2234-L2265)。

PVH 跳过 BIOS/PXE。启动耗时必须用精确内核、VMM、硬件、workload 与计时边界测量；
配置本身不能证明 50 ms、80 ms 或亚百毫秒的启动保证。

### 中断控制器

| 项 | x86_64 | aarch64 |
|---|---|---|
| 控制器 | APIC + IO-APIC + MSI-X | GICv3 + ITS |
| Kconfig | `PCI_MSI=y`(隐含 APIC) | `ARM_GIC_V3=y` + `ARM_GIC_V3_ITS=y` |
| virtio-pci 中断路径 | MSI-X | ITS |

### 串口 / 控制台

| 项 | x86_64 | aarch64 |
|---|---|---|
| UART 驱动 | 无(8250 不编入) | PL011 AMBA UART(MMIO) |
| virtio-console(hvc) | `VIRTIO_CONSOLE=y` | `VIRTIO_CONSOLE=y` |
| Kconfig | — | `ARM_AMBA=y` + `SERIAL_AMBA_PL011(_CONSOLE)=y` |

**运行时控制台**:默认 CH 命令使用 `--console tty --serial off`,内核 cmdline 注入
`console=hvc0`——两架构的内核 dmesg 都走 virtio-console(hvc0)。部署还可通过
sandbox-ctl 选择 journald 或文件等控制台目的地,Guest hvc0 接口不变。x86_64 内核
不编任何 UART 驱动；aarch64 编入 PL011 支持，启用 serial 时可用于启动早期与调试。
默认 `--serial off` 不实例化该 UART。应用的 stdin/stdout/stderr 不走任何 console 设备（走 vsock，见
[应用标准流](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/guest-abi_zh.md#stdio) / [MUX 协议](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/guest-abi_zh.md#mux-wire))。

### RTC

x86_64 用 CH 提供的 CMOS RTC(`RTC_DRV_CMOS=y`),aarch64 用 PL031(MMIO,
`RTC_DRV_PL031=y`)——arm64 没有 PC 兼容 CMOS 的概念。

### 页大小

arm64 内核配置可以使用 4 KiB / 16 KiB / 64 KiB。**随附的平台 preset 显式选择
4 KiB**。Host userfaultfd 作用于 host 内存;当前 host handler 与工件路径使用 4 KiB
单位。不能仅凭内核构建成功推导其他 Guest 页大小的兼容性。16 KiB/64 KiB 自带 Guest
内核不属于此 preset,必须与所选 host、VMM、快照路径一起进行端到端验证:

```
CONFIG_ARM64_4K_PAGES=y           显式锁 4 KiB
# CONFIG_ARM64_16K_PAGES not set
# CONFIG_ARM64_64K_PAGES not set
```

x86_64 基础页大小固定 4 KiB，没有类似选择。
Guest 页选择与 Host 原生页大小是不同约束。当前 external-RAM CH 补丁系列在初始化时
也要求 4 KiB Host 页；选择此 Guest preset 不能证明 16/64 KiB Host 可用。
参见 [VMM 启用契约](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/vmm_zh.md#activation)。

### PCI 拓扑

| 项 | x86_64 | aarch64 |
|---|---|---|
| host bridge 发现 | MMCONFIG / MCFG ACPI 表 | 当前 direct-Image 启动路径通过 FDT 描述 generic ECAM |
| Kconfig | `PCI_MMCONFIG=y` | `PCI_HOST_GENERIC=y` + `PCI_ECAM=y` |

## 关键决策

<a id="disk-slot-kernel"></a>
### 预留盘位对 Guest 内核的要求

初始为空的盘位需要 Guest 提供 autofs（平台内核启用 `CONFIG_AUTOFS_FS=y`），才能在首次访问时挂载。
Guest 缺少 autofs 时，Host 会拒绝声明了盘位的启动请求。
固定容量盘位从启动起就有确定的容量，绑定等大磁盘后即可挂载。动态盘位（`slot: {}`）初始容量为零。
Guest 收到并处理容量变更通知后，即可按新容量挂载。

当 VMM 不发送容量变更通知时，平台内核的
[virtio-blk 补丁](https://github.com/kuasar-sandbox/guest-runtime/blob/51a5aff9c875e0a7fc0a9efec8147cf729a6b84e/native-deps/deps/linux-patches/0002-virtio_blk-recheck-empty-media-capacity-on-open.patch)
让 Guest 在首次访问时读取新容量。若旧版或自带内核缺少这一能力，Host 绑定仍可成功，
但 Guest 看到的容量保持为零，后续访问挂载目录仍会失败。

### 为什么默认关 USERFAULTFD

`userfaultfd` 是平台 host 端的能力：Cloud Hypervisor 为自身地址空间中的 Guest RAM
backing memfd 映射创建并注册 uffd，再通过 `SCM_RIGHTS` 将描述符交给 sandbox-ctl 处理缺页。当前平台 workload 不需要在 **Guest 内**
调用 `userfaultfd()`,因此最小 preset 不暴露该 API.

需要在 guest 内做用户态 uffd 的应用(罕见——多是数据库自己管 page cache 的
场景)走"自带 vmlinux"路径。

### cgroup v2:freezer + cpu/memory/io/pids 控制器

`CONFIG_CGROUPS=y` 提供 cgroup v2 层级,平台使用两类能力。

**freezer(核心,无独立 Kconfig)**:快照 quiesce 前,sandbox-init 必须冻结完整应用子树并确认
`cgroup.events:frozen 1`;restore 的墙钟等环境初始化完成后再解冻。否则 `/vm.resume`
可能先于 Guest 处理 `restore` 而解冻 vCPU,使应用在旧墙钟或尚未重连的 MUX 上抢跑。
机制见 [Guest quiesce](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/guest-abi_zh.md#quiesce)。v2 freezer(`cgroup.freeze`,Linux ≥5.2)
属于 CONFIG_CGROUPS 核心;CGROUP_FREEZER 是不需要的 v1 旧冻结器。

**资源控制器**:MEMCG、CGROUP_SCHED+FAIR_GROUP_SCHED+CFS_BANDWIDTH、
BLK_CGROUP+BLK_CGROUP_IOCOST+BLK_DEV_THROTTLING、CGROUP_PIDS 提供 Guest
`cpu.weight`、`cpu.max`、`memory.{high,max,min,low}`、`io.weight`、`io.max`、`pids.max`。
启用应用委派后,envd 等 E2B 应用可为 ptys/socats/user 工作负载建立子 cgroup。未编入的
控制器不会提供对应接口文件;仅编入也不够,还须在 `cgroup.subtree_control` 中启用,
后代 cgroup 才能获得接口。

应用 cgroup namespace、`/app` 冻结域、委派和进程/FD 生命周期完整定义在 [Guest ABI](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/guest-abi_zh.md#application-cgroups)中。内核必须提供所要求的控制器与 namespace；开启 `launch.cgroup_control` 时，ABI 要求严格启用并校验 advertised controller，不能把缺失能力静默视为成功。

Guest 控制器是在 **VM 预算内进一步细分**,不替代 host 权威。Host cgroup v2 限制
CH 进程,balloon 控制 Guest 可用内存。Guest 子 cgroup 的 `memory.max=max` 表示没有
额外子组上限,不代表 Guest Capacity 耗尽时不会 OOM,也不保证 host `deflate_on_oom`
先发生。必须把 Guest 应用完成情况与 Guest 内存压力同 host cgroup OOM 计数分开验证。

完整 nested 容器运行时(podman / Docker-in-Docker)仍非支持目标;它们需要本 preset
关闭的 user_ns、net_ns 等额外 namespace([当前最小配置的禁用项](#当前最小配置的禁用项)),工作流也不同于平台的短生命周期和快照模型。

### 为什么 IP_PNP 关闭

内核 `ip=...` cmdline 路径执行 DHCP/BOOTP 自动配网。沙箱已经通过 vsock launch
协议从 sandbox-ctl 获得显式网络配置,由 sandbox-init 以 raw netlink 应用,因此 preset
关闭重复的内核自动配网路径。启动时间与镜像大小的影响必须按精确构建测量,不能把历史
估算当作普遍节省量。

### 为什么 NR_CPUS=4

随附内核设置 NR_CPUS=4,使 CPU mask 和 per-CPU 数据结构针对最多 4 个 vCPU。
更大的 NR_CPUS 可能增加小 Guest 不使用的结构与固定内存占用。

这是**内核 preset 限制**,不是把 `resources.capacity.cpu` 限定为 1/2/4 三档的平台 API
规则。当前 sandbox 配置校验 CPU 数量为正,没有这组三值枚举。请求 Capacity 仍须由
选定内核和 VMM 支持;配置被 parser 接受并不证明随附的 4-CPU 内核能运行它。
Capacity 与资源语义见 [资源模型](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/resources_zh.md#memory-terms)。

### 为什么不启用 free_page_reporting,以及 VIRTIO_MEM 的角色

`virtio-balloon free_page_reporting` 使 Guest 在 reclaim 期间持续向 host 报告空闲页。
CH 的 `release_memory_range` 可对映射执行 `madvise(MADV_DONTNEED)`。在平台统一
memfd / 外部 uffd 路径中,失效会经 mmu_notifier 传播到 KVM 映射。平台此前记录的故障
表现包括重复失效/IPI 活动、Guest vsock 饥饿及 host→guest ping 超时,因此平台的 CH
balloon 配置**不协商启用 free_page_reporting**;这不是对所有配置的耗时或故障保证。

必须区分编译与运行协商:内核 fragment 实际包含 CONFIG_VIRTIO_BALLOON=y、
CONFIG_VIRTIO_BALLOON_FREE_PAGE_REPORTING=y、CONFIG_PAGE_REPORTING=y。
编译了能力不代表 host 在运行时 advertise/启用它。

内核提供能力而非节点资源策略。`mem_report` 与 Guest 报告字段由 [Guest ABI](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/guest-abi_zh.md)定义；target/current、增长收缩、reservation 释放及 fresh-report 条件由 [sandboxer 资源闭环](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/resources_zh.md#balloon-controller)定义；稀疏范围 release 由 [VMM 补丁](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/vmm_zh.md#patch-0004)定义。`/proc/meminfo` 的 `Balloon:` 不是该 Guest ABI 的来源，当前值取自 CH `memory_actual_size`，不能从 Guest MemTotal 反推 Capacity。

`VIRTIO_MEM=y` 保留为 host 主动请求 Guest 内存块 unplug 的扩展点。其较粗、较少
的事件可用于另外设计的内存热插拔/NUMA 场景。当前固定 Capacity Budget 模型拒绝
memory hotplug,不使用 virtio-mem。保留驱动本身不能启用新设计;还须有相应 host
支持并完成端到端验证。

### 内存压力下的 balloon 行为

在应用平台 [balloon 补丁](../native-deps/deps/linux-patches/0001-virtio_balloon-batch-order-0-allocation-and-enqueue.patch)
的 Linux 6.1.169 上，Guest 为每个充气请求批量分配普通 order-0 页，暂存到私有列表。
在 balloon 锁内生成 PFN、完成已分配页的记账并将列表入链，再通知 Host。
原有 PFN 数组最多容纳 256 个 4 KiB PFN（对应 1 MiB Guest 内存），
这也限制了单次关中断入链的 native 页数。大小更新 worker 等待请求 ACK 后发布
actual，下次执行时重新读取目标。充气时无法分配页会结束
当前批次,大小更新 worker 随后重试尚未完成的 host target。协商启用
`deflate_on_oom` 时,上游 OOM notifier 可以释放 balloon 页。驱动不会把一次
暂时的分配失败转换成永久的 balloon 大小上限。

Host 资源控制负责请求的 target、Budget 和 reservation 记账。CH 的
`memory_actual_size` 提供当前 Guest Budget(有效内存大小);实际 balloon 大小为
`Capacity - memory_actual_size`。target/current 不一致本身不能证明内存存在一个
可持续上限。当前 grow、shrink 与压力反馈规则见 [为什么不启用 free_page_reporting,以及 VIRTIO_MEM 的角色](#为什么不启用-free_page_reporting以及-virtio_mem-的角色) 和
[sandboxer balloon 控制器](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/resources_zh.md#balloon-controller)。

Balloon 压力与恢复须使用配套的 host 控制器和真实 MicroVM 工作负载验证,覆盖启动
及快照/恢复路径。内核编译成功或上游 OOM 放气都不能保证任意 Guest 工作负载
无 OOM 地完成。

## 验证

构建后基本 sanity:

```bash
file bin/x86_64/vmlinux
# bin/x86_64/vmlinux: ELF 64-bit LSB executable, x86-64, ...

file bin/aarch64/vmlinux
# bin/aarch64/vmlinux: PE32+ executable (EFI application) Aarch64, ...

# 运行时验证(在 sandbox 内,通过 sandbox-init 早期日志)
# uname -r 应为 6.1.169-sandbox
# /proc/version 不含 build host hostname / username
# /proc/config.gz 不存在(IKCONFIG 关闭)
```

`release-vmlinux.yml` 的可信入口验证**精确选定的源码分支 SHA** 的构建、native dependency
工具和发布包;该 SHA 可来自 main 或受支持的维护分支。该工作流本身不启动 vmlinux.因此组件 Release 成功不能单独作为 Guest
行为验证.进入聚合版本前还需要保留对应精确源码组合的 平台集成测试结果;
聚合版本还需要使用已发布资产运行完整真实 MicroVM E2E,覆盖启动协议、
必需设备、文件系统、网络、Balloon、Cgroup 和 snapshot/restore 路径。
Stable 与 Preview 聚合均使用 exact-asset 集成测试门禁。

配置 review 使用 `make olddefconfig` diff 检查 silent Kconfig 变化;不要以跨实例
RAM 字节相同比例作为发布门禁.

## 维护

- 升级 kernel 主版本(6.1 → 6.x):review `sandbox-common.config` 的功能、安全和
  调试选项，检查 `olddefconfig` 的 silent regression。先保存旧源码树、提交和未提交工作，
  为新内核导入选择新的 `LINUX_BUILD_SRC` 与 `LINUX_BUILD_OUT` 路径；
  `linux-fetch` 遇到已有 baseline tag 的树会跳过，并不会升级它。若
  `deps/linux-patches/*.patch` 中有补丁，将保存的工作 rebase/重新应用到新 baseline，
  再使用同一组选定路径执行 `linux-patches-format` 回写。使用配套 host 源码
  重新验证 balloon 压力与恢复([内存压力下的 balloon 行为](#内存压力下的-balloon-行为))
- 升级架构 fragment:review CH 对该 arch 的设备模型是否有新依赖(例如
  GICv4 / 新 RTC 驱动)
- 不上游化 defconfig:本配置选择跟通用 server distro 取向偏离明显
  (关闭 userfaultfd、裁剪 namespace、cgroup 只留 freezer + sandbox 必需的
  cpu/memory/io/pids 控制器等),不寻求合并到 upstream

## 相关契约

- [sandboxer VMM 文档](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/vmm_zh.md) —— 平台 VMM 的启动协议、设备
  模型、patch 范围
- [Runtime bundle 契约](runtime-bundle_zh.md) —— 内核之上的 runtime 镜像打包与布局;
  [sandboxer Guest ABI 文档](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/guest-abi_zh.md) 负责 rootfs 组装、应用拉起与 Guest ABI
- [Sandbox YAML](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/configuration_zh.md#sandbox-yaml) 定义 `boot.kernel` 引用。自带 kernel 须满足本篇的内核能力、所选 Guest ABI 与 VMM 契约及 [验证要求](#验证)；[工件不兼容边界](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/artifacts_zh.md#compatibility) 另行说明被拒绝的 snapshot 格式。
- [Native 构建指南](../native-deps/README_zh.md) —— `make vmlinux` 工作流、patch 开发循环、
  交叉编译
- [快照与实例语义](https://github.com/kuasar-sandbox/kuasar-sandbox/blob/main/docs/concepts_zh.md#快照与实例语义) —— 模板父层与暂停/恢复的系统语义
