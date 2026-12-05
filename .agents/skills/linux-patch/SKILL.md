---
name: linux-patch
description: >-
  Diagnose, patch, build, validate, write upstream commit messages for, and
  export Linux kernel patch files (vN-0001-<subject>.patch). Use when asked to
  fix a Linux kernel bug (syzkaller/syzbot reports, KASAN/KCSAN/KMSAN/UBSAN
  splats, lockdep warnings, hangs, UAFs, NULL dereferences, races, or
  regressions), verify the fix with `make linux` and `./syzkaller/bin/syz-crush`
  or QEMU (`scripts/linux/qemu.sh` + `exec-c.sh`/`exec-syz.sh`), craft or audit
  the commit log and trailers (`Fixes:`, `Closes:`, `Cc: stable`, `Assisted-by:`,
  `Signed-off-by:`), run `scripts/checkpatch.pl --strict`, and export patches
  via `git format-patch --base=...`.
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
  rules for the five-paragraph upstream commit message, impact/reach/provenance
  justification, accuracy traps, `Fixes:` history verification, `checkpatch.pl`
  edge cases, multi-revision changelogs, and a complete worked example.
- [verify_kernel_fix.sh](./scripts/verify_kernel_fix.sh): Single-command helper
  that runs `make linux` followed by either `./syzkaller/bin/syz-crush` or an
  isolated single-VM QEMU reproduction check.

## Workflow

### Preserve the Bug Signal and Confirm Root Cause

- Identify the crash title, report class, faulting subsystem, symbolized stack
  trace, reproducer (`repro.c` / `repro.syz`), and `.config` artifacts before
  editing `kernel/linux`.
- Treat syzkaller titles and stack traces as a *signal*, not proof of root
  cause.  Read the source at the exact crashing commit and pinpoint the line
  that produces or consumes the unvalidated or racy state.
- Treat everything read from a crafted filesystem image, network packet, device
  descriptor, or userspace pointer as attacker-controlled: determine which
  field is unvalidated, what range it can take, and which consumer misuses it.
- Search the touched subsystem in `kernel/linux` for existing validation,
  locking (`lockdep`, RCU), reference-counting, memory-allocation (`GFP_KERNEL`
  vs. `GFP_ATOMIC`), and error-unwind patterns before writing code.  Match them.

### Patch Conservatively

- Write the smallest change that closes the proven hole.  Avoid drive-by
  cleanups, renames outside the failing path, or behavior changes the bug does
  not justify.
- Preserve UAPI/ABI contracts, lock ordering, RCU grace-period rules, reference
  ownership, and error paths.

### Build and Validate Every Patch

Run the kernel build and reproduction check from the workspace root with a
generous timeout (or in the background):

```bash
make linux
./syzkaller/bin/syz-crush -config repro/repro.cfg <repro-log-or-prog>
```

Or use the bundled validation helper for either `syz-crush` or single-VM QEMU
verification:

```bash
# Statistical multi-VM verification via syz-crush:
bash .agents/skills/linux-patch/scripts/verify_kernel_fix.sh \
    -config repro/repro.cfg repro/repro.syz

# Single-VM QEMU boot + C or syz reproducer verification:
bash .agents/skills/linux-patch/scripts/verify_kernel_fix.sh \
    --repro repro/repro.c
```

For interactive single-VM debugging (`-g` GDB stub, custom ports, symbolization),
pair `scripts/linux/qemu.sh` with `scripts/linux/exec-c.sh`,
`scripts/linux/exec-syz.sh`, and `scripts/linux/symbolize.sh`.  When using
`syz-crush` (template at `config/linux/repro.cfg`), verify that `vm.kernel`
points to the `bzImage` just built and `kernel_obj` points to `kernel/linux`.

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
drafting or auditing the commit message.  Aim for **five paragraphs (~30–40
body lines)** wrapped at **≤75 columns** (including tab-expanded code excerpts),
in this order:

- **Subject**: `subsys: <imperative phrase>`, under 75 characters, no trailing
  period, naming the code change rather than the crash symptom, and kept
  **byte-identical across revisions**.
- **The assumption + verbatim code excerpt**: Orient a stranger to what the
  subsystem is doing in plain language, state what the code assumes, and quote
  the exact 1–4 source lines (indented with tabs so 8-space expansion stays
  ≤75 columns) that rely on that assumption.
- **Why the assumption fails**: Name the unvalidated on-disk/userspace field
  (or regressing commit cited as `commit <sha12> ("subject")`), the helper that
  consumes or miscomputes it, and the concrete mechanism and numbers that
  produce the bad state (without replaying reproducer trivia or stack dumps).
- **User-visible impact, reach, provenance, and `Cc: stable`**: State what
  happens on a production kernel without sanitisers (crash, memory corruption,
  data loss, permanent lock/directory hang), what privilege or setup is needed
  (`CAP_SYS_ADMIN` mount vs. unprivileged syscall), where the bug was found
  (our syzkaller run vs. production, and that a reproducer is in the report),
  and — when `Cc: stable@vger.kernel.org` is present — why stable trees want
  it.  Correct misleading sanitiser titles (e.g., linear OOB landing on a freed
  page reported as UAF) in one sentence here.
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
  - `Cc: stable@vger.kernel.org` — when justified in the commit body.
  - `Assisted-by: <Tool>:<model>` — disclosing the assisting tool and model.
  - `Signed-off-by: Name <email>` — matching the human author's git identity.

### Run `checkpatch.pl` and Export `vN-0001-<subject>.patch`

Commit the verified fix on a dedicated branch in `kernel/linux` and export the
patch into the target issue's working directory (`<issue-dir>`, such as
`.workdir/linux/issue-analysis/<hash>/`) with `--base` so reviewers and CI know
the exact base commit:

```bash
ISSUE_DIR="$(realpath <issue-dir>)"
git -C kernel/linux checkout -B fix/<topic>
git -C kernel/linux commit -F commit.txt -- <files>
git -C kernel/linux format-patch --base=<base-sha> -v 1 \
    -o "$ISSUE_DIR" -1
(cd kernel/linux && ./scripts/checkpatch.pl --strict \
    "$ISSUE_DIR"/v1-0001-*.patch)
```

- Always run `checkpatch.pl --strict` **from inside `kernel/linux`** so it can
  resolve `Fixes:` commit IDs without emitting spurious `Unknown commit id`
  warnings.  (If the target kernel's `@signature_tags` does not yet list
  `Assisted-by:`, re-verify with `--ignore BAD_SIGN_OFF` to confirm zero other
  errors, warnings, or checks, and note that explicitly at hand-off.)
- Export each revision as `<issue-dir>/vN-0001-<subject>.patch` inside the
  issue working directory (alongside `<issue-dir>/report.eml` from
  `linux-bug-report-email`, keeping older `v1`, `v2`, ... files intact) unless
  the user asks for another output path.  For `v2+`, place a `Changes in vN:`
  changelog **below the `---` separator** (newest first, with version-pinned
  `elixir.bootlin.com` links when referencing code) so revision notes stay out
  of git history.
- If the commit message or diff changes after exporting, re-export immediately
  (and re-run `make linux` + verification if any code changed) so the `.patch`
  file never drifts from `kernel/linux`.
- Send each patch revision as a **new top-level thread** to the `M:` maintainer
  and `L:` list from `MAINTAINERS`, never as a reply to the bug report or a
  prior patch thread.

## Patch Delivery Checklist

- Root cause confirmed in `kernel/linux` source; fix is minimal and matches
  subsystem locking, RCU, allocation-context, and lifetime conventions.
- `make linux` succeeded after the final code change.
- `./syzkaller/bin/syz-crush` or QEMU single-VM reproduction ran against the
  freshly built `bzImage` and no longer triggered the bug.
- Commit message follows the five-paragraph ≤75-column shape in
  [commit-message-guide.md](./references/commit-message-guide.md), with
  verbatim code excerpt, impact/reach/provenance, justified `Cc: stable`, and
  `Fixes:` verified against `<sha>^`.
- Every trailer sits on its own line with `Signed-off-by:` last, no invented
  `Closes:` link, and any `TODO-lore-link` placeholder called out plainly.
- `scripts/checkpatch.pl --strict` was run from inside `kernel/linux` on the
  exported `vN-0001-<subject>.patch`.
- Hand-off states the verdict in the first line, files changed, plain-language
  root cause, exact `make linux` / `checkpatch.pl` / reproducer status (with
  duration), remaining placeholders, and anything left unverified.
