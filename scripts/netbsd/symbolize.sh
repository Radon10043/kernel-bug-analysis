#!/usr/bin/env bash

# Parse and symbolize a NetBSD kernel console or syzkaller crash log using
# syzkaller/bin/syz-symbolize against netbsd.gdb.
# Modeled after scripts/freebsd/symbolize.sh and scripts/openbsd/symbolize.sh.

set -euo pipefail

WORKSPACE=$(cd "$(dirname "$0")/../.." && pwd)

KERNEL_SRC="${NETBSD_SRC:-$WORKSPACE/kernel/netbsd}"
KERNEL_OBJ="${NETBSD_OBJ:-}"
ARCH="${NETBSD_ARCH:-amd64}"
LOG="$WORKSPACE/repro/kernel.log"
OUTDIR="$WORKSPACE/repro/symbolize"
OUTLOG="$WORKSPACE/repro/symbolize.log"
USE_OUTDIR=true
EXPLICIT_OUTDIR=false

print_help() {
    echo "usage: $0 [ARGS]"
    echo "  args (optional):"
    echo "    -l, --log        <LOGFILE>   input kernel log           (default: $LOG)"
    echo "    -o, --outdir     <OUTDIR>    symbolize output dir       (default: $OUTDIR)"
    echo "        --outlog     <OUTLOG>    symbolized report file, or '-' for stdout (default: $OUTLOG)"
    echo "        --output     <OUTLOG>    alias for --outlog (omits -outdir unless -o is passed)"
    echo "    -s, --sourcedir  <SRC>       NetBSD kernel source       (default: $KERNEL_SRC)"
    echo "        --objdir     <OBJ>       dir containing netbsd.gdb  (default: auto-detect under SRC)"
    echo "    -a, --arch       <ARCH>      target NetBSD arch         (default: $ARCH)"
    echo "    -h, --help                   print help message"
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        -l | --log)
            LOG="$2"
            shift 2
            ;;
        -o | --outdir)
            OUTDIR="$2"
            EXPLICIT_OUTDIR=true
            shift 2
            ;;
        --outlog)
            OUTLOG="$2"
            shift 2
            ;;
        --output)
            OUTLOG="$2"
            if [[ "$EXPLICIT_OUTDIR" == false ]]; then
                USE_OUTDIR=false
            fi
            shift 2
            ;;
        -s | --sourcedir)
            KERNEL_SRC="$2"
            shift 2
            ;;
        --objdir)
            KERNEL_OBJ="$2"
            shift 2
            ;;
        -a | --arch)
            ARCH="$2"
            shift 2
            ;;
        -h | --help)
            print_help
            exit 0
            ;;
        *)
            echo "unknown arg: $1" >&2
            print_help >&2
            exit 1
            ;;
    esac
done

if [[ ! -f "$LOG" ]]; then
    echo "error: kernel log '$LOG' does not exist." >&2
    exit 1
fi

if [[ -n "$KERNEL_OBJ" && -f "$KERNEL_OBJ" ]]; then
    KERNEL_OBJ=$(dirname "$(realpath "$KERNEL_OBJ")")
fi

if [[ -z "$KERNEL_OBJ" ]]; then
    for cand in \
        "$KERNEL_SRC/build/obj/netbsd.gdb" \
        "$KERNEL_SRC/obj/netbsd.gdb" \
        "$KERNEL_SRC/build/obj/sys/arch/$ARCH/compile/SYZKALLER/netbsd.gdb" \
        "$KERNEL_SRC/build/obj/sys/arch/$ARCH/compile/GENERIC/netbsd.gdb" \
        "$KERNEL_SRC/sys/arch/$ARCH/compile/obj/SYZKALLER/netbsd.gdb" \
        "$KERNEL_SRC/sys/arch/$ARCH/compile/obj/OMNISLASH/netbsd.gdb" \
        "$KERNEL_SRC/sys/arch/$ARCH/compile/obj/GENERIC_SYZKALLER/netbsd.gdb" \
        "$KERNEL_SRC/sys/arch/$ARCH/compile/SYZKALLER/netbsd.gdb"; do
        if [[ -f "$cand" ]]; then
            KERNEL_OBJ=$(dirname "$(realpath "$cand")")
            break
        fi
    done
    if [[ -z "$KERNEL_OBJ" ]]; then
        for search_root in "$KERNEL_SRC/build/obj" "$KERNEL_SRC/sys/arch/$ARCH/compile"; do
            if [[ -d "$search_root" ]]; then
                FOUND_GDB=$(find -L "$search_root" -maxdepth 6 -name 'netbsd.gdb' -print -quit 2>/dev/null || true)
                if [[ -n "$FOUND_GDB" ]]; then
                    KERNEL_OBJ=$(dirname "$(realpath "$FOUND_GDB")")
                    break
                fi
            fi
        done
    fi
fi

SYZ_SYMBOLIZE="$WORKSPACE/syzkaller/bin/syz-symbolize"
if [[ ! -x "$SYZ_SYMBOLIZE" ]]; then
    echo "error: '$SYZ_SYMBOLIZE' not found or not executable." >&2
    echo "hint: build it with 'make -C syzkaller symbolize' or 'make syzutils-netbsd'." >&2
    exit 1
fi

TMPDIR_WORK=$(mktemp -d)
trap 'rm -rf "$TMPDIR_WORK"' EXIT

CLEAN_LOG="$TMPDIR_WORK/kernel.clean.log"
python3 - "$LOG" "$CLEAN_LOG" <<'PY'
import re
import sys

src_path, dst_path = sys.argv[1], sys.argv[2]
ansi_re = re.compile(r"\x1b\[[0-9;?]*[A-Za-z]")
with open(src_path, "rb") as f:
    raw = f.read().decode("utf-8", "replace")
raw = raw.replace("\r\n", "\n").replace("\r", "")
raw = ansi_re.sub("", raw)
with open(dst_path, "w", encoding="utf-8") as f:
    f.write(raw)
PY

SYMB_ARGS=(
    -os=netbsd
    -arch="$ARCH"
    -kernel_src="$KERNEL_SRC"
)
if [[ "$USE_OUTDIR" == true && -n "$OUTDIR" ]]; then
    mkdir -p "$OUTDIR"
    SYMB_ARGS+=(-outdir="$OUTDIR")
fi
if [[ -n "$KERNEL_OBJ" ]]; then
    SYMB_ARGS+=(-kernel_obj="$KERNEL_OBJ")
fi

RAW_REPORT="$TMPDIR_WORK/report.raw"
"$SYZ_SYMBOLIZE" "${SYMB_ARGS[@]}" "$CLEAN_LOG" > "$RAW_REPORT"

# Strip CR and normalize host-specific NetBSD source prefixes (e.g. /path/to/src/sys/... -> sys/...)
python3 - "$RAW_REPORT" "$OUTLOG" "$KERNEL_SRC" <<'PY'
import os
import re
import sys

src_path, out_path, kernel_src = sys.argv[1], sys.argv[2], sys.argv[3]
with open(src_path, encoding="utf-8", errors="replace") as f:
    text = f.read().replace("\r", "")

for prefix in {kernel_src, os.path.realpath(kernel_src)}:
    if prefix:
        norm = prefix.rstrip("/") + "/"
        text = text.replace(norm, "")

# Collapse residual absolute paths pointing into NetBSD's sys/ or common/ tree
text = re.sub(r"(?<=[\s\"'])/(?:[^\s\"']+/)+(?=(?:sys|common|external)/)", "", text)

if out_path == "-":
    sys.stdout.write(text)
else:
    parent = os.path.dirname(os.path.abspath(out_path))
    if parent:
        os.makedirs(parent, exist_ok=True)
    with open(out_path, "w", encoding="utf-8") as f:
        f.write(text)
PY
