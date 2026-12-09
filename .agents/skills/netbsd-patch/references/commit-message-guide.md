# NetBSD Kernel Commit Message Guide

## Purpose

The diff proves the fix; the commit message has to prove the *bug*.  A NetBSD
developer or releng pullup reviewer who has never seen the reproducer must be
able to read the commit message alone and answer: what assumption did the code
make, what broke it, and why is the fix placed where it is.

One more question belongs to the developer landing the fix and requesting
pullups to `netbsd-11`, `netbsd-10`, or `netbsd-9`: what does this bug actually
do to a NetBSD user, and how is it reached?  State the concrete user-visible
effect and trigger conditions directly; leave bug tracking to `PR kern/<num>`
and release backporting to `Needs pullup to ...` rather than adding fuzzer or
backport sales pitches in prose.

## Write It Plain and Short

The failure mode of a first draft is not vagueness — it is length and jargon.
Aim for a **distilled ~20–35 lines of body**, written in **plain, everyday
English** so a NetBSD developer who has never opened this driver or subsystem
understands it on first read:

- **Use plain words and concrete action verbs**: Prefer simple actions
  ("unlocks the socket mutex before calling into the peer teardown path",
  "accepts a negative count from userspace before sizing the kernel array")
  over subsystem noun-stacks and nested struct-hierarchy dumps.  Explain any
  required NetBSD term (`IPL_VM` spin mutex, `pserialize(9)`, `psref(9)`,
  `fstrans(9)`, `vcache`, `pool_cache(9)`) in half a plain clause where it
  first appears.
- **Cap every prose paragraph at five wrapped lines**: Keep **every prose
  paragraph to at most five lines** hard-wrapped at **<=72 columns**.  When a
  multi-step mechanism or impact summary needs more room, split it into two
  short <=5-line paragraphs at a natural logical boundary instead of writing a
  wall of text.
- **Keep one idea per sentence and cut filler**: Apply two tests to every
  sentence before keeping it:
  - **Does deleting it weaken the proof that the bug or fix is real?**  If not,
    delete it.
  - **Would a NetBSD developer outside this subsystem have to look something up
    to parse it?**  If yes, rewrite it in plain words or cut the sentence.

Trim these recurring items out of drafts:

- **The reproducer's itinerary**: Which syscall sequence, temp file path, or
  intermediate `errno` appeared along the way.  Keep the *mechanism*, drop the
  trip.
- **Fuzzer provenance and pullup pitches**: Drop "Found by our syzkaller
  run...", "reproducer attached, not seen in production", and "This should be
  pulled up to netbsd-10 because...".  `PR kern/<number>`, the pullup line, and
  the stated user-visible impact speak for themselves.
- **Waypoint function names**: `syscall()` -> `sys___syscall()` ->
  `sys_ioctl()` is navigation, not evidence.  Name only the functions that make
  or break the assumption.
- **Quoted DDB stack dumps**: `PR kern/<number>` already holds the full crash
  report and console log.
- **Second-order downstream damage** ("and later unmount also leaks...") unless
  the fix's placement depends on it.
- **Unanchored numbers**: Include a number when it carries the mechanism
  (`offset 0x48` on a NULL pointer, or a 32-bit multiplication wrapping past
  `UINT32_MAX`), otherwise leave it out.

## Logical Order

Cover these parts in order, using two spaces after full stops, wrapping every
body line at **<=72 columns** (after 8-column tab expansion), and keeping
**every prose paragraph to at most five wrapped lines**:

- **Subject**: `<subsys>: <imperative phrase>` (NetBSD commonly uses manpage
  section prefixes such as `wg(4):`, `virtio(4):`, `ffs:`, `uvm:`, `kern:`),
  ~50 characters preferred (strictly under 72 characters so `git log --oneline`
  stays clean), no trailing period.  Name the change rather than the symptom
  (`wg(4): reject excess allowed IP ranges on peer add`, not `wg(4): fix
  panic`).  Keep the subject **byte-identical across revisions**.
- **The assumption and verbatim excerpt**: Open with what the subsystem is
  trying to accomplish in plain terms, state what the code takes for granted,
  and quote the short **verbatim code excerpt** (1–4 lines, indented with tabs
  so 8-column expansion stays <=72 columns) that relies on that assumption.
- **Why the assumption does not hold**: For unvalidated input, name the
  userspace, ioctl, sysctl, packet, or on-disk field and the helper that
  consumes it before validating.  For a race or lock bug, name the missing
  lock, wrong IPL, or early publication.  For a regression, cite `commit
  <sha12> ("subject")` (or CVS revision).  State the two or three code facts
  that produce the invalid state and the concrete consequence.
- **Impact and reach**: Cover two points concisely without meta-commentary:
  - **Effect**: What happens to a running NetBSD machine (kernel panic,
    `KASSERT` failure, `LOCKDEBUG` lock error, supervisor page fault,
    out-of-bounds access, use-after-free), plus whether it fires on stock
    `GENERIC` (remember NetBSD `GENERIC` enables `options DIAGNOSTIC`, so
    `KASSERT()` fires on stock `GENERIC`!) or requires non-default `DEBUG` /
    `LOCKDEBUG` / `KASAN` / `KCSAN` / `KMSAN` / `KUBSAN`.  Clarify any
    misleading sanitizer or trap label in one sentence.
  - **Reach**: What privilege, device access, configuration, or concurrency
    triggers the bug (unprivileged syscall, root access to `vndconfig` +
    `mount` of a crafted disk image, `/dev/vhci`, compat layer, or `SMP >= 2`
    race).
- **The fix in imperative mood**: One or two imperative sentences ("Validate
  ...", "Acquire ...", "Reject ...").  Drop "we can", "this patch", and "in
  order to fix this issue".  If a reviewer would ask why the fix sits *here*
  rather than in another helper, answer that in half a sentence.

Follow with a blank line and the NetBSD PR / pullup metadata lines.

## Accuracy Traps

- **"Bypasses the check" vs. "the check is inadequate"**: If the input
  *satisfies* an existing check that is too weak or uses signed arithmetic, say
  so plainly; "bypasses" sends reviewers hunting for a code path that skips the
  check.
- **Name the exact variable, struct field, lock/IPL, or flag**: Never describe
  a bounds overrun, lock violation, or race without naming the counter, field,
  or lock involved.
- **Do not inherit trap or KASAN vocabulary uncritically**: `fatal page fault
  in supervisor mode` with `cr2 0x48` is a NULL pointer dereference at struct
  offset `0x48`, not random memory corruption; `ASan: Unauthorized Access`
  inside `kasan_shadow_check` may be a linear slab overrun rather than a
  use-after-free.
- **State the consequence, not just the detector**: Give the concrete
  out-of-bounds access, NULL dereference, or double-unlock — except when an
  existing `KASSERT` or `LOCKDEBUG` assertion *is* the invariant check firing,
  in which case naming the broken invariant is sufficient.
- **Justify placement with the reason that actually holds**: Before claiming a
  broader caller check "also covers path X", verify that a narrower check would
  not already cover X.
- **Every number needs its mechanism**: State *why* an index turns negative or
  an offset hits `0x48` whenever quoting the value.

## NetBSD PR References, Pullup Notes, and Regressing-Commit Verification

NetBSD's canonical source repository is CVS (mirrored to GitHub `NetBSD/src`),
so NetBSD commit messages use concise PR and pullup annotations rather than
Linux/FreeBSD trailer blocks:

```text
PR kern/60349: experimental wg(4) leaks memory on ioctl
Needs pullup to netbsd-11, netbsd-10.
```

Rules for each annotation:

- **`PR <category>/<number>: <PR synopsis>`** (or `Fixes PR kern/<number>.`):
  NetBSD's CVS commit hook parses `PR <category>/<number>` and automatically
  appends the commit to the GNATS PR audit trail.  **Never invent a PR
  number.**  If the GNATS PR from `netbsd-bug-report` has not been filed yet,
  use an explicit `PR kern/TODO-pr-number` placeholder and call it out plainly
  at hand-off.
- **Pullup note (`Needs pullup to netbsd-11, netbsd-10.` or `XXX pullup-10`)**:
  Indicate active supported release branches (`netbsd-11`, `netbsd-10`,
  `netbsd-9`) affected by the bug when fixing `trunk`.  Omit for `-current`-only
  code or direct release-branch backports.
- **Review attribution (`ok <login>@` or `Reviewed by <login>@`)**: Include
  only after a real NetBSD developer has reviewed the change — never pre-fill
  speculatively.
- **External origin (`From FreeBSD` / `From OpenBSD` / upstream reference)**:
  Cite upstream explicitly when porting a fix.
- **NetBSD Tainted-Code / LLM Policy (`commit-guidelines.html`)**: NetBSD
  Commit Guidelines presume LLM-generated code to be tainted and prohibit
  committing it without prior written approval from NetBSD Core.  Any patch
  submitted upstream to NetBSD must be authored and understood in full by the
  human contributor (or explicitly approved in writing by Core).

### How to Verify a Cited Regressing Commit in Git History

First check whether the local checkout is a **shallow clone** (where `git
blame` stops at a synthetic root commit):

```bash
git -C "$TARGET_TREE" rev-parse --is-shallow-repository
```

If `true`, fetch full history (or inspect the full `trunk` mirror) before
citing any regressing commit — **never cite a grafted/shallow boundary commit**.

On full git history, verify where the defect actually originated rather than
who last reformatted the line:

```bash
git -C "$TARGET_TREE" show <sha>^:<path> | sed -n '/<func>/,/^}/p'
git -C "$TARGET_TREE" log --oneline <sha>..HEAD -- <path>
git -C "$TARGET_TREE" log --diff-filter=A --follow --oneline -- <path>
```

Confirm all three conditions before citing a regressing commit in prose:

- The defect is present at `<sha>` (for a regression, the guarantee existed at
  `<sha>^` and `<sha>` removed it).
- No commit between `<sha>` and `HEAD` added and re-broke the check in between.
- The failing path and preconditions were already reachable at `<sha>`.

## Mechanics Enforced by NetBSD KNF (`share/misc/style`) and Patch Tools

- **NetBSD KNF (`share/misc/style`) key checks**:
  - 8-column hard tabs for indentation; 4-space continuation indentation; <=80
    columns per line.
  - **No parentheses around `return` values**: `return EINVAL;` or `return
    SET_ERROR(EINVAL);` (not `return (EINVAL);`).
  - Use `SET_ERROR(errno)` from `<sys/sdt.h>` when originating an error code in
    kernel files that use it; do not wrap error checks or propagated variables.
  - Parenthesize `sizeof(*var)` with no space before `(`; prefer `sizeof(*var)`
    over `sizeof(type)`.
  - Compare pointers explicitly against `NULL`; use C99 `uintN_t`; C-style
    `/* ... */` comments only (no `//`); function return type on preceding line
    with `{` in column 1; leave `$NetBSD$` `__KERNEL_RCSID` lines untouched.
- **Whitespace, mailinfo, and apply checks**:
  ```bash
  git -C "$TARGET_TREE" diff --check "${BASE_SHA}..HEAD"
  git mailinfo /dev/null /dev/null < "$PATCH_FILE"
  git -C "$CLEAN_TRUNK_TREE" apply --check "$PATCH_FILE"
  ```
- **Commit log line width**: Hard-wrap prose and tab-expanded code excerpts at
  **<=72 columns**.
- **Cite commits in prose as `commit <sha12> ("subject")`** (or CVS file
  revision `sys/.../file.c rev X.Y`): Never leave a bare uncontextualized SHA
  in prose.

## Versioning and Submission Rules

- **Local patch revisions**: Export the **first public submission** without
  `-v` so `Subject:` reads `[PATCH] <subject>`, saving it as
  `<issue-dir>/v1-0001-<subject>.patch` — even if internal local drafts were
  iterated before submission.  Use `-v N` (`v2`, `v3`, ...) only for subsequent
  revisions superseding an already-submitted public patch, keeping older local
  files intact.
- **Post-export and post-edit verification**: After exporting (or hand-editing
  prose in) a `.patch` file, run `git mailinfo /dev/null /dev/null <
  "$PATCH_FILE"` and `git apply --check "$PATCH_FILE"` on clean `trunk` (plus
  `netbsd-11` / `netbsd-10` when pullup is noted) to guarantee clean
  application.
- **GNATS follow-up (`gnats-bugs@NetBSD.org`)**: Reply with `Subject: Re:
  kern/<number>: <original PR synopsis>` so GNATS appends the message to the PR
  audit trail.  Preserve literal tabs (`^I` in `cat -A`) in any inline unified
  diff or attach the patch cleanly as `text/plain`.
- **Mailing lists (`tech-kern@NetBSD.org` / `tech-net@NetBSD.org`)**: Send
  plain-text mail referencing `PR kern/<number>`, wrapping prose at <=72
  columns and keeping diffs tab-preserved.
- **Never submit GitHub PRs on `NetBSD/src`**: `https://github.com/NetBSD/src`
  is a read-only mirror of CVS and pull requests there are not monitored or
  merged.

## Worked Example

Below is a complete NetBSD commit message following the logical order with
plain prose, <=5 lines per paragraph, and <=72-column wrapping (in the actual
commit log, only the code excerpt is tab-indented; the PR number below is
illustrative):

```text
shm: validate segment size before releasing lock in shm_delete_mapping

When a process detaches or fails to map a System V shared memory
segment, shm_delete_mapping() tears down the per-process mapping entry
and decrements the segment's attachment count.  It assumes the caller
already validated the mapping descriptor before indexing the segment
table:

	shmseg = &shmsegs[SHMID_TO_IX(shmmap_s->shmid)];
	if (shmseg->shm_perm.mode & SHMSEG_ALLOCATED)
		shmseg->shm_nattch--;

In the error path of sys_shmat(), a failed uvm_map() leaves the newly
allocated shmmap_s entry with an uninitialized shmid outside
[0, shm_nused).  When shm_delete_mapping() indexes shmsegs[] with that
out-of-range slot index, it reads past the end of the kernel segment
array.

On KASAN kernels this triggers an ASan Unauthorized Access panic during
sys_shmat() failure, and on stock GENERIC kernels an unprivileged local
user can read or corrupt adjacent kernel heap memory via a failing
shmat(2) call.

Initialize shmmap_s->shmid before calling uvm_map() and remove the
entry directly on uvm_map() failure instead of invoking
shm_delete_mapping() on an unattached descriptor.

PR kern/60123: sys_shmat error path reads past shmsegs array
Needs pullup to netbsd-11, netbsd-10.
```
