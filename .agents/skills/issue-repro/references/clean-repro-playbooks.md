# Clean-Kernel Reproduction and Adaptation Playbooks

Technical playbooks for adapting syzkaller crash reproducers from instrumented fuzzing environments to clean upstream kernel checkouts across monolithic, microkernel, BSD, mobile/Android, unikernel/LibOS, and no-MMU RTOS targets.

## Fuzzing Harness Versus Clean Upstream Divergences

Fuzzing campaigns layer sanitizers, coverage collectors, executor bridges, debug assertions, and virtual device hooks onto upstream kernels. Identifying which layer a reproducer depends on avoids false negatives:

- **Fuzz-only virtual devices, schemes, and runner entrypoints**:
  - Clean upstream Asterinas lacks `/dev/loop*` (`loop_dev.rs`, `LO_FLAGS_PARTSCAN`); clean RedoxOS lacks `/scheme/kcov` and KCOV `initfs`; clean ArceOS lacks `apps/c/syz-executor`; clean RuxOS lacks `apps/c/syz-loader` (shipping `apps/c/dl` instead); clean BlueOS lacks `apps/syz_runner` and `net/rpc_sock.rs`; clean Fuchsia omits `//src/testing/fuzzing/syzkaller`.
  - Conversely, Linux (`CONFIG_BLK_DEV_LOOP=y`), FreeBSD (`md(4)` via `mdconfig`), OpenBSD (`vnd(4)` via `vnconfig`), and NetBSD (`vnd(4)` via `vndconfig`) provide native file-backed block devices on clean kernels when configured.
- **Disabled sanitizers and debug validators**:
  - Clean configs disable `KASAN`, `KCSAN`, `KMSAN`, and `KCOV` (and `-RELEASE` BSD or minimal Linux `defconfig` builds may omit `PROVE_LOCKING`/`lockdep`, `WITNESS`, `INVARIANTS`, `DIAGNOSTIC`, or `LOCKDEBUG`).
  - Pure shadow-memory UAF/OOB reads (`BUG: KASAN:` / `ASan:`), uninitialized reads (`KMSAN` / `MSan:`), data-race reports (`KCSAN`), or `#[cfg(feature = "kasan")]` assertions will not fire on uninstrumented builds unless the bug also triggers an uninstrumented panic, fault, or assertion. Sanitizer quarantines also alter slab/page reuse timing.
- **Upstream landmines pre-patched in fuzzing trees that ARE live on clean trees**:
  - Clean Asterinas `v0.19.0` hits `todo!()` when `SYS_set_tid_address` runs on any thread with `clear_child_tid != 0` (every libc `pthread`), and `PTRACE_TRACEME` can self-deadlock on `ctx.process.parent().lock()`.
  - Clean ArceOS, RuxOS, and BlueOS checkouts lack fuzz-patch POSIX stubs and pointer guards outside the tested fix; strip unrelated noise syscalls when minimizing a reproducer so it reaches the target subsystem cleanly.

## Replacing Missing Devices and Mounting Crafted Disk Images

Keep original `repro.c`, `repro.syz`, and `repro.prog` untouched in `<hash>/`, and save adapted sources (`repro-mod.c`, `repro.rs`, `repro.sh`) plus any extracted `.img` or `gen_*.py` generator inside `<hash>/`:

### Extracting Embedded Disk Images and Routing Per OS

Inflate zlib/base64-encoded `syz_mount_image` or `syz_read_part_table` payloads into `<hash>/<fs>.img` (`python3 scripts/asterinas/extract-image.py "$ISSUE_DIR/repro.c" -o "$ISSUE_DIR/fs.img"` or a local Python `zlib.decompress` script), then attach with copy-on-write isolation so guest writes never mutate `$ISSUE_DIR/*.img`:

- **Linux and Android**: Use native `/dev/loop*` (`losetup -fP --show` or `LOOP_CONFIGURE`) when `CONFIG_BLK_DEV_LOOP=y`, or attach a `-snapshot` QEMU `virtio-blk` drive (`/dev/vdb`). On Android Cuttlefish/ADB, stage images under `/data/local/tmp/` with `adb root`.
- **Asterinas**: Pass `--scratch-ext2 "$ISSUE_DIR/ext2.img"` (`/dev/vdb`, `virtio-blk`) or `--scratch-exfat "$ISSUE_DIR/exfat.img"` (`/dev/nvme0n1`, `nvme`) to `scripts/asterinas/qemu.sh`, then `mount("/dev/vdb", "/tmp/mnt", "ext2", 0, NULL)` in `repro-mod.c`.
- **FreeBSD**: Attach inside the guest via `mdconfig -a -t vnode -f /root/fs.img` (`/dev/md0`), mount with `mount -t ufs /dev/md0 /mnt` (or `msdosfs`/`ext2fs`), and detach with `mdconfig -d -u 0`.
- **OpenBSD and NetBSD**: Attach via `vnconfig vnd0 /root/fs.img` (OpenBSD `/dev/vnd0a` or `/dev/vnd0c`) or `vndconfig vnd0 /root/fs.img` (NetBSD `/dev/vnd0a` or `/dev/vnd0d`), mount, replay file operations, and detach with `-u vnd0`.
- **RuxOS, ArceOS, and BlueOS**: Attach worker-private copies (`/tmp/worker-${WORKER_ID}-disk.img` copied from `$ISSUE_DIR/disk.img`, or `snapshot=on`) via `virtio-blk-pci` (`x86_64`) or `virtio-blk-device` (`riscv64`).

### Crafting Corrupted Metadata In-Guest Without Binary Blobs

When a bug stems from specific corrupted superblock, FAT, inode, or directory fields, `repro-mod.c` can write those exact bytes onto a scratch block device or vnode file, `fsync`, close, and call `mount(...)`, avoiding binary `.img` files altogether.

### Attaching Isolated Host Directory Shares

- **`virtio-9p` (`ruxos` and Linux VMs)**: Copy the rootfs template to `/tmp/worker-${WORKER_ID}-rootfs` before staging `/bin/repro` and booting QEMU, then remove it after QEMU exits so parallel workers never share mutable `9p` state.
- **`virtiofsd` (`asterinas` / Linux FUSE)**: Launch a worker-private `virtiofsd` socket (`/tmp/virtiofs-${SSH_PORT}.sock`) over `mktemp -d`, pass `--virtiofs-sock`, mount inside the guest, and clean up `$VFSD_PID` plus socket/dir afterward.

## Triggering Boot-Time Mount and Partition Parsers

When a kernel parses partition tables (`aster_block::scan_partitions` MBR/EBR/GPT on Asterinas; GEOM tasting on FreeBSD; early `fvm`/`fxfs` or boot-disk probes) during boot before `sshd` or `adb` starts:

- Store `parttable.img` (and `gen_parttable.py` when synthesized) plus an executable `repro.sh` inside `$ISSUE_DIR/` honoring caller-supplied `SSH_PORT`, `QMP_PORT`, `MON_PORT`, `VSOCK_CID`, and `KLOG`.
- Poll `$KLOG` directly for the panic/oops string (`Uncaught panic:`, `Kernel panic`, `Fatal trap`, `panic:`) instead of waiting on SSH, then kill only your worker's `$VM_PID` or `hostfwd` port.

## Deterministic Concurrency, Atomic-Mode, IRQ, and Lock-Order Triggers

Contend-only assertions (`ostd::task::atomic_mode::might_sleep` under `SpinLock`/`RwLock`/`LocalIrqDisabled`, or race windows caught without `PROVE_LOCKING`/`WITNESS`/`LOCKDEBUG`) often pass silently under single-threaded calls when fast paths do not block. Make them deterministic across `--smp 2` (or higher):

- **Unfaulted user buffer under atomic lock + address-space write-lock contention**:
  - Pass a freshly `mmap(MAP_PRIVATE | MAP_ANONYMOUS)` unfaulted address into a syscall holding a spinlock/read-lock across `copy_from_user` / `copyin` / `VmReader` / `VmWriter`, while two contender pthreads continuously toggle `mprotect` (`PROT_READ` vs `PROT_READ | PROT_WRITE`) over a separate `32–64 MiB` region so the page-fault handler blocks on the VM lock.
- **Targeting a specific VFS or filesystem sleepable lock**:
  - Contend *only* the exact lock on the crash stack so outer path-lookup locks do not fire first (`chdir` into the target directory, pass a relative name, and contend via fd-based `fchmod` or `fsync`).
- **Multi-vCPU Copy-on-Write TLB shootdown with IRQs disabled**:
  - Map and fault a writable private page, `fork()` a child (without `CLONE_VM`) spinning on a second vCPU so both share a read-only COW PTE with active remote TLB state, then invoke the `LocalIrqDisabled` write path.
- **IRQ top-half deferred drops (`WaitQueue` / RCU / softirq)**:
  - Queue a short-lived task's `Waker` on an interrupt-driven device (`/dev/hwrng`, timer, or NIC) while holding the sole reference to an unlinked inode/socket, then exit while contender threads hold the target filesystem or socket lock as interrupts arrive.
- **BSD DDB and Linux ftrace panic capture**:
  - Keep `ftrace_dump_on_oops` on Linux kernel command lines, `ddb.panic=0` + `ddb.max_line=0` on OpenBSD, and `ddb.onpanic=1` + `ddb.lines=0` + `ddb.commandonenter="show registers;bt;show panic;ps;show all locks"` on NetBSD so multi-CPU panics never hang at interactive debugger prompts.

## Deterministic Allocator `NoMemory` and OOM Boundary Tuning

When reproducing unchecked kernel allocation failures (`NoMemory` `.unwrap()`, `M_NOWAIT` / `GFP_ATOMIC` NULL dereferences, or order-specific buddy exhaustion) without triggering unrelated userspace OOM kills or `fork()` kernel-stack panics:

- **Bound VM memory to match fuzzing**: Boot with `--mem 2048` (Linux/BSD/Asterinas/ArceOS/RuxOS/RedoxOS/Fuchsia) or `-m 256` (BlueOS).
- **Pre-fault anonymous RAM and step by buddy order**:
  - Avoid `fork()` loops when targeting non-`fork` sites. Pre-fault bulk anonymous pages (`MAP_PRIVATE | MAP_ANONYMOUS`, touching one byte per page) so the reproducer's own stack, code, and libc arenas are resident.
  - Step remaining allocations in buddy-order increments (`128 KiB` steps when targeting `256 KiB` stacks or `64 KiB` ring buffers) so order-zero metadata allocations succeed while the target high-order contiguous allocation fails deterministically, or use a fallible `-EFAULT` user-page fault probe (`uname(unfaulted_ptr)`) to drain single frames cleanly before one target call.

## Program Conversion and Cross-Compilation Across Architectures

Invoke `${SYZKALLER_DIR:-./syzkaller}/bin/syz-prog2c` with matching `-os` (`linux`, `freebsd`, `openbsd`, `netbsd`, `redox`, `blueos`, `fuchsia`) and `-arch` (`amd64`, `arm64`, `riscv64`, `arm`):

- **Linux and Asterinas (`linux/*`)**: Compile static C (`gcc -static -pthread -O2` or `<arch>-linux-gnu-gcc -static -pthread -O2`) and run via `scripts/linux/exec-c.sh` or `scripts/asterinas/exec-c.sh`. For `.syz` programs on Asterinas, convert via `syz-prog2c` and run via `scripts/asterinas/exec-c.sh` (or, when `scripts/asterinas/exec-syz.sh` is present, keep its default `-static-pie` `syz-executor` shim enabled and disable unsupported Linux setup features via `--disable tun,net_dev,net_reset,cgroups,binfmt_misc,...`).
- **Android (`linux/arm64`, `linux/amd64`, `linux/arm`)**: Compile with Android NDK clang (`<arch>-linux-android<api>-clang -static -pthread -O2` against bionic), push to `/data/local/tmp/repro` via `adb -s "$ADB_SERIAL" push`, and note whether root (`adb root`) or `setenforce 0` is required for restricted `/dev/*` or Binder/SELinux paths.
- **FreeBSD, OpenBSD, and NetBSD**: On Linux hosts targeting FreeBSD, convert via `scripts/freebsd/prog2c.sh` (without `-build`) and compile inside the BSD guest with `cc -O2 -pthread` (or cross-compile against `SOURCEDIR_FREEBSD`, `SOURCEDIR_OPENBSD`, or NetBSD `build.sh` `$TOOLS/bin/x86_64--netbsd-gcc`).
- **RuxOS (`x86_64`, `riscv64`)**: Omit `-sandbox none` in `syz-prog2c`, relocate `0x20000...` `MAP_FIXED` addresses to `0xffffa0000...` (`x86_64`) or `0xffffffe00...` (`riscv64`), rewrite `./syzkaller.` to `/tmp/syzkaller.`, and compile dynamically linked musl PIE (`<arch>-linux-musl-gcc -O2 -Wno-stringop-overflow -fPIE -pie`, plus **`-mno-red-zone` on `x86_64`**).
- **RedoxOS (`x86_64-unknown-redox`)**: Compile with `x86_64-unknown-redox-gcc -O2 -pthread` or `redoxer`, storing `mmap` files under `/root` rather than `/tmp`.
- **Fuchsia (`x64`, `arm64`)**: Compile Zircon/FIDL C/C++ reproducers against the Fuchsia IDK sysroot (`clang --target=<arch>-unknown-fuchsia --sysroot=... -lzircon`) or Starnix reproducers as static Linux binaries (`gcc -static -pthread -O2`).
- **ArceOS and BlueOS**: Translate the minimal syscall sequence into a linked C/Rust app (`A=...` with `<arch>-linux-musl-gcc` on ArceOS; GN/Ninja `apps/<repro_app>` with `riscv64-vivo-blueos` / `riscv64-linux-musl-g++ -march=rv64imac -mabi=lp64 -mcmodel=medany` on BlueOS).

## Proving Non-Reproducible Clean-Environment Variants Honestly

Never fabricate `kernel.log` or hand-edit a synthetic `TITLE:` header into `report`. When a crash variant cannot trigger on the clean upstream kernel or clean guest environment, capture genuine clean `kernel.log` and `syz-symbolize` `report` output, prove the exact source/config barrier in `README.md`, and still write the upstream root-cause analysis and minimal patch whenever a real upstream defect exists:

- **Harness-only code or error variants**: Crashes inside fuzz-only drivers/runners (`loop_dev.rs`, `apps/c/syz-executor`, `apps/syz_runner`, `net/rpc_sock.rs`) or error codes returned only by synthetic harness devices.
- **Sanitizer-only or debug-config-only checks**: Bugs whose symptom requires `KASAN`, `KCSAN`, `KMSAN`, `PROVE_LOCKING`, `WITNESS`, `INVARIANTS`, or `LOCKDEBUG` disabled in the clean target config. Document the exact option gate and patch the underlying memory-safety or locking bug.
- **Guest userland, SELinux, or PID `1` differences**: Crashes gated on permissive SELinux, unhardened PID `1` signal dispositions, or custom vendor HAL state. Verify the kernel defect directly in `repro-mod.c` and patch the kernel.
- **Serial-interleaved fuzzing `description` titles**: Multi-CPU console interleaving (`Early exit:`, `[NUM]`, `SYZFAIL:`, or MP `ddb` `savectx` lines) can corrupt `report0` / `description` while clean reproduction produces the uncorrupted `TITLE:`. Preserve both files untouched and explain the correspondence in `README.md`.
- **Already fixed on the subsystem `MAINTAINERS` development branch**: A Linux bug that triggers on an older mainline release tag in `kernel/linux` may already be fixed on the subsystem's `T:` branch from `MAINTAINERS` (such as `ext4.git dev`, `f2fs.git dev`, `btrfs` `for-next`, or `net-next.git`). Always inspect `git -C "$MAINT_TREE" log --oneline <baseline-sha>..HEAD -- <faulting-files>` to confirm a real upstream fix closed the root cause rather than a refactor or timing change merely hiding the trigger. When already fixed, record the `T:` tree, branch, tested commit SHA, and fixing commit `<sha12> ("subject")` in `README.md`, keep the genuine clean `kernel.log` and `report`, omit any redundant proposed `diff` block, and do not send a bug report or patch upstream.
