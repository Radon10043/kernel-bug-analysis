---
name: fuchsia-bug-report
description: >-
  Draft, structure, or audit a Fuchsia bug report for Fuchsia Issue Tracker
  (issues.fuchsia.dev / Buganizer) or a private security vulnerability report
  for the Google Bug Hunters VRP (bughunters.google.com/report/vrp) before
  submitting a Gerrit CL — checking security sensitivity, fuzzing-harness vs.
  clean upstream boundaries, petal/component routing via METADATA.textproto and
  OWNERS (Zircon C++/Rust kernel vs. Starnix vs. FIDL/driver/storage/netstack
  vs. third_party), and duplicate issues first, verifying the bug is still
  unfixed on upstream fuchsia.googlesource.com/fuchsia main in an isolated
  worktree, collecting measured environment and args.gn metadata, trimmed
  ANSI-free symbolized crash logs via `kia symbolize fuchsia` (syz-symbolize or
  native symbolizer/ffx debug symbolize), symptom-to-cause-to-impact root-cause
  analysis, and minimal standalone Zircon C/C++, Zircon core-test, or Starnix
  reproducers so the resulting Buganizer ID can populate `Fixed: <issue-id>` in
  fuchsia-patch.
---

# Fuchsia Bug Report

## Overview

Companion to `fuchsia-patch` (diagnosis, minimal Zircon C++/Rust or Starnix
fix, upstream `main` verification, `kia` / `fx` build, `fx format-code`, `fx
lint`, `fx core-tests` / QEMU / `syz-crush` validation, Gerrit commit message
crafting, and `.patch` export).  Use this skill to organize verified evidence
and draft or audit a Fuchsia Issue Tracker (Buganizer) report *before*
uploading a Gerrit CL, so that its numeric Buganizer ID
(`https://issues.fuchsia.dev/issues/<issue-id>`, shorthand
`https://fxbug.dev/<issue-id>`) can populate `Fixed: <issue-id>` (or
`Bug: <issue-id>`) in `fuchsia-patch` — or, for security vulnerabilities, so
the Fuchsia Security Team coordinates a private fix via Google Bug Hunters.

The bug report and the Gerrit commit message explain the same bug to two
different readers:

- The **Gerrit commit message** (handled by `fuchsia-patch`) has to prove the
  analysis was **measured** — exact struct fields, lock annotations, handle
  rights, offsets, and short verbatim code excerpts.
- The **bug report** has to be **understood on first read by a Fuchsia engineer
  or triager who has never opened the failing subsystem**, and give them
  everything needed to reproduce the crash on a clean upstream `main` build.

Write the bug report analysis fresh instead of pasting the commit message in.
Save local drafts directly inside the target issue's working directory (for
example, `.workdir/fuchsia/issue-analysis/<hash>/`, without overwriting
`report`) unless the user specifies another path:

- **Public Fuchsia Issue Tracker report (default)**:
  `<issue-dir>/issue-report.md` — clean Markdown following Fuchsia's official
  *Report an issue* guide (`docs/contribute/report-issue.md`, `Fuchsia Default`
  template), with a routing/metadata header at the top and a paste-ready issue
  body below.
- **Private security vulnerability report**: `<issue-dir>/security-report.md` —
  following Fuchsia's official *Report a security issue* guide
  (`docs/contribute/report-security-issue.md`) for submission through the
  Google Bug Hunters reporting form (`https://bughunters.google.com/report/vrp`,
  Fuchsia target `189296641`) or Buganizer `Fuchsia > Security > Vulns`.

## Triage Policy, Component Routing, and Channel Before Drafting

Check four Fuchsia community gates before preparing any upstream report:

- **Security sensitivity gate (check first)**: If the bug is a security
  vulnerability — such as unprivileged Zircon kernel memory corruption (KASAN
  READ/WRITE/overlap, heap/slab use-after-free, out-of-bounds access, physical
  page double-free), capability or handle-right bypass (`ZX_RIGHT_*`), Starnix
  or component sandbox escape, arbitrary kernel memory disclosure, or a
  remotely triggerable network/driver crash — **do not** file a public
  `issues.fuchsia.dev` bug or upload exploit details to public Gerrit.  Route
  it privately through the **Google Bug Hunters reporting form**
  (`https://bughunters.google.com/report/vrp`, Fuchsia target `189296641`,
  eligible under the Android and Google Devices Security Reward Program) or
  Buganizer component **`Fuchsia > Security > Vulns`** (`Fuchsia Security
  external bug report` template), and save the draft as
  `<issue-dir>/security-report.md`.
- **Fuzzing-harness versus clean upstream boundary gate**: Local fuzzing trees
  (such as `releases/f27..f30` or instrumented `mainline` checkouts) often
  layer non-upstream changes onto Fuchsia — including custom
  `//src/testing/fuzzing/syzkaller` patches, local `sancov` / `kasan-sancov`
  kernel coverage hooks (`zircon/kernel/lib/instrumentation/sancov*`,
  `zircon/kernel/lib/syscalls/object_property.rs`, custom thread-lifecycle
  unkillable-task oracles), `syz-executor` ZBI overrides, or aggressive debug
  kernel command lines (`kernel.pmm.alloc-random-should-wait=true`,
  `kernel.compression.random-debug-compress=true`).  Confirm the defect exists
  in clean upstream Fuchsia code:
  - **Never report crashes inside fuzz-only code** (`syz-executor`, local
    `sancov` hooks, or local fuzzing patches).
  - Distinguish build tiers clearly: mainline Zircon builds `lk_debug_level_2`
    (`eng`, `DEBUG_ASSERT` active) versus `lk_debug_level_0` (`user` /
    `userdebug`), and optional GN flags such as `--variant=kasan`,
    `enable_lock_dep=true`, and `scheduler_extra_invariant_validation=true`.
    If a bug only fires with KASAN, lockdep, `DEBUG_ASSERT`, or a specific
    kernel cmdline flag, state that exact precondition explicitly and verify
    the underlying defect directly in clean upstream source.
- **Component, petal, and `METADATA.textproto` / `OWNERS` routing**: Fuchsia is
  a multi-repo (`jiri`) workspace (`https://fuchsia.googlesource.com/fuchsia`
  plus `third_party/*` and petals).  Identify the exact owning subsystem before
  drafting:
  - Walk upward from the faulting file to read the nearest `METADATA.textproto`
    (`trackers.issue_tracker.component_id`) and `OWNERS` file:
    - **`//zircon/kernel/`** (both C++ and Rust kernel code, e.g., `vm/`,
      `object/`, `kernel/`, `lib/syscalls/`, `arch/`, `dev/`, `hypervisor/`):
      Buganizer component ID `1478131` (`zircon/kernel/METADATA.textproto`).
    - **`//zircon/vdso/`** and **`//zircon/system/`**: Zircon syscall ABI,
      vDSO, core tests, and low-level libraries.
    - **`//src/starnix/`** (or legacy `//src/proc/bin/starnix`): Starnix Rust
      Linux-ABI kernel runner (fuzzed via Linux syscalls; note that plain
      userspace Rust panics are distinct from `STARNIX KERNEL PANIC`).
    - **`//src/devices/`**, **`//src/storage/`**, **`//src/connectivity/`**,
      **`//src/sys/`**: Userspace drivers, Fxfs/FVM/blobfs storage, Netstack,
      and Component Framework.
    - **`//third_party/`**: Check whether the defect originates in an external
      upstream project before filing against Fuchsia.
  - **Search for duplicates first**: Search open and closed issues on
    `https://issues.fuchsia.dev` *and* open/recently merged CLs on
    `https://fuchsia-review.googlesource.com` by faulting function name,
    assertion string, or subsystem tag (`[kernel][vm]`, `[starnix]`, etc.).
- **Human verification and Code of Conduct**: All reports must comply with the
  Fuchsia Code of Conduct (`CODE_OF_CONDUCT.md`) and RFC-0289 responsibility
  principles — every factual claim, source citation, and reproducer in the
  submitted report must be independently verified by the reporter against live
  source and logs.

## Verify Against Upstream `main` First

Confirm the bug still reproduces on the latest upstream
`https://fuchsia.googlesource.com/fuchsia` `main` branch before filing a report
(fuzzing campaigns often run against a pinned `mainline` commit or a release
branch like `releases/f27..f30`).  Never mutate the pinned local checkout;
fetch upstream `main` into an isolated detached worktree under
`.workdir/fuchsia/trees/main`:

```bash
FUCHSIA_SRC="${FUCHSIA_SRC:-.workdir/kernel/fuchsia}"
MAIN_REF="refs/remotes/upstream-fuchsia/main"
MAIN_TREE="$(pwd)/.workdir/fuchsia/trees/main"

GIT_TERMINAL_PROMPT=0 git -C "$FUCHSIA_SRC" fetch --no-tags \
    https://fuchsia.googlesource.com/fuchsia "+refs/heads/main:${MAIN_REF}"
git -C "$FUCHSIA_SRC" worktree add --detach "$MAIN_TREE" "$MAIN_REF"

# Inspect recent commits touching the faulting file(s):
git -C "$MAIN_TREE" log --oneline -n 20 -- <faulting-files>
```

If `$MAIN_TREE` already exists from a prior check, update it cleanly with
`git -C "$MAIN_TREE" checkout --detach "$MAIN_REF"`.  Note that a full Fuchsia
`fx build` requires matching `jiri`-synced prebuilts and `third_party/`
sub-repositories; if `$MAIN_TREE` shares the host `jiri` checkout or cannot
build standalone due to petal/prebuilt skew, check `git log` on `$MAIN_TREE` to
verify the vulnerable code is unchanged on upstream `main`, and build/reproduce
on a clean `jiri update` checkout (or state plainly which exact upstream
revision was source-checked versus runtime-executed).

When building and verifying a clean upstream Fuchsia tree with `kia` (without
fuzzing patches or `--variant=kasan-sancov`):

```bash
# Clean upstream core.x64 build and artifact staging (SSH ZBI, fxfs.blk, zircon.elf):
./bin/kia build fuchsia -sourcedir "$MAIN_TREE" -config config/fuchsia/fuchsia.toml -jobs 16

# Boot clean Fuchsia VM under QEMU (-snapshot, serial console logged to kernel.log):
./bin/kia qemu fuchsia -sourcedir "$MAIN_TREE" -log "$ISSUE_DIR/kernel.log" -no-halt-on-panic

# Cross-compile and run a standalone Zircon C/C++ reproducer (or ELF) over SSH:
./bin/kia exec fuchsia -sourcedir "$MAIN_TREE" "$ISSUE_DIR/repro.c"
```

Act strictly on the result:

- **Still reproduces on upstream `main`**: Ground the report's crash excerpt,
  symbolized stack trace, root-cause analysis, and any optional proposed fix on
  a single consistent revision (never mix a stack trace from `releases/f30` or
  a fuzz-patched tree with line numbers or excerpts from upstream `main`).
- **Already fixed on upstream `main`**: Verify the fixing commit in
  `git -C "$MAIN_TREE" log --oneline <pinned-sha>..HEAD -- <faulting-files>`
  actually closed the root cause rather than shifting timing.  **Stop and do
  not file a duplicate bug report** — cite the fixing commit
  `<sha12> ("subject")` (and its Gerrit `Change-Id` if present) back to the
  user instead.
- **Cannot fetch (offline or network restriction)**: Never claim upstream
  `main` was verified; state plainly to the user and in the draft which exact
  local `fuchsia.git` (and `integration`, if present) revision was tested.

## Buganizer Metadata, Environment Info, and Log Preparation

Populate every factual field directly from live workspace inspection — never
guess commit hashes, GN args, component IDs, QEMU versions, or line numbers:

- **Component, template, and title**:
  - Record the Buganizer component from `METADATA.textproto` (for example,
    component `1478131` for `//zircon/kernel`, or `Fuchsia` default if external
    reporters can only pick top-level `Fuchsia`, noting the target subsystem in
    the title and body for triagers; `Fuchsia > Security > Vulns` or Google Bug
    Hunters for security vulnerabilities).
  - Write a concise, concrete title using Fuchsia's `[tag]` convention naming
    the failure class and subsystem — for example:
    - `[kernel][vm] ASSERT FAILED in VmCowPages::TakePagesLocked on cloned pager VMO`
    - `[kernel][object] KASAN invalid-access write in ChannelDispatcher::WriteSelf`
    - `[kernel][lockdep] Circular lock dependency between VmObject lock and Pager lock`
    - `[starnix] Kernel panic on unchecked offset in mmap handler`
  - Never leak host-specific filesystem paths (such as `/vol/...`, `/root/...`,
    or `/home/...`) into the title or crash excerpt.
- **Environment fields**:
  - **Repository revision**: `git -C "$TARGET_TREE" rev-parse HEAD` (12-char
    short SHA and full 40-char SHA, plus `integration` commit SHA if checked
    out via `jiri`, and Fuchsia release branch/version if applicable).
  - **Product, board, and `args.gn`**: Exact `build_info_product` /
    `build_info_board` (e.g., `core.x64` or `core.arm64`), `compilation_mode`,
    `select_variant` (clean default vs. `["kasan"]`), `lk_debug_level`
    (`lk_debug_level_2` eng vs. `lk_debug_level_0` userdebug), and any enabled
    GN checks (`enable_lock_dep`, `scheduler_extra_invariant_validation`).
  - **Kernel command line**: Note whether standard QEMU/ffx defaults trigger
    the issue or whether extra `kernel.*` cmdline flags are required.
  - **Target architecture and emulator / hardware**: `x64` (`amd64`), `arm64`,
    or `riscv64`; `qemu-system-<arch> --version` (or `ffx emu` version), KVM
    vs. TCG, vCPU count, RAM size, or physical device board name.
  - **Host OS**: `uname -a` from the build/test machine.
- **Symbolized crash excerpt**:
  - Symbolize `kernel.log` against the **matching** unstripped Zircon ELF
    (`zircon.elf`, `vmzircon.with-tests`, `vmzircon`, or `physzircon`) or
    `.build-id` directory — never against a mismatched revision.
  - **Important ZSTD DWARF note**: Modern Zircon builds compress DWARF debug
    sections with ZSTD; run `kia create-image fuchsia` (which invokes
    `llvm-objcopy --decompress-debug-sections`) before passing `zircon.elf` to
    Go-based `syz-symbolize`, or use Fuchsia's native `symbolizer` directly:

```bash
# Option A: syz-symbolize (extracts canonical crash title and bt#NN frames):
./bin/kia symbolize fuchsia \
    -sourcedir "$TARGET_TREE" \
    -arch x64 \
    -log "$ISSUE_DIR/kernel.log" \
    -output "$ISSUE_DIR/report"

# Option B: native Fuchsia symbolizer (best for raw {{{reset}}} / {{{bt:...}}}
# markup across Zircon kernel, Rust frames, and Starnix / userspace crashes):
./bin/kia symbolize fuchsia \
    -fuchsia-symbolizer \
    -sourcedir "$TARGET_TREE" \
    -arch x64 \
    -log "$ISSUE_DIR/kernel.log" \
    -output "$ISSUE_DIR/report"
```

  - Trim noisy early boot output, PCI/ACPI probing, `stopping other cpus`,
    `halting cpu`, and repeated module-list lines while keeping the exact
    `ZIRCON KERNEL PANIC` / `ZIRCON KERNEL OOPS` / `STARNIX KERNEL PANIC`
    header, `ASSERT FAILED at (...)` or `KASAN detected a ...` or `Lock
    validation failed` banner, faulting `RIP`/`FAR`/`CR2` register lines,
    symbolized backtrace frames (`#0` / `bt#00` ..), and `Halted` /
    `{{{reset:end}}}` footer.
  - **Strip ANSI escape sequences** (`\x1b[...m`), stray `\r` bytes, and
    build-host path prefixes (keep clean tree-relative paths such as
    `zircon/kernel/vm/vm_cow_pages.cc:1234` or `src/starnix/kernel/...`).
  - Spot-check every causal frame against `$TARGET_TREE` so file paths and line
    numbers match the exact commit cited in `## Environment`.
- **Trigger, privilege, and reproducibility**:
  - State plainly which Zircon syscall(s), handle rights (`ZX_RIGHT_*`), FIDL
    protocol, or Linux syscall (for Starnix) trigger the bug, whether an
    unprivileged process/component can reach it without special root resources
    (`zx_root_resource` / privileged capabilities), and how reliably it
    reproduces (for example, deterministic `5/5` runs vs. racy `~2/10` runs).

## Writing the Root Cause

Verify every cited file path, line number, struct field, lock annotation, and
call chain directly against `$TARGET_TREE` source before writing.  Order the
root-cause analysis **symptom -> cause -> impact**, keeping **every prose
paragraph to at most five wrapped lines** (wrapped cleanly around 72–75 columns,
splitting multi-step causes at natural logical boundaries):

- **Symptom (what the panic, KASAN splat, or lockdep OOPS literally shows,
  restated as a state)**: Open with the concrete broken state reported by the
  kernel — for example, "`VmCowPages::TakePagesLocked()` trips
  `DEBUG_ASSERT(page->state() == vm_page_state::OBJECT)` because a page found
  in the cloned page list was already loaned back to the PMM" — followed by the
  minimum context needed to see why that path runs.
- **Cause (why that state arises)**: Name the regressing commit as
  `commit <sha12> ("subject")` (and Gerrit `Change-Id` if known) when proven,
  then trace the concrete missing bounds/rights check, integer overflow, lock
  inversion, stale reference, or unsafe Rust/FFI invariant break carrying every
  precondition it depends on.
- **Impact (what it costs)**: State the concrete effect on a running Fuchsia
  system — whole-device `ZIRCON KERNEL PANIC` reboot/halt, kernel memory
  corruption (KASAN), deadlock/hung task, or Starnix container crash — paired
  with the capability/handle-right reach required, without speculative claims.

Avoid chronological commit-log order (attacker input -> full syscall dispatch
-> final panic) in the bug report: leading with the symptom lets a Fuchsia
triager or kernel engineer unfamiliar with the specific file follow the story
immediately.

### Naming Functions and Numbers Selectively

- **Name only the functions that carry a step of the story.**  Drop generic
  trap/syscall entry and panic boilerplate (`x86_syscall`, `wrapper_...`,
  `platform_halt`, `panic_start`, `core::panicking::panic_fmt`, `__asan_load*`)
  in prose unless a frame performs a causal check or acquires a lock.
- **Prefer plain action verbs over subsystem noun-stacks.**  Explain any
  Fuchsia-specific primitive where it first appears in half a plain clause —
  for example, `VmObjectPaged` / `VmCowPages` (paged virtual memory objects and
  copy-on-write page trees), `VmAddressRegion` / VMAR (a process's virtual
  address space region), `HandleTable` / `Dispatcher` (kernel capability table
  and underlying object), `Guard<Mutex>` / `TA_REQ` (compile-time checked
  Zircon locks), `user_in_ptr` / `user_out_ptr` (checked userspace pointer
  wrappers), or Starnix `Locked<L>` (typed lock-level tokens).
- **Reserve reproducer arithmetic trivia for `fuchsia-patch`'s commit
  message.**  Describe the broken condition conceptually in the bug report;
  keep exact byte offsets or fuzz constants for the commit log unless a
  specific constant (such as `PAGE_SIZE`, `ZX_RIGHT_WRITE`, or `UINT64_MAX`
  wrap) directly explains the crash.

## Compressing Without Breaking the Claim

Re-read the faulting function in `$TARGET_TREE` after every tightening pass and
watch for four recurring errors:

- **Dropping a precondition turns a true claim into a falsehood.**  Always keep
  required conditions intact (such as `SMP >= 2`, `lk_debug_level_2`
  `DEBUG_ASSERT`, `enable_lock_dep=true`, `--variant=kasan`, specific
  `kernel.*` cmdline flags, or a required `ZX_RIGHT_*` capability).
- **Reordering sentences reverses the source mechanism.**  Check the exact
  ordering of lock acquisitions/releases, `VmCowPages` hierarchy updates,
  `fbl::RefPtr` decrements, `user_copy` faults, and handle-table removals
  against the source.
- **Swapping thread/CPU subjects in concurrent bugs.**  In races between two
  user threads, a pager source and a faulting thread, or a VMO child and
  parent, verify every sentence's subject against the captured backtrace so a
  contending thread's action is never attributed to the panicking thread.
- **Elliptical fragments stop parsing.**  Keep complete sentences and intact
  connectives ("so", "because", "meanwhile") after tightening prose.

## Reproduction Steps, Expected Behavior, and Formatting Mechanics

Follow Fuchsia's `docs/contribute/report-issue.md` and
`docs/contribute/report-security-issue.md` conventions closely:

- **Minimal, clean-tree reproduction steps**:
  - For **Zircon syscall bugs**: Provide a minimal standalone C/C++ reproducer
    calling `zx_*` syscalls directly (cross-compiled with Fuchsia's prebuilt
    `clang --target=x86_64-unknown-fuchsia --sysroot=... -lzircon` or via
    `./bin/kia exec fuchsia repro.c`), OR a minimal Zircon core-test case under
    `//zircon/system/utest/core/...` runnable via `fx core-tests` (recommended
    by Fuchsia's *Report an issue* guide when a unit test captures the bug).
    Embed the reproducer inline in a fenced `c` / `cpp` block when short
    (under ~50 lines), or attach it directly as a plain file.
  - For **Starnix Linux-ABI bugs**: Provide a minimal static Linux C reproducer
    (`gcc -static -pthread -O2 repro.c -o repro`) and exact steps to run it
    inside a Starnix container.
  - **Security PoC attachment rule** (`report-security-issue.md`): Minimize
    proof-of-concept files and attach them **directly** to the Bug Hunters
    issue — **never wrap them inside `.zip` or `.tar` archives**, and scrub all
    personal or confidential host paths/data.
- **Expected behavior**: State the exact Zircon `zx_status_t` error code
  (`ZX_ERR_INVALID_ARGS`, `ZX_ERR_ACCESS_DENIED`, `ZX_ERR_OUT_OF_RANGE`,
  `ZX_ERR_NO_MEMORY`, `ZX_ERR_BAD_HANDLE`, `ZX_ERR_BAD_STATE`, ...) or Linux
  `errno` (for Starnix), the kernel/memory/lock invariant that must stay
  intact, and that untrusted userspace syscalls must never panic or corrupt
  Zircon.
- **Proposed fix (optional)**: Include a short proposed fix section **only**
  when a concrete, narrow fix has been verified against clean upstream `main`
  (built, tested, and shown to stop the crash via `fuchsia-patch`), or state
  honestly that it is unverified.  If including a diff hunk, take it directly
  from `git -C "$TARGET_TREE" diff` and confirm `git -C "$TARGET_TREE" apply
  --check` passes — never retype hunks by hand.
- **Markdown mechanics**:
  - Keep prose paragraphs within **five wrapped lines** at 72–75 columns, keep
    person (`we`/`our` or `I`/`my`) consistent, use fenced code blocks
    (```` ```text ````, ```` ```cpp ````, ```` ```rust ````, ```` ```sh ````)
    for logs and excerpts, and never invent Buganizer IDs, Gerrit `Change-Id`s,
    or commit SHAs (use explicit `TODO` placeholders and flag them at
    hand-off).

## Skeleton Templates

### Public Fuchsia Issue Tracker Report (`<issue-dir>/issue-report.md`)

````markdown
<!-- Metadata (do not paste into Issue Tracker body)
Tracker: https://issues.fuchsia.dev
Component: Fuchsia (target sub-component from METADATA.textproto: <component-id>, e.g., 1478131 for //zircon/kernel)
Template: Fuchsia Default
Title: [kernel][<subsys>] <concise concrete failure or panic symptom>
Suggested OWNERS (from nearest OWNERS file): <owner1@google.com>, <owner2@google.com>
-->

## Summary

<One <=5-line paragraph stating the subsystem, failure class, trigger syscall or
operation, and capability/privilege reach, confirmed on upstream fuchsia.git
commit <sha12>.>

<Optional second <=5-line paragraph noting reproducibility rate or required
non-default args.gn / kernel cmdline flags if applicable.>

## Environment

- `fuchsia.git` commit: `<full-sha>` (`<sha12>`, `main` or `<release-branch>`)
- `integration` revision (if `jiri` checkout): `<sha-or-omit-if-standalone>`
- Product / board / architecture: `core.x64` (`x86_64`) or `core.arm64` (`arm64`)
- Build configuration (`args.gn`): clean `core.x64` (`compilation_mode = "balanced"`, `lk_debug_level_2` / `lk_debug_level_0`; list any enabled `select_variant`, `enable_lock_dep`, or `scheduler_extra_invariant_validation`)
- Kernel cmdline: default QEMU/ffx cmdline (or list any required extra `kernel.*` flags)
- Emulator / hardware: `qemu-system-x86_64 <version>` (KVM / TCG, `<N>` vCPUs, `<MB>` MiB RAM)
- Host OS (`uname -a`): `<exact uname -a>`

## Expected Behavior

`<syscall / operation>` with `<input or concurrent sequence>` should fail
cleanly with `<ZX_ERR_* / errno>` (or complete safely) while preserving
`<memory / lock / handle invariant>` and without panicking or corrupting the
kernel.

## Actual Behavior

Zircon halts with `<ZIRCON KERNEL PANIC / KASAN / ZIRCON KERNEL OOPS>`
(trimmed, ANSI-free symbolized excerpt from `<sha12>`):

```text
ZIRCON KERNEL PANIC
<ASSERT FAILED at (...) / KASAN detected a ... / Lock validation failed ...>
...
bt#00: 0x... <symbol> <zircon/kernel/...:line>
bt#01: 0x... <symbol> <zircon/kernel/...:line>
...
```

## Root Cause Analysis

<Symptom paragraph, <=5 wrapped lines at 72-75 columns.>

<Cause paragraph(s), <=5 wrapped lines each, anchoring exact tree-relative paths
such as `zircon/kernel/...` and citing regressing `commit <sha12> ("subject")`
if proven.>

```cpp
// Short verbatim excerpt from upstream main (<sha12>)
```

<Impact paragraph, <=5 wrapped lines, stating observed panic/corruption/deadlock
and capability/handle-right reach.>

## Steps to Reproduce

- Configure and build a clean Fuchsia image at `<sha12>` (no fuzzing harness):

```sh
fx --dir out/x64 set core.x64 --with //bundles/tools
fx build
```

- Cross-compile the standalone Zircon reproducer (`repro.c`, attached or inline
  below):

```sh
prebuilt/third_party/clang/linux-x64/bin/clang \
    --target=x86_64-unknown-fuchsia -O2 -pthread \
    --sysroot=out/x64/gen/zircon/public/sysroot \
    -Izircon/system/public -Isdk/lib/fdio/include \
    -Lout/x64/x64-novariant-shared \
    repro.c -lzircon -lfdio -o repro
```

- Boot the Fuchsia emulator/QEMU instance and run `/tmp/repro` over SSH (or run
  via `./bin/kia qemu fuchsia` + `./bin/kia exec fuchsia repro.c`).
- Reproducibility: triggers `<N>/<M>` runs under `<KVM / TCG>`.

```c
/* Minimal standalone reproducer (omit inline block and attach directly if >50 lines) */
```

## Proposed Fix (Optional)

<Include <=5-line fix summary + verbatim `git diff` passing `git apply --check`
only if verified; omit section otherwise.>

## Attachments

- `repro.c` (minimal standalone reproducer)
- `kernel.log` (full serial console log from clean `<sha12>` run)
````

### Private Security Vulnerability Report (`<issue-dir>/security-report.md`)

````markdown
<!-- Channel: Google Bug Hunters VRP (https://bughunters.google.com/report/vrp,
     Fuchsia target 189296641) OR Buganizer Fuchsia > Security > Vulns
     ("Fuchsia Security external bug report" template).
     Do NOT post exploit details publicly in issues.fuchsia.dev or Gerrit.
     Attach minimized PoC files directly (NOT inside zip/tar archives) and
     remove all personal/confidential host paths before uploading. -->

# [Security] [kernel][<subsys>] <concise vulnerability summary>

## Bug or vulnerability details

- **Location in code**: `https://cs.opensource.google/fuchsia/fuchsia/+/main:<path>;l=<line>`
- **Vulnerability category**: <e.g., kernel heap use-after-free / out-of-bounds write / authorization bypass / kernel info leak>
- **Assets affected**: <e.g., Zircon kernel memory integrity, device control / privilege escalation across process/component isolation>

<Symptom paragraph, <=5 wrapped lines at 72-75 columns.>

<Cause paragraph(s), <=5 wrapped lines each, anchoring exact tree-relative paths
and preconditions.>

<Impact paragraph, <=5 wrapped lines, stating concrete security impact and
minimal unprivileged/capability reach.>

## Version information

- `fuchsia.git` revision: `<full-sha>` (`<sha12>`, `main`)
- Fuchsia release / version (if applicable): `<e.g., mainline / releases/f30>`
- Product / board / build config: `core.x64` (`args.gn` summary, clean vs. KASAN)
- Target environment: `qemu-system-x86_64 <version>` (`<N>` vCPUs, `<MB>` MiB RAM)

## Steps to reproduce / proof-of-concept

- Build configuration and execution steps (minimized PoC attached directly as
  `repro.c`, not archived):

```sh
<minimal build, cross-compile, and execution commands>
```

- Trimmed, ANSI-free symbolized crash / KASAN excerpt from `<sha12>`:

```text
<symbolized ZIRCON KERNEL PANIC / KASAN dump>
```

## Proposed fix (optional)

<Include only if verified via `fuchsia-patch`; omit otherwise.>

## Credit information for CVE and/or Release Notes

<One-line public credit line, pseudonym, or "Remain anonymous" — TODO confirm with reporter.>
````

## Filing and Hand-Off to `fuchsia-patch`

- **Public Issue Tracker (`https://issues.fuchsia.dev`)**:
  - Sign in with a Google account, click **Create Issue**, choose Component
    **`Fuchsia`** (or the specific sub-component from `METADATA.textproto` if
    available in the dropdown) and Template **`Fuchsia Default`**, paste the
    prepared title and body from `<issue-dir>/issue-report.md`, and attach the
    minimized reproducer and console log.
  - Record the assigned numeric Buganizer ID `<issue-id>`
    (`https://issues.fuchsia.dev/issues/<issue-id>`, i.e.,
    `https://fxbug.dev/<issue-id>`) so `fuchsia-patch` can populate
    `Fixed: <issue-id>` (or `Bug: <issue-id>`) in the Gerrit commit message
    footer.
- **Security Vulnerabilities (`https://bughunters.google.com/report/vrp`)**:
  - Submit via the Google Bug Hunters Fuchsia target (`189296641`) using
    `<issue-dir>/security-report.md`, attaching minimized PoC files directly
    (not in zip archives).  Wait for Fuchsia Security Team triage and embargo
    guidance before uploading any public Gerrit CL.

## Audit Checklist

- Security sensitivity was triaged first: vulnerabilities were routed privately
  to Google Bug Hunters VRP (`security-report.md`) or `Fuchsia > Security >
  Vulns`, never to a public Issue Tracker bug or public Gerrit CL.
- Fuzzing-harness boundary was checked: the defect is proven in clean upstream
  Fuchsia code rather than fuzz-only `//src/testing/fuzzing/syzkaller`,
  `syz-executor`, or local `sancov` / omnislash patches, and any required
  `lk_debug_level_2`, `kasan`, `enable_lock_dep`, or debug `kernel.*` cmdline
  preconditions are stated explicitly.
- Component ownership was resolved via nearest `METADATA.textproto` and
  `OWNERS` (`//zircon/kernel` vs. `//src/starnix` vs. userspace/driver vs.
  `//third_party`), and `issues.fuchsia.dev` plus open Gerrit CLs were checked
  for duplicates.
- Upstream `fuchsia.googlesource.com/fuchsia` `main` was fetched into an
  isolated worktree and checked to confirm the bug is still unfixed (or an
  upstream fixing commit `<sha12>` / `Change-Id` was cited and reporting was
  stopped), with zero mixed revisions across logs, environment metadata,
  excerpts, and diffs.
- Every field in `## Environment` (`git rev-parse HEAD`, `args.gn`, product and
  board, kernel cmdline, QEMU version, `uname -a`) was measured directly from
  the live workspace.
- Crash logs were symbolized against the matching unstripped Zircon ELF (with
  ZSTD DWARF decompressed for `syz-symbolize`) or `.build-id` directory via
  `kia symbolize fuchsia` (`-fuchsia-symbolizer` with
  `FUCHSIA_ANALYTICS_DISABLED=1` when symbolizing `{{{bt:...}}}` markup),
  stripped of ANSI escapes, `\r`, and host-specific paths, and spot-checked
  against source.
- Reproduction steps are minimal, copy-pasteable, work on a clean Fuchsia
  build, state exact expected `zx_status_t` / `errno` and preserved invariants,
  note reproducibility rate, and follow the direct (non-zip) PoC attachment
  rule for security reports.
- Root-cause prose follows **symptom -> cause -> impact**, caps every prose
  paragraph at five wrapped lines (72–75 columns), names only causal functions,
  preserves all preconditions, and checks thread/CPU subjects accurately.
- No invented Buganizer IDs, Gerrit `Change-Id`s, commit SHAs, or URLs; any
  unverified check (such as offline upstream fetch or unverified proposed diff)
  and remaining `TODO` placeholder is called out plainly at hand-off.
