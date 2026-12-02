#!/usr/bin/env bash

# Boot an OpenBSD VM image with QEMU for single-shot bug reproduction.
# Modeled after omnislash/scripts/openbsd/qemu.sh and scripts/freebsd/qemu.sh.
#
# usage:
#   scripts/openbsd/qemu.sh [-i /path/to/openbsd.qcow2]
#
# commands for save/load/delete/check snapshots in qemu monitor:
#   nc 127.0.0.1 $MONITOR_PORT
#   (qemu monitor) savevm clean
#   (qemu monitor) loadvm clean
#   (qemu monitor) delvm clean
#   (qemu monitor) info snapshots

set -euo pipefail

WORKSPACE=$(cd "$(dirname "$0")/../.." && pwd)

IMAGE="${OPENBSD_IMAGE:-$WORKSPACE/image/openbsd/openbsd.qcow2}"
SSH_PORT="${SSH_PORT:-56736}"
QMP_PORT="${QMP_PORT:-56737}"
MONITOR_PORT="${MONITOR_PORT:-56738}"
MEM="${MEM:-2048}"
SMP="${SMP:-2}"
LOG="${LOG:-$WORKSPACE/repro/kernel.log}"
SNAPSHOT=true

print_help() {
    echo "usage: $0 [ARGS]"
    echo "  args (optional):"
    echo "    -i, --image           <IMAGE>         path to the openbsd qcow2 image (default: $IMAGE)"
    echo "    -s, --ssh-port        <SSH_PORT>      port for ssh/scp etc.           (default: $SSH_PORT)"
    echo "    -q, --qmp-port        <QMP_PORT>      port for qmp, or 0 to disable   (default: $QMP_PORT)"
    echo "    -m, --monitor-port    <MONITOR_PORT>  port for qemu monitor, or 0     (default: $MONITOR_PORT)"
    echo "        --mem             <MEM_MB>        VM memory in MB                 (default: $MEM)"
    echo "        --smp             <CPUS>          number of vCPUs                 (default: $SMP)"
    echo "    -l, --log             <LOGFILE>       serial console log file         (default: $LOG)"
    echo "        --no-snapshot                     disable -snapshot (persist disk writes)"
    echo "    -h, --help                            print help message"
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        -i | --image)
            IMAGE="$2"
            shift 2
            ;;
        -s | --ssh-port)
            SSH_PORT="$2"
            shift 2
            ;;
        -q | --qmp-port)
            QMP_PORT="$2"
            shift 2
            ;;
        -m | --monitor-port)
            MONITOR_PORT="$2"
            shift 2
            ;;
        --mem)
            MEM="$2"
            shift 2
            ;;
        --smp)
            SMP="$2"
            shift 2
            ;;
        -l | --log)
            LOG="$2"
            shift 2
            ;;
        --no-snapshot)
            SNAPSHOT=false
            shift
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

if [[ ! -f "$IMAGE" ]]; then
    echo "error: '$IMAGE' does not exist." >&2
    exit 1
fi

IMAGE=$(realpath "$IMAGE")
mkdir -p "$(dirname "$LOG")"

EXTRA_ARGS=()
if [[ "$QMP_PORT" != "0" ]]; then
    EXTRA_ARGS+=(
        -chardev "socket,id=QMP,server=on,wait=off,host=127.0.0.1,port=${QMP_PORT}"
        -mon chardev=QMP,mode=control
    )
fi
if [[ "$MONITOR_PORT" != "0" ]]; then
    EXTRA_ARGS+=(
        -chardev "socket,id=HMP,server=on,wait=off,host=127.0.0.1,port=${MONITOR_PORT}"
        -mon chardev=HMP,mode=readline
    )
fi
if [[ "$SNAPSHOT" == true ]]; then
    EXTRA_ARGS+=(-snapshot)
fi

qemu-system-x86_64 \
    -m "$MEM" \
    -smp "$SMP" \
    "${EXTRA_ARGS[@]}" \
    -display none \
    -serial stdio \
    -no-reboot \
    -device virtio-rng-pci \
    -enable-kvm \
    -cpu host,migratable=off \
    -device virtio-net-pci,netdev=net0 \
    -netdev "user,id=net0,restrict=on,hostfwd=tcp:127.0.0.1:${SSH_PORT}-:22" \
    -hda "$IMAGE" 2>&1 | tee "$LOG"
