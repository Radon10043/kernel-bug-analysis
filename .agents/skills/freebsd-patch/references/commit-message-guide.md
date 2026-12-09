# FreeBSD Kernel Commit Message Guide

## Purpose

The diff proves the fix; the commit message has to prove the *bug*.  A reviewer
or FreeBSD committer who has never seen the reproducer must be able to read the
commit message alone and answer: what assumption did the code make, what broke
it, and why is the fix placed where it is.

One more question belongs to the committer landing and MFC'ing the patch: what
does this bug actually do to a FreeBSD user, and how is it reached?  State the
concrete user-visible effect and trigger conditions directly; leave bug
tracking to `PR:`, external discovery credit to `Reported by:`, and stable
backport scheduling to `MFC after:` rather than adding fuzzer or backport
sales pitches in prose.

## Write It Plain and Short

The failure mode of a first draft is not vagueness — it is length and jargon.
Aim for a **distilled ~20–35 lines of body**, written in **plain, everyday
English** so a FreeBSD developer who has never opened this driver or subsystem
understands it on first read:

- **Use plain words and concrete action verbs**: Prefer simple actions
  ("publishes the interface pointer before filling the selinfo array",
  "escapes each percent sign while copying the interface name") over subsystem
  noun-stacks and nested struct-hierarchy dumps.  Explain any required FreeBSD
  term (`NMG_LOCK()`, `NET_EPOCH`, CAM CCB, UMA zone, `selinfo`) in half a
  plain clause where it first appears.
- **Cap every prose paragraph at five wrapped lines**: Keep **every prose
  paragraph to at most five lines** hard-wrapped at **<=72 columns** (the
  FreeBSD Committer's Guide ruler shown in
  `tools/tools/git/hooks/prepare-commit-msg`).  When a multi-step mechanism or
  impact summary needs more room, split it into two short <=5-line paragraphs
  at a natural logical boundary instead of writing a wall of text.
- **Keep one idea per sentence and cut filler**: Apply two tests to every
  sentence before keeping it:
  - **Does deleting it weaken the proof that the bug or fix is real?**  If not,
    delete it.
  - **Would a FreeBSD developer outside this subsystem have to look something
    up to parse it?**  If yes, rewrite it in plain words or cut the sentence.

Trim these recurring items out of drafts:

- **The reproducer's itinerary**: Which syscall sequence, temp file path, or
  intermediate `errno` appeared along the way.  Keep the *mechanism*, drop the
  trip.
- **Fuzzer provenance and MFC pitches**: Drop "Found by our syzkaller run...",
  "reproducer attached, not seen in production", and "This should be MFC'd to
  stable/15 because...".  `PR:`, `Reported by:`, `MFC after:`, and the stated
  user-visible impact speak for themselves.
- **Waypoint function names**: `amd64_syscall()` -> `sys_kevent()` ->
  `devfs_kqfilter_f()` is navigation, not evidence.  Name only the functions
  that make or break the assumption.
- **Quoted KDB stack dumps**: `PR:` already links to the full crash report and
  console log.
- **Second-order downstream damage** ("and later teardown also leaks...")
  unless the fix's placement depends on it.
- **Unanchored numbers**: Include a number when it carries the mechanism
  (`offset 0xb0` on a NULL `nm_selinfo`, or signed `int` turning `0x80000000`
  into `-2147483648` to pass `< NM_BDG_MAXPORTS`), otherwise leave it out.

## Logical Order

Cover these parts in order, using two spaces after full stops, wrapping every
body line at **<=72 columns** (after 8-column tab expansion), and keeping
**every prose paragraph to at most five wrapped lines**:

- **Subject**: `<subsys>: <imperative phrase>`, ~50 characters preferred
  (strictly under 63–72 characters so `git log --oneline` stays clean), no
  trailing period.  Name the change rather than the symptom (`netmap:
  serialize netmap_kqfilter with registration`, not `netmap: fix page fault`).
  Keep the subject **byte-identical across revisions** — `git arc` matches
  local commits to open Phabricator Differential Revisions by exact summary
  line.
- **The assumption and verbatim excerpt**: Open with what the subsystem is
  trying to accomplish in plain terms, state what the code takes for granted,
  and quote the short **verbatim code excerpt** (1–4 lines, indented with tabs
  so 8-column expansion stays <=72 columns) that relies on that assumption.
- **Why the assumption does not hold**: For unvalidated input, name the
  userspace, ioctl, sysctl, packet, or on-disk field and the helper that
  consumes it before validating.  For a race, name the missing lock or early
  publication.  For a regression, cite `commit <sha12> ("subject")`.  State the
  two or three code facts that produce the invalid state and the concrete
  consequence.
- **Impact and reach (only when not already obvious above)**: Keep this brief
  and omit a standalone paragraph if the mechanism paragraph already states the
  panic/fault and trigger condition (avoid repeating the same low-memory or
  panic statement in two consecutive paragraphs):
  - **Effect**: State simply what fails on a running kernel (kernel panic,
    supervisor page fault, slab/stack out-of-bounds access, use-after-free,
    hung lock or frozen CAM device queue).  Do **not** spell out boilerplate
    such as "panics stock `-RELEASE` `GENERIC` as well as `-CURRENT`"; mention
    `INVARIANTS` / `WITNESS` / `KASAN` only when the crash depends on a debug
    option or a misleading sanitizer/trap label needs one-sentence clarification.
  - **Reach**: Mention privilege, device access, configuration, or concurrency
    (`SMP >= 2`, root access to `/dev/netmap` or `/dev/pass0`, `mdconfig` mount
    of a crafted image) only when it adds non-obvious context beyond the
    failing function itself.
- **The fix in imperative mood**: One or two imperative sentences ("Acquire
  ...", "Initialize ...", "Reject ...").  Drop "we can", "this patch", and
  "in order to fix this issue".  If a reviewer would ask why the fix sits
  *here* rather than in another helper — or why it does not revert `Fixes:` —
  answer that in half a sentence.

Follow with a blank line and the FreeBSD metadata trailers.

## Accuracy Traps

- **"Bypasses the check" vs. "the check is inadequate"**: If the input
  *satisfies* an existing check that is too weak or uses signed arithmetic
  (such as negative `int j < NM_BDG_MAXPORTS`), say so plainly; "bypasses"
  sends reviewers hunting for a code path that skips the check.
- **Name the exact variable, struct field, lock, or flag**: Never describe a
  bounds overrun or race without naming the counter, field, or lock involved.
- **Do not inherit trap or KASAN vocabulary uncritically**: `Fatal trap 12`
  with `fault virtual address = 0xb0` is a NULL pointer dereference at struct
  offset `0xb0`, not random memory corruption; `ASan: RedZonePartial` is a
  linear overrun into redzone bytes rather than a use-after-free.
- **State the consequence, not just the detector**: Give the concrete
  out-of-bounds access, NULL dereference, or leaked lock — except when an
  existing `KASSERT` or `WITNESS` assertion *is* the invariant check firing, in
  which case naming the broken invariant is sufficient.
- **Justify placement with the reason that actually holds**: Before claiming a
  broader caller check "also covers path X", verify that a narrower check would
  not already cover X.
- **Every number needs its mechanism**: State *why* an index turns negative or
  an offset hits `0xb0` whenever quoting the value.

## FreeBSD Trailers and Verifying `Fixes:`

Put **strictly one trailer per line**, tab-aligned per
`tools/tools/git/hooks/prepare-commit-msg` and
`.github/PULL_REQUEST_TEMPLATE/pull_request_template.md`, with
**`Differential Revision:` always as the very last line** when present:

```text
PR:		296291
Reported by:	External Reporter <reporter@example.com>
Reviewed by:	<committer>
Tested by:	<tester>
Fixes:		1a2b3c4d5e6f ("subsys: exact subject of regressing commit")
MFC after:	1 week
Signed-off-by: Your Name <you@example.com>
Differential Revision:	https://reviews.freebsd.org/D54321
```

Rules for each trailer:

- **`PR:`**: FreeBSD Bugzilla Problem Report number only (e.g., `PR:		296291`).
  **Never invent a PR number.**  If the Bugzilla PR from `freebsd-bug-report`
  has not been filed yet, omit `PR:` or place an explicit `PR:		TODO-pr-number`
  placeholder and call it out plainly at hand-off.  Whenever a numeric `PR:` is
  present (including after hand-editing a patch), verify it against the live
  Bugzilla REST API (`https://bugs.freebsd.org/bugzilla/rest/bug/<N>?include_fields=id,summary,status`)
  to catch mistyped or copied PR numbers before submission.
- **`Reported by:`**: Credits someone *else* (`Name <email>`, FreeBSD login, or
  an external system/bot when crediting someone other than the author).  **Omit
  `Reported by:` when the patch author found and filed the Bugzilla PR
  themselves** — do not repeat the author's own name in `Reported by:` and do
  not default to `Reported by: syzkaller` when the human author is already the
  PR reporter (`From:`, `PR:`, and `Signed-off-by:` already credit them).
- **`Reviewed by:` / `Tested by:` / `Approved by:`**: Include only after real
  reviewers, testers, or mentors/core/so have actually reviewed, tested, or
  approved the change — never pre-fill speculatively.
- **`Obtained from:`**: Cite the upstream project (OpenBSD, NetBSD, OpenZFS,
  etc.) when porting a fix.
- **`Fixes:`**: 12-character SHA and exact subject in `("...")`, verified in
  full git history.
- **`MFC after:`**: Planned soak window before merging from `main` to
  `stable/N`, using FreeBSD's accepted units (`day`, `days`, `week`, `weeks`,
  `month`, `months` — typically `1 week` or `2 weeks` for bug fixes).  Omit if
  the code exists only on `main` or if the commit targets `stable/N` directly.
- **`MFC with:`**: Only when the MFC must be cherry-picked together with
  another preceding commit `<sha12>`.
- **`Relnotes:`**: `yes` only for user-visible changes meriting release notes.
- **`Security:`**: Vulnerability identifier (e.g., `CVE-...` or `FreeBSD-SA-...`)
  when assigned by `secteam@`.
- **`Sponsored by:`**: Optional funding organization.
- **`Signed-off-by:`**: Certifies the Developer Certificate of Origin using a
  **single space** after the colon (`Signed-off-by: Name <email>`, **not** a
  tab — `.github/workflows/checklist.yml` checks for the literal substring
  `"Signed-off-by: "`) and the human author's real, contactable name and email
  address (never `users.noreply.github.com`).
- **`Pull Request:`**: Full GitHub PR URL
  (`https://github.com/freebsd/freebsd-src/pull/###`), populated when merging a
  GitHub PR; never invent a PR number.
- **`Differential Revision:`**: Full Phabricator URL
  (`https://reviews.freebsd.org/D###`), **strictly the last line** of the
  commit message; never invent a review ID.
- **AI assistance note**: FreeBSD's `CONTRIBUTING.md` (`## GitHub Pull
  Requests`) warns against generative-AI submissions and bans automated chatbot
  accounts, while FreeBSD's developer guidance centers on full human
  accountability and transparent disclosure (`Assisted-by:` appears in some
  `freebsd-src` commits, whereas some channels/reviewers disallow AI-generated
  code).  Confirm the target channel's current upstream policy with the human
  author before deciding whether to include an `Assisted-by:` trailer, and
  ensure the human author has independently verified and takes full
  responsibility for every line.

### How to Verify `Fixes:` in Git History

First check whether the local checkout is a **shallow clone** (release checkouts
in analysis workspaces are often grafted/shallow, where `git blame` stops at a
synthetic root commit!):

```bash
git -C "$TARGET_TREE" rev-parse --is-shallow-repository
```

If `true`, fetch full history (or inspect the full `main` mirror) before
looking up `Fixes:` — **never cite a grafted/shallow boundary commit as
`Fixes:`**.

On full git history, find where the missing check never existed or where a
guarantee was removed, not merely who touched the line last in `git blame`:

```bash
git -C "$TARGET_TREE" show <sha>^:<path> | sed -n '/<func>/,/^}/p'
git -C "$TARGET_TREE" log --oneline <sha>..HEAD -- <path>
git -C "$TARGET_TREE" log --diff-filter=A --follow --oneline -- <path>
git -C "$TARGET_TREE" tag --contains <sha> | head -n 5
```

Confirm all three conditions before writing `Fixes:`:

- The defect is present at `<sha>` (for a regression, the guarantee existed at
  `<sha>^` and `<sha>` removed it).
- No commit between `<sha>` and `HEAD` added and re-broke the check in between.
- The failing path and lock/assertion preconditions were already reachable at
  `<sha>`.

Watch for two `Fixes:` traps:

- **A nearby fix on the same file is not automatically your `Fixes:`**: Read
  its commit message to ensure it did not fix a different invariant or the
  opposite direction.
- **For a race or lock-ordering bug**, check both where the unlocked reader was
  introduced and where the writer's early publication or lock order originated.

## Mechanics Enforced by `checkstyle9.pl` and FreeBSD CI

- **Run `tools/build/checkstyle9.pl` from inside `$TARGET_TREE`**:
  ```bash
  (cd "$TARGET_TREE" && perl tools/build/checkstyle9.pl --patch "$PATCH_FILE")
  (cd "$TARGET_TREE" && perl tools/build/checkstyle9.pl --branch "${BASE_SHA}..HEAD")
  ```
  `checkstyle9.pl` checks FreeBSD `style(9)` rules such as parentheses around
  `return (...)`, hard-tab indentation, 80-column line limits, and trailing
  whitespace.  Because `checkstyle9.pl` is marked experimental, treat genuine
  `style(9)` errors as mandatory to fix and explain any intentional exception
  matching an existing file's non-`style(9)` convention.
- **GitHub CI checklist (`.github/workflows/checklist.yml`)**: For non-`@freebsd.org`
  authors, CI verifies that every commit includes exact `Signed-off-by: `
  capitalization and spacing, that the commit author email matches
  `Signed-off-by:`, and that the author email does not contain `noreply`.
- **Whitespace check**: Run `git -C "$TARGET_TREE" diff --check "${BASE_SHA}..HEAD"`
  and eliminate all trailing whitespace and trailing blank lines at EOF.
- **Commit log line width**: Hard-wrap prose and tab-expanded code excerpts at
  **<=72 columns** (trailers are exempt and must never be folded across lines).
- **Cite commits in prose as `commit <sha12> ("subject")`**: Never leave a
  bare uncontextualized SHA in prose.
- **Dry-run `checkstyle9.pl` before committing**:
  ```bash
  (cd "$TARGET_TREE" && git diff | perl tools/build/checkstyle9.pl --patch -)
  ```

## Versioning and Submission Rules

- **Local patch revisions**: Export the **first public submission** without
  `-v` so `Subject:` reads `[PATCH] <subject>`, saving it as
  `<issue-dir>/v1-0001-<subject>.patch` — even if internal local drafts were
  iterated before submission.  Use `-v N` (`v2`, `v3`, ...) only for
  subsequent revisions that supersede a patch already submitted publicly,
  keeping older local files intact.
- **Post-export and post-edit verification**: After exporting (or hand-editing
  trailers/prose in) a `.patch` file, run `git mailinfo /dev/null /dev/null <
  "$PATCH_FILE"`, `tools/build/checkstyle9.pl --patch "$PATCH_FILE"`,
  `git apply --check "$PATCH_FILE"` on clean `main` (plus `releng/*` /
  `stable/*` when `MFC after:` is present) to guarantee `git am` applies it
  cleanly, and query the Bugzilla REST API for any `PR: <N>` trailer to verify
  its `summary` matches this bug (state explicitly if offline).
- **Phabricator (`reviews.freebsd.org`)**: Keep the commit subject identical
  when updating (`git commit --amend && git arc update -m "<what changed>"
  HEAD`) so `git arc` updates the existing `D###` instead of creating a
  duplicate.  When uploading manually in the web UI, generate full context with
  `git diff -U999999 "${BASE_SHA}..HEAD"`.
- **GitHub PR (`freebsd/freebsd-src`)**: Keep each logical change in its own
  clean commit, squash review fixups into the commit they fix, and update by
  rebasing and force-pushing rather than adding merge commits.
- **Bugzilla `[patch]` attachment**: Upload the revised
  `vN-0001-<subject>.patch` as `text/plain`, tick the **`[patch]`** checkbox,
  and mark the previous patch attachment obsolete.  Verify that active
  subsystem committers are on the PR's `CC` list and that `patch` is added to
  `Keywords`; if a root-cause comment is already posted on the PR, skip adding
  a redundant long comment (an optional 1–2 line verification note is enough).
- **One channel only**: Submit the patch through only one of Phabricator,
  GitHub PR, or Bugzilla unless a FreeBSD committer explicitly asks you to
  mirror it elsewhere.

## Worked Example

Below is a complete FreeBSD commit message following the logical order with
plain prose, <=5 lines per paragraph, and <=72-column wrapping (in the actual
commit log, only the code excerpt is tab-indented; `PR:` and `Fixes:` below are
illustrative):

```text
netmap: serialize netmap_kqfilter with registration

Userspace can register kqueue(2) filters on a /dev/netmap descriptor
while another thread registers the descriptor's rings via NIOCREGIF.
netmap_kqfilter() checks priv->np_na without holding NMG_LOCK(),
assuming the per-direction selinfo pointers are already populated:

	na = priv->np_na;
	if (na == NULL) {
		nm_prerr("no netmap adapter for this file descriptor");
		return 1;
	}
	si = priv->np_si[(ev == EVFILT_WRITE) ? NR_TX : NR_RX];

Under NMG_LOCK(), netmap_do_regif() sets priv->np_na at the start of
registration and publishes priv->np_nifp before netmap_ioctl() fills
in priv->np_si[].  A concurrent netmap_kqfilter() can observe a
non-NULL priv->np_na while priv->np_si[NR_RX] or priv->np_si[NR_TX]
is still NULL.

It then acquires NMG_LOCK() and increments si->kqueue_users at offset
0xb0 of a NULL pointer, causing a supervisor write page fault panic
under SMP >= 2 for any caller able to open /dev/netmap.

Acquire NMG_LOCK() in netmap_kqfilter() before checking priv->np_nifp
and priv->np_si[], rejecting unregistered descriptors cleanly.
Populate priv->np_si[] inside netmap_do_regif() before publishing
priv->np_nifp and clear it in netmap_do_unregif() so lock-free readers
cannot see stale or NULL pointers either.

PR:		296291
Fixes:		1a2b3c4d5e6f ("netmap: add kqueue support")
MFC after:	1 week
Signed-off-by: Your Name <you@example.com>
```
