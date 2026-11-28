---
name: asterinas-bug-report
description: Write or review a GitHub bug report issue for the upstream Asterinas Rust framekernel repository (`asterinas/asterinas`), combining Asterinas's official `.github/ISSUE_TEMPLATE/bug_report.md` template with the reproduction, root-cause analysis, proposed-fix, and symbolized-log conventions established in `asterinas/asterinas#4313`. Use when drafting a new Asterinas bug issue from a syzkaller crash, panic, KASAN splat, or Linux-ABI bug, or when auditing an existing draft before filing on GitHub.
---

# Asterinas Bug Report

## Overview

Companion to `asterinas-kernel-bugfix` (diagnosis, framekernel patching, build,
image installation, and QEMU verification). Use this skill when turning a
confirmed Asterinas bug — panic, assertion failure, arithmetic overflow, KASAN
splat, deadlock, or Linux-ABI mismatch — into a crisp, reproducible upstream
GitHub issue for `asterinas/asterinas`.

This workflow combines Asterinas's official bug report template
(`kernel/asterinas/.github/ISSUE_TEMPLATE/bug_report.md`, label `C-bug`) with
the workspace reproduction steps, structured root-cause analysis, optional
proposed fix, and symbolized stack trace format used in
`asterinas/asterinas#4313`.

A good Asterinas bug report serves two readers at once:

- A maintainer who wants to **reproduce the failure quickly** on a clean
  checkout with zero guesswork about kernel version, TOML config, or VM setup.
- A reviewer who has **never opened the failing file** and needs to understand
  the broken assumption, call path, and expected Linux-ABI contract on first
  read.

## Issue Metadata

- **Title**: Replace the template default `Brief description of the problem`
  with a concrete failure title naming the crash class, message, and relative
  source location when applicable — for example:
  - `panic: assertion failed: addr.is_unicast() at src/iface/route.rs:LINE`
  - `panic: attempt to subtract with overflow at kernel/core/src/...:LINE`
  - `BUG: KASAN: slab-out-of-bounds in <symbol>`
  Never leak host-specific absolute paths (such as `/root/.cargo/...` or
  `/vol/...`) into the issue title.
- **Label**: `C-bug` (assigned by `.github/ISSUE_TEMPLATE/bug_report.md`).

## Report Structure

Keep the official `bug_report.md` section headings in order, removing all
`<!-- ... -->` comment stubs and omitting optional sections that do not apply.

### Describe the bug

Open with **one concise paragraph** following **trigger → broken check or
assumption → concrete crash or wrong behavior**:

- Name the syscall, socket/filesystem/device operation, and untrusted input or
  edge condition that triggers the bug (plus any privilege or non-default
  configuration required).
- State plainly what check was missing or what invariant broke, and what
  happens as a result (uncaught panic, KASAN fault, hang, silent ABI mismatch).
- Follow with a single version sentence naming the exact tested release tag(s)
  and/or commit SHA(s), for example:
  `The issue can be reproduced on the latest release (v0.19.0) and commit <sha>.`

Every release tag and commit SHA stated here must match `### Environment` and
`### Logs` verbatim.

### To Reproduce

Provide self-contained, copy-pasteable commands so a maintainer can reproduce
from a clean machine using `kernel-bug-analysis` (or a shorter standalone
Asterinas command sequence if no external workspace is needed):

- **Setup the reproduction workspace**: Clone
  `https://github.com/Radon10043/kernel-bug-analysis`, clone
  `https://github.com/asterinas/asterinas` into `kernel/asterinas` (checking
  out the tested tag or commit if reproducing a specific revision), build with
  `make asterinas`, create the VM image with
  `scripts/asterinas/create-image.sh -k kernel/asterinas -o image/asterinas`,
  and install the built `bzImage` into a sparse overlay copy:

  ```sh
  ASTERINAS_IMAGE=image/asterinas/asterinas.img \
  ASTERINAS_OVERLAY=image/asterinas/asterinas-test.img \
      make asterinas-install
  ```

  Prefer `image/asterinas/asterinas-test.img` (matching `README.md`) over
  `repro/asterinas-test.img` so `make cleanrepro` does not delete the test
  image.
- **Provide the reproducer and non-default config**:
  - If the C reproducer is short and self-contained, embed it directly in a
    fenced `c` block (or a `<details>` block) and state to save it as
    `repro/repro.c`.
  - If the reproducer is large (e.g., syzkaller output with embedded disk
    images or a custom `asterinas.toml`), link the artifact bundle (such as a
    shared Drive folder or gist) and specify exactly where to place each file
    (`repro/repro.c`, or `ASTERINAS_CONFIG=<path>` before `make asterinas`).
  - For filesystem or partition-table syzkaller reproducers using
    `syz_mount_image` or `syz_read_part_table`, note that upstream Asterinas
    does not provide `/dev/loop*`. Include the `scripts/asterinas/extract-image.py`
    extraction command, the matching `scripts/asterinas/qemu.sh`
    `--scratch-exfat` or `--scratch-ext2` flag, and the in-guest `mount`
    command so maintainers can reproduce on an unpatched tree.
- **Reproduce the issue**: Show booting the VM with
  `scripts/asterinas/qemu.sh -i image/asterinas/asterinas-test.img`, running
  `scripts/asterinas/exec-c.sh` in a second terminal (or the guest command),
  and immediately quote a **short expected crash excerpt** (panic/KASAN header,
  source location, and `Printing stack trace: ...`) so the maintainer can
  verify reproduction at a glance.

### Expected behavior

State the exact Linux-ABI and Asterinas contract that should hold instead of
panicking or corrupting state:

- Exact return value (`-1`, `0`, etc.) and `errno` (`ENETUNREACH`, `EINVAL`,
  `EFAULT`, `ENOMEM`, `EOVERFLOW`, ...).
- State invariants that must remain intact on error (no leaked ephemeral port,
  file descriptor, lock, or allocation; unchanged local/peer endpoint or file
  metadata; pending error / descriptor reusability).
- Relevant boundary cases (blocking vs. non-blocking, bound vs. unbound,
  IPv4 vs. IPv6 / IPv4-mapped IPv6, flags or socket options).

### Screenshots

Optional. Keep this section only for graphical, framebuffer, DRM, or visual
console issues. **Omit the heading entirely** for serial-console kernel panics
and syscall bugs instead of leaving an empty placeholder.

### Environment

Populate every relevant field from actual build and host inspection — never
guess from memory:

- **Asterinas version**: release tag(s) and/or full/short commit SHA(s)
  actually tested (must match `### Describe the bug` and `### Logs`).
- **Relevant crate / dependency revision**: whenever the faulting path enters a
  pinned git or crate dependency (e.g., `smoltcp`, `unwinding`), record the
  exact revision from `kernel/asterinas/Cargo.lock`.
- **Rust toolchain**: toolchain name plus `rustc` and LLVM versions (from
  `config/asterinas/asterinas.toml` and `rustc -Vv`).
- **Target architecture**: e.g., `x86_64`, `riscv64`, or `loongarch64`.
- **Kernel build configuration**: note `config/asterinas/asterinas.toml` and
  explicitly call out any non-default settings (`profile`, `kasan`, `kcov`,
  `debug-assertions`, `overflow-checks`, `features`, `kcmd_args`), linking or
  quoting the custom TOML if changed.
- **Hypervisor / VM & Hardware platform**: QEMU (KVM or TCG) and host CPU model
  (as requested in Asterinas's `bug_report.md` template).

### Additional context

Use `#### Root Cause Analysis` as the centerpiece of `### Additional context`:

- **Lead with the primary failing mechanism**, then separate any related gaps
  discovered during code inspection (for instance, an IPv4-mapped IPv6 alias or
  a shared predicate inconsistency) into distinct bold items or subheadings.
- **Keep prose plain and self-contained**: write so a developer unfamiliar with
  the subsystem can follow every step without jumping across five files.
- **Anchor every claim in source**:
  - Give the exact symbol name and relative file path (e.g.,
    `InitStream::connect()` in `kernel/core/src/net/socket/ip/stream/init.rs`).
  - Quote a short **verbatim** Rust excerpt showing the missing validation or
    broken assumption.
  - Include a compact symbolic call chain (`sys_connect -> ... -> Routes::lookup`)
    tracing how the userspace call reaches the panicking invariant.
  - Name the exact variable, address class, field, or assertion that fails and
    explain *why* existing checks accept the bad input (say "the check does not
    cover X" rather than "bypasses the check" if the input actually satisfies
    the current predicate).
- **Provenance** (optional, one clause): mention if found by syzkaller fuzzing
  or code audit when helpful for triage.

### Proposed Fix

Optional — include when you have a concrete, narrow fix direction (matching
`#4313`). If the patch has **not** yet been built, installed, and verified
against the reproducer, either omit this section or explicitly state that the
proposal is unverified.

- Open with one short paragraph stating what the fix changes and what existing
  behavior, error precedence, or fast paths it preserves.
- Break the proposal down by file/component (`- **<Change> (`<path>`)**`):
  - Paste concise `diff` blocks taken directly from `git -C kernel/asterinas diff`
    (never retype hunks by hand).
  - Respect Asterinas's framekernel safety boundary: `kernel/` forbids `unsafe`
    (`#![deny(unsafe_code)]`), any `unsafe` inside `ostd/` requires a `// SAFETY:`
    invariant, and untrusted input must return an `Errno` instead of panicking.
  - Note accompanying `#[ktest]` unit tests or initramfs regression tests
    (`test/initramfs/src/regression/...`) and whether a PR is open or planned.

### Logs

Matches the official `bug_report.md` heading (corresponding to `#4313`'s
`### Symbolized report` section):

- Open with a line naming the exact version/commit that produced the log, e.g.,
  `Symbolized panic report from v0.19.0:` (or commit `<sha>`).
- Provide a **symbolized** stack trace (resolving `fn` / `pc` addresses to
  symbols and `file:line` against the matching unstripped
  `kernel/asterinas/vmlinux`), not raw hex-only frames.
- **Strip ANSI terminal escape sequences** (`[32m`, `[31m`, `[0m`, `\x1b[...m`)
  so the log renders cleanly in GitHub code blocks.
- Keep the panic header and top frames readable; if register dumps or long
  secondary logs bloat the issue, wrap the full trace in a `<details>` block
  while leaving the crash summary visible above it.

### Footer (Optional)

If reporting collaboratively, add `Cc @<github-handle>` at the end as in
`#4313`. Never invent GitHub handles, PR numbers, or external URLs — leave a
clearly marked `TODO` placeholder and flag it explicitly at hand-off.

## Drafting and Audit Workflow

### Gather ground truth before writing

Collect every factual field directly from the workspace:

- Checked-out Asterinas tag/commit: `git -C kernel/asterinas describe --tags --always`
  and `git -C kernel/asterinas rev-parse HEAD`.
- Dependency revision (when applicable): inspect `kernel/asterinas/Cargo.lock`.
- Toolchain and config: read `config/asterinas/asterinas.toml` (or the custom
  TOML used) and `rustc -Vv`.
- Host platform: read CPU model from `lscpu` or `/proc/cpuinfo`.
- Source excerpts and call chain: read the exact tested files in
  `kernel/asterinas/` rather than relying on memory or an older revision.
- Proposed fix diff (if included): generate via `git -C kernel/asterinas diff`
  and verify build/install/repro status per `asterinas-kernel-bugfix`.

### Catch common hand-editing mistakes

Before handing the draft to the user, audit specifically for these failure
modes observed in real filings:

- **Template leftovers**: default title `Brief description of the problem`,
  unfilled `<angle brackets>`, empty `### Screenshots`, or stray `<!-- ... -->`
  comments.
- **Commit SHA drift**: one commit cited in `### Describe the bug`, a different
  commit in `### Environment`, or a stack trace symbolized against a third
  tree. Reconcile every version/SHA reference across all sections.
- **Diff drift**: `### Proposed Fix` code hunks edited by hand after updating
  the patch in `kernel/asterinas/`. Diff the report's hunks against live
  `git diff`.
- **Unstripped ANSI codes or unsymbolized frames**: `[32m` / `[0m` escape
  fragments in `### Logs`, or hex addresses without `symbol at file:line`.
- **Unreproducible artifact steps**: linking an external reproducer without
  saying where to place it, omitting a custom `asterinas.toml` needed to trigger
  the bug (e.g., `kasan = true`), or forgetting `extract-image.py` for
  `syz_mount_image` filesystem reproducers.
- **Unverified claims**: stating a bug reproduces on `v0.19.0` or that a
  proposed fix resolves the panic without having actually run that build and
  reproducer. Always state plainly what was and was not verified.

## Skeleton Template

````markdown
<!-- Title: panic: <assertion or crash message> at <relative/path.rs>:LINE -->
<!-- Label: C-bug -->

### Describe the bug

Calling `<operation>` with `<untrusted input or edge condition>` <misses validation / violates invariant> and causes `<component>` to panic on `<assertion or fault>`.

The issue can be reproduced on `<release tag>` and commit `<commit-sha>`.

### To Reproduce

#### Setup the reproduction workspace

```sh
git clone https://github.com/Radon10043/kernel-bug-analysis
cd kernel-bug-analysis

# Download and build Asterinas kernel
git clone https://github.com/asterinas/asterinas kernel/asterinas
git -C kernel/asterinas checkout <tag-or-commit>
make asterinas

# Create NixOS VM image
scripts/asterinas/create-image.sh -k kernel/asterinas -o image/asterinas

# Install the newly built kernel into a sparse image copy
ASTERINAS_IMAGE=image/asterinas/asterinas.img \
ASTERINAS_OVERLAY=image/asterinas/asterinas-test.img \
    make asterinas-install
```

#### Obtain the reproducer

Save the reproducer below (or download from `<TODO-artifact-link>`) to `repro/repro.c`.

#### Reproduce the issue

Start the QEMU VM running the built Asterinas kernel:

```sh
scripts/asterinas/qemu.sh -i image/asterinas/asterinas-test.img
```

In a second terminal, execute the reproducer inside the VM:

```sh
scripts/asterinas/exec-c.sh
```

The kernel reports the panic:

```text
Uncaught panic:
	<panic message>
	at <file>:<line>
	on CPU <n> by thread ...
Printing stack trace:
	...
```

### Expected behavior

`<operation>` with `<input>` must fail synchronously with `-1` and `errno = <ERRNO>` before `<mutating state or allocating resource>`. `<State invariants>` must remain unchanged so `<descriptor or subsystem>` remains usable afterward.

### Environment

- **Asterinas version**: `<release tag>` and commit `<commit-sha>`
- **Relevant crate revision**: `<crate>` `<rev>` (if applicable)
- **Rust toolchain**: `<toolchain>` (`rustc <version>`, LLVM `<version>`)
- **Target architecture**: `x86_64`
- **Kernel build configuration**: `config/asterinas/asterinas.toml` (note any overrides)
- **Hypervisor / VM**: QEMU on `<Host CPU model>`

### Additional context

#### Root Cause Analysis

- **<Primary missing check or broken invariant>**

In `<Symbol>` (`<relative/path.rs>`), <plain-language explanation of what the code assumes and why the bad input slips through>:

```rust
// Verbatim excerpt from the tested revision
```

Symbolizing the stack trace shows the call chain reaching the failing invariant:

```text
<syscall_entry>
  -> <layer_1>
  -> <layer_2>
  -> <panicking_function>
```

`<panicking_function>` enforces `<invariant>` via `<assert / assumption>`, causing an uncaught kernel panic.

- **<Optional secondary gap found during inspection>**

<Plain-language explanation of any related alias, edge case, or shared helper bug.>

### Proposed Fix

<One short paragraph summarizing the fix and what existing behavior it preserves; omit or mark unverified if not yet built and tested.>

- **<Fix item> (`<relative/path.rs>`)**

<Brief explanation of the change.>

```diff
# Generated directly from `git diff`
```

- **<Regression tests> (`<test/path>`)**

<Summary of `#[ktest]` unit tests or `test/initramfs/src/regression/...` cases.>

### Logs

Symbolized panic report from `<release tag or commit-sha>`:

```text
<ANSI-stripped symbolized panic log and stack trace>
```

Cc @<collaborator-handle>
````

## Checklist

Before handing over or posting the issue, verify every item:

- Title replaces `Brief description of the problem`, identifies the crash or
  symptom clearly, and omits host-specific filesystem paths.
- Template HTML comments (`<!-- ... -->`), `<angle bracket>` stubs, and unused
  optional sections (such as `### Screenshots` for serial panics) are removed.
- `### Describe the bug` explains trigger → broken assumption → consequence in
  plain language and states the exact tested release/commit.
- `### To Reproduce` is self-contained, uses `image/asterinas/asterinas-test.img`
  consistently, specifies where reproducer and custom TOML files go (plus
  `extract-image.py` for embedded filesystem images), and quotes the expected
  crash header.
- `### Expected behavior` states exact Linux-ABI return value, `errno`, and
  preserved kernel/object state.
- `### Environment` records measured Asterinas version/commit, relevant crate
  revision, Rust toolchain, target arch, build configuration, and VM/hardware.
- Every release tag and commit SHA agrees across `### Describe the bug`,
  `### Environment`, and `### Logs`.
- `### Additional context` (`#### Root Cause Analysis`) cites verified relative
  paths, verbatim code excerpts from the tested revision, a concise call chain,
  and a plain-language explanation readable outside the subsystem.
- `### Proposed Fix` (when present) uses verbatim `git diff` hunks, obeys
  Asterinas's framekernel boundary (no `unsafe` in `kernel/`, `Errno` over
  panic), notes test coverage, and honestly states build/repro verification.
- `### Logs` provides a symbolized stack trace from the matching `vmlinux` with
  ANSI escape codes stripped.
- No invented URLs, commits, handles, or test runs; any `TODO` placeholders
  (such as an external reproducer link) are called out explicitly at hand-off.
