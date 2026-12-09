#!/usr/bin/env bash

# Copy syz-execprog/syz-executor and a syzkaller program into the running
# NetBSD VM and execute it.
# Modeled after scripts/freebsd/exec-syz.sh and scripts/openbsd/exec-syz.sh.

set -euo pipefail

WORKSPACE=$(cd "$(dirname "$0")/../.." && pwd)

SSH_PORT="${SSH_PORT:-47331}"
SSH_KEY="${NETBSD_SSHKEY:-$WORKSPACE/image/netbsd/netbsd.id_rsa}"
if [[ -f "$WORKSPACE/repro/repro.syz" || ! -f "$WORKSPACE/repro/repro.prog" ]]; then
    REPRO="$WORKSPACE/repro/repro.syz"
else
    REPRO="$WORKSPACE/repro/repro.prog"
fi
PROCS="${PROCS:-8}"
REPEAT="${REPEAT:-0}"
ENABLE="${ENABLE:-}"

print_help() {
    echo "usage: $0 [ARGS]"
    echo "  args (optional):"
    echo "    -f, --file      <FILE>      path to syz reproducer (default: $REPRO)"
    echo "    -s, --ssh-port  <SSH_PORT>  forwarded SSH port     (default: $SSH_PORT)"
    echo "    -k, --key       <SSH_KEY>   SSH private key        (default: $SSH_KEY)"
    echo "    -p, --procs     <PROCS>     parallel processes     (default: $PROCS)"
    echo "    -r, --repeat    <REPEAT>    repeat count (0=inf)   (default: $REPEAT)"
    echo "    -e, --enable    <FEATURES>  syz-execprog features  (default: auto-detect tun/usb or none)"
    echo "    -h, --help                  print help message"
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        -f | --file)
            REPRO="$2"
            shift 2
            ;;
        -s | --ssh-port)
            SSH_PORT="$2"
            shift 2
            ;;
        -k | --key)
            SSH_KEY="$2"
            shift 2
            ;;
        -p | --procs)
            PROCS="$2"
            shift 2
            ;;
        -r | --repeat)
            REPEAT="$2"
            shift 2
            ;;
        -e | --enable)
            ENABLE="$2"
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

BIN_DIR="$WORKSPACE/syzkaller/bin/netbsd_amd64"
if [[ ! -f "$BIN_DIR/syz-execprog" || ! -f "$BIN_DIR/syz-executor" ]]; then
    echo "error: NetBSD syzkaller target binaries not found in '$BIN_DIR'." >&2
    echo "hint: build them with 'make syzutils-netbsd' or 'scripts/netbsd/build-binary.py'." >&2
    exit 1
fi
if [[ ! -f "$REPRO" ]]; then
    echo "error: reproducer '$REPRO' does not exist." >&2
    exit 1
fi
if [[ ! -f "$SSH_KEY" ]]; then
    echo "error: SSH key '$SSH_KEY' does not exist." >&2
    exit 1
fi

if [[ -z "$ENABLE" ]]; then
    features=()
    if grep -Eq 'syz_emit_ethernet|syz_extract_tcp_res|NetInjection:true|"tun":true' "$REPRO"; then
        features+=(tun)
    fi
    if grep -Eq 'syz_usb_|"vhci":true|vhci' "$REPRO"; then
        features+=(vhci_injection)
    fi
    if [[ ${#features[@]} -gt 0 ]]; then
        ENABLE=$(IFS=,; echo "${features[*]}")
    else
        ENABLE="none"
    fi
fi

SSH_OPTS=(
    -F /dev/null
    -o UserKnownHostsFile=/dev/null
    -o IdentitiesOnly=yes
    -o BatchMode=yes
    -o StrictHostKeyChecking=no
    -o ConnectTimeout=10
    -o ServerAliveInterval=5
    -o ServerAliveCountMax=3
    -i "$SSH_KEY"
)

scp -P "$SSH_PORT" "${SSH_OPTS[@]}" -v \
    "$BIN_DIR"/* root@127.0.0.1:/tmp/

scp -P "$SSH_PORT" "${SSH_OPTS[@]}" -v \
    "$REPRO" root@127.0.0.1:/tmp/repro.syz

ssh -p "$SSH_PORT" "${SSH_OPTS[@]}" \
    root@127.0.0.1 \
    "sysctl -w ddb.lines=0 ddb.maxwidth=0 >/dev/null 2>&1 || true; " \
    "([ -e /dev/vhci ] || mknod /dev/vhci c 355 0) >/dev/null 2>&1 || true; " \
    "cd /tmp && ./syz-execprog -os=netbsd -arch=amd64 -sandbox=none -enable=${ENABLE} -repeat=${REPEAT} -procs=${PROCS} ./repro.syz"
