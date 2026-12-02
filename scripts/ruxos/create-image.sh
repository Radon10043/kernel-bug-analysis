#!/usr/bin/env bash

# Populate a RuxOS virtio-9p rootfs directory (including the architecture's
# musl dynamic linker and optional RuxOS syz-executor) alongside a companion
# 64 MiB FAT32 scratch disk image.
#
# usage:
#   scripts/ruxos/create-image.sh [-o <OUTDIR>] [-s <SOURCEDIR>] [--arch <ARCH>]

set -euo pipefail

WORKSPACE=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)

ARCH="${RUXOS_ARCH:-${ARCH:-x86_64}}"
OUT_DIR="${RUXOS_IMAGE_DIR:-${OUT_DIR:-$WORKSPACE/image/ruxos}}"
SOURCE_DIR="${RUXOS_SRC:-$WORKSPACE/kernel/ruxos}"
SYZKALLER_DIR="${SYZKALLER_DIR:-$WORKSPACE/syzkaller}"
EXECUTOR_CLI=""
REQUIRE_EXECUTOR=0
SKIP_EXECUTOR=0
SCRATCH_SIZE_MB=64

usage() {
    cat <<EOF
Usage: $0 [options]

Options:
  -o, --out DIR                  Output image directory (default: $OUT_DIR)
  -s, --sourcedir, --source DIR  RuxOS source tree used to locate musl sources
                                 if x86_64 no-red-zone libc.so must be built
                                 (default: $SOURCE_DIR)
      --arch ARCH                Target architecture: x86_64, riscv64, or aarch64
                                 (default: $ARCH)
      --syzkaller DIR            Syzkaller checkout directory (default: $SYZKALLER_DIR)
      --executor FILE            Explicit RuxOS syz-executor binary to stage
      --with-executor            Require staging /bin/syz-executor (fail if absent)
      --no-executor              Skip staging /bin/syz-executor even if available
      --scratch-size-mb MB       Companion FAT32 scratch.img size in MiB (default: $SCRATCH_SIZE_MB)
  -h, --help                     Show this help

Outputs written to OUT:
  rootfs/                        9p rootfs hierarchy (/bin, /lib, /tmp, /dev, /proc, /sys, /etc, /mnt)
  rootfs/lib/ld-musl-ARCH.so.1   Architecture-matched musl dynamic linker (-mno-red-zone on x86_64)
  rootfs/bin/syz-executor        RuxOS syz-executor binary (when available)
  scratch.img                    FAT32 companion disk image pre-populated with /overlay
EOF
}

need_arg() {
    if [[ -z "${2:-}" || "${2}" == --* ]]; then
        echo "error: $1 requires an argument" >&2
        usage >&2
        exit 1
    fi
}

while (($#)); do
    case "$1" in
        -o | --out)
            need_arg "$1" "${2-}"
            OUT_DIR="$2"
            shift 2
            ;;
        -s | --sourcedir | --source)
            need_arg "$1" "${2-}"
            SOURCE_DIR="$2"
            shift 2
            ;;
        --arch)
            need_arg "$1" "${2-}"
            ARCH="$2"
            shift 2
            ;;
        --syzkaller)
            need_arg "$1" "${2-}"
            SYZKALLER_DIR="$2"
            shift 2
            ;;
        --executor)
            need_arg "$1" "${2-}"
            EXECUTOR_CLI="$2"
            shift 2
            ;;
        --with-executor)
            REQUIRE_EXECUTOR=1
            shift
            ;;
        --no-executor)
            SKIP_EXECUTOR=1
            shift
            ;;
        --scratch-size-mb)
            need_arg "$1" "${2-}"
            SCRATCH_SIZE_MB="$2"
            shift 2
            ;;
        -h | --help)
            usage
            exit 0
            ;;
        *)
            echo "error: unknown option: $1" >&2
            usage >&2
            exit 1
            ;;
    esac
done

case "$ARCH" in
    x86_64 | riscv64 | aarch64) ;;
    *)
        echo "error: RuxOS rootfs supports --arch x86_64, riscv64, or aarch64 (got: $ARCH)" >&2
        exit 1
        ;;
esac

if [[ "$REQUIRE_EXECUTOR" == "1" && "$SKIP_EXECUTOR" == "1" ]]; then
    echo "error: --with-executor and --no-executor cannot be combined" >&2
    exit 1
fi
if [[ ! "$SCRATCH_SIZE_MB" =~ ^[1-9][0-9]*$ ]]; then
    echo "error: --scratch-size-mb must be a positive integer (got: '$SCRATCH_SIZE_MB')" >&2
    exit 1
fi

cross="${CROSS_COMPILE:-${ARCH}-linux-musl-}"
if ! command -v "${cross}gcc" >/dev/null 2>&1; then
    for cand_dir in \
        "${MUSL_CROSS_DIR:-/opt/musl-cross}/${ARCH}-linux-musl-cross/bin" \
        "/opt/musl-cross/${ARCH}-linux-musl-cross/bin"; do
        if [[ -d "$cand_dir" ]]; then
            export PATH="$cand_dir:$PATH"
            break
        fi
    done
fi
if ! command -v "${cross}gcc" >/dev/null 2>&1; then
    echo "error: cross compiler not found: ${cross}gcc" >&2
    exit 1
fi

case "$ARCH" in
    x86_64) target_arch="amd64" ;;
    riscv64) target_arch="riscv64" ;;
    aarch64) target_arch="arm64" ;;
esac

validate_ruxos_executor() {
    local bin=$1
    local expected_interp="/lib/ld-musl-${ARCH}.so.1"
    local readelf_bin=""
    if command -v "${cross}readelf" >/dev/null 2>&1; then
        readelf_bin="${cross}readelf"
    elif command -v readelf >/dev/null 2>&1; then
        readelf_bin="readelf"
    else
        echo "error: required tool not found: ${cross}readelf or readelf" >&2
        exit 1
    fi

    local interp
    interp=$("$readelf_bin" -lW "$bin" 2>/dev/null | sed -n 's/.*\[Requesting program interpreter: \(.*\)\].*/\1/p' | head -n1)
    if [[ "$interp" != "$expected_interp" ]]; then
        echo "error: invalid RuxOS syz-executor '$bin': dynamic linker is '${interp:-none}', expected '$expected_interp'" >&2
        exit 1
    fi
}

find_musl_source_dir() {
    if [[ -n "${MUSL_SRC_DIR:-}" && -f "${MUSL_SRC_DIR}/configure" ]]; then
        printf '%s\n' "$MUSL_SRC_DIR"
        return 0
    fi
    local base_dir cand
    local -a search_roots=()
    if [[ -d "$SOURCE_DIR" ]]; then
        search_roots+=("$SOURCE_DIR")
        local raw_origin
        raw_origin=$(git -C "$SOURCE_DIR" config --get remote.origin.url 2>/dev/null || true)
        if [[ -n "$raw_origin" && -d "$raw_origin" ]]; then
            search_roots+=("$raw_origin")
        fi
    fi
    if [[ -d "$WORKSPACE/kernel/ruxos" ]]; then
        search_roots+=("$WORKSPACE/kernel/ruxos")
    fi
    for base_dir in "${search_roots[@]}"; do
        for cand in "$base_dir"/ulib/ruxmusl/musl-*; do
            if [[ -f "$cand/configure" ]]; then
                printf '%s\n' "$cand"
                return 0
            fi
        done
    done
    return 1
}

ensure_x86_64_no_red_zone_libc() {
    local prebuilt="${MUSL_CROSS_DIR:-/opt/musl-cross}/x86_64-linux-musl-no-red-zone/lib/libc.so"
    local cache_dir="${XDG_CACHE_HOME:-${TMPDIR:-/tmp}/.cache}/musl-x86_64-no-red-zone"
    local cached="$cache_dir/lib/libc.so"

    if [[ -n "${MUSL_NO_RED_ZONE_LIBC:-}" && -f "${MUSL_NO_RED_ZONE_LIBC}" ]]; then
        printf '%s\n' "$MUSL_NO_RED_ZONE_LIBC"
        return 0
    fi
    if [[ -f "$prebuilt" ]]; then
        printf '%s\n' "$prebuilt"
        return 0
    fi
    if [[ -f "$cached" ]]; then
        printf '%s\n' "$cached"
        return 0
    fi

    local build_tmp musl_src=""
    build_tmp=$(mktemp -d)
    (
        trap 'rm -rf "$build_tmp"' EXIT
        if musl_src=$(find_musl_source_dir); then
            cp -a "$musl_src" "$build_tmp/musl"
        else
            local musl_ver="1.2.3"
            command -v wget >/dev/null 2>&1 || {
                echo "error: musl source not found in $SOURCE_DIR/ulib/ruxmusl and wget is unavailable" >&2
                exit 1
            }
            wget -q "https://musl.libc.org/releases/musl-${musl_ver}.tar.gz" -O "$build_tmp/musl.tar.gz"
            mkdir -p "$build_tmp/src"
            tar -xzf "$build_tmp/musl.tar.gz" -C "$build_tmp/src"
            mv "$build_tmp/src/musl-${musl_ver}" "$build_tmp/musl"
        fi
        mkdir -p "$build_tmp/build"
        cd "$build_tmp/build"
        echo "[create-image] building x86_64 musl libc.so with -mno-red-zone ..." >&2
        ../musl/configure \
            --prefix=/usr/local/musl \
            --exec-prefix=/usr/local/musl \
            --syslibdir=/lib \
            ARCH=x86_64 \
            CC="${cross}gcc" \
            CROSS_COMPILE="$cross" \
            CFLAGS="-O3 -g -mno-red-zone" >/dev/null
        make -j"$(nproc)" lib/libc.so >/dev/null
        install -Dm755 lib/libc.so "$cached"
    ) >&2
    printf '%s\n' "$cached"
}

if [[ "$ARCH" == "x86_64" ]]; then
    libc_so=$(ensure_x86_64_no_red_zone_libc)
else
    libc_so=$("${cross}gcc" -print-file-name=libc.so)
fi
if [[ ! -f "$libc_so" ]]; then
    echo "error: cannot locate musl libc.so for $ARCH: $libc_so" >&2
    exit 1
fi

executor_bin=""
if [[ "$SKIP_EXECUTOR" == "0" ]]; then
    if [[ -n "$EXECUTOR_CLI" ]]; then
        if [[ ! -f "$EXECUTOR_CLI" ]]; then
            echo "error: specified --executor binary not found: $EXECUTOR_CLI" >&2
            exit 1
        fi
        validate_ruxos_executor "$EXECUTOR_CLI"
        executor_bin=$(realpath "$EXECUTOR_CLI")
    else
        cand_executor="$SYZKALLER_DIR/bin/linux_${target_arch}/syz-executor-ruxos"
        if [[ ! -f "$cand_executor" && "$REQUIRE_EXECUTOR" == "1" && -f "$SYZKALLER_DIR/Makefile" ]] &&
            grep -q '^executor_ruxos:' "$SYZKALLER_DIR/Makefile" 2>/dev/null; then
            make -C "$SYZKALLER_DIR" TARGETOS=linux TARGETARCH="$target_arch" executor_ruxos >&2
        fi
        if [[ -f "$cand_executor" ]]; then
            validate_ruxos_executor "$cand_executor"
            executor_bin=$(realpath "$cand_executor")
        elif [[ "$REQUIRE_EXECUTOR" == "1" ]]; then
            echo "error: RuxOS syz-executor not found at '$cand_executor' (pass --executor FILE or omit --with-executor for C reproducers)" >&2
            exit 1
        fi
    fi
fi

out=$(realpath -m "$OUT_DIR")
rootfs="$out/rootfs"
mkdir -p \
    "$rootfs/bin" \
    "$rootfs/lib" \
    "$rootfs/tmp" \
    "$rootfs/dev" \
    "$rootfs/proc" \
    "$rootfs/sys" \
    "$rootfs/etc" \
    "$rootfs/mnt"
chmod 1777 "$rootfs/tmp"

cp -f "$libc_so" "$rootfs/lib/ld-musl-${ARCH}.so.1"
chmod 0755 "$rootfs/lib/ld-musl-${ARCH}.so.1"

if [[ -n "$executor_bin" ]]; then
    cp -f "$executor_bin" "$rootfs/bin/syz-executor"
    chmod 0755 "$rootfs/bin/syz-executor"
elif [[ "$SKIP_EXECUTOR" == "0" ]]; then
    echo "note: RuxOS syz-executor not present; created C-repro rootfs at $rootfs without /bin/syz-executor" >&2
fi

scratch_img="$out/scratch.img"
rm -f "$scratch_img"
if command -v truncate >/dev/null 2>&1; then
    truncate -s "${SCRATCH_SIZE_MB}M" "$scratch_img"
else
    python3 - "$scratch_img" "$((SCRATCH_SIZE_MB * 1024 * 1024))" <<'PY'
import sys

with open(sys.argv[1], "wb") as f:
    f.truncate(int(sys.argv[2]))
PY
fi

mkfs_fat_bin=""
for cand in mkfs.fat /usr/sbin/mkfs.fat /sbin/mkfs.fat \
    mkfs.vfat /usr/sbin/mkfs.vfat /sbin/mkfs.vfat; do
    if command -v "$cand" >/dev/null 2>&1; then
        mkfs_fat_bin=$(command -v "$cand")
        break
    fi
done
if [[ -n "$mkfs_fat_bin" ]]; then
    "$mkfs_fat_bin" -F 32 "$scratch_img" >/dev/null
elif command -v mformat >/dev/null 2>&1; then
    mformat -i "$scratch_img" -F ::
else
    echo "error: required tool not found: mkfs.fat, mkfs.vfat, or mformat" >&2
    exit 1
fi
if command -v mmd >/dev/null 2>&1; then
    mmd -i "$scratch_img" ::/overlay >/dev/null 2>&1 || true
fi

echo "RuxOS rootfs created at $rootfs (scratch image: $scratch_img)"
