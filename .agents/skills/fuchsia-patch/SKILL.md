---
name: fuchsia-patch
description: >-
  Diagnose, patch, build, format/lint/clippy-check, test in QEMU, Zircon
  core-tests/boot-tests, or syz-crush, draft upstream Fuchsia Gerrit commit
  messages for, and export Fuchsia kernel patch files
  (vN-0001-<subject>.patch). Use when fixing a Fuchsia Zircon C++/Rust kernel
  bug or Starnix Linux-ABI bug (ZIRCON KERNEL PANIC, KASAN invalid-access,
  ASSERT FAILED, ZIRCON KERNEL OOPS / lockdep circular lock dependency,
  Supervisor Page Fault, double fault, unkillable task deadlock, handle-rights
  bypass, or STARNIX KERNEL PANIC), verifying the bug is still unfixed on
  upstream fuchsia.googlesource.com/fuchsia main first, obeying Zircon C++/Rust
  invariants (no spin_loop(), fallible allocation, TA_REQ/TA_EXCL, strict
  provenance, deferred drop, <=100-column wrapping, syscall struct versioning),
  validating with `kia build fuchsia`, `kia create-image fuchsia`, `kia qemu
  fuchsia` + `kia exec fuchsia`, `kia crush fuchsia`, `fx format-code`, `fx
  lint`, `fx core-tests` / `fx run-boot-test`, and preparing Gerrit CLs
  (`Fixed: <issue-id>`, `Change-Id:`) for `git push origin HEAD:refs/for/main`.
---

# Fuchsia Kernel Patch

## Overview

Companion to `fuchsia-bug-report` (the pre-patch Buganizer issue report whose
numeric ID populates `Fixed: <issue-id>` or `Bug: <issue-id>`, or private
Google Bug Hunters VRP disclosure for security vulnerabilities).  Use this
skill to carry a Fuchsia Zircon (C++ or Rust) or Starnix bug from crash signal
to a build-tested, reproduction-verified, `fx format-code` / `fx lint` / test
verified patch saved inside the target issue's working directory
(`<issue-dir>/vN-0001-<subject>.patch`) and ready for Fuchsia Gerrit review.

Unlike Linux (`-kernel bzImage`), Fuchsia boots a QEMU kernel shim
(`linux-x86-boot-shim.bin` / `qemu-boot-shim.bin` / legacy `multiboot.bin`)
paired with an SSH-authorized ZBI (`fuchsia-ssh.zbi`) and an unpacked Fxfs (or
legacy FVM) block image (`fxfs.blk` / `fvm.blk`), and modern Zircon ELF
artifacts (`vmzircon.with-tests` / `vmzircon` / `physzircon`) use
ZSTD-compressed DWARF sections.  Every QEMU/syz-crush validation must therefore
rebuild Fuchsia, re-stage `fuchsia-ssh.zbi` / `fxfs.blk` / decompressed
`zircon.elf` via `kia create-image fuchsia` (automatically run by full
`kia build fuchsia`), and prove the reproducer no longer triggers the crash on
the freshly staged artifacts.

Consult these bundled resources as part of the workflow:

- [commit-message-guide.md](./references/commit-message-guide.md): Detailed
  rules for plain-language upstream Fuchsia commit messages (`[tag][subtag]`
  imperative subjects, <=5-line paragraphs, <=72 columns), impact and
  capability reach, accuracy traps, `Fixed:` vs. `Bug:`, `Test:`, Gerrit
  presubmit footers (`Multiply:`, `Run-All-Tests:`, `Depends-on:`), `Change-Id`
  preservation and cross-referencing, Google CLA and Gerrit review workflow,
  and a worked Zircon example.
- [verify_kernel_fix.sh](./scripts/verify_kernel_fix.sh): Single-command helper
  that optionally runs `fx format-code` / `fx lint` / `fx clippy`, builds
  Fuchsia and stages boot artifacts via `kia` (or `fx build`), and verifies the
  fix via QEMU + standalone reproducer (`kia qemu fuchsia` + `kia exec
  fuchsia`), Zircon kernel boot tests (`setsid -w fx run-boot-test
  core-tests.eng -c kernel.halt-on-panic=false`), or `kia crush fuchsia`.

## Workflow

### Preserve the Bug Signal and Confirm Root Cause

- Identify the crash title (`ZIRCON KERNEL PANIC`, `KASAN detected a ...`,
  `ASSERT FAILED at`, `ZIRCON KERNEL OOPS`, `Circular lock dependency
  detected`, `Lock validation failed`, `ZIRCON UNKILLABLE TASK:`,
  `Supervisor Page Fault`, or `STARNIX KERNEL PANIC`), symbolized backtrace
  (`kia symbolize fuchsia` using `syz-symbolize -os=fuchsia` or
  `-fuchsia-symbolizer` against matching `zircon.elf` / `.build-id`),
  reproducer (`repro.c` / `repro.cc` / `repro.syz` / unit test), and build
  configuration (`args.gn`, `lk_debug_level`, `select_variant`, kernel cmdline)
  before editing source.
- Treat syzkaller titles and stack traces as a *signal*, not proof of root
  cause.  Read the exact crashing source file(s) (`//zircon/kernel/...` C++ or
  Rust, or `//src/starnix/...`) and pinpoint the line that produces or consumes
  the invalid state.
- Treat everything coming from userspace — Zircon syscall arguments,
  `user_in_ptr` / `user_out_ptr` buffers, `zx_handle_t` handles and rights
  (`ZX_RIGHT_*`), VMO/VMAR offsets and lengths, pager/stream/channel/port/futex
  payloads, FIDL messages, and Linux syscall arguments under Starnix — as
  attacker-controlled: identify the unvalidated field, its legal and attacker
  ranges, and the consumer that misuses it.
- Inspect surrounding code in the touched subsystem first (and check nearby
  `AGENTS.md`, `README.md`, `OWNERS`, and `METADATA.textproto` files) so the
  fix matches local Zircon or Starnix idioms for locking, fallible allocation,
  refcounting, and error returns.

### Check Fuchsia Policy, Multi-Repo Context, and Upstream `main` First

Run four Fuchsia gates before writing or exporting any upstream patch:

- **Google CLA, Gerrit auth, and author responsibility**: Upstream Fuchsia
  contributions require a signed Google Contributor License Agreement
  (`https://cla.developers.google.com/`), a Gerrit cookie from
  `https://fuchsia.googlesource.com`, and full human author understanding and
  responsibility per `CONTRIBUTING.md` and RFC-0289.
- **Security embargo gate**: If the bug is an unpatched security vulnerability
  (unprivileged memory corruption, capability bypass, sandbox escape, info
  leak), **do not** push exploit details or a public Gerrit CL before
  coordinating privately via Google Bug Hunters VRP
  (`https://bughunters.google.com/report/vrp`) and the Fuchsia Security Team.
- **Multi-repo (`jiri`) petal and fuzzing-harness boundary gate**: A Fuchsia
  checkout contains multiple nested git repositories (`//`, `//third_party/*`,
  `//vendor/*`).  Before running any `git` action, resolve the exact target git
  repository root (`git -C "$(dirname "$(realpath <file>)")" rev-parse
  --show-toplevel`) so staging and commits target the owning repository.
  Confirm the defect lives in clean upstream Fuchsia code rather than fuzz-only
  `//src/testing/fuzzing/syzkaller` or local `sancov` / omnislash patches.
- **Fetch and confirm on upstream `main`**: Fuzzing campaigns often pin an
  older `mainline` commit or release branch (`releases/f27..f30`).  Fetch
  `https://fuchsia.googlesource.com/fuchsia` `main` into an isolated detached
  worktree under `.workdir/fuchsia/trees/main` (leaving the pinned checkout
  untouched):

```bash
FUCHSIA_SRC="${FUCHSIA_SRC:-.workdir/kernel/fuchsia}"
MAIN_REF="refs/remotes/upstream-fuchsia/main"
TARGET_TREE="$(pwd)/.workdir/fuchsia/trees/main"

GIT_TERMINAL_PROMPT=0 git -C "$FUCHSIA_SRC" fetch --no-tags \
    https://fuchsia.googlesource.com/fuchsia "+refs/heads/main:${MAIN_REF}"
git -C "$FUCHSIA_SRC" worktree add --detach "$TARGET_TREE" "$MAIN_REF"

git -C "$TARGET_TREE" log --oneline -n 20 -- <faulting-files>
```

  - **Stop if already fixed on `main`**: If `git -C "$TARGET_TREE" log` shows
    an upstream commit already closed the root cause, **do not send a duplicate
    patch** — cite the fixing commit `<sha12> ("subject")` and its `Change-Id`
    back to the user instead.
  - **Base upstream CLs on `main`**: Re-verify unpatched reproduction on
    upstream `main` (noting `jiri` prebuilt alignment if working inside a full
    checkout).  If a separate local fix against a pinned release branch
    (`releases/f30`, etc.) is also needed for local testing, label it clearly
    as a local backport rather than confusing it with the upstream `main` CL.
    If the remote is unreachable offline, state plainly that upstream `main`
    was not verified.

### Patch Conservatively Following Fuchsia & Zircon Rules

- **Minimal, single-purpose CL**: Smallest fix that closes the proven defect.
  Do not bundle unrelated cleanups, whitespace sweeps, or file moves with a bug
  fix (per `docs/contribute/contributing-to-zircon/README.md`).  Do not
  generate `Cargo.toml`, `CMakeLists.txt`, or `Makefile` files (Fuchsia uses GN
  and Bazel).  Add the Fuchsia copyright header with the current year to any
  newly created source files.
- **Zircon C++ kernel invariants (`//zircon/kernel/**/*.cc`, `*.h`)**:
  - **Fallible allocation**: Every kernel heap allocation must use
    `fbl::AllocChecker` (checking `ac.check()` and returning
    `ZX_ERR_NO_MEMORY`).  Never use infallible `new` in kernel paths.
  - **Lock ordering and Clang Thread Safety Analysis**: Respect `Guard<Mutex>`,
    `Guard<CriticalMutex>`, `Guard<SpinLock, IrqSave>`, `DECLARE_LOCK`, and
    `TA_REQ` / `TA_EXCL` / `TA_ASSERT` annotations without adding
    `TA_NO_THREAD_SAFETY_ANALYSIS` workarounds.  Verify lock hierarchy under
    `enable_lock_dep=true`.  Defer destroying `fbl::RefPtr` / `HandleOwner` /
    owning objects until after releasing spinlocks, IRQ-disabled scopes, or
    locks whose destructors may block or re-enter.
  - **Safe usercopy and overflow-safe arithmetic**: Access userspace memory
    only through `user_in_ptr` / `user_out_ptr` / `user_inout_ptr` (and never
    while holding spinlocks or preemption-disabled guards).  Check offset and
    length additions/multiplications with overflow-checked helpers (`add_overflow`
    / `mul_overflow`) before page alignment or range indexing.
  - **Handle rights and capability checks**: Enforce exact `ZX_RIGHT_*` checks
    via `HandleTable::GetDispatcherWithRights` and return canonical
    `zx_status_t` codes (`ZX_ERR_ACCESS_DENIED`, `ZX_ERR_INVALID_ARGS`,
    `ZX_ERR_OUT_OF_RANGE`, `ZX_ERR_BAD_STATE`, `ZX_ERR_NO_MEMORY`).
- **Zircon Rust kernel invariants (`//zircon/kernel/**/*.rs`, per
  `zircon/AGENTS.md`)**:
  - **Never use `core::hint::spin_loop()` or `std::hint::spin_loop()`**:
    Broken on `arm64` emulators and a blocking review violation — always use
    `arch_rs::r#yield()` in kernel code (`libarch::r#yield()` in host/shared
    builds).
  - **Fallible kernel allocation**: Use `kalloc::Box`, `try_new`, and return
    `Status::NO_MEMORY` on OOM — never panic on allocation failure.
  - **Strict provenance, pinning, and deferred drop**: Never round-trip
    `*mut T` / `NonNull<T>` through `&T`; never hold `&Self`, `&Thread`, or
    lock guards across blocking, rescheduling, page-fault, or unlock/teardown
    boundaries; defer dropping owning pointers (`RefPtr`, `HandleOwner`,
    `kalloc::Box`) outside spinlock, IRQ-off, or preempt-disabled scopes.
  - **Unsafe soundness and FFI hygiene**: Every `pub fn` or `extern "C" fn`
    with unchecked preconditions must be `unsafe` with a `# Safety` doc
    comment; place `// SAFETY:` comments strictly above each `unsafe` block;
    use `zr::slice_from_raw_parts[_mut]` when C pointers may be null with
    `len == 0`; use `assert!()` (not `debug_assert!()`) for release-build
    soundness checks on safe APIs.
- **Syscall ABI, cmdline, and `LINT.IfChange` discipline**:
  - **Never mutate syscall structs in place**: Do not change the layout, size,
    or field meaning of `zx_info_*_t` or structs under
    `//zircon/system/public/zircon/` or `//sdk/rust/zx-types`; version them per
    `docs/development/kernel/syscall_struct_versioning.md`.
  - **Kernel cmdline docs**: If adding or changing `kernel.*` options, update
    `//docs/reference/kernel/kernel_cmdline.md`.
  - **`LINT.IfChange` / `LINT.ThenChange`**: Update every mirrored target block
    in the same CL; never add `NO_IFTTT=` unilaterally.
  - **Formatting width**: Wrap all added `.cc`, `.h`, and `.rs` lines —
    including comments (`//`, `///`, `//!`), strings, and macro bodies — to
    `<= 100` columns.
- **Starnix Rust invariants (`//src/starnix/kernel/**/*.rs`, per `AGENTS.md`)**:
  - Respect Starnix `Locked<L>` lock-level ordering, return Linux `Errno`
    (`error!(EINVAL)`, `error!(EFAULT)`, ...) instead of panicking on untrusted
    user input, use Rust edition 2024 for new GN targets, and avoid removed
    APIs (`fuchsia_zircon`, `zx::AsHandleRef`, `lazy_static!`, detached
    `fuchsia_async::Task::spawn(...).detach()`).
- **Add a regression test**: Per `zircon/AGENTS.md` and
  `docs/contribute/commit-message-style-guide.md`, include a focused regression
  test (`//zircon/system/utest/core/...`, kernel `#[unittest::test]` using
  `unittest::assert_*` / `expect_*` / `unwrap_ok!` — never `core::assert!` or
  `.unwrap()` — or Starnix test) verified to fail pre-fix (including on
  `lk_debug_level_0` with lockdep disabled when testing Zircon assertions) and
  pass post-fix.

### Build, Stage Artifacts, Format/Lint, and Validate Every Patch

Run formatting, linting, build, and runtime verification with generous timeouts
(or asynchronously — never poll in a loop or kill an active `fx build` early;
remember `fx` enables quiet output in agent environments, so silence while
building is normal progress):

```bash
# Format modified files and run SHAC lint from the target git repository root
# (never pass --all for routine formatting; pass --include-untracked for new files):
(cd "$TARGET_TREE" && scripts/fx format-code && scripts/fx lint)

# For Rust edits, run clippy too:
(cd "$TARGET_TREE" && scripts/fx clippy)
```

Validate compilation across architectures (per
`docs/contribute/contributing-to-zircon/README.md`, Zircon changes should stay
buildable on both `x64` and `arm64`, e.g., `fx multi bringup-cq` or explicit
`out/x64` and `out/arm64` builds when both boards are configured; report plainly
which architectures were built vs. not checked):

```bash
# Fast scoped iteration check on Zircon kernel:
./bin/kia build fuchsia -sourcedir "$TARGET_TREE" -skip-set -target //zircon/kernel -jobs 16

# Full incremental rebuild + automatic artifact refresh (zircon.elf, kernel shim,
# fuchsia-ssh.zbi, fxfs.blk) before booting QEMU or running syz-crush:
./bin/kia build fuchsia -sourcedir "$TARGET_TREE" -skip-set -jobs 16
```

Validate the fix against BOTH the reproducer and Zircon/Fuchsia regression
tests using the bundled verification helper or `kia` directly:

```bash
# Single-VM QEMU + standalone Zircon C/C++ or .syz reproducer via bundled helper:
FUCHSIA_SRC="$TARGET_TREE" \
    bash .agents/skills/fuchsia-patch/scripts/verify_kernel_fix.sh \
    --format-check --lint --repro repro/repro.c

# Zircon kernel boot tests / core-tests (CRITICAL: detach stdin via setsid -w
# </dev/null to avoid SIGTTIN/SIGTTOU stop, override halt-on-panic=false so
# panics exit QEMU cleanly, and check log for "All tests passed" / "[  PASSED  ]"
# because x64 graceful-shutdown may exit 31 even when all tests pass):
setsid -w timeout 1800 "$TARGET_TREE/scripts/fx" run-boot-test core-tests.eng \
    -c kernel.halt-on-panic=false --kernel-unittest <suite> \
    </dev/null > /tmp/fuchsia-boot-test.log 2>&1

# Component / Starnix tests (fx test manages emulator and package repo):
(cd "$TARGET_TREE" && scripts/fx test <target> --test-filter <pattern>)

# Multi-VM statistical verification via kia crush fuchsia (HostFuzzer mode):
./bin/kia crush fuchsia -config repro/repro.cfg -infinite=false repro/repro.syz
```

Check these Fuchsia-specific verification traps before trusting a run:

- **Stale `fuchsia-ssh.zbi` / `zircon.elf` after `fx build`**: Rebuilding
  Zircon alone does **not** refresh `out/<board>/syzkaller/fuchsia-ssh.zbi` or
  decompressed `out/<board>/syzkaller/obj/zircon.elf`!  Always re-run
  `kia create-image fuchsia` (or omit `-no-refresh` on full `kia build
  fuchsia`) before booting QEMU or `syz-crush`.
- **`syz-crush` config alignment**: Confirm `vm.kernel`, `vm.initrd`, `image`,
  `sshkey`, `kernel_obj` (containing freshly decompressed `zircon.elf`), and
  `kernel_src` all point to the freshly built `$TARGET_TREE` output directory,
  and remember Fuchsia uses `HostFuzzer=true` (`bin/fuchsia_<arch>/syz-execprog`
  on host invoking guest `syz-executor` inside `fuchsia-ssh.zbi` over SSH).
- **Non-interactive QEMU hangs (`SIGTTIN`/`SIGTTOU`) and panic shell**: When
  running `fx run-boot-test`, `fx core-tests`, or `fx qemu` non-interactively,
  always wrap with `setsid -w ... </dev/null` and `-c kernel.halt-on-panic=false`
  (with `kia qemu fuchsia`, pass `-no-halt-on-panic`).
- **Low-cost debug logging**: Use `dprintf(INFO, ...)` / `kprintln!` in Zircon
  (outlining multi-argument logs in hot loops into `#[cold] #[inline(never)]`
  helpers), `tracing::warn!` / `log_warn!` in Starnix, and capture serial output
  via `kia qemu fuchsia -log ...` or `fx serial` (serial captures crash tails
  that `ffx log` drops on hard panics).

Interpret verification outcomes strictly:

- If `fx build`, `fx format-code`, `fx lint`, or `fx clippy` fails, fix every
  error before booting or running tests.
- If artifact staging (`kia create-image fuchsia`) fails, never test against
  stale `fuchsia-ssh.zbi` or `zircon.elf`.
- If reproduction still triggers the original panic, KASAN splat, assertion, or
  lockdep OOPS, revisit the root cause and revise the patch.
- If reproduction surfaces a *different* panic or fault, separate it from the
  original bug and report both signals distinctly.
- If validation could not run (missing checkout, missing prebuilts/sysroot,
  missing `syz-crush`, or offline upstream fetch), say so plainly — never claim
  a bug is fixed without a clean build, refreshed boot artifacts, and clean
  reproduction run.

### Write the Upstream Fuchsia Gerrit Commit Message

Read [commit-message-guide.md](./references/commit-message-guide.md) before
drafting or auditing the commit message.  Write in **plain, everyday English**
(short direct sentences, concrete action verbs, no unexplained jargon) so any
Fuchsia reviewer unfamiliar with the module understands it on first read.  Keep
the commit log concise and distilled (**~15–35 body lines**), hard-wrapped at
**<=72 columns**, with **every prose paragraph capped at five wrapped lines**,
covering these parts in order:

- **Subject**: `[tag][subtag] <imperative summary>` (e.g.,
  `[kernel][vm] Reject unaligned range in VmCowPages::TakePagesLocked` or
  `[starnix] Validate mmap length before page rounding`), ~50 characters
  preferred (strictly <=72 characters), capitalized after tags, imperative
  mood, no trailing period, **no Buganizer ID in the subject line**.  Keep the
  subject consistent across local revisions.
- **The assumption + verbatim code excerpt**: Orient a stranger to what the
  subsystem is doing in plain words, state what the code assumes, and quote the
  exact 1–4 source lines (indented, staying <=72 columns) relying on it.
- **Why the assumption fails**: Name the unvalidated syscall argument,
  missing handle right, integer wrap, lock-order inversion, or unsafe lifetime
  bug (citing related changes by Gerrit `Change-Id`, not git SHA or Gerrit URL,
  per `docs/contribute/commit-message-style-guide.md`), and trace the concrete
  mechanism producing the bad state.
- **Impact and reach**: State what happens on a running Fuchsia system
  (`ZIRCON KERNEL PANIC`, KASAN corruption, lockdep deadlock, or Starnix crash),
  whether it fires on clean default builds or requires specific GN/cmdline
  options, and what capability or handle rights reach it.  Drop fuzzer
  provenance fluff.
- **The fix in imperative mood**: State what the CL changes ("Validate ...",
  "Check ...", "Drop the lock before ...") and justify placement if a reviewer
  would ask.
- **Final footer paragraph** (ALL footers grouped in the **last paragraph**
  with **no blank lines between them** so Git, Gerrit, and Fuchsia CQ parse
  every trailer):
  - `Fixed: <issue-id>` — canonical closing footer (`Fixes:` also works; **never
    use `Fix:`**) when this CL resolves the Buganizer issue filed via
    `fuchsia-bug-report`.  Use `Bug: <issue-id>` only for intermediate/partial
    CLs in a stack or parent tracking bugs that should remain open.  **Never
    invent an issue ID**; omit or mark `Fixed: TODO-issue-id` and flag at
    hand-off.
  - `Test: <actual tests executed>` — optional human-readable summary of tests
    run (for example, `Test: fx core-tests --gtest_filter=...` or `Test: fx
    run-boot-test core-tests.eng --kernel-unittest ...`); omit rather than
    writing `Test: None` if no tests were run.
  - Optional Gerrit presubmit options when appropriate: `Multiply: <test_name>`
    (deflake new/modified tests in CQ), `Run-All-Tests: true` (recommended for
    cross-cutting Zircon kernel changes), `Depends-on: <Change-Id>` (cross-repo
    stack).  Always remove `Build-Only: true` before submitting.
  - `Change-Id: I<40-hex>` — generated by Fuchsia's Gerrit `commit-msg` hook;
    **always preserve** across `git commit --amend` and `git rebase` (when
    squashing multiple commits, keep ONLY the earliest commit's `Change-Id`).

### Run Checks, Export `vN-0001-<subject>.patch`, and Upload to Gerrit

Rebase the verified fix cleanly onto `origin/main` (`BASE_SHA`), run final
format/lint/whitespace checks, and export the local patch revision into the
target issue's working directory (`<issue-dir>`, such as
`.workdir/fuchsia/issue-analysis/<hash>/`):

```bash
ISSUE_DIR="$(realpath <issue-dir>)"
BASE_SHA="$(git -C "$TARGET_TREE" rev-parse HEAD)"
git -C "$TARGET_TREE" checkout -B fix/<topic>
(cd "$TARGET_TREE" && scripts/fx format-code && scripts/fx lint)
git -C "$TARGET_TREE" add <files>
git -C "$TARGET_TREE" commit -F commit.txt

# Verify whitespace and clean patch application:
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
  `<issue-dir>/v1-0001-<subject>.patch`, `v2-0001-...`, keeping older files
  intact.  If any code changes after exporting, re-run `fx format-code`, `fx
  lint`, build + artifact refresh + reproducer/tests, and re-export immediately
  so the `.patch` file never drifts from `$TARGET_TREE`.
- **Fuchsia Gerrit submission procedure**:
  - Push the committed change directly to Gerrit:

```bash
GIT_TERMINAL_PROMPT=0 git -C "$TARGET_TREE" push origin HEAD:refs/for/main
```

  - Open the resulting CL on `https://fuchsia-review.googlesource.com`, add
    reviewers from the nearest `OWNERS` file, and monitor CQ tryjobs via
    `fx gh pr checks <change_id>[/<patchset>] -v`.
  - When updating a CL after review feedback, run `fx format-code`, stage
    changes, run `git commit --amend` **preserving the exact `Change-Id:`
    footer**, re-verify, and re-push `HEAD:refs/for/main`.
  - Only committers can trigger CQ+2 submission; external contributors ask an
    approving `OWNERS` reviewer (`Code-Review +2`) to submit the CL to CQ.

## Patch Delivery Checklist

- Google CLA, Gerrit auth, RFC-0289 author responsibility, security embargo
  gate, multi-repo `jiri` git root, and fuzzing-harness boundaries were checked
  first.
- Upstream `fuchsia.googlesource.com/fuchsia` `main` (`$TARGET_TREE`) was
  fetched and checked first to confirm the bug is still unfixed upstream (or an
  upstream fixing commit `<sha12>` / `Change-Id` was cited and patching was
  stopped).
- Root cause confirmed in source; fix is minimal, obeys Zircon C++ / Rust or
  Starnix invariants (fallible allocation, `TA_REQ`/`TA_EXCL`, no `spin_loop()`,
  strict provenance, deferred drop, no in-place syscall struct mutation,
  `LINT.IfChange` sync, `<=100` column line wrap), and includes a regression
  test when appropriate.
- `fx format-code`, `fx lint` (and `fx clippy` for Rust edits), `kia build
  fuchsia` / `fx build` (plus `arm64` / `x64` cross-arch check when touching
  arch-independent Zircon code), and artifact refresh (`kia create-image
  fuchsia`) succeeded after the final code edit.
- Reproducer ran against the freshly rebuilt and refreshed boot artifacts
  (`kia qemu fuchsia` + `kia exec fuchsia`, `kia crush fuchsia`, and/or
  `setsid -w fx run-boot-test core-tests.eng -c kernel.halt-on-panic=false`
  checked for `All tests passed` / `[  PASSED  ]`) and no longer triggered the
  crash.
- Commit message uses `[tag][subtag]` imperative subject without bug IDs, plain
  distilled prose with **<=5 wrapped lines per paragraph** at **<=72 columns**,
  verbatim code excerpt, impact and capability reach, and a single contiguous
  footer paragraph (`Fixed:` or `Bug:` — never `Fix:`, accurate `Test:`,
  preserved `Change-Id:`, no leftover `Build-Only: true`).
- Exported `<issue-dir>/vN-0001-<subject>.patch` passed `git diff --check` and
  `git apply --check` cleanly against `$BASE_SHA`.
- Hand-off states the verdict in the first line, tested `fuchsia.git` `main`
  SHA (and pinned/release SHA if different), files changed, plain-language root
  cause, exact format / lint / build / artifact-refresh / reproducer /
  core-tests status (with duration and architectures built), remaining
  placeholders, and anything left unverified.
