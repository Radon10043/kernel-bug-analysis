#!/usr/bin/env bash

# Boot a Linux kernel and rootfs image under QEMU for single-shot bug
# reproduction and interactive GDB / HMP debugging.
# Modeled after scripts/openbsd/qemu.sh, scripts/freebsd/qemu.sh, and
# scripts/asterinas/qemu.sh.
#
# usage:
#   scripts/linux/qemu.sh [-k kernel/linux] [-i image/debian/trixie/trixie.img]
#
# commands for save/load/delete/check snapshots in qemu monitor:
#   nc 127.0.0.1 $MONITOR_PORT
#   (qemu monitor) savevm clean
#   (qemu monitor) loadvm clean
#   (qemu monitor) delvm clean
#   (qemu monitor) info snapshots
#
# commands for attaching GDB when launched with -g / --gdb:
#   gdb kernel/linux/vmlinux -ex "target remote 127.0.0.1:1234"

set -euo pipefail

WORKSPACE=$(cd "$(dirname "$0")/../.." && pwd)

ARCH="${LINUX_ARCH:-${ARCH:-x86_64}}"
KERNEL_ARG="${LINUX_KERNEL:-}"
KERNEL_DIR="${LINUX_OBJ:-${LINUX_SRC:-$WORKSPACE/kernel/linux}}"

if [[ -n "${LINUX_IMAGE:-}" ]]; then
    IMAGE="$LINUX_IMAGE"
elif [[ -f "$WORKSPACE/image/debian/trixie/trixie.img" ]]; then
    IMAGE="$WORKSPACE/image/debian/trixie/trixie.img"
elif [[ -f "$WORKSPACE/image/debian/bookworm/bookworm.img" ]]; then
    IMAGE="$WORKSPACE/image/debian/bookworm/bookworm.img"
elif [[ -f "$WORKSPACE/image/debian/bullseye/bullseye.img" ]]; then
    IMAGE="$WORKSPACE/image/debian/bullseye/bullseye.img"
else
    IMAGE="$WORKSPACE/image/debian/trixie/trixie.img"
fi

INITRD="${INITRD:-}"
SSH_PORT="${SSH_PORT:-${PORT:-2324}}"
QMP_PORT="${QMP_PORT:-27617}"
MONITOR_PORT="${MONITOR_PORT:-27618}"
GDB_PORT="${GDB_PORT:-0}"
FREEZE_CPU=false
KASLR_EXPLICIT=false
MEM="${MEM:-2048}"
SMP="${SMP:-2}"
LOG="${LOG:-$WORKSPACE/repro/kernel.log}"
APPEND_LOG=false
TIMEOUT="${TIMEOUT:-0}"
SNAPSHOT=true
ENABLE_KVM=""
NET_RESTRICT=true
NET_MODEL=""
QEMU_BIN="${QEMU_BIN:-}"
RAW_CMDLINE=""
declare -a EXTRA_CMDLINE=()
declare -a EXTRA_DISKS=()
declare -a EXTRA_QEMU_ARGS=()

print_help() {
    cat <<EOF
usage: $0 [ARGS] [-- EXTRA_QEMU_ARGS...]
  args (optional):
    -k, --kernel          <PATH>          kernel image or build dir       (default: $KERNEL_DIR)
    -i, --image           <IMAGE>         path to rootfs disk image       (default: $IMAGE)
    -d, --disk, --scratch <IMG>           extra raw/qcow2 disk (repeatable)
        --initrd          <FILE>          optional initramfs image
    -a, --arch            <ARCH>          target arch: x86_64, arm64, riscv64, arm (default: $ARCH)
    -s, -p, --ssh-port, --port <PORT>     forwarded host SSH port         (default: $SSH_PORT)
    -q, --qmp-port        <QMP_PORT>      port for QMP, or 0 to disable   (default: $QMP_PORT)
    -m, --monitor-port    <MONITOR_PORT>  port for HMP monitor, or 0      (default: $MONITOR_PORT)
    -g, --gdb                             enable GDB stub on port 1234 (implies nokaslr)
        --gdb-port        <GDB_PORT>      enable GDB stub on port, or 0   (default: $GDB_PORT)
    -S, --freeze                          freeze CPU at startup (wait for GDB)
        --kaslr                           keep KASLR enabled even with --gdb
        --mem             <MEM_MB>        VM memory in MB                 (default: $MEM)
        --cpu, --smp      <CPUS>          number of vCPUs                 (default: $SMP)
    -c, --cmdline, --append <ARGS>        extra kernel cmdline parameters (repeatable)
        --raw-cmdline     <CMDLINE>       replace full kernel -append string
        --qemu-bin        <BIN>           override QEMU system binary
        --kvm                             force KVM acceleration
        --no-kvm                          use TCG instead of KVM
        --no-snapshot                     disable -snapshot (persist disk writes)
        --no-restrict                     allow outbound guest user-mode network access
    -l, --log             <LOGFILE>       serial console log file         (default: $LOG)
        --append-log                      append to serial log instead of truncating
    -t, --timeout         <SEC>           bound QEMU run in seconds, 0=off (default: $TIMEOUT)
    -h, --help                            print help message
EOF
}

need_arg() {
    if [[ $# -lt 2 || -z "${2:-}" ]]; then
        echo "error: $1 requires an argument." >&2
        print_help >&2
        exit 1
    fi
}

detect_disk_format() {
    local path=$1
    python3 - "$path" <<'PY'
import sys

with open(sys.argv[1], "rb") as f:
    magic = f.read(4)
print("qcow2" if magic == b"QFI\xfb" else "raw")
PY
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        -k | --kernel)
            need_arg "$@"
            KERNEL_ARG="$2"
            shift 2
            ;;
        -i | --image)
            need_arg "$@"
            IMAGE="$2"
            shift 2
            ;;
        -d | --disk | --scratch)
            need_arg "$@"
            EXTRA_DISKS+=("$2")
            shift 2
            ;;
        --initrd)
            need_arg "$@"
            INITRD="$2"
            shift 2
            ;;
        -a | --arch)
            need_arg "$@"
            ARCH="$2"
            shift 2
            ;;
        -s | -p | --ssh-port | --port)
            need_arg "$@"
            SSH_PORT="$2"
            shift 2
            ;;
        -q | --qmp-port)
            need_arg "$@"
            QMP_PORT="$2"
            shift 2
            ;;
        -m | --monitor-port)
            need_arg "$@"
            MONITOR_PORT="$2"
            shift 2
            ;;
        -g | --gdb)
            if [[ "$GDB_PORT" == "0" ]]; then
                GDB_PORT="1234"
            fi
            shift
            ;;
        --gdb-port)
            need_arg "$@"
            GDB_PORT="$2"
            shift 2
            ;;
        -S | --freeze)
            FREEZE_CPU=true
            shift
            ;;
        --kaslr)
            KASLR_EXPLICIT=true
            shift
            ;;
        --mem)
            need_arg "$@"
            MEM="$2"
            shift 2
            ;;
        --cpu | --smp)
            need_arg "$@"
            SMP="$2"
            shift 2
            ;;
        -c | --cmdline | --append)
            need_arg "$@"
            EXTRA_CMDLINE+=("$2")
            shift 2
            ;;
        --raw-cmdline)
            need_arg "$@"
            RAW_CMDLINE="$2"
            shift 2
            ;;
        --qemu-bin)
            need_arg "$@"
            QEMU_BIN="$2"
            shift 2
            ;;
        --kvm)
            ENABLE_KVM="true"
            shift
            ;;
        --no-kvm)
            ENABLE_KVM="false"
            shift
            ;;
        --no-snapshot)
            SNAPSHOT=false
            shift
            ;;
        --no-restrict)
            NET_RESTRICT=false
            shift
            ;;
        -l | --log)
            need_arg "$@"
            LOG="$2"
            shift 2
            ;;
        --append-log)
            APPEND_LOG=true
            shift
            ;;
        -t | --timeout)
            need_arg "$@"
            TIMEOUT="$2"
            shift 2
            ;;
        --)
            shift
            EXTRA_QEMU_ARGS+=("$@")
            break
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
    x86_64 | amd64)
        QEMU_ARCH="x86_64"
        DEFAULT_KERNEL_REL="arch/x86/boot/bzImage"
        DEFAULT_CONSOLE="ttyS0"
        DEFAULT_ROOT="/dev/sda"
        ;;
    arm64 | aarch64)
        QEMU_ARCH="aarch64"
        DEFAULT_KERNEL_REL="arch/arm64/boot/Image"
        DEFAULT_CONSOLE="ttyAMA0"
        DEFAULT_ROOT="/dev/vda"
        ;;
    riscv64 | riscv)
        QEMU_ARCH="riscv64"
        DEFAULT_KERNEL_REL="arch/riscv/boot/Image"
        DEFAULT_CONSOLE="ttyS0"
        DEFAULT_ROOT="/dev/vda"
        ;;
    arm | armhf | armel)
        QEMU_ARCH="arm"
        DEFAULT_KERNEL_REL="arch/arm/boot/zImage"
        DEFAULT_CONSOLE="ttyAMA0"
        DEFAULT_ROOT="/dev/vda"
        ;;
    *)
        echo "error: unsupported architecture '$ARCH' (expected x86_64, arm64, riscv64, or arm)." >&2
        exit 1
        ;;
esac

if [[ ! "$TIMEOUT" =~ ^[0-9]+$ ]]; then
    echo "error: --timeout must be a non-negative integer in seconds (got: '$TIMEOUT')." >&2
    exit 1
fi

KERNEL_IMAGE=""
if [[ -n "$KERNEL_ARG" ]]; then
    if [[ -f "$KERNEL_ARG" ]]; then
        KERNEL_IMAGE="$KERNEL_ARG"
    elif [[ -d "$KERNEL_ARG" ]]; then
        KERNEL_IMAGE="$KERNEL_ARG/$DEFAULT_KERNEL_REL"
    else
        echo "error: kernel path '$KERNEL_ARG' does not exist." >&2
        exit 1
    fi
else
    KERNEL_IMAGE="$KERNEL_DIR/$DEFAULT_KERNEL_REL"
fi

if [[ ! -f "$KERNEL_IMAGE" ]]; then
    echo "error: kernel image '$KERNEL_IMAGE' does not exist." >&2
    echo "hint: build it first with 'make linux'." >&2
    exit 1
fi
if [[ ! -f "$IMAGE" ]]; then
    echo "error: disk image '$IMAGE' does not exist." >&2
    echo "hint: create one with 'scripts/linux/create-image.sh -D image/debian/trixie' or pass -i <IMAGE>." >&2
    exit 1
fi
if [[ -n "$INITRD" && ! -f "$INITRD" ]]; then
    echo "error: initrd '$INITRD' does not exist." >&2
    exit 1
fi
for disk in "${EXTRA_DISKS[@]}"; do
    if [[ ! -f "$disk" ]]; then
        echo "error: extra disk image '$disk' does not exist." >&2
        exit 1
    fi
done

if [[ -z "$QEMU_BIN" ]]; then
    QEMU_BIN="qemu-system-${QEMU_ARCH}"
fi
if ! command -v "$QEMU_BIN" >/dev/null 2>&1; then
    echo "error: QEMU binary '$QEMU_BIN' not found in PATH." >&2
    exit 1
fi

if [[ -z "$ENABLE_KVM" ]]; then
    HOST_ARCH=$(uname -m)
    if [[ "$HOST_ARCH" == "$QEMU_ARCH" && -r /dev/kvm && -w /dev/kvm ]]; then
        ENABLE_KVM="true"
    else
        ENABLE_KVM="false"
    fi
fi

KERNEL_IMAGE=$(realpath "$KERNEL_IMAGE")
IMAGE=$(realpath "$IMAGE")
DISK_FORMAT=$(detect_disk_format "$IMAGE")
mkdir -p "$(dirname "$LOG")"

if [[ -n "$RAW_CMDLINE" ]]; then
    CMDLINE="$RAW_CMDLINE"
else
    CMDLINE="root=${DEFAULT_ROOT} console=${DEFAULT_CONSOLE} ftrace_dump_on_oops"
    if [[ "$GDB_PORT" != "0" && "$KASLR_EXPLICIT" == false ]]; then
        CMDLINE+=" nokaslr"
    fi
    for item in "${EXTRA_CMDLINE[@]}"; do
        CMDLINE+=" ${item}"
    done
fi

if [[ "$QEMU_ARCH" == "x86_64" && "$SMP" == "2" ]]; then
    SMP_SPEC="2,sockets=2,cores=1,threads=1"
else
    SMP_SPEC="$SMP"
fi

QEMU_ARGS=(
    -m "$MEM"
    -smp "$SMP_SPEC"
    -display none
    -serial stdio
    -no-reboot
)

if [[ "$QMP_PORT" != "0" ]]; then
    QEMU_ARGS+=(
        -chardev "socket,id=QMP,server=on,wait=off,host=127.0.0.1,port=${QMP_PORT}"
        -mon "chardev=QMP,mode=control"
    )
fi
if [[ "$MONITOR_PORT" != "0" ]]; then
    QEMU_ARGS+=(
        -chardev "socket,id=HMP,server=on,wait=off,host=127.0.0.1,port=${MONITOR_PORT}"
        -mon "chardev=HMP,mode=readline"
    )
fi
if [[ "$GDB_PORT" != "0" ]]; then
    QEMU_ARGS+=(-gdb "tcp:127.0.0.1:${GDB_PORT}")
fi
if [[ "$FREEZE_CPU" == true ]]; then
    QEMU_ARGS+=(-S)
fi

NETDEV_OPTS="user,id=net0"
if [[ "$NET_RESTRICT" == true ]]; then
    NETDEV_OPTS+=",restrict=on"
fi
if [[ "$SSH_PORT" != "0" ]]; then
    NETDEV_OPTS+=",hostfwd=tcp:127.0.0.1:${SSH_PORT}-:22"
fi

case "$QEMU_ARCH" in
    x86_64)
        QEMU_ARGS+=(-device virtio-rng-pci)
        if [[ "$ENABLE_KVM" == true ]]; then
            QEMU_ARGS+=(-enable-kvm -cpu "host,migratable=off")
        else
            QEMU_ARGS+=(-cpu "qemu64,+smep,+smap")
        fi
        QEMU_ARGS+=(
            -device "${NET_MODEL:-e1000},netdev=net0"
            -netdev "$NETDEV_OPTS"
            -drive "file=${IMAGE},format=${DISK_FORMAT},index=0,media=disk"
        )
        disk_idx=1
        for disk in "${EXTRA_DISKS[@]}"; do
            disk_abs=$(realpath "$disk")
            disk_fmt=$(detect_disk_format "$disk_abs")
            QEMU_ARGS+=(-drive "file=${disk_abs},format=${disk_fmt},index=${disk_idx},media=disk")
            disk_idx=$((disk_idx + 1))
        done
        ;;
    aarch64)
        if [[ "$ENABLE_KVM" == true ]]; then
            QEMU_ARGS+=(-machine "virt,gic-version=host" -enable-kvm -cpu host)
        else
            QEMU_ARGS+=(-machine "virt,virtualization=on,gic-version=3" -cpu cortex-a57)
        fi
        QEMU_ARGS+=(
            -device virtio-rng-pci
            -device "${NET_MODEL:-virtio-net-pci},netdev=net0"
            -netdev "$NETDEV_OPTS"
            -drive "file=${IMAGE},format=${DISK_FORMAT},if=none,id=hd0"
            -device "virtio-blk-pci,drive=hd0"
        )
        disk_idx=1
        for disk in "${EXTRA_DISKS[@]}"; do
            disk_abs=$(realpath "$disk")
            disk_fmt=$(detect_disk_format "$disk_abs")
            QEMU_ARGS+=(
                -drive "file=${disk_abs},format=${disk_fmt},if=none,id=hd${disk_idx}"
                -device "virtio-blk-pci,drive=hd${disk_idx}"
            )
            disk_idx=$((disk_idx + 1))
        done
        ;;
    riscv64)
        QEMU_ARGS+=(
            -machine virt
            -bios default
            -device virtio-rng-pci
            -device "${NET_MODEL:-virtio-net-pci},netdev=net0"
            -netdev "$NETDEV_OPTS"
            -drive "file=${IMAGE},format=${DISK_FORMAT},if=none,id=hd0"
            -device "virtio-blk-pci,drive=hd0"
        )
        disk_idx=1
        for disk in "${EXTRA_DISKS[@]}"; do
            disk_abs=$(realpath "$disk")
            disk_fmt=$(detect_disk_format "$disk_abs")
            QEMU_ARGS+=(
                -drive "file=${disk_abs},format=${disk_fmt},if=none,id=hd${disk_idx}"
                -device "virtio-blk-pci,drive=hd${disk_idx}"
            )
            disk_idx=$((disk_idx + 1))
        done
        ;;
    arm)
        QEMU_ARGS+=(
            -machine virt
            -cpu cortex-a15
            -device virtio-rng-pci
            -device "${NET_MODEL:-virtio-net-pci},netdev=net0"
            -netdev "$NETDEV_OPTS"
            -drive "file=${IMAGE},format=${DISK_FORMAT},if=none,id=hd0"
            -device "virtio-blk-pci,drive=hd0"
        )
        disk_idx=1
        for disk in "${EXTRA_DISKS[@]}"; do
            disk_abs=$(realpath "$disk")
            disk_fmt=$(detect_disk_format "$disk_abs")
            QEMU_ARGS+=(
                -drive "file=${disk_abs},format=${disk_fmt},if=none,id=hd${disk_idx}"
                -device "virtio-blk-pci,drive=hd${disk_idx}"
            )
            disk_idx=$((disk_idx + 1))
        done
        ;;
esac

if [[ "$SNAPSHOT" == true ]]; then
    QEMU_ARGS+=(-snapshot)
fi
if [[ -n "$INITRD" ]]; then
    QEMU_ARGS+=(-initrd "$(realpath "$INITRD")")
fi

QEMU_ARGS+=(
    -kernel "$KERNEL_IMAGE"
    -append "$CMDLINE"
)
if [[ ${#EXTRA_QEMU_ARGS[@]} -gt 0 ]]; then
    QEMU_ARGS+=("${EXTRA_QEMU_ARGS[@]}")
fi

TEE_ARGS=("$LOG")
if [[ "$APPEND_LOG" == true ]]; then
    TEE_ARGS=(-a "$LOG")
fi

set +e
if ((TIMEOUT > 0)); then
    timeout --foreground -k 5 "${TIMEOUT}s" "$QEMU_BIN" "${QEMU_ARGS[@]}" 2>&1 | tee "${TEE_ARGS[@]}"
    rc=${PIPESTATUS[0]}
else
    "$QEMU_BIN" "${QEMU_ARGS[@]}" 2>&1 | tee "${TEE_ARGS[@]}"
    rc=${PIPESTATUS[0]}
fi
set -e

if ((TIMEOUT > 0)) && [[ "$rc" -eq 124 || "$rc" -eq 137 ]]; then
    echo "[qemu] timeout (${TIMEOUT}s) reached" >&2
fi
exit "$rc"
