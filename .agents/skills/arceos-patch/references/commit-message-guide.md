# ArceOS Commit Message and PR Guide

## Purpose

The diff proves the fix; the commit message has to prove the *bug*.  An ArceOS
maintainer who has never seen the reproducer must be able to read the commit
message alone and answer: what assumption did the code make, what broke it, and
why is the fix placed where it is.

One more question belongs to the reviewer merging the PR: what does this bug
actually do to an ArceOS unikernel (or downstream modular OS like StarryOS or
AxVisor), and under which features and architectures does it trigger?  State
the concrete effect and trigger reach directly; leave full reproducer apps and
logs to the linked GitHub issue (`Fixes #<num>`) rather than adding fuzzer
provenance meta-commentary in prose.

## Write It Plain and Short

The failure mode of a first draft is not vagueness — it is length and jargon.
Aim for a **distilled ~20–35 lines of body**, written in **plain, everyday
English** so a contributor who has never opened that crate understands it on
first read:

- **Use plain words and concrete action verbs**: Prefer simple actions
  ("slices the path string at a raw byte offset that can split a multi-byte
  UTF-8 character", "acquires the timer runtime lock without masking local
  interrupts") over subsystem noun-stacks and nested struct dumps.  Explain any
  required ArceOS term (`SpinNoIrq`, `axsync::Mutex`, `axfs_vfs`,
  `arceos_posix_api`, `axplat`) in half a plain clause where it first appears.
- **Cap every prose paragraph at five wrapped lines**: Keep **every prose
  paragraph to at most five lines** hard-wrapped at **<=72 columns**.  When a
  multi-step mechanism or impact summary needs more room, split it into two
  short <=5-line paragraphs at a natural logical boundary instead of writing a
  wall of text.
- **Keep one idea per sentence and cut filler**: Apply two tests to every
  sentence before keeping it:
  - **Does deleting it weaken the proof that the bug or fix is real?**  If not,
    delete it.
  - **Would a contributor outside this crate have to look something up to parse
    it?**  If yes, rewrite it in plain words or cut the sentence.

Trim these recurring items out of drafts:

- **The reproducer's itinerary**: Which temp directory, extra syscalls, or
  intermediate `errno` values appeared along the way.  Keep the *mechanism*,
  drop the trip.
- **Fuzzer provenance fluff**: Drop "Found by our syzkaller fuzzing run..." or
  "not seen in real workloads".  `Fixes #<num>` already links to the issue and
  reproducer.
- **Waypoint function names**: `axruntime::rust_main()` -> `main()` ->
  `syscall_body!` is navigation, not evidence.  Name only the functions that
  make or break the assumption.
- **Quoted register dumps or backtraces**: The GitHub issue already holds the
  full `DWARF=y` backtrace and `TrapFrame`.
- **Second-order downstream damage** unless the fix's placement depends on it.
- **Unanchored numbers**: Include a number when it carries the mechanism (such
  as byte offset `2` landing inside a two-byte UTF-8 sequence, or `SMP >= 2`),
  otherwise leave it out.

## Logical Order

Cover these parts in order, wrapping every body line at **<=72 columns** and
keeping **every prose paragraph to at most five wrapped lines**:

- **Subject (Conventional Commit)**: `<type>(<scope>): <imperative phrase>`,
  ~50 characters preferred (strictly under 72 characters), no trailing period.
  Match `arceos-org/arceos` commit conventions:
  - Types: `fix`, `feat`, `refactor`, `perf`, `docs`, `test`, `chore`, `ci`.
  - Scopes: `alloc`, `api`, `axlibc`, `axstd`, `config`, `display`, `dma`,
    `driver`, `fs`, `hal`, `hal/tls`, `ipi`, `log`, `mm`, `net`, `posix`,
    `runtime`, `sync`, `task` (or the crate name for external `arceos-org/*`
    repos such as `axfatfs`, `axfs_vfs`, `axcpu`).
  - Name the code change rather than the crash symptom (`fix(fs): validate
    UTF-8 char boundaries before slicing path`, not `fix(fs): fix panic`).
  - Keep the subject **byte-identical across local patch revisions**.
- **The assumption and verbatim excerpt**: Open with what the crate is trying
  to accomplish in plain terms, state what the code takes for granted, and
  quote the short **verbatim code excerpt** (1–4 lines, indented with spaces so
  lines stay <=72 columns) that relies on that assumption.
- **Why the assumption does not hold**: Name the unvalidated input, slice
  offset, raw pointer, integer overflow, IRQ/lock hazard, or regressing commit
  cited as `commit <sha12> ("subject")`, and state the concrete mechanism that
  produces the invalid state.
- **Impact and reach**: Cover two points concisely without meta-commentary:
  - **Effect**: What happens on a running ArceOS unikernel or downstream OS
    (`axruntime` panics and calls `axhal::power::system_off()`, unhandled `#PF`
    / `#GP` trap, SMP deadlock, or heap corruption), clarifying whether it
    triggers on clean upstream builds or requires specific features (`fs`,
    `net`, `multitask`, `smp`, `driver-dyn`) or KASAN.
  - **Reach**: What input, API layer (`axstd`, `arceos_api`, `arceos_posix_api`,
    `axlibc`), disk image, or architecture reaches it.
- **The fix in imperative mood**: One or two imperative sentences ("Use
  `strip_prefix()` ...", "Disable IRQs ...", "Reject null or unaligned
  pointers ...").  Drop "we can", "this patch", and "in order to fix this
  issue".  If a reviewer would ask why the fix sits *here* rather than in a
  caller — or why it does not break a `no_std` feature combination — answer
  that in half a sentence.

Follow with a blank line and the trailers.

## Accuracy Traps

- **"Bypasses the check" vs. "the check is inadequate"**: If the input
  *satisfies* an existing check that assumes ASCII bytes or wraps on overflow,
  say so plainly; "bypasses" sends reviewers hunting for a code path that skips
  the check.
- **Name the exact variable, field, feature flag, or error code**: Never
  describe a panic or trap without naming the slice index, pointer, lock guard,
  `AxError`, or `LinuxError` involved.
- **Do not blame the trap handler for an upstream bug**: `axcpu`'s
  `Unhandled #PF @ ... fault_vaddr=VA:0x0` is the CPU exception *symptom* of a
  null pointer dereference elsewhere; name the caller that dereferenced the
  null pointer.
- **Check feature-flag interaction**: Remember `axsync::Mutex` changes behavior
  depending on `feature = "multitask"`, and `arceos_posix_api` gates modules on
  `fs`, `net`, `fd`, `pipe`, `select`, `epoll`, `multitask`, and `alloc`.
- **Justify placement with the reason that actually holds**: Before claiming a
  wrapper check protects all callers, check direct `arceos_api` and `axstd`
  callers as well as `arceos_posix_api`.
- **Every number needs its mechanism**: Explain *why* an index lands mid-rune
  or an addition overflows whenever quoting the value.

## Trailers and Verifying `Fixes:`

Put **strictly one trailer per line**, preceded by a blank line, with
`Signed-off-by:` last:

```text
Fixes: 1a2b3c4d5e6f ("feat(fs): add VFS path canonicalization")
Fixes #342
Signed-off-by: Your Name <you@example.com>
```

Rules for each trailer:

- **`Fixes: <sha12> ("exact subject")`**: Cite the exact regressing commit when
  verified in full (non-shallow) git history.
- **`Fixes #<num>` or `Closes #<num>`**: GitHub auto-closing keyword linking
  the issue filed via `arceos-bug-report` (use `Fixes arceos-org/<repo>#<num>`
  when the issue lives in another `arceos-org` repository).  **Never invent an
  issue number.**  Omit or place `Fixes #TODO-issue-number` and highlight it
  plainly at hand-off if no issue has been filed yet.
- **`Co-authored-by:` / `Assisted-by:`**: Include honestly when appropriate
  (matching `arceos-org/arceos` history such as `Co-authored-by:`), ensuring
  the human contributor has personally verified and takes full responsibility
  for every line.
- **`Signed-off-by: Name <email>`**: Real, contactable author name and email
  matching git author identity.

### How to Verify `Fixes:` in Git History

First check whether the local checkout is a **shallow clone**:

```bash
git -C "$TARGET_TREE" rev-parse --is-shallow-repository
```

If `true`, unshallow or inspect full `upstream/main` history before citing
`Fixes:` — **never cite a grafted/shallow root commit as `Fixes:`**.

On full git history, verify all three conditions before writing `Fixes:`:

```bash
git -C "$TARGET_TREE" show <sha>^:<path> | sed -n '/<fn-name>/,/^}/p'
git -C "$TARGET_TREE" log --oneline <sha>..HEAD -- <path>
git -C "$TARGET_TREE" log --diff-filter=A --follow --oneline -- <path>
```

- The defect is present at `<sha>` (for a regression, the guarantee existed at
  `<sha>^` and `<sha>` removed it).
- No commit between `<sha>` and `HEAD` fixed and re-introduced it in between.
- The failing path and feature preconditions were already reachable at `<sha>`.

## CI Checks, Formatting, and GitHub PR Rules

Every PR to `arceos-org/arceos` runs three GitHub Actions workflows
(`.github/workflows/build.yml`, `test.yml`, `docs.yml`):

- **Rust and C formatting**:
  - `cargo fmt --all -- --check` (checked in `build.yml`).
  - `make fmt_c` / `clang-format --style=file --dry-run --Werror` on any
    modified `ulib/axlibc/c/*.c` or `ulib/axlibc/include/**/*.h` files.
- **Clippy across host and all four architectures**:
  - `make clippy` (default host target) and `make clippy ARCH=<arch>` for
    `x86_64`, `riscv64`, `aarch64`, and `loongarch64` (runs with
    `--all-features --workspace --exclude axlog` plus `-p axlog`).
- **Missing docs and broken intra-doc links (`docs.yml`)**:
  - `make doc_check_missing ARCH=x86_64` enforces `-D missing-docs` and
    `-D rustdoc::broken_intra_doc_links`.  Never leave a new public item
    undocumented.
- **Host unit tests (`test.yml`)**:
  - `make unittest_no_fail_fast` tests `axfs`, `axfs --features myfs`, and all
    remaining workspace crates.
- **Multi-arch example builds (`build.yml`)**:
  - Build relevant examples (`examples/helloworld`, `examples/shell`,
    `examples/httpserver`, `examples/helloworld-c`, `examples/httpserver-c`)
    across affected architectures.
- **Clean linear history and local patch revisions**:
  - Export `v1` without `-v` (`Subject: [PATCH] ...`, saved as
    `<issue-dir>/v1-0001-<subject>.patch`); use `-v N` for `v2+`, keeping prior
    revisions intact.
  - Rebase cleanly onto `upstream/main` and squash review fixups before
    force-pushing your PR branch (no merge commits).
- **GitHub PR description (`<issue-dir>/pr-description.md`)**:

```markdown
## Summary

<Concise motivation and root cause in 1-2 short paragraphs.>

## Changes

- <Focused change bullet 1>
- <Focused change bullet 2>

## Testing

- `cargo fmt --all -- --check`
- `make clippy` and `make clippy ARCH=x86_64` (list all arches tested)
- `make doc_check_missing ARCH=x86_64`
- `make unittest_no_fail_fast`
- Verified standalone reproducer in QEMU (`ARCH=x86_64 SMP=2 DWARF=y`)

Fixes #<num>
```

## Worked Example

Below is a complete ArceOS Conventional Commit message following the logical
order with plain prose, <=5 lines per paragraph, and <=72-column wrapping (the
scenario, `Fixes:`, and `Fixes #` below are illustrative):

```text
fix(fs): avoid slicing path strings at non-char UTF-8 boundaries

Path normalization strips leading slashes and inspects path components
on UTF-8 strings before dispatching VFS lookups.  normalize_prefix()
advances a raw byte index and slices the input string directly,
assuming every byte position is a valid UTF-8 character boundary:

    let idx = prefix_len + 1;
    let rest = &path[idx..];

When a caller passes a path containing a multi-byte UTF-8 character
immediately after the prefix, `idx` can land inside that character's
encoding rather than on a char boundary.  Rust's string slice indexing
then panics at runtime before any VFS lookup runs.

On ArceOS, any uncaught panic calls axhal::power::system_off() and
halts the entire unikernel.  This triggers on clean default builds with
the `fs` feature enabled across all architectures whenever a C or Rust
caller passes a non-ASCII path.

Use `str::strip_prefix()` and `char_indices()` instead of raw byte
indexing so multi-byte UTF-8 paths are handled safely without panicking
and invalid paths return AxError::InvalidInput.

Fixes: 3c4d5e6f7a8b ("feat(fs): add VFS path normalization")
Fixes #342
Signed-off-by: Your Name <you@example.com>
```
