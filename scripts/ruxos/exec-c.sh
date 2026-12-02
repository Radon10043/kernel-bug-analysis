#!/usr/bin/env bash

# Cross-compile a C reproducer with musl, stage it into /bin/repro in a
# temporary rootfs copy, and boot RuxOS under QEMU with bounded timeout and
# serial console capture.
#
# Both unpatched and KASAN-patched RuxOS kernels map user VMAs in the upper
# canonical address space (starting at 0xffff800000000000 on x86_64/aarch64 and
# 0xffffffc800000000 on riscv64) and reject lower-half MAP_FIXED addresses in
# snatch_fixed_region(). When a syzkaller C reproducer contains lower-half
# DataOffset mappings (0x7f0000000000 from prog2c.sh, or 0x200000000000 /
# 0x20000000 from raw syz-prog2c), a relocated temporary source copy is
# compiled automatically unless --no-relocate-mmap is passed.

set -euo pipefail

WORKSPACE=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)

ARCH="${RUXOS_ARCH:-${ARCH:-x86_64}}"
REPRO="${REPRO:-$WORKSPACE/repro/repro.c}"
KERNEL_DIR="${RUXOS_SRC:-$WORKSPACE/kernel/ruxos}"
IMAGE_DIR="${RUXOS_IMAGE_DIR:-$WORKSPACE/image/ruxos}"
ROOTFS="${RUXOS_ROOTFS:-}"
LOG="${LOG:-$WORKSPACE/repro/kernel.log}"
TIMEOUT="${TIMEOUT:-20}"
STRICT_TIMEOUT=0
STATIC_LINK=0
RELOCATE_MMAP=1
CC_CLI="${CC_RUXOS:-}"
CFLAGS_CLI=""
declare -a QEMU_PASSTHRU=()
declare -a GUEST_ARGS=()

print_help() {
    cat <<EOF
usage: $0 [options] [-- GUEST_ARGS...]

options:
  -f, --file FILE                 Path to C reproducer (default: $REPRO)
  -k, --kernel-dir, --kernel DIR  RuxOS build directory or kernel image (default: $KERNEL_DIR)
  -r, --rootfs DIR                RuxOS 9p rootfs directory (default: $IMAGE_DIR/rootfs)
  -i, --image-dir DIR             RuxOS image directory (default: $IMAGE_DIR)
  -d, --disk, --scratch IMG       VirtIO block image to attach
      --no-disk                   Do not attach a VirtIO block device
      --no-snapshot               Write block changes back to DISK
      --stage SRC[:DST]           Additional host file/dir to stage into rootfs
      --arch ARCH                 Target architecture: x86_64, riscv64, or aarch64 (default: $ARCH)
      --cc BIN                    Explicit musl C compiler (default: ARCH-linux-musl-gcc)
      --cflags FLAGS              Override base C compiler flags (default: "-O2 -Wno-stringop-overflow -pthread")
      --static                    Compile as static PIE (-static-pie) instead of dynamic musl PIE
      --no-relocate-mmap          Do not relocate syzkaller lower-half MAP_FIXED addresses
      --cpu, --smp N              vCPU count forwarded to qemu.sh
      --mem MB                    Guest RAM in MiB forwarded to qemu.sh
      --accel tcg|kvm             QEMU accelerator forwarded to qemu.sh
      --kvm                       Alias for --accel kvm
      --no-kvm                    Alias for --accel tcg
      --net                       Enable user-mode VirtIO network device
      --no-net                    Disable VirtIO network device
  -p, --port HOST_PORT[:GUEST]    Forward host TCP port to guest port
  -l, --log LOGFILE               Serial console log file (default: $LOG)
  -t, --timeout SEC               Execution timeout in seconds, 0 to disable (default: $TIMEOUT)
      --strict-timeout            Exit with code 124 when --timeout expires
  -h, --help                      Print this help message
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
        -f | --file)
            need_arg "$@"
            REPRO="$2"
            shift 2
            ;;
        -k | --kernel-dir | --kernel)
            need_arg "$@"
            KERNEL_DIR="$2"
            shift 2
            ;;
        -r | --rootfs)
            need_arg "$@"
            ROOTFS="$2"
            shift 2
            ;;
        -i | --image-dir)
            need_arg "$@"
            IMAGE_DIR="$2"
            shift 2
            ;;
        -d | --disk | --scratch)
            need_arg "$@"
            QEMU_PASSTHRU+=("$1" "$2")
            shift 2
            ;;
        --no-disk | --no-snapshot | --kvm | --no-kvm | --net | --no-net)
            QEMU_PASSTHRU+=("$1")
            shift
            ;;
        --stage | --cpu | --smp | --mem | --accel | -p | --port)
            need_arg "$@"
            QEMU_PASSTHRU+=("$1" "$2")
            shift 2
            ;;
        --arch)
            need_arg "$@"
            ARCH="$2"
            shift 2
            ;;
        --cc)
            need_arg "$@"
            CC_CLI="$2"
            shift 2
            ;;
        --cflags)
            if [[ $# -lt 2 ]]; then
                echo "error: $1 requires an argument." >&2
                print_help >&2
                exit 1
            fi
            CFLAGS_CLI="$2"
            shift 2
            ;;
        --static)
            STATIC_LINK=1
            shift
            ;;
        --no-relocate-mmap)
            RELOCATE_MMAP=0
            shift
            ;;
        -l | --log)
            need_arg "$@"
            LOG="$2"
            shift 2
            ;;
        -t | --timeout)
            need_arg "$@"
            TIMEOUT="$2"
            shift 2
            ;;
        --strict-timeout)
            STRICT_TIMEOUT=1
            shift
            ;;
        --)
            shift
            GUEST_ARGS+=("$@")
            break
            ;;
        -h | --help)
            print_help
            exit 0
            ;;
        *)
            echo "error: unknown option: $1" >&2
            print_help >&2
            exit 1
            ;;
    esac
done

case "$ARCH" in
    x86_64 | riscv64 | aarch64) ;;
    *)
        echo "error: unsupported architecture '$ARCH' (expected x86_64, riscv64, or aarch64)" >&2
        exit 1
        ;;
esac

if [[ ! -f "$REPRO" ]]; then
    echo "error: C reproducer '$REPRO' does not exist." >&2
    exit 1
fi
if [[ ! "$TIMEOUT" =~ ^[0-9]+$ ]]; then
    echo "error: --timeout must be a non-negative integer in seconds (got: '$TIMEOUT')" >&2
    exit 1
fi

musl_cc="${CC_CLI:-${ARCH}-linux-musl-gcc}"
if ! command -v "$musl_cc" >/dev/null 2>&1; then
    for cand_dir in \
        "${MUSL_CROSS_DIR:-/opt/musl-cross}/${ARCH}-linux-musl-cross/bin" \
        "/opt/musl-cross/${ARCH}-linux-musl-cross/bin"; do
        if [[ -d "$cand_dir" ]]; then
            export PATH="$cand_dir:$PATH"
            break
        fi
    done
fi
if ! command -v "$musl_cc" >/dev/null 2>&1; then
    echo "error: musl C compiler '$musl_cc' not found." >&2
    exit 1
fi

tmp_dir=$(mktemp -d "${TMPDIR:-/tmp}/ruxos-exec-c.XXXXXX")
cleanup() {
    rm -rf "$tmp_dir"
}
trap cleanup EXIT

compile_src="$REPRO"
if [[ "$RELOCATE_MMAP" -eq 1 ]] && command -v python3 >/dev/null 2>&1; then
    relocated_src="$tmp_dir/repro-relocated.c"
    if python3 - "$REPRO" "$relocated_src" "$ARCH" <<'PY'; then
import pathlib
import re
import sys

src_path = pathlib.Path(sys.argv[1])
dst_path = pathlib.Path(sys.argv[2])
arch = sys.argv[3]

text = src_path.read_text(encoding="utf-8", errors="surrogateescape")
target_base = 0xFFFFFFE000000000 if arch == "riscv64" else 0xFFFFA00000000000

has_7f_syz = (
    "0x7f0000000000" in text
    or "0x7efffffff000" in text
    or "0x7efffefff000" in text
    or (
        "0x7f0000" in text
        and ("mmap" in text or "mremap" in text or "munmap" in text or "NONFAILING" in text)
    )
)
has_64bit_syz = (
    not has_7f_syz
    and ("0x200000000000" in text or "0x1ffffffff000" in text)
)
has_32bit_syz = (
    not has_7f_syz
    and not has_64bit_syz
    and "mmap" in text
    and ("0x20000000" in text or "0x1ffff000" in text)
)

if not has_7f_syz and not has_64bit_syz and not has_32bit_syz:
    sys.exit(1)

hex_re = re.compile(r"\b0x([0-9a-fA-F]+)([uUlL]*)\b")
count = 0

if has_7f_syz:
    orig_base = 0x7F0000000000
    lo, hi = 0x7EFF00000000, 0x7F0100000000
elif has_64bit_syz:
    orig_base = 0x200000000000
    lo, hi = 0x1FFFF0000000, 0x200100000000
else:
    orig_base = 0x20000000
    lo, hi = 0x1FFF0000, 0x22000000


def repl(match: re.Match[str]) -> str:
    global count
    digits, suffix = match.group(1), match.group(2)
    val = int(digits, 16)
    if lo <= val < hi:
        count += 1
        relocated = target_base + (val - orig_base)
        out_suffix = suffix if suffix else "ul"
        return f"0x{relocated:x}{out_suffix}"
    return match.group(0)


updated = hex_re.sub(repl, text)
updated = updated.replace("./syzkaller.", "/tmp/syzkaller.")
if count == 0:
    sys.exit(1)

dst_path.write_text(updated, encoding="utf-8", errors="surrogateescape")
print(
    f"[exec-c] relocated {count} syzkaller lower-half address literal(s) "
    f"(0x{orig_base:x} -> 0x{target_base:x}) for RuxOS user VMA layout",
    file=sys.stderr,
)
PY
        compile_src="$relocated_src"
    fi
fi

declare -a base_flags=()
if [[ -n "$CFLAGS_CLI" ]]; then
    read -r -a base_flags <<<"$CFLAGS_CLI"
else
    base_flags=(-O2 -Wno-stringop-overflow -pthread)
fi

declare -a link_flags=()
if [[ "$STATIC_LINK" -eq 1 ]]; then
    link_flags=(-static-pie)
else
    has_pie_flag=0
    for f in "${base_flags[@]}"; do
        if [[ "$f" == "-pie" || "$f" == "-static" || "$f" == "-static-pie" ]]; then
            has_pie_flag=1
            break
        fi
    done
    if [[ "$has_pie_flag" -eq 0 ]]; then
        link_flags=(-fPIE -pie)
    fi
fi

if [[ "$ARCH" == "x86_64" ]]; then
    has_red_zone_flag=0
    for f in "${base_flags[@]}"; do
        if [[ "$f" == "-mno-red-zone" || "$f" == "-mred-zone" ]]; then
            has_red_zone_flag=1
            break
        fi
    done
    if [[ "$has_red_zone_flag" -eq 0 ]]; then
        base_flags+=(-mno-red-zone)
    fi
fi

repro_bin="$tmp_dir/repro"
if [[ "$STATIC_LINK" -eq 1 ]]; then
    if ! "$musl_cc" "${base_flags[@]}" "${link_flags[@]}" "$compile_src" -o "$repro_bin" 2>"$tmp_dir/cc.err"; then
        cat "$tmp_dir/cc.err" >&2
        echo "[exec-c] retrying with -static ..." >&2
        "$musl_cc" "${base_flags[@]}" -static "$compile_src" -o "$repro_bin"
    fi
else
    "$musl_cc" "${base_flags[@]}" "${link_flags[@]}" "$compile_src" -o "$repro_bin"
fi
chmod 0755 "$repro_bin"

qemu_cmd=(
    bash "$WORKSPACE/scripts/ruxos/qemu.sh"
    --arch "$ARCH"
    -k "$KERNEL_DIR"
    -i "$IMAGE_DIR"
    -l "$LOG"
    -t "$TIMEOUT"
    --stage "${repro_bin}:/bin/repro"
)
if [[ -n "$ROOTFS" ]]; then
    qemu_cmd+=(-r "$ROOTFS")
fi
if [[ ${#QEMU_PASSTHRU[@]} -gt 0 ]]; then
    qemu_cmd+=("${QEMU_PASSTHRU[@]}")
fi
qemu_cmd+=(-- /bin/repro "${GUEST_ARGS[@]}")

set +e
TMPDIR="$tmp_dir" "${qemu_cmd[@]}"
rc=$?
set -e

if ((TIMEOUT > 0)) && [[ "$rc" -eq 124 || "$rc" -eq 137 ]]; then
    echo "[exec-c] execution bounded at ${TIMEOUT}s timeout (serial log: $LOG)" >&2
    if [[ "$STRICT_TIMEOUT" -eq 1 ]]; then
        exit "$rc"
    fi
    exit 0
fi
exit "$rc"
