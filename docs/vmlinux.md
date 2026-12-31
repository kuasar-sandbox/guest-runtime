[English](vmlinux.md) | [简体中文](vmlinux_zh.md)

# Guest kernel: capabilities, boot and release identity

This guide owns the selected guest-kernel capabilities, configuration decisions, architecture/boot ABI and delivery identity. [Build](build.md) owns source selection and production steps; [Using guest-runtime](using-guest-runtime.md) shows installed-artifact checks and consumption. A successful compile alone is not guest-behavior evidence.

The platform supplies each sandbox with a **minimal, pinned-version** Linux kernel image (`bin/<arch>/vmlinux`). This document defines how that image is built, which features are enabled or disabled, and how those choices affect boot, devices, resource control and the guest security boundary.

Vmlinux is a platform artifact. Tenants do not receive a general kernel-version/configuration API. For cold startup, a deployment needing a different kernel can select its own vmlinux with `boot.kernel: file://...`; the same kernel-path mechanism passes it to Cloud Hypervisor. The custom kernel's boot protocol, required devices, guest ABI and snapshot compatibility must be validated with the selected sandboxer/runtime/VMM combination. The platform does not guarantee arbitrary custom-kernel functionality or compatibility.

## Overview

### Design goals

| Goal | Implementation |
|---|---|
| Small image and fast boot | Sparse platform defconfig with explicit required subsystems, resolved by Kbuild; HZ=100; a minimal console configuration |
| Inspectable version and ABI | Pin upstream version, LOCALVERSION, configuration fragments and platform patches; validate exact release assets |
| One VM = one application | Disable user/net/uts/ipc/time namespaces and in-guest userfaultfd; a complete nested container runtime is outside the supported target ([Features disabled by the current minimal configuration](#features-disabled-by-the-current-minimal-configuration)) |
| Host-controlled guest memory | Enable virtio-balloon for host-driven inflation through vm.resize; retain the virtio-mem driver as an extension point |
| Runtime root and application disks | Runtime root: virtio-pmem + DAX + read-only EROFS; application root/data disks: writable ext4 single or EROFS + ext4 overlay |
| In-sandbox resource isolation and storage mounts | cgroup v2 freezer plus cpu/memory/io/pids controllers; application delegation is selected by launch.cgroup_control ([cgroup v2: freezer and cpu/memory/io/pids controllers](#cgroup-v2-freezer-and-cpumemoryiopids-controllers)); NFS v3/v4 client and FUSE (s3fs) mounts ([Key enabled features](#key-enabled-features)) |

### Kernel version

- Upstream: `linux-6.1.169` (LTS), from `cdn.kernel.org`.
- Compiler: host gcc for native builds, or `${CROSS_PREFIX}gcc` for cross-builds.
- Optimization: `CC_OPTIMIZE_FOR_SIZE=y` (-Os), rather than -O2 for this boot-oriented preset.
- LOCALVERSION: `-sandbox`, making `uname -r` consistent for sandboxes using this pinned image and aiding diagnosis.

### Output

```text
bin/x86_64/vmlinux        ELF kernel, PVH boot protocol; size-optimized, without debug information
bin/aarch64/vmlinux       Linux Image with PE/EFI headers; CH direct boot with FDT
```

Both architectures use the filename `vmlinux`; the internal format differs by architecture. Cloud Hypervisor selects the matching supported boot path from the kernel format, while sandbox-ctl uses the same upper-level kernel-path interface. Measure the actual built/released file size; this document does not specify a universal image-size or boot-time result.

The trusted `Vmlinux Release` workflow on this repository's `main` independently publishes `vmlinux-vX.Y.Z` from the source branch and exact SHA pinned by the dispatcher. Its archive is `vmlinux-<arch>-vX.Y.Z.tar.gz`. This release line is independent of `runtime-vX.Y.Z`: their version numbers need not match, and the platform aggregate explicitly selects each. Here `<arch>` is `x86_64` or `aarch64` as declared by the selected release. Check that release's actual asset sizes/digests and the package's target architecture. Historical releases retain their original architecture sets; consumption does not require old acceptance records.

New Stable and Preview kernel packages include this pair for either architecture:

```text
bin/vmlinux
bin/vmlinux.sha256
```

Packaging generates `vmlinux.sha256` from the final staged raw kernel, not from
its compressed archive or a checksum beside the build input. The sidecar is a
mode-0644 file containing exactly `<64 lowercase hex digits>  vmlinux` followed
by LF. The release archives are checked using native GitHub asset sizes and digests;
those checks do not replace this per-kernel identity file. After extraction,
`(cd bin && sha256sum --check vmlinux.sha256)` verifies the pair.

The package validator recomputes the raw-kernel digest and checks any included
sidecar. It still accepts historical packages without a sidecar; newly produced
packages always include one. Sandboxer can consume the installed sidecar as
trusted deployment metadata instead of hashing the kernel during Runtime
startup. Install and retain kernel and sidecar together, with stable bindings
through startup; the sidecar is not a signature or runtime attestation. This
packaging step does not change the standalone `make vmlinux` build output.

Cold startup uses the target kernel's valid sidecar, or hashes that raw kernel
once when the sidecar is absent. A source-derived cold start records the target
boot identities in a new C0 rather than requiring E's old kernel identity.
Memory restore instead resumes the kernel already captured in S. A legacy host
`boot.kernel` field is accepted but ignored: no external kernel file, sidecar or
kernel rehash is required, and the original S/E/C0 identities are retained.
The external runtime PMEM backing still needs a compatible local binding.
See [startup identity](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/runtime.md#runtime-sdk)
and [restore](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/runtime.md#restore)
for the consumer contract; package validation is not a restore-time kernel check.

## Configuration system

The defconfig is assembled from **two fragments** in `native-deps/deps/vmlinux/`:

```text
sandbox-common.config          Architecture-neutral subsystems, base structures and virtio
+ sandbox-x86_64.config        For the x86_64 target
  OR sandbox-arm64.config     For the aarch64 target (KERNEL_ARCH=arm64)
= sandbox_defconfig            Final Kbuild input
```

The script runs `sandbox_defconfig` and `olddefconfig`; it does not run an `allnoconfig` target. Review the resolved `.config`, including Kconfig defaults and dependency closure, rather than assuming every omitted symbol is disabled.

### Key enabled features

Subsystems and device drivers:

```text
PCI=y, PCI_MSI=y                CH exposes virtio-pci devices; MSI-X is the modern
                                virtio-pci interrupt path and must be enabled.
NETDEVICES=y                    Network-driver umbrella; missing dependencies can
                                silently remove requested VIRTIO_NET.
NET=y, INET=y                   Networking and AF_INET support; retain the dependencies
                                needed by AF_VSOCK and AF_NETLINK as well.
INET_DIAG=y, INET_TCP_DIAG=y,   Diagnose and release eligible old platform TCP sockets
INET_DIAG_DESTROY=y             during true memory restore.
VIRTIO=y, VIRTIO_PCI=y          Virtio bus.
VIRTIO_BLK=y                    Root/data disks: one writable device for single,
                                or a read-only base plus writable upper for overlay.
VIRTIO_NET=y                    eth0, connected to the host TAP.
VIRTIO_PMEM=y                   Mount sandbox-runtime.bundle through virtio-pmem.
VIRTIO_VSOCKETS=y               sandbox-init ↔ sandbox-ctl control plane.
VIRTIO_BALLOON=y                Host memory reclamation through vm.resize inflation;
                                compiled free-page reporting is not negotiated by the
                                platform's CH balloon configuration (Why free_page_reporting is not negotiated).
VIRTIO_MEM=y                    Driver for host-requested memory-block unplugging.
LIBNVDIMM + ZONE_DEVICE +       Filesystem DAX on virtio-pmem maps host page-cache pages;
FS_DAX                          required resolved symbols are checked after olddefconfig.
ARM64_PMEM=y (aarch64)          Select PMEM cache-maintenance APIs and WB page mappings;
                                FS_DAX alone cannot make raw ARM PMEM DAX-capable.
EROFS_FS=y                      Read-only runtime root and application overlay bases.
EXT4_FS=y                       Writable single disks and overlay upper layers.
OVERLAY_FS=y                    Assemble application root/data disks using overlay layout.
TMPFS=y                         Runtime mounts such as /tmp.
AUTOFS_FS=y                     First-access mounts for reserved data-disk slots.
NETWORK_FILESYSTEMS=y           NFS umbrella; preserve dependencies so NFS_FS survives.
NFS_FS=y + NFS_V3 + NFS_V4(.1/.2) Guest NFS mounts; SUNRPC/LOCKD are selected dependencies.
                                KEYS=y supports v4 idmap; DNS_RESOLVER=y supports referrals.
FUSE_FS=y                       FUSE for s3fs and similar guest clients; devtmpfs creates
                                /dev/fuse. The sandbox image supplies mount.nfs/s3fs;
                                the kernel supplies the capability, not those tools.
```

Both architectures enable System V shared memory, semaphores and message queues
in the guest. The build checks `CONFIG_SYSVIPC=y` and `CONFIG_SYSVIPC_SYSCTL=y`
after `olddefconfig`. Nested IPC namespaces remain disabled. PostgreSQL uses
`shmget` during initialization even when dynamic shared memory uses POSIX
objects. Those objects also need a writable `/dev/shm` from the guest runtime.

The runtime's pmem boot root is distinct from application root/data disks.
Their single/overlay device order and mount assembly are defined by the
[Guest root and disk contract](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/guest-abi.md#base-and-root).

The TCP diagnostic features support [platform network restore](network-restore.md).
An older captured kernel without socket-destruction support still restores, with
a logged, nonfatal cleanup failure. Replacing the external kernel file does not
upgrade a memory snapshot's kernel; cold-start and capture new state to adopt it.

For the bundled runtime, validate the resolved configuration and the actual Guest
mount: `/opt/sandbox-runtime` must be read-only EROFS with `dax=always`. Merely
passing `rootflags=dax=always` is insufficient: EROFS can log an unsupported
block device and fall back. Kernel configuration changes must rebuild the kernel
through the normal input-tracked target; do not reuse an older published kernel
as evidence for the changed preset.

Boot, time and scheduling:

```text
SMP=y, NR_CPUS=4                The bundled kernel supports up to four vCPUs. Without SMP,
                                NR_CPUS can fall back to one, losing the requested multi-vCPU topology.
X86_X2APIC=y (x86_64)           CH describes vCPUs with MADT type 9; without x2APIC support,
                                the guest can retain only its fallback boot CPU.
HZ_100, NO_HZ_IDLE              Low tick frequency; no periodic tick while idle.
HIGH_RES_TIMERS                 hrtimer support used by application epoll/timerfd.
HW_RANDOM=y, RANDOM_TRUST_CPU=y Trust CPU entropy rather than relying only on slower
                                entropy collection during startup; measure actual timing.
RTC_CLASS=y, RTC_HCTOSYS=y      Synchronize the clock at boot.
PARAVIRT=y, KVM_GUEST=y         x86_64 paravirtualized TLB/spinlock optimizations.
```

Namespaces used by application isolation include PID, mount and cgroup namespaces:

```text
NAMESPACES=y, PID_NS=y          sandbox-init creates PID/mount isolation so the primary
                                application sees itself as PID 1.
CGROUPS=y                       Application cgroup namespace rooted at real /app (cgroup v2 controls).
# UTS_NS, TIME_NS, IPC_NS,       Additional nested isolation is not enabled by this
# USER_NS, NET_NS not set       one-VM/one-application preset.
```

cgroup v2 freezer and cpu/memory/io/pids controllers:

```text
CGROUPS=y                       cgroup v2 hierarchy, including its core freezer;
                                sandbox-init freezes the recursive application subtree
                                before quiesce and thaws after restore initialization.
MEMCG=y                         memory.{high,max,min,low}.
CGROUP_SCHED + FAIR_GROUP_SCHED cpu.weight; CFS_BANDWIDTH supplies cpu.max.
BLK_CGROUP + BLK_CGROUP_IOCOST  io.weight via the io.cost model;
                                BLK_DEV_THROTTLING supplies io.max.
CGROUP_PIDS=y                   pids.max.
                                With launch.cgroup_control=true, sandbox-init delegates
                                available controllers to an empty real /app; managed
                                application processes start in /app/init and user child
                                cgroups stay below /app. Host cgroup/balloon authority
                                still bounds the VM (cgroup v2 controls).
# CGROUP_FREEZER (legacy v1) / RT_GROUP_SCHED / CPUSETS / CGROUP_DEVICE /
# CGROUP_PERF / CGROUP_BPF / CGROUP_HUGETLB / CGROUP_MISC / NET_CLS /
# NET_PRIO not set              Unused by the preset.
```

### Features disabled by the current minimal configuration

The platform preset does not enable the following randomization or hardening options. This is a fact about the shipped configuration and an explicit security tradeoff, not a prerequisite for template-parent sharing or snapshot restore:

```text
# RANDOMIZE_BASE not set         KASLR is not enabled by the current preset.
# RANDOMIZE_MEMORY not set       No randomized kernel physical-map offset on x86_64.
# SLAB_FREELIST_RANDOM not set   No freelist randomization.
# SLAB_FREELIST_HARDENED not set No freelist hardening.
# SHUFFLE_PAGE_ALLOCATOR not set No page-allocator shuffling.
```

These mechanisms can strengthen guest-kernel defense in depth. Production deployments must evaluate the preset against their threat model. If different hardening, auditing or guest features are required, select a validated custom kernel through `boot.kernel: file://...`. Snapshot reuse depends on explicit parent relationships; disabling these mechanisms is not a way to obtain cross-VM memory deduplication.

The repository's `scripts/guest-inspect.py` assumes the current nonrandomized
x86_64 guest layout, including fixed `KERNEL_IMAGE_BASE`/`PAGE_OFFSET` values
and the physical PCI hole. Both CONFIG_RANDOMIZE_BASE and CONFIG_RANDOMIZE_MEMORY
must be disabled, but that alone does not make another architecture or memory
layout compatible. A relocated, different-layout or non-x86_64 kernel requires
an adapted inspector. These are debugging-tool constraints, not snapshot-restore
constraints.

The preset also disables CONFIG_SLUB_CPU_PARTIAL. That option controls per-CPU partial slabs and trades allocator performance against memory footprint; it is not described as a security-hardening feature.

Unused subsystems are disabled to reduce image and runtime footprint:

```text
# MODULES not set                 One vmlinux artifact, without loadable modules.
# SOUND / DRM / FB / INPUT / HID  No display/audio/input stack.
# USB_SUPPORT / I2C / SPI / GPIO  No peripheral-device stack.
# WATCHDOG / THERMAL / CPU_FREQ   Host-managed; guest sees its configured capacity.
# SCSI / ATA / NVME / LOOP        Block devices use virtio-blk.
# MD / BCACHE                     No software RAID/cache layer.
# BTRFS / F2FS / XFS / CIFS /     Local filesystems use EROFS, ext4, tmpfs and overlayfs;
# VFAT / NTFS / AUTOFS4           network/object mounts use NFS and FUSE (Key enabled features).
# HUGETLBFS                       Guest HugeTLBFS is outside the current 4 KiB preset.
# BRIDGE / VLAN / BONDING / TUN   No in-guest L2 bridge stack.
# VETH / VXLAN / GENEVE / WLAN
# IP_PNP                          sandbox-init configures networking through netlink,
                                  not a kernel ip=... DHCP/BOOTP path.
# BPF_JIT not set                 BPF_SYSCALL=y; current guest workloads do not require
                                  JIT. Applications needing JIT require a validated kernel.
```

Platform ABI boundaries: disabled features are unavailable to guest applications:

```text
# USERFAULTFD not set             CH registers host RAM mappings with userfaultfd;
                                  sandbox-ctl handles faults through the handed-off fd.
                                  An in-guest userfaultfd() call returns ENOSYS.
# UTS_NS / TIME_NS / IPC_NS /     Additional nested isolation is not enabled.
# USER_NS / NET_NS not set
NUMA not set                      Guest NUMA support is disabled; this alone does not
                                  imply that the kernel has only one memory zone.
```

Heavy debugging and tracing facilities are disabled. Actual binary-size savings depend on the build and are not a release guarantee:

```text
# DEBUG_INFO / FTRACE / KASAN / UBSAN / KMSAN / KFENCE / DEBUG_FS
# PROFILING / DEBUG_OBJECTS / DEBUG_KMEMLEAK / PROVE_LOCKING
# RUNTIME_TESTING_MENU / KGDB
DEBUG_INFO_NONE=y                 Explicitly omit debug information to prevent regression.
LOG_BUF_SHIFT=14                  Base printk ring shift, with the SMP contribution also
                                  controlled by LOG_CPU_MAX_BUF_SHIFT=12.
```

A lightweight diagnostic set remains enabled and is explicitly marked temporary in the configuration. These detectors print diagnostics; the preset does not enable their panic options:

```text
DEBUG_KERNEL=y                    Kconfig umbrella required by diagnostics such as hung tasks.
DETECT_HUNG_TASK=y                Report tasks stuck in D state after 20 seconds, with
                                  lock/I/O wait stacks.
LOCKUP_DETECTOR=y                 Detect CPUs stuck in kernel execution, with SOFTLOCKUP_DETECTOR.
WQ_WATCHDOG=y                     Detect stalled workqueues.
PSI=y                             Quantify memory and I/O pressure.
MAGIC_SYSRQ=y                     On-demand sysrq-t/-w/-m.
```

Auditing and security frameworks currently disabled:

```text
# AUDIT not set                   No guest audit subsystem in the shipped kernel.
# SECURITY not set                No LSM framework such as SELinux/AppArmor.
# INTEGRITY not set               No IMA/EVM.
# HARDENED_USERCOPY not set       No hardened userspace-copy boundary checking.
# FORTIFY_SOURCE not set          No kernel fortify checks.
```

## Architecture differences

### Boot protocol

| Item | x86_64 | aarch64 |
|---|---|---|
| Image format | ELF with PVH entry note | Linux Image with PE/EFI header support |
| Boot entry | PVH (`PARAVIRT=y` + `XEN_PVH=y` + `PVH=y`) | Direct Linux Image entry through CH's PE loader; X0 points to the FDT |
| BIOS / firmware | None; CH uses the ELF PVH entry | No firmware in this selected direct-kernel path; CH does not enter the EFI stub |
| Boot structures | `hvm_start_info` through `%rbx`, with PVH memory map, command line and ACPI RSDP reference | FDT containing memory, CPUs, command line and device descriptions |
| Secondary-CPU startup | APIC INIT-SIPI | PSCI (`ARM_PSCI=y`), rather than x86 INIT-SIPI |
| Kernel-image subpath | `vmlinux` | `arch/arm64/boot/Image` |
| Make target | `vmlinux` | `Image` |

These are the selected Cloud Hypervisor v51.1 direct-kernel paths. The x86 zero
page belongs to its separate bzImage path, not PVH. The arm64 fragment still
enables `EFI=y`, `EFI_STUB=y` and `ACPI=y`, and CH constructs ACPI tables, but
those facts do not mean this Image/FDT boot invokes an EFI stub or uses a UEFI
memory map. Firmware boot is a different VMM path. See the pinned
[PVH setup](https://github.com/cloud-hypervisor/cloud-hypervisor/blob/v51.1/arch/src/x86_64/mod.rs#L1079-L1178),
[ARM Image loading](https://github.com/cloud-hypervisor/cloud-hypervisor/blob/v51.1/vmm/src/vm.rs#L1428-L1441),
[FDT construction](https://github.com/cloud-hypervisor/cloud-hypervisor/blob/v51.1/arch/src/aarch64/mod.rs#L138-L157)
and [ARM entry registers](https://github.com/cloud-hypervisor/cloud-hypervisor/blob/v51.1/hypervisor/src/kvm/mod.rs#L2234-L2265).

PVH skips BIOS/PXE. Boot latency must be measured with the exact image, VMM,
hardware, workload and timing boundary. The configuration alone does not
establish a 50 ms, 80 ms or sub-100 ms boot guarantee.

### Interrupt controllers

| Item | x86_64 | aarch64 |
|---|---|---|
| Controller | APIC + IO-APIC + MSI-X | GICv3 + ITS |
| Kconfig | `PCI_MSI=y`, with APIC support | `ARM_GIC_V3=y` + `ARM_GIC_V3_ITS=y` |
| virtio-pci interrupt path | MSI-X | ITS |

### Serial ports and console

| Item | x86_64 | aarch64 |
|---|---|---|
| UART driver | None; 8250 is not built in | PL011 AMBA UART, MMIO |
| virtio-console (hvc) | `VIRTIO_CONSOLE=y` | `VIRTIO_CONSOLE=y` |
| Kconfig | — | `ARM_AMBA=y` + `SERIAL_AMBA_PL011(_CONSOLE)=y` |

**Runtime console:** the default CH command uses `--console tty --serial off`, with `console=hvc0` supplied in the kernel command line, so kernel dmesg uses virtio-console on both architectures. A deployment may select the sandbox-ctl console destination, including journald or file output, without changing the guest hvc0 interface. The x86_64 preset builds no UART driver; aarch64 includes PL011 support for early-boot/debug use when serial is enabled. The default `--serial off` does not instantiate that UART. Application stdin/stdout/stderr use vsock rather than a console device; see [application stdio](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/guest-abi.md#stdio) / [MUX protocol](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/guest-abi.md#mux-wire).

### RTC

x86_64 uses CH's CMOS RTC (`RTC_DRV_CMOS=y`); aarch64 uses the MMIO PL031 (`RTC_DRV_PL031=y`). The arm64 device model does not use a PC-compatible CMOS RTC.

### Page size

Arm64 kernel configurations can use 4 KiB, 16 KiB or 64 KiB pages. The **bundled platform preset explicitly selects 4 KiB**. Host userfaultfd operations act on host memory; the platform's current host handler and artifact paths use 4 KiB units. Do not infer compatibility with a different guest page size solely from a successful kernel build. A 16 KiB/64 KiB custom guest kernel is outside this preset and requires end-to-end validation with the selected host, VMM and snapshot path.

```text
CONFIG_ARM64_4K_PAGES=y           Explicitly pin 4 KiB.
# CONFIG_ARM64_16K_PAGES not set
# CONFIG_ARM64_64K_PAGES not set
```

The x86_64 base page size is 4 KiB and has no equivalent preset choice.
Guest page selection and Host native page size are separate constraints. The
current external-RAM CH patch series also requires 4 KiB Host pages during
initialization; selecting this guest preset does not validate a 16/64 KiB Host.
See the [VMM activation contract](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/vmm.md#activation).

### PCI topology

| Item | x86_64 | aarch64 |
|---|---|---|
| Host-bridge discovery | MMCONFIG / MCFG ACPI table | Generic ECAM described by FDT on the selected direct-Image boot path |
| Kconfig | `PCI_MMCONFIG=y` | `PCI_HOST_GENERIC=y` + `PCI_ECAM=y` |

## Key decisions

<a id="disk-slot-kernel"></a>
### Kernel support for reserved disk slots

Mounting an initially empty slot on first access requires Guest autofs
(`CONFIG_AUTOFS_FS=y` in the platform kernel). Without autofs, the Host rejects
a launch that declares a slot. A fixed-size slot already exposes
its capacity at boot and can mount a matching disk after binding. A dynamic slot
(`slot: {}`) starts at zero. If the Guest receives and processes a capacity-change
notification, it can mount the disk using the updated capacity.

When the VMM delivers no such notification, the platform kernel's
[virtio-blk patch](https://github.com/kuasar-sandbox/guest-runtime/blob/51a5aff9c875e0a7fc0a9efec8147cf729a6b84e/native-deps/deps/linux-patches/0002-virtio_blk-recheck-empty-media-capacity-on-open.patch)
lets the Guest read the new capacity on first access. With an older or custom
kernel lacking this behavior, Host binding can succeed while access to the
mount directory keeps failing because the Guest still sees a zero-size disk.

### Why USERFAULTFD is disabled by default

`userfaultfd` is a platform **host-side** facility: Cloud Hypervisor creates and registers it for its own mappings of the memfd backing guest RAM, then passes the descriptor through `SCM_RIGHTS` to sandbox-ctl for fault handling. Current platform workloads do not need to call `userfaultfd()` **inside the guest**, so the minimal preset does not expose that API.

Applications needing in-guest userfaultfd, such as applications managing their own page cache, must use a validated custom vmlinux.

### cgroup v2: freezer and cpu/memory/io/pids controllers

`CONFIG_CGROUPS=y` supplies the cgroup v2 hierarchy. The platform uses two aspects of it.

**Freezer, part of the core:** before snapshot quiesce, sandbox-init must freeze the complete application subtree and confirm `cgroup.events:frozen 1`. It thaws only after restore initialization, including wall-clock repair, is ready. Otherwise `/vm.resume` can restart vCPUs before the guest processes `restore`, allowing application code to run with stale time or a disconnected MUX. The freezer mechanism is documented in [Guest quiesce](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/guest-abi.md#quiesce). The v2 freezer (`cgroup.freeze`, Linux ≥5.2) is part of CONFIG_CGROUPS; the separate CGROUP_FREEZER option is the legacy v1 freezer and is unnecessary.

**Resource controllers:** MEMCG; CGROUP_SCHED + FAIR_GROUP_SCHED + CFS_BANDWIDTH; BLK_CGROUP + BLK_CGROUP_IOCOST + BLK_DEV_THROTTLING; and CGROUP_PIDS provide guest `cpu.weight`, `cpu.max`, `memory.{high,max,min,low}`, `io.weight`, `io.max` and `pids.max`. An E2B application such as envd can create per-process child groups for ptys/socats/user workloads when application delegation is enabled. If a controller is absent, its interface files are unavailable; compiling it is not enough, because it must also be enabled through `cgroup.subtree_control` before descendants receive its interfaces.

The [Guest ABI](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/guest-abi.md#application-cgroups) completely defines the application cgroup namespace, `/app` freeze domain, delegation and process/FD lifetime. The kernel must provide the required controllers and namespaces. With `launch.cgroup_control` enabled, the ABI requires strict enablement/verification of advertised controllers rather than treating missing capabilities as success.

Guest controllers **subdivide the VM's budget**; they do not replace host authority. Host cgroup v2 limits the CH process and balloon control governs available guest memory. Leaving guest child `memory.max=max` does not impose a separate child maximum, but it also does not prevent guest OOM when guest capacity is exhausted, or guarantee that host `deflate_on_oom` acts first. Validate guest application completion and guest memory pressure separately from host cgroup OOM counters.

A complete nested container runtime, such as podman or Docker-in-Docker, remains outside the supported target. Such workflows need additional namespaces including user_ns and net_ns, disabled by this preset ([Features disabled by the current minimal configuration](#features-disabled-by-the-current-minimal-configuration)), and differ from the platform's short-lived, snapshot-oriented model.

### Why IP_PNP is disabled

The kernel `ip=...` command-line path performs DHCP/BOOTP autoconfiguration. The sandbox already receives explicit networking configuration from sandbox-ctl over the vsock launch protocol, and sandbox-init applies it with raw netlink. The preset therefore omits the redundant kernel autoconfiguration path. Measure any startup-time and binary-size effect on the exact build instead of treating historical estimates as universal savings.

### Why NR_CPUS=4

The bundled kernel sets NR_CPUS=4 so its CPU masks and per-CPU structures target at most four vCPUs. Larger values can increase structures and the fixed memory footprint unused by small guests.

This is a **kernel-preset limit**, not a platform API rule restricting `resources.capacity.cpu` to the set 1/2/4. The current sandbox configuration validates a positive CPU count; it does not impose that three-value enum. Requested capacity still must be supported by the selected kernel and VMM. A configuration accepted by the parser is not proof that the bundled four-CPU kernel can run it. See [resource model](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/resources.md#memory-terms) for Capacity and resource semantics.

### Why free_page_reporting is not negotiated, and the role of VIRTIO_MEM

`virtio-balloon free_page_reporting` lets a guest continuously report free pages to the host during reclaim. CH's `release_memory_range` can respond with `madvise(MADV_DONTNEED)` on its mapping. In the platform's unified memfd / external-uffd path, invalidation propagates through mmu_notifier to KVM mappings. The platform's reported failure mode involved repeated invalidation/IPI activity and guest vsock starvation with host-to-guest ping timeouts. This is the rationale for **not negotiating free_page_reporting in the platform CH balloon configuration**; it is not a universal timing or failure guarantee.

The distinction is explicit: the kernel fragment contains CONFIG_VIRTIO_BALLOON=y, CONFIG_VIRTIO_BALLOON_FREE_PAGE_REPORTING=y and CONFIG_PAGE_REPORTING=y. Compiled capability does not mean the host advertises/enables the feature at runtime.

The kernel supplies capabilities, not node resource policy. [Guest ABI](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/guest-abi.md) owns `mem_report` and its fields; [sandboxer resource control](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/resources.md#balloon-controller) owns target/current, growth/shrink, reservation release and fresh-report conditions; the [VMM patch](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/vmm.md#patch-0004) owns sparse-range release. `/proc/meminfo`’s `Balloon:` is not an input in this Guest ABI: current comes from CH `memory_actual_size`, and Capacity must not be inferred from guest MemTotal.

`VIRTIO_MEM=y` is retained as an extension point for host-driven guest memory-block unplugging. Its coarse, less frequent events can support separately designed memory-hotplug/NUMA scenarios. The platform's current fixed-capacity Budget model rejects memory hotplug and does not use virtio-mem. Retaining the driver is only an extension point; enabling a new hotplug design would also require corresponding host support and end-to-end validation.

### Balloon behavior under memory pressure

With the platform's [balloon patch](../native-deps/deps/linux-patches/0001-virtio_balloon-batch-order-0-allocation-and-enqueue.patch)
applied to Linux 6.1.169, the guest allocates ordinary order-0 pages into a private
list for each inflate request. Under the balloon lock it creates the PFNs,
accounts for the allocated pages and enqueues the list before telling the host.
The existing PFN array holds up to 256 4 KiB PFNs (1 MiB of guest memory).
This also bounds the number of native pages enqueued with interrupts disabled.
The size worker waits for the request to be acknowledged, publishes actual
and rereads the target on its next invocation. When inflation cannot allocate a page, it ends the current batch and the size worker retries the pending host target. When `deflate_on_oom` is negotiated, the upstream OOM notifier can release balloon pages. The driver does not turn a transient allocation failure into a permanent ceiling on balloon size.

Host resource control owns the requested target, Budget and reservation accounting. CH `memory_actual_size` reports the current guest Budget (effective guest memory size); the observed balloon size is `Capacity - memory_actual_size`. Target/current disagreement does not itself establish a sustainable memory limit. The current growth, shrink and pressure-feedback rules are defined by [Why free_page_reporting is not negotiated, and the role of VIRTIO_MEM](#why-free_page_reporting-is-not-negotiated-and-the-role-of-virtio_mem) and [sandboxer balloon controller](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/resources.md#balloon-controller).

Validate balloon pressure and recovery with the matching host controller and real MicroVM workloads, including startup and snapshot/restore. Neither a successful kernel build nor upstream OOM deflation guarantees that arbitrary guest workloads complete without OOM.

## Validation

Basic post-build sanity:

```bash
file bin/x86_64/vmlinux
# bin/x86_64/vmlinux: ELF 64-bit LSB executable, x86-64, ...

file bin/aarch64/vmlinux
# bin/aarch64/vmlinux: PE32+ executable (EFI application) Aarch64, ...

# Runtime checks inside a sandbox, using sandbox-init's early logs:
# uname -r should be 6.1.169-sandbox
# /proc/version must not contain the build host's hostname or username
# /proc/config.gz should be absent because IKCONFIG is disabled
```

The trusted `release-vmlinux.yml` workflow builds and validates the **exact selected source-branch SHA**, which can belong to main or a supported maintenance branch. It exercises native-dependency tooling and package validation, but does not boot vmlinux itself. A successful component Release therefore is not sufficient evidence of guest behavior. Before aggregation, retain platform integration-test results for the matching exact source combination. Published aggregate assets additionally require complete real-MicroVM E2E covering boot protocol, required devices, filesystems, networking, balloon, cgroup and snapshot/restore paths. Stable and Preview aggregates both use the exact-asset integration-test gate.

For configuration review, inspect the resolved olddefconfig diff for silent Kconfig changes. Do not use the proportion of identical RAM bytes across instances as a release gate.

## Maintenance

- When upgrading the kernel line, such as 6.1 to another 6.x release, review sandbox-common.config features, security choices and diagnostics, and inspect olddefconfig output for silent regressions. Preserve the old source tree, commits and uncommitted work first. Select fresh `LINUX_BUILD_SRC` and `LINUX_BUILD_OUT` paths for the new kernel import: linux-fetch skips an existing tree with the baseline tag and does not upgrade it. If `deps/linux-patches/*.patch` contains patches, rebase/reapply the preserved work onto the new baseline, then export with linux-patches-format using the same selected paths. Revalidate balloon pressure and recovery ([Balloon behavior under memory pressure](#balloon-behavior-under-memory-pressure)) with the selected host sources.
- When changing an architecture fragment, review whether CH's device model for that architecture adds dependencies such as GICv4 or another RTC driver.
- The project does not seek to upstream this defconfig as a general server-distribution configuration. Its choices intentionally differ: guest userfaultfd is disabled, namespaces are trimmed, and cgroups retain the freezer plus the cpu/memory/io/pids controllers needed by sandbox workloads.

## Related contracts

- [Sandboxer VMM contract](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/vmm.md): VMM boot protocols, device model and patch scope.
- [Runtime bundle contract](runtime-bundle.md): packaging and layout of the runtime image above this kernel; [Guest ABI](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/guest-abi.md) owns rootfs assembly, application startup and the guest ABI.
- [Sandbox YAML](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/configuration.md#sandbox-yaml) defines `boot.kernel` references. A custom kernel must satisfy this document's capabilities, the selected Guest ABI and VMM contracts, and the [validation](#validation); [artifact incompatibility](https://github.com/kuasar-sandbox/sandboxer/blob/main/docs/artifacts.md#compatibility) separately describes rejected snapshot formats.
- [Native-build workflow](../native-deps/README.md): make vmlinux, patch development and cross-compilation.
- [Snapshot and instance semantics](https://github.com/kuasar-sandbox/kuasar-sandbox/blob/main/docs/concepts.md#snapshot-and-instance-semantics): template parents and stateful pause/resume semantics.
