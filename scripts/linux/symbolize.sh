#!/usr/bin/env bash

# Parse and symbolize a Linux kernel serial console or syzkaller crash log
# using syzkaller/bin/syz-symbolize (or Linux scripts/decode_stacktrace.sh)
# against vmlinux.
# Modeled after scripts/openbsd/symbolize.sh and scripts/ruxos/symbolize.sh.

set -euo pipefail

WORKSPACE=$(cd "$(dirname "$0")/../.." && pwd)

KERNEL_SRC="${LINUX_SRC:-$WORKSPACE/kernel/linux}"
KERNEL_OBJ="${LINUX_OBJ:-}"
ARCH="${LINUX_ARCH:-${ARCH:-amd64}}"
LOG="${LOG:-$WORKSPACE/repro/kernel.log}"
OUTDIR="$WORKSPACE/repro/symbolize"
OUTLOG="$WORKSPACE/repro/symbolize.log"
SYZKALLER_DIR="${SYZKALLER_DIR:-$WORKSPACE/syzkaller}"
USE_OUTDIR=true
EXPLICIT_OUTDIR=false
DECODE_STACKTRACE=false

print_help() {
    cat <<EOF
usage: $0 [ARGS]
  args (optional):
    -l, --log                    <LOGFILE>   input kernel log       (default: $LOG)
    -o, --outdir                 <OUTDIR>    symbolize output dir   (default: $OUTDIR)
        --outlog                 <OUTLOG>    symbolized report file, or '-' for stdout (default: $OUTLOG)
        --output                 <OUTLOG>    alias for --outlog (omits -outdir unless -o is passed)
    -s, --sourcedir              <SRC>       Linux kernel source    (default: $KERNEL_SRC)
    -k, --objdir, --kernel-obj   <OBJ>       dir containing vmlinux (default: same as --sourcedir)
    -a, --arch                   <ARCH>      target arch: amd64, arm64, riscv64, arm, 386 (default: $ARCH)
        --syzkaller              <DIR>       syzkaller checkout dir (default: $SYZKALLER_DIR)
        --decode-stacktrace                  use kernel scripts/decode_stacktrace.sh instead of syz-symbolize
    -h, --help                               print help message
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
        -l | --log)
            need_arg "$@"
            LOG="$2"
            shift 2
            ;;
        -o | --outdir)
            need_arg "$@"
            OUTDIR="$2"
            EXPLICIT_OUTDIR=true
            shift 2
            ;;
        --outlog)
            need_arg "$@"
            OUTLOG="$2"
            shift 2
            ;;
        --output)
            need_arg "$@"
            OUTLOG="$2"
            if [[ "$EXPLICIT_OUTDIR" == false ]]; then
                USE_OUTDIR=false
            fi
            shift 2
            ;;
        -s | --sourcedir)
            need_arg "$@"
            KERNEL_SRC="$2"
            shift 2
            ;;
        -k | --objdir | --kernel-obj)
            need_arg "$@"
            KERNEL_OBJ="$2"
            shift 2
            ;;
        -a | --arch)
            need_arg "$@"
            ARCH="$2"
            shift 2
            ;;
        --syzkaller)
            need_arg "$@"
            SYZKALLER_DIR="$2"
            shift 2
            ;;
        --decode-stacktrace)
            DECODE_STACKTRACE=true
            shift
            ;;
        -h | --help)
            print_help
            exit 0
            ;;
        *)
            echo "error: unknown arg: $1" >&2
            print_help >&2
            exit 1
            ;;
    esac
done

case "$ARCH" in
    amd64 | x86_64) SYZ_ARCH="amd64" ;;
    arm64 | aarch64) SYZ_ARCH="arm64" ;;
    riscv64 | riscv) SYZ_ARCH="riscv64" ;;
    arm | armhf | armel) SYZ_ARCH="arm" ;;
    386 | i386) SYZ_ARCH="386" ;;
    *)
        echo "error: unsupported architecture '$ARCH' (expected amd64, arm64, riscv64, arm, or 386)." >&2
        exit 1
        ;;
esac

if [[ ! -f "$LOG" ]]; then
    echo "error: kernel log '$LOG' does not exist." >&2
    exit 1
fi
if [[ ! -d "$KERNEL_SRC" ]]; then
    echo "error: kernel source directory '$KERNEL_SRC' does not exist." >&2
    exit 1
fi
KERNEL_SRC=$(realpath "$KERNEL_SRC")

TMPDIR_WORK=$(mktemp -d "${TMPDIR:-/tmp}/linux-symbolize.XXXXXX")
trap 'rm -rf "$TMPDIR_WORK"' EXIT

if [[ -z "$KERNEL_OBJ" ]]; then
    KERNEL_OBJ="$KERNEL_SRC"
elif [[ -f "$KERNEL_OBJ" ]]; then
    vmlinux_real=$(realpath "$KERNEL_OBJ")
    if [[ "$(basename "$vmlinux_real")" == "vmlinux" ]]; then
        KERNEL_OBJ=$(dirname "$vmlinux_real")
    else
        mkdir -p "$TMPDIR_WORK/obj"
        ln -s "$vmlinux_real" "$TMPDIR_WORK/obj/vmlinux"
        KERNEL_OBJ="$TMPDIR_WORK/obj"
    fi
elif [[ -d "$KERNEL_OBJ" ]]; then
    KERNEL_OBJ=$(realpath "$KERNEL_OBJ")
else
    echo "error: kernel obj path '$KERNEL_OBJ' does not exist." >&2
    exit 1
fi

if [[ ! -f "$KERNEL_OBJ/vmlinux" ]]; then
    echo "error: '$KERNEL_OBJ/vmlinux' not found." >&2
    echo "hint: build the kernel first with 'make linux' or pass --objdir <DIR>." >&2
    exit 1
fi

CLEAN_LOG="$TMPDIR_WORK/kernel.clean.log"

# Strip CR and ANSI escape sequences so QEMU ttyS0 output symbolizes cleanly.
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

RAW_REPORT="$TMPDIR_WORK/report.raw"

if [[ "$DECODE_STACKTRACE" == true ]]; then
    DECODE_SH="$KERNEL_SRC/scripts/decode_stacktrace.sh"
    if [[ ! -f "$DECODE_SH" ]]; then
        echo "error: '$DECODE_SH' not found in kernel source tree." >&2
        exit 1
    fi
    bash "$DECODE_SH" "$KERNEL_OBJ/vmlinux" "$KERNEL_SRC" < "$CLEAN_LOG" > "$RAW_REPORT"
else
    SYZ_SYMBOLIZE="$SYZKALLER_DIR/bin/syz-symbolize"
    if [[ ! -x "$SYZ_SYMBOLIZE" ]]; then
        echo "error: '$SYZ_SYMBOLIZE' not found or not executable." >&2
        echo "hint: build it with 'make -C syzkaller symbolize' or 'make syzutils-linux'." >&2
        exit 1
    fi

    SYMB_ARGS=(
        -os=linux
        -arch="$SYZ_ARCH"
        -kernel_src="$KERNEL_SRC"
        -kernel_obj="$KERNEL_OBJ"
    )
    if [[ "$USE_OUTDIR" == true && -n "$OUTDIR" ]]; then
        mkdir -p "$OUTDIR"
        SYMB_ARGS+=(-outdir="$OUTDIR")
    fi

    "$SYZ_SYMBOLIZE" "${SYMB_ARGS[@]}" "$CLEAN_LOG" > "$RAW_REPORT"
fi

python3 - "$RAW_REPORT" "$OUTLOG" <<'PY'
import os
import sys

src_path, out_path = sys.argv[1], sys.argv[2]
with open(src_path, encoding="utf-8", errors="replace") as f:
    text = f.read().replace("\r", "")

if out_path == "-":
    sys.stdout.write(text)
else:
    parent = os.path.dirname(os.path.abspath(out_path))
    if parent:
        os.makedirs(parent, exist_ok=True)
    with open(out_path, "w", encoding="utf-8") as f:
        f.write(text)
PY
