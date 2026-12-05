---
name: issue-repro
description: >-
  Triage and merge syzkaller crash outputs into hash-keyed issue directories,
  construct or adapt standalone C, Rust, rootfs, and disk-image reproducers on
  clean upstream kernels without fuzzing harnesses or sanitizers, capture serial
  or device kernel logs and symbolized crash reports, write plain-language
  root-cause README.md reports with git-apply-verified patches, and execute
  parallel sharded verification across ArceOS, RuxOS, Asterinas, RedoxOS,
  BlueOS, Linux, Android, FreeBSD, OpenBSD, NetBSD, and Fuchsia.
---

# Kernel Issue Reproduction and Triage

## Overview

Use this skill to turn raw syzkaller fuzzing outputs into self-contained, independently verified `<hash>/` reproduction and root-cause packages on clean upstream kernel checkouts across eleven kernel families: **ArceOS (`arceos`)**, **RuxOS (`ruxos`)**, **Asterinas (`asterinas`)**, **RedoxOS (`redoxos`)**, **BlueOS (`blueos`)**, **Linux (`linux`)**, **Android (`android`)**, **FreeBSD (`freebsd`)**, **OpenBSD (`openbsd`)**, **NetBSD (`netbsd`)**, and **Fuchsia (`fuchsia`)**.

It complements per-OS bugfix and upstream reporting skills:

- **Kernel bugfix and patch skills** (`linux-patch`, `freebsd-kernel-bugfix`, `openbsd-kernel-bugfix`, `asterinas-kernel-bugfix`): Use when applying a patch into `kernel/<os>`, rebuilding and installing the patched kernel, proving in QEMU or `syz-crush` that the reproducer no longer triggers the crash, and exporting verified patch files.
- **Upstream reporting skills** (`linux-bug-report-email`, `asterinas-bug-report`): Use when turning a verified `<hash>/` package into an upstream LKML bug report email or GitHub issue.

Consult these bundled resources as needed:

- [os-profiles.md](./references/os-profiles.md): Concrete architectures, VM/device backends, canonical config filenames, fuzzing-vs-clean kernel differences, standalone reproducer injection, `syz-symbolize` flags, and patch conventions for all eleven kernels.
- [clean-repro-playbooks.md](./references/clean-repro-playbooks.md): Playbooks for missing fuzz-only devices (`/dev/loop*`, `mdconfig`, `vnconfig`, `vndconfig`), boot-time parsers, concurrency/atomic-mode/lockdep/WITNESS triggers, allocator OOM tuning, cross-compilation, and honest documentation of non-reproducible clean variants.
- [audit_issue_dir.py](./scripts/audit_issue_dir.py): Automated validator for single `<hash>/` directories or entire `.workdir/<os>/issue-analysis` batches across all eleven OSes.

## Standard Workspace and Issue Directory Convention

Map raw fuzzing outputs from `.workdir/<os>/out` (`crashes/`, `repro/`, `csum.csv`) into `.workdir/<os>/issue-analysis/<hash>/` (or a user-specified issue root). Every completed `<hash>/` folder must be writable and self-contained:

- `description`: Single-line crash title archived from the original fuzzing crash.
- **Canonical clean build configuration** (exact byte-for-byte copy of the clean target config):
  - `<os>.toml` for TOML-configured Rust kernels (`arceos.toml`, `ruxos.toml`, `asterinas.toml`, `redoxos.toml` or `redox.toml`, `blueos.toml`).
  - `<os>.config` or `.config` for Kconfig and BSD `config(8)` kernels (`linux.config` / `.config`, `android.config` / `.config`, `freebsd.config`, `openbsd.config`, `netbsd.config`).
  - `args.gn` or `fuchsia.gn` for GN-configured Fuchsia/Zircon builds.
- `repro.*`: Original reproducers (`repro.c`, `repro.syz`, `repro.prog`) preserved intact, plus clean-kernel adaptations (`repro-mod.c`, `repro.rs`, `repro.sh`) and all supporting `.img` images, rootfs overlays, or `gen_*.py` generators stored inside `<hash>/` (never in `/tmp/`).
- `kernel.log`: Genuine serial console, Cuttlefish/`pstore`, or `ffx` log output captured from the clean upstream kernel run.
- `report`: CR-free symbolized crash report produced by `syz-symbolize` stdout capture (or `ffx debug symbolize` + `syz-symbolize` on Fuchsia) against the clean unstripped kernel object.
- `README.md`: Plain-language root-cause analysis, copy-pasteable reproduction commands, and a minimal `git apply --check`-verified unified `diff`.

## Crash Triage and Merge Discipline

Never modify or delete raw `.workdir/<os>/out` fuzzing artifacts, shared `kernel/<os>` trees, or base `image/<os>` files during triage:

- **Filter harness noise via `csum.csv`**: Exclude `status=invalid` crash hashes (VM/SSH/ADB/RPC timeouts, userspace `SYZFAIL:` setup errors, truncated empty `panic:` lines, `lost connection`, and serial-interleaved duplicates) from `.workdir/<os>/issue-analysis/`, recording every excluded hash, status, title, and duplicate mapping in `repro/invalid-excluded.tsv`.
- **Screen auto-reproducers before importing**: Check `<fuzz-out>/repro/<hash>/log*/repro.log` (`repro crashed as`) against `<hash>/description`. Skip mismatched OOM/fork-bomb or harness false positives, rescue cross-matched reproducers into the `<hash>/` folder whose exact crash title they actually triggered, and log provenance in `repro/manifest.tsv`.
- **Preserve manual files and normalize permissions**: Run `chmod -R u+w <issues-root>/<hash>` so read-only archives become writable. Never overwrite existing `repro.c`, `repro-mod.c`, `repro.syz`, `.img`, or `README.md` files, and never dump bulk raw `log*` / `report*` histories into `<hash>/`.
- **Copy canonical build config and shard evenly**: Copy the canonical clean config (`config/<os>/...` when present, or the clean target build config) into every `<hash>/` folder, logging any prior config delta alongside `hash`, `origin`, `has_repro_c`, `has_repro_syz`, `existing_log_or_report`, and `description` in `repro/manifest.tsv`. Distribute issues lacking a working C reproducer evenly across `repro/shards/shard-*.txt` so manual construction does not bottleneck a single worker.

## Clean Target Kernel Preparation and Execution Models

Confirm `kernel/<os>` is checked out at a clean upstream commit (`git -C kernel/<os> status --porcelain` empty) and built without fuzzing-only coverage/runner patches while retaining debug symbols. Follow [os-profiles.md](./references/os-profiles.md) for the target OS's execution family:

- **Direct `-kernel` Linux-ABI VMs (`linux`)**:
  - Boot freshly built `bzImage` / `Image` directly via QEMU `-kernel` over a `-snapshot` Debian/Ubuntu disk (`scripts/linux/qemu.sh` with `console=ttyS0 ftrace_dump_on_oops`).
  - Execute standalone binaries or `.syz` programs over SSH (`scripts/linux/exec-c.sh` / `scripts/linux/exec-syz.sh`).
- **Disk-booted full VMs (`asterinas`, `freebsd`, `openbsd`, `netbsd`, `redoxos`)**:
  - Install the clean kernel into a sparse image copy or QCOW2 copy-on-write overlay (`bzImage` via `scripts/asterinas/install-kernel.sh`; `/boot/kernel` via `scripts/freebsd/install-kernel.py`; `/bsd` on OpenBSD; `/netbsd` on NetBSD; `/usr/lib/boot/kernel` in `redox.img` with QMP `--auto-boot` on RedoxOS) so base images stay untouched.
  - Boot with `-snapshot` and configure unattended serial backtraces (`ddb.panic=0` + `ddb.max_line=0` on OpenBSD; `ddb.onpanic=1` + `ddb.lines=0` + `ddb.commandonenter` on NetBSD; KDB backtraces on FreeBSD) before running reproducers over SSH.
- **Android virtual and physical targets (`android`)**:
  - Boot clean GKI / vendor `bzImage` or `Image` + `initramfs.img` under Cuttlefish (`launch_cvd -daemon -kernel_path=... -initramfs_path=...`), QEMU/AVD, or `adb`-attached hardware.
  - Cross-compile static bionic binaries with Android NDK `clang`, run via `adb -s "$ADB_SERIAL" push repro /data/local/tmp/ && adb -s "$ADB_SERIAL" shell`, and capture `cuttlefish/instances/cvd-*/kernel.log`, UART serial, or `/sys/fs/pstore/console-ramoops*`.
- **Component and ZBI microkernels (`fuchsia`)**:
  - Build clean `core.<x64|arm64>` (or `workstation_eng` with `//src/proc/bin/starnix`) via `fx set` + `fx build` without `--variant=kasan`, inject SSH keys into `fuchsia-ssh.zbi`, boot via `ffx emu` or QEMU (`multiboot.bin` + `zbi` + extended `fvm.blk`/`fxfs`), and run Zircon/FIDL or Starnix binaries via `fx ssh` / `ffx target ssh`.
- **Unikernels, LibOSes, and no-MMU RTOSes (`arceos`, `ruxos`, `blueos`)**:
  - Build clean `kernel.elf` / `kernel.bin` / `kernel.all` without KCOV, KASAN, or in-kernel `syz-executor` / `syz_runner` hooks.
  - Deliver musl PIE binaries via worker-private `virtio-9p` rootfs + `-append ";/bin/repro;"` (`-mno-red-zone` on `x86_64` RuxOS), or link minimal C/Rust POSIX/RTOS apps in an isolated build copy (`A=...` on ArceOS; GN/Ninja `apps/<repro_app>` on BlueOS).

## Reproducer Construction and Clean-Kernel Adaptation

Test existing `repro.c`, `repro.syz`, or `repro.prog` first. Convert `.syz`/`.prog` inputs using `${SYZKALLER_DIR:-./syzkaller}/bin/syz-prog2c` with matching `-os` and `-arch` flags (on Linux hosts targeting FreeBSD, use `scripts/freebsd/prog2c.sh` and compile inside the FreeBSD VM). Keep original `repro.*` files untouched and save clean adaptations as `repro-mod.c`, `repro.rs`, or `repro.sh` inside `<hash>/`.

Consult [clean-repro-playbooks.md](./references/clean-repro-playbooks.md) and [os-profiles.md](./references/os-profiles.md) when adapting fuzzing reproducers to clean upstream kernels:

- **Disk-image and pseudo-device routing**: Inflate `syz_mount_image` / `syz_read_part_table` images into `<hash>/*.img` and attach them via clean mechanisms (`/dev/loop*` when `CONFIG_BLK_DEV_LOOP=y` on Linux/Android, `--scratch-ext2`/`--scratch-exfat` on Asterinas, `mdconfig -a -t vnode` on FreeBSD, `vnconfig vnd0` on OpenBSD, `vndconfig vnd0` on NetBSD, or `virtio-blk` scratch drives on ArceOS/RuxOS/BlueOS).
- **Boot-time, concurrency, and OOM triggers**: Poll `kernel.log` directly for early-boot partition/mount panics; pair unfaulted user pages or COW mappings with targeted lock contenders across `--smp 2` for atomic-mode, lockdep, `WITNESS`, or `LOCKDEBUG` bugs; and pre-fault anonymous RAM in buddy-order steps under matching VM memory limits for `NoMemory` / OOM bugs.
- **Target ABI and environment gotchas**: Relocate RuxOS `MAP_FIXED` addresses to upper-half user space with `-mno-red-zone` on `x86_64`, place Redox `mmap` files on `/root` instead of `/tmp`, account for Android SELinux (`setenforce 0` vs unprivileged app domain) and Binder/DMA-BUF nodes, and strip unrelated calls hitting clean-tree `todo!()` sites.
- **Honest handling of non-reproducible clean variants**: When a crash is proven fuzz-patch-only, sanitizer-only (`KASAN`/`KCSAN`/`KMSAN`), or guest-init-specific, **never** fake `kernel.log` or forge a `TITLE:` header—capture genuine clean logs, prove unreachability in source, and still document and patch any underlying upstream bug.

## Log Capture and Symbolization

Symbolize `kernel.log` with `${SYZKALLER_DIR:-./syzkaller}/bin/syz-symbolize` (build via `make -C "${SYZKALLER_DIR:-./syzkaller}" symbolize` if missing) against the clean directory containing the unstripped kernel object (`vmlinux` on `linux`/`android`/`asterinas`/`arceos`/`ruxos`, `kernel.full` on `freebsd`, `bsd.gdb` on `openbsd`, `netbsd.gdb` on `netbsd`, `kernel.all` on `redoxos`/`blueos`, `zircon.elf` on `fuchsia`). Never rely on `-outdir` alone (which writes unsymbolized files before `Symbolize`); capture stdout directly so `report` retains its `TITLE:` header:

```bash
"${SYZKALLER_DIR:-./syzkaller}/bin/syz-symbolize" \
    -os="$TARGET_OS" \
    -arch="$TARGET_ARCH" \
    -kernel_obj="$KERNEL_OBJ_DIR" \
    -kernel_src="$WORKSPACE/kernel/$OS_NAME" \
    "$ISSUE_DIR/kernel.log" \
    | tr -d '\r' >"$ISSUE_DIR/report"

head -n 5 "$ISSUE_DIR/report"
```

Verify `head -n 1 "$ISSUE_DIR/report"` matches `TITLE: $(cat "$ISSUE_DIR/description")` (on Fuchsia logs with `{{{reset}}}` markup, pipe through `ffx debug symbolize` when needed; document any serial-interleaved `description` or clean non-reproducibility in `README.md`).

## Report and Patch Verification Specification

Write `<hash>/README.md` in plain language readable without prior subsystem familiarity:

- **Reproduction status**: Clean kernel version/commit tested, deterministic hit rate (or source-proven clean-environment non-reproducibility), and `TITLE:` match status.
- **Reproducer construction and adaptation**: Whether original `repro.*` worked as-is, how `repro-mod.c` / `repro.rs` / `.img` was constructed, and why clean adaptation was needed.
- **Crash result**: Panic or oops message and concise symbolized call stack excerpt.
- **Reproduction steps**: Copy-pasteable repo-relative build, VM/emulator boot, execution, cleanup, and symbolization commands, plus a manifest of files in `<hash>/`.
- **Root-cause analysis**: Exact relative source paths, line numbers, verbatim code excerpts, and step-by-step trace from untrusted input to the broken invariant.
- **Proposed patch**: Minimal unified `diff` obeying the target OS's coding and safety rules:
  - Zero `unsafe` in `kernel/` on Asterinas (`ostd/` boundary).
  - `scripts/checkpatch.pl --strict` compliance plus RCU/lockdep/`GFP_*` lifetimes on Linux and Android GKI.
  - `style(9)` / KNF formatting and `WITNESS` / `LOCKDEBUG` / `M_NOWAIT` / `KM_NOSLEEP` rules on FreeBSD, OpenBSD, and NetBSD.
  - Explicit Ring-0 / no-MMU pointer bounds on RuxOS, ArceOS, and BlueOS; `UserSlice` and scheme error returns on RedoxOS; Zircon `user_in_ptr`/`user_out_ptr` and handle-rights validation on Fuchsia.

Verify every proposed patch non-destructively via stdin without mutating `kernel/<os>`:

```bash
git -C "$WORKSPACE/kernel/$OS_NAME" apply --check < patch.diff
```

## Parallel Sharded Execution and Independent QA

When running multiple workers and QA verifiers concurrently on one host:

- **Isolate all per-worker endpoints**: Assign unique `--ssh-port`, `--qmp-port`, `--monitor-port`, explicit `--vsock-cid`, Cuttlefish `--base_instance_num` / `ADB_SERIAL`, Fuchsia isolated `ffx` daemon directories, QCOW2/sparse image overlays, and private `virtio-9p`/FAT rootfs copies:

```bash
SSH_PORT=19110
QMP_PORT=19111
MON_PORT=19112
VSOCK_CID=19110

# Launch target QEMU or emulator with worker-unique ports/paths and record its PID:
# ... start VM ... &
VM_PID=$!

# Terminate ONLY your own VM via tracked PID or worker-unique port/instance token:
kill -TERM "$VM_PID" 2>/dev/null || true
pkill -TERM -f "hostfwd=tcp:127.0.0.1:${SSH_PORT}-:22" 2>/dev/null || true
wait "$VM_PID" 2>/dev/null || true
```

- **Ban global emulator kills**: Never run unscoped `pkill qemu`, `pkill -f qemu`, `killall`, or `ffx emu stop --all`.
- **Audit before handoff**: Keep `kernel/<os>` read-only, clean up worker VMs and `/tmp` scratch files, run [audit_issue_dir.py](./scripts/audit_issue_dir.py), and hand off to an independent verifier running on a disjoint port/instance block:

```bash
python3 .agents/skills/issue-repro/scripts/audit_issue_dir.py \
    --os "$OS_NAME" \
    ".workdir/$OS_NAME/issue-analysis"
```

## Pre-Handoff Checklist

Before marking an issue directory or shard complete, verify every item:

- `<hash>/` is writable (`chmod -R u+w`) and preserves original `repro.c`, `repro.syz`, `repro.prog`, and manual files untouched.
- `<hash>/description`, canonical build config (`<os>.toml`, `<os>.config`/`.config`, or `args.gn`/`fuchsia.gn`), `repro*`, `kernel.log`, CR-free `report`, and `README.md` are all present, non-empty, and free of dangling `/tmp/` inputs.
- `report` starts with `TITLE:` matching `description` (or `README.md` proves clean-environment non-reproducibility in source).
- `README.md` explains the root cause in plain language and includes a minimal, architecture-safe unified `diff` that passes `git -C kernel/<os> apply --check`.
- All worker-spawned emulators and `/tmp` scratch directories/sockets are cleaned up, and [audit_issue_dir.py](./scripts/audit_issue_dir.py) exits zero.
