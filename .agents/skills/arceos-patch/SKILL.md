---
name: arceos-patch
description: >-
  Diagnose, patch, build, format/clippy/doc/unittest-check, test in QEMU or
  syz-crush, write Conventional Commit messages and GitHub PR descriptions for,
  and export ArceOS kernel patch files (`vN-0001-<subject>.patch`). Use when
  fixing an ArceOS unikernel or modular-crate bug (`arceos-org/arceos` or
  external `arceos-org/*` crates such as `axfs_vfs`, `axfatfs`, `axcpu`,
  `axplat_crates`, `axdriver_crates`), verifying the bug is still unfixed on
  upstream `main` first, respecting `no_std` feature gates, zero-panic error
  handling (`AxError` / `LinuxError`), `SpinNoIrq` / `axsync::Mutex` IRQ
  discipline, `make clippy`, `make doc_check_missing`,
  `make unittest_no_fail_fast`, `cargo fmt --all -- --check`, `make fmt_c`,
  and QEMU standalone app verification (`scripts/verify_kernel_fix.sh`).
---

# ArceOS Kernel Patch

## Overview

Companion to `arceos-bug-report` (the pre-patch GitHub issue whose number
populates `Fixes #<num>`, or private security disclosure for vulnerabilities).
Use this skill to carry an ArceOS bug from crash signal to a build-tested,
CI-checked (`fmt`, `clippy`, `doc_check_missing`, `unittest_no_fail_fast`),
QEMU-verified upstream `.patch` file saved inside the target issue's working
directory (`<issue-dir>/vN-0001-<subject>.patch`, plus optional
`<issue-dir>/pr-description.md`).

Because clean upstream ArceOS is a **single-address-space modular unikernel**
with no dynamic ELF loader or SSH daemon, applications link directly against
`axstd` (Rust) or `axlibc` (C) into a single kernel ELF/binary (`kernel.elf` on
`x86_64`; `kernel.bin` on `riscv64`, `aarch64`, and `loongarch64`) booted
directly via QEMU `-kernel`.  Every patch validation must rebuild the
reproducer application against the patched tree (never mutating base disk
images or leaving stray files inside the git worktree) and verify in QEMU (or
`syz-crush`) that the panic, trap, or KASAN fault no longer occurs.

Consult these bundled resources as part of the workflow:

- [commit-message-guide.md](./references/commit-message-guide.md): Detailed
  rules for ArceOS Conventional Commit messages (`fix(<scope>): ...`), the
  <=5-line paragraph cap and <=72-column wrap, user-visible impact and
  feature/arch reach, accuracy traps, non-shallow `Fixes:` history verification,
  GitHub `Fixes #<num>` and `Signed-off-by:` trailers, CI checks
  (`doc_check_missing`, `clippy`, `unittest_no_fail_fast`, `fmt_c`), PR
  description structure, and a worked example.
- [verify_kernel_fix.sh](./scripts/verify_kernel_fix.sh): Single-command helper
  that optionally runs `cargo fmt --all -- --check`, `make clippy`,
  `make doc_check_missing`, and `make unittest_no_fail_fast`, builds a
  standalone C or Rust reproducer app (or TOML config build), and verifies no
  panic, unhandled `#PF`/`#GP`/page fault, or KASAN splat occurs under QEMU or
  `syz-crush`.

## Workflow

### Preserve the Bug Signal and Confirm Root Cause

- Identify the crash title (`panicked at ...`, `Unhandled #PF @ ...`, `#GP @`,
  `BUG: KASAN:`), faulting crate and file path, stack trace (rebuilt with
  `DWARF=y` or symbolized via `syz-symbolize -os=linux -arch=<amd64|riscv64>`
  against matching unstripped `vmlinux -> kernel.elf`), reproducer
  (`repro.c` / `repro.rs` / `repro.syz`), and build configuration (`ARCH`,
  `BUS`, `SMP`, `MODE`, `FEATURES`, `arceos.toml`) before editing source.
- Treat syzkaller titles and trap frames as a *signal*, not proof of root
  cause.  Read the source at the exact crashing revision (including external
  crate sources in `Cargo.lock` when the panic points into `.cargo/registry`)
  and pinpoint the line that produces or consumes the invalid state.
- Treat every argument passed across `arceos_posix_api` / `axlibc` (raw
  pointers, buffer lengths, file paths, file descriptors, socket addresses),
  every on-disk FAT32/filesystem structure, and every incoming network packet
  as attacker-controlled: determine which field is unvalidated, what range it
  can take, and which consumer panics or corrupts memory.
- Search the touched crate (`modules/ax*`, `api/*`, `ulib/*`, or external
  `arceos-org/*` crate) for existing error types (`AxError`, `AxResult`,
  `LinuxError`, `LinuxResult`, `syscall_body!`), lock guards
  (`kspin::SpinNoIrq`, `axsync::Mutex`, `axtask::WaitQueue`), feature gates
  (`#[cfg(feature = "...")]`), and unit test patterns (`#[cfg(test)]`) before
  writing code.  Match them.

### Check Harness Boundary, Crate Ownership, and Upstream `main` First

Before writing or exporting an upstream patch, run four checks:

- **Fuzzing-harness boundary gate**: Confirm the bug exists in clean upstream
  ArceOS code, not solely in SyzOxide fuzzing patches (`apps/c/syz-executor`,
  `kcov`, `kasan` runtime, or SyzOxide-added POSIX stubs absent from upstream
  `arceos_posix_api`).
- **Modular crate ownership gate (`arceos-org/*`)**: Check `Cargo.lock` and the
  faulting file path:
  - In-tree crates (`modules/ax*`, `api/*`, `ulib/*`, `examples/*`) patch
    directly in **`arceos-org/arceos`** (`main`).
  - External `arceos-org/*` crates (`axfatfs`, `axfs_vfs`, `axfs_ramfs`,
    `axfs_devfs`, `axfs-ng-vfs`, `axcpu`, `axplat_crates`, `axdriver_crates`,
    `axallocator`, `ax_slab_allocator`, `axerrno`, `axio`,
    `page_table_multiarch`, `kspin`, `memory_addr`) must be checked against
    that crate's upstream `main` repository!  To verify an external crate fix
    end-to-end inside ArceOS before opening a PR on the crate repository, use a
    local `[patch.crates-io]` (or `[patch."https://github.com/arceos-org/..."]`)
    override in a temporary test worktree — and remove that temporary override
    before exporting the crate's clean upstream patch.
- **Security routing gate**: If the defect causes remotely triggerable DoS or
  memory corruption affecting downstream multi-process OSes (such as
  `starry-next` or `axvisor`), coordinate privately via GitHub Security
  Advisories or maintainers rather than posting exploit details in a public PR.
- **Fetch and confirm on upstream `main`**: Leave the pinned local checkout
  (such as `v0.2.2-hv.4`) untouched by fetching upstream `main` into an
  isolated detached worktree under `.workdir/arceos/trees/main`:

```bash
ARCEOS_SRC="${ARCEOS_SRC:-kernel/arceos}"
MAIN_REF="refs/remotes/upstream-arceos/main"
TARGET_TREE="$(pwd)/.workdir/arceos/trees/main"

git -C "$ARCEOS_SRC" fetch --no-tags \
    https://github.com/arceos-org/arceos.git "+refs/heads/main:${MAIN_REF}"
git -C "$ARCEOS_SRC" worktree add --detach "$TARGET_TREE" "$MAIN_REF"

git -C "$TARGET_TREE" log --oneline -n 20 -- <faulting-files> Cargo.lock
```

  - **Stop if already fixed on `main`**: If `git -C "$TARGET_TREE" log` (or a
    `Cargo.lock` crate version bump) shows an upstream commit already closed the
    root cause, **do not send a redundant PR** — cite the fixing commit
    `<sha12> ("subject")` back to the user instead.
  - **Confirm unpatched reproduction on `main`**: Build a clean standalone
    reproducer app against `$TARGET_TREE` (`DWARF=y`, no KCOV/KASAN) and verify
    the bug triggers on unpatched `main` if not already verified during
    `arceos-bug-report`.  Base upstream patches on `$TARGET_TREE` (`main`); if
    a local backport against a pinned tag (such as `v0.2.2-hv.4`) is also
    requested, test and label it explicitly as a backport.  If GitHub cannot be
    reached due to offline restrictions, state plainly that `main` is
    unverified.

### Patch Conservatively Following ArceOS Rules

- **Keep changes minimal, `no_std`-clean, and feature-gate safe**:
  - Smallest fix that closes the proven defect; avoid drive-by refactors or
    formatting churn outside touched lines.
  - Preserve `#![cfg_attr(not(test), no_std)]` (or `all(not(test), not(doc))`)
    and test both default and feature-gated configurations (`multitask`, `smp`,
    `fs`, `myfs`, `net`, `fd`, `pipe`, `select`, `epoll`, `paging`, `hv`,
    `driver-dyn`) so disabling optional features never breaks compilation.
- **Zero-panic kernel discipline**:
  - `axruntime::lang_items::panic` immediately calls `axhal::power::system_off()`,
    halting the entire unikernel on any uncaught panic.
  - Validate UTF-8 / char boundaries (`str::is_char_boundary`, `get(...)`)
    before slicing strings (`axfs_vfs` / `axfatfs` paths and directory entries),
    use `.get()` instead of unchecked `[idx]`, and use `checked_*` /
    `saturating_*` arithmetic on lengths, offsets, and counts.
  - In `arceos_posix_api` and `ulib/axlibc`, validate raw pointers and lengths
    (`check_null_ptr`, `check_null_mut_ptr`, alignment, `char_ptr_to_str`) and
    return `AxError` / `LinuxError` via `syscall_body!` instead of `.unwrap()`
    or dereferencing invalid pointers.
- **Locking, IRQ, and SMP discipline**:
  - Remember `axsync::Mutex` is a sleepable mutex under `feature = "multitask"`
    and collapses to `kspin::SpinNoIrq` when `multitask` is disabled.  Never
    block, yield, or allocate recursively while holding a `SpinNoIrq` guard.
  - Disable IRQs (`kspin::SpinNoIrq` / `kernel_guard::IrqSave`) whenever
    accessing shared timer, interrupt, or scheduler runtime state so an IRQ
    handler on the same CPU cannot deadlock on the held lock.
  - Verify SMP correctness under `SMP=2` (and `SMP=4` where relevant) with
    per-CPU run queues.
- **Documentation, formatting, and license compliance**:
  - Document every new or modified public item with rustdoc (`/// ...`) and
    verify zero broken intra-doc links (`make doc_check_missing` enforces
    `-D missing-docs` and `-D rustdoc::broken_intra_doc_links`).
  - Format Rust with `cargo fmt --all` and C/H changes under `ulib/axlibc` with
    `make fmt_c` (`.clang-format`: LLVM base, 4-space indent, 100 columns).
  - Add focused host unit tests (`#[cfg(test)]`) where possible so
    `make unittest_no_fail_fast` guards against regressions permanently.

### Build, Run CI Checks, and Validate Every Patch

Run the full CI check matrix from `.github/workflows/` (`build.yml`, `test.yml`,
`docs.yml`) and VM reproduction against `$TARGET_TREE` with a generous timeout
(or in the background):

```bash
# Formatting (Rust + C if ulib/axlibc C/H files changed):
(cd "$TARGET_TREE" && cargo fmt --all -- --check)
# clang-format --style=file --dry-run --Werror <touched-axlibc-c-or-h-files>

# Clippy on host target and bare-metal target architectures:
make -C "$TARGET_TREE" clippy
make -C "$TARGET_TREE" clippy ARCH=x86_64
make -C "$TARGET_TREE" clippy ARCH=riscv64
make -C "$TARGET_TREE" clippy ARCH=aarch64
make -C "$TARGET_TREE" clippy ARCH=loongarch64

# Documentation missing-docs and intra-doc link check (CI docs.yml):
make -C "$TARGET_TREE" doc_check_missing ARCH=x86_64

# Host unit tests (CI test.yml — axfs, axfs --features myfs, workspace):
make -C "$TARGET_TREE" unittest_no_fail_fast

# Example smoke builds for touched features (CI build.yml):
make -C "$TARGET_TREE" ARCH=x86_64 A=examples/helloworld
make -C "$TARGET_TREE" ARCH=x86_64 A=examples/shell
make -C "$TARGET_TREE" ARCH=x86_64 A=examples/helloworld-c
```

Validate the reproducer directly in QEMU (or `syz-crush`) using the bundled
validation helper:

```bash
# Standalone C reproducer app built against clean $TARGET_TREE + QEMU run:
ARCEOS_SRC="$TARGET_TREE" \
    bash .agents/skills/arceos-patch/scripts/verify_kernel_fix.sh \
    --arch x86_64 --smp 2 --features "alloc,paging,fs,multitask" \
    --blk --fmt-check --clippy --doc-check --unittest \
    --repro repro/repro.c

# Existing standalone Rust (axstd) or C (axlibc) reproducer app directory:
ARCEOS_SRC="$TARGET_TREE" \
    bash .agents/skills/arceos-patch/scripts/verify_kernel_fix.sh \
    --arch riscv64 --bus mmio --smp 2 --blk --net \
    --app .workdir/arceos/issue-analysis/<hash>/repro-app

# SyzOxide TOML build + syz-crush statistical verification (when applicable):
ARCEOS_SRC="$TARGET_TREE" \
ARCEOS_SCRIPTS_DIR=/path/to/scripts/arceos \
    bash .agents/skills/arceos-patch/scripts/verify_kernel_fix.sh \
    --config-toml configs/kernel/arceos-v0.2.2-hv.4.toml \
    -config repro/repro.cfg repro/repro.syz
```

Check these ArceOS-specific verification traps before trusting a run:

- **QEMU boot binary differs by architecture**: `x86_64` (`q35`) boots the ELF
  (`-kernel *.elf`) with `BUS=pci`, whereas `riscv64`, `aarch64`, and
  `loongarch64` (`virt`) boot the stripped binary (`-kernel *.bin`) with
  `BUS=mmio` (and `-bios default` on `riscv64`, `-cpu cortex-a72` on `aarch64`).
- **Stale `.o` files on C apps when switching `ARCH`**: Clean or isolate `OUT_DIR`
  and `ulib/axlibc/build_<ARCH>` when testing multiple architectures.
- **Dirtying `$TARGET_TREE` with `.axconfig.toml` or `disk.img`**: Pass
  `OUT_CONFIG="$TMP/.axconfig.toml"` and `OUT_DIR="$TMP/out"` (which
  `verify_kernel_fix.sh` does automatically) and always run `BLK=y` against a
  disposable copy of any crafted `disk.img`.
- **`syz-crush` config**: Verify `kernel_obj` / `kernel_src` point to the exact
  rebuilt `$TARGET_TREE` containing `vmlinux -> kernel.elf` and `kernel.bin`.

Interpret verification strictly:

- If any build, `cargo fmt --all -- --check`, `make clippy`,
  `make doc_check_missing`, or `make unittest_no_fail_fast` check fails, fix it
  before claiming readiness.
- If QEMU or `syz-crush` reproduction still triggers the original panic, `#PF`,
  `#GP`, or KASAN splat, revisit the root cause and revise the patch.
- If reproduction surfaces a *different* crash, separate it from the original
  bug and report both signals distinctly.
- If validation cannot run because cross-compilers (`<arch>-linux-musl-gcc`),
  `rust-objcopy`, `axconfig-gen`, `qemu-system-*`, or `syz-crush` are missing,
  state that explicitly — never claim a bug is fixed without both a clean build
  and a clean reproduction run.

### Write the Upstream Conventional Commit Message and PR Description

Read [commit-message-guide.md](./references/commit-message-guide.md) before
drafting or auditing the commit message.  Write in **plain, everyday English**
(short direct sentences, concrete action verbs, no unexplained jargon or nested
struct dumps) so a reviewer unfamiliar with that crate understands it on first
read.  Keep the log tight and distilled (**~20–35 body lines**), hard-wrapped
at **<=72 columns**, with **every prose paragraph capped at five wrapped
lines**, covering these parts in order:

- **Subject (Conventional Commit)**: `fix(<scope>): <imperative phrase>`, ~50
  characters preferred (strictly under 72 characters), no trailing period,
  naming the code change rather than the crash symptom (for example,
  `fix(fs): validate UTF-8 char boundaries before slicing path`, matching
  `arceos-org/arceos` history such as `fix(task): ...`, `fix(hal/tls): ...`,
  `fix(display): ...`).  Keep the subject **byte-identical across local
  revisions**.
- **The assumption + verbatim code excerpt**: Orient a stranger to what the
  module is doing in plain words, state what the code assumes, and quote the
  exact 1–4 source lines (indented, staying <=72 columns) that rely on that
  assumption.
- **Why the assumption fails**: Name the unvalidated input, UTF-8/slice bound,
  raw pointer, arithmetic wrap, IRQ/lock gap, or regressing commit cited as
  `commit <sha12> ("subject")`, and the concrete mechanism that produces the
  invalid state.
- **User-visible impact and feature/arch reach**: State what happens on a
  running ArceOS unikernel or downstream kernel (`axruntime` panics and calls
  `axhal::power::system_off()`, SMP deadlock, or memory corruption), plus which
  features (`fs`, `net`, `multitask`, `smp`, `paging`) and architectures are
  affected.  Drop fuzzer provenance fluff.
- **The fix in imperative mood**: State what the commit changes ("Check ...",
  "Disable IRQs ...", "Return `AxError::InvalidInput` ...") and justify
  placement if a reviewer would ask.
- **Trailers** (one trailer per line, blank line above, `Signed-off-by:` last):
  - `Fixes: <sha12> ("exact subject")` — verified against `<sha>^` in full
    (non-shallow) git history.
  - `Fixes #<num>` (or `Closes #<num>`, or `Fixes arceos-org/<repo>#<num>`
    across repos) — GitHub issue number from `arceos-bug-report`; **never
    invent an issue number** (omit or place `Fixes #TODO-issue-number` and flag
    it plainly at hand-off).
  - `Assisted-by: <Tool>:<model>` / `Co-authored-by:` — include honestly when
    requested by the human author, ensuring the human author has read,
    verified, and takes full responsibility for every line.
  - `Signed-off-by: Name <email>` — real contactable author identity.

Also draft a concise `<issue-dir>/pr-description.md` summarizing motivation,
affected modules/architectures, linked `Fixes #<num>`, and exact test commands
run (`make clippy`, `make doc_check_missing`, `make unittest_no_fail_fast`,
`make A=... ARCH=... run`) for the GitHub Pull Request.

### Export `vN-0001-<subject>.patch` and Prepare GitHub PR

Commit the verified fix on a dedicated branch rebased onto upstream `main`
(`BASE_SHA`, zero merge commits) and export into the target issue's working
directory (`<issue-dir>`, such as `.workdir/arceos/issue-analysis/<hash>/`):

```bash
ISSUE_DIR="$(realpath <issue-dir>)"
BASE_SHA="$(git -C "$TARGET_TREE" rev-parse HEAD)"
git -C "$TARGET_TREE" checkout -B fix/<topic>
git -C "$TARGET_TREE" commit -F commit.txt -- <files>

# Verify formatting, whitespace, and clean patch application:
(cd "$TARGET_TREE" && cargo fmt --all -- --check)
git -C "$TARGET_TREE" diff --check "${BASE_SHA}..HEAD"

# Export v1 patch (omit -v so Subject: uses [PATCH], then prefix v1-):
PATCH_TMP="$(git -C "$TARGET_TREE" format-patch --base="$BASE_SHA" \
    -o "$ISSUE_DIR" -1)"
PATCH_FILE="$ISSUE_DIR/v1-$(basename "$PATCH_TMP")"
mv "$PATCH_TMP" "$PATCH_FILE"

# Follow-up revisions (v2+): pass -v N:
# PATCH_FILE="$(git -C "$TARGET_TREE" format-patch --base="$BASE_SHA" -v 2 \
#     -o "$ISSUE_DIR" -1)"
```

- **Keep exported revisions in sync**: Save revisions as
  `<issue-dir>/v1-0001-<subject>.patch`, `v2-0001-...`, keeping older revisions
  intact.  If code changes after exporting, re-run CI checks and QEMU
  reproduction and re-export immediately so the `.patch` never drifts.
- **GitHub Pull Request submission**: Push the rebased branch to a personal
  fork and open a single focused PR targeting `arceos-org/arceos` `main` (or
  the owning `arceos-org/<crate-repo>` `main`).  Verify all GitHub Actions
  workflows (`Build CI` across all four arches + macOS, `Test CI`, and
  `Build & Deploy docs`) pass green; rebase and squash fixups rather than
  merging `main` into the PR branch.

## Patch Delivery Checklist

- Fuzzing-harness boundary, modular crate ownership (`arceos-org/arceos` vs.
  external `arceos-org/*` crates), and security sensitivity were checked first.
- Upstream `main` (`$TARGET_TREE`) was fetched and checked first to confirm the
  bug is still unfixed upstream (or an upstream fixing commit / crate bump was
  cited and patching was stopped).
- Root cause confirmed in source; fix is minimal, `no_std`-clean, feature-gate
  safe, panic-free (`.get()`, UTF-8 char-boundary checks, `checked_*`
  arithmetic, `AxError` / `LinuxError` returns), respects `SpinNoIrq` /
  `axsync::Mutex` IRQ and SMP rules, and documents all public items.
- `cargo fmt --all -- --check` (plus `clang-format` on touched `ulib/axlibc`
  C/H files), `make clippy` (host + target arch), `make doc_check_missing`,
  and `make unittest_no_fail_fast` succeeded after the final edit.
- Standalone reproducer app (or `syz-crush`) was built against the patched tree
  and run in QEMU without triggering the original panic, trap, or KASAN splat
  (leaving base disk images untouched).
- Commit message uses Conventional Commits (`fix(<scope>): ...`), plain
  distilled prose capped at **five wrapped lines per paragraph** and <=72
  columns, verbatim code excerpt, user-visible impact and feature/arch reach,
  verified non-shallow `Fixes:`, accurate trailers (`Fixes #<num>`,
  `Signed-off-by:`), and flags any `TODO-issue-number` placeholder plainly.
- Exported `<issue-dir>/vN-0001-<subject>.patch` passed `git diff --check` and
  `git apply --check` cleanly against `$BASE_SHA`.
- Hand-off states the verdict in the first line, tested `arceos-org/<repo>`
  `main` commit SHA (plus pinned fuzzing tag/SHA if different), files changed,
  plain-language root cause, exact build / fmt / clippy / doc / unittest / QEMU
  reproducer status (with duration and architectures tested), remaining
  placeholders, and anything left unverified.
