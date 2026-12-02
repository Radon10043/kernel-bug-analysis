#!/usr/bin/env bash

# Convert a RuxOS syzkaller program (.prog or .syz) into standalone C source.
#
# Upstream syz-prog2c maps its data region in the lower canonical address space
# (0x200000000000 on amd64/riscv64, 0x20000000 on arm64) and emits fork()-based
# process loops plus Linux-only mount/capset/chmod helpers that call exit(1) on
# clean upstream RuxOS. Unless --raw is passed, this script:
# - Parses embedded '# {...}' option headers from repro.prog automatically
# - Relocates the syz-prog2c data region to 0x7f0000000000ul (matching repro.prog)
# - Shims use_temporary_dir(), sandbox wrappers, loop(), and multi-proc workers
#   in default --no-fork mode so C reproducers execute out-of-the-box on clean
#   unpatched upstream RuxOS (using pthread_create when Procs > 1)

set -euo pipefail

WORKSPACE=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)

if [[ -n "${PROG:-}" ]]; then
    DEFAULT_PROG="$PROG"
elif [[ -f "$WORKSPACE/repro/repro.prog" ]]; then
    DEFAULT_PROG="$WORKSPACE/repro/repro.prog"
else
    DEFAULT_PROG="$WORKSPACE/repro/repro.syz"
fi

PROG_FILE="$DEFAULT_PROG"
OUT="${OUT:-$WORKSPACE/repro/repro.c}"
ARCH="${ARCH:-amd64}"
SYZKALLER_DIR="${SYZKALLER_DIR:-$WORKSPACE/syzkaller}"
RAW_MODE=0
NO_FORK=1

THREADED_CLI=""
REPEAT_CLI=""
PROCS_CLI=""
SANDBOX_CLI=""
SANDBOX_SET=0
SEGV_CLI=""
TMPDIR_CLI=""
CLOSE_FDS_CLI=""
ENABLE_CLI=""
DISABLE_CLI=""
declare -a EXTRA_ARGS=()

print_help() {
    cat <<EOF
usage: $0 [options] [--] [SYZ_PROG2C_FLAGS...]

options:
  -f, --file FILE         Input .prog or .syz file (default: $DEFAULT_PROG)
  -o, --output FILE       Output .c file, or '-' for stdout (default: $OUT)
  -a, --arch ARCH         Target syzkaller arch: amd64, riscv64, or arm64 (default: $ARCH)
      --syzkaller DIR     Syzkaller checkout directory (default: $SYZKALLER_DIR)
      --no-fork           Run iterations in-process / via pthreads in /tmp/syz.XXXXXX (default)
      --fork              Keep upstream fork()-based loop() and worker spawning
      --raw               Emit raw syz-prog2c output without RuxOS C post-processing
  -h, --help              Print this help message

  Header options on the first comment line of repro.prog (# {Threaded:... Repeat:...
  RepeatTimes:... Procs:... Sandbox:... HandleSegv:... UseTmpDir:... CloseFDs:...})
  are translated into syz-prog2c flags automatically unless overridden on the CLI
  (e.g. -threaded, -repeat=N, -procs=N, -sandbox=MODE, -segv, -tmpdir, -close_fds).
EOF
}

need_arg() {
    if [[ $# -lt 2 || -z "${2:-}" ]]; then
        echo "error: $1 requires an argument." >&2
        print_help >&2
        exit 1
    fi
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        -f | --file | -prog)
            need_arg "$@"
            PROG_FILE="$2"
            shift 2
            ;;
        -prog=* | --file=*)
            PROG_FILE="${1#*=}"
            shift
            ;;
        -o | --output)
            need_arg "$@"
            OUT="$2"
            shift 2
            ;;
        --output=*)
            OUT="${1#*=}"
            shift
            ;;
        -a | --arch | -arch)
            need_arg "$@"
            ARCH="$2"
            shift 2
            ;;
        -arch=* | --arch=*)
            ARCH="${1#*=}"
            shift
            ;;
        --syzkaller)
            need_arg "$@"
            SYZKALLER_DIR="$2"
            shift 2
            ;;
        --syzkaller=*)
            SYZKALLER_DIR="${1#*=}"
            shift
            ;;
        --raw)
            RAW_MODE=1
            shift
            ;;
        --no-fork)
            NO_FORK=1
            shift
            ;;
        --fork)
            NO_FORK=0
            shift
            ;;
        -threaded | --threaded | -threaded=true | --threaded=true)
            THREADED_CLI="1"
            shift
            ;;
        -threaded=false | --threaded=false | --no-threaded)
            THREADED_CLI="0"
            shift
            ;;
        -repeat | --repeat)
            need_arg "$@"
            REPEAT_CLI="$2"
            shift 2
            ;;
        -repeat=* | --repeat=*)
            REPEAT_CLI="${1#*=}"
            shift
            ;;
        -procs | --procs)
            need_arg "$@"
            PROCS_CLI="$2"
            shift 2
            ;;
        -procs=* | --procs=*)
            PROCS_CLI="${1#*=}"
            shift
            ;;
        -sandbox | --sandbox)
            if [[ $# -lt 2 ]]; then
                echo "error: $1 requires an argument." >&2
                exit 1
            fi
            SANDBOX_CLI="$2"
            SANDBOX_SET=1
            shift 2
            ;;
        -sandbox=* | --sandbox=*)
            SANDBOX_CLI="${1#*=}"
            SANDBOX_SET=1
            shift
            ;;
        -segv | --segv | -segv=true | --segv=true)
            SEGV_CLI="1"
            shift
            ;;
        -segv=false | --segv=false | --no-segv)
            SEGV_CLI="0"
            shift
            ;;
        -tmpdir | --tmpdir | -tmpdir=true | --tmpdir=true)
            TMPDIR_CLI="1"
            shift
            ;;
        -tmpdir=false | --tmpdir=false | --no-tmpdir)
            TMPDIR_CLI="0"
            shift
            ;;
        -close_fds | --close-fds | -close_fds=true | --close-fds=true)
            CLOSE_FDS_CLI="1"
            shift
            ;;
        -close_fds=false | --close-fds=false | --no-close-fds)
            CLOSE_FDS_CLI="0"
            shift
            ;;
        -enable | --enable)
            need_arg "$@"
            ENABLE_CLI="$2"
            DISABLE_CLI=""
            shift 2
            ;;
        -enable=* | --enable=*)
            ENABLE_CLI="${1#*=}"
            DISABLE_CLI=""
            shift
            ;;
        -disable | --disable)
            need_arg "$@"
            DISABLE_CLI="$2"
            shift 2
            ;;
        -disable=* | --disable=*)
            DISABLE_CLI="${1#*=}"
            shift
            ;;
        -build | -build=true | --build | --build=true)
            echo "error: -build is not supported directly; cross-compile and boot with scripts/ruxos/exec-c.sh." >&2
            exit 1
            ;;
        -h | --help)
            print_help
            exit 0
            ;;
        --)
            shift
            EXTRA_ARGS+=("$@")
            break
            ;;
        *)
            EXTRA_ARGS+=("$1")
            shift
            ;;
    esac
done

for arg in "${EXTRA_ARGS[@]}"; do
    case "$arg" in
        -build | -build=true | --build | --build=true)
            echo "error: -build is not supported directly; cross-compile and boot with scripts/ruxos/exec-c.sh." >&2
            exit 1
            ;;
    esac
done

case "$ARCH" in
    amd64 | x86_64) syz_arch="amd64" ;;
    riscv64) syz_arch="riscv64" ;;
    arm64 | aarch64) syz_arch="arm64" ;;
    *)
        echo "error: unsupported --arch '$ARCH' (expected amd64, riscv64, or arm64)" >&2
        exit 1
        ;;
esac

if [[ ! -f "$PROG_FILE" ]]; then
    echo "error: input program '$PROG_FILE' does not exist." >&2
    exit 1
fi

resolve_syz_prog2c() {
    local host_goarch="amd64"
    case "$(uname -m)" in
        x86_64) host_goarch="amd64" ;;
        aarch64 | arm64) host_goarch="arm64" ;;
        riscv64) host_goarch="riscv64" ;;
    esac

    local cand
    for cand in \
        "$SYZKALLER_DIR/bin/syz-prog2c" \
        "$SYZKALLER_DIR/bin/linux_${host_goarch}/syz-prog2c" \
        "$SYZKALLER_DIR/bin/linux_${syz_arch}/syz-prog2c"; do
        if [[ -x "$cand" ]]; then
            printf '%s\n' "$cand"
            return 0
        fi
    done

    if [[ -d "$SYZKALLER_DIR/tools/syz-prog2c" ]] && command -v go >/dev/null 2>&1; then
        local cache_dir="${XDG_CACHE_HOME:-${TMPDIR:-/tmp}/.cache}/syz-tools-ruxos"
        mkdir -p "$cache_dir"
        local rev_key
        rev_key=$(
            {
                printf '%s\n' "$SYZKALLER_DIR" "syz-prog2c"
                git -C "$SYZKALLER_DIR" rev-parse HEAD 2>/dev/null || true
                git -C "$SYZKALLER_DIR" status --porcelain -- pkg tools/syz-prog2c 2>/dev/null || true
            } | sha256sum | awk '{print substr($1, 1, 16)}'
        )
        local cached_bin="$cache_dir/syz-prog2c-${rev_key}"
        if [[ -x "$cached_bin" ]]; then
            printf '%s\n' "$cached_bin"
            return 0
        fi
        local tmp_bin
        tmp_bin=$(mktemp "${cache_dir}/.syz-prog2c.XXXXXX")
        echo "[prog2c] building cached syz-prog2c in $cache_dir ..." >&2
        if (cd "$SYZKALLER_DIR" && go build -mod=readonly -o "$tmp_bin" ./tools/syz-prog2c); then
            chmod 0755 "$tmp_bin"
            mv -f "$tmp_bin" "$cached_bin"
            printf '%s\n' "$cached_bin"
            return 0
        fi
        rm -f "$tmp_bin"
    fi

    for cand in \
        "$WORKSPACE/syzkaller/bin/syz-prog2c" \
        "$WORKSPACE/syzkaller/bin/linux_${host_goarch}/syz-prog2c"; do
        if [[ -x "$cand" ]]; then
            printf '%s\n' "$cand"
            return 0
        fi
    done
    return 1
}

if ! PROG2C_BIN=$(resolve_syz_prog2c); then
    echo "error: syz-prog2c not found in '$SYZKALLER_DIR/bin' (build with 'make syzutils-ruxos')." >&2
    exit 1
fi

if ! command -v python3 >/dev/null 2>&1; then
    echo "error: required tool not found: python3" >&2
    exit 1
fi

TMPDIR_WORK=$(mktemp -d "${TMPDIR:-/tmp}/ruxos-prog2c.XXXXXX")
trap 'rm -rf "$TMPDIR_WORK"' EXIT

# Parse '# {...}' option header from PROG_FILE and combine with CLI overrides.
FLAGS_FILE="$TMPDIR_WORK/prog2c.flags"
META_FILE="$TMPDIR_WORK/prog2c.meta"
python3 - \
    "$PROG_FILE" \
    "$FLAGS_FILE" \
    "$META_FILE" \
    "$THREADED_CLI" \
    "$REPEAT_CLI" \
    "$PROCS_CLI" \
    "$SANDBOX_SET" \
    "$SANDBOX_CLI" \
    "$SEGV_CLI" \
    "$TMPDIR_CLI" \
    "$CLOSE_FDS_CLI" \
    "$ENABLE_CLI" \
    "$DISABLE_CLI" <<'PY'
import json
import pathlib
import re
import sys

(
    prog_path_s,
    flags_out_s,
    meta_out_s,
    threaded_cli,
    repeat_cli,
    procs_cli,
    sandbox_set_s,
    sandbox_cli,
    segv_cli,
    tmpdir_cli,
    close_fds_cli,
    enable_cli,
    disable_cli,
) = sys.argv[1:]

prog_path = pathlib.Path(prog_path_s)
sandbox_set = sandbox_set_s == "1"


def parse_header_opts(text: str) -> dict:
    for raw_line in text.splitlines():
        s = raw_line.strip()
        if not s:
            continue
        if not s.startswith("#"):
            break
        body = s.lstrip("#").strip()
        if not (body.startswith("{") and body.endswith("}")):
            continue
        try:
            loaded = json.loads(body)
            if isinstance(loaded, dict):
                return loaded
        except json.JSONDecodeError:
            pass
        # Parse Go-formatted csource.Options header (# {Threaded:false Repeat:true ...})
        # stripping nested structs like LegacyOptions:{...} first so top-level keys stay unambiguous.
        flat = re.sub(r"\b[A-Za-z0-9_]+:\{[^{}]*\}", "", body[1:-1])
        opts: dict = {}
        for m in re.finditer(r"\b([A-Za-z0-9_]+):([^\s{}]+)", flat):
            k, v = m.group(1), m.group(2).strip(",")
            vl = v.lower()
            if vl == "true":
                opts[k] = True
            elif vl == "false":
                opts[k] = False
            elif re.fullmatch(r"-?\d+", v):
                opts[k] = int(v)
            else:
                opts[k] = v.strip('"')
        if opts:
            return opts
    return {}


def get_opt(opts: dict, *names, default=None):
    for n in names:
        if n in opts:
            return opts[n]
    return default


opts = parse_header_opts(prog_path.read_text(encoding="utf-8", errors="ignore"))

if threaded_cli != "":
    threaded = threaded_cli == "1"
else:
    threaded = bool(get_opt(opts, "Threaded", "threaded", default=False))

if repeat_cli != "":
    try:
        repeat_val = int(repeat_cli)
    except ValueError:
        print(f"error: invalid -repeat value '{repeat_cli}'", file=sys.stderr)
        sys.exit(1)
else:
    rep_flag = get_opt(opts, "Repeat", "repeat", default=None)
    rep_times = get_opt(opts, "RepeatTimes", "repeat_times", default=0)
    if rep_flag is True:
        repeat_val = int(rep_times) if isinstance(rep_times, int) and rep_times > 0 else 0
    elif isinstance(rep_flag, int) and not isinstance(rep_flag, bool):
        repeat_val = rep_flag
    else:
        repeat_val = 1

if procs_cli != "":
    try:
        procs_val = int(procs_cli)
    except ValueError:
        print(f"error: invalid -procs value '{procs_cli}'", file=sys.stderr)
        sys.exit(1)
    if procs_val < 1:
        print(f"error: -procs must be >= 1 (got {procs_val})", file=sys.stderr)
        sys.exit(1)
    procs_explicit = True
else:
    raw_procs = get_opt(opts, "Procs", "procs", default=1)
    procs_val = int(raw_procs) if isinstance(raw_procs, int) and raw_procs >= 1 else 1
    procs_explicit = False

# syz-prog2c rejects Procs > 1 when repeat == 1 ("option Procs>1 without Repeat").
if procs_val > 1 and repeat_val == 1:
    if not procs_explicit:
        procs_val = 1
    else:
        repeat_val = 2

if sandbox_set:
    sandbox_val = sandbox_cli
else:
    sb = get_opt(opts, "Sandbox", "sandbox", default="")
    sandbox_val = str(sb) if sb is not None else ""

if segv_cli != "":
    segv_val = segv_cli == "1"
else:
    segv_val = bool(get_opt(opts, "HandleSegv", "segv", default=False))

if tmpdir_cli != "":
    tmpdir_val = tmpdir_cli == "1"
else:
    tmpdir_val = bool(get_opt(opts, "UseTmpDir", "tmpdir", default=False))

if close_fds_cli != "":
    close_fds_val = close_fds_cli == "1"
else:
    close_fds_val = bool(get_opt(opts, "CloseFDs", "close_fds", default=False))

flags: list[str] = [f"-repeat={repeat_val}", f"-procs={procs_val}"]
if threaded:
    flags.append("-threaded")
if sandbox_val != "":
    flags.append(f"-sandbox={sandbox_val}")
if segv_val:
    flags.append("-segv")
if tmpdir_val:
    flags.append("-tmpdir")

if disable_cli != "":
    flags.append(f"-disable={disable_cli}")
elif enable_cli != "":
    flags.append(f"-enable={enable_cli}")
elif close_fds_val:
    flags.append("-enable=close_fds")
else:
    flags.append("-enable=none")

pathlib.Path(flags_out_s).write_bytes("\0".join(flags).encode("utf-8") + b"\0")
pathlib.Path(meta_out_s).write_text(
    json.dumps(
        {
            "threaded": threaded,
            "repeat": repeat_val,
            "procs": procs_val,
            "sandbox": sandbox_val,
            "segv": segv_val,
            "tmpdir": tmpdir_val,
            "close_fds": close_fds_val,
        }
    ),
    encoding="utf-8",
)
PY

mapfile -d '' -t RESOLVED_FLAGS <"$FLAGS_FILE"

RAW_C="$TMPDIR_WORK/raw.c"
"$PROG2C_BIN" \
    -os=linux \
    -arch="$syz_arch" \
    "${RESOLVED_FLAGS[@]}" \
    "${EXTRA_ARGS[@]}" \
    -prog="$PROG_FILE" \
    >"$RAW_C"

FINAL_C="$TMPDIR_WORK/final.c"
if [[ "$RAW_MODE" -eq 1 ]]; then
    cp "$RAW_C" "$FINAL_C"
else
    python3 - "$RAW_C" "$FINAL_C" "$META_FILE" "$NO_FORK" <<'PY'
import json
import pathlib
import re
import sys

raw_path = pathlib.Path(sys.argv[1])
out_path = pathlib.Path(sys.argv[2])
meta = json.loads(pathlib.Path(sys.argv[3]).read_text(encoding="utf-8"))
no_fork = sys.argv[4] == "1"

text = raw_path.read_text(encoding="utf-8", errors="surrogateescape")

# Relocate syz-prog2c's lower-half DataOffset region (0x200000000000 on amd64/riscv64
# or 0x20000000 on arm64, along with surrounding guard pages) to 0x7f0000000000ul so
# generated C matches repro.prog's 0x7f0000... addresses without touching small constants.
target_base = 0x7F0000000000
has_64bit_syz = "0x200000000000" in text or "0x1ffffffff000" in text
has_32bit_syz = (
    not has_64bit_syz
    and "mmap" in text
    and ("0x20000000" in text or "0x1ffff000" in text)
)
if has_64bit_syz or has_32bit_syz:
    if has_64bit_syz:
        orig_base = 0x200000000000
        lo, hi = 0x1FFFF0000000, 0x200100000000
    else:
        orig_base = 0x20000000
        lo, hi = 0x1FFF0000, 0x22000000

    hex_re = re.compile(r"\b0x([0-9a-fA-F]+)([uUlL]*)\b")

    def repl_addr(m: re.Match[str]) -> str:
        digits, suffix = m.group(1), m.group(2)
        val = int(digits, 16)
        if lo <= val < hi:
            relocated = target_base + (val - orig_base)
            out_suffix = suffix if suffix else "ul"
            return f"0x{relocated:x}{out_suffix}"
        return m.group(0)

    text = hex_re.sub(repl_addr, text)


def find_c_func(src: str, header_regex: str) -> tuple[int, int, re.Match[str]] | None:
    m = re.search(header_regex, src, flags=re.M)
    if not m:
        return None
    brace_open = src.find("{", m.end() - 1)
    if brace_open < 0:
        return None
    depth = 0
    i = brace_open
    n = len(src)
    while i < n:
        ch = src[i]
        if ch == "{":
            depth += 1
        elif ch == "}":
            depth -= 1
            if depth == 0:
                return (m.start(), i + 1, m)
        elif ch in ('"', "'"):
            quote = ch
            i += 1
            while i < n and src[i] != quote:
                if src[i] == "\\":
                    i += 1
                i += 1
        elif ch == "/" and i + 1 < n and src[i + 1] == "/":
            nl = src.find("\n", i + 2)
            if nl < 0:
                break
            i = nl
        elif ch == "/" and i + 1 < n and src[i + 1] == "*":
            endc = src.find("*/", i + 2)
            if endc < 0:
                break
            i = endc + 1
        i += 1
    return None


if no_fork:
    procs = int(meta.get("procs", 1))
    threaded = bool(meta.get("threaded", False))

    for hdr in ("<dirent.h>", "<pthread.h>", "<sys/stat.h>"):
        if f"#include {hdr}" not in text:
            text = re.sub(
                r"(#define _GNU_SOURCE\s*\n)",
                rf"\1\n#include {hdr}\n",
                text,
                count=1,
            )

    text = re.sub(
        r"^static unsigned long long procid;",
        "static __thread unsigned long long procid;",
        text,
        count=1,
        flags=re.M,
    )

    r_count = 0
    r_decl_moved = ""
    r_match = re.search(r"^uint64_t r\[(\d+)\]\s*=\s*\{[^;]*\};", text, flags=re.M)
    if r_match:
        r_count = int(r_match.group(1))
        if procs > 1 and not threaded:
            r_decl_moved = "static __thread " + r_match.group(0)
            text = text[: r_match.start()] + text[r_match.end() :]

    base_dir_decl = 'static char ruxos_base_dir[256] = "/tmp";\n'
    utd_loc = find_c_func(text, r"^static void use_temporary_dir\(void\)\s*\{")
    ruxos_utd = (
        base_dir_decl
        + """
static void use_temporary_dir(void)
{
  mkdir("/tmp", 0777);
  char tmpdir_template[] = "/tmp/syz.XXXXXX";
  char* tmpdir = mkdtemp(tmpdir_template);
  if (!tmpdir) {
    static unsigned long syz_tmp_seq;
    unsigned long id = __atomic_fetch_add(&syz_tmp_seq, 1, __ATOMIC_RELAXED);
    snprintf(tmpdir_template, sizeof(tmpdir_template), "/tmp/syz.%06lu",
             ((unsigned long)getpid() * 1000ul + id) % 1000000ul);
    mkdir(tmpdir_template, 0777);
    tmpdir = tmpdir_template;
  }
  chmod(tmpdir, 0777);
  if (chdir(tmpdir) == 0) {
    if (!getcwd(ruxos_base_dir, sizeof(ruxos_base_dir)))
      snprintf(ruxos_base_dir, sizeof(ruxos_base_dir), "%s", tmpdir);
  }
}"""
    )
    if utd_loc:
        s, e, _ = utd_loc
        text = text[:s] + ruxos_utd + text[e:]
    else:
        main_loc = find_c_func(text, r"^int main\(void\)\s*\{")
        if main_loc:
            text = text[: main_loc[0]] + base_dir_decl + "\n" + text[main_loc[0] :]

    # Shim sandbox entrypoints so clean upstream RuxOS never hits fork(), capset(),
    # mount(), setrlimit(), or getppid()==1 exit(1) checks before loop().
    for sb_name in ("do_sandbox_none", "do_sandbox_setuid", "do_sandbox_namespace"):
        sb_loc = find_c_func(text, rf"^static int {sb_name}\(void\)\s*\{{")
        if sb_loc:
            s, e, _ = sb_loc
            shim_sb = f"static int {sb_name}(void)\n{{\n  loop();\n  return 0;\n}}"
            text = text[:s] + shim_sb + text[e:]

    # Mark upstream fork/sandbox helpers unused so -Wall builds cleanly.
    for helper_fn in (
        "sandbox_common_mount_tmpfs",
        "setup_gadgetfs",
        "setup_fusectl",
        "setup_binderfs",
        "sandbox_common",
        "wait_for_loop",
        "drop_caps",
        "remove_dir",
        "kill_and_wait",
        "setup_test",
        "close_fds",
        "sleep_ms",
        "current_time_ms",
    ):
        text = re.sub(
            rf"^static (void|int|uint64_t|bool) ({helper_fn})\b",
            r"static __attribute__((unused)) \1 \2",
            text,
            flags=re.M,
        )

    # Rewrite fork()-based loop() into an in-process loop when execute_one() exists.
    has_execute_one = bool(
        re.search(r"^(?:static\s+)?void execute_one\(void\)", text, flags=re.M)
    )
    loop_loc = find_c_func(text, r"^static void loop\(void\)\s*\{")
    if has_execute_one and loop_loc:
        s, e, _ = loop_loc
        orig_loop = text[s:e]
        if "fork()" in orig_loop:
            for_m = re.search(r"for\s*\([^)]*iter\+\+\)", orig_loop)
            for_hdr = for_m.group(0) if for_m else "for (;; iter++)"
            want_close = "close_fds();" in orig_loop
            has_close_fn = bool(
                re.search(
                    r"^static(?:\s+__attribute__\(\(unused\)\))?\s+void close_fds\(",
                    text,
                    flags=re.M,
                )
            )
            if procs <= 1:
                close_stmt = "    close_fds();\n" if (want_close and has_close_fn) else ""
                new_loop = f"""static void ruxos_cleanup_dir(const char* dir)
{{
  DIR* dp = opendir(dir);
  if (!dp)
    return;
  struct dirent* ep;
  while ((ep = readdir(dp)) != NULL) {{
    if (strcmp(ep->d_name, ".") == 0 || strcmp(ep->d_name, "..") == 0)
      continue;
    char path[512];
    snprintf(path, sizeof(path), "%s/%s", dir, ep->d_name);
    struct stat st;
    if (lstat(path, &st) == 0 && S_ISDIR(st.st_mode))
      ruxos_cleanup_dir(path);
    else
      unlink(path);
  }}
  closedir(dp);
  rmdir(dir);
}}

static void loop(void)
{{
  char base_dir[256];
  if (!getcwd(base_dir, sizeof(base_dir)))
    snprintf(base_dir, sizeof(base_dir), "%s", ruxos_base_dir);
  int iter = 0;
  {for_hdr} {{
    char cwdbuf[300];
    snprintf(cwdbuf, sizeof(cwdbuf), "%s/%d", base_dir, iter % 64);
    mkdir(cwdbuf, 0777);
    if (chdir(cwdbuf)) {{
    }}
    execute_one();
{close_stmt}    if (chdir(base_dir)) {{
    }}
    ruxos_cleanup_dir(cwdbuf);
  }}
}}"""
            else:
                reset_r_stmt = ""
                if r_count > 0 and not threaded:
                    reset_r_stmt = f"""    for (int k = 0; k < {r_count}; k++) {{
      if (r[k] != (uint64_t)-1 && r[k] >= 3 && r[k] < 1024)
        close((int)r[k]);
      r[k] = (uint64_t)-1;
    }}
"""
                r_prefix = (r_decl_moved + "\n\n") if r_decl_moved else ""
                r_decl_moved = ""
                new_loop = f"""{r_prefix}static void loop(void)
{{
  int iter = 0;
  {for_hdr} {{
    if (chdir(ruxos_base_dir)) {{
    }}
    execute_one();
{reset_r_stmt}  }}
}}"""
            text = text[:s] + new_loop + text[e:]
    if r_decl_moved:
        main_loc_tmp = find_c_func(text, r"^int main\(void\)\s*\{")
        if main_loc_tmp:
            text = text[: main_loc_tmp[0]] + r_decl_moved + "\n\n" + text[main_loc_tmp[0] :]

    # Rewrite multi-proc fork() spawning in main() to pthread_create() workers.
    main_loc = find_c_func(text, r"^int main\(void\)\s*\{")
    if main_loc:
        ms, me, _ = main_loc
        main_body = text[ms:me]
        fork_loop_re = re.compile(
            r"for\s*\(\s*procid\s*=\s*0\s*;\s*procid\s*<\s*(\d+)\s*;\s*procid\+\+\s*\)\s*\{\s*"
            r"if\s*\(\s*fork\(\)\s*==\s*0\s*\)\s*\{([^{}]*)\}\s*\}\s*"
            r"(?:sleep\(\d+\);\s*)?",
            flags=re.S,
        )
        fm = fork_loop_re.search(main_body)
        if fm:
            nprocs = int(fm.group(1))
            inner = fm.group(2)
            has_utd_call = "use_temporary_dir();" in inner
            entry_lines = [
                ln.strip()
                for ln in inner.splitlines()
                if ln.strip() and ln.strip() != "use_temporary_dir();"
            ]
            entry_stmt = "\n  ".join(entry_lines) if entry_lines else "loop();"
            worker_helper = f"""static void* ruxos_proc_worker(void* arg)
{{
  procid = (unsigned long long)(uintptr_t)arg;
  {entry_stmt}
  return NULL;
}}

"""
            utd_prefix = "use_temporary_dir();\n  " if has_utd_call else ""
            replacement_spawn = f"""{utd_prefix}pthread_t ruxos_workers[{nprocs}];
  unsigned long long ruxos_started = 0;
  for (procid = 0; procid < {nprocs}; procid++) {{
    pthread_attr_t attr;
    pthread_attr_init(&attr);
    pthread_attr_setstacksize(&attr, 256 << 10);
    if (pthread_create(&ruxos_workers[ruxos_started], &attr, ruxos_proc_worker,
                       (void*)(uintptr_t)procid) == 0) {{
      ruxos_started++;
    }}
    pthread_attr_destroy(&attr);
  }}
  if (ruxos_started == 0) {{
    procid = 0;
    {entry_stmt}
  }} else {{
    for (unsigned long long i = 0; i < ruxos_started; i++)
      pthread_join(ruxos_workers[i], NULL);
  }}
  """
            new_main = (
                main_body[: fm.start()] + replacement_spawn + main_body[fm.end() :]
            )
            text = text[:ms] + worker_helper + new_main + text[me:]

out_path.write_text(text, encoding="utf-8", errors="surrogateescape")
PY
fi

if [[ "$OUT" == "-" ]]; then
    cat "$FINAL_C"
else
    mkdir -p "$(dirname "$OUT")"
    cp "$FINAL_C" "$OUT"
    echo "generated: $OUT" >&2
fi
