#!/usr/bin/env bash

# Convert a NetBSD syzkaller program (.syz or .prog) to C source on a Linux
# host using syzkaller/bin/syz-prog2c, translating embedded '# {...}' option
# headers on line 1 into syz-prog2c flags.
# Modeled after scripts/openbsd/prog2c.sh and scripts/freebsd/prog2c.sh.
#
# Unlike FreeBSD and OpenBSD, syzkaller sets BuildOS=Linux for NetBSD so
# syz-prog2c runs directly with GNU cpp. Passing -build also works on Linux
# when --sourcedir (or SOURCEDIR_NETBSD / SOURCEDIR) points to a directory
# containing NetBSD `tools/` and `dest/`.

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
SYSROOT_ROOT="${SOURCEDIR_NETBSD:-${SOURCEDIR:-}}"
NO_HEADER_OPTS=false
EXTRA_ARGS=()

print_help() {
    echo "usage: $0 [ARGS] [--] [SYZ_PROG2C_FLAGS...]"
    echo "  args (optional):"
    echo "    -f, --file            <FILE>   input .syz or .prog file (default: $PROG)"
    echo "    -o, --output          <FILE>   output .c file, or '-' for stdout (default: $OUT)"
    echo "    -a, --arch            <ARCH>   target NetBSD arch (default: $ARCH)"
    echo "    -s, --sourcedir       <DIR>    NetBSD root containing tools/ and dest/ (needed only for -build)"
    echo "        --no-header-opts           ignore '# {...}' options comment on first line of input"
    echo "    -h, --help                     print help message"
    echo ""
    echo "  any additional flags (e.g. -threaded -repeat=0 -procs=8 -sandbox=none -tmpdir -segv)"
    echo "  are forwarded directly to syz-prog2c."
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
        -s | --sourcedir)
            SYSROOT_ROOT="$2"
            shift 2
            ;;
        --no-header-opts)
            NO_HEADER_OPTS=true
            shift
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

if [[ ! -x "$PROG2C" ]]; then
    echo "error: '$PROG2C' not found or not executable." >&2
    echo "hint: build it with 'make -C syzkaller prog2c' or 'make syzutils-netbsd'." >&2
    exit 1
fi

if [[ ! -f "$PROG" ]]; then
    echo "error: input program '$PROG' does not exist." >&2
    exit 1
fi

WANT_BUILD=false
for arg in "${EXTRA_ARGS[@]}"; do
    case "$arg" in
        -build | -build=true | --build | --build=true)
            WANT_BUILD=true
            ;;
    esac
done

TRIPLE="${ARCH}--netbsd"
if [[ "$ARCH" == "amd64" ]]; then
    TRIPLE="x86_64--netbsd"
fi

if [[ "$WANT_BUILD" == true && -z "$SYSROOT_ROOT" ]]; then
    for cand in \
        "${NETBSD_SRC:-$WORKSPACE/kernel/netbsd}/build" \
        "${NETBSD_SRC:-$WORKSPACE/kernel/netbsd}" \
        "${NETBSD_SRC:-$WORKSPACE/kernel/netbsd}/.."; do
        if [[ ( -x "$cand/tools/bin/${TRIPLE}-g++" || -x "$cand/tools/bin/${TRIPLE}-clang++" ) && -d "$cand/dest/usr/include" ]]; then
            SYSROOT_ROOT=$(realpath "$cand")
            break
        fi
    done
    if [[ -z "$SYSROOT_ROOT" ]]; then
        echo "error: -build requires NetBSD tools/ and dest/ sysroot; pass -s <DIR> or omit -build and compile inside the VM (scripts/netbsd/exec-c.sh)." >&2
        exit 1
    fi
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
if opts.get("vhci") is True or opts.get("vhci_injection") is True:
    enables.append("vhci_injection")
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
TMP_OUT="$TMPDIR_WORK/repro.c"

ENV_ARGS=()
if [[ -n "$SYSROOT_ROOT" ]]; then
    SYSROOT_ROOT=$(realpath "$SYSROOT_ROOT")
    ENV_ARGS+=(SOURCEDIR="$SYSROOT_ROOT" SOURCEDIR_NETBSD="$SYSROOT_ROOT")
    if [[ ! -x "$SYSROOT_ROOT/tools/bin/${TRIPLE}-g++" && -x "$SYSROOT_ROOT/tools/bin/${TRIPLE}-clang" ]]; then
        ENV_ARGS+=("SYZ_CC_netbsd_${ARCH}=$SYSROOT_ROOT/tools/bin/${TRIPLE}-clang")
    fi
fi

env "${ENV_ARGS[@]}" "$PROG2C" \
    -os=netbsd \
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
