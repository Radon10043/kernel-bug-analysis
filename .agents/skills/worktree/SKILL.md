---
name: worktree
description: >-
  Develop features, fixes, or refactors inside an isolated git worktree branch
  and automatically push the branch and submit a pull request for review once
  verification passes. Use when the user invokes the worktree skill or asks to
  develop changes in an isolated worktree environment and open a PR upon
  completion.
---

# Isolated Git Worktree Development & PR Submission

Execute end-to-end development inside an isolated `git worktree` under `.workdir/worktrees/` so the main checkout remains untouched, then verify changes, commit atomically, push the feature branch, and submit a pull request for user review.

## Isolation & Safety Guardrails

- **Never modify task files in the main checkout**: Every `read_file`, `write_file`, and `edit_file` call for project changes must target `<WORKTREE_PATH>/...`, not `<MAIN_ROOT>/...`.
- **Anchor every shell command inside `<WORKTREE_PATH>`**: Remember each command starts in a fresh shell; always run builds, tests, linters, and git operations via `cd "<WORKTREE_PATH>" && ...` or `git -C "<WORKTREE_PATH>" ...`.
- **Leave main checkout WIP untouched**: Never stash, reset, checkout, or discard dirty files or local commits in `<MAIN_ROOT>`.
- **Protect default branches**: Never commit directly to, push to, or force-push `main`, `master`, or the repository default branch. Only push the dedicated task branch created for the worktree.
- **Follow repository guidelines**: Read and apply any `AGENTS.md` or `CLAUDE.md` present inside `<WORKTREE_PATH>` (atomic `[LOC]: [BRIEF]` commits, 80-column line wrapping, no numbered lists or headings in docs/skills/comments/`--help`, and verification rules). Invoking this skill authorizes pushing the task branch and opening a PR for review once local verification passes.
- **Avoid interactive git hangs**: Prefix remote git commands (`fetch`, `push`) with `GIT_TERMINAL_PROMPT=0`.

## Creating the Isolated Worktree

Choose a concise, descriptive topic branch name (for example `feat/<slug>`, `fix/<slug>`, `docs/<slug>`, or `refactor/<slug>`), then run [setup-worktree.sh](./scripts/setup-worktree.sh) from `<MAIN_ROOT>` (or any subdirectory in the repo):

```bash
bash .agents/skills/worktree/scripts/setup-worktree.sh "<branch-name>"
```

Useful options for [setup-worktree.sh](./scripts/setup-worktree.sh):

- Pass `--base <ref>` to branch from a specific branch, tag, or commit (defaults to the remote default branch such as `origin/main` or `origin/master` so dirty main-checkout state does not leak into the PR).
- Pass `--with-submodules` when the repository tracks git submodules; the script attaches clean local detached submodule worktrees when available instead of re-cloning over the network.
- Pass `--resume` to attach to an existing branch or reuse its active worktree (for follow-up review edits).
- Pass `--no-fetch` when operating offline or when remote fetches are intentionally skipped.

Validate worktree setup before writing any code:

- Capture `MAIN_ROOT`, `WORKTREE_PATH`, `BRANCH`, `BASE_BRANCH`, `BASE_REF`, and `REMOTE` from the script output.
- Confirm `git -C "<WORKTREE_PATH>" status -sb` shows `## <BRANCH>` with a clean working tree and `git worktree list` includes `<WORKTREE_PATH>`.

## Developing & Verifying Inside the Worktree

Perform all investigation, edits, and verification checks strictly within `<WORKTREE_PATH>`:

- Inspect project conventions (`AGENTS.md`, `CLAUDE.md`, `Makefile`, `config/`, `scripts/`, `.agents/skills/`) inside `<WORKTREE_PATH>`.
- Run all relevant syntax, config, and functional checks inside `<WORKTREE_PATH>` before committing (for example `bash -n` on shell scripts, `python3 -m py_compile` on Python scripts, TOML/placeholder validation on `config/*/*.toml` and `config/*/*.cfg`, `make -n`, or end-to-end helper checks as applicable to the files changed).
- Protect untracked workspace assets in `<MAIN_ROOT>` (`kernel/*`, `image/*`, `syzkaller/`, `repro/*`, `patch/*`, `email/`): never modify or delete shared VM images, SSH keys, saved crash artifacts, or exported patches. When testing `<WORKTREE_PATH>` scripts or `Makefile` targets against shared checkouts or base images in `<MAIN_ROOT>`, pass explicit path overrides (`LINUX_SRC`, `FREEBSD_SRC`, `FREEBSD_IMAGE`, `ASTERINAS_SRC`, `ASTERINAS_IMAGE`, `RUXOS_SRC`, `-i`, `-k`, `-s`) and place temporary image overlays or logs inside `<WORKTREE_PATH>/repro/` with `-snapshot` or copy-on-write overlays (using distinct QEMU SSH/QMP/monitor ports if other VMs are running).
- Confirm `git -C "<MAIN_ROOT>" status --porcelain` was not accidentally modified by stray edits outside `<WORKTREE_PATH>`.

## Committing Changes Atomically

Stage and commit completed work inside `<WORKTREE_PATH>`:

- Inspect `git -C "<WORKTREE_PATH>" status` and `git -C "<WORKTREE_PATH>" diff` to ensure only intended changes are included and no temporary logs, overlays, or untracked artifacts are staged.
- Follow repository commit rules (e.g., `[LOC]: [BRIEF]` subject and 80-column wrapping in `AGENTS.md`) and ensure each commit remains self-contained and passes checks independently.
- Validate the branch state before pushing:
  - `git -C "<WORKTREE_PATH>" status --porcelain` is empty.
  - `git -C "<WORKTREE_PATH>" rev-list --count "<BASE_REF>..HEAD"` is greater than `0`.
  - `git -C "<WORKTREE_PATH>" log --oneline -n 5` shows the exact commits intended for review.

## Pushing & Submitting the Pull Request

Once commits and verification in `<WORKTREE_PATH>` succeed, push the branch and open a PR against `<BASE_BRANCH>`:

- Check if `<REMOTE>/<BASE_BRANCH>` advanced while developing (`GIT_TERMINAL_PROMPT=0 git -C "<WORKTREE_PATH>" fetch "<REMOTE>" "<BASE_BRANCH>"` if online). If new upstream commits exist and rebasing is clean, rebase onto `<REMOTE>/<BASE_BRANCH>` and re-run verification before pushing; if offline or if conflicts require user judgment, keep the verified branch intact and note the base state.
- Push only the feature branch:

```bash
GIT_TERMINAL_PROMPT=0 git -C "<WORKTREE_PATH>" push -u "<REMOTE>" "<BRANCH>"
```

- If `fetch` or `push` fails with `could not read Username` / `terminal prompts disabled` on an HTTPS GitHub remote while `gh auth status` is authenticated (common inside containers whose default git credential helper requires an IDE socket), retry using `gh` as the credential helper for that host:

```bash
GIT_TERMINAL_PROMPT=0 git -C "<WORKTREE_PATH>" -c "credential.https://<host>.helper=!gh auth git-credential" push -u "<REMOTE>" "<BRANCH>"
```

- If push is blocked by sandboxed GitHub permissions (`permissioned-github`), request the matching `git.create` (new remote branch) or `git.update` (existing remote branch) grant and retry; if push fails due to missing credentials or network restrictions, stop and report the exact error, branch name, and commit SHAs.
- Derive `<owner>/<repo>` from `git -C "<WORKTREE_PATH>" remote get-url "<REMOTE>"` (stripping `.git` and handling both HTTPS and SSH URLs).
- Prefer the GitHub CLI (`gh`) to check for an existing PR and create one if missing (when `permissioned-github` is active, always pass `-R "<owner>/<repo>"` and never pipe or redirect `gh` output):

```bash
gh pr list -R "<owner>/<repo>" --head "<BRANCH>" --state open
gh pr create -R "<owner>/<repo>" --base "<BASE_BRANCH>" --head "<BRANCH>" --title "<pr-title>" --body "<pr-body>"
```

- Structure the PR body concisely:
  - **Summary**: what changed and why.
  - **Commits**: brief list of commits when submitting multiple atomic commits.
  - **Verification**: exact commands executed inside `<WORKTREE_PATH>` and their observed outcomes.
- Handle missing or unauthenticated `gh` gracefully:
  - If `permissioned-github` restricts direct API access, do **not** bypass it with `curl` or scripts; stop and tell the user why `gh` is required or blocked.
  - Otherwise, if `GH_TOKEN` or `GITHUB_TOKEN` is set, submit the PR via the GitHub REST API (`POST https://api.github.com/repos/<owner>/<repo>/pulls` with `head`, `base`, `title`, and `body`) and verify the returned `html_url`.
  - If neither `gh` auth nor a token is available, leave the branch pushed on `<REMOTE>`, provide GitHub's new-PR link (`https://github.com/<owner>/<repo>/pull/new/<BRANCH>`), and include the prepared PR title and body for one-click submission.

## Reporting, Follow-Up Review Fixes & Cleanup

- Keep `<WORKTREE_PATH>` in place after opening the PR unless the user explicitly asks to remove it immediately, so review feedback can be addressed in the same environment without rebuilding caches or dependencies.
- Report concisely to the user:
  - Worktree path (`<WORKTREE_PATH>`), feature branch (`<BRANCH>`), and target base (`<BASE_BRANCH>`).
  - Commits created (short SHAs and subjects).
  - Verification commands run inside `<WORKTREE_PATH>` and observed results.
  - Pull Request URL (or exact fallback URL/blocker if PR creation could not complete automatically).
- **Review follow-ups**: When the user requests changes on the PR, resume the same worktree with `bash .agents/skills/worktree/scripts/setup-worktree.sh "<BRANCH>" --resume`, apply and re-verify fixes inside `<WORKTREE_PATH>`, commit, and push to `<BRANCH>` (the existing PR updates automatically).
- **Cleanup after merge**: Run [cleanup-worktree.sh](./scripts/cleanup-worktree.sh) from `<MAIN_ROOT>` when the PR is merged or the user asks to remove the worktree, then verify with `git worktree list`:

```bash
bash .agents/skills/worktree/scripts/cleanup-worktree.sh "<WORKTREE_PATH_OR_BRANCH>" --delete-branch
```
