#!/usr/bin/env bash

# Parse and symbolize an OpenBSD kernel console or syzkaller crash log using
# syzkaller/bin/syz-symbolize against bsd.gdb.
# Modeled after scripts/freebsd/symbolize.sh and scripts/ruxos/symbolize.sh.

set -euo pipefail

WORKSPACE=$(cd "$(dirname "$0")/../.." && pwd)

KERNEL_SRC="${OPENBSD_SRC:-$WORKSPACE/kernel/openbsd}"
KERNEL_OBJ="${OPENBSD_OBJ:-}"
LOG="$WORKSPACE/repro/kernel.log"
OUTDIR="$WORKSPACE/repro/symbolize"
OUTLOG="$WORKSPACE/repro/symbolize.log"
USE_OUTDIR=true

print_help() {
    echo "usage: $0 [ARGS]"
    echo "  args (optional):"
    echo "    -l, --log        <LOGFILE>   input kernel log       (default: $LOG)"
    echo "    -o, --outdir     <OUTDIR>    symbolize output dir   (default: $OUTDIR)"
    echo "        --outlog     <OUTLOG>    symbolized report file, or '-' for stdout (default: $OUTLOG)"
    echo "        --output     <OUTLOG>    alias for --outlog (omits -outdir unless -o is passed)"
    echo "    -s, --sourcedir  <SRC>       OpenBSD kernel source  (default: $KERNEL_SRC)"
    echo "        --objdir     <OBJ>       dir containing bsd.gdb (default: auto-detect under SRC)"
    echo "    -h, --help                   print help message"
}

EXPLICIT_OUTDIR=false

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
        "$KERNEL_SRC/obj/bsd.gdb" \
        "$KERNEL_SRC/build/bsd.gdb" \
        "$KERNEL_SRC/sys/arch/amd64/compile/SYZKALLER/obj/bsd.gdb" \
        "$KERNEL_SRC/sys/arch/amd64/compile/SYZKALLER/bsd.gdb" \
        "$KERNEL_SRC/sys/arch/amd64/compile/OMNISLASH/obj/bsd.gdb" \
        "$KERNEL_SRC/sys/arch/amd64/compile/OMNISLASH/bsd.gdb"; do
        if [[ -f "$cand" ]]; then
            KERNEL_OBJ=$(dirname "$(realpath "$cand")")
            break
        fi
    done
    if [[ -z "$KERNEL_OBJ" && -d "$KERNEL_SRC/sys/arch/amd64/compile" ]]; then
        FOUND_GDB=$(find -L "$KERNEL_SRC/sys/arch/amd64/compile" -maxdepth 3 -name 'bsd.gdb' -print -quit 2>/dev/null || true)
        if [[ -n "$FOUND_GDB" ]]; then
            KERNEL_OBJ=$(dirname "$(realpath "$FOUND_GDB")")
        fi
    fi
fi

SYZ_SYMBOLIZE="$WORKSPACE/syzkaller/bin/syz-symbolize"
if [[ ! -x "$SYZ_SYMBOLIZE" ]]; then
    echo "error: '$SYZ_SYMBOLIZE' not found or not executable." >&2
    echo "hint: build it with 'make -C syzkaller symbolize' or 'make syzutils-openbsd'." >&2
    exit 1
fi

TMPDIR_WORK=$(mktemp -d)
trap 'rm -rf "$TMPDIR_WORK"' EXIT

CLEAN_LOG="$TMPDIR_WORK/kernel.clean.log"

# Strip CR / ANSI escapes and rejoin DDB 80-column-wrapped stack-trace frames
# (when ddb.max_width=80 split e.g. 'amap_copy(...) at ama\np_copy+0x257')
# without altering panic/trap title lines.
python3 - "$LOG" "$CLEAN_LOG" <<'PY'
import re
import sys

src_path, dst_path = sys.argv[1], sys.argv[2]
ansi_re = re.compile(r"\x1b\[[0-9;?]*[A-Za-z]")
frame_start_re = re.compile(r"^[A-Za-z_][A-Za-z0-9_]*\(.*\) at ")
cont_re = re.compile(r"^[0-9A-Za-z_+x,()]+$")

with open(src_path, "rb") as f:
    raw = f.read().decode("utf-8", "replace")

raw = raw.replace("\r\n", "\n").replace("\r", "")
raw = ansi_re.sub("", raw)
lines = raw.split("\n")

out: list[str] = []
in_trace = False
i = 0
n = len(lines)
while i < n:
    line = lines[i]
    if line.startswith("Stopped at"):
        in_trace = True
    elif line.startswith("end trace frame") or line.startswith("ddb{") or line.startswith("ddb>"):
        in_trace = False

    if in_trace and 76 <= len(line) <= 80 and i + 1 < n:
        nxt = lines[i + 1]
        if (
            nxt
            and not nxt.startswith(("end of kernel", "end trace frame", "Stopped at", "ddb", "https://"))
            and not frame_start_re.match(nxt)
            and cont_re.match(nxt)
        ):
            line = line + nxt
            i += 2
            out.append(line)
            continue
    out.append(line)
    i += 1

with open(dst_path, "w", encoding="utf-8") as f:
    f.write("\n".join(out))
PY

SYMB_ARGS=(
    -os=openbsd
    -arch=amd64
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

# Strip CR and normalize VM-internal OpenBSD build prefixes (e.g.
# root/openbsd-<commit>/sys/... -> sys/...) when symbolizing against bsd.gdb
# built inside a guest image.
python3 - "$RAW_REPORT" "$OUTLOG" <<'PY'
import os
import re
import sys

src_path, out_path = sys.argv[1], sys.argv[2]
with open(src_path, encoding="utf-8", errors="replace") as f:
    text = f.read().replace("\r", "")

text = re.sub(r"\broot/openbsd-[A-Za-z0-9._-]+/sys/", "sys/", text)
text = re.sub(r"\broot/openbsd-src/sys/", "sys/", text)

# Drop spurious CORRUPTED 'TITLE: uvm_fault' blocks triggered by a stack frame
# 'uvm_fault(...) at uvm_fault+0x...' inside an earlier panic's DDB backtrace.
blocks = re.split(r"(?=^TITLE: )", text, flags=re.MULTILINE)
if len(blocks) > 1:
    kept: list[str] = []
    for blk in blocks:
        if (
            kept
            and blk.startswith("TITLE: uvm_fault\nCORRUPTED: true")
            and re.search(r"\n\nuvm_fault\([^)]*\) at uvm_fault\+0x", blk)
        ):
            continue
        kept.append(blk)
    text = "".join(kept)

if out_path == "-":
    sys.stdout.write(text)
else:
    parent = os.path.dirname(os.path.abspath(out_path))
    if parent:
        os.makedirs(parent, exist_ok=True)
    with open(out_path, "w", encoding="utf-8") as f:
        f.write(text)
PY
