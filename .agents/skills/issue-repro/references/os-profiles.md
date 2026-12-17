# Target Operating System Profiles for Clean Issue Reproduction

Concrete architecture, canonical build configuration, clean-vs-fuzzing kernel divergence, standalone reproducer injection, symbolization, and patch-safety reference across all eleven kernel families supported by `issue-repro`.

## Cross-Target Quick Reference

| OS (`--os`) | Canonical Config in `<hash>/` | Architectures & VM / Device Backend | `syz-symbolize` Flags | Symbol Object in `kernel_obj` | Clean Execution Model |
| --- | --- | --- | --- | --- | --- |
| `arceos` | `arceos.toml` | `x86_64`, `riscv64`, `aarch64` (`qemu-system-*`) | `-os=linux -arch=amd64` / `riscv64` / `arm64` | `vmlinux` -> `kernel.elf` | Unikernel / LibOS (`-kernel` + linked C/Rust app + FAT `virtio-blk`) |
| `ruxos` | `ruxos.toml` | `x86_64`, `riscv64`, `aarch64` (`qemu-system-*`) | `-os=linux -arch=amd64` / `riscv64` / `arm64` | `vmlinux` -> `kernel.elf` | Unikernel (`-kernel` + musl PIE on `virtio-9p` rootfs or linked `apps/c/`) |
| `asterinas` | `asterinas.toml` | `x86_64` (`qemu-system-x86_64`, OVMF UEFI) | `-os=linux -arch=amd64` | `vmlinux` | Full VM (`asterinas.img` `-snapshot` + Dropbear SSH + `virtio-blk` / `nvme`) |
| `redoxos` | `redoxos.toml` (or `redox.toml`) | `x86_64` (`qemu-system-x86_64`, SeaBIOS + QMP `--auto-boot`) | `-os=redox -arch=amd64` | `kernel.all` | Microkernel VM (`redox.img` NVMe `-snapshot` + OpenSSH + `relibc`) |
| `blueos` | `blueos.toml` | `riscv64` (`qemu-system-riscv64 -machine virt -bios none`) | `-os=blueos -arch=riscv64` | `kernel.all` | Single-address-space no-MMU RTOS (`-kernel kernel.all` + GN/Ninja `apps/<target>`) |
| `linux` | `linux.config` (or `.config`) | `x86_64`, `arm64`, `riscv64`, `arm` (`qemu-system-*`) | `-os=linux -arch=amd64` / `arm64` / `riscv64` / `arm` | `vmlinux` | Direct `-kernel bzImage`/`Image` + `-snapshot` rootfs + SSH (`scripts/linux/`) |
| `android` | `android.config` (or `.config`) | `arm64`, `x86_64`, `arm` (Cuttlefish `launch_cvd`, AVD/QEMU, `adb`) | `-os=linux -arch=arm64` / `amd64` / `arm` | `vmlinux` | GKI/vendor `Image`/`bzImage` + `initramfs.img` + `adb push`/`adb shell` |
| `freebsd` | `freebsd.config` (or `.config`) | `amd64`, `arm64`, `riscv64` (`qemu-system-*` / `bhyve`) | `-os=freebsd -arch=amd64` / `arm64` / `riscv64` | `kernel.full` | QCOW2 overlay (`/boot/kernel` via `install-kernel.py`) + `-snapshot` + SSH |
| `openbsd` | `openbsd.config` (or `.config`) | `amd64` (`qemu-system-x86_64` / OpenBSD `vmd`) | `-os=openbsd -arch=amd64` | `bsd.gdb` | Disk image (`/bsd` installed) + `-snapshot` + SSH + `ddb` serial trace |
| `netbsd` | `netbsd.config` (or `.config`) | `amd64` (`qemu-system-x86_64`) | `-os=netbsd -arch=amd64` | `netbsd.gdb` | Disk image (`/netbsd` installed) + `-snapshot` + SSH + `ddb.onpanic` |
| `fuchsia` | `args.gn` (or `fuchsia.gn`) | `x64` (`amd64`), `arm64` (`ffx emu` / `qemu-system-*`) | `-os=fuchsia -arch=amd64` / `arm64` | `zircon.elf` | Zircon `multiboot.bin` / `qemu-kernel` + SSH `zbi` + `fvm.blk`/`fxfs` + `fx ssh` |

## ArceOS

- **Architectures and QEMU topology**:
  - `x86_64` (`x86-pc`): `qemu-system-x86_64 -machine q35 -m 2G -smp 2 -kernel kernel.elf -display none -monitor none -serial stdio`, `virtio-blk-pci` (`rootfs.img`), and `virtio-net-pci`.
  - `riscv64` (`riscv64-qemu-virt`): `qemu-system-riscv64 -machine virt -bios default -m 2G -smp 2 -global virtio-mmio.force-legacy=false -kernel kernel.bin -display none -monitor none -serial stdio`, `virtio-blk-device`, and `virtio-net-device`.
  - `aarch64` (`aarch64-qemu-virt`): `qemu-system-aarch64 -machine virt,gic-version=2 -cpu cortex-a72 -m 2G -smp 2 -global virtio-mmio.force-legacy=false -kernel kernel.bin` (no KASAN backend on the pinned compiler).
- **Clean build config (`arceos.toml`) and artifacts**:
  - Copy canonical `config/arceos/arceos.toml` (when present, or the clean ArceOS build TOML) into `<hash>/arceos.toml` (`kcov = false`, `kasan = false`, `kasan_selftest = false`, `lto = false`, `mode = "release"`, `smp = 2`, `bus = "pci"` on `x86_64` or `bus = "mmio"` on `riscv64`/`aarch64`, optional `[axconfig]`).
  - Produces unstripped `kernel.elf` (`.symtab`, `.debug_info`), raw `kernel.bin`, and symlink `vmlinux -> kernel.elf`.
- **Fuzzing patch stack versus clean upstream ArceOS**:
  - ArceOS is a single-address-space library OS without dynamic ELF loading, `fork`, or `execve`.
  - Fuzzing patches on `v0.2.2-hv.4` (`6c3a55c3fba4`) add in-kernel `apps/c/syz-executor` linked against `axlibc` (`procs = 1`, `flag_threaded` across `smp = 2`, `ax_bootargs`, QEMU `guestfwd`), per-task KCOV (`axtask::kcov`, `axhal::kcov`), `/proc/kallsyms`, heap/page KASAN (`axhal::kasan`), and SMP/POSIX expansions (`futex`, `epoll`/`poll`/`select`, `dirfd` `*at` resolution, `/bin` & `/proc` `EROFS` guards, spinlock-serialized FAT32 `axfs`, `AF_UNIX` `socketpair`, `sendmsg`/`recvmsg`).
  - Distinguish upstream bugs in `arceos_posix_api`, `ulib/axlibc`, `axfs`, `axnet`, `axtask`, or `axalloc` from crashes inside fuzz-patch-only `apps/c/syz-executor` or POSIX additions.
- **Standalone clean-kernel reproducer execution**:
  - Link a minimal C app against `axlibc` (modeled on `examples/helloworld-c`, built via `make -C <clean-arceos-copy> ARCH=<x86_64|riscv64> BUS=<pci|mmio> SMP=2 A=<repro-app-dir> CROSS_COMPILE=<arch>-linux-musl- defconfig build` in an isolated build copy) or a minimal Rust app invoking `arceos_posix_api`. Attach a worker-private `64 MiB` FAT `rootfs.img` (`mkfs.fat` + `mcopy`) via `virtio-blk` and pass `-append ";/repro;"` (no commas or semicolons).
- **Symbolization and patch rules**:
  - Symbolize with `-os=linux -arch=<amd64|riscv64> -kernel_obj="$KERNEL_DIR" -kernel_src="$KERNEL_DIR"` (`vmlinux -> kernel.elf`). Return negative POSIX errnos / `AxError` instead of panicking on invalid user pointers or corrupted FAT32 entries, and preserve `SpinNoIrq` lock ordering across `smp = 2`.

## RuxOS

- **Architectures and QEMU topology**:
  - `x86_64`: `qemu-system-x86_64 -machine q35 -accel tcg -m 2048 -smp 2 -kernel kernel.elf -display none -monitor none -serial stdio`, `virtio-9p-pci` at `/` (`mount_tag=rootfs`), optional `virtio-blk-pci` (`scratch.img`, `snapshot=on`) at `/mnt`, and `virtio-net-pci`.
  - `riscv64`: `qemu-system-riscv64 -machine virt -bios opensbi.bin -m 2048 -smp 2 -global virtio-mmio.force-legacy=false -kernel kernel.bin`, `virtio-9p-device`, optional `virtio-blk-device`, and `virtio-net-device`.
- **Clean build config (`ruxos.toml`) and artifacts**:
  - Copy canonical `config/ruxos/ruxos.toml` (when present, or the clean RuxOS build TOML) into `<hash>/ruxos.toml` (`kcov = false`, `kasan = false`, `kasan_selftest = false`, `lto = false`, `mode = "reldebug"`, `musl = true`, `smp = 2`). Produces unstripped `kernel.elf`, `kernel.bin`, `vmlinux -> kernel.elf`, and `opensbi.bin` (`riscv64`).
- **Fuzzing patch stack versus clean upstream RuxOS**:
  - Fuzzing patches on `74cb02cb3925` add `apps/c/syz-loader`, `/dev/kcov` & `/proc/kallsyms`, heap/page KASAN (`ruxhal::kasan`), multi-process `fork`/`execve`/`wait4` and sparse `axfs_ramfs` `mmap`, `64 KiB` `9p` reads, SMP AP LAPIC / OpenSBI `SFENCE.VMA` shootdowns, co-mounted `/mnt` `blkfs`/`fatfs`, dynamic `ramfs`/`tmpfs` `mount`/`umount2`, and `epoll_create`. Clean upstream RuxOS already includes `apps/c/dl` (`execv(argv[0], argv)`) and direct `apps/c/*` targets.
- **Standalone clean-kernel reproducer execution**:
  - Convert `.syz`/`.prog` via `syz-prog2c -os linux -arch <amd64|riscv64>` **omitting** `-sandbox none`, relocate `0x20000...` `MAP_FIXED` addresses to upper-half user space (`0xffffa0000...` on `x86_64`, `0xffffffe00...` on `riscv64`) and `./syzkaller.` to `/tmp/syzkaller.`, and compile dynamically linked musl PIE (`-fPIE -pie`, plus **`-mno-red-zone` on `x86_64`** so Ring-0 interrupts on the shared stack never clobber red-zone locals):

```bash
# Relocate lower-half user mapping prefix and temporary directory path:
sed -i 's/0x20000/0xffffa0000/g; s/0x1ffff/0xffff9ffff/g; s|\./syzkaller\.|/tmp/syzkaller.|g' "$ISSUE_DIR/repro-mod.c"
x86_64-linux-musl-gcc -O2 -Wno-stringop-overflow -fPIE -pie -mno-red-zone \
    "$ISSUE_DIR/repro-mod.c" -o "$WORKER_ROOTFS/bin/repro"
```

  - Boot with worker-private `$WORKER_ROOTFS`, `-append ";/bin/repro;"`, and `</dev/null` (or link directly as `A=apps/c/<repro>` `MUSL=y` if clean dynamic loading hits an unpatched limitation).
- **Symbolization and patch rules**:
  - Symbolize with `-os=linux -arch=<amd64|riscv64> -kernel_obj="$KERNEL_DIR" -kernel_src="$KERNEL_DIR"`. Validate Ring-0 user buffers before slice construction, respect `SpinNoIrq` / `SpinNoPreempt` lock ordering, and return `LinuxError` codes instead of panicking.

## Asterinas

- **Architectures and QEMU topology**:
  - `x86_64`: OVMF UEFI boot from GPT `asterinas.img` via `scripts/asterinas/qemu.sh` (`-snapshot`, `2` vCPUs, `4096 MiB` default or `--mem 2048` matching fuzzing RAM, Dropbear SSH on `--ssh-port`, `virtio-blk` `/dev/vdb` via `--scratch-ext2`, `nvme` `/dev/nvme0n1` via `--scratch-exfat`, `virtio-net-pci`, `bochs-display`, `virtio-keyboard/mouse`, `/dev/hvc0`, `/dev/hwrng`, explicit `--vsock-cid` or `--no-vsock`, and `isa-debug-exit`).
- **Clean build config (`asterinas.toml`) and artifacts**:
  - Copy canonical `config/asterinas/asterinas.toml` into `<hash>/asterinas.toml` (`kcov = false`, `kasan = false`, `lto = false`, `profile = "dev"`, `debug-assertions = true`, `overflow-checks = true`, `ostd_task_stack_size_in_pages = 64`). Outputs `bzImage` (installed into a sparse copy via `scripts/asterinas/install-kernel.sh`) and unstripped `vmlinux`.
- **Fuzzing patch stack versus clean upstream Asterinas**:
  - Fuzzing patches (`v0.19.0`) add `/dev/loop0..loop15` (`loop_dev.rs`, `LO_FLAGS_PARTSCAN`), `/dev/kcov` & `/proc/kallsyms`, OSTD/kernel KASAN (`0xDE` frame poison, `VmReader`/`VmWriter` checks, `#[cfg(feature = "kasan")]` MM assertions), and pre-fixes for `sys_set_tid_address` (`clear_child_tid != 0` hits `todo!()` on clean `v0.19.0` pthreads) and `PTRACE_TRACEME` parent-lock deadlock.
- **Standalone clean-kernel reproducer execution**:
  - Compile standalone C (`gcc -static -pthread -O2`) and run over SSH (`scripts/asterinas/exec-c.sh`). For `.syz` inputs, convert via `syz-prog2c` and run via `scripts/asterinas/exec-c.sh` (or, when `scripts/asterinas/exec-syz.sh` is present, run it keeping the `-static-pie` `syz-executor` shim enabled and never `--no-executor-shim`). Route loop images through `/dev/vdb` (`--scratch-ext2`) or `/dev/nvme0n1` (`--scratch-exfat`).
- **Symbolization and patch rules**:
  - Symbolize with `-os=linux -arch=amd64 -kernel_obj="$WORKSPACE/kernel/asterinas" -kernel_src="$WORKSPACE/kernel/asterinas"`. Strictly obey the framekernel boundary (`unsafe` forbidden in `kernel/`, enforced by `audit_issue_dir.py`), return `Errno` instead of panicking on untrusted input, use checked arithmetic, and format per `rustfmt.toml`.

## RedoxOS

- **Architectures and QEMU topology**:
  - `x86_64`: SeaBIOS boot (or `--ovmf`) of NVMe `redox.img` on `qemu-system-x86_64 -machine q35 -m 2048 -smp 2 -snapshot`, `virtio-net-pci` forwarding SSH port `22`, `virtio-rng-pci`, `isa-debug-exit`, and QMP `--auto-boot --qmp-port "$QMP_PORT"` (via `scripts/redoxos/qemu.sh` when present, or direct QEMU QMP `sendkey ret`) confirming the bootloader menu.
- **Clean build config (`redoxos.toml` / `redox.toml`) and artifacts**:
  - Copy canonical `config/redoxos/redoxos.toml` (when present, or the clean RedoxOS build TOML) into `<hash>/redoxos.toml` (or `<hash>/redox.toml`: `kcov = false`, `kasan = false`, `kasan_selftest = false`, `lto = false`, `build_initfs = false`). Outputs unstripped `kernel.all`, bootloader `kernel.bin`, and `kernel.sym`.
- **Fuzzing patch stack versus clean upstream RedoxOS**:
  - Fuzzing patches (`f31b7512dc38`) add `/scheme/kcov` + KCOV `initfs`, opt-in `x86_64` KASAN (`src/kasan.rs`, `2 GiB` RAM cap), and `relibc-chroot.patch` for OpenSSH root login, `poll`, and `posix_spawnp`. Guest `/tmp` (`tmpfs`) does not support `mmap`; place mmapped files under `/root` on RedoxFS.
- **Standalone clean-kernel reproducer execution**:
  - Build a clean `redox.img` with `kernel.bin` and OpenSSH (`scripts/redoxos/create-image.sh` when present, or `redoxer`), boot with isolated `--port` and `--qmp-port`, cross-compile C/Rust with `x86_64-unknown-redox-gcc` (`~/.redoxer/x86_64-unknown-redox/toolchain/bin`) or `redoxer`, `scp` to `/root/repro` via `redox.id_ed25519`, and run over `ssh`.
- **Symbolization and patch rules**:
  - Symbolize with `-os=redox -arch=amd64 -kernel_obj="$WORKSPACE/kernel/redoxos" -kernel_src="$WORKSPACE/kernel/redoxos"` (`KernelObject = "kernel.all"`). Validate user memory via `UserSliceRo`/`UserSliceWo`/`UserSliceRw` and return `syscall::Error` codes instead of panicking in scheme/syscall handlers.

## BlueOS

- **Architectures and QEMU topology**:
  - `riscv64` (`board = "qemu_riscv64"`): `qemu-system-riscv64 -machine virt -bios none -global virtio-mmio.force-legacy=false -m 256 -smp 1 -nographic -serial stdio -kernel kernel.all`, optional worker-private `64 MiB` FAT32 `blueos.img` via `virtio-blk-device` (ARM/AArch64 boards follow the same GN/Ninja single-ELF model).
- **Clean build config (`blueos.toml`) and artifacts**:
  - Copy canonical `config/blueos/blueos.toml` (when present, or the clean BlueOS build TOML) into `<hash>/blueos.toml` (`kcov = false`, `kasan = false`, `lto = false`, `board = "qemu_riscv64"`, `build_type = "debug"`). Built via `gnrt sync --all` (`RUSTUP_TOOLCHAIN` and `RUSTFLAGS` unset for `riscv64-vivo-blueos` under `BLUEOS_SYSROOT`), `gn gen`, and `ninja`, producing unstripped `kernel.all` and `kernel.bin`.
- **Fuzzing patch stack versus clean upstream BlueOS**:
  - BlueOS runs in a single address space without an MMU, dynamic ELF loader, `fork()`, or guest SSH (`repro_no_c = true`). Fuzzing patches (`97d5d25531ec`) add `apps/syz_runner` (`libblueos_executor.a`, `__syz_data_start` at `0x85000000`), `net/rpc_sock.rs`, wait-free KCOV, no-MMU KASAN (`--append kasan_selftest`), and `qemu_riscv64` FDT/VirtIO MMIO + TLSF + `mm::uaccess` + VFS/net hardening.
- **Standalone clean-kernel reproducer execution**:
  - Create a minimal `apps/<repro_app>/` target (`BUILD.gn`, `app.conf` with `CONFIG_ENABLE_SYSCALL=y`, `CONFIG_ENABLE_VFS=y`, `CONFIG_ENABLE_NET=y`, and `src/main.rs` or `-march=rv64imac -mabi=lp64 -mcmodel=medany` C helper) in a temporary copy/`git worktree` of clean `kernel/blueos`, build `ninja -C <gn_out> <repro_app>`, save `repro.rs`/`repro.c` and `repro.sh` in `<hash>/`, and boot `qemu-system-riscv64 ... -kernel <repro_app_elf>`.
- **Symbolization and patch rules**:
  - Symbolize with `-os=blueos -arch=riscv64 -kernel_obj="$KERNEL_DIR" -kernel_src="$KERNEL_DIR"` (`KernelObject = "kernel.all"`). Validate raw syscall pointers/lengths explicitly on no-MMU boards and return negative errnos instead of `debug_assert!` or unchecked downcasts.

## Linux

- **Architectures and QEMU topology**:
  - `x86_64` (`arch/x86/boot/bzImage`), `arm64` (`arch/arm64/boot/Image`), `riscv64` (`arch/riscv/boot/Image`), `arm` (`arch/arm/boot/zImage`).
  - Booted directly via QEMU `-kernel` over a `-snapshot` Debian/Ubuntu image (`scripts/linux/qemu.sh`, `-append "root=/dev/sda console=ttyS0 ftrace_dump_on_oops"`, forwarded SSH port).
- **Clean build config (`linux.config` / `.config`) and artifacts**:
  - Copy clean `kernel/linux/.config` (or `config/linux/linux.config` when present) into `<hash>/linux.config` (or `<hash>/.config`). Keep `CONFIG_DEBUG_INFO=y` (`CONFIG_DEBUG_INFO_DWARF_TOOLCHAIN_DEFAULT=y`) so unstripped `kernel/linux/vmlinux` symbolizes inline frames accurately.
- **Fuzzing config versus clean upstream Linux**:
  - Fuzzing builds enable `CONFIG_KCOV=y`, `CONFIG_KASAN=y`, `CONFIG_KCSAN=y`, `CONFIG_KMSAN=y`, `CONFIG_UBSAN=y`, `CONFIG_PROVE_LOCKING=y` (`lockdep`), `CONFIG_DEBUG_KMEMLEAK=y`, `CONFIG_FAULT_INJECTION=y`, and wide subsystem/netdev/USB gadget (`dummy_hcd` / `raw-gadget`) / `tun` / `/dev/loop*` (`CONFIG_BLK_DEV_LOOP=y`) surfaces.
  - Pure UAFs, small slab OOB reads, uninitialized reads (`KMSAN`), data races (`KCSAN`), or lock-order inversions (`lockdep`) may remain silent on a `defconfig` build without sanitizers or `PROVE_LOCKING` unless enabled in the tested `.config` or triggered via observable corruption/oops; document exact required `CONFIG_*` symbols in `README.md`.
- **Standalone clean-kernel reproducer execution**:
  - Compile standalone C (`gcc -static -pthread -O2`, or cross-compiler `<arch>-linux-gnu-gcc -static -pthread -O2`) and run via `scripts/linux/exec-c.sh` (or run `.syz` via `scripts/linux/exec-syz.sh` with worker-isolated SSH/QMP ports). Note that `/dev/loop*` IS native on upstream Linux whenever `CONFIG_BLK_DEV_LOOP=y`.
- **Subsystem maintainer branch verification (`MAINTAINERS` `T:`)**:
  - Before sending any upstream bug report (`linux-bug-report-email`) or bug fix (`linux-patch`), look up the faulting file(s)'s `T:` Git tree and branch via `(cd "$WORKSPACE/kernel/linux" && ./scripts/get_maintainer.pl --no-email --no-l --no-rolestats --sections --letters=T -f <faulting-file>)`, ignoring the catch-all `THE REST` (`torvalds/linux.git`) entry when a specific subsystem tree exists (rewrite `git://git.kernel.org/` to `https://git.kernel.org/` if port 9418 is blocked; inspect `git ls-remote --heads` when `T:` omits an explicit branch; fall back to latest `torvalds/linux` `master` / `linux-next` or `mm-unstable` when no subsystem Git tree exists).
  - Fetch into a dedicated ref using a leading `+` refspec (`+refs/heads/${BRANCH}:refs/remotes/maint-${SUBSYS}/${BRANCH}`) to tolerate routinely rebased dev branches, check out a detached worktree under `.workdir/linux/trees/` (leaving `kernel/linux` clean and avoiding `make cleanrepro`), build via `LINUX_SRC="$MAINT_TREE" make linux`, boot via `scripts/linux/qemu.sh -k "$MAINT_TREE"`, run via `scripts/linux/exec-c.sh` / `exec-syz.sh` (`--ssh-port`), and symbolize via `scripts/linux/symbolize.sh -s "$MAINT_TREE" -k "$MAINT_TREE" -l "$ISSUE_DIR/kernel.log" --output "$ISSUE_DIR/report"`.
  - If the bug is already fixed on the maintainer branch, cite the fixing commit `<sha12> ("subject")` in `README.md`, omit any redundant proposed diff, and do not report or submit a patch upstream.
- **Symbolization and patch rules**:
  - Symbolize with `scripts/linux/symbolize.sh -l "$ISSUE_DIR/kernel.log" --output "$ISSUE_DIR/report"` (passing `-s "$MAINT_TREE" -k "$MAINT_TREE"` when symbolizing a `MAINTAINERS` branch worktree, or invoking `"${SYZKALLER_DIR:-./syzkaller}/bin/syz-symbolize" -os=linux -arch=<amd64|arm64|riscv64|arm> -kernel_obj="$TARGET_TREE" -kernel_src="$TARGET_TREE" "$ISSUE_DIR/kernel.log" | tr -d '\r' >"$ISSUE_DIR/report"`).
  - Respect UAPI/ABI, RCU grace periods, lockdep ordering, `GFP_KERNEL` vs `GFP_ATOMIC` context, and refcount lifetimes; verify diffs with `git -C "$TARGET_TREE" apply --check` and `(cd "$TARGET_TREE" && ./scripts/checkpatch.pl --strict --no-signoff - < patch.diff)` against the verified `MAINTAINERS` branch worktree.

## Android

- **Architectures and virtual/physical topology**:
  - `arm64` (`linux/arm64`), `x86_64` (`linux/amd64`), `arm` (`linux/arm`).
  - Virtual execution via **Cuttlefish** (`launch_cvd -daemon -kernel_path=$GKI_DIST/bzImage -initramfs_path=$GKI_DIST/initramfs.img --base_instance_num=$INSTANCE_NUM`) or Android Emulator / QEMU (`type: "adb"` or `"cuttlefish"`); physical board execution over USB `adb` + hardware UART / Suzy-Q serial cable (`boot_service: "systemui"` or `"servicemanager"`).
- **Clean build config (`android.config` / `.config`) and artifacts**:
  - Copy the canonical GKI/vendor clean `.config` fragment or resolved config into `<hash>/android.config` (or `<hash>/.config`). Build clean GKI without `_kasan` (`BUILD_CONFIG=common/build.config.gki.aarch64` or `build.config.gki.x86_64`, or Bazel `tools/bazel run //common:kernel_aarch64_dist`), producing `Image`/`bzImage`, `initramfs.img` (with vendor modules matching the kernel ABI), and unstripped `vmlinux`.
- **Fuzzing build versus clean GKI / Android userland**:
  - Fuzzing builds use `build.config.gki_kasan.*` + `build.config.virtual_device_kasan.*`, `adb root`, `debugfs` mounted at `/sys/kernel/debug`, and permissive SELinux or root `/data/fuzz` execution.
  - Android-specific subsystems include Binder (`/dev/binder`, `/dev/hwbinder`, `/dev/vndbinder`), DMA-BUF heaps (`/dev/dma_heap/system`, legacy `/dev/ion`), Ashmem, `incfs`, `f2fs`, and vendor HAL/driver modules. Check whether reproduction requires root vs untrusted app SELinux domain (`setenforce 0` vs `enforcing`).
- **Standalone clean-kernel reproducer execution**:
  - Cross-compile standalone C with Android NDK clang (`aarch64-linux-android34-clang` or `x86_64-linux-android34-clang -static -pthread -O2` against bionic; avoid glibc toolchains), push via `adb -s "$ADB_SERIAL" push repro /data/local/tmp/repro && adb -s "$ADB_SERIAL" shell chmod 755 /data/local/tmp/repro`, and run over `adb -s "$ADB_SERIAL" shell /data/local/tmp/repro`.
  - Capture kernel logs from `cuttlefish/instances/cvd-${INSTANCE_NUM}/kernel.log`, hardware UART serial, or post-reboot `/sys/fs/pstore/console-ramoops*` (prefer serial/`pstore` over `adb logcat -b kernel` or `dmesg -w`, which drop tail lines on hard panics).
- **Symbolization and patch rules**:
  - Symbolize with `-os=linux -arch=<arm64|amd64|arm> -kernel_obj="$GKI_DIST" -kernel_src="$WORKSPACE/kernel/android"` (`vmlinux` in `$GKI_DIST`). Follow upstream Linux + Android GKI KMI symbol stability and `scripts/checkpatch.pl --strict`, and when an Android GKI bug is destined for upstream LKML reporting or fixing, verify it against the corresponding Linux `MAINTAINERS` `T:` subsystem branch first.

## FreeBSD

- **Architectures and QEMU topology**:
  - `amd64` (`x86_64`), `arm64`, `riscv64` (`qemu-system-x86_64` via `scripts/freebsd/qemu.sh` with `-snapshot`, forwarded `--ssh-port`, `--qmp-port`, `--monitor-port`, or FreeBSD `bhyve`).
  - Unlike Linux `-kernel`, FreeBSD boots `/boot/kernel/kernel` from inside the UFS/ZFS VM disk image (`console="comconsole"` and `autoboot_delay="-1"` in `/boot/loader.conf`).
- **Clean build config (`freebsd.config`) and artifacts**:
  - Copy canonical `config/freebsd/freebsd.config` (or clean `GENERIC` / `INVARIANT` config without `COVERAGE`/`KCOV`/`KASAN`) into `<hash>/freebsd.config`.
  - Cross-build via `make freebsd` (`scripts/freebsd/build.sh` -> `kernel/freebsd/build/dist/boot/kernel` containing unstripped `kernel.full`), and install into a QCOW2 copy-on-write overlay (`scripts/freebsd/install-kernel.py -i image/freebsd/freebsd.qcow2 -o repro/freebsd-clean.qcow2`) so `image/freebsd/freebsd.qcow2` stays untouched.
- **Fuzzing config versus clean FreeBSD**:
  - `SYZKALLER` configs layer `options COVERAGE`, `options KCOV`, `options KASAN`, `options DIAGNOSTIC`, `options TCPHPTS`, and `options RATELIMIT` onto `GENERIC` (which on `-CURRENT` includes `INVARIANTS` and `WITNESS`, whereas `-RELEASE` `GENERIC` disables `INVARIANTS`/`WITNESS` and `KASSERT`s!). Note whether a crash is a `KASSERT`/`WITNESS` assertion vs an unconditional trap/panic.
- **Standalone clean-kernel reproducer execution**:
  - On a Linux host, convert `.syz` via `scripts/freebsd/prog2c.sh -f "$ISSUE_DIR/repro.syz" -o "$ISSUE_DIR/repro-mod.c"` (which shims `syz-prog2c`'s `cant-build-freebsd-on-linux` preprocessor check to GNU `cpp` without `-build`), then boot `scripts/freebsd/qemu.sh -i repro/freebsd-clean.qcow2` with worker-unique ports and compile/run inside the FreeBSD guest via `cc -O2 -pthread` (`scripts/freebsd/exec-c.sh`) or `scripts/freebsd/exec-syz.sh`. Route disk-image mounts via FreeBSD `mdconfig -a -t vnode -f image.raw` (`/dev/md0`).
- **Symbolization and patch rules**:
  - Capture stdout directly (`"${SYZKALLER_DIR:-./syzkaller}/bin/syz-symbolize" -os=freebsd -arch=amd64 -kernel_obj="$KERNEL_OBJ_DIR" -kernel_src="$WORKSPACE/kernel/freebsd" "$ISSUE_DIR/kernel.log" | tr -d '\r' >"$ISSUE_DIR/report"`, where `$KERNEL_OBJ_DIR` contains `kernel.full`).
  - Adhere strictly to FreeBSD `style(9)` (tabs, declarations at block top, no `//` comments in C), `WITNESS` lock order (`mtx`, `sx`, `rwlock`, `rmlock`, `epoch`), `M_NOWAIT` vs `M_WAITOK` allocation context, and `refcount(9)` / UMA ownership.

## OpenBSD

- **Architectures and VM topology**:
  - `amd64`: booted from FFS disk image (`/bsd` installed into the root partition and `/var/db/kernel.SHA256` updated) under `qemu-system-x86_64 -snapshot` (via `tools/create-openbsd-image.sh` + `bin/syz-build -os openbsd`) or OpenBSD `vmd(8)`.
- **Clean build config (`openbsd.config`) and artifacts**:
  - Copy canonical `config/openbsd/openbsd.config` (when present, or clean `GENERIC.MP` without `pseudo-device kcov 1` or sanitizer instrumentation) into `<hash>/openbsd.config`.
  - Kernel builds (`sys/arch/amd64/compile/<CONF>/obj`) produce bootable `bsd` (installed at `/bsd` inside a disposable copy of the VM image—never direct-booted via QEMU `-kernel`) and unstripped `bsd.gdb` (`KernelObject = "bsd.gdb"`).
- **Fuzzing config versus clean OpenBSD**:
  - Fuzzing `SYZKALLER` configs include `arch/amd64/conf/GENERIC.MP` plus `pseudo-device kcov 1` and debug options `KQUEUE_DEBUG`, `SPLASSERT_WATCH`, `VFSLCKDEBUG`, `WITNESS`, `WITNESS_LOCKTRACE`, and `WITNESS_WATCH`.
  - Configure `/etc/sysctl.conf` with `ddb.panic=0` (or unattended trace dump), `ddb.console=1`, `ddb.max_line=0`, and `ddb.max_width=0` so panics print complete unpaginated `Starting stack trace...` backtraces to serial without hanging at an interactive `ddb>` `--db_more--` prompt.
- **Standalone clean-kernel reproducer execution**:
  - Compile standalone C inside the OpenBSD guest (or cross-compile against `SOURCEDIR_OPENBSD` sysroot with `clang --sysroot=... -pthread -O2`), copy via `scp` (`PermitRootLogin without-password`), and run over `ssh`. Attach crafted filesystem images via `vnconfig vnd0 disk.img` (`/dev/vnd0a` / `/dev/vnd0c`) and detach with `vnconfig -u vnd0`.
- **Symbolization and patch rules**:
  - Symbolize with `-os=openbsd -arch=amd64 -kernel_obj="$OPENBSD_OBJ_DIR" -kernel_src="$WORKSPACE/kernel/openbsd"` (`bsd.gdb` inside `$OPENBSD_OBJ_DIR`). Follow OpenBSD `style(9)` (KNF), `KERNEL_LOCK()` / `NET_LOCK()` / `rwlock` / `mutex` discipline, `pledge(2)` / `unveil(2)` invariants, and `copyin`/`copyout`/`copyinstr` bounds.

## NetBSD

- **Architectures and QEMU topology**:
  - `amd64`: booted from `/netbsd` inside a raw/QCOW2 disk image under `qemu-system-x86_64 -snapshot -serial stdio` via `scripts/netbsd/qemu.sh` (`wd0`/`dk0` root on IDE `-hda`, `e1000`/`wm0` or `virtio-net-pci`/`vioif0` networking with `hostfwd`, `virtio-rng-pci`).
- **Clean build config (`netbsd.config`) and artifacts**:
  - Copy canonical `config/netbsd/netbsd.config` (or clean `GENERIC` without `KCOV` / `KASAN=1` / `KCSAN` / `KMSAN`) into `<hash>/netbsd.config`.
  - Cross-built from Linux via `make netbsd` (`scripts/netbsd/build.sh` running `./build.sh -m amd64 -U -u -T <tools> -O <obj> -V MKCTF=no tools kernel.gdb=<CONF>`), producing bootable `netbsd` (installed at `/netbsd` inside a QCOW2 overlay via `scripts/netbsd/install-kernel.py` with `/fastboot`) and debug symbol image `netbsd.gdb` (`KernelObject = "netbsd.gdb"`).
- **Fuzzing config versus clean NetBSD**:
  - Fuzzing `SYZKALLER` configs enable `DEBUG`, `LOCKDEBUG`, `makeoptions KASAN=1` + `options KASAN` + `no options SVS` + `POOL_QUARANTINE` + `KASAN_PANIC` (or `KCSAN`/`KMSAN`/`KUBSAN`), `KCOV`, `FAULT`, and `pseudo-device vhci`. Note that stock NetBSD `GENERIC` already enables `options DIAGNOSTIC` (`KASSERT`).
  - Ensure `sysctl` sets `ddb.lines=0`, `ddb.maxwidth=0`, and either `ddb.onpanic=0` (unattended traceback + reboot) or `ddb.onpanic=1` + `ddb.commandonenter="show registers;bt;show panic;ps;show all locks"` so panics emit full DDB tracebacks (`at netbsd:<func>+0x...`) to serial console.
- **Standalone clean-kernel reproducer execution**:
  - Convert `.syz`/`.prog` via `scripts/netbsd/prog2c.sh` and compile C reproducers inside the NetBSD VM with `cc -O2 -pthread` via `scripts/netbsd/exec-c.sh` (or cross-compile with `scripts/netbsd/exec-c.sh --cross` using `$TOOLS/bin/x86_64--netbsd-gcc --sysroot=$DEST`), or run `.syz` via `scripts/netbsd/exec-syz.sh`. Attach crafted raw disk images via `vndconfig vnd0 disk.img` (`/dev/vnd0a` / `/dev/vnd0d`) and detach with `vndconfig -u vnd0`.
- **Symbolization and patch rules**:
  - Symbolize with `scripts/netbsd/symbolize.sh -s "$WORKSPACE/kernel/netbsd" -l "$ISSUE_DIR/kernel.log" --output "$ISSUE_DIR/report"` (or `syz-symbolize -os=netbsd -arch=amd64 -kernel_obj="$NETBSD_OBJ_DIR" -kernel_src="$WORKSPACE/kernel/netbsd"`, where `$NETBSD_OBJ_DIR` contains `netbsd.gdb`). Follow NetBSD KNF (`share/misc/style`: unparenthesized `return`, `SET_ERROR()` where appropriate), `kmem(9)` (`KM_SLEEP` vs `KM_NOSLEEP`), `pool_cache(9)` (`PR_WAITOK` vs `PR_NOWAIT`), `mutex(9)`/`rwlock(9)`/`pserialize(9)`/`psref(9)` rules, and `copyin`/`copyout` checks.

## Fuchsia

- **Architectures and emulator topology**:
  - `x64` (`fuchsia/amd64`), `arm64` (`fuchsia/arm64`), and `riscv64`, running the **Zircon** C++/Rust microkernel (`zircon.elf` / `vmzircon` / `physzircon`), userspace FIDL/driver components, and optionally the **Starnix** Rust Linux-ABI runner (`//src/starnix/kernel` or legacy `//src/proc/bin/starnix`, fuzzed via `target: "linux/amd64"`, `type: "starnix"`).
  - Booted via `kia qemu fuchsia`, `ffx emu start --headless`, or QEMU directly (`linux-x86-boot-shim.bin` / `qemu-boot-shim.bin` / legacy `multiboot.bin` + SSH-authorized `fuchsia-ssh.zbi` via `zbi --entry data/ssh/authorized_keys=...` + unpacked/extended `fxfs.blk` or legacy `fvm.blk` via `kia create-image fuchsia`).
- **Clean build config (`args.gn` / `fuchsia.gn`) and artifacts**:
  - Copy canonical `out/<arch>/args.gn` (or `config/fuchsia/fuchsia.toml` / `fuchsia.gn`) into `<hash>/args.gn` (or `<hash>/fuchsia.gn`), configured via `kia build fuchsia` or `fx --dir out/<arch> set core.<x64|arm64> --with //bundles/tools` (adding Starnix targets for Starnix issues) **without** `--variant=kasan` / `--variant=kasan-sancov` or `//src/testing/fuzzing/syzkaller`.
  - Unstripped Zircon symbol ELF is staged as `zircon.elf` (`out/<arch>/syzkaller/obj/zircon.elf`, decompressed via `llvm-objcopy --decompress-debug-sections` from `vmzircon.with-tests` / `vmzircon` / `physzircon`, `KernelObject = "zircon.elf"`).
- **Fuzzing build versus clean Fuchsia**:
  - Fuzzing builds enable `--variant=kasan` or `--variant=kasan-sancov`, embed `//src/testing/fuzzing/syzkaller` (`syz-executor`), may apply local `sancov` patches, and (for Starnix) build syzkaller with `SYZ_STARNIX_HACK=1`. Note that `pkg/report/fuchsia.go` ignores plain userspace Rust `panic::` lines unless they trigger a Zircon `ZIRCON KERNEL PANIC` / `ZIRCON KERNEL OOPS` / `ASSERT FAILED at` or `STARNIX KERNEL PANIC`.
- **Standalone clean-kernel reproducer execution**:
  - For Zircon syscall/FIDL bugs, cross-compile a standalone C/C++ binary against the Fuchsia sysroot (`kia exec fuchsia` or `clang --target=x86_64-unknown-fuchsia --sysroot=... -lzircon`) or a Zircon core-test (`fx core-tests`), copy/run over SSH (or `fx ssh` / `ffx target ssh`), and capture serial console logs.
  - For Starnix Linux-ABI bugs, compile a static Linux binary (`gcc -static -pthread -O2`) and run it inside a Starnix container via `ffx component` / `adb` / `fx ssh`.
- **Symbolization and patch rules**:
  - Symbolize Zircon kernel panics (`RIP: 0x...`, `bt#...`, or `{{{bt:...}}}` markup) with `kia symbolize fuchsia -log "$ISSUE_DIR/kernel.log" -output "$ISSUE_DIR/report"` (using `syz-symbolize -os=fuchsia` against decompressed `zircon.elf`), or `kia symbolize fuchsia -fuchsia-symbolizer` (`FUCHSIA_ANALYTICS_DISABLED=1` + `host_x64/symbolizer --build-id-dir=out/<arch>/.build-id` / `ffx debug symbolize`).
  - Respect Zircon C++ (`fbl::AllocChecker`, `Guard<Mutex>` / `TA_REQ` / `TA_EXCL`, `user_in_ptr` / `user_out_ptr`, `ZX_RIGHT_*` checks) and Zircon Rust (`arch_rs::r#yield()` instead of `spin_loop()`, fallible `kalloc::Box`, strict provenance, deferred drop, `<=100`-col wrap) invariants, syscall struct versioning, and Starnix `Locked<L>` ordering.
