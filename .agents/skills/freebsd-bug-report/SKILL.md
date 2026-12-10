---
name: freebsd-bug-report
description: >-
  Write or review a FreeBSD kernel bug report or follow-up root-cause analysis
  comment (`rca.txt`) for FreeBSD Bugzilla (bugs.freebsd.org), the FreeBSD
  Security Team (secteam@FreeBSD.org / security-officer@FreeBSD.org), or
  FreeBSD subsystem mailing lists before submitting a patch — triaging security
  sensitivity and vendor upstreams (sys/contrib/, contrib/, crypto/, sys/cddl/)
  first, verifying whether the bug is still unfixed on upstream FreeBSD main
  (-CURRENT), discovering active subsystem committers via MAINTAINERS,
  CODEOWNERS, and git log, fetching existing PR comments when drafting a
  follow-up `rca.txt`, and writing concise plain-text (non-Markdown) reports or
  pure mechanism-only RCA comments (function names only, no file/line or
  example clutter, one unwrapped line per paragraph <=500 columns for
  Bugzilla) so the resulting Bugzilla PR number can populate PR: in
  freebsd-patch.
---

# FreeBSD Bug Report

## Overview

Companion to `freebsd-patch` (diagnosis, minimal `style(9)` fix, `make freebsd`
and `make freebsd-install` QCOW2 overlay verification, upstream commit message,
`tools/build/checkstyle9.pl` checking, and patch export/submission).  Use this
skill to draft or audit a FreeBSD bug report *before* submitting a patch, so
that its Bugzilla Problem Report number (`https://bugs.freebsd.org/`) can
populate the patch's `PR:` trailer (or, for security vulnerabilities, so the
FreeBSD Security Team coordinates a private fix and advisory).

The bug report and the patch commit message explain the same bug to two
different readers:

- The **commit message** (handled by `freebsd-patch`) has to prove the analysis
  was **measured** — exact struct fields, lock names, offsets, byte counts, and
  verbatim code excerpts.
- The **bug report** has to be **understood on first read by a triager or
  committer who has never opened the failing file**, and give them everything
  needed to reproduce the failure on a clean tree.

Write the bug report analysis fresh instead of pasting the commit message in.
Save the drafted report directly inside the target issue's working directory
(for example, `.workdir/freebsd/issue-analysis/<hash>/`, without overwriting
`report`) unless the user specifies another path:

- **Public Bugzilla Problem Report (default for new PRs)**:
  `<issue-dir>/bugzilla-report.txt` — plain text (not Markdown) with a Bugzilla
  metadata header block at the top and a paste-ready Description body below.
- **Follow-up Bugzilla RCA comment (for an already-filed PR)**:
  `<issue-dir>/rca.txt` — concise, paste-ready plain text (one unwrapped line
  per paragraph, <=500 columns each) explaining only the general root cause and
  a brief fix direction, without `Impact`, `Verification`, `How to Reproduce`,
  or redundant section headings.
- **Private security disclosure**: `<issue-dir>/security-report.eml` — plain
  text email addressed to `secteam@FreeBSD.org` or `security-officer@FreeBSD.org`
  (to be PGP-encrypted before sending).
- **Optional mailing list report**: `<issue-dir>/report.eml` — plain text email
  for a FreeBSD subsystem list (`freebsd-current@FreeBSD.org`,
  `freebsd-net@FreeBSD.org`, `freebsd-fs@FreeBSD.org`, etc.) when design
  discussion is needed before or alongside a Bugzilla PR.

## Triage the Right Channel Before Drafting

Check two FreeBSD community gates before writing a public report:

- **Security sensitivity gate (check first)**: If the bug is a security
  vulnerability affecting supported FreeBSD releases (`releng/*` or
  `stable/*`) — such as unprivileged local privilege escalation, unprivileged
  kernel memory corruption (use-after-free, out-of-bounds write, arbitrary
  free), kernel memory disclosure, jail or Capsicum escape, or a remotely
  triggerable network panic — **do not** file a public Bugzilla PR, public
  mailing list post, Phabricator review, or GitHub PR.  Draft a private email
  to `secteam@FreeBSD.org` (or PGP-encrypted to `security-officer@FreeBSD.org`,
  verifying the current Security Officer OpenPGP key from
  `https://docs.freebsd.org/en/books/handbook/pgpkeys/`) in
  `<issue-dir>/security-report.eml`.  (If using Bugzilla for a security issue,
  use only the restricted **Security** product.)
- **Vendor upstream gate (`CONTRIBUTING.md` `## FreeBSD's Upstreams`)**: If
  the faulting file lives under `sys/contrib/`, `contrib/`, `crypto/`,
  `sys/crypto/`, or `sys/cddl/` (for example, OpenZFS under
  `sys/contrib/openzfs/`, OpenSSL, LLVM, OpenSSH, or contributed NIC drivers),
  inspect recent vendor merges:

```bash
git -C kernel/freebsd log --merges -n 5 -- <subtree>
```

  Per FreeBSD's `CONTRIBUTING.md`, if FreeBSD merged from upstream within the
  last five years, upstream is considered active: check whether the external
  upstream already fixed the bug, note the upstream project in the report, and
  coordinate reporting upstream while notifying recent FreeBSD merge
  committers.
- **Public non-security bugs**: File a **FreeBSD Bugzilla Problem Report**
  (`https://bugs.freebsd.org/bugzilla/`) under Product `Base System` for
  privileged/root-only crashes, `-CURRENT`-only regressions, `KASSERT` /
  `WITNESS` / `KASAN` findings, and non-security panics or hangs.  Search
  Bugzilla first (by faulting function name, panic string, and subsystem) so
  you do not file a duplicate PR.

## Verify Against Upstream FreeBSD `main` (`-CURRENT`) First

FreeBSD develops in a single unified `src` repository
(`https://git.freebsd.org/src.git`, mirrored at
`https://github.com/freebsd/freebsd-src`), where every bug fix lands on
**`main` (`-CURRENT`)** first and is later merged (MFC'd) to supported
`stable/N` branches.  Because fuzzing often runs against a release tag (such as
`release/15.1.0-p7` or `15.0-RELEASE`) or `stable/15`, check whether the bug is
still unfixed on upstream `main` before drafting or filing a report:

```bash
MAIN_REF="refs/remotes/upstream-freebsd/main"
MAIN_TREE="$(pwd)/.workdir/freebsd/trees/main"
MAIN_OVERLAY="$(pwd)/.workdir/freebsd/trees/main-test.qcow2"

# Fetch FreeBSD main (-CURRENT) without disturbing kernel/freebsd
# (fall back to https://github.com/freebsd/freebsd-src.git if needed):
git -C kernel/freebsd fetch --no-tags \
    https://git.freebsd.org/src.git "+refs/heads/main:${MAIN_REF}"
git -C kernel/freebsd worktree add --detach "$MAIN_TREE" "$MAIN_REF"

# Check recent commits touching the faulting file(s):
git -C "$MAIN_TREE" log --oneline -n 20 -- <faulting-files>

# Build and install into an isolated QCOW2 overlay (leaves base image untouched):
FREEBSD_SRC="$MAIN_TREE" make freebsd
FREEBSD_SRC="$MAIN_TREE" FREEBSD_OVERLAY="$MAIN_OVERLAY" make freebsd-install
```

If `$MAIN_TREE` already exists from a prior check, update it cleanly with
`git -C "$MAIN_TREE" checkout --detach "$MAIN_REF"`, and pass `-f` to
`scripts/freebsd/install-kernel.py` if recreating a stale overlay.  Boot
`$MAIN_OVERLAY` with `scripts/freebsd/qemu.sh -i "$MAIN_OVERLAY"` (using a
temporary log path so the issue directory's existing logs stay untouched) and
run the reproducer via `scripts/freebsd/exec-c.sh` or
`scripts/freebsd/exec-syz.sh`.

Act strictly on the result:

- **Still reproduces on `main`**: Ground the report's crash excerpt,
  symbolized backtrace, root-cause analysis, and any optional patch on a single
  consistent tree (prefer `main` / `-CURRENT` for upstream Bugzilla reports; if
  also reproduced on a supported release or `-STABLE` branch, cite both exact
  versions and commit SHAs clearly without mixing logs from one revision with a
  diff from another).
- **Already fixed on `main`**: Identify the fixing commit
  `<sha12> ("subject")` and check whether it has already been MFC'd to the
  affected supported `stable/N` branch (for example,
  `git -C kernel/freebsd fetch --no-tags https://git.freebsd.org/src.git "+refs/heads/stable/15:refs/remotes/upstream-freebsd/stable-15"`).
  - If fixed on `main` and already MFC'd (or not eligible for MFC): **do not
    file a redundant bug report** — cite the fixing commit `<sha12> ("subject")`
    back to the user.
  - If fixed on `main` but missing an MFC to a supported `stable/N` or
    `releng/N.M` branch: tell the user plainly so they can request an MFC,
    Errata Notice, or Security Advisory referencing that `main` commit instead
    of filing a new `-CURRENT` bug.
- **Cannot fetch (offline or network restriction)**: Never claim `main` was
  verified; state plainly to the user and in the report exactly which branch
  and commit SHA were tested.

## Bugzilla Fields, Active Committers, and Version Verification

Populate every metadata field from live workspace inspection — never guess
commit hashes, `uname -a` strings, or committer addresses from memory:

- **Bugzilla form fields** (recorded at the top of
  `<issue-dir>/bugzilla-report.txt`):
  - **Product**: `Base System` (or `Security` for restricted security reports
    filed in Bugzilla).
  - **Component**: Match the faulting subsystem — `kern` (default for core
    kernel, VM, VFS, filesystems, networking, `netmap`, CAM, sockets, `kqueue`,
    Capsicum), `usb`, `wireless`, `bhyve`, `arm`, `bin`, or `misc`.
  - **Version**: Match the verified branch/release — `CURRENT` (when verified
    on `main`), `15.0-STABLE`, `15.1-RELEASE`, etc.  If reproduced on both a
    release and `main`, set `Version` to `CURRENT` (or the release if reporting
    a release-specific issue) and list both versions explicitly in
    `Environment:`.
  - **Hardware**: Exact tested architecture (`amd64`, `arm64`, `riscv`, `i386`,
    or `Any` when architecture-independent).
  - **Summary**: `<subsys>: <concrete failure or crash symptom>` under ~75
    characters, specific enough to serve as a mailing-list subject and Bugzilla
    index line (for example, `netmap: NULL pointer dereference in
    netmap_kqfilter() racing with registration` rather than `kernel panic`).
  - **Keywords**: Include `crash` for panics/traps (add `regression` when a
    regressing commit is proven, and `patch` only when attaching a verified
    patch to the Bugzilla ticket).
- **Discovering active maintainers and `CC` recipients**: FreeBSD does not have
  Linux's `get_maintainer.pl`, and `kernel/freebsd/MAINTAINERS` explicitly
  warns that its table can go stale.  Always check **both** advisory metadata
  and recent git history on the faulting file(s):

```bash
# Advisory maintainers, mailing lists, and Phabricator groups:
grep -i "<subsys>" kernel/freebsd/MAINTAINERS kernel/freebsd/.github/CODEOWNERS

# Active committers who recently worked on the faulting file(s):
git -C "$TARGET_TREE" shortlog -sne -n 15 -- <faulting-files>
git -C "$TARGET_TREE" log -n 15 --format="%h %ad %an <%ae> %s" \
    --date=short -- <faulting-files>
```

  Use active `<login>@FreeBSD.org` addresses from `git log` / `MAINTAINERS`
  for Bugzilla `CC` suggestions (or `To:` / `Cc:` on mailing-list emails,
  paired with the relevant subsystem list such as `freebsd-net@FreeBSD.org`,
  `freebsd-fs@FreeBSD.org`, `freebsd-wireless@FreeBSD.org`,
  `freebsd-scsi@FreeBSD.org`, `freebsd-virtualization@FreeBSD.org`,
  `freebsd-usb@FreeBSD.org`, `freebsd-arm@FreeBSD.org`, or
  `freebsd-current@FreeBSD.org`).  Separate email header addresses with `, `.
- **Version, `uname -a`, and kernel config agreement**:
  - Record the exact `uname -a` from the tested VM alongside the exact Git
    branch/tag and 12-character commit SHA (`git rev-parse --short=12 HEAD`).
  - Document the kernel configuration (`GENERIC` vs. custom config such as
    `config/freebsd/freebsd.config` enabling `KASAN`, `DIAGNOSTIC`,
    `INVARIANTS`, `WITNESS`, `TCPHPTS`, `RATELIMIT`).  State clearly whether
    the crash requires debug/sanitizer options (`INVARIANTS`, `WITNESS`,
    `KASAN` — note that `-CURRENT` `GENERIC` enables `INVARIANTS` and `WITNESS`
    while `-RELEASE` `GENERIC` disables them) or triggers unconditionally on
    stock `-RELEASE` `GENERIC`.
  - Ensure the tested revision agrees with the symbolized `KDB: stack
    backtrace:` output produced by `scripts/freebsd/symbolize.sh` (or
    `./syzkaller/bin/syz-symbolize -os=freebsd -arch=amd64 -kernel_obj=...
    -kernel_src=...`) against the matching unstripped `kernel.full`.
- **Trimmed crash excerpt**: Keep the faulting trap/panic header (`Fatal trap
  12: ...`, `fault virtual address`, `fault code`, symbolized `instruction
  pointer`, `panic: ...`) and causal `KDB: stack backtrace:` frames, stripping
  `\r`, ANSI escape codes, host-specific paths (keep paths tree-relative such
  as `sys/dev/netmap/netmap_freebsd.c:1473`), and noisy register/boot dumps
  (attach the full `kernel.log` separately).  Spot-check non-subsystem frames
  against `$TARGET_TREE`.
- **Trigger and privilege**: State plainly how the bug is triggered and what
  privilege, device permission, or setup it requires (for example, unprivileged
  syscall, root/wheel access to `/dev/netmap` or `/dev/pass0`, `mdconfig` +
  mounting a crafted filesystem image, or a loaded module / non-default
  sysctl).

## Writing the Root Cause

FreeBSD strongly enforces **human accountability** in bug reports and rejects
raw, unverified LLM dumps.  Always verify every file path, line number, struct
field, lock name, and call path directly in live source before drafting, while
keeping the **written prose** concise and free of source-line or example noise.

When an LLM assisted with investigation or drafting, open the root-cause prose
with this exact disclosure paragraph:

```text
Following is the root cause analysis.  Note that the analysis was performed with the assistance of an LLM, and we have tried our best to ensure its accuracy.
```

Keep the root-cause analysis short, direct, and mechanism-focused:

- **Follow-up Bugzilla RCA comments (`<issue-dir>/rca.txt`)**:
  - **Fetch existing PR context first**: When the user gives an existing
    Bugzilla PR URL or number (`show_bug.cgi?id=<N>`), inspect the ticket and
    existing comments first (`curl -sS
    https://bugs.freebsd.org/bugzilla/rest/bug/<N>/comment`) so the comment
    complements prior discussion, avoids repeating the initial report, and
    excludes unrelated sibling bugs from multi-bug patches.
  - **Pure root cause + brief fix direction only**: Omit `Impact`,
    `Verification` (including extra `-CURRENT` panic stack traces), `How to
    Reproduce`, attachment lists, and extra section headings.  Aim for roughly
    five to seven short paragraphs: the broken invariant or subsystem
    constraint, the causal chain leading to the reported fault, and one closing
    sentence summarizing the fix direction.
  - **One unwrapped line per paragraph (<=500 columns)**: Do not manually wrap
    Bugzilla prose at 72–75 columns; write each paragraph as a single line so
    Bugzilla's web UI soft-wraps cleanly and remains easy to edit, and keep
    each paragraph at **<=500 columns (characters)** (split or tighten any
    longer paragraph at a natural logical boundary).
- **New Bugzilla reports and emails (`bugzilla-report.txt`,
  `security-report.eml`, `report.eml`)**:
  - State the broken invariant and causal chain concisely without turning the
    RCA into a long essay.  Keep `Impact` brief (and include it only when
    needed for a new report or security disclosure; omit `Impact` and
    `Verification` from follow-up `rca.txt` comments).
  - For plain-text emails (`security-report.eml`, `report.eml`), wrap prose at
    72–75 columns and keep each paragraph to at most five wrapped lines; for
    Bugzilla web text (`bugzilla-report.txt` prose and `rca.txt`), write one
    unwrapped line per paragraph and keep each paragraph at <=500 columns.

### Naming Functions and Keeping Prose General

- **Cite function names, struct fields, and flag/macro names — not file paths
  or line numbers.**  Verify exact `sys/...:LINE` locations in live source, but
  omit file paths and line numbers from the RCA prose: line numbers drift
  across `main` and `releng/*`, require noisy version caveats, and maintainers
  search directly by function name.  (Keep tree-relative `sys/...:line` frames
  only inside symbolized `KDB: stack backtrace:` crash excerpts.)
- **Explain the general cause without listing specific trigger examples.**
  Describe the broken check, missing clamp, lock gap, or accounting flaw
  directly; omit raw fuzzing opcodes (for example, `0x299f`), specific test
  argument values, lists of alternative trigger paths, and commit hashes unless
  a single regressing commit is the sole explanation.
- **Name only the functions that carry a step of the story.**  Drop generic
  syscall and VFS dispatch wrappers (`amd64_syscall()`, `devfs_kqfilter_f()`,
  `kern_kevent_generic()`) unless they carry a causal lock or check.
- **Prefer plain action verbs over subsystem noun-stacks.**  Explain any
  FreeBSD-specific primitive (`NMG_LOCK()`, `NET_EPOCH`, `VOP_LOCK`, CAM CCB,
  UMA zone) briefly in plain words if it is not obvious from context.

## Compressing Without Breaking the Claim

Re-read the faulting function in `$TARGET_TREE` after every tightening pass and
guard against four recurring errors:

- **Dropping a precondition turns a true claim into a falsehood.**  Always keep
  required conditions intact (such as `SMP >= 2`, `INVARIANTS` / `WITNESS` /
  `KASAN`, root access to a device node, or a non-default sysctl).
- **Reordering sentences reverses the source mechanism.**  Check the exact
  ordering of lock acquires/releases, memory barriers, pointer publications,
  and frees against the source code.
- **Swapping thread subjects in races or lock order reversals (LORs).**  In
  multi-thread crashes, check every sentence's subject against the captured
  stack traces so the lock holder's call path is never attributed to the
  crashing or blocked victim thread.
- **Elliptical fragments stop parsing.**  Keep complete sentences and intact
  connectives ("so", "because", "meanwhile") after shortening prose.

## Reproduction Steps, Attachments, and Formatting Mechanics

Follow FreeBSD's *Writing FreeBSD Problem Reports* conventions closely:

- **How to Reproduce**: Provide minimal, copy-pasteable commands that work on
  FreeBSD (for example, `cc -O2 -pthread repro.c -o repro && ./repro`,
  `kldload <module>`, or `mdconfig -a -t vnode -f crafted.img` + `mount`).
  Attach large reproducers (`repro.c`, `repro.syz`, crafted images, custom
  kernel configs) via Bugzilla's **Add an attachment** button rather than
  pasting hundreds of lines into the Description box; paste inline only when
  the reproducer is short (under ~40 lines) and clean.
- **Optional Fix / Workaround**: Include a `Fix / Workaround:` note only if you
  have a **verified** fix (built with `make freebsd`, installed with
  `make freebsd-install`, and tested against the reproducer) or a verified
  workaround — per FreeBSD guidelines, never speculate blindly.
  - When submitting a verified patch **through Bugzilla** (rather than
    Phabricator or GitHub PR), upload the `git format-patch` file as a
    `text/plain` attachment and **tick the `[patch]` checkbox** (click "Show
    Advanced Fields" on the attachment page if hidden).  Remember FreeBSD's
    one-channel rule: do not upload a patch to Bugzilla *and* simultaneously
    open a Phabricator review or GitHub PR for the same patch unless a
    committer asks.
  - For a short verified diff embedded inside a private `security-report.eml`
    or mailing-list `report.eml`, splice raw `git diff` directly (preserving
    literal tabs verified with `cat -A` and `git apply --check`), omitting
    build and `syz-crush` test-loop prose from the email body.
- **Plain-text mechanics (critical for FreeBSD Bugzilla and mailing lists)**:
  - **FreeBSD Bugzilla does not parse Markdown.**  Never put `###` Markdown
    headings, `**bold**`, `- [ ]` checkboxes, or triple-backtick ```` ``` ````
    code fences into `<issue-dir>/rca.txt`, `<issue-dir>/bugzilla-report.txt`,
    `<issue-dir>/security-report.eml`, or `<issue-dir>/report.eml` — they
    render as literal raw characters.  For new Bugzilla reports or emails, use
    plain-text section headers (`Description:`, `Environment:`,
    `Crash Excerpt:`, `Root Cause Analysis:`, `How to Reproduce:`,
    `Attachments:`) and indentation instead; for follow-up `rca.txt` comments,
    omit section headers altogether.
  - **No `---` dividers inside email bodies** (which `git am` treats as
    end-of-message).
  - **Match wrapping to the target channel**:
    - **Bugzilla web forms and comments (`rca.txt`, `bugzilla-report.txt`
      prose)**: write **one unwrapped line per paragraph** so Bugzilla
      soft-wraps cleanly without ragged hard line breaks, and keep each
      paragraph at **<=500 columns (characters)** (split or tighten longer
      paragraphs).
    - **Plain-text emails (`security-report.eml`, `report.eml`)**: wrap prose
      at 72–75 columns and keep every prose paragraph at most five wrapped
      lines.
    - Keep consistent person (`we`/`our` or `I`/`my`) and use two spaces after
      sentence-ending full stops.
  - **Prefer native Bugzilla attachments** over external links for `repro.c`,
    `freebsd.config`, full `kernel.log`, and optional `.patch` files.  Use an
    external link (with an explicit `[TODO: artifact URL]` placeholder until
    supplied — never invent URLs) only when an artifact exceeds Bugzilla's
    attachment limit or when sending plain-text mailing-list mail.

## Skeleton Templates

### Follow-Up Bugzilla RCA Comment (`<issue-dir>/rca.txt`)

```text
Following is the root cause analysis.  Note that the analysis was performed with the assistance of an LLM, and we have tried our best to ensure its accuracy.

<One unwrapped paragraph (<=500 columns) stating the relevant subsystem invariant or hardware/locking constraint, naming only key functions and struct fields.>

<One to three short unwrapped paragraphs (<=500 columns each) tracing the missing check, accounting error, lock gap, or lifetime bug directly to the reported failure — function names and struct/flag names only; no file paths/line numbers, no raw opcode or trigger examples, no Impact/Verification sections.>

<One short unwrapped sentence summarizing the fix direction.>
```

### Bugzilla Problem Report (`<issue-dir>/bugzilla-report.txt`)

```text
=== Bugzilla Form Fields ===
Product:     Base System
Component:   kern
Version:     CURRENT
Hardware:    amd64
Summary:     <subsys>: <concise concrete failure or crash symptom>
Keywords:    crash
Suggested CC: <committer1>@FreeBSD.org, <committer2>@FreeBSD.org

=== Description (paste as plain text into Bugzilla) ===
Description:
We are reporting a <issue class> in the FreeBSD <subsystem> subsystem, reproducible on FreeBSD main (-CURRENT, commit <main-sha12>)<optional: and FreeBSD <release> (commit <rel-sha12>)>.

The issue is triggered by <operation / syscall / ioctl / crafted input> and requires <privilege or configuration requirement>.

Environment:
- uname -a: <exact uname -a output from tested VM>
- Tested commit: <branch/tag> (<sha12>)
- Kernel config: GENERIC (or attached freebsd.config; list non-default
  options such as KASAN, DIAGNOSTIC, INVARIANTS, WITNESS)
- Architecture / VM: amd64 (QEMU/KVM, 2 vCPUs, 2048 MB RAM)

Crash Excerpt:
<trimmed, CR-free, ANSI-free, symbolized Fatal trap / panic + KDB trace
with tree-relative sys/... paths>

Root Cause Analysis:
Following is the root cause analysis.  Note that the analysis was performed with the assistance of an LLM, and we have tried our best to ensure its accuracy.

<Short unwrapped cause paragraph(s) using function names and struct/flag names only, without file/line clutter or specific trigger examples.>

<Optional brief unwrapped impact sentence if needed for a new PR.>

How to Reproduce:
Download the attached repro.c on a FreeBSD <arch> system and run:

    cc -O2 -pthread repro.c -o repro
    ./repro

<Note any required kldload, mdconfig, sysctl, or root privilege.>

Attachments to Upload:
- repro.c (standalone C reproducer)
- freebsd.config (omit if stock GENERIC)
- kernel.log (full serial console log and symbolized KDB trace)
- <optional: v1-0001-<subject>.patch, marked [patch] ONLY if submitting
  the fix via Bugzilla instead of Phabricator/GitHub>
```

### Private Security Disclosure (`<issue-dir>/security-report.eml`)

```text
To: secteam@FreeBSD.org
Subject: [Security] <subsys>: <concise vulnerability summary>

Note: Encrypt with the FreeBSD Security Officer OpenPGP key and send to
security-officer@FreeBSD.org when high confidentiality is required.

Hi FreeBSD Security Team,

We are privately reporting a potential security vulnerability in the
FreeBSD <subsystem> subsystem affecting <supported release(s) / main
commit <sha12>>.

<Trigger, privilege/reach (e.g., unprivileged local user or remote
packet), and concrete security impact in <=5 wrapped lines.>

Environment:
<uname -a, tested commit(s), kernel config>

Crash Excerpt:
<trimmed symbolized crash report>

Root Cause Analysis:
Following is the root cause analysis.  Note that the analysis was
performed with the assistance of an LLM, and we have tried our best to
ensure its accuracy.

<Concise cause and security-impact paragraphs in <=5 wrapped lines at
72-75 columns, citing function names and struct/flag names without
file/line or trigger-example clutter.>

How to Reproduce:
<Minimal steps + attached PoC reproducer.>

<Optional verified fix diff (tab-preserved, git apply --check verified)
if ready; omit if unverified.>

Best regards,
<Your Name>
```

## Hand-Off to `freebsd-patch` After Filing

Once the Bugzilla Problem Report is filed:

- Capture the assigned Bugzilla PR number (`https://bugs.freebsd.org/bugzilla/show_bug.cgi?id=<number>`)
  and place `PR:		<number>` in the commit message trailers in
  `freebsd-patch`.
- Submit the patch through **only one** FreeBSD review channel (per
  `CONTRIBUTING.md`): attach the `git format-patch` file to the Bugzilla PR
  with `[patch]` checked, OR open a Phabricator Differential Revision
  (`reviews.freebsd.org`) referencing `PR: <number>`, OR open a small,
  ready-to-land GitHub PR on `freebsd/freebsd-src` referencing `PR: <number>`.
- For security vulnerabilities reported privately to `secteam@FreeBSD.org`, keep
  all follow-up patches private with the Security Team until coordinated
  disclosure.

## Audit Checklist

- Security sensitivity was triaged first: vulnerabilities affecting supported
  releases were routed privately to `secteam@FreeBSD.org` /
  `security-officer@FreeBSD.org` (`security-report.eml`), never to a public
  Bugzilla PR, mailing list, Phabricator review, or GitHub PR.
- Vendor upstream check was performed (`git log --merges`) for any faulting
  file under `sys/contrib/`, `contrib/`, `crypto/`, `sys/crypto/`, or
  `sys/cddl/`.
- Upstream FreeBSD `main` (`-CURRENT`) was fetched and verified to confirm the
  bug is still unfixed there (or an already-fixed `main` commit `<sha12>` and
  its `stable/N` MFC status were reported instead of filing a duplicate bug),
  and Bugzilla was checked for duplicates.
- Bugzilla metadata (`Product`, `Component`, `Version`, `Hardware`, `Summary`,
  `Keywords`, `Suggested CC`) was grounded on live inspection (`uname -a`,
  `MAINTAINERS`, `.github/CODEOWNERS`, and `git log` on the faulting files),
  not guessed from memory.
- Tested branch/commit SHA, `uname -a`, kernel config (`GENERIC` vs.
  `KASAN`/`INVARIANTS`/`WITNESS`/`DIAGNOSTIC`), and symbolized `KDB: stack
  backtrace:` frames (`sys/...:line` from matching `kernel.full`) all agree
  with zero host-specific paths or mixed revisions.
- Trigger mechanism and privilege/configuration requirements are stated
  plainly.
- For follow-up Bugzilla RCA comments (`<issue-dir>/rca.txt`), existing PR
  comments were fetched via the Bugzilla REST API first so the comment aligns
  with prior discussion and excludes unrelated sibling bugs.
- Root-cause prose opens with the standard LLM-assistance disclosure when LLM-
  assisted, stays concise and mechanism-focused (citing function names and
  struct/flag names without `sys/...:LINE` clutter or specific trigger/opcode
  examples), preserves all preconditions, verifies every thread subject in
  races/LORs, and omits `Impact`, `Verification`, and `How to Reproduce` in
  follow-up `rca.txt` comments.
- Formatting is strictly Bugzilla- and email-safe plain text: zero Markdown
  `###` headings, `**bold**`, checkboxes, ```` ``` ```` fences, ANSI escapes,
  `\r` characters, or email-body `---` separators; Bugzilla web prose
  (`rca.txt` and `bugzilla-report.txt`) uses one unwrapped line per paragraph
  with each paragraph <=500 columns (characters), while email drafts
  (`security-report.eml` and `report.eml`) wrap at 72–75 columns (at most five
  wrapped lines per paragraph).
- Person (`we`/`our` or `I`/`my`) is consistent throughout, with two spaces
  after sentence-ending full stops.
- Large reproducers, custom configs, full `kernel.log`, and any Bugzilla patch
  are listed as attachments (with `[patch]` checkbox guidance) rather than
  pasted as walls of text, and any embedded diff uses literal tabs (`^I` in
  `cat -A`), passes `git apply --check`, and was actually built, installed,
  and verified.
- No invented PR numbers, commit SHAs, committer handles, or URLs; any
  remaining placeholders or unverified checks (such as offline `main` fetch)
  are called out explicitly at hand-off.
