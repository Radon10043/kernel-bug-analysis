#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: setup-worktree.sh <branch> [options]

Create an isolated git worktree for a task branch under <repo>/.workdir/worktrees/.

Options:
  --base <ref>         Base branch or ref (default: remote default branch)
  --dir <path>         Override worktree directory path
  --resume             Attach to an existing branch or reuse its active worktree
  --with-submodules    Initialize submodules using local worktrees/references
  --no-fetch           Skip fetching the base branch from remote
  -h, --help           Show this help message
EOF
}

die() {
  echo "Error: $*" >&2
  exit 1
}

warn() {
  echo "Warning: $*" >&2
}

canon_dir() {
  (cd "$1" && pwd -P)
}

canon_path() {
  local target="$1"
  local parent base
  parent="$(dirname "$target")"
  base="$(basename "$target")"
  if [[ -d "$target" ]]; then
    canon_dir "$target"
  elif [[ -d "$parent" ]]; then
    echo "$(canon_dir "$parent")/$base"
  else
    echo "$target"
  fi
}

BRANCH=""
USER_BASE=""
USER_DIR=""
RESUME=0
WITH_SUBMODULES=0
NO_FETCH=0

while [[ $# -gt 0 ]]; do
  case "$1" in
    --base)
      [[ $# -ge 2 ]] || die "--base requires an argument"
      USER_BASE="$2"
      shift 2
      ;;
    --dir)
      [[ $# -ge 2 ]] || die "--dir requires an argument"
      USER_DIR="$2"
      shift 2
      ;;
    --resume)
      RESUME=1
      shift
      ;;
    --with-submodules)
      WITH_SUBMODULES=1
      shift
      ;;
    --no-fetch)
      NO_FETCH=1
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
      if [[ -z "$BRANCH" ]]; then
        BRANCH="$1"
      else
        die "Unexpected positional argument: $1"
      fi
      shift
      ;;
  esac
done

if [[ -z "$BRANCH" && $# -gt 0 ]]; then
  BRANCH="$1"
  shift
fi

[[ $# -eq 0 ]] || die "Unexpected extra arguments: $*"
[[ -n "$BRANCH" ]] || { usage >&2; die "Branch name is required"; }

git rev-parse --is-inside-work-tree >/dev/null 2>&1 || die "Not inside a git repository"

# Resolve the primary checkout root even when invoked from inside another worktree.
MAIN_ROOT="$(git worktree list --porcelain | awk '/^worktree /{print substr($0, 10); exit}')"
[[ -n "$MAIN_ROOT" && -d "$MAIN_ROOT" ]] || die "Failed to locate main repository root"
MAIN_ROOT="$(canon_dir "$MAIN_ROOT")"

GIT_COMMON_DIR="$(git -C "$MAIN_ROOT" rev-parse --git-common-dir)"
if [[ "$GIT_COMMON_DIR" != /* ]]; then
  GIT_COMMON_DIR="$(canon_dir "$MAIN_ROOT/$GIT_COMMON_DIR")"
else
  GIT_COMMON_DIR="$(canon_dir "$GIT_COMMON_DIR")"
fi

git check-ref-format "refs/heads/${BRANCH}" >/dev/null 2>&1 || die "Invalid git branch name: $BRANCH"

# Pick primary remote (prefer origin).
REMOTE=""
if git -C "$MAIN_ROOT" remote | grep -qx "origin"; then
  REMOTE="origin"
else
  REMOTE="$(git -C "$MAIN_ROOT" remote | head -n 1 || true)"
fi

# Determine default base branch name.
detect_default_branch() {
  local ref=""
  if [[ -n "$REMOTE" ]]; then
    ref="$(git -C "$MAIN_ROOT" symbolic-ref --quiet --short "refs/remotes/${REMOTE}/HEAD" 2>/dev/null || true)"
    if [[ -n "$ref" ]]; then
      echo "${ref#"${REMOTE}/"}"
      return 0
    fi
    for candidate in main master; do
      if git -C "$MAIN_ROOT" show-ref --verify --quiet "refs/remotes/${REMOTE}/${candidate}"; then
        echo "$candidate"
        return 0
      fi
    done
  fi
  for candidate in main master; do
    if git -C "$MAIN_ROOT" show-ref --verify --quiet "refs/heads/${candidate}"; then
      echo "$candidate"
      return 0
    fi
  done
  ref="$(git -C "$MAIN_ROOT" symbolic-ref --quiet --short HEAD 2>/dev/null || true)"
  if [[ -n "$ref" ]]; then
    echo "$ref"
    return 0
  fi
  echo "HEAD"
}

DEFAULT_BASE_BRANCH="$(detect_default_branch)"
BASE_BRANCH="$DEFAULT_BASE_BRANCH"
BASE_REF=""

fetch_base_branch() {
  if GIT_TERMINAL_PROMPT=0 git -C "$MAIN_ROOT" fetch --quiet "$REMOTE" "$BASE_BRANCH" 2>/dev/null; then
    return 0
  fi
  local remote_url host
  remote_url="$(git -C "$MAIN_ROOT" remote get-url "$REMOTE" 2>/dev/null || true)"
  if [[ "$remote_url" =~ ^https://([^/:]+) ]]; then
    host="${BASH_REMATCH[1]}"
    if command -v gh >/dev/null 2>&1 && gh auth token --hostname "$host" >/dev/null 2>&1; then
      if GIT_TERMINAL_PROMPT=0 git -C "$MAIN_ROOT" \
        -c "credential.https://${host}.helper=!gh auth git-credential" \
        fetch --quiet "$REMOTE" "$BASE_BRANCH" 2>/dev/null; then
        return 0
      fi
    fi
  fi
  return 1
}

if [[ -n "$USER_BASE" ]]; then
  BASE_REF="$USER_BASE"
  if [[ -n "$REMOTE" && "$USER_BASE" == "${REMOTE}/"* ]]; then
    BASE_BRANCH="${USER_BASE#"${REMOTE}/"}"
  elif [[ "$USER_BASE" == "HEAD" ]]; then
    BASE_BRANCH="$DEFAULT_BASE_BRANCH"
  else
    BASE_BRANCH="$USER_BASE"
  fi
else
  if [[ -n "$REMOTE" && "$NO_FETCH" -eq 0 && "$BASE_BRANCH" != "HEAD" ]]; then
    if ! fetch_base_branch; then
      warn "Could not fetch ${REMOTE}/${BASE_BRANCH}; using local refs"
    fi
  fi
  if [[ -n "$REMOTE" ]] && git -C "$MAIN_ROOT" show-ref --verify --quiet "refs/remotes/${REMOTE}/${BASE_BRANCH}"; then
    BASE_REF="${REMOTE}/${BASE_BRANCH}"
  elif git -C "$MAIN_ROOT" show-ref --verify --quiet "refs/heads/${BASE_BRANCH}"; then
    BASE_REF="$BASE_BRANCH"
  else
    BASE_REF="HEAD"
  fi
fi

if [[ "$BRANCH" == "main" || "$BRANCH" == "master" || "$BRANCH" == "$BASE_BRANCH" ]]; then
  die "Refusing to create worktree on protected base branch: $BRANCH"
fi

git -C "$MAIN_ROOT" rev-parse --verify --quiet "${BASE_REF}^{commit}" >/dev/null \
  || die "Base ref does not resolve to a commit: $BASE_REF"

# Check if the branch is already checked out in an active worktree.
EXISTING_WT="$(git -C "$MAIN_ROOT" worktree list --porcelain | awk -v target="refs/heads/${BRANCH}" '
  /^worktree / { wt = substr($0, 10) }
  /^branch /   { if (substr($0, 8) == target) { print wt; exit } }
')"

if [[ -n "$EXISTING_WT" ]]; then
  if [[ "$RESUME" -eq 1 ]]; then
    EXISTING_WT="$(canon_dir "$EXISTING_WT")"
    echo "MAIN_ROOT=$MAIN_ROOT"
    echo "WORKTREE_PATH=$EXISTING_WT"
    echo "BRANCH=$BRANCH"
    echo "BASE_BRANCH=$BASE_BRANCH"
    echo "BASE_REF=$BASE_REF"
    echo "REMOTE=$REMOTE"
    echo "RESUMED=1"
    exit 0
  else
    die "Branch '$BRANCH' is already checked out at '$EXISTING_WT' (pass --resume to reuse it)"
  fi
fi

# Determine worktree directory path.
SLUG="$(printf '%s' "$BRANCH" | tr '/' '-' | sed 's/[^A-Za-z0-9._-]/-/g; s/^-*//; s/-*$//')"
[[ -n "$SLUG" && "$SLUG" != "." && "$SLUG" != ".." ]] || die "Could not derive safe directory name from branch: $BRANCH"

if [[ -n "$USER_DIR" ]]; then
  if [[ "$USER_DIR" == /* ]]; then
    WORKTREE_PATH="$(canon_path "$USER_DIR")"
  else
    WORKTREE_PATH="$(canon_path "$MAIN_ROOT/$USER_DIR")"
  fi
else
  WORKTREE_PATH="$MAIN_ROOT/.workdir/worktrees/$SLUG"
fi

[[ ! -e "$WORKTREE_PATH" ]] || die "Worktree path already exists: $WORKTREE_PATH"

# Ensure in-repo worktrees are ignored without modifying tracked .gitignore.
if [[ "$WORKTREE_PATH" == "$MAIN_ROOT/"* ]]; then
  REL_WT="${WORKTREE_PATH#"${MAIN_ROOT}/"}"
  if ! git -C "$MAIN_ROOT" check-ignore -q "$REL_WT" 2>/dev/null; then
    EXCLUDE_FILE="$GIT_COMMON_DIR/info/exclude"
    mkdir -p "$(dirname "$EXCLUDE_FILE")"
    touch "$EXCLUDE_FILE"
    if [[ -z "$USER_DIR" ]]; then
      IGNORE_RULE=".workdir/worktrees/"
    else
      IGNORE_RULE="/${REL_WT}"
    fi
    if ! grep -Fxq "$IGNORE_RULE" "$EXCLUDE_FILE"; then
      printf '\n%s\n' "$IGNORE_RULE" >> "$EXCLUDE_FILE"
    fi
  fi
fi

mkdir -p "$(dirname "$WORKTREE_PATH")"

LOCAL_EXISTS=0
REMOTE_EXISTS=0
if git -C "$MAIN_ROOT" show-ref --verify --quiet "refs/heads/${BRANCH}"; then
  LOCAL_EXISTS=1
fi
if [[ -n "$REMOTE" ]] && git -C "$MAIN_ROOT" show-ref --verify --quiet "refs/remotes/${REMOTE}/${BRANCH}"; then
  REMOTE_EXISTS=1
fi

if [[ "$LOCAL_EXISTS" -eq 1 ]]; then
  if [[ "$RESUME" -eq 1 ]]; then
    git -C "$MAIN_ROOT" worktree add "$WORKTREE_PATH" "$BRANCH" >/dev/null
  else
    die "Local branch '$BRANCH' already exists (pass --resume to attach a worktree to it)"
  fi
elif [[ "$REMOTE_EXISTS" -eq 1 ]]; then
  if [[ "$RESUME" -eq 1 ]]; then
    git -C "$MAIN_ROOT" worktree add -b "$BRANCH" "$WORKTREE_PATH" "${REMOTE}/${BRANCH}" >/dev/null
  else
    die "Remote branch '${REMOTE}/${BRANCH}' already exists (pass --resume to check it out)"
  fi
else
  git -C "$MAIN_ROOT" worktree add -b "$BRANCH" "$WORKTREE_PATH" "$BASE_REF" >/dev/null
fi

WORKTREE_PATH="$(canon_dir "$WORKTREE_PATH")"

# Warn if main checkout HEAD differs from base ref so the agent knows local WIP is excluded.
MAIN_HEAD="$(git -C "$MAIN_ROOT" rev-parse --short HEAD 2>/dev/null || true)"
BASE_SHA="$(git -C "$MAIN_ROOT" rev-parse --short "$BASE_REF" 2>/dev/null || true)"
if [[ -n "$MAIN_HEAD" && -n "$BASE_SHA" && "$MAIN_HEAD" != "$BASE_SHA" ]]; then
  warn "Worktree branched from ${BASE_REF} (${BASE_SHA}); main checkout HEAD is at ${MAIN_HEAD}"
fi

# Optionally populate submodules cleanly using local main checkout worktrees when possible.
if [[ "$WITH_SUBMODULES" -eq 1 && -f "$WORKTREE_PATH/.gitmodules" ]]; then
  while IFS= read -r sub_entry; do
    sub_path="${sub_entry#* }"
    [[ -n "$sub_path" ]] || continue
    sub_rev="$(git -C "$WORKTREE_PATH" ls-tree HEAD "$sub_path" | awk '$2 == "commit" {print $3; exit}')"
    [[ -n "$sub_rev" ]] || continue
    main_sub="$MAIN_ROOT/$sub_path"
    if [[ -e "$main_sub/.git" ]] && git -C "$main_sub" cat-file -e "${sub_rev}^{commit}" 2>/dev/null; then
      git -C "$main_sub" worktree add --detach "$WORKTREE_PATH/$sub_path" "$sub_rev" >/dev/null
    else
      if [[ -e "$main_sub/.git" ]]; then
        GIT_TERMINAL_PROMPT=0 git -C "$WORKTREE_PATH" submodule update --init --reference "$main_sub" -- "$sub_path"
      else
        GIT_TERMINAL_PROMPT=0 git -C "$WORKTREE_PATH" submodule update --init -- "$sub_path"
      fi
    fi
  done < <(git -C "$WORKTREE_PATH" config --file .gitmodules --get-regexp '^submodule\..*\.path$' || true)
fi

echo "MAIN_ROOT=$MAIN_ROOT"
echo "WORKTREE_PATH=$WORKTREE_PATH"
echo "BRANCH=$BRANCH"
echo "BASE_BRANCH=$BASE_BRANCH"
echo "BASE_REF=$BASE_REF"
echo "REMOTE=$REMOTE"
echo "RESUMED=0"
