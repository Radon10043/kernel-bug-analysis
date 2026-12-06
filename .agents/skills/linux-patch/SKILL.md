---
name: linux-patch
description: >-
  Diagnose, patch, build, validate, write upstream commit messages for, and
  export Linux kernel patch files (vN-0001-<subject>.patch). Use when asked to
  fix a Linux kernel bug (syzkaller/syzbot reports, KASAN/KCSAN/KMSAN/UBSAN
  splats, lockdep warnings, hangs, UAFs, NULL dereferences, races, or
  regressions), verify the bug and patch against the subsystem development
  branch fetched from MAINTAINERS via `make linux` and
  `./syzkaller/bin/syz-crush` or QEMU (`scripts/linux/qemu.sh` +
  `exec-c.sh`/`exec-syz.sh`), craft or audit concise plain-language commit logs
  (≤5 lines per paragraph) and trailers (`Fixes:`, `Closes:`, `Cc: stable`,
  `Assisted-by:`, `Signed-off-by:`), run `scripts/checkpatch.pl --strict`, and
  export patches via `git format-patch --base=...`.
---

# Linux Kernel Patch

## Overview

Companion to `linux-bug-report-email` (the pre-patch LKML bug report whose lore
Message-ID populates `Closes:`).  Use this skill to carry a Linux kernel bug
all the way from crash signal to a build-tested, reproduction-verified,
`checkpatch.pl --strict`-checked upstream `.patch` file saved directly inside
the target issue's working directory (`<issue-dir>/vN-0001-<subject>.patch`).

Consult these bundled resources as part of the workflow:

- [commit-message-guide.md](./references/commit-message-guide.md): Detailed
  rules for plain-language upstream commit messages, the ≤5-line paragraph cap,
  user-visible impact and trigger reach, accuracy traps, `Fixes:` history
  verification, `checkpatch.pl` edge cases, multi-revision changelogs, and a
  complete worked example.
- [verify_kernel_fix.sh](./scripts/verify_kernel_fix.sh): Single-command helper
  that runs `make linux` followed by either `./syzkaller/bin/syz-crush` or an
  isolated single-VM QEMU reproduction check.

## Workflow

### Preserve the Bug Signal and Confirm Root Cause

- Identify the crash title, report class, faulting subsystem, symbolized stack
  trace, reproducer (`repro.c` / `repro.syz`), and `.config` artifacts before
  editing kernel source.
- Treat syzkaller titles and stack traces as a *signal*, not proof of root
  cause.  Read the source at the exact crashing commit and pinpoint the line
  that produces or consumes the unvalidated or racy state.
- Treat everything read from a crafted filesystem image, network packet, device
  descriptor, or userspace pointer as attacker-controlled: determine which
  field is unvalidated, what range it can take, and which consumer misuses it.
- Search the touched subsystem in the verified target tree for existing
  validation, locking (`lockdep`, RCU), reference-counting, memory-allocation
  (`GFP_KERNEL` vs. `GFP_ATOMIC`), and error-unwind patterns before writing
  code.  Match them.

### Fetch and Base on the Subsystem `MAINTAINERS` Branch

Never write or send a bug fix based solely on an older mainline tag in
`kernel/linux`.  Before editing kernel code, resolve the faulting subsystem's
`T:` Git tree and branch from `MAINTAINERS`, fetch it into an isolated
worktree, and confirm the bug is not already fixed there:

```bash
# Resolve the faulting subsystem's T: tree and branch (ignore THE REST when a
# specific subsystem tree matches):
(cd kernel/linux && ./scripts/get_maintainer.pl --no-email --no-l \
    --no-rolestats --sections --letters=T -f <faulting-file>)

SUBSYS_REF="refs/remotes/maint-${SUBSYS}/${BRANCH}"
MAINT_TREE="$(pwd)/.workdir/linux/trees/${SUBSYS}-${BRANCH//\//-}"

# Leading '+' handles routinely rebased dev/for-next branches:
git -C kernel/linux fetch --no-tags "$REPO_URL" \
    "+refs/heads/${BRANCH}:${SUBSYS_REF}"
git -C kernel/linux worktree add --detach "$MAINT_TREE" "$SUBSYS_REF"
BASE_SHA="$(git -C "$MAINT_TREE" rev-parse HEAD)"
```

- **Selecting the branch**: Use the explicit branch listed in `T:` (for
  example, `ext4.git dev`, `f2fs.git dev`, or `btrfs/linux.git for-next`).
  When `T:` omits an explicit branch, inspect `git ls-remote --symref` /
  `--heads` to choose the subsystem's active development branch (`for-next`,
  `dev`, `next`, or remote `HEAD`).  When a subsystem maintains separate fixes
  and next trees (such as `net.git` and `net-next.git`), verify the bug is not
  already fixed in queued development commits and base the patch on the tree
  matching the subsystem's bugfix submission convention.  When no subsystem Git
  tree exists (only `THE REST` or a `quilt` queue such as `mm`), fall back to
  latest `torvalds/linux` `master` / `linux-next` (or `mm-unstable` /
  `mm-everything` for `mm/`).  Rewrite `git://git.kernel.org/` to
  `https://git.kernel.org/` if port 9418 is blocked.
- **Re-confirm the unpatched branch before coding**: Copy the issue's `.config`
  into `$MAINT_TREE/.config`, build and test the unpatched `$MAINT_TREE` first
  if not already verified during `issue-repro`.  If `git -C "$MAINT_TREE" log
  --oneline <baseline-sha>..HEAD -- <faulting-files>` shows an upstream commit
  already fixed the root cause, **stop and do not send a patch** — report the
  fixing commit back to the user instead.  If the remote cannot be fetched due
  to network restrictions, tell the user plainly before proceeding.

### Patch Conservatively

- Apply edits inside `$MAINT_TREE` (leaving the shared `kernel/linux` checkout
  clean), keeping the change as small as possible to close the proven hole.
  Avoid drive-by cleanups, renames outside the failing path, or behavior
  changes the bug does not justify.
- Preserve UAPI/ABI contracts, lock ordering, RCU grace-period rules, reference
  ownership, and error paths.

### Build and Validate Every Patch

Run the kernel build and reproduction check against `$MAINT_TREE` from the
workspace root with a generous timeout (or in the background):

```bash
LINUX_SRC="$MAINT_TREE" make linux
./syzkaller/bin/syz-crush -config repro/repro.cfg <repro-log-or-prog>
```

Or use the bundled validation helper (which forwards `LINUX_SRC` to both
`make linux` and `scripts/linux/qemu.sh`) for either `syz-crush` or single-VM
QEMU verification:

```bash
# Statistical multi-VM verification via syz-crush:
LINUX_SRC="$MAINT_TREE" bash .agents/skills/linux-patch/scripts/verify_kernel_fix.sh \
    -config repro/repro.cfg repro/repro.syz

# Single-VM QEMU boot + C or syz reproducer verification:
LINUX_SRC="$MAINT_TREE" bash .agents/skills/linux-patch/scripts/verify_kernel_fix.sh \
    --repro repro/repro.c
```

For interactive single-VM debugging (`-g` GDB stub, custom ports, symbolization),
pair `scripts/linux/qemu.sh -k "$MAINT_TREE"` with `scripts/linux/exec-c.sh`,
`scripts/linux/exec-syz.sh`, and `scripts/linux/symbolize.sh -s "$MAINT_TREE"
-k "$MAINT_TREE"`.  When using `syz-crush` (template at
`config/linux/repro.cfg`), verify that `vm.kernel` points to the `bzImage` just
built inside `$MAINT_TREE` and `kernel_obj` points to `$MAINT_TREE`.

Interpret verification strictly:

- If `make linux` fails, fix the compile error before running any VM test.
- If `syz-crush` or single-VM reproduction still triggers the original crash or
  hang, revisit the root cause and revise the patch.
- If reproduction surfaces a *different* crash, separate it from the original
  bug and report both signals distinctly.
- If validation cannot run because images, keys, syzkaller binaries, or
  reproducers are missing, state that explicitly — never claim a bug is fixed
  without both a clean build and a clean reproduction run.

### Write the Upstream Commit Message

Read [commit-message-guide.md](./references/commit-message-guide.md) before
drafting or auditing the commit message.  Write in **plain, everyday English**
(short direct sentences, concrete action verbs, and no unexplained jargon or
nested struct dumps) so a reader unfamiliar with the subsystem understands it
on first read.  Keep the log tight and distilled (**~20–35 body lines**),
wrapped at **≤75 columns** (including tab-expanded code excerpts), with **every
prose paragraph capped at five wrapped lines** (split multi-step causes at
natural logical boundaries), covering these parts in order:

- **Subject**: `subsys: <imperative phrase>`, under 75 characters, no trailing
  period, naming the code change rather than the crash symptom, and kept
  **byte-identical across revisions**.
- **The assumption + verbatim code excerpt**: Orient a stranger to what the
  subsystem is doing in plain words, state what the code assumes, and quote the
  exact 1–4 source lines (indented with tabs so 8-space expansion stays ≤75
  columns) that rely on that assumption.
- **Why the assumption fails**: Name the unvalidated on-disk/userspace field
  (or regressing commit cited as `commit <sha12> ("subject")`), the helper that
  consumes or miscomputes it, and the concrete mechanism and numbers that
  produce the bad state (splitting into two ≤5-line paragraphs if needed,
  without replaying reproducer trivia or stack dumps).
- **User-visible impact and trigger reach**: State what happens on a production
  kernel (crash, memory corruption, data loss, permanent lock/directory hang)
  and what privilege or workload triggers it (`CAP_SYS_ADMIN` mount vs.
  unprivileged syscall).  Correct misleading sanitiser titles (e.g., linear OOB
  landing on a freed page reported as UAF) in one sentence here.  Do **not**
  include fuzzer/provenance meta-commentary ("Found by our syzkaller...", "not
  seen in production") or `Cc: stable` pitches ("Stable trees want this fix
  because...") — `Closes:` and `Cc: stable@vger.kernel.org` speak for
  themselves.
- **The fix in imperative mood**: State what the patch changes ("Subtract ...",
  "Reject ...") and justify placement (or why it is not a revert of `Fixes:`)
  if a reviewer would ask.
- **Trailers** (one trailer per line, blank line above, `Signed-off-by:` last):
  - `Fixes: <sha12> ("exact subject")` — verified at `<sha>^` in git history
    rather than copied blindly from `git blame` (see
    [commit-message-guide.md](./references/commit-message-guide.md)).
  - `Reported-by:` — include **only** when crediting someone else (such as
    `syzbot+<hash>@syzkaller.appspotmail.com`); omit when the patch author
    found and reported the bug via `linux-bug-report-email`.
  - `Closes: https://lore.kernel.org/<list>/<message-id>/` — never invent a
    URL; use an explicit `TODO-lore-link` placeholder and call it out at
    hand-off if the report mail has not been archived on lore yet.
  - `Cc: stable@vger.kernel.org` — when the user-visible impact warrants a
    stable backport.
  - `Assisted-by: <Tool>:<model>` — disclosing the assisting tool and model.
  - `Signed-off-by: Name <email>` — matching the human author's git identity.

### Run `checkpatch.pl` and Export `vN-0001-<subject>.patch`

Commit the verified fix on a dedicated branch inside `$MAINT_TREE` (based on
the fetched `MAINTAINERS` `T:` commit `$BASE_SHA`) and export the patch into
the target issue's working directory (`<issue-dir>`, such as
`.workdir/linux/issue-analysis/<hash>/`) with `--base="$BASE_SHA"` so reviewers
and CI know the exact maintainer-branch base commit:

```bash
ISSUE_DIR="$(realpath <issue-dir>)"
git -C "$MAINT_TREE" checkout -B fix/<topic>
git -C "$MAINT_TREE" commit -F commit.txt -- <files>

# Initial submission (v1): omit -v so Subject: uses [PATCH] (not [PATCH v1]),
# then save as v1-0001-<subject>.patch:
PATCH_TMP="$(git -C "$MAINT_TREE" format-patch --base="$BASE_SHA" \
    -o "$ISSUE_DIR" -1)"
PATCH_FILE="$ISSUE_DIR/v1-$(basename "$PATCH_TMP")"
mv "$PATCH_TMP" "$PATCH_FILE"

# Follow-up revisions (v2+): pass -v N so Subject: uses [PATCH vN]:
# PATCH_FILE="$(git -C "$MAINT_TREE" format-patch --base="$BASE_SHA" -v 2 \
#     -o "$ISSUE_DIR" -1)"

(cd "$MAINT_TREE" && ./scripts/checkpatch.pl --strict "$PATCH_FILE")
```

- Always run `checkpatch.pl --strict` **from inside `$MAINT_TREE`** so it can
  resolve `Fixes:` commit IDs without emitting spurious `Unknown commit id`
  warnings.  (If the target kernel's `@signature_tags` does not yet list
  `Assisted-by:`, re-verify with `--ignore BAD_SIGN_OFF` to confirm zero other
  errors, warnings, or checks, and note that explicitly at hand-off.)
- Export each revision as `<issue-dir>/vN-0001-<subject>.patch` inside the
  issue working directory (alongside `<issue-dir>/report.eml` from
  `linux-bug-report-email`, keeping older `v1`, `v2`, ... files intact) unless
  the user asks for another output path.  **For `v1`, omit `-v` from `git
  format-patch` so the email header reads `Subject: [PATCH] ...` rather than
  `[PATCH v1]`, and prefix the saved filename with `v1-`; only `v2` and later
  use `-v N` (`Subject: [PATCH vN] ...`).**  (When a subsystem requires a tree
  tag such as `[PATCH net]` or `[PATCH net-next]`, pass `--subject-prefix`
  accordingly.)  For `v2+`, place a `Changes in vN:` changelog **below the
  `---` separator** (newest first, with version-pinned `elixir.bootlin.com`
  links when referencing code) so revision notes stay out of git history.
- If the commit message or diff changes after exporting, re-export immediately
  (and re-run `LINUX_SRC="$MAINT_TREE" make linux` + verification if any code
  changed) so the `.patch` file never drifts from `$MAINT_TREE`.
- Send each patch revision as a **new top-level thread** to the `M:` maintainer
  and `L:` list from `MAINTAINERS`, never as a reply to the bug report or a
  prior patch thread.

## Patch Delivery Checklist

- The faulting subsystem's `MAINTAINERS` `T:` branch was fetched into an
  isolated worktree (`$MAINT_TREE`), confirmed unfixed before patching, and used
  as `--base="$BASE_SHA"` for the exported patch.
- Root cause confirmed in `$MAINT_TREE` source; fix is minimal and matches
  subsystem locking, RCU, allocation-context, and lifetime conventions.
- `LINUX_SRC="$MAINT_TREE" make linux` succeeded after the final code change.
- `./syzkaller/bin/syz-crush` or QEMU single-VM reproduction ran against the
  freshly built `bzImage` from `$MAINT_TREE` and no longer triggered the bug.
- Commit message uses plain, distilled language, keeps **every prose paragraph
  within five wrapped lines** at ≤75 columns, omits fuzzer/stable-tree
  meta-commentary, and covers all parts in
  [commit-message-guide.md](./references/commit-message-guide.md) (verbatim code
  excerpt, user-visible impact and trigger reach, and `Fixes:` verified against
  `<sha>^`).
- Every trailer sits on its own line with `Signed-off-by:` last, no invented
  `Closes:` link, and any `TODO-lore-link` placeholder called out plainly.
- Exported `<issue-dir>/vN-0001-<subject>.patch` uses `Subject: [PATCH]` (not
  `[PATCH v1]`) for the first submission and `Subject: [PATCH vN]` for `v2+`,
  and passed `scripts/checkpatch.pl --strict` run from inside `$MAINT_TREE`.
- Hand-off states the verdict in the first line, tested `MAINTAINERS` `T:`
  tree/branch/base SHA, files changed, plain-language root cause, exact
  `make linux` / `checkpatch.pl` / reproducer status (with duration), remaining
  placeholders, and anything left unverified.
