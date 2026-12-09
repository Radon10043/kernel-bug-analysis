---
name: freebsd-patch
description: >-
  Diagnose, patch, cross-build, install into a FreeBSD QCOW2 overlay, validate,
  write upstream FreeBSD commit messages for, style-check with
  tools/build/checkstyle9.pl, and export FreeBSD kernel patch files
  (vN-0001-<subject>.patch) for Bugzilla, Phabricator (reviews.freebsd.org /
  git arc), or GitHub pull requests (freebsd/freebsd-src).  Use when asked to
  fix a FreeBSD kernel bug (syzkaller reports, panics, Fatal trap faults,
  KASSERT/INVARIANTS failures, KASAN/WITNESS/DIAGNOSTIC reports, UAFs, NULL
  dereferences, races, or regressions), verify the bug is still unfixed on
  upstream FreeBSD main (-CURRENT) and check vendor upstreams first, build and
  validate with `make freebsd`, `make freebsd-install`, and
  `./syzkaller/bin/syz-crush` or QEMU (`scripts/freebsd/qemu.sh` +
  `exec-c.sh`/`exec-syz.sh`), craft or audit concise plain-language FreeBSD
  commit logs (<=5 lines per paragraph, <=72 columns) with FreeBSD trailers
  (`PR:`, `Reported by:`, `Fixes:`, `MFC after:`, `Signed-off-by:`,
  `Differential Revision:` / `Pull Request:`), run `tools/build/checkstyle9.pl`,
  and export patches via `git format-patch`.
---

# FreeBSD Kernel Patch

## Overview

Companion to `freebsd-bug-report` (the pre-patch FreeBSD Bugzilla Problem
Report whose PR number populates `PR:`, or private `secteam@FreeBSD.org`
disclosure for security vulnerabilities).  Use this skill to carry a FreeBSD
kernel bug all the way from crash signal to a cross-built, VM-installed,
reproduction-verified, `style(9)` / `checkstyle9.pl`-checked upstream `.patch`
file saved directly inside the target issue's working directory
(`<issue-dir>/vN-0001-<subject>.patch`).

Unlike Linux (`-kernel bzImage`), QEMU boots FreeBSD from `/boot/kernel/kernel`
inside the QCOW2 disk image.  Every patch validation must therefore run
`make freebsd`, install the freshly built kernel into a QCOW2 copy-on-write
overlay (`FREEBSD_OVERLAY=...`) with `make freebsd-install` so base images stay
untouched, and verify the reproducer under `./syzkaller/bin/syz-crush` or
single-VM QEMU.

Consult these bundled resources as part of the workflow:

- [commit-message-guide.md](./references/commit-message-guide.md): Detailed
  rules for plain-language FreeBSD upstream commit messages, the <=5-line
  paragraph cap and <=72-column wrap, user-visible impact and trigger reach,
  accuracy traps, FreeBSD trailers (`PR:`, `Fixes:`, `MFC after:`,
  `Signed-off-by:`, `Differential Revision:`), shallow-clone `Fixes:` history
  verification, `checkstyle9.pl` and GitHub CI checks, submission channels, and
  a worked example.
- [verify_kernel_fix.sh](./scripts/verify_kernel_fix.sh): Single-command helper
  that runs `make freebsd`, `make freebsd-install`, and either
  `./syzkaller/bin/syz-crush` or an isolated single-VM QEMU reproduction check.

## Workflow

### Preserve the Bug Signal and Confirm Root Cause

- Identify the crash title (`panic:`, `Fatal trap`, `KASSERT`, `ASan`,
  `WITNESS`, `lock order reversal`), faulting subsystem, symbolized KDB/DDB
  stack trace (`scripts/freebsd/symbolize.sh` against matching `kernel.full`),
  reproducer (`repro.c` / `repro.syz` — convert `.syz` on Linux hosts with
  `scripts/freebsd/prog2c.sh`), and kernel config
  (`config/freebsd/freebsd.config` vs. `GENERIC`) before editing source.
- **Inspect the live Bugzilla PR before scoping the patch**: When a Bugzilla
  PR already exists, fetch its live metadata and comments
  (`https://bugs.freebsd.org/bugzilla/rest/bug/<PR>` and `/comment`) so the
  patch answers committer questions, populates `PR:		<bugnumber>`,
  uses `[PATCH]` if no patch has been submitted yet, and stays strictly scoped
  to that PR's root cause without bundling unrelated fixes.
- Treat syzkaller titles and stack traces as a *signal*, not proof of root
  cause.  Read the source at the exact crashing revision and pinpoint the line
  that produces or consumes the unvalidated, racy, or dangling state.
- Treat everything coming from userspace (`copyin`/`copyout`/`copyinstr`,
  syscall/ioctl/sysctl arguments), crafted disk images (`mdconfig`), or network
  packets (`mbuf`) as attacker-controlled: determine which field is
  unvalidated, what range it can take, and which consumer misuses it.
- Search the touched subsystem in `sys/` for existing FreeBSD locking (`mtx`,
  `sx`, `rwlock`, `rmlock`, `epoch(9)` / `NET_EPOCH`), `WITNESS` lock ordering,
  `refcount(9)`, UMA (`uma_zalloc`/`uma_zfree`) / `malloc(9)` (`M_NOWAIT` vs.
  `M_WAITOK`), `vnode` locking, and error-unwind patterns before writing code.
  Match them.

### Verify Unfixed on Upstream FreeBSD `main` (`-CURRENT`) and Check Upstreams First

All upstream FreeBSD bug fixes land on **`main` (`-CURRENT`)** first and are
later MFC'd (`git cherry-pick -x`) to supported `stable/N` branches (only a
`stable/N`-specific bug absent on `main` is targeted directly at `stable/N`).
Before writing or exporting an upstream patch, run three checks:

- **Security routing gate**: If the bug is a security vulnerability affecting
  supported releases (`releng/*` / `stable/*`), **do not** submit a public
  GitHub PR or public Phabricator review (`CONTRIBUTING.md` forbids security
  PRs on GitHub).  Coordinate privately with `secteam@FreeBSD.org` /
  `security-officer@FreeBSD.org`.
- **Vendor upstream gate (`CONTRIBUTING.md` `## FreeBSD's Upstreams`)**: If
  the faulting file lives under `sys/contrib/`, `contrib/`, `crypto/`,
  `sys/crypto/`, or `sys/cddl/`, run:

```bash
git -C kernel/freebsd log --merges -n 5 -- <subtree>
```

  If FreeBSD merged from upstream within the last five years, upstream is
  active: check upstream first and coordinate fixing it upstream alongside the
  recent FreeBSD merge committers rather than carrying an uncoordinated
  FreeBSD-only divergence.
- **Fetch and confirm on FreeBSD `main` (`-CURRENT`)**: If `kernel/freebsd` is
  checked out at a release tag (such as `release/15.1.0-p7`) or `stable/15`
  rather than `main`, fetch upstream `main` into an isolated detached worktree
  under `.workdir/freebsd/trees/main` (outside `repro/`, leaving
  `kernel/freebsd` clean and untouched):

```bash
MAIN_REF="refs/remotes/upstream-freebsd/main"
TARGET_TREE="$(pwd)/.workdir/freebsd/trees/main"
TEST_OVERLAY="$(pwd)/.workdir/freebsd/trees/main-test.qcow2"

# Fall back to https://github.com/freebsd/freebsd-src.git if needed:
git -C kernel/freebsd fetch --no-tags \
    https://git.freebsd.org/src.git "+refs/heads/main:${MAIN_REF}"
git -C kernel/freebsd worktree add --detach "$TARGET_TREE" "$MAIN_REF"

git -C "$TARGET_TREE" log --oneline -n 20 -- <faulting-files>
```

  (When `kernel/freebsd` already tracks upstream `main`, use `kernel/freebsd`
  directly as `TARGET_TREE`.)

  - **Stop if already fixed on `main`**: If `git -C "$TARGET_TREE" log` shows
    an upstream commit already closed the root cause, **do not send a
    redundant `-CURRENT` patch** — cite the fixing commit
    `<sha12> ("subject")` back to the user (and check whether an MFC to the
    affected supported `stable/N` branch is still needed).
  - **Confirm unpatched reproduction on `main`**: Build
    (`FREEBSD_SRC="$TARGET_TREE" make freebsd`), install into `$TEST_OVERLAY`
    (`FREEBSD_SRC="$TARGET_TREE" FREEBSD_OVERLAY="$TEST_OVERLAY" make
    freebsd-install`), and confirm the bug still triggers on unpatched `main`
    if not already verified during `freebsd-bug-report`.
  - **Base upstream patches on `main`**: Apply, validate, style-check, and
    export the upstream patch from `$TARGET_TREE` (`main`).  If a separate
    backport patch for a local release tree (such as `release/15.1.0-p7`) is
    also requested, test and label it explicitly as a backport rather than
    confusing it with the `main` patch.  If `git.freebsd.org` / GitHub cannot
    be fetched due to offline restrictions, state plainly before proceeding
    that `main` is unverified.

### Patch Conservatively Following `style(9)`

- Keep the patch as small as possible to close the proven hole.  Avoid
  drive-by style cleanups, renames outside the failing path, or behavior
  changes the report does not justify.  Per `CONTRIBUTING.md`, split unrelated
  logical changes — including defense-in-depth hardening in a different driver
  or subsystem — into separate commits and keep GitHub PRs compact (under ~10
  files and ~200 lines).
- **Audit every consumer of a modified invariant**: Before building, grep the
  touched flag, index, or counter across `sys/` to ensure no other driver
  overwrites it in flight, no sibling counter under the same condition is
  missed (for example, guarding both queue openings and `CAM_HIGH_POWER` slots
  on unqueued completions), and no unsigned-to-signed conversion (such as a
  `uint32_t` userland field passed to a signed `int` helper) can overflow.
- Follow FreeBSD **`style(9)`** (`share/man/man9/style.9`) and match the local
  style of files that intentionally deviate (such as `sys/dev/netmap/`):
  - Use 8-column hard tabs for indentation and 4-space continuation
    indentation; keep lines within 80 columns.
  - Enclose return values in parentheses: `return (EINVAL);` (not
    `return EINVAL;`).
  - Place variable declarations at the top of blocks (avoid mixing declarations
    into mid-block statements and avoid unnecessary declaration initializers
    where surrounding code follows `style(9)`).
  - Use C-style `/* ... */` comments only (no `//` comments in C files) and
    introduce zero trailing whitespace or extra trailing blank lines.
- Preserve syscall/ioctl/sysctl ABI, `WITNESS` lock ordering, `M_NOWAIT` vs.
  `M_WAITOK` sleepability rules (never pass `M_WAITOK` while holding a
  non-sleepable `mtx` or inside `NET_EPOCH`), `refcount(9)` / UMA ownership,
  and error-unwind paths.
- When the subsystem has ATF / `kyua` tests under `tests/sys/`, verify existing
  tests do not regress and consider adding a focused regression test where
  practical.

### Build, Install into QCOW2 Overlay, and Validate Every Patch

Run the full build, QCOW2 overlay installation, and reproduction check from the
workspace root with a generous timeout or in the background (initial
`kernel-toolchain` + `buildkernel` and `syz-crush` runs take significant time):

```bash
FREEBSD_SRC="$TARGET_TREE" make freebsd
FREEBSD_SRC="$TARGET_TREE" \
FREEBSD_IMAGE=image/freebsd/freebsd.qcow2 \
FREEBSD_OVERLAY="$TEST_OVERLAY" \
    make freebsd-install
./syzkaller/bin/syz-crush -config repro/repro.cfg <repro-log-or-prog>
```

Or use the bundled validation helper for either `syz-crush` or single-VM QEMU
verification:

```bash
# Statistical multi-VM verification via syz-crush:
FREEBSD_SRC="$TARGET_TREE" \
FREEBSD_IMAGE=image/freebsd/freebsd.qcow2 \
FREEBSD_OVERLAY="$TEST_OVERLAY" \
    bash .agents/skills/freebsd-patch/scripts/verify_kernel_fix.sh \
    -config repro/repro.cfg repro/repro.syz

# Single-VM QEMU boot + C or syz reproducer verification:
FREEBSD_SRC="$TARGET_TREE" \
FREEBSD_IMAGE=image/freebsd/freebsd.qcow2 \
FREEBSD_OVERLAY="$TEST_OVERLAY" \
    bash .agents/skills/freebsd-patch/scripts/verify_kernel_fix.sh \
    --repro repro/repro.c
```

For interactive single-VM debugging, pair `scripts/freebsd/qemu.sh -i
"$TEST_OVERLAY"` with `scripts/freebsd/exec-c.sh`,
`scripts/freebsd/exec-syz.sh`, and `scripts/freebsd/symbolize.sh -s
"$TARGET_TREE"`.

Check these FreeBSD-specific traps before trusting a test run:

- **`syz-crush` config (`config/freebsd/repro.cfg`)**: Verify `image` points
  to the exact QCOW2 overlay just updated by `make freebsd-install`,
  `kernel_obj` points to the directory containing the freshly built
  `kernel.full` under `$TARGET_TREE/build`, `kernel_src` points to
  `$TARGET_TREE`, `sandbox` is `"none"` unless reproducing under `"setuid"`,
  and `syzkaller/bin/freebsd_amd64/` exists (`make syzutils-freebsd`).
- **Stale QCOW2 overlay**: `scripts/freebsd/install-kernel.py` reuses an
  existing `-o` overlay unless `-f` (`--force`) is passed; if switching base
  images or recovering from a broken boot, remove or recreate the overlay with
  `-f`.
- **External LLVM binutils on Linux incremental cross-builds**: When a
  worktree's `kernel-toolchain` was built with `MK_LLVM_BINUTILS_BOOTSTRAP=no`
  (pointing at external LLVM tools under `$LLVM_HOME/bin`), running an
  incremental `make freebsd` without `XAR`, `XNM`, `XOBJCOPY`, `XSIZE`,
  `XSTRINGS`, and `XSTRIPBIN` in the environment fails inside FreeBSD's
  restricted `PATH` with `nm: not found` or `objcopy: not found`.  Export
  `XAR="$LLVM_HOME/bin/llvm-ar"` through `XSTRIPBIN="$LLVM_HOME/bin/llvm-strip"`
  (which `verify_kernel_fix.sh` now sets automatically when present).
- **Verify edge cases alongside the reproducer**: After confirming the exact
  reproducer passes repeatedly with no counter drift, warnings, or panics, run
  a short live check for boundary inputs and sibling flags touched by the fix
  (such as `UINT32_MAX` clamping or `CAM_HIGH_POWER` accounting) inside the
  same patched VM.

Interpret verification strictly:

- If `make freebsd` fails, fix the compile error before installing or testing.
- If `make freebsd-install` fails, inspect `repro/install-kernel.console.log`
  and never test against a stale image.
- If `syz-crush` or single-VM reproduction still triggers the original crash or
  hang, revisit the root cause and revise the patch.
- If reproduction surfaces a *different* crash, separate it from the original
  bug and report both signals distinctly.
- If validation cannot run because images, SSH keys, `freebsd_amd64` binaries,
  or reproducers are missing, state that explicitly — never claim a bug is
  fixed without a clean build, a verified kernel install into the tested image,
  and a clean reproduction run.

### Write the Upstream FreeBSD Commit Message

Read [commit-message-guide.md](./references/commit-message-guide.md) before
drafting or auditing the commit message.  Write in **plain, everyday English**
(short direct sentences, concrete action verbs, no unexplained jargon or nested
struct dumps) so a committer outside the subsystem understands it on first
read.  Keep the log tight and distilled (**~20–35 body lines**), hard-wrapped
at **<=72 columns** (matching `tools/tools/git/hooks/prepare-commit-msg` and
the FreeBSD Committer's Guide), with **every prose paragraph capped at five
wrapped lines**, covering these parts in order:

- **Subject**: `<subsys>: <imperative phrase>`, ~50 characters preferred
  (strictly under 63–72 characters), no trailing period, naming the code change
  rather than the crash symptom, and kept **byte-identical across revisions**
  (required by `git arc`, which matches commits to Phabricator reviews by
  summary line).
- **The assumption + verbatim code excerpt**: Orient a stranger to what the
  subsystem is doing in plain words, state what the code assumes, and quote the
  exact 1–4 source lines (indented with tabs so 8-column expansion stays <=72
  columns) that rely on that assumption.
- **Why the assumption fails**: Name the unvalidated user/on-disk field, lock
  gap, or regressing commit cited as `commit <sha12> ("subject")`, the helper
  that consumes or miscomputes it, and the concrete mechanism and numbers that
  produce the bad state.
- **User-visible impact (when not already stated above)**: State concisely what
  happens on a running kernel (kernel panic, memory corruption, use-after-free,
  hung lock/device queue) and any non-obvious trigger requirement.  Skip a
  separate impact paragraph when the mechanism paragraph already makes the
  panic/fault and trigger condition clear, and avoid boilerplate like "panics
  stock `-RELEASE` `GENERIC` as well as `-CURRENT`" — mention `INVARIANTS` /
  `WITNESS` / `KASAN` only when the crash depends on a debug option or a
  misleading KASAN/trap title needs one-sentence clarification.  Do **not** add
  fuzzer provenance fluff or MFC sales pitches — `PR:`, `Reported by:`, and
  `MFC after:` speak for themselves.
- **The fix in imperative mood**: State what the patch changes ("Acquire ...",
  "Validate ...", "Reject ...") and justify placement (or why it does not
  revert `Fixes:`) if a reviewer would ask.
- **FreeBSD trailers** (one trailer per line, tab-aligned per
  `prepare-commit-msg`, blank line above, **`Differential Revision:` strictly
  last** when present):
  - `PR:		<bugnumber>` — Bugzilla Problem Report number from
    `freebsd-bug-report`; never invent one (omit or use an explicit
    `TODO-pr-number` placeholder and highlight it at hand-off if not filed yet),
    and verify any populated `PR:` number against the live Bugzilla REST API
    (`https://bugs.freebsd.org/bugzilla/rest/bug/<N>?include_fields=id,summary,status`)
    to confirm its summary matches the bug being fixed.
  - `Reported by:	<Name <email>>` — include **only** when crediting someone
    else (an external reporter or a distinct tool credit when desired); omit
    when the patch author found and filed the Bugzilla PR themselves (never
    repeat the author's own name as `Reported by:`).
  - `Fixes:		<sha12> ("exact subject")` — verified against `<sha>^` in full
    (non-shallow) git history (see
    [commit-message-guide.md](./references/commit-message-guide.md)).
  - `MFC after:	<N day[s]|week[s]|month[s]>` — for fixes on `main` eligible
    for `stable/N` (for example, `1 week` or `2 weeks`); omit for `main`-only
    code or direct `stable/N` commits.
  - `MFC with:	<sha12>` — only when merging depends on another un-MFC'd
    commit.
  - `Security:	<reference>` — only when assigned by `secteam@`.
  - `Signed-off-by: Name <email>` — Developer Certificate of Origin using a
    **single space** after the colon (not a tab; enforced literally by FreeBSD
    GitHub CI `.github/workflows/checklist.yml`) and the human author's real,
    contactable email address (never `users.noreply.github.com`).
  - `Pull Request:	https://github.com/freebsd/freebsd-src/pull/<###>` — when
    landed from a GitHub PR (added when known; never invent a PR number).
  - `Differential Revision:	https://reviews.freebsd.org/D<###>` — **must be
    the last line** when submitted via Phabricator (added by `git arc` /
    reviewer staging; never invent a `D###` URL).
- **FreeBSD Generative AI policy compliance**: Check the current upstream
  `CONTRIBUTING.md` (`## GitHub Pull Requests`) and FreeBSD community policy
  before submitting.  FreeBSD's `CONTRIBUTING.md` warns against generative-AI
  submissions and bans chatbot accounts, while active project guidance centers
  on **strict human accountability** ("you are the pilot"): the human author
  must personally read, understand, verify, and take full responsibility for
  every line of code and commit prose, never submit through automated accounts,
  and decide explicitly how to disclose tool assistance (for example,
  `Assisted-by:` where expected by reviewers) in accordance with the target
  channel's current policy.

### Run `checkstyle9.pl`, Export `vN-0001-<subject>.patch`, and Submit via One Channel

Commit the verified fix on a dedicated branch based on `$TARGET_TREE` (`main` /
`BASE_SHA`), export it into the target issue's working directory
(`<issue-dir>`, such as `.workdir/freebsd/issue-analysis/<hash>/`), and run
FreeBSD's in-tree style checker (`tools/build/checkstyle9.pl`, matching
`.github/workflows/style.yml`):

```bash
ISSUE_DIR="$(realpath <issue-dir>)"
BASE_SHA="$(git -C "$TARGET_TREE" rev-parse HEAD)"
git -C "$TARGET_TREE" checkout -B fix/<topic>
git -C "$TARGET_TREE" commit -F commit.txt -- <files>

# Export first public submission (omit -v so Subject: uses [PATCH], then prefix v1-):
PATCH_TMP="$(git -C "$TARGET_TREE" format-patch --base="$BASE_SHA" \
    -o "$ISSUE_DIR" -1)"
PATCH_FILE="$ISSUE_DIR/v1-$(basename "$PATCH_TMP")"
mv "$PATCH_TMP" "$PATCH_FILE"

# Follow-up public revisions (v2+, ONLY after an earlier patch was submitted):
# PATCH_FILE="$(git -C "$TARGET_TREE" format-patch --base="$BASE_SHA" -v 2 \
#     -o "$ISSUE_DIR" -1)"

# Run FreeBSD's style(9) checker, mailinfo/apply checks, and whitespace check:
(cd "$TARGET_TREE" && perl tools/build/checkstyle9.pl --patch "$PATCH_FILE")
(cd "$TARGET_TREE" && perl tools/build/checkstyle9.pl --branch "${BASE_SHA}..HEAD")
git -C "$TARGET_TREE" diff --check "${BASE_SHA}..HEAD"
git mailinfo /dev/null /dev/null < "$PATCH_FILE"
# Verify clean application on an unmodified main (and releng/stable if MFCing) tree:
git -C "$CLEAN_MAIN_TREE" apply --check "$PATCH_FILE"
```

- **First public submission uses `[PATCH]`**: Even if local draft iterations
  occurred before filing, omit `-v` so the first patch uploaded to Bugzilla or
  sent for review has `Subject: [PATCH] <subject>`, not `[PATCH v2]`.  Reserve
  `-v 2`+ for revisions superseding an already-submitted public patch.
- **Re-verify after any manual patch edit**: If trailers or commit prose are
  edited directly in the exported `.patch` file, re-run `git mailinfo`,
  `git apply --check` against clean `main` (and against `releng/*` /
  `stable/*` when `MFC after:` is present), `checkstyle9.pl --patch`, a
  CR / trailing-whitespace / <=72-column check, and a live Bugzilla REST API
  check on any `PR: <N>` trailer (`id` and `summary` match this bug; note
  explicitly if offline) before uploading.

- **Audit `checkstyle9.pl` and CI rules carefully**: `checkstyle9.pl` prints a
  banner noting it is experimental, so fix every real `style(9)` error
  (missing parentheses on `return (...)`, trailing whitespace, 80-column
  overflow, space-vs-tab indentation) and document any intentional exception
  matching an existing file's local style.  Optionally inspect formatting with
  `git clang-format` using FreeBSD's top-level `.clang-format`.  Also verify
  the exact rules checked by `.github/workflows/checklist.yml`: exact
  `Signed-off-by: Name <email>` capitalization/spacing, matching git author
  email, and no `noreply` email address.
- **Keep exported revisions in sync**: Save revisions as
  `<issue-dir>/v1-0001-<subject>.patch`, `v2-0001-...`, etc. (keeping older
  revisions intact).  If the commit message or diff changes after exporting,
  rebuild + reinstall + re-verify (for any code change) and re-export
  immediately so the `.patch` file never drifts from `$TARGET_TREE`.
- **Submit through EXACTLY ONE FreeBSD review channel** (`CONTRIBUTING.md`: "A
  change should be submitted by only one method" — never open both a GitHub PR
  and a Phabricator Differential Revision for the same change unless a FreeBSD
  committer asks):
  - **Phabricator (`https://reviews.freebsd.org/differential`)**: Preferred for
    complex kernel changes (locking, VM, VFS, networking, CAM) or subsystems
    whose `MAINTAINERS` requests Phabricator review (such as `#bhyve`,
    `#linuxkpi`, `erj`, `imp`, `dteske`).  Submit via
    `git arc create -r <reviewers> HEAD` (`tools/tools/git/git-arc.sh`,
    updating after feedback with `git commit --amend && git arc update HEAD`),
    or upload a full-context diff (`git diff -U999999 "${BASE_SHA}..HEAD"`) in
    the web UI.  Identify reviewers via `MAINTAINERS`, `.github/CODEOWNERS`,
    and `git -C "$TARGET_TREE" shortlog -sne -n 15 -- <faulting-files>`.
  - **GitHub Pull Request (`https://github.com/freebsd/freebsd-src/pulls`)**:
    Preferred for small, straightforward, ready-to-land non-security fixes
    (< ~10 files, < ~200 lines) that pass GitHub CI (`checklist.yml` +
    `style.yml`).  Squash fixups and rebase with force-push when addressing
    review feedback (never merge commits; never submit security fixes as GitHub
    PRs).
  - **Bugzilla `[patch]` attachment (`https://bugs.freebsd.org/bugzilla/`)**:
    Upload `<issue-dir>/vN-0001-<subject>.patch` (`text/plain`) to the filed
    PR, tick the **`[patch]` checkbox** (under "Show Advanced Fields"), and
    mark superseded patch attachments obsolete on follow-up revisions.  After
    uploading, check the PR's metadata: add active subsystem committers (from
    `MAINTAINERS` / `git shortlog`) to `CC` if `CC` is empty, add `patch` to
    `Keywords`, and avoid posting a redundant long comment when an RCA comment
    is already present (a brief 1–2 line verification note when updating `CC` /
    `Keywords` is optional).
  - **Private `secteam@FreeBSD.org` / `security-officer@FreeBSD.org` email**:
    Mandatory for security vulnerabilities affecting supported releases.

## Patch Delivery Checklist

- Security sensitivity and vendor upstreams (`sys/contrib/`, `contrib/`,
  `crypto/`, `sys/crypto/`, `sys/cddl/`) were checked first.
- Upstream FreeBSD `main` (`-CURRENT`) was fetched and checked first to confirm
  the bug is still unfixed upstream (and the patch is based on `main` unless
  explicitly scoped to a `stable/N`-only bug).
- Live Bugzilla PR metadata and comments were checked (when a PR exists), the
  patch is strictly scoped to that PR's root cause and one subsystem, and the
  first public submission uses `[PATCH]` (not `[PATCH v2]`).
- Root cause confirmed in source; all consumers of modified invariants and
  integer conversions were audited; fix is minimal, obeys FreeBSD `style(9)`
  (including `return (...);`, hard tabs, top-of-block declarations, no `//`
  comments, no trailing whitespace), and respects `WITNESS` lock order,
  `M_NOWAIT`/`M_WAITOK` context, and UMA/`refcount(9)` lifetimes.
- `make freebsd` succeeded after the final code change (exporting external
  LLVM `XAR`..`XSTRIPBIN` when the worktree toolchain uses
  `MK_LLVM_BINUTILS_BOOTSTRAP=no`).
- `make freebsd-install` installed `/boot/kernel` into the exact QCOW2 overlay
  (leaving base VM images untouched) used for testing.
- `./syzkaller/bin/syz-crush` or single-VM QEMU reproduction (plus targeted
  boundary/flag edge cases) ran against that updated overlay and no longer
  triggered the bug.
- Commit message uses plain, distilled language, keeps **every prose paragraph
  within five wrapped lines** hard-wrapped at <=72 columns, includes a verbatim
  code excerpt, states concrete failure impact concisely without redundant
  `-RELEASE`/`-CURRENT` boilerplate or a duplicate impact paragraph, verifies
  `Fixes:` against `<sha>^` in full git history, uses proper FreeBSD trailers
  (`PR:` verified against live Bugzilla summary, `Reported by:` omitted when
  the author filed the PR themselves, `Fixes:`, `MFC after:`, `Signed-off-by:
  Name <email>` with a single space after the colon and real contactable email,
  and `Differential Revision:` last if present), and calls out any
  `TODO-pr-number` placeholder or offline `PR:` check plainly.
- Exported (and any hand-edited) `<issue-dir>/vN-0001-<subject>.patch` passed
  `tools/build/checkstyle9.pl`, `git diff --check`, `git mailinfo`, clean
  `git apply --check` on `main` (and on `releng/*` / `stable/*` when
  `MFC after:` is set), and live Bugzilla `PR:` summary verification, targets a
  single FreeBSD submission channel, and has Bugzilla `CC` / `patch` keyword
  hygiene noted when uploaded to Bugzilla.
- Hand-off states the verdict in the first line, tested FreeBSD branch/release
  and `main` commit SHA, files changed, plain-language root cause, exact
  `make freebsd` / `make freebsd-install` / `checkstyle9.pl` / reproducer
  status (with duration), remaining placeholders, and anything left unverified.
