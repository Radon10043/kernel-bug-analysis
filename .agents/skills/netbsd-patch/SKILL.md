---
name: netbsd-patch
description: >-
  Diagnose, patch, cross-build with NetBSD `./build.sh`, install into a NetBSD
  QCOW2 overlay, validate, write upstream NetBSD commit messages for, audit
  against NetBSD KNF (`share/misc/style`), and export NetBSD kernel patch files
  (`vN-0001-<subject>.patch`) for GNATS (`gnats-bugs@NetBSD.org`) or NetBSD
  mailing lists (`tech-kern@NetBSD.org`, `tech-net@NetBSD.org`).  Use when
  asked to fix a NetBSD kernel bug (syzkaller reports, panics, `KASSERT` /
  `DIAGNOSTIC` failures, `LOCKDEBUG` lock errors, fatal supervisor faults,
  KASAN/KCSAN/KMSAN/UBSan reports, UAFs, NULL dereferences, races, or
  regressions), checking NetBSD's tainted-code LLM policy, third-party
  upstreams (`doc/3RDPARTY`), and upstream NetBSD `trunk` (`NetBSD-current`)
  first, building and validating with `make netbsd`, `make netbsd-install`, and
  `./syzkaller/bin/syz-crush` or QEMU (`scripts/netbsd/qemu.sh` +
  `exec-c.sh`/`exec-syz.sh`), and exporting patches via `git format-patch`.
---

# NetBSD Kernel Patch

## Overview

Companion to `netbsd-bug-report` (the pre-patch NetBSD GNATS Problem Report
whose `PR kern/<number>` identifier populates the commit message, or private
`security-alert@NetBSD.org` disclosure for security vulnerabilities).  Use this
skill to carry a NetBSD kernel bug all the way from crash signal to a
cross-built, VM-installed, reproduction-verified, KNF-audited `.patch` file
saved directly inside the target issue's working directory
(`<issue-dir>/vN-0001-<subject>.patch`).

Unlike Linux (`-kernel bzImage`), QEMU boots NetBSD from `/netbsd` inside the
FFS root partition of the QCOW2 disk image.  Every patch validation must
therefore run `make netbsd`, install the freshly built `/netbsd` into a QCOW2
copy-on-write overlay (`NETBSD_OVERLAY=...`) with `make netbsd-install` so base
images stay untouched, and verify the reproducer under
`./syzkaller/bin/syz-crush` or single-VM QEMU.

Consult these bundled resources as part of the workflow:

- [commit-message-guide.md](./references/commit-message-guide.md): Detailed
  rules for plain-language NetBSD upstream commit messages, the <=5-line
  paragraph cap and <=72-column wrap, user-visible impact and trigger reach,
  accuracy traps, NetBSD PR and pullup annotations (`PR kern/<number>`,
  `Needs pullup to netbsd-11, netbsd-10.`), non-shallow regressing-commit
  verification, NetBSD KNF (`share/misc/style`) rules, submission channels, and
  a worked example.
- [verify_kernel_fix.sh](./scripts/verify_kernel_fix.sh): Single-command helper
  that runs `make netbsd`, `make netbsd-install`, and either
  `./syzkaller/bin/syz-crush` or an isolated single-VM QEMU reproduction check.

## Workflow

### Preserve the Bug Signal and Confirm Root Cause

- Identify the crash title (`panic: kernel diagnostic assertion`, `panic: lock
  error:`, `fatal page/protection/integer divide fault in supervisor mode`,
  `ASan: Unauthorized Access`, `MSan: Uninitialized`, `UBSan: Undefined
  Behavior`), faulting subsystem, symbolized traceback
  (`scripts/netbsd/symbolize.sh` against matching `netbsd.gdb`), reproducer
  (`repro.c` / `repro.syz` — rescue minimized `.syz` logs with
  `scripts/netbsd/extract-prog.py` and convert to C on Linux with
  `scripts/netbsd/prog2c.sh`), and kernel config
  (`config/netbsd/netbsd.config` vs. `GENERIC`) before editing source.
- **Inspect the live GNATS PR before scoping the patch**: When a GNATS PR
  already exists, fetch its live text and audit trail
  (`curl -sS "https://gnats.NetBSD.org/cgi-bin/query-pr-single.pl?number=<N>"`)
  so the patch answers developer questions, references `PR <cat>/<number>`,
  uses `[PATCH]` if no patch has been submitted yet, and stays strictly scoped
  to that PR's root cause without bundling unrelated fixes.
- Treat syzkaller titles and stack traces as a *signal*, not proof of root
  cause.  Read the source at the exact crashing revision and pinpoint the line
  that produces or consumes the unvalidated, racy, or dangling state.
- Treat everything coming from userspace (`copyin(9)`/`copyout(9)`/
  `copyinstr(9)`, syscall/ioctl/sysctl/compat arguments), crafted disk images
  (`vndconfig`), or network packets (`mbuf`) as attacker-controlled: determine
  which field is unvalidated, what range it can take, and which consumer
  misuses it.
- Search the touched subsystem in `sys/` for existing NetBSD locking
  (`mutex(9)` adaptive `IPL_NONE` vs. spin `IPL_*`, `rwlock(9)`,
  `pserialize(9)`, `psref(9)`, `atomic_loadstore(9)`), `LOCKDEBUG` lock
  ordering, `kmem(9)` (`KM_SLEEP` vs. `KM_NOSLEEP`) / `pool_cache(9)`
  (`PR_WAITOK` vs. `PR_NOWAIT`), `vcache` / `vnode(9)` / `fstrans(9)`, and
  `SET_ERROR()` error-unwind patterns before writing code.  Match them.

### Check NetBSD Policy, Upstreams, and Upstream `trunk` (`NetBSD-current`) First

All upstream NetBSD bug fixes land on **`trunk` (`NetBSD-current`**, CVS
`HEAD`) first and are later pulled up to supported release branches
(`netbsd-11`, `netbsd-10`, `netbsd-9`).  Before writing or exporting an
upstream patch, run four checks:

- **NetBSD Tainted-Code / LLM Policy Gate (mandatory)**: Official NetBSD
  Commit Guidelines (`https://www.NetBSD.org/developers/commit-guidelines.html`)
  state verbatim: *"Code generated by a large language model or similar
  technology, such as GitHub/Microsoft's Copilot, OpenAI's ChatGPT, or
  Facebook/Meta's Code Llama, is presumed to be tainted code, and must not be
  committed without prior written approval by core."*
  - Use this skill locally for root-cause verification, build/install/test
    automation, KNF checking, and commit-message auditing inside
    `.workdir/netbsd/issue-analysis/<hash>/`.
  - **Never submit LLM-generated code to NetBSD GNATS or NetBSD mailing lists**
    as an upstream patch without prior written approval from NetBSD Core.  Any
    patch submitted upstream to NetBSD must be independently authored and
    understood in full by a human contributor in compliance with NetBSD's
    Commit Guidelines.
- **Security routing gate**: If the bug is a security vulnerability affecting
  supported release branches (`netbsd-9`, `netbsd-10`, `netbsd-11`), **do not**
  submit a public GNATS PR or public mailing-list patch.  Coordinate privately
  with `security-alert@NetBSD.org` (encrypted with
  `security-officer@netbsd.org.asc`).
- **Third-party upstream gate (`doc/3RDPARTY`)**: If the faulting file lives
  under `sys/external/`, `sys/dist/`, `external/`, `crypto/external/`, or
  `dist/`, check `kernel/netbsd/doc/3RDPARTY` and recent imports:

```bash
grep -n -C 8 "<component>" kernel/netbsd/doc/3RDPARTY
git -C kernel/netbsd log -n 10 --oneline -- <subtree>
```

  Check whether the external upstream already fixed the bug and coordinate
  fixing it upstream alongside the responsible NetBSD import developers rather
  than introducing an uncoordinated NetBSD-only divergence.
- **Fetch and confirm on NetBSD `trunk` (`NetBSD-current`)**: If
  `kernel/netbsd` is checked out at a pinned commit or release branch (such as
  `netbsd-10`) rather than `trunk`, fetch upstream `trunk` into an isolated
  detached worktree under `.workdir/netbsd/trees/trunk` (outside `repro/`,
  leaving `kernel/netbsd` clean and untouched):

```bash
TRUNK_REF="refs/remotes/upstream-netbsd/trunk"
TARGET_TREE="$(pwd)/.workdir/netbsd/trees/trunk"
TEST_OVERLAY="$(pwd)/.workdir/netbsd/trees/trunk-test.qcow2"

git -C kernel/netbsd fetch --no-tags \
    https://github.com/NetBSD/src.git "+refs/heads/trunk:${TRUNK_REF}"
git -C kernel/netbsd worktree add --detach "$TARGET_TREE" "$TRUNK_REF"

git -C "$TARGET_TREE" log --oneline -n 20 -- <faulting-files>
```

  (When `kernel/netbsd` already tracks upstream `trunk`, use `kernel/netbsd`
  directly as `TARGET_TREE`.)

  - **Stop if already fixed on `trunk`**: If `git -C "$TARGET_TREE" log` shows
    an upstream commit already closed the root cause, **do not send a redundant
    `-current` patch** — cite the fixing commit `<sha12> ("subject")` back to
    the user (and check whether a pullup to `netbsd-11`, `netbsd-10`, or
    `netbsd-9` is still needed).
  - **Confirm unpatched reproduction on `trunk`**: Cross-build
    (`NETBSD_SRC="$TARGET_TREE" make netbsd`), install into `$TEST_OVERLAY`
    (`NETBSD_SRC="$TARGET_TREE" NETBSD_OVERLAY="$TEST_OVERLAY" make
    netbsd-install`), and confirm the bug still triggers on unpatched `trunk`
    if not already verified during `netbsd-bug-report`.
  - **Base upstream patches on `trunk`**: Apply, validate, KNF-check, and
    export the upstream patch from `$TARGET_TREE` (`trunk`).  If a separate
    backport patch for a local release tree (such as `netbsd-10`) is also
    requested, test and label it explicitly as a backport rather than confusing
    it with the `trunk` patch.  If GitHub cannot be fetched due to offline
    restrictions, state plainly before proceeding that `trunk` is unverified.

### Patch Conservatively Following NetBSD KNF (`share/misc/style`)

- Keep the patch as small as possible to close the proven hole.  Avoid
  drive-by style cleanups, renames outside the failing path, or behavior
  changes the report does not justify.  Split unrelated logical changes into
  separate patches.
- **Audit every consumer of a modified invariant**: Before building, grep the
  touched flag, field, or counter across `sys/` to ensure no other caller
  overwrites it concurrently, no sibling counter under the same condition is
  missed, and no unsigned-to-signed integer conversion or truncation can
  overflow.
- Follow NetBSD **KNF (`share/misc/style`)** (note key differences from FreeBSD
  `style(9)`):
  - Use 8-column hard tabs for indentation and 4-space continuation
    indentation; keep lines within 80 columns.
  - **Do not parenthesize `return` values**: write `return EINVAL;` or
    `return SET_ERROR(EINVAL);` (not FreeBSD's `return (EINVAL);`), unless
    matching a third-party file that follows a foreign style.
  - When originating an `errno` error code in kernel code that already uses
    `<sys/sdt.h>`, use `SET_ERROR(EINVAL)` (only when originating the error,
    not when testing or propagating an existing error variable).
  - Always parenthesize `sizeof(*var)` with no space before `(`, prefer
    `sizeof(*var)` over `sizeof(type)`, test pointers explicitly against
    `NULL`, prefer C99 `uintN_t` over `u_intN_t`, place the function return
    type on its own line preceding the function name with `{` in column 1,
    use C-style `/* ... */` comments only (no `//` in C files), leave existing
    `$NetBSD$` `__KERNEL_RCSID` lines intact, and introduce zero trailing
    whitespace.
- Preserve syscall/ioctl/sysctl/compat ABI, `LOCKDEBUG` lock ordering and IPL
  hierarchy (never call `KM_SLEEP` / `PR_WAITOK`, `copyin` / `copyout`, or
  acquire an adaptive `IPL_NONE` mutex while holding a spin mutex or inside a
  `pserialize_read_enter()` critical section), `psref(9)` / `vnode(9)`
  reference lifetimes, and error-unwind paths.
- When the subsystem has **ATF (`atf(7)`)** or **Rump (`rump(7)`)** tests under
  `tests/kernel/`, `tests/fs/`, `tests/net/`, or `tests/dev/`, verify existing
  tests pass (`cd /usr/tests/... && atf-run | atf-report`) and consider adding
  a focused regression test where practical.

### Cross-Build, Install into QCOW2 Overlay, and Validate Every Patch

Run the full build, QCOW2 overlay installation, and reproduction check from the
workspace root with a generous timeout or in the background (initial `build.sh
tools` + `kernel.gdb` and `syz-crush` runs take significant time; subsequent
incremental builds with `-u` are much faster):

```bash
NETBSD_SRC="$TARGET_TREE" make netbsd
NETBSD_SRC="$TARGET_TREE" \
NETBSD_IMAGE=image/netbsd/netbsd.qcow2 \
NETBSD_OVERLAY="$TEST_OVERLAY" \
    make netbsd-install
./syzkaller/bin/syz-crush -config repro/repro.cfg <repro-log-or-prog>
```

Or use the bundled validation helper for either `syz-crush` or single-VM QEMU
verification:

```bash
# Statistical multi-VM verification via syz-crush:
NETBSD_SRC="$TARGET_TREE" \
NETBSD_IMAGE=image/netbsd/netbsd.qcow2 \
NETBSD_OVERLAY="$TEST_OVERLAY" \
    bash .agents/skills/netbsd-patch/scripts/verify_kernel_fix.sh \
    -config repro/repro.cfg repro/repro.syz

# Single-VM QEMU boot + C or syz reproducer verification:
NETBSD_SRC="$TARGET_TREE" \
NETBSD_IMAGE=image/netbsd/netbsd.qcow2 \
NETBSD_OVERLAY="$TEST_OVERLAY" \
    bash .agents/skills/netbsd-patch/scripts/verify_kernel_fix.sh \
    --repro repro/repro.c
```

For interactive single-VM debugging, pair `scripts/netbsd/qemu.sh -i
"$TEST_OVERLAY"` with `scripts/netbsd/exec-c.sh`,
`scripts/netbsd/exec-syz.sh`, and `scripts/netbsd/symbolize.sh -s
"$TARGET_TREE"`.

Check these NetBSD-specific traps before trusting a test run:

- **`syz-crush` config (`config/netbsd/repro.cfg`)**: Verify `image` points to
  the exact QCOW2 overlay just updated by `make netbsd-install`, `kernel_obj`
  points to the directory containing the freshly built `netbsd.gdb`
  (`$TARGET_TREE/build/obj`), `kernel_src` points to `$TARGET_TREE`, `sandbox`
  is `"none"` unless reproducing under `"setuid"`, and
  `syzkaller/bin/netbsd_amd64/` exists (`make syzutils-netbsd`).
- **Stale QCOW2 overlay**: `scripts/netbsd/install-kernel.py` reuses an
  existing `-o` overlay unless `-f` (`--force`) is passed; if switching base
  images or recovering from a broken boot, remove or recreate the overlay with
  `-f`.
- **Sharing NetBSD `tools/` across worktrees**: When testing a detached
  `trunk` worktree under `.workdir/netbsd/trees/trunk`, you can pass
  `NETBSD_TOOLDIR=/path/to/existing/tools` only when the toolchain version is
  compatible; if `build.sh` reports a tool mismatch, build tools in
  `$TARGET_TREE/build/tools` (`scripts/netbsd/build.sh -s "$TARGET_TREE"
  --tools`).  If modifying kernel config options or core headers causes stale
  incremental state, re-run with `--clean`.
- **Spurious postfix log line**: Stock NetBSD images with postfix enabled may
  emit `postfix/pickup: panic: event_init: unable to initialize` on boot; this
  is not a kernel panic (both `syzkaller/pkg/report/netbsd.go` and
  `verify_kernel_fix.sh` ignore it).
- **Verify edge cases alongside the reproducer**: After confirming the exact
  reproducer passes repeatedly with no panics, `KASSERT`s, `LOCKDEBUG` errors,
  or sanitizer reports, run a short live check for boundary inputs and sibling
  flags touched by the fix inside the same patched VM.

Interpret verification strictly:

- If `make netbsd` fails, fix the compile error before installing or testing.
- If `make netbsd-install` fails, inspect `repro/install-kernel.console.log`
  and never test against a stale image.
- If `syz-crush` or single-VM reproduction still triggers the original crash or
  hang, revisit the root cause and revise the patch.
- If reproduction surfaces a *different* crash, separate it from the original
  bug and report both signals distinctly.
- If validation cannot run because images, SSH keys, `netbsd_amd64` binaries,
  or reproducers are missing, state that explicitly — never claim a bug is
  fixed without a clean build, a verified `/netbsd` install into the tested
  image, and a clean reproduction run.

### Write the Upstream NetBSD Commit Message

Read [commit-message-guide.md](./references/commit-message-guide.md) before
drafting or auditing the commit message.  Write in **plain, everyday English**
(short direct sentences, concrete action verbs, no unexplained jargon or nested
struct dumps) so a NetBSD developer outside the subsystem understands it on
first read.  Keep the log tight and distilled (**~20–35 body lines**),
hard-wrapped at **<=72 columns**, with **every prose paragraph capped at five
wrapped lines**, covering these parts in order:

- **Subject**: `<subsys>: <imperative phrase>` (for example, `wg(4): validate
  peer allowed-IP count before allocating` or `uvm: ...`), ~50 characters
  preferred (strictly under 72 characters), no trailing period, naming the code
  change rather than the crash symptom, and kept **byte-identical across
  revisions**.
- **The assumption + verbatim code excerpt**: Orient a stranger to what the
  subsystem is doing in plain words, state what the code assumes, and quote the
  exact 1–4 source lines (indented with tabs so 8-column expansion stays <=72
  columns) that rely on that assumption.
- **Why the assumption fails**: Name the unvalidated user/on-disk field, lock
  or IPL gap, or regressing commit cited as `commit <sha12> ("subject")` (or
  CVS file revision), the helper that consumes or miscomputes it, and the
  concrete mechanism and numbers that produce the bad state.
- **User-visible impact and trigger reach**: State what happens on a running
  NetBSD kernel (panic, `KASSERT` failure, `LOCKDEBUG` abort, supervisor page
  fault, memory corruption, use-after-free), whether it fires on stock
  `GENERIC` (which enables `DIAGNOSTIC`) or requires `DEBUG` / `LOCKDEBUG` /
  `KASAN` / `KCSAN` / `KMSAN` / `KUBSAN`, and what privilege or setup triggers
  it.  Clarify misleading sanitizer or trap titles in one sentence here.  Do
  **not** add fuzzer provenance fluff.
- **The fix in imperative mood**: State what the patch changes ("Validate ...",
  "Acquire ...", "Reject ...") and justify placement if a reviewer would ask.
- **NetBSD PR and pullup annotations** (blank line above):
  - `PR <category>/<number>: <PR synopsis>` (or `Fixes PR kern/<number>.`) —
    GNATS PR identifier from `netbsd-bug-report` (NetBSD's CVS commit hook
    automatically appends matching commits to the GNATS audit trail); never
    invent a PR number (use an explicit `TODO-pr-number` placeholder and call
    it out at hand-off if not filed yet).
  - `Needs pullup to netbsd-11, netbsd-10.` (or `XXX pullup-10`) — for fixes on
    `trunk` eligible for active release branches; omit for `-current`-only code
    or direct release-branch backports.
  - `ok <login>@` / `Reviewed by <login>@` — include **only** after a real
    NetBSD developer has reviewed the patch; never pre-fill speculatively.

### Audit KNF Style, Export `vN-0001-<subject>.patch`, and Submit

Commit the verified fix on a dedicated branch based on `$TARGET_TREE` (`trunk`
/ `BASE_SHA`), export it into the target issue's working directory
(`<issue-dir>`, such as `.workdir/netbsd/issue-analysis/<hash>/`), and run
whitespace, mailinfo, apply, and KNF checks:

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

# Whitespace, patch-format, and clean-apply checks:
git -C "$TARGET_TREE" diff --check "${BASE_SHA}..HEAD"
git mailinfo /dev/null /dev/null < "$PATCH_FILE"
git -C "$CLEAN_TRUNK_TREE" apply --check "$PATCH_FILE"
```

- **First public submission uses `[PATCH]`**: Even if local draft iterations
  occurred before filing, omit `-v` so the first exported patch has `Subject:
  [PATCH] <subject>`, not `[PATCH v2]`.  Reserve `-v 2`+ for revisions
  superseding an already-submitted public patch, keeping older local
  `v1`/`v2` files intact.
- **Audit KNF on every added line**: Inspect the diff manually against
  `share/misc/style` (8-column hard tabs, <=80 columns, no `//` comments, no
  parentheses around `return` values, `sizeof(*var)`, `NULL` pointer tests, no
  trailing whitespace).  If running on NetBSD, `indent -P
  /usr/share/misc/indent.pro` can serve as an advisory check (per
  `share/misc/style`, its output is not authoritative).
- **Re-verify after any manual patch edit**: If prose or metadata lines are
  edited in the exported `.patch` file, re-run `git mailinfo`,
  `git apply --check` against clean `trunk` (and against `netbsd-10` /
  `netbsd-11` when noting pullup), and check CR / trailing whitespace / <=72
  columns before sharing.
- **NetBSD submission channels (never open a GitHub PR on `NetBSD/src`)**:
  - **GNATS PR follow-up email (`gnats-bugs@NetBSD.org`)**: Send plain-text
    email with `Subject: Re: kern/<number>: <original PR synopsis>` containing
    the unified diff (`git diff` / `diff -u`, literal tabs preserved, or
    attached as `text/plain`), keeping NetBSD's tainted-code policy strictly
    satisfied.
  - **NetBSD subsystem mailing list (`tech-kern@NetBSD.org` /
    `tech-net@NetBSD.org`)**: Preferred when a fix touches core locking, UVM,
    VFS, ABI, or needs design review from active developers discovered via
    `doc/RESPONSIBLE` and `git shortlog -sne`.  Always cite `PR kern/<number>`
    in the email.
  - **Private `security-alert@NetBSD.org` email**: Mandatory for embargoed
    security vulnerabilities affecting supported release branches (PGP-encrypted
    with `security-officer@netbsd.org.asc`).

## Patch Delivery Checklist

- NetBSD's tainted-code / LLM policy (`commit-guidelines.html`), security
  sensitivity, and third-party upstreams (`doc/3RDPARTY`, `sys/external/`,
  `sys/dist/`, `external/`, `crypto/external/`, `dist/`) were checked first.
- Upstream NetBSD `trunk` (`NetBSD-current`) was fetched and checked first to
  confirm the bug is still unfixed upstream (and the patch is based on `trunk`
  unless explicitly scoped to a release-branch-only bug).
- Live GNATS PR text and audit trail were checked (when a PR exists), the
  patch is strictly scoped to that PR's root cause, and the first public
  submission uses `[PATCH]` (not `[PATCH v2]`).
- Root cause confirmed in source; all consumers of modified invariants and
  integer conversions were audited; fix is minimal, obeys NetBSD KNF
  (`share/misc/style`: hard tabs, <=80 cols, unparenthesized `return`,
  `SET_ERROR()` where appropriate, no `//` comments, no trailing whitespace),
  and respects `LOCKDEBUG` lock/IPL rules, `KM_SLEEP`/`KM_NOSLEEP` and
  `PR_WAITOK`/`PR_NOWAIT` sleepability, and `pserialize(9)`/`psref(9)`
  lifetimes.
- `make netbsd` succeeded after the final code change.
- `make netbsd-install` installed `/netbsd` into the exact QCOW2 overlay
  (leaving base VM images untouched) used for testing.
- `./syzkaller/bin/syz-crush` or single-VM QEMU reproduction (plus targeted
  boundary edge cases) ran against that updated overlay and no longer
  triggered the bug.
- Commit message uses plain, distilled language, keeps **every prose paragraph
  within five wrapped lines** hard-wrapped at <=72 columns, includes a verbatim
  code excerpt, states user-visible impact and trigger reach (`GENERIC`
  `DIAGNOSTIC` vs. non-default `DEBUG`/`LOCKDEBUG`/`KASAN`), verifies any cited
  regressing commit in full git history, includes accurate `PR <cat>/<number>`
  and pullup notes (calling out any `TODO-pr-number` placeholder plainly), and
  does not pre-fill unverified `ok` / `Reviewed by` lines.
- Exported (and any hand-edited) `<issue-dir>/vN-0001-<subject>.patch` passed
  `git diff --check`, `git mailinfo`, and clean `git apply --check` on `trunk`
  (and target release branch when noting pullup), and targets GNATS or NetBSD
  mailing lists (never a GitHub PR on `NetBSD/src`).
- Hand-off states the verdict in the first line, tested NetBSD branch/release
  and `trunk` commit SHA, files changed, plain-language root cause, exact
  `make netbsd` / `make netbsd-install` / reproducer status (with duration),
  NetBSD Commit Guidelines tainted-code reminder, remaining placeholders, and
  anything left unverified.
