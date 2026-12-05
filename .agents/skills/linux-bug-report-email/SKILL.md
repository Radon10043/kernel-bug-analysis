---
name: linux-bug-report-email
description: >-
  Write or review a Linux kernel bug report email for LKML and subsystem
  mailing lists before sending a patch — resolving recipients via MAINTAINERS
  and scripts/get_maintainer.pl, verifying crash excerpts and version tags,
  explaining the root cause in plain symptom-to-cause-to-impact order for
  readers unfamiliar with the subsystem, embedding a tab-preserved git diff,
  and preparing reproducer/config attachments so the resulting lore.kernel.org
  Message-ID can populate Closes: in linux-patch.
---

# Linux Bug Report Email

## Overview

Companion to `linux-patch` (diagnosis, kernel fix, QEMU / `syz-crush`
verification, commit message, and `.patch` export).  Use this skill to draft or
audit the bug report email sent to subsystem maintainers and LKML *before* any
patch is submitted, so that its `lore.kernel.org` Message-ID can become the
patch's `Closes:` tag.

The bug report email and the patch commit message describe the same bug to two
different readers:

- The **commit message** (handled by `linux-patch`) has to prove the analysis
  was **measured** — exact field values, block counts, byte reservations, and
  verbatim code excerpts.
- The **bug report email** has to be **understood on first read by someone who
  has never touched the subsystem**.

Text written for one usually fails the other, so write the email analysis fresh
instead of pasting the commit message in.  Save the drafted mail directly inside
the target issue's working directory (for example, `<issue-dir>/report.eml`
alongside `report`, `repro.*`, and `README.md` under
`.workdir/linux/issue-analysis/<hash>/`, without overwriting `report`) unless
the user specifies another path.

## Headers and Version Verification

- **Recipients (`To:` and `Cc:`)**: Resolve recipients from the current
  `kernel/linux/MAINTAINERS` entry via `kernel/linux/scripts/get_maintainer.pl`
  rather than from memory.  Address `To:` to the `M:` subsystem maintainer(s),
  and `Cc:` relevant reviewers/maintainers, the subsystem `L:` mailing list,
  and `linux-kernel@vger.kernel.org`.
- **Subject**: Use the exact crash title (for example, `Subject: INFO: task hung
  in lookup_open` or `Subject: BUG: KASAN: slab-out-of-bounds in ...`) and keep
  it stable.
- **Version and commit agreement**: Ensure the commit SHA named in the opening
  paragraph and the kernel version string inside the crash excerpt agree, with
  no unexplained `-NNNNN-g<sha>` or `-dirty` suffix.
- **Frame spot-check**: Spot-check non-subsystem frames in the symbolized stack
  trace (VFS, scheduler, locking, syscall entry) against that exact
  `kernel/linux` checkout so line numbers match the reported tree.
- **Trigger and privilege**: State in one clause how the bug is triggered and
  what privilege it requires (for example, `CAP_SYS_ADMIN` to mount a crafted
  or minimum-log filesystem image vs. an unprivileged syscall).

## Writing the Root Cause

Order the root-cause analysis **symptom → cause → impact**, roughly one
paragraph each:

- **Symptom (what the report literally says, restated as a state)**: Open with
  the failing state shown by the splat — for example, "the WARNING triggers
  because a folio of the DAT metadata file is still dirty where
  `nilfs_copy_back_pages()` expects a clean one", or "`lookup_open()` hangs
  waiting for a shared lock on the directory's `i_rwsem` while a concurrent
  `setxattr()` holds that `i_rwsem` exclusively and sleeps forever in
  `xlog_grant_head_wait()`" — followed by the minimum context needed to explain
  why that code runs at all.
- **Cause (why that state arises)**: Name the regressing commit as
  `commit <sha12> ("subject")` if there is one, then walk through the concrete
  mechanism carrying every precondition it depends on.
- **Impact (what it costs)**: Describe the bad state left behind on a normal
  production kernel (wedged directory/mount locks, memory corruption, leaked
  dirty state) plus any crash under `panic_on_warn` or `hung_task_panic`.

Avoid chronological commit-log order (untrusted input → call chain → final
symptom) in the report email: it forces a reader unfamiliar with the subsystem
to hold unknown internals in their head until the last sentence.

### Naming Functions and Numbers Selectively

- **Name only the functions that carry a step of the story.**  Cut navigation
  and waypoint identifiers (`nilfs_palloc_freev()`, `nilfs_clean_segments()`,
  `-ENOENT`, wrapper helpers) in favor of plain-English clauses whenever
  nothing causal is lost.
- **Leave the reproducer's exact numbers for `linux-patch`'s commit message.**
  "A virtual block number the DAT file does not map" or "a small-block
  filesystem whose journal was sized near the mount-time minimum" belongs in
  the report; `vblocknr 65537`, group 8, `1,176` blocks, and `1,228,800` bytes
  belong in the patch log, where their job is to prove the calculation was
  measured.

## Compressing Without Breaking the Claim

Every pass that shortens the analysis can quietly falsify it.  Re-read the
faulting function in `kernel/linux` after every rewrite and watch for three
recurring errors:

- **Dropping a precondition widens the claim into a falsehood.**  "A locked
  read-ahead buffer may share a folio with a dirty block" becomes false once
  "when the block size is smaller than the page size" is cut — with one block
  per folio it cannot happen at all, and `may` does not rescue an impossible
  claim.
- **Reordering sentences reverses the source mechanism.**  Writing
  "`nilfs_copy_folio()` clears `BH_Dirty` ... and a warning is printed" puts
  the `WARN_ON` after the copy when in source it fires before.
- **Elliptical transitions stop parsing.**  Standalone fragments like "One is."
  or "One can be." across a sentence or paragraph break are opaque; write a
  complete causal sentence ("That can happen because ...").

## Proposed Fix, Formatting Mechanics, and Attachments

When a verified fix is ready in `kernel/linux`, include a brief paragraph
explaining what the diff changes and how it was verified (only claiming builds,
`checkpatch.pl` runs, or QEMU / `syz-crush` runs that actually happened),
followed by the raw `git diff` output.

Guard against the editing slips that routinely break plain-text LKML mails:

- **No markdown code fences and no body `---` separator**: Plain-text LKML mail
  uses neither ```` ``` ```` fences (around stack traces or diffs) nor `---`
  dividers inside the body (which `git am` treats as end-of-message).
- **Preserve literal tabs in the diff**: Editors and clipboards turn leading
  tabs into spaces so the hunk no longer applies.  Splice the hunk directly
  from `git -C kernel/linux diff` instead of retyping, verify leading `^I` with
  `cat -A`, and confirm the embedded diff is byte-identical to `git diff`.
- **Keep connectives intact**: Deleting a "so" or "because" during tightening
  often leaves a comma splice between two independent clauses.
- **Maintain consistent person**: Use `we` / `our` (or `I` / `my`) consistently
  from greeting to sign-off; never let a hand-edited sentence drift to "on my
  machine" inside a mail that says "we" everywhere else.
- **Use two spaces after a full stop** throughout prose paragraphs and wrap
  prose lines cleanly around 72–75 columns.
- **Call out attachments and disclose LLM assistance**: Reference the `.config`
  and reproducer artifacts (`repro.c` / `repro.syz` and any required image
  setup) with an explicit `[TODO: ...]` placeholder if the user still needs to
  attach or upload them, never invent URLs, and disclose LLM assistance plainly
  before the closing salutation.

## Hand-Off to `linux-patch` After Sending

Once the mail is sent and archived on `lore.kernel.org`:

- Capture its lore Message-ID URL (`https://lore.kernel.org/<list>/<msg-id>/`)
  and place it in the patch's `Closes:` trailer in `linux-patch`.
- Send the patch via `linux-patch` as a **new top-level thread** addressed to
  the `M:` maintainer and `L:` list — never as a reply to the bug report thread,
  which buries the patch and prevents Patchwork / CI from testing it.

## Audit Checklist

- Recipients were resolved from current `MAINTAINERS` / `get_maintainer.pl`,
  not from memory.
- `Subject:` matches the exact crash title.
- The named commit SHA and the crash excerpt's kernel version string agree,
  with no unexplained `-NNNNN-g<sha>` suffix.
- Non-subsystem stack frames in the excerpt were spot-checked against that
  `kernel/linux` tree.
- One clause states how the bug is triggered and what privilege is required.
- Root-cause prose follows **symptom → cause → impact**, names only functions
  that carry a step of the story, keeps every precondition intact, and leaves
  reproducer-specific numbers for the patch commit message.
- No ```` ``` ```` fences and no body `---` appear anywhere in the mail.
- Any included diff uses real tabs (`^I` in `cat -A`) and is byte-identical to
  `git diff` on `kernel/linux`.
- Person (`we`/`our` or `I`/`my`) is consistent from greeting to closing line,
  with two spaces after every sentence-ending full stop.
- LLM assistance is disclosed, no links are invented, and any `[TODO: ...]`
  attachment placeholders are called out at hand-off.
- Every build, `checkpatch.pl`, or reproduction claim in the mail actually ran.
