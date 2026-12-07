---
name: arceos-bug-report
description: >-
  Write or review a GitHub bug report issue for ArceOS (`arceos-org/arceos` or
  its owning modular crate repository under `arceos-org/*`) before submitting a
  pull request — checking the fuzzing-harness vs. clean upstream boundary,
  modular crate ownership (`modules/*`, `api/*`, `ulib/*` vs. external crates
  like `axfs_vfs`, `axfatfs`, `axcpu`, `axplat_crates`, `axdriver_crates`), and
  security sensitivity first, verifying the bug is still unfixed on upstream
  `main` in an isolated worktree, collecting measured toolchain/platform/feature
  metadata, trimmed ANSI-free `DWARF=y` or symbolized crash logs,
  symptom-to-cause-to-impact root-cause analysis, and a minimal standalone Rust
  (`axstd`) or C (`axlibc`) reproducer app so the resulting GitHub issue number
  can populate `Fixes #<num>` in `arceos-patch`.
---

# ArceOS Bug Report

## Overview

Companion to `arceos-patch` (diagnosis, minimal `no_std` Rust/C fix, upstream
`main` verification, multi-arch `make build` / `clippy` / `doc_check_missing` /
`unittest_no_fail_fast` / QEMU validation, Conventional Commit message, PR
drafting, and `.patch` export).  Use this skill to draft or audit a GitHub bug
report *before* opening a pull request, so that its GitHub issue number
(`https://github.com/arceos-org/<repo>/issues/<num>`) can populate
`Fixes #<num>` in `arceos-patch`.

The bug report and the patch commit message explain the same bug to two
different readers:

- The **commit message** (handled by `arceos-patch`) has to prove the analysis
  was **measured** — exact feature flags, struct invariants, byte/slice bounds,
  lock guards, and verbatim code excerpts.
- The **bug report** has to be **understood on first read by a contributor who
  has never opened the failing crate**, and give them a minimal standalone
  ArceOS app (`make A=... ARCH=... run`) that reproduces the crash cleanly.

Write the bug report analysis fresh instead of pasting the commit message in.
Save the drafted report directly inside the target issue's working directory
(for example, `.workdir/arceos/issue-analysis/<hash>/`, without overwriting
`report`) unless the user specifies another path:

- **Public GitHub Issue (default)**: `<issue-dir>/github-issue.md` — GitHub
  Flavored Markdown with a routing/metadata comment block at the top and a
  paste-ready issue body below.
- **Private security disclosure**: `<issue-dir>/security-report.md` — for
  vulnerabilities that should be reported privately to maintainers or via GitHub
  Security Advisories before public disclosure.

## Triage Harness Boundary, Crate Ownership, and Security Before Drafting

Check four ArceOS gates before drafting any upstream issue:

- **Fuzzing-harness versus clean upstream boundary gate (check first)**:
  SyzOxide fuzzing trees layer non-upstream patches onto ArceOS (such as
  `v0.2.2-hv.4` commit `6c3a55c3fba4`), adding in-kernel `apps/c/syz-executor`,
  per-task KCOV (`axtask::kcov`, `axhal::kcov`), `/proc/kallsyms`, KASAN
  runtime, and expanded POSIX syscalls not present in clean upstream
  `arceos_posix_api` (`futex`, `poll`/`ppoll`, `*at` `dirfd` syscalls,
  `getdents*`, `rmdir`, `statfs`/`fstatfs`, `fsync`/`fdatasync`,
  `pread*`/`pwrite*`, `readv`, `recvmsg`, `AF_UNIX` `socketpair`, `mmap`/`munmap`).
  Confirm the defect exists in clean upstream code:
  - **Never report crashes inside fuzz-only code** (`apps/c/syz-executor`,
    `kcov`, `kasan` runtime, or SyzOxide-added POSIX stubs).
  - If a bug was caught by KASAN (`BUG: KASAN:`), check whether it also triggers
    an uninstrumented panic or trap on clean upstream `main`; if silent without
    KASAN, prove the concrete upstream memory-safety violation directly from
    clean source and state plainly that KASAN is a local diagnostic build.
- **Modular crate repository routing (`arceos-org/*`)**: ArceOS is a
  componentized unikernel split across the main `arceos-org/arceos` workspace
  and standalone `arceos-org/*` crates pinned in `Cargo.toml` / `Cargo.lock`.
  Inspect the faulting file path and `Cargo.lock` before choosing the target
  repository:
  - **In-tree `arceos-org/arceos` crates**: Faults inside `modules/ax*`
    (`axalloc`, `axconfig`, `axdisplay`, `axdma`, `axdriver`, `axfs`, `axhal`,
    `axinput`, `axipi`, `axlog`, `axmm`, `axnet`, `axruntime`, `axsync`,
    `axtask`), `api/` (`axfeat`, `arceos_api`, `arceos_posix_api`), `ulib/`
    (`axstd`, `axlibc`), or `examples/` belong on
    **`https://github.com/arceos-org/arceos/issues`**.
  - **External `arceos-org/*` crates**: Faults whose panic path points into
    `crates.io` or git dependencies maintained by `arceos-org` — for example,
    `axfatfs`, `axfs_vfs`, `axfs_ramfs`, `axfs_devfs`, `axfs-ng-vfs`, `axcpu`,
    `axplat-*` (`axplat_crates`), `axdriver_*` (`axdriver_crates`),
    `axallocator`, `ax_slab_allocator`, `axerrno`, `axio`, `axklib`, `axpoll`,
    `axbacktrace`, `page_table_multiarch`, `kspin`, `kernel_guard`, `percpu`, or
    `memory_addr` — belong on that owning `arceos-org/<crate-repo>` (after
    checking whether `arceos-org/arceos` `main` already updated past the buggy
    version; also note the `arceos` commit and exact `Cargo.lock` crate version
    where the bug reproduces).
  - **Third-party crates**: Faults inside external dependencies such as
    `smoltcp` or `virtio-drivers` should distinguish an ArceOS caller or
    validation omission from an upstream third-party crate bug.
- **Security sensitivity gate**: Because ArceOS crates are also reused by
  multi-process OS kernels (such as `arceos-org/starry-next`) and hypervisors
  (`axvisor`), triage whether an unprivileged syscall, crafted disk image, or
  remote network packet can trigger memory corruption, privilege escalation, or
  remote DoS in downstream kernels.  If sensitive, prefer private disclosure
  (GitHub Security Advisories if enabled, or private maintainer contact) and
  save `<issue-dir>/security-report.md` instead of publishing exploit details.
- **Search for duplicates first**: Search opened and closed issues *and* open
  pull requests in `arceos-org/arceos` (and the owning `arceos-org/*` crate
  repo) by faulting crate, function name, and panic message before filing.

## Verify Against Upstream `main` First

Before drafting or opening a GitHub issue, verify whether the bug is still
unfixed on upstream **`arceos-org/arceos` `main`** (and, for external
`arceos-org/*` crates, on that crate's latest upstream `main` / release).
Leave the pinned local fuzzing checkout untouched by fetching `main` into an
isolated detached worktree under `.workdir/arceos/trees/main`:

```bash
ARCEOS_SRC="${ARCEOS_SRC:-kernel/arceos}"
MAIN_REF="refs/remotes/upstream-arceos/main"
MAIN_TREE="$(pwd)/.workdir/arceos/trees/main"

git -C "$ARCEOS_SRC" fetch --no-tags \
    https://github.com/arceos-org/arceos.git "+refs/heads/main:${MAIN_REF}"
git -C "$ARCEOS_SRC" worktree add --detach "$MAIN_TREE" "$MAIN_REF"

# Check recent commits on the faulting module(s) and Cargo.lock crate bumps:
git -C "$MAIN_TREE" log --oneline -n 20 -- <faulting-files> Cargo.lock
```

If `$MAIN_TREE` already exists from a prior check, update it cleanly with
`git -C "$MAIN_TREE" checkout --detach "$MAIN_REF"`.  Reproduce the bug on clean
`$MAIN_TREE` using a minimal standalone Rust (`axstd`) or C (`axlibc`)
reproducer app outside the git tree (so `$MAIN_TREE` stays clean):

```bash
make -C "$MAIN_TREE" ARCH=x86_64 BUS=pci SMP=2 DWARF=y \
    A="$REPRO_APP_DIR" \
    OUT_DIR="$WORK_TMP/out" OUT_CONFIG="$WORK_TMP/.axconfig.toml" \
    TARGET_DIR="$MAIN_TREE/target-clean" \
    defconfig build
```

Then boot the freshly built ELF/binary under QEMU (`BLK=y DISK_IMG=...` and/or
`NET=y` as required) and verify whether the panic/trap still triggers.  Act
strictly on the result:

- **Still reproduces on `main`**: Ground the issue's environment metadata,
  crash excerpt, root-cause analysis, and any optional proposed diff on a single
  consistent `main` revision (never mix crash logs from a pinned tag such as
  `v0.2.2-hv.4` with diffs or line numbers from `main`).
- **Already fixed on `main`**: Identify the exact fixing commit
  `<sha12> ("subject")` (or external crate version upgrade in `Cargo.lock`) and
  **stop — do not file a duplicate issue**; cite the fixing commit back to the
  user instead.
- **Cannot fetch (offline or network restriction)**: Never claim `main` was
  verified; state plainly to the user and in the draft which exact release tag
  and commit SHA were tested.

## GitHub Metadata, Environment Info, and Log Preparation

Populate every factual field from live workspace inspection — never guess
commit SHAs, crate versions, toolchain versions, or line numbers from memory:

- **Target repository and title**:
  - Name the target GitHub repository explicitly (`arceos-org/arceos` or
    `arceos-org/<crate-repo>`).
  - Write a concrete issue title naming the module/crate scope and observed
    failure — for example:
    - `axfatfs: panic on non-UTF-8 char boundary when slicing directory entry name`
    - `axfs_vfs: panic in path::canonicalize on malformed multi-byte UTF-8 path`
    - `axtask: deadlock when timer runtime is accessed with IRQs enabled`
    - `arceos_posix_api: null/unaligned pointer causes unhandled #PF in sys_read`
  - **Never leak host-specific filesystem paths** (such as
    `/root/.cargo/registry/src/index.crates.io-.../` or `/vol/...`) into the
    issue title or logs.
- **Environment fields** (measured directly from `$TARGET_TREE` and host):
  - **ArceOS version / commit**: `git -C "$TARGET_TREE" describe --tags --always`
    and `git -C "$TARGET_TREE" rev-parse HEAD` (plus `main` vs. tag).
  - **Owning crate version (when external)**: Exact `name`, `version`, and
    `source` / git `rev` from `$TARGET_TREE/Cargo.lock` (for example,
    `axfs_vfs 0.1.2` or `axfatfs 0.1.0-pre.0`).
  - **Target architecture & platform**: `ARCH` (`x86_64`, `riscv64`, `aarch64`,
    `loongarch64`), platform (`x86-pc`, `riscv64-qemu-virt`,
    `aarch64-qemu-virt`, `loongarch64-qemu-virt`, or `MYPLAT` / `PLAT_CONFIG`),
    `BUS` (`pci` or `mmio`), `SMP`, `MODE` (`release` or `debug`), and enabled
    `FEATURES` / `APP_FEATURES`.
  - **Rust & C toolchains**: `rustc -Vv` (verifying match with
    `rust-toolchain.toml`, e.g., `nightly-2025-12-12`), plus
    `<arch>-linux-musl-gcc --version` when reproducing via a C `axlibc` app.
  - **Hypervisor / QEMU & Host OS**: `qemu-system-<arch> --version`, KVM vs.
    TCG, `-m` memory size, and host `uname -a`.
  - **Clean build confirmation**: State clearly that reproduction used clean
    upstream ArceOS without KCOV/KASAN (or explicitly note if KASAN was needed).
- **Backtraces and symbolized crash excerpt**:
  - ArceOS prints `<backtrace disabled>` by default when `DWARF` is off.
    Rebuild the reproducer with **`DWARF=y`** (which enables `axfeat/dwarf`,
    `-C force-frame-pointers`, `-C debuginfo=2`, and `-C strip=none`) to capture
    a full kernel stack trace directly on serial, and/or symbolize `kernel.log`
    offline against unstripped `vmlinux` (`kernel.elf`):

```bash
"${SYZKALLER_DIR:-./syzkaller}/bin/syz-symbolize" \
    -os=linux -arch=amd64 \
    -kernel_obj="$WORK_TMP/out" \
    -kernel_src="$TARGET_TREE" \
    "$ISSUE_DIR/kernel.log" \
    | tr -d '\r' >"$ISSUE_DIR/report"
```

  - Trim verbose boot banner / PCI probe noise while preserving the exact panic
    line (`axruntime::lang_items`), panic message or trap header (`Unhandled #PF
    @ ...`, `#GP @ ...`, `TrapFrame`), and causal stack frames.
  - **Strip ANSI color escapes** (`\x1b[...m`), stray `\r` bytes, and absolute
    Cargo registry prefixes (rewrite
    `/root/.cargo/registry/src/index.crates.io-.../axfatfs-0.1.0-pre.0/src/dir.rs`
    to `axfatfs-0.1.0-pre.0/src/dir.rs`).
  - Spot-check every causal frame against `$TARGET_TREE` (or the exact pinned
    crate source) so file paths and line numbers agree with `### Environment`.
- **Trigger, feature/arch scope, and reproducibility**:
  - State plainly how the bug is triggered (which `axstd` / `arceos_api` /
    `arceos_posix_api` call or crafted FAT32 image triggers it), which feature
    flags (`fs`, `net`, `multitask`, `smp`, `paging`, `driver-dyn`) and
    architectures are affected, and the observed hit rate (`5/5` deterministic
    vs. racy under `SMP=2` or TCG).

## Writing the Root Cause

Verify every cited file path, line number, struct field, feature gate, and lock
guard directly against source before writing.  Order the analysis
**symptom -> cause -> impact**, keeping **every prose paragraph to at most five
wrapped lines** (wrapped cleanly at 72–75 columns, splitting multi-step causes
at natural logical boundaries):

- **Symptom (what the panic or trap literally shows, restated as a state)**:
  Open with the concrete broken state reported on serial — for example,
  "`axfs_vfs::path::canonicalize()` panics with `byte index 2 is not a char
  boundary` because it slices a UTF-8 `&str` using an unchecked byte offset that
  lands inside a multi-byte character" — followed by the minimum context needed
  to see why that code runs at all.
- **Cause (why that state arises)**: Name the regressing commit as
  `commit <sha12> ("subject")` if proven, then trace the concrete missing UTF-8
  / bounds check, unchecked indexing, arithmetic wrap, null/unaligned pointer
  dereference, or IRQ/spinlock ordering error carrying every precondition it
  depends on.
- **Impact (what it costs)**: State the concrete effect on a running ArceOS
  unikernel or downstream modular OS (`axruntime::lang_items::panic` immediately
  shuts down the system via `axhal::power::system_off()`, causing immediate
  denial of service; or memory corruption / SMP deadlock across `axtask` /
  `axfs` / `axnet`) and what input or configuration reaches it, without
  speculative claims not observed.

Avoid chronological commit-log order (input -> full call chain -> final panic)
in the bug report: leading with the symptom lets a maintainer unfamiliar with
that module understand the failure on first read.

### Naming Functions and Numbers Selectively

- **Name only the functions that carry a step of the story.**  Drop generic
  entry or formatting wrappers (`axruntime::rust_main`, `core::panicking::panic`,
  `syscall_body!`) in prose unless they carry a causal check or conversion.
- **Prefer plain action verbs over subsystem noun-stacks.**  Explain any
  ArceOS-specific primitive where it first appears in half a plain clause — for
  example, `axsync::Mutex` (sleepable lock under `multitask`, alias for
  `kspin::SpinNoIrq` when `multitask` is off), `AxError` / `LinuxError`,
  `arceos_posix_api` (single-address-space POSIX shim), or `axplat` platform
  hooks.
- **Leave reproducer arithmetic trivia for `arceos-patch`'s commit message.**
  Keep only numbers that directly carry the explanation (such as a UTF-8 byte
  offset, `PAGE_SIZE` alignment, or `SMP >= 2`).

## Compressing Without Breaking the Claim

Re-read the faulting function in `$TARGET_TREE` (or the owning crate) after
every tightening pass and guard against four recurring errors:

- **Dropping a precondition turns a true claim into a falsehood.**  Always keep
  required conditions intact (such as `SMP >= 2`, `FEATURES=fs,multitask`,
  `BUS=mmio` vs `pci`, `myfs` vs FAT32 `axfatfs`, or a specific architecture).
- **Reordering sentences reverses the source mechanism.**  Verify the exact
  ordering of IRQ disable/enable, lock acquisition, slice indexing, pointer
  dereference, and error checks against source.
- **Swapping task/CPU subjects in SMP races.**  In `SMP >= 2` bugs, confirm each
  sentence's subject against the thread/CPU log prefix (`[time cpu:tid ...]`) so
  one CPU's mutation is never attributed to the panicking task.
- **Elliptical fragments stop parsing.**  Keep complete sentences and intact
  connectives ("so", "because", "meanwhile") after shortening prose.

## Minimal Reproducer App, Expected Behavior, Proposed Fix, and Formatting Mechanics

Because clean upstream ArceOS is a **single-address-space unikernel** (with no
dynamic ELF loader or SSH guest shell), provide a **minimal standalone ArceOS
Rust or C application** that builds and runs with a single `make` command:

- **Minimal Rust (`axstd` / `arceos_api`) reproducer app** (preferred whenever
  the bug sits in `modules/ax*` or external `ax*` crates):
  - Show a tiny `Cargo.toml` (`axstd = { path = "/path/to/arceos/ulib/axstd",
    features = [...] }`) and `src/main.rs` (`#![no_std]`, `#![no_main]`,
    `#[unsafe(no_mangle)] fn main()`) plus `make -C /path/to/arceos A=$(pwd)
    ARCH=x86_64 DWARF=y run [BLK=y] [NET=y] [SMP=2]`.
- **Minimal C (`axlibc` / `arceos_posix_api`) reproducer app** (preferred when
  the bug sits in `arceos_posix_api` or `ulib/axlibc`):
  - Show a short `main.c` and `features.txt` (for example, `alloc`, `paging`,
    `fs`, `net`, `multitask`, `pipe`, `select`, `epoll`) plus
    `make -C /path/to/arceos A=$(pwd) ARCH=x86_64 DWARF=y run [BLK=y] [NET=y]
    [SMP=2]`.
- **FAT32 disk image steps (for `axfs` / `axfatfs` bugs)**:
  - Include exact disk-image preparation (`make disk_img` or `dd if=/dev/zero
    of=disk.img bs=1M count=64 && mkfs.fat -F 32 disk.img`, plus `mcopy` or a
    small generator script for corrupted FAT metadata) and `BLK=y
    DISK_IMG=disk.img`.
- **Expected behavior**: State the exact `AxError` / `LinuxError` return (for
  example, `AxError::InvalidInput`, `LinuxError::EINVAL`, `LinuxError::EFAULT`,
  `LinuxError::ENOENT`), the invariants that must remain intact, and that the
  module must return an error rather than panicking and halting the OS.
- **Proposed Fix (optional)**: Include `### Proposed Fix` **only** when a
  concrete, narrow fix has been built and verified on `main` via `arceos-patch`
  (pasting verbatim `git diff` passing `git apply --check`), or explicitly mark
  it unverified / omit it.
- **GitHub Markdown mechanics**:
  - Keep prose paragraphs within **five wrapped lines** at 72–75 columns and
    maintain consistent person (`we`/`our` or `I`/`my`).
  - Wrap code and logs in fenced blocks (```` ```rust ````, ```` ```c ````,
    ```` ```sh ````, ```` ```text ````); wrap lengthy register dumps or full
    serial boot logs in `<details><summary>Full serial log</summary>` while
    leaving the panic header and causal frames visible above.
  - Remove all `<placeholder>` stubs and never invent issue/PR numbers, commit
    SHAs, or URLs (use explicit `TODO` placeholders and flag them at hand-off).

## Skeleton Templates

### Public GitHub Issue (`<issue-dir>/github-issue.md`)

````markdown
<!-- Metadata (do not paste into GitHub body)
Target repository: https://github.com/arceos-org/arceos/issues
  (or https://github.com/arceos-org/<crate-repo>/issues for external crates)
Title: <scope>: <concise concrete panic, trap, or wrong-behavior symptom>
Labels: bug
-->

### Describe the bug

<One <=5-line paragraph stating trigger -> broken check or invariant ->
concrete panic/fault/wrong behavior, confirmed on upstream `main` commit
`<sha12>` (and exact external crate version if applicable).>

### Environment

- **ArceOS version**: `<tag or main>`, commit `<full-sha>` (`<sha12>`)
- **Owning crate (if external)**: `<crate-name> <version>` (from `Cargo.lock`, e.g., `axfs_vfs 0.1.2`)
- **Target arch & platform**: `ARCH=x86_64`, `x86-pc` (`BUS=pci`, `SMP=2`, `MODE=release`, `FEATURES=...`)
- **Rust toolchain**: `<exact rustc -V>` (`rust-toolchain.toml`: `<channel>`)
- **C cross-toolchain (if C app)**: `<x86_64-linux-musl-gcc --version line 1>`
- **QEMU & Host OS**: `<qemu-system-x86_64 --version line 1>`, `<uname -a>`
- **Build configuration**: clean upstream defaults (no KCOV/KASAN; `DWARF=y` for backtrace)

### Steps to Reproduce

- Create a minimal standalone app directory `repro-app/` outside the ArceOS tree
  with `main.c` and `features.txt` (or `Cargo.toml` and `src/main.rs` for Rust):

```text
# repro-app/features.txt
alloc
paging
fs
```

```c
/* repro-app/main.c */
<minimal standalone C reproducer>
```

- If filesystem storage is needed, create a clean FAT32 disk image:

```sh
dd if=/dev/zero of=disk.img bs=1M count=64
mkfs.fat -F 32 disk.img
```

- Build and run on clean upstream ArceOS (`<sha12>`):

```sh
make -C /path/to/arceos A="$(pwd)/repro-app" ARCH=x86_64 BUS=pci SMP=2 \
    DWARF=y BLK=y DISK_IMG="$(pwd)/disk.img" run
```

- Reproducibility: triggers `<N>/<M>` runs on `<ARCH>`.

### Expected Behavior

`<operation>` with `<input>` should return `<AxError / LinuxError>` cleanly
while preserving `<state invariants>`, rather than panicking and halting the OS.

### Actual Behavior

The kernel panics and calls `axhal::power::system_off()` (ANSI-stripped,
`DWARF=y` backtrace from `<sha12>`):

```text
[  ... axruntime::lang_items:19] panicked at <relative/path.rs>:<line>:<col>:
<panic message>
<trimmed backtrace / TrapFrame>
```

### Root Cause Analysis

<Symptom paragraph, <=5 wrapped lines at 72-75 columns.>

<Cause paragraph(s), <=5 wrapped lines each, anchoring exact relative paths and
citing regressing `commit <sha12> ("subject")` if proven.>

```rust
// Short verbatim excerpt from tested upstream revision
```

<Impact paragraph, <=5 wrapped lines, stating observed OS halt / corruption and
feature/arch/input reach.>

### Proposed Fix

<Optional <=5-line summary of a verified fix plus verbatim `git diff` passing
`git apply --check`; omit or mark unverified if not yet tested.>
````

### Private Security Report (`<issue-dir>/security-report.md`)

````markdown
<!-- Channel: GitHub Security Advisories on https://github.com/arceos-org/<repo>/security
     or private contact with maintainers. Do NOT publish exploit details publicly
     before coordinated disclosure. -->

# [Security] <scope>: <concise vulnerability summary>

## Summary

<Trigger, affected crate (`arceos-org/<repo>` commit `<sha12>` / crate version),
impact on ArceOS and downstream kernels such as StarryOS/AxVisor, in <=5 lines.>

## Environment

- Repository & commit: `arceos-org/<repo>` `<full-sha>` (`<sha12>`)
- Arch / platform / features: `<ARCH>`, `<platform>`, `<FEATURES>`, `SMP=<N>`
- Toolchain / QEMU: `<rustc -V>`, `<qemu version>`

## Crash Excerpt

```text
<trimmed ANSI-free panic / trap / KASAN excerpt>
```

## Root Cause Analysis

<Symptom -> cause -> impact in <=5-line paragraphs with exact relative paths.>

## Proof of Concept

<Minimal standalone Rust/C app + `make A=... run` steps.>

## Proposed Fix

<Optional verified minimal `git diff` passing `git apply --check`; omit if
unverified.>
````

## Hand-Off to `arceos-patch` After Filing

Once the GitHub issue is filed:

- Capture its issue number (`#<num>` for same-repo `arceos-org/arceos` issues,
  or `arceos-org/<crate-repo>#<num>` for external crate issues) and place
  `Fixes #<num>` (or `Closes #<num>`) in the commit message and PR description in
  `arceos-patch`.
- If the fix lives in an external `arceos-org/*` crate, link the crate PR and
  any follow-up `Cargo.toml` / `Cargo.lock` bump PR in `arceos-org/arceos`.
- Keep confidential security fixes private until maintainers coordinate
  disclosure.

## Audit Checklist

- Fuzzing-harness boundary was checked first: the bug is proven in clean
  upstream code rather than SyzOxide-only `apps/c/syz-executor`, `kcov`,
  `kasan` runtime, or fuzz-only POSIX additions.
- Modular crate ownership was checked via panic path and `Cargo.lock`: in-tree
  workspace bugs route to `arceos-org/arceos`, while external crate bugs
  (`axfatfs`, `axfs_vfs`, `axcpu`, `axplat_*`, `axdriver_*`, etc.) route to the
  owning `arceos-org/*` repo (after checking if `arceos` `main` already bumped
  past the buggy version).
- Security sensitivity and duplicates (opened/closed issues and open PRs) were
  checked before drafting a public issue.
- Upstream `main` was fetched into an isolated detached worktree and tested to
  confirm the bug is still unfixed (or an upstream fixing commit / crate bump
  was cited and reporting was stopped), with zero mixed commits across sections.
- Every field in `### Environment` (`git rev-parse HEAD`, `Cargo.lock` crate
  version, `ARCH`, platform, `BUS`, `SMP`, `FEATURES`, `rustc -Vv`, musl GCC,
  QEMU, host `uname -a`) was measured live, not guessed.
- Title and crash logs strip host-specific paths (`/root/.cargo/registry/...`,
  `/vol/...`), ANSI escape codes, and `\r`, and include `DWARF=y` backtraces or
  `syz-symbolize` output verified against source.
- Reproduction steps provide a minimal standalone Rust (`axstd`) or C (`axlibc`
  + `features.txt`) app with copy-pasteable `make A=... ARCH=... DWARF=y run`
  commands (plus `mkfs.fat` / `BLK=y` / `NET=y` / `SMP=2` when required) and
  state the observed hit rate.
- `### Expected Behavior` names the exact `AxError` / `LinuxError` and preserved
  invariants instead of panicking into `axhal::power::system_off()`.
- Root-cause prose follows **symptom -> cause -> impact**, caps every prose
  paragraph at five wrapped lines (72–75 columns), names only causal functions,
  keeps all feature/SMP/arch preconditions intact, and verifies thread/CPU
  subjects.
- Any included `### Proposed Fix` uses verbatim `git diff` passing
  `git apply --check` and honestly states build/repro verification status.
- No invented issue/PR numbers, commit SHAs, handles, or URLs; any unverified
  check (such as offline `main` fetch) or remaining `TODO` placeholder is called
  out plainly at hand-off.
