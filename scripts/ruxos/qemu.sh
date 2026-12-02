#!/usr/bin/env bash

# Boot a RuxOS kernel in QEMU with a per-run temporary copy of the 9p rootfs
# for isolated bug reproduction and verification.
#
# usage:
#   scripts/ruxos/qemu.sh [--stage repro:/bin/repro] [-- /bin/repro]

set -euo pipefail

WORKSPACE=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)

ARCH="${RUXOS_ARCH:-${ARCH:-x86_64}}"
KERNEL_DIR="${RUXOS_SRC:-$WORKSPACE/kernel/ruxos}"
IMAGE_DIR="${RUXOS_IMAGE_DIR:-$WORKSPACE/image/ruxos}"
ROOTFS="${RUXOS_ROOTFS:-}"
DISK_IMG=""
NO_DISK=0
SNAPSHOT=1
IN_PLACE_ROOTFS=0
SMP="${SMP:-2}"
MEM="${MEM:-2048}"
ACCEL="${ACCEL:-tcg}"
LOG="${LOG:-$WORKSPACE/repro/kernel.log}"
APPEND_LOG=0
TIMEOUT="${TIMEOUT:-0}"
ENABLE_NET=1
QEMU_BIN=""
BIOS_PATH=""
declare -a STAGE_SPECS=()
declare -a GUESTFWD_SPECS=()
declare -a HOSTFWD_SPECS=()
declare -a GUEST_CMD=()

print_help() {
    cat <<EOF
usage: $0 [options] [--] [GUEST_ELF [GUEST_ARGS...]]

options:
  -k, --kernel-dir, --kernel DIR  RuxOS build directory or kernel image path
                                  (default: $KERNEL_DIR)
  -r, --rootfs DIR                RuxOS 9p rootfs directory (default: $IMAGE_DIR/rootfs)
  -i, --image-dir DIR             RuxOS image directory containing rootfs/ and scratch.img
                                  (default: $IMAGE_DIR)
      --in-place-rootfs           Use ROOTFS directly instead of a temporary copy
  -d, --disk, --scratch IMG       VirtIO block image (default: IMAGE_DIR/scratch.img if present)
      --no-disk                   Do not attach a VirtIO block device
      --no-snapshot               Write block changes back to DISK instead of snapshot=on
      --stage SRC[:DST]           Stage host file/dir into rootfs (repeatable; default DST: /bin/BASENAME)
      --arch ARCH                 Target architecture: x86_64, riscv64, or aarch64 (default: $ARCH)
      --qemu-bin BIN              QEMU system binary override (default: qemu-system-ARCH)
      --bios FILE                 Firmware image for riscv64 (default: KERNEL_DIR/opensbi.bin)
      --cpu, --smp N              vCPU count (default: $SMP)
      --mem MB                    Guest RAM in MiB (default: $MEM)
      --accel tcg|kvm             QEMU accelerator (default: $ACCEL)
      --kvm                       Alias for --accel kvm
      --no-kvm                    Alias for --accel tcg
  -l, --log LOGFILE               Serial console log file (default: $LOG)
      --append-log                Append serial console output to LOGFILE instead of truncating
  -t, --timeout SEC               Bound QEMU execution in seconds, 0 to disable (default: $TIMEOUT)
      --net                       Attach user-mode VirtIO network device (default)
      --no-net                    Do not attach a VirtIO network device
      --guestfwd SPEC             Add user-net guestfwd rule, e.g. tcp:10.0.2.100:12345-tcp:127.0.0.1:40000
  -p, --port HOST_PORT[:GUEST]    Forward host TCP port to guest port (default guest port: 8080)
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
        --in-place-rootfs)
            IN_PLACE_ROOTFS=1
            shift
            ;;
        -d | --disk | --scratch)
            need_arg "$@"
            DISK_IMG="$2"
            NO_DISK=0
            shift 2
            ;;
        --no-disk)
            NO_DISK=1
            DISK_IMG=""
            shift
            ;;
        --no-snapshot)
            SNAPSHOT=0
            shift
            ;;
        --stage)
            need_arg "$@"
            STAGE_SPECS+=("$2")
            shift 2
            ;;
        --arch)
            need_arg "$@"
            ARCH="$2"
            shift 2
            ;;
        --qemu-bin)
            need_arg "$@"
            QEMU_BIN="$2"
            shift 2
            ;;
        --bios)
            need_arg "$@"
            BIOS_PATH="$2"
            shift 2
            ;;
        --cpu | --smp)
            need_arg "$@"
            SMP="$2"
            shift 2
            ;;
        --mem)
            need_arg "$@"
            MEM="$2"
            shift 2
            ;;
        --accel)
            need_arg "$@"
            ACCEL="$2"
            shift 2
            ;;
        --kvm)
            ACCEL="kvm"
            shift
            ;;
        --no-kvm)
            ACCEL="tcg"
            shift
            ;;
        -l | --log)
            need_arg "$@"
            LOG="$2"
            shift 2
            ;;
        --append-log)
            APPEND_LOG=1
            shift
            ;;
        -t | --timeout)
            need_arg "$@"
            TIMEOUT="$2"
            shift 2
            ;;
        --net)
            ENABLE_NET=1
            shift
            ;;
        --no-net)
            ENABLE_NET=0
            shift
            ;;
        --guestfwd)
            need_arg "$@"
            GUESTFWD_SPECS+=("$2")
            ENABLE_NET=1
            shift 2
            ;;
        -p | --port)
            need_arg "$@"
            HOSTFWD_SPECS+=("$2")
            ENABLE_NET=1
            shift 2
            ;;
        --)
            shift
            GUEST_CMD+=("$@")
            break
            ;;
        -h | --help)
            print_help
            exit 0
            ;;
        -*)
            echo "error: unknown option: $1" >&2
            print_help >&2
            exit 1
            ;;
        *)
            GUEST_CMD+=("$@")
            break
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

case "$ACCEL" in
    tcg | kvm) ;;
    *)
        echo "error: --accel must be 'tcg' or 'kvm' (got: '$ACCEL')" >&2
        exit 1
        ;;
esac

if [[ ! "$SMP" =~ ^[1-9][0-9]*$ ]]; then
    echo "error: --smp must be a positive integer (got: '$SMP')" >&2
    exit 1
fi
if [[ ! "$MEM" =~ ^[1-9][0-9]*$ ]]; then
    echo "error: --mem must be a positive integer in MiB (got: '$MEM')" >&2
    exit 1
fi
if [[ ! "$TIMEOUT" =~ ^[0-9]+$ ]]; then
    echo "error: --timeout must be a non-negative integer in seconds (got: '$TIMEOUT')" >&2
    exit 1
fi

kernel_img=""
if [[ -f "$KERNEL_DIR" ]]; then
    kernel_img=$(realpath "$KERNEL_DIR")
    KERNEL_DIR=$(dirname "$kernel_img")
elif [[ -d "$KERNEL_DIR" ]]; then
    KERNEL_DIR=$(realpath "$KERNEL_DIR")
    if [[ "$ARCH" == "x86_64" ]]; then
        kernel_img="$KERNEL_DIR/kernel.elf"
    else
        kernel_img="$KERNEL_DIR/kernel.bin"
    fi
else
    echo "error: kernel path not found: $KERNEL_DIR" >&2
    exit 1
fi

if [[ ! -f "$kernel_img" ]]; then
    echo "error: RuxOS kernel image not found: $kernel_img" >&2
    exit 1
fi

if [[ "$ARCH" == "riscv64" ]]; then
    if [[ -z "$BIOS_PATH" ]]; then
        BIOS_PATH="$KERNEL_DIR/opensbi.bin"
    fi
    if [[ ! -f "$BIOS_PATH" ]]; then
        echo "error: riscv64 OpenSBI firmware not found: $BIOS_PATH" >&2
        exit 1
    fi
    BIOS_PATH=$(realpath "$BIOS_PATH")
fi

if [[ -z "$ROOTFS" ]]; then
    ROOTFS="$IMAGE_DIR/rootfs"
elif [[ -d "$ROOTFS/rootfs" && ! -d "$ROOTFS/lib" ]]; then
    IMAGE_DIR="$ROOTFS"
    ROOTFS="$ROOTFS/rootfs"
else
    IMAGE_DIR=$(dirname "$(realpath -m "$ROOTFS")")
fi

if [[ ! -d "$ROOTFS" ]]; then
    echo "error: RuxOS rootfs directory not found: $ROOTFS" >&2
    echo "hint: create it first with 'scripts/ruxos/create-image.sh'." >&2
    exit 1
fi
ROOTFS=$(realpath "$ROOTFS")

if [[ "$NO_DISK" -eq 0 ]]; then
    if [[ -n "$DISK_IMG" ]]; then
        if [[ ! -f "$DISK_IMG" ]]; then
            echo "error: disk image not found: $DISK_IMG" >&2
            exit 1
        fi
        DISK_IMG=$(realpath "$DISK_IMG")
    elif [[ -f "$IMAGE_DIR/scratch.img" ]]; then
        DISK_IMG=$(realpath "$IMAGE_DIR/scratch.img")
    elif [[ -f "$WORKSPACE/image/ruxos/scratch.img" ]]; then
        DISK_IMG=$(realpath "$WORKSPACE/image/ruxos/scratch.img")
    fi
fi

if [[ -z "$QEMU_BIN" ]]; then
    QEMU_BIN="qemu-system-${ARCH}"
fi
if ! command -v "$QEMU_BIN" >/dev/null 2>&1; then
    echo "error: QEMU binary not found: $QEMU_BIN" >&2
    exit 1
fi

tmp_rootfs=""
cleanup() {
    if [[ -n "${tmp_rootfs:-}" && -d "${tmp_rootfs}" ]]; then
        rm -rf "${tmp_rootfs}"
    fi
}
trap cleanup EXIT

if [[ "$IN_PLACE_ROOTFS" -eq 1 ]]; then
    active_rootfs="$ROOTFS"
else
    mkdir -p "${TMPDIR:-/tmp}"
    tmp_rootfs=$(mktemp -d "${TMPDIR:-/tmp}/ruxos-rootfs.XXXXXX")
    cp -a "$ROOTFS/." "$tmp_rootfs/"
    active_rootfs="$tmp_rootfs"
fi

staged_repro=0
for spec in "${STAGE_SPECS[@]}"; do
    if [[ "$spec" == *:* ]]; then
        host_src="${spec%%:*}"
        guest_dst="${spec#*:}"
    else
        host_src="$spec"
        guest_dst="/bin/$(basename "$host_src")"
    fi
    if [[ ! -e "$host_src" ]]; then
        echo "error: --stage source path does not exist: $host_src" >&2
        exit 1
    fi
    if [[ -z "$guest_dst" || "$guest_dst" != /* ]]; then
        echo "error: --stage destination must be an absolute guest path (got: '$guest_dst')" >&2
        exit 1
    fi
    if [[ "$guest_dst" == *"/.."* || "$guest_dst" == *"/../"* ]]; then
        echo "error: --stage destination must not contain '..': $guest_dst" >&2
        exit 1
    fi
    rel_dst="${guest_dst#/}"
    target_path="$active_rootfs/$rel_dst"
    mkdir -p "$(dirname "$target_path")"
    if [[ -d "$host_src" ]]; then
        rm -rf "$target_path"
        cp -a "$host_src" "$target_path"
    else
        cp -f "$host_src" "$target_path"
        if [[ "$guest_dst" == /bin/* || -x "$host_src" ]]; then
            chmod 0755 "$target_path"
        fi
    fi
    if [[ "$guest_dst" == "/bin/repro" ]]; then
        staged_repro=1
    fi
done

if [[ ${#GUEST_CMD[@]} -eq 0 ]]; then
    if [[ "$staged_repro" -eq 1 || -x "$active_rootfs/bin/repro" ]]; then
        GUEST_CMD=("/bin/repro")
    else
        echo "error: guest ELF path is required (or stage /bin/repro via --stage)" >&2
        print_help >&2
        exit 1
    fi
fi

if [[ "${GUEST_CMD[0]}" != /* ]]; then
    echo "error: guest ELF path must be absolute (got: '${GUEST_CMD[0]}')" >&2
    exit 1
fi
for arg in "${GUEST_CMD[@]}"; do
    if [[ "$arg" == *[,\;]* ]]; then
        echo "error: guest arguments cannot contain ',' or ';' (got: '$arg')" >&2
        exit 1
    fi
done
guest_args=$(
    IFS=,
    echo "${GUEST_CMD[*]}"
)

if [[ "$ARCH" == "x86_64" ]]; then
    virtio_9p_dev="virtio-9p-pci"
    virtio_blk_dev="virtio-blk-pci"
    virtio_net_dev="virtio-net-pci"
else
    virtio_9p_dev="virtio-9p-device"
    virtio_blk_dev="virtio-blk-device"
    virtio_net_dev="virtio-net-device"
fi

QEMU_ARGS=(
    -m "$MEM"
    -smp "$SMP"
    -display none
    -monitor none
    -serial stdio
)

case "$ARCH" in
    x86_64)
        QEMU_ARGS+=(
            -machine q35
            -accel "$ACCEL"
            -kernel "$kernel_img"
        )
        if [[ "$ACCEL" == "kvm" ]]; then
            QEMU_ARGS+=(-cpu host)
        fi
        ;;
    riscv64)
        QEMU_ARGS+=(
            -machine virt
            -accel "$ACCEL"
            -bios "$BIOS_PATH"
            -global virtio-mmio.force-legacy=false
            -kernel "$kernel_img"
        )
        ;;
    aarch64)
        QEMU_ARGS+=(
            -machine virt,gic-version=2
            -accel "$ACCEL"
            -cpu cortex-a72
            -global virtio-mmio.force-legacy=false
            -kernel "$kernel_img"
        )
        ;;
esac

QEMU_ARGS+=(
    -fsdev "local,id=root,path=${active_rootfs},security_model=none"
    -device "${virtio_9p_dev},fsdev=root,mount_tag=rootfs"
)

if [[ "$NO_DISK" -eq 0 && -n "$DISK_IMG" ]]; then
    drive_opts="file=${DISK_IMG},format=raw,if=none,id=blk0"
    if [[ "$SNAPSHOT" -eq 1 ]]; then
        drive_opts+=",snapshot=on"
    fi
    QEMU_ARGS+=(
        -drive "$drive_opts"
        -device "${virtio_blk_dev},drive=blk0"
    )
fi

if [[ "$ENABLE_NET" -eq 1 ]]; then
    netdev_opts="user,id=net0"
    if [[ ${#HOSTFWD_SPECS[@]} -eq 0 && ${#GUESTFWD_SPECS[@]} -eq 0 ]]; then
        netdev_opts+=",restrict=on"
    fi
    for p_spec in "${HOSTFWD_SPECS[@]}"; do
        if [[ "$p_spec" == *:* ]]; then
            hport="${p_spec%%:*}"
            gport="${p_spec#*:}"
        else
            hport="$p_spec"
            gport="8080"
        fi
        if [[ ! "$hport" =~ ^[0-9]+$ || ! "$gport" =~ ^[0-9]+$ ]]; then
            echo "error: invalid --port specification '$p_spec' (expected HOST_PORT or HOST_PORT:GUEST_PORT)" >&2
            exit 1
        fi
        netdev_opts+=",hostfwd=tcp:127.0.0.1:${hport}-:${gport}"
    done
    for gf_spec in "${GUESTFWD_SPECS[@]}"; do
        netdev_opts+=",guestfwd=${gf_spec}"
    done
    QEMU_ARGS+=(
        -netdev "$netdev_opts"
        -device "${virtio_net_dev},netdev=net0"
    )
fi

QEMU_ARGS+=(-append ";${guest_args};")

mkdir -p "$(dirname "$LOG")"
tee_args=("$LOG")
if [[ "$APPEND_LOG" -eq 1 ]]; then
    tee_args=(-a "$LOG")
fi

set +e
if ((TIMEOUT > 0)); then
    timeout --foreground -k 5 "${TIMEOUT}s" "$QEMU_BIN" "${QEMU_ARGS[@]}" </dev/null 2>&1 | tee "${tee_args[@]}"
    rc=${PIPESTATUS[0]}
else
    "$QEMU_BIN" "${QEMU_ARGS[@]}" </dev/null 2>&1 | tee "${tee_args[@]}"
    rc=${PIPESTATUS[0]}
fi
set -e

if ((TIMEOUT > 0)) && [[ "$rc" -eq 124 || "$rc" -eq 137 ]]; then
    echo "[qemu] timeout (${TIMEOUT}s) reached" >&2
fi
exit "$rc"
