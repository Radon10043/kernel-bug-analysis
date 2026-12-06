# Linux Kernel Commit Message Guide

## Purpose

The diff proves the fix; the commit message has to prove the *bug*.  A reviewer
who has never seen the reproducer must be able to read the commit message alone
and answer: what assumption did the code make, what broke it, and why is the
fix placed where it is.

One more question belongs to the maintainer applying the patch: what does this
bug actually do to a user, and how is it reached?  State the concrete
user-visible effect and trigger conditions directly; leave discovery provenance
to `Closes:` and backport routing to `Cc: stable@vger.kernel.org` rather than
adding fuzzer or stable-tree meta-commentary in prose.

## Write It Plain and Short

The failure mode of a first draft is not vagueness — it is length and jargon.
Aim for a **distilled ~20–35 lines of body**, written in **plain, everyday
English** so a kernel developer who has never opened this filesystem or driver
understands it on first read:

- **Use plain words and concrete action verbs**: Prefer simple actions (`moves
  buffers to a local dispose list`, `reserves log space for every block`) over
  subsystem noun-stacks and parenthetical struct-hierarchy dumps.  Explain any
  required subsystem term in half a plain clause where it first appears.
- **Cap every prose paragraph at five wrapped lines**: Keep **every prose
  paragraph to at most five lines** at 72–75 columns.  When a multi-step
  mechanism or impact summary needs more room, split it into two short ≤5-line
  paragraphs at a natural logical boundary instead of writing an 8–12 line
  wall of text.
- **Keep one idea per sentence and cut filler**: Apply two tests to every
  sentence before keeping it:
  - **Does deleting it weaken the proof that the bug or fix is real?**  If not,
    delete it.
  - **Would a reader outside this subsystem have to look something up to parse
    it?**  If yes, rewrite it in plain words or cut the sentence.

Trim these recurring items out of drafts:

- **The reproducer's itinerary**: Which ioctl argument, mount path, loop
  device, or intermediate errno appeared along the way.  Keep the *mechanism*,
  drop the trip.
- **Fuzzer provenance and stable-tree pitches**: Drop "Found by our syzkaller
  run...", "reproducer in the report, not seen in production", and "Stable
  trees want this fix because...".  `Closes:` already links to the report and
  reproducer, and `Cc: stable@vger.kernel.org` plus the stated user-visible
  impact speak for themselves.
- **Waypoint function names**: `nilfs_ioctl_free_vblocknrs()` calling
  `nilfs_palloc_freev()` is navigation, not evidence.  Name only the functions
  that make or break the assumption.
- **Quoted stack dumps**: `Closes:` already links to the full crash report.
- **Second-order downstream damage** ("and then this state is never cleaned up
  later") unless the fix's placement depends on it.
- **Unanchored numbers**: Include a number when it carries the mechanism
  (`u32 underflow reaching nearly 4 GB`, or `1,228,800-byte reservation
  exceeding the 1,204,224-byte journal`), otherwise leave it out.

## Logical Order

Cover these parts in order, using two spaces after full stops, wrapping every
body line at **≤75 columns** (after 8-column tab expansion), and keeping
**every prose paragraph to at most five wrapped lines**:

- **Subject**: `subsys: <imperative phrase>`, under 75 characters, no trailing
  period.  Name the change rather than the symptom (`gfs2: reject rgrp bitmaps
  that do not fit in their block`, not `gfs2: fix KASAN use-after-free`).  Keep
  the subject **byte-identical across revisions** so email threads and CI runs
  stay linked.
- **The assumption and verbatim excerpt**: Open with what the subsystem is
  trying to accomplish in plain terms ("While garbage collection runs, nilfs2
  keeps a shadow copy of the DAT metadata file's page cache so that it can roll
  the file back if GC fails"), state what it takes for granted, and quote the
  short **verbatim code excerpt** (indented with tabs, ≤75 columns expanded)
  that relies on that assumption.
- **Why the assumption does not hold**: For unvalidated input, name the
  on-disk or userspace field and the helper that consumes it before validating.
  For a regression, cite `commit <sha12> ("subject")`.  State the two or three
  code facts that produce the invalid state and the concrete consequence.
- **Impact and reach**: Cover two points concisely without fuzzer or
  stable-tree meta-commentary:
  - **Effect**: What happens to a machine running a production kernel (memory
    corruption, crash, data loss, permanent directory/lock hang, or leaked
    inconsistent state), plus the reported sanitiser or assertion splat when
    relevant.  When a sanitiser or hung-task title names a secondary victim or
    mislabels a linear overrun on a freed page as use-after-free, clarify that
    in one sentence here.
  - **Reach**: What privilege, configuration, or concurrent operation triggers
    the bug (`CAP_SYS_ADMIN` to mount a crafted/minimum-log image, an
    unprivileged syscall, or unmount racing with slab reclaim).
- **The fix in imperative mood**: One or two imperative sentences ("Use ...",
  "Subtract ...", "Reject ...").  Drop "we can", "this patch", and "in order to
  fix this issue".  If a reviewer would ask why the check sits *here* rather
  than in another helper — or why it does not simply revert `Fixes:` — answer
  that in half a sentence.

Follow with a blank line and the trailers.

## Accuracy Traps

- **"Bypasses the check" vs. "the check is inadequate"**: If the input
  *satisfies* an existing check that is too weak or uses the wrong unit, say so
  plainly; "bypasses" sends reviewers hunting for a code path that skips the
  check when none exists.
- **Name the exact variable, field, or flag that goes wrong**: Never describe a
  bounds overrun or bad reservation without naming the counter, length, or flag
  involved.
- **Do not inherit sanitiser vocabulary uncritically**: KASAN calls any stray
  access landing on a freed page `use-after-free`; if nothing was freed and
  reused on that pointer and a length bound ran past a live buffer, describe
  the linear out-of-bounds overrun.
- **State the consequence, not just the detector**: Give the concrete overrun
  size, negative length, or impossible grant wait — except when an existing
  kernel assertion (`WARN_ON` / `BUG_ON`) *is* the invariant check firing, in
  which case naming the broken invariant is sufficient.
- **Justify placement with the reason that actually holds**: Before claiming a
  broader caller check "also covers path X", verify that a narrower check would
  not already cover X.
- **Every number needs its mechanism**: State *why* a counter underflows or a
  reservation exceeds `l_logsize` whenever quoting the resulting byte count.

## Trailers and Verifying `Fixes:`

Put **strictly one trailer per line** (two trailers on one line silently breaks
`stable@vger.kernel.org` pickup, Patchwork parsing, and `checkpatch.pl`):

```text
Fixes: b3b94faa5fe5 ("[GFS2] The core of GFS2")
Reported-by: syzbot+<hash>@syzkaller.appspotmail.com
Closes: https://lore.kernel.org/all/<message-id>/
Cc: stable@vger.kernel.org
Assisted-by: Antigravity:Gemini
Signed-off-by: Your Name <you@example.com>
```

- **Never invent a `Closes:` link.**  If the lore Message-ID from
  `linux-bug-report-email` is not available yet, write a visible placeholder
  such as `Closes: https://lore.kernel.org/<list>/TODO-lore-link/` and highlight
  it at hand-off.
- **`Reported-by:` credits someone else only.**  When the patch author found
  the bug in local fuzzing and sent the report mail themselves, include
  `Closes:` pointing to that report and omit `Reported-by:`.  Include both for
  upstream `syzbot` reports.
- **`Fixes:` uses a 12-character SHA and exact subject in `("...")`.**

### How to Verify `Fixes:` in Git History

Find where the missing check **never existed** (or where a guarantee was
removed), not merely who touched the line last in `git blame`:

```bash
git -C "$MAINT_TREE" show <sha>^:<path> | sed -n '/<func>/,/^}/p'
git -C "$MAINT_TREE" log --oneline <sha>..HEAD -- <path>
git -C "$MAINT_TREE" log --diff-filter=A --follow --oneline -- <path>
git -C "$MAINT_TREE" describe --contains <sha>
```

Confirm all three conditions before writing `Fixes:`:

- The defect is present at `<sha>` (for a regression, the guarantee existed at
  `<sha>^` and `<sha>` removed it; for a day-one bug predating git history,
  verify it at `1da177e4c3f4 ("Linux-2.6.12-rc2")`).
- No commit between `<sha>` and `HEAD` added and re-broke the check in between.
- The failing path and lock/assertion preconditions were already reachable at
  `<sha>`.

Watch for two `Fixes:` traps:

- **A nearby fix on the same file is not automatically your `Fixes:`**: Read
  its commit message to ensure it did not fix the *opposite* direction of the
  invariant.
- **For a hang or lock-contention bug**, check both where the bad reservation /
  slow work originated and where it ran under the contended lock.

## Mechanics Enforced by `checkpatch.pl`

- **Cite commits in prose as `commit <sha12> ("subject")`**: A bare SHA in
  prose triggers `ERROR: GIT_COMMIT_ID`.  Only the `Fixes:` trailer takes a
  bare SHA.
- **Run `checkpatch.pl --strict` with the target tree (`$MAINT_TREE`) as the
  working directory**: Running it from outside the kernel tree prevents git SHA
  lookup and triggers false `WARNING: Unknown commit id` messages.
- **Wrap commit log body lines at ≤75 columns** (`COMMIT_LOG_LONG_LINE`),
  counting tabs as 8-column stops.  Trailers are exempt and must never be
  folded across lines.
- **Stack-dump exemption boundary**: `checkpatch.pl` disables line-length checks
  from a line starting with `BUG:` or `WARNING:` until the **next blank line**;
  if you delete a `BUG:`/`WARNING:` header, re-wrap that entire paragraph.
- **Dry-run a commit message before committing**:
  ```bash
  { printf 'From: X <x@y>\nSubject: [PATCH] '; cat commit.txt;
    echo '---'; git -C "$MAINT_TREE" diff; } > /tmp/m.patch
  (cd "$MAINT_TREE" && ./scripts/checkpatch.pl --strict /tmp/m.patch)
  ```
- **`Assisted-by:` vs. `@signature_tags`**: Use `Assisted-by: <Tool>:<model>`.
  On kernel trees whose `scripts/checkpatch.pl` has not yet added `Assisted-by:`
  to `@signature_tags`, confirm that `--ignore BAD_SIGN_OFF` produces `0 errors,
  0 warnings, 0 checks` so no real formatting issue hides behind it.

## Versioning and Submission Rules

- **First version (`v1`) uses `[PATCH]`, not `[PATCH v1]`**: Omit `-v` on the
  initial `git format-patch --base=<base-sha>` export and rename
  `0001-<subject>.patch` to `<issue-dir>/v1-0001-<subject>.patch` so the
  `Subject:` header reads `[PATCH] <subject>`.  Pass `-v N` (`Subject: [PATCH
  vN] <subject>`) only for `v2` and later revisions, keeping all prior `v1`,
  `v2`, ... files intact.
- Keep `Changes in vN:` **below the `---` line** on `v2+` (newest revision
  first, preserving the full history of earlier revisions) so it stays out of
  git history.  Use version-pinned `elixir.bootlin.com` links when referencing
  source lines in revision notes.
- Reserve `[PATCH RESEND]` / `[PATCH vN RESEND]` strictly for patches
  **unmodified byte-for-byte**; even reflowing a paragraph makes it `v(N+1)`.
- Send every revision as a **new top-level email thread** to the `M:`
  maintainer and `L:` list from `MAINTAINERS`.

## Worked Example

Below is a complete message following the logical order with plain prose and
≤5 lines per paragraph (in the actual commit log, only the two-line code
excerpt is tab-indented):

```text
nilfs2: clear folio dirty flag when copying back from the shadow map

During garbage collection, nilfs2 keeps a shadow copy of the DAT
metadata file's page cache so it can roll changes back if GC fails.
nilfs_clear_dirty_pages() first clears dirty folios in the DAT cache,
and nilfs_copy_back_pages() then overwrites them, warning if any
destination folio is still dirty:

	/* overwrite existing folio in the destination cache */
	WARN_ON(folio_test_dirty(dfolio));

Since commit ca76bb226bf4 ("nilfs2: do not force clear folio if buffer
is referenced"), nilfs_clear_folio_dirty() skips clearing a folio when
any buffer head on it is still busy.  Meanwhile, nilfs_mdt_read_block()
starts read-ahead on following blocks without waiting, leaving those
read-ahead buffers locked when it returns.

When the block size is smaller than the page size, one folio holds
multiple blocks and can contain both a dirty block and a locked
read-ahead buffer.  Such a folio stays dirty past the clear step and
triggers the WARN_ON() during copy-back.

This leaves the folio dirty with no dirty buffer under it when the GC
ioctl is asked to free an unmapped virtual block number on a mounted
nilfs2 filesystem.

Call __nilfs_clear_folio_dirty() on the destination folio before
overwriting it in nilfs_copy_back_pages(), rather than making
nilfs_clear_folio_dirty() force-clear busy buffers again.

Fixes: ca76bb226bf4 ("nilfs2: do not force clear folio if buffer is referenced")
Closes: https://lore.kernel.org/lkml/<message-id>/
Cc: stable@vger.kernel.org
Assisted-by: Claude Code:claude-opus-5
Signed-off-by: Your Name <you@example.com>
```
