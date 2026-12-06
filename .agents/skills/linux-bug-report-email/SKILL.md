---
name: linux-bug-report-email
description: >-
  Write or review a Linux kernel bug report email for LKML and subsystem
  mailing lists before sending a patch — verifying the bug is still unfixed on
  the subsystem development branch fetched from MAINTAINERS (when ahead of
  mainline) first, then writing the crash excerpt, To/Cc recipients (via
  syz-symbolize and scripts/get_maintainer.pl), plain symptom-to-cause-to-impact
  root-cause analysis, and tab-preserved git diff based on the latest Linux
  mainline (kernel/linux), noting the subsystem for-next/dev reproduction only
  in the opening paragraph when that branch is ahead of mainline, and preparing
  Google Drive artifact links so the resulting lore.kernel.org Message-ID can
  populate Closes: in linux-patch.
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

## Verify Against the Subsystem Branch First

Before drafting or sending a bug report, check whether the faulting
subsystem's active `for-next`/`dev` branch fetched from `MAINTAINERS` already
fixes the bug.  Use that subsystem branch **only to verify whether the issue is
still unfixed and (when ahead of mainline) note in the opening paragraph that
it also reproduces there** — write the email's crash report excerpt,
recipients, root-cause analysis, and embedded `git diff` against the **latest
Linux mainline (`kernel/linux`)**:

- **Look up the subsystem `T:` Git tree and branch**: Run `get_maintainer.pl`
  inside `kernel/linux` on the causal faulting file(s), ignoring the catch-all
  `THE REST` (`torvalds/linux.git`) section whenever a subsystem tree matches:

```bash
(cd kernel/linux && ./scripts/get_maintainer.pl --no-email --no-l \
    --no-rolestats --sections --letters=T -f <faulting-file>)
```

  - If `T:` specifies a branch (for example, `ext4.git dev`, `f2fs.git dev`, or
    `btrfs/linux.git for-next`), fetch that exact branch.  If `T:` lists only a
    repository URL, inspect `git ls-remote --symref` / `--heads` to select the
    subsystem's active development branch (`for-next`, `dev`, `next`, or remote
    `HEAD`).  If `T:` lists multiple trees (for example, `net.git` and
    `net-next.git`), check the development/next branch so already-queued fixes
    are not missed.
  - **Check whether the subsystem branch is ahead of mainline**: Compare the
    fetched branch against `kernel/linux` (`git -C kernel/linux rev-list
    --count HEAD.."$SUBSYS_REF"`, or inspect commit dates/ancestry).  **If the
    subsystem's `for-next`/`dev` branch is behind mainline (stale / older than
    `kernel/linux`), or if no subsystem Git tree exists**, do **not** mention
    any `for-next`/`dev` branch in `report.eml` — report only against the
    latest Linux mainline (`kernel/linux`).
  - If `git://git.kernel.org/...` is blocked on port 9418, fetch the identical
    repository over `https://git.kernel.org/...`.
- **Verify unfixed in an isolated worktree (when ahead of mainline)**: Fetch
  with a leading `+` refspec
  (`+refs/heads/${BRANCH}:refs/remotes/maint-${SUBSYS}/${BRANCH}`) so routinely
  rebased dev branches update cleanly, check out a detached worktree under
  `.workdir/linux/trees/${SUBSYS}-${BRANCH//\//-}` (leaving `kernel/linux`
  untouched), copy the `.config`, build with `LINUX_SRC="$MAINT_TREE" make
  linux`, boot via `scripts/linux/qemu.sh -k "$MAINT_TREE"`, and run the
  reproducer to confirm the bug still triggers there.  Keep the issue
  directory's mainline `kernel.log` and `report` untouched (write temporary
  branch logs elsewhere or discard after confirming).
- **Stop if already fixed**: If the reproducer no longer triggers on the
  maintainer branch and `git -C "$MAINT_TREE" log --oneline <base>..HEAD --
  <faulting-files>` shows an upstream commit closed the root cause, **do not
  send a bug report** — report the fixing commit `<sha12> ("subject")` back to
  the user instead.
- **If the branch cannot be fetched**: Do not pretend it was tested; inform the
  user plainly before sending any report.

## Headers and Version Verification

- **Recipients (`To:` and `Cc:`)**: Generate `MAINTAINERS (TO):` and
  `MAINTAINERS (CC):` via `./syzkaller/bin/syz-symbolize` (or
  `scripts/linux/symbolize.sh`, recorded at the top of `<issue-dir>/report`)
  against **Linux mainline (`kernel/linux`)** rather than from memory,
  cross-checking with `scripts/get_maintainer.pl` inside `kernel/linux` for
  display names or when the crash title points to a generic wrapper outside the
  faulting subsystem:
  - **`To:`**: Entries from `MAINTAINERS (TO):` — subsystem maintainer(s) /
    supporter(s) and the subsystem `L:` mailing list (or
    `linux-kernel@vger.kernel.org` only when no subsystem list exists).
  - **`Cc:`**: Entries from `MAINTAINERS (CC):` (reviewers and relevant
    contributors), `linux-kernel@vger.kernel.org` (whenever a subsystem list is
    in `To:`), and the sender's own `From:` address.
  - **Comma-separate every address**: `syz-symbolize` prints space-separated Go
    slices (`[addr1 addr2]`); always separate RFC 5322 header addresses with
    `, `.
- **Subject**: Prefix the exact crash title with `[Linux Kernel Bug] ` (for
  example, `Subject: [Linux Kernel Bug] INFO: task hung in lookup_open` or
  `Subject: [Linux Kernel Bug] BUG: KASAN: slab-out-of-bounds in ...`) and keep
  the crash title portion verbatim.
- **Greeting and opening paragraphs**: Open with `Hi Linux kernel developers and
  maintainers,`, state the subsystem, issue type, and confirm reproducibility on
  the latest Linux mainline release (`vX.Y-rcN, commit <mainline-sha12>`).
  When the subsystem's `MAINTAINERS` `T:` development branch is ahead of
  mainline and verified to reproduce the bug, add `and <tree> <branch> branch
  (commit <branch-sha12>)` in that same ≤5-line paragraph — using the concise
  repository name without `.git` (for example, `linux-gfs2`, `net-next`, or
  `<org>/linux` such as `btrfs/linux` and `kvm-x86/linux` when the repo
  basename is `linux`) and omitting verbose `-NNNNN-g<sha>` version strings:

      We are writing to report a hung-task issue in the GFS2 subsystem,
      reproducible on the latest version of Linux (v7.4-rc5, commit
      fe6ff8d5d675) and linux-gfs2 for-next branch (commit 02b63d3f6c2d).

  When the subsystem's `for-next`/`dev` branch is behind mainline (stale) or
  does not exist, omit the subsystem branch clause completely and mention only
  latest Linux mainline (`vX.Y-rcN, commit <mainline-sha12>`).  Put the trigger
  + privilege requirement in a separate ≤5-line paragraph ending with
  `Below is the kernel report:`.
- **Version and commit agreement**: Ensure the mainline release/commit in the
  opening paragraph matches the verified `kernel/linux` mainline baseline and
  agrees with the kernel version string inside the crash excerpt (for example,
  `v7.4-rc5` matching `Not tainted 7.4.0-rc5 #N`), with no unexplained `-dirty`
  suffix and no `for-next`/`dev` crash logs pasted into the body.
- **Trimmed excerpt and frame spot-check**: Use the crash report from **Linux
  mainline (`kernel/linux`)**, trim noisy register dumps, `NMI backtrace`
  blocks, and unrelated kernel threads (`khungtaskd`, idle workers) so only the
  causal call trace(s) and relevant held-lock lines remain, and spot-check
  non-subsystem frames against `kernel/linux`.
- **Trigger and privilege**: State clearly how the bug is triggered and
  what privilege it requires (for example, `CAP_SYS_ADMIN` to mount a crafted
  or minimum-log filesystem image vs. an unprivileged syscall).

## Writing the Root Cause

Introduce the section with a brief LLM-assistance disclaimer paragraph:

    Following is the root cause analysis for this issue.  Note that the
    analysis was performed with the assistance of an LLM, and we have tried
    our best to ensure its accuracy.

Then order the analysis **symptom → cause → impact**, keeping **every prose
paragraph to at most five wrapped lines** (split multi-step causes across short
paragraphs at natural logical boundaries rather than a wall of text):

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
- **Impact (what it costs)**: Describe the concrete blocked operations or bad
  state left behind (preventing directory access, freeze, and unmount; memory
  corruption; leaked dirty state) and the actual reported symptom (for example,
  `and triggering a hung-task report`), without speculative `panic_on_warn` or
  `hung_task_panic` asides when those did not fire.

Avoid chronological commit-log order (untrusted input → call chain → final
symptom) in the report email: it forces a reader unfamiliar with the subsystem
to hold unknown internals in their head until the last sentence.

### Naming Functions and Numbers Selectively

- **Name only the functions that carry a step of the story.**  Cut navigation
  and waypoint identifiers (`nilfs_palloc_freev()`, `nilfs_clean_segments()`,
  `-ENOENT`, wrapper helpers) in favor of plain-English clauses whenever
  nothing causal is lost.
- **Prefer plain action verbs over subsystem noun-stacks.**  Replace opaque
  internal modifiers (`multiplies the per-block extent-mapping log reservation`,
  `permanent log reservation`) with concrete actions (`reserves log space for
  every block in that total`, `log reservation`) whenever no precondition is
  lost.
- **Leave the reproducer's exact numbers for `linux-patch`'s commit message.**
  "A virtual block number the DAT file does not map" or "a small-block
  filesystem whose journal was sized near the mount-time minimum" belongs in
  the report; `vblocknr 65537`, group 8, `1,176` blocks, and `1,228,800` bytes
  belong in the patch log, where their job is to prove the calculation was
  measured.

## Compressing Without Breaking the Claim

Every pass that shortens the analysis can quietly falsify it.  Re-read the
faulting function in **Linux mainline (`kernel/linux`)** after every rewrite
and watch for four recurring errors:

- **Dropping a precondition widens the claim into a falsehood.**  "A locked
  read-ahead buffer may share a folio with a dirty block" becomes false once
  "when the block size is smaller than the page size" is cut — with one block
  per folio it cannot happen at all, and `may` does not rescue an impossible
  claim.
- **Reordering sentences reverses the source mechanism.**  Writing
  "`nilfs_copy_folio()` clears `BH_Dirty` ... and a warning is printed" puts
  the `WARN_ON` after the copy when in source it fires before.
- **Swapping task subjects in multi-thread bugs.**  In hangs or races involving
  two tasks, verify every sentence's subject against its stack trace so the
  lock holder's blocking call (`The setxattr() task sleeps in ...`) is never
  attributed to the waiting victim named in the crash title (`lookup_open()`).
- **Elliptical transitions stop parsing.**  Standalone fragments like "One is."
  or subordinate fragments starting with "While at runtime, ..." without a main
  clause fail to parse; write complete sentences ("Meanwhile, at runtime, ...").

## Proposed Fix, Formatting Mechanics, and Artifact Links

When a verified fix is ready on **Linux mainline (`kernel/linux`)** (built,
checked, and tested against the reproducer), introduce it in a single humble
≤5-line paragraph (`To fix this issue, we can ...:`) followed directly by the
raw `git -C kernel/linux diff` output — omit build, `checkpatch.pl`, and
`syz-crush` test-loop narrative from the email body.  If no fix has been
verified yet, omit the diff section.

Guard against the editing slips that routinely break plain-text LKML mails:

- **No markdown code fences and no body `---` separator**: Plain-text LKML mail
  uses neither ```` ``` ```` fences (around stack traces or diffs) nor `---`
  dividers inside the body (which `git am` treats as end-of-message).
- **Preserve literal tabs in the diff**: Editors and clipboards turn leading
  tabs into spaces so the hunk no longer applies.  Splice the hunk directly
  from `git -C kernel/linux diff` instead of retyping, verify leading `^I` with
  `cat -A`, and confirm the embedded diff passes `git -C kernel/linux apply
  --check` and is byte-identical to `git diff` on mainline.
- **Keep connectives intact**: Deleting a "so" or "because" during tightening
  often leaves a comma splice between two independent clauses.
- **Maintain consistent person**: Use `we` / `our` (or `I` / `my`) consistently
  from greeting to sign-off; never let a hand-edited sentence drift to "on my
  machine" inside a mail that says "we" everywhere else.
- **Keep prose paragraphs short (at most five wrapped lines each)**: Break
  opening problem reports, multi-step root-cause explanations, impact
  summaries, and fix/verification notes at natural logical boundaries so no
  prose paragraph exceeds five lines at 72–75 columns.
- **Use two spaces after a full stop** throughout prose paragraphs and wrap
  prose lines cleanly around 72–75 columns.
- **Link artifacts via Google Drive instead of large attachments**: Because
  `vger.kernel.org` rejects large MIME attachments, share console output,
  `.config`, and the reproducer via a Google Drive folder link block before
  `Best regards,` (using `[TODO: Google Drive folder URL]` until the user
  provides the real link — never invent URLs):

      The kernel console output, kernel config, and C reproducer are available
      on Google Drive:
      [TODO: Google Drive folder URL]

## Hand-Off to `linux-patch` After Sending

Once the mail is sent and archived on `lore.kernel.org`:

- Capture its lore Message-ID URL (`https://lore.kernel.org/<list>/<msg-id>/`)
  and place it in the patch's `Closes:` trailer in `linux-patch`.
- Send the patch via `linux-patch` as a **new top-level thread** addressed to
  the `M:` maintainer and `L:` list — never as a reply to the bug report thread,
  which buries the patch and prevents Patchwork / CI from testing it.

## Audit Checklist

- The reproducer was verified on the latest Linux mainline release
  (`kernel/linux`) and checked against the faulting subsystem's `MAINTAINERS`
  `T:` development branch (when ahead of mainline) to confirm the bug is not
  already fixed there.
- The opening paragraph cites the latest Linux mainline release/commit, and
  cites the subsystem `for-next`/`dev` branch (`commit <sha12>`) **only** when
  that branch is ahead of mainline and confirmed reproducible (omitting any
  stale branch behind mainline).
- The crash excerpt, `To:`/`Cc:` recipients, root-cause analysis, and any
  embedded `git diff` all come from **Linux mainline (`kernel/linux`)**, not
  from the `for-next`/`dev` branch.
- `To:` and `Cc:` were populated from `syz-symbolize`'s `MAINTAINERS (TO):` /
  `MAINTAINERS (CC):` output on `kernel/linux` (cross-checked with
  `get_maintainer.pl` on the faulting subsystem, `linux-kernel@vger.kernel.org`
  and sender in `Cc:`, and every address separated by `, `), not from memory.
- `Subject:` uses `[Linux Kernel Bug] <exact crash title>`.
- The named mainline release/commit agrees with the crash excerpt's kernel
  version string (with no unexplained `-dirty` suffix and no `for-next`/`dev`
  version strings leaked into the body), and register/NMI/unrelated-task noise
  is trimmed from the excerpt.
- Non-subsystem stack frames in the excerpt were spot-checked against
  `kernel/linux`.
- One clause states how the bug is triggered and what privilege is required.
- Root-cause prose follows **symptom → cause → impact**, names only functions
  that carry a step of the story, keeps every precondition intact, and leaves
  reproducer-specific numbers for the patch commit message.
- Plain action verbs replace internal subsystem noun-stacks, and multi-task
  bugs verify each sentence's subject against that task's call trace.
- No ```` ``` ```` fences and no body `---` appear anywhere in the mail.
- Any included diff uses real tabs (`^I` in `cat -A`), passes
  `git -C kernel/linux apply --check`, and is byte-identical to
  `git -C kernel/linux diff`.
- Every prose paragraph (problem report, root-cause steps, impact, fix, and
  closing) stays within five wrapped lines at 72–75 columns.
- Person (`we`/`our` or `I`/`my`) is consistent from greeting to closing line,
  with two spaces after every sentence-ending full stop.
- The 3-line LLM disclaimer appears once before the root-cause analysis, no
  URLs are invented, and any `[TODO: Google Drive folder URL]` placeholder is
  called out at hand-off.
- Any included diff was actually built and verified before embedding (without
  cluttering the email body with build/`checkpatch.pl`/`syz-crush` prose).
