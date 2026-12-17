# Fuchsia Kernel Commit Message and Gerrit CL Guide

## Purpose

The diff proves the fix; the commit message has to prove the *bug*.  A Fuchsia
reviewer or `OWNERS` approver who has never seen the reproducer must be able to
read the commit message alone and answer: what assumption did the code make,
what broke it, and why is the fix placed where it is.

One more question belongs to the reviewer approving a Zircon or Starnix CL:
what does this bug actually do on a running Fuchsia system, and what capability
or handle rights reach it?  State the concrete user-visible effect and trigger
reach directly; leave full reproducer logs and traces to the linked Buganizer
issue (`Fixed: <issue-id>`) rather than adding fuzzer provenance fluff in prose.

## Policy and Gerrit Prerequisites

Upstream Fuchsia contributions (`docs/development/source_code/contribute_changes.md`
and `CONTRIBUTING.md`) require a signed Google Contributor License Agreement
(`https://cla.developers.google.com/`), Gerrit authentication on
`https://fuchsia-review.googlesource.com`, and full author accountability for
every line uploaded (RFC-0289).  Verify every cited symbol, lock invariant,
`Test:` claim, and Buganizer ID directly against the live checkout before
uploading `HEAD:refs/for/main`.

## Write It Plain and Short

The failure mode of a first draft is not vagueness — it is length and jargon.
Aim for a **distilled ~15–35 lines of body**, written in **plain, everyday
English** so a Fuchsia developer outside the touched subsystem understands it
on first read:

- **Use plain words and concrete action verbs**: Prefer simple actions
  ("frees the page while the parent VMO still holds a reference to it",
  "copies from a user buffer while holding the VMO lock") over subsystem
  noun-stacks and nested struct dumps.  Explain any Fuchsia-specific term
  (`VmCowPages`, `VmAddressRegion`, `HandleTable`, `Guard<Mutex>`,
  `user_in_ptr`, Starnix `Locked<L>`) in half a plain clause where it first
  appears.
- **Cap every prose paragraph at five wrapped lines**: Keep **every prose
  paragraph to at most five lines** hard-wrapped at **<=72 columns**.  When a
  multi-step mechanism needs more room, split it into two short <=5-line
  paragraphs at a natural logical boundary instead of writing a wall of text.
- **Focus on behavioral change and why it is needed** (per Fuchsia's official
  `docs/contribute/commit-message-style-guide.md`): Explain the broken
  assumption and resulting behavior in plain language rather than walking file
  by file through the diff or repeating implementation details that are obvious
  from the patch.
- **Keep one idea per sentence and cut filler**: Apply two tests to every
  sentence before keeping it:
  - **Does deleting it weaken the proof that the bug or fix is real?**  If not,
    delete it.
  - **Would a Fuchsia engineer outside this directory have to look something up
    to parse it?**  If yes, rewrite it in plain words or cut the sentence.

Trim these recurring items out of drafts:

- **The reproducer's itinerary**: Which thread count, temporary handle index,
  or intermediate status code appeared along the way.  Keep the *mechanism*,
  drop the trip.
- **Fuzzer provenance fluff**: Drop "Found by our syzkaller fuzzing run..." or
  "discovered during fuzzing".  The `Fixed: <issue-id>` Buganizer link already
  carries the reproducer and crash log.
- **Waypoint function names**: `x86_syscall()` -> `wrapper_vmo_op_range()` ->
  `sys_vmo_op_range()` is navigation, not evidence.  Name only the functions
  that make or break the assumption.
- **Quoted panic or KASAN dumps**: The Buganizer issue holds the full
  symbolized backtrace.
- **Relative time references, private URLs, or personal usernames** (explicitly
  discouraged by `docs/contribute/commit-message-style-guide.md`).
- **Unanchored numbers**: Include a number when it carries the mechanism (such
  as `PAGE_SIZE` rounding wrapping `UINT64_MAX` to zero), otherwise leave it
  out.

## Logical Order

Cover these parts in order, wrapping every body line at **<=72 columns** and
keeping **every prose paragraph to at most five wrapped lines**:

- **Subject**: `[tag][subtag] <Capitalized imperative phrase>` — matching
  Fuchsia's tree conventions (`[kernel][vm]`, `[kernel][object]`,
  `[kernel][mp]`, `[kernel][mutex]`, `[kernel][arch]`, `[starnix]`).  Target
  ~50 characters if possible (strictly <=72 characters), imperative mood
  ("Reject ...", "Fix ...", "Check ...", not "Rejected ..." or "Fixed ..."),
  no trailing period, and **never place a Buganizer issue ID in the subject
  line**.  Name the code change rather than the crash symptom, and keep the
  subject consistent across local revisions.
- **The assumption and verbatim excerpt**: Open with what the subsystem is
  trying to accomplish in plain terms, state what the code assumes, and quote
  the short **verbatim code excerpt** (1–4 lines, indented with spaces so lines
  stay <=72 columns) that relies on that assumption.
- **Why the assumption does not hold**: Name the unvalidated syscall argument,
  missing `ZX_RIGHT_*` check, integer overflow, lock-order inversion, or
  use-after-free lifetime sequence and the concrete mechanism producing the
  invalid state.  When referencing an earlier Gerrit CL that introduced or
  interacts with the behavior, cite its **Gerrit `Change-Id`** (`I...`), not a
  git SHA or Gerrit web URL (per `docs/contribute/commit-message-style-guide.md`).
- **Impact and reach**: Cover two points concisely without meta-commentary:
  - **Effect**: What happens on a running Fuchsia machine (`ZIRCON KERNEL
    PANIC` halting/rebooting the device, KASAN out-of-bounds/use-after-free,
    lockdep deadlock, or Starnix kernel panic), noting whether it fires on
    clean default builds (`lk_debug_level_0`) or requires `lk_debug_level_2`
    (`DEBUG_ASSERT`), `--variant=kasan`, or `enable_lock_dep=true`.  Clarify
    any misleading panic or assertion title in one sentence here.
  - **Reach**: What capability or handle rights reach the bug (for example, any
    unprivileged process holding a standard VMO handle vs. a privileged
    resource handle like `ZX_RSRC_KIND_SYSTEM`).
- **The fix in imperative mood**: One or two imperative sentences ("Check ...",
  "Reject ...", "Defer dropping ... until after releasing ...").  Drop "we can",
  "this CL", and "in order to fix this issue".  If a reviewer would ask why the
  fix sits *here* rather than in another helper, answer that in half a
  sentence.

Follow with a single blank line and **one contiguous footer paragraph**.

## Accuracy Traps

- **"Bypasses the check" vs. "the check is inadequate"**: If untrusted input
  *satisfies* an existing check because an addition overflows or a rounding
  helper wraps to zero, say so plainly; "bypasses" sends reviewers hunting for
  a code path that skips the check.
- **Name the exact variable, field, lock, or status code**: Never describe a
  bounds bug, lock inversion, or capability error without naming the variable,
  `Guard<...>` lock, `ZX_RIGHT_*` bit, or `ZX_ERR_*` status involved.
- **Do not inherit panic or KASAN vocabulary uncritically**: A `DEBUG_ASSERT`
  inside `VmCowPages` or a KASAN read inside a destructor is often the *symptom*
  of an earlier refcount, lock, or ownership error elsewhere; describe the
  actual corrupting path rather than blaming the victim assertion.
- **Keep C++ and Rust Zircon invariants distinct**: When touching Zircon Rust
  code or `*_ffi.{cc,h,rs}` boundaries, verify exact `Pin`, provenance,
  `OpaqueStorage`, `TA_REQ`, and deferred-drop semantics against
  `zircon/AGENTS.md` rather than guessing from C++ habits.
- **Justify placement with the reason that actually holds**: Before claiming a
  caller-side check "also covers path X", check every other caller in
  `zircon/kernel/` (or `src/starnix/`) with `git grep`.
- **Every number needs its mechanism**: State *why* an expression overflows or
  rounds to zero whenever quoting a numeric boundary.

## Fuchsia Gerrit Footers and Presubmit Options

Place **all footers in the final paragraph with NO blank lines between them**
(Git `interpret-trailers`, Gerrit, and Fuchsia CQ stop parsing footers at any
blank line):

```text
Fixed: 412345678
Test: fx run-boot-test core-tests.eng -c kernel.halt-on-panic=false
Run-All-Tests: true
Change-Id: I0123456789abcdef0123456789abcdef01234567
```

Rules for each footer (per `docs/contribute/commit-message-style-guide.md` and
`docs/development/source_code/commit_message_options.md`):

- **`Fixed: <issue-id>`** (canonical; `Fixes: <issue-id>` is also accepted):
  Automatically comments on **and closes** Buganizer issue `<issue-id>`
  (`https://issues.fuchsia.dev/issues/<issue-id>`) when submitted.  Use
  `Fixed:` on single-CL bug fixes and on the final CL in a stack that resolves
  the issue.  **Never use `Fix:`** in Fuchsia, and **never invent an issue
  ID** (omit or place `Fixed: TODO-issue-id` and flag it plainly at hand-off).
- **`Bug: <issue-id>`**: Links and comments on Buganizer issue `<issue-id>`
  while **leaving the bug open**.  Use `Bug:` only for intermediate CLs in a
  stack or parent tracking bugs; list multiple bugs on separate `Bug:` lines.
- **`Test: <description>`**: Optional human-readable indicator of actual tests
  executed (for example, `Test: fx core-tests --gtest_filter=VmoTest.*` or
  `Test: fx test starnix-tests --test-filter mmap`).  Omit `Test:` if no tests
  were run — never write `Test: None`.
- **`Multiply: <test_name>`**: Tells CQ to run a new or modified test multiple
  times to guard against flakiness (comma-separated or repeated lines).
- **`Run-All-Tests: true`**: Tells CQ to execute all tests even when static
  analysis marks them unaffected — recommended for changes to core Zircon
  kernel subsystems (`//zircon/kernel/`).
- **`Depends-on: <Change-Id>`**: Declares cross-repository CL dependencies
  (must sit in the final footer paragraph with no blank line above `Change-Id`).
- **`Build-Only: true`**: Temporary tryjob speed-up only; **must be removed**
  before submission (Gerrit blocks submitting CLs containing `Build-Only`).
- **`Change-Id: I<40-hex>`**: Generated automatically by Gerrit's `commit-msg`
  hook to track revisions of a CL across patchsets.  **Always preserve** the
  `Change-Id:` line when amending or rebasing; when squashing multiple commits
  into one CL, retain **only** the earliest commit's `Change-Id`.

### Referencing Related Changes

Per `docs/contribute/commit-message-style-guide.md`, reference related Fuchsia
changes by their **Gerrit `Change-Id`** (`I32b966810d21a249647887fa45b61720ad01714c`),
rather than by git commit SHA or Gerrit numeric URL, because Change-Ids remain
stable across repositories, cherry-picks, and Gerrit re-indexing.

## Formatting, Linting, Patch Export, and Gerrit Workflow

- **Format and lint from the target git repository root**:
  - Run `scripts/fx format-code` (pass `--include-untracked` for new files;
    never pass `--all` for routine formatting) and `scripts/fx lint` (SHAC
    checks), plus `scripts/fx clippy` for Rust changes.
  - Wrap all added `.cc`, `.h`, and `.rs` lines (including comments, strings,
    and macro bodies, which `fx format-code` does not wrap) to `<= 100`
    columns.
  - Run `git diff --check` to ensure zero trailing whitespace or conflict
    markers.
- **Local patch export (`vN-0001-<subject>.patch`)**: Export `v1` without `-v`
  so `Subject:` reads `[PATCH] <subject>`, renaming to
  `<issue-dir>/v1-0001-<subject>.patch`; use `-v N` (`v2`, `v3`, ...) for later
  revisions, keeping older exported files intact.
- **Upload and review on Gerrit (`fuchsia-review.googlesource.com`)**:
  - Push cleanly rebased commits via `GIT_TERMINAL_PROMPT=0 git push origin
    HEAD:refs/for/main`.
  - Add reviewers from the nearest `OWNERS` file in the Gerrit web UI.
  - Monitor CQ status via `fx gh pr checks <change_id>[/<patchset>] -v`.
  - Address review comments by editing, running `fx format-code` and `fx lint`,
    re-testing, amending (`git commit --amend`) while preserving `Change-Id:`,
    and re-pushing `HEAD:refs/for/main`.

## Worked Example

Below is a complete Fuchsia Zircon commit message following the logical order
with plain prose, <=5 lines per paragraph, <=72-column wrapping, and a single
contiguous footer paragraph (the scenario, Buganizer ID, and `Change-Id` below
are illustrative):

```text
[kernel][vm] Reject overflowing range in VmObjectPaged::CommitRange

When userspace requests committing or zeroing a byte range on a paged
virtual memory object (VmObjectPaged), the syscall rounds the offset
and length to page boundaries and computes the inclusive end offset:

  uint64_t end = RoundUpPageSize(offset + len);
  if (end > size_) {
    return ZX_ERR_OUT_OF_RANGE;
  }

If userspace passes a large offset and length whose sum wraps past
UINT64_MAX, offset + len overflows to a small value before rounding.
The resulting end satisfies end <= size_ and passes the bounds check
while downstream page-table loops still iterate over len bytes.

Any unprivileged process holding a standard VMO handle with write
rights can trigger an assertion failure in VmCowPages on debug builds
or out-of-range page-tree traversal on release builds.

Check offset + len with add_overflow() before rounding to page size
and return ZX_ERR_OUT_OF_RANGE on overflow.  Placing the check in
CommitRangeInternal() protects both zx_vmo_op_range and internal pager
callers uniformly.

Fixed: 412345678
Test: fx run-boot-test core-tests.eng -c kernel.halt-on-panic=false
Run-All-Tests: true
Change-Id: I0123456789abcdef0123456789abcdef01234567
```
