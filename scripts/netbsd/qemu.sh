#!/usr/bin/env bash

# Boot a NetBSD VM image with QEMU for single-shot bug reproduction.
# Modeled after scripts/freebsd/qemu.sh and scripts/openbsd/qemu.sh.
#
# usage:
#   scripts/netbsd/qemu.sh [-i /path/to/netbsd.qcow2]
#
# commands for save/load/delete/check snapshots in qemu monitor:
#   nc 127.0.0.1 $MONITOR_PORT
#   (qemu monitor) savevm clean
#   (qemu monitor) loadvm clean
#   (qemu monitor) delvm clean
#   (qemu monitor) info snapshots

set -euo pipefail

WORKSPACE=$(cd "$(dirname "$0")/../.." && pwd)

IMAGE="${NETBSD_IMAGE:-$WORKSPACE/image/netbsd/netbsd.qcow2}"
SSH_PORT="${SSH_PORT:-47331}"
QMP_PORT="${QMP_PORT:-47332}"
MONITOR_PORT="${MONITOR_PORT:-47333}"
MEM="${MEM:-2048}"
SMP="${SMP:-2}"
NETDEV="${NETBSD_NETDEV:-e1000}"
LOG="${LOG:-$WORKSPACE/repro/kernel.log}"
SNAPSHOT=true
GDB_STUB=false

print_help() {
    echo "usage: $0 [ARGS]"
    echo "  args (optional):"
    echo "    -i, --image           <IMAGE>         path to the NetBSD qcow2 image  (default: $IMAGE)"
    echo "    -s, --ssh-port        <SSH_PORT>      port for ssh/scp etc.           (default: $SSH_PORT)"
    echo "    -q, --qmp-port        <QMP_PORT>      port for qmp, or 0 to disable   (default: $QMP_PORT)"
    echo "    -m, --monitor-port    <MONITOR_PORT>  port for qemu monitor, or 0     (default: $MONITOR_PORT)"
    echo "        --mem             <MEM_MB>        VM memory in MB                 (default: $MEM)"
    echo "        --smp             <CPUS>          number of vCPUs                 (default: $SMP)"
    echo "        --netdev          <DEV>           QEMU NIC model                  (default: $NETDEV; e.g. virtio-net-pci)"
    echo "    -l, --log             <LOGFILE>       serial console log file         (default: $LOG)"
    echo "    -g, --gdb                             enable QEMU GDB stub on tcp::1234"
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
        --netdev)
            NETDEV="$2"
            shift 2
            ;;
        -l | --log)
            LOG="$2"
            shift 2
            ;;
        -g | --gdb)
            GDB_STUB=true
            shift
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
if [[ "$GDB_STUB" == true ]]; then
    EXTRA_ARGS+=(-s)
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
    -device "${NETDEV},netdev=net0" \
    -netdev "user,id=net0,restrict=on,hostfwd=tcp:127.0.0.1:${SSH_PORT}-:22" \
    -hda "$IMAGE" 2>&1 | tee "$LOG"
