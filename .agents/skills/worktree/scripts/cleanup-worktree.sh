#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: cleanup-worktree.sh <worktree-path-or-branch> [options]

Safely remove a git worktree (and optionally delete its local branch).

Options:
  --delete-branch    Delete the local branch after removing the worktree
  --force            Remove even with uncommitted changes (also uses branch -D)
  -h, --help         Show this help message
EOF
}

die() {
  echo "Error: $*" >&2
  exit 1
}

canon_dir() {
  (cd "$1" && pwd -P)
}

TARGET=""
DELETE_BRANCH=0
FORCE=0

while [[ $# -gt 0 ]]; do
  case "$1" in
    --delete-branch)
      DELETE_BRANCH=1
      shift
      ;;
    --force)
      FORCE=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    --)
      shift
      break
      ;;
    -*)
      die "Unknown option: $1"
      ;;
    *)
      if [[ -z "$TARGET" ]]; then
        TARGET="$1"
      else
        die "Unexpected positional argument: $1"
      fi
      shift
      ;;
  esac
done

if [[ -z "$TARGET" && $# -gt 0 ]]; then
  TARGET="$1"
  shift
fi

[[ $# -eq 0 ]] || die "Unexpected extra arguments: $*"
[[ -n "$TARGET" ]] || { usage >&2; die "Worktree path or branch name is required"; }

git rev-parse --is-inside-work-tree >/dev/null 2>&1 || die "Not inside a git repository"

MAIN_ROOT="$(git worktree list --porcelain | awk '/^worktree /{print substr($0, 10); exit}')"
[[ -n "$MAIN_ROOT" && -d "$MAIN_ROOT" ]] || die "Failed to locate main repository root"
MAIN_ROOT="$(canon_dir "$MAIN_ROOT")"

TARGET_ABS=""
if [[ -d "$TARGET" ]]; then
  TARGET_ABS="$(canon_dir "$TARGET")"
elif [[ "$TARGET" != /* && -d "$MAIN_ROOT/$TARGET" ]]; then
  TARGET_ABS="$(canon_dir "$MAIN_ROOT/$TARGET")"
fi

MATCH_PATH=""
MATCH_BRANCH=""
cur_wt=""
cur_branch=""

check_record() {
  [[ -n "$cur_wt" ]] || return 0
  local wt_canon="$cur_wt"
  if [[ -d "$cur_wt" ]]; then
    wt_canon="$(canon_dir "$cur_wt")"
  fi
  if [[ -n "$TARGET_ABS" && "$wt_canon" == "$TARGET_ABS" ]]; then
    MATCH_PATH="$wt_canon"
    MATCH_BRANCH="$cur_branch"
  elif [[ "$cur_branch" == "$TARGET" || "$cur_branch" == "${TARGET#refs/heads/}" ]]; then
    MATCH_PATH="$wt_canon"
    MATCH_BRANCH="$cur_branch"
  fi
}

while IFS= read -r line || [[ -n "$line" ]]; do
  if [[ -z "$line" ]]; then
    check_record
    cur_wt=""
    cur_branch=""
  elif [[ "$line" == worktree\ * ]]; then
    cur_wt="${line#worktree }"
  elif [[ "$line" == branch\ * ]]; then
    cur_branch="${line#branch refs/heads/}"
  fi
done < <(git -C "$MAIN_ROOT" worktree list --porcelain)
check_record

[[ -n "$MATCH_PATH" ]] || die "No active worktree matches '$TARGET'"
[[ "$MATCH_PATH" != "$MAIN_ROOT" ]] || die "Refusing to remove the main repository checkout: $MAIN_ROOT"

# Avoid running removal from inside the directory being removed.
CUR_PWD="$(pwd -P)"
if [[ "$CUR_PWD" == "$MATCH_PATH" || "$CUR_PWD" == "$MATCH_PATH/"* ]]; then
  cd "$MAIN_ROOT"
fi

if [[ "$FORCE" -eq 0 && -d "$MATCH_PATH" ]]; then
  if [[ -n "$(git -C "$MATCH_PATH" status --porcelain)" ]]; then
    die "Worktree has uncommitted changes: $MATCH_PATH (commit/stash first or pass --force)"
  fi
fi

HAS_INIT_SUBMODULE=0
if [[ -d "$MATCH_PATH" && -f "$MATCH_PATH/.gitmodules" ]]; then
  while IFS= read -r sub_entry; do
    sub_path="${sub_entry#* }"
    [[ -n "$sub_path" ]] || continue
    wt_sub="$MATCH_PATH/$sub_path"
    main_sub="$MAIN_ROOT/$sub_path"
    if [[ -e "$wt_sub/.git" ]]; then
      wt_sub_canon="$(canon_dir "$wt_sub")"
      if [[ "$FORCE" -eq 0 && -n "$(git -C "$wt_sub_canon" status --porcelain)" ]]; then
        die "Submodule '$sub_path' in worktree has uncommitted changes (pass --force to discard)"
      fi
      # Check if the submodule checkout is a linked worktree of the main checkout's submodule.
      if [[ -e "$main_sub/.git" ]] && git -C "$main_sub" worktree list --porcelain 2>/dev/null \
        | awk '/^worktree /{print substr($0, 10)}' | grep -Fxq "$wt_sub_canon"; then
        if [[ "$FORCE" -eq 1 ]]; then
          git -C "$main_sub" worktree remove --force "$wt_sub_canon" >/dev/null
        else
          git -C "$main_sub" worktree remove "$wt_sub_canon" >/dev/null
        fi
        mkdir -p "$wt_sub_canon"
      else
        HAS_INIT_SUBMODULE=1
      fi
    fi
  done < <(git -C "$MATCH_PATH" config --file .gitmodules --get-regexp '^submodule\..*\.path$' || true)
fi

if [[ "$FORCE" -eq 1 || "$HAS_INIT_SUBMODULE" -eq 1 ]]; then
  git -C "$MAIN_ROOT" worktree remove --force "$MATCH_PATH"
else
  git -C "$MAIN_ROOT" worktree remove "$MATCH_PATH"
fi

git -C "$MAIN_ROOT" worktree prune

echo "REMOVED_WORKTREE=$MATCH_PATH"

if [[ "$DELETE_BRANCH" -eq 1 && -n "$MATCH_BRANCH" ]]; then
  if [[ "$FORCE" -eq 1 ]]; then
    git -C "$MAIN_ROOT" branch -D "$MATCH_BRANCH"
  else
    git -C "$MAIN_ROOT" branch -d "$MATCH_BRANCH"
  fi
  echo "DELETED_BRANCH=$MATCH_BRANCH"
fi
