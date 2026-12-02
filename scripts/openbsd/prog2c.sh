#!/usr/bin/env bash

# Convert an OpenBSD syzkaller program (.syz or .prog) to C source on a Linux
# (or OpenBSD) host using syzkaller/bin/syz-prog2c.
# Modeled after scripts/freebsd/prog2c.sh and scripts/ruxos/prog2c.sh.
#
# syz-prog2c spoils target.CPP to "cant-build-openbsd-on-linux" when running on
# Linux (sys/targets/targets.go), even though csource only invokes CPP with
# "-nostdinc -undef -fdirectives-only -dDI -E -P -CC -" for pure macro
# expansion. This wrapper shims that name to GNU cpp on PATH and also translates
# embedded '# {...}' option headers on line 1 into syz-prog2c flags.

set -euo pipefail

WORKSPACE=$(cd "$(dirname "$0")/../.." && pwd)

PROG2C="$WORKSPACE/syzkaller/bin/syz-prog2c"
if [[ -f "$WORKSPACE/repro/repro.syz" || ! -f "$WORKSPACE/repro/repro.prog" ]]; then
    PROG="$WORKSPACE/repro/repro.syz"
else
    PROG="$WORKSPACE/repro/repro.prog"
fi
OUT="$WORKSPACE/repro/repro.c"
ARCH="${ARCH:-amd64}"
CPP_BIN="${CPP_BIN:-}"
NO_HEADER_OPTS=false
EXTRA_ARGS=()

print_help() {
    echo "usage: $0 [ARGS] [--] [SYZ_PROG2C_FLAGS...]"
    echo "  args (optional):"
    echo "    -f, --file            <FILE>   input .syz or .prog file (default: $PROG)"
    echo "    -o, --output          <FILE>   output .c file, or '-' for stdout (default: $OUT)"
    echo "    -a, --arch            <ARCH>   target OpenBSD arch (default: $ARCH)"
    echo "        --cpp             <PATH>   GNU cpp/g++ binary for preprocessing (default: auto-detect)"
    echo "        --no-header-opts           ignore '# {...}' options comment on first line of input"
    echo "    -h, --help                     print help message"
    echo ""
    echo "  any additional flags (e.g. -threaded -repeat=0 -procs=8 -sandbox=none -tmpdir -segv)"
    echo "  are forwarded directly to syz-prog2c. Do not pass -build on Linux."
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        -f | --file | -prog)
            PROG="$2"
            shift 2
            ;;
        -prog=* | --file=*)
            PROG="${1#*=}"
            shift
            ;;
        -o | --output)
            OUT="$2"
            shift 2
            ;;
        --output=*)
            OUT="${1#*=}"
            shift
            ;;
        -a | --arch | -arch)
            ARCH="$2"
            shift 2
            ;;
        -arch=* | --arch=*)
            ARCH="${1#*=}"
            shift
            ;;
        --cpp)
            CPP_BIN="$2"
            shift 2
            ;;
        --no-header-opts)
            NO_HEADER_OPTS=true
            shift
            ;;
        -build | -build=true | --build | --build=true)
            echo "error: -build is not supported on Linux; compile the generated .c inside the OpenBSD VM (e.g. scripts/openbsd/exec-c.sh)." >&2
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
            echo "error: -build is not supported on Linux; compile the generated .c inside the OpenBSD VM (e.g. scripts/openbsd/exec-c.sh)." >&2
            exit 1
            ;;
    esac
done

if [[ ! -x "$PROG2C" ]]; then
    echo "error: '$PROG2C' not found or not executable." >&2
    echo "hint: build it with 'make -C syzkaller prog2c' or 'make syzutils-openbsd'." >&2
    exit 1
fi

if [[ ! -f "$PROG" ]]; then
    echo "error: input program '$PROG' does not exist." >&2
    exit 1
fi

if [[ -z "$CPP_BIN" ]]; then
    for cand in ecpp cpp g++ eg++; do
        if command -v "$cand" >/dev/null 2>&1; then
            CPP_BIN=$(command -v "$cand")
            break
        fi
    done
    if [[ -z "$CPP_BIN" ]]; then
        echo "error: neither GNU 'cpp' nor 'g++' found in PATH." >&2
        exit 1
    fi
elif [[ ! -x "$CPP_BIN" ]]; then
    echo "error: preprocessor '$CPP_BIN' is not executable." >&2
    exit 1
fi

HEADER_ARGS=()
if [[ "$NO_HEADER_OPTS" == false ]]; then
    mapfile -t HEADER_ARGS < <(
        python3 - "$PROG" "${EXTRA_ARGS[@]}" <<'PY'
import json
import re
import sys

prog_path = sys.argv[1]
cli_args = sys.argv[2:]


def has_cli_flag(names: tuple[str, ...]) -> bool:
    for a in cli_args:
        for n in names:
            if a == n or a.startswith(n + "="):
                return True
    return False


with open(prog_path, encoding="utf-8", errors="replace") as f:
    first = f.readline().strip()

if not first.startswith("#"):
    sys.exit(0)

body = first.lstrip("#").strip()
if not (body.startswith("{") and body.endswith("}")):
    sys.exit(0)

opts: dict[str, object] = {}
try:
    parsed = json.loads(body)
    if isinstance(parsed, dict):
        opts = {str(k).lower(): v for k, v in parsed.items()}
except ValueError:
    for m in re.finditer(r"([A-Za-z0-9_]+):([^\s{}]+)", body):
        k = m.group(1).lower()
        raw_v = m.group(2).rstrip(",")
        if raw_v in ("true", "True"):
            opts[k] = True
        elif raw_v in ("false", "False"):
            opts[k] = False
        elif re.fullmatch(r"-?\d+", raw_v):
            opts[k] = int(raw_v)
        else:
            opts[k] = raw_v

out: list[str] = []
if opts.get("threaded") is True and not has_cli_flag(("-threaded", "--threaded")):
    out.append("-threaded")
if opts.get("repeat") is True and not has_cli_flag(("-repeat", "--repeat")):
    times = opts.get("repeattimes", 0)
    out.append(f"-repeat={times if isinstance(times, int) else 0}")
if isinstance(opts.get("procs"), int) and int(opts["procs"]) > 0 and not has_cli_flag(("-procs", "--procs")):
    out.append(f"-procs={opts['procs']}")
sandbox = opts.get("sandbox")
if isinstance(sandbox, str) and sandbox and not has_cli_flag(("-sandbox", "--sandbox")):
    out.append(f"-sandbox={sandbox}")
if (opts.get("tmpdir") is True or opts.get("usetmpdir") is True) and not has_cli_flag(("-tmpdir", "--tmpdir")):
    out.append("-tmpdir")
if (opts.get("segv") is True or opts.get("handlesegv") is True) and not has_cli_flag(("-segv", "--segv")):
    out.append("-segv")

enables: list[str] = []
if opts.get("tun") is True or opts.get("netinjection") is True:
    enables.append("tun")
if opts.get("close_fds") is True or opts.get("closefds") is True:
    enables.append("close_fds")
if enables and not has_cli_flag(("-enable", "--enable", "-disable", "--disable")):
    out.append("-enable=" + ",".join(enables))

for item in out:
    print(item)
PY
    )
fi

TMPDIR_WORK=$(mktemp -d)
trap 'rm -rf "$TMPDIR_WORK"' EXIT

HOST_OS=$(go env GOHOSTOS 2>/dev/null || uname -s | tr '[:upper:]' '[:lower:]')
ln -s "$CPP_BIN" "$TMPDIR_WORK/cant-build-openbsd-on-${HOST_OS}"
ln -s "$CPP_BIN" "$TMPDIR_WORK/ecpp"

TMP_OUT="$TMPDIR_WORK/repro.c"
PATH="$TMPDIR_WORK:$PATH" "$PROG2C" \
    -os=openbsd \
    -arch="$ARCH" \
    -prog="$PROG" \
    "${HEADER_ARGS[@]}" \
    "${EXTRA_ARGS[@]}" \
    > "$TMP_OUT"

if [[ "$OUT" == "-" ]]; then
    cat "$TMP_OUT"
else
    mkdir -p "$(dirname "$OUT")"
    cp "$TMP_OUT" "$OUT"
    echo "generated: $OUT" >&2
fi
