---
name: openbsd-kernel-bugfix
description: Diagnose, patch, build, install into an OpenBSD VM image, and validate OpenBSD kernel bugs, especially syzkaller reports, crash reproducers, panics, KASSERT/diagnostic assertions, uvm_fault/protection_fault traps, pool/malloc freelist corruption, WITNESS/SPLASSERT reports, use-after-free bugs, NULL dereferences, races, and regressions. Use when asked to fix an OpenBSD kernel issue and every proposed patch must be verified with `make openbsd`, `make openbsd-install`, and `./syzkaller/bin/syz-crush` (or `scripts/openbsd/qemu.sh` + `exec-c.sh`/`exec-syz.sh`).
---

# OpenBSD Kernel Bugfix

## Overview

Use this skill to keep OpenBSD kernel bug fixes narrow, evidence-driven, and verified.
Unlike Linux (`-kernel bzImage`), QEMU boots OpenBSD from `/bsd` inside the FFS root
partition of the QCOW2 disk image. After every patch, build `bsd` and `bsd.gdb` with
`make openbsd` (outputs to `kernel/openbsd/obj/`), install `bsd` into the target VM image
(preferably a QCOW2 copy-on-write overlay via `OPENBSD_OVERLAY=...` so base images remain
untouched) with `make openbsd-install`, and then run `./syzkaller/bin/syz-crush` (or
single-shot reproduction with `scripts/openbsd/qemu.sh` and `scripts/openbsd/exec-c.sh` /
`exec-syz.sh`) to verify that the reported bug no longer reproduces.

## Workflow

### Preserve the bug signal before editing

- Identify the crash title (`panic:`, `assert ... failed`, `uvm_fault:`,
  `protection_fault:`, `pool:`, `malloc:`, `witness:`), faulting subsystem, DDB stack
  trace (`Stopped at ...`), reproducer, and kernel config
  (`config/openbsd/openbsd.config`).
- When analyzing raw `syz-repro` logs (`repro.log` that aborted on Linux at
  `cant-build-openbsd-on-linux`) or raw crash logs (`log0`), rescue the reproducing
  program with `scripts/openbsd/extract-prog.py` and convert `.syz` programs to C with
  `scripts/openbsd/prog2c.sh`.
- Search the touched subsystem in `kernel/openbsd/sys/` for existing locking
  (`KERNEL_LOCK`, `NET_LOCK`, `rwlock`, `mutex`, `refcnt`, `SMR` / `srp`), pool/malloc
  ownership, `copyin`/`copyout`/`copyinstr` bounds checks, and `pledge`/`unveil`
  invariants before inventing a new pattern.
- Treat syzkaller output as a reproducer signal, not proof of root cause. Confirm the
  faulting path in source.

### Patch conservatively

- Prefer the smallest fix that addresses the proven lifetime, concurrency, validation,
  or error-handling bug.
- Follow OpenBSD `style(9)` (KNF: 8-column tabs, declarations at block top without
  initializers where customary, no C++ `//` comments in C files) and nearby subsystem
  conventions. Avoid broad refactors, unrelated cleanups, and behavior changes outside
  the failing path.
- Keep syscall/ioctl/sysctl ABI, lock order (`WITNESS`, `KERNEL_LOCK` vs `NET_LOCK` vs
  `rwlock`/`mutex`), interrupt priority level (`splassert`), and `M_NOWAIT` / `PR_NOWAIT`
  vs `M_WAITOK` / `PR_WAITOK` allocation context in mind.

### Validate every patch from the repository working directory

```bash
make openbsd
OPENBSD_IMAGE=image/openbsd/openbsd.qcow2 \
OPENBSD_OVERLAY=repro/openbsd-test.qcow2 \
    make openbsd-install
./syzkaller/bin/syz-crush -config repro/repro.cfg <repro-log-or-prog>
```

This repository keeps an OpenBSD `syz-crush` manager config template at
`config/openbsd/repro.cfg`. Ensure the working copy's `image` points to the exact QCOW2
image (or overlay) into which `make openbsd-install` just installed `/bsd`, `kernel_obj`
points to `kernel/openbsd/obj` (containing `bsd.gdb`), `kernel_src` points to
`kernel/openbsd`, `sandbox` is `"none"` unless reproducing under `"setuid"`, and
`syzkaller/bin/openbsd_amd64/` exists (built via `make syzutils-openbsd`).

Keep `ddb.panic=1` with `ddb.max_width=0` and `ddb.max_line=0` (configured automatically
by `install-kernel.py`, `exec-c.sh`, and `exec-syz.sh`) so `uvm_fault` and
`protection_fault` traps still enter `db_trap` (`Stopped at ...`) and emit complete
unwrapped stack traces matching `syzkaller/pkg/report/openbsd.go`.

Do not claim the bug is fixed unless `make openbsd` succeeds, `make openbsd-install`
updates `/bsd` in the tested VM image, and reproduction no longer triggers the target
crash.

### Interpret verification strictly

- If `make openbsd` fails, inspect `kernel/openbsd/obj/build-vm.console.log` (or compiler
  diagnostics) and fix the compile error before installing or testing.
- If `make openbsd-install` fails, inspect `repro/install-kernel.console.log` and never
  test against a stale image.
- If `syz-crush` (or single-shot repro) still triggers the same crash, revisit the root
  cause and adjust the patch.
- If a *different* crash appears, separate that signal from the original fix and state
  the distinction plainly.
- If validation cannot run because required images, SSH keys, `openbsd_amd64` binaries,
  reproducers, or configs are missing, report that limitation explicitly.

### Report the result

Include the files changed, the root-cause reasoning in plain language, and the exact
validation outcome, along with the command status for `make openbsd`,
`make openbsd-install`, and `./syzkaller/bin/syz-crush` (or `exec-c.sh` / `exec-syz.sh`).

## Validation Helper

Use the bundled helper when a single repeatable command is preferable:

```bash
# With syz-crush and a manager config:
OPENBSD_IMAGE=image/openbsd/openbsd.qcow2 \
OPENBSD_OVERLAY=repro/openbsd-test.qcow2 \
    bash .agents/skills/openbsd-kernel-bugfix/scripts/verify_kernel_fix.sh \
    -config repro/repro.cfg repro/repro.syz

# Or single-VM QEMU boot + C/syz reproducer run:
OPENBSD_IMAGE=image/openbsd/openbsd.qcow2 \
OPENBSD_OVERLAY=repro/openbsd-test.qcow2 \
    bash .agents/skills/openbsd-kernel-bugfix/scripts/verify_kernel_fix.sh \
    --repro repro/repro.c
```

The helper runs `make openbsd`, then `make openbsd-install`, then either
`./syzkaller/bin/syz-crush "$@"` (when `-config` is passed) or a single-VM QEMU run of
`--repro <repro.c|repro.syz>` checking the serial console log for panics/traps/witness
errors, writing logs under `${TMPDIR:-/tmp}/openbsd-kernel-bugfix-logs`.

## Kernel Fix Checklist

Before finishing, ensure:

- The patch directly addresses the observed failing path and adheres to OpenBSD `style(9)` (KNF).
- The change follows subsystem locking, IPL, and pool/malloc lifetime conventions.
- `make openbsd` succeeded after the final patch and produced fresh `kernel/openbsd/obj/bsd` and `bsd.gdb`.
- `make openbsd-install` installed `/bsd` into the exact image/overlay booted for testing.
- `./syzkaller/bin/syz-crush` (or single-shot repro) ran against that updated image and no longer triggered the crash.
- Remaining failures are clearly identified as compile failures, install failures, the original crash, a different crash, or missing validation prerequisites.
