#!/usr/bin/env bash

# Copy, compile, and run a C reproducer inside the running NetBSD VM.
# Supports compiling inside the guest (`cc`) by default, or cross-compiling on
# Linux (`--cross`) using NetBSD's `x86_64--netbsd-gcc` and `--sysroot`.
# Modeled after scripts/freebsd/exec-c.sh and scripts/openbsd/exec-c.sh.

set -euo pipefail

WORKSPACE=$(cd "$(dirname "$0")/../.." && pwd)

SSH_PORT="${SSH_PORT:-47331}"
SSH_KEY="${NETBSD_SSHKEY:-$WORKSPACE/image/netbsd/netbsd.id_rsa}"
REPRO="$WORKSPACE/repro/repro.c"
CROSS=false
NETBSD_SRC_DIR="${NETBSD_SRC:-$WORKSPACE/kernel/netbsd}"
TOOLDIR="${NETBSD_TOOLDIR:-}"
DESTDIR="${NETBSD_DESTDIR:-}"

print_help() {
    echo "usage: $0 [ARGS]"
    echo "  args (optional):"
    echo "    -f, --file        <FILE>      path to C reproducer              (default: $REPRO)"
    echo "    -s, --ssh-port    <SSH_PORT>  forwarded SSH port                (default: $SSH_PORT)"
    echo "    -k, --key         <SSH_KEY>   SSH private key                   (default: $SSH_KEY)"
    echo "        --cross                   cross-compile on host with x86_64--netbsd-gcc"
    echo "    -T, --tooldir     <TOOLDIR>   NetBSD TOOLDIR for --cross        (default: auto-detect)"
    echo "    -D, --destdir     <DESTDIR>   NetBSD DESTDIR sysroot for --cross (default: auto-detect)"
    echo "    -h, --help                    print help message"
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
        --cross)
            CROSS=true
            shift
            ;;
        -T | --tooldir)
            TOOLDIR="$2"
            shift 2
            ;;
        -D | --destdir)
            DESTDIR="$2"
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

if [[ ! -f "$REPRO" ]]; then
    echo "error: reproducer '$REPRO' does not exist." >&2
    exit 1
fi
if [[ ! -f "$SSH_KEY" ]]; then
    echo "error: SSH key '$SSH_KEY' does not exist." >&2
    exit 1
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

if [[ "$CROSS" == true ]]; then
    CROSS_CC=""
    if [[ -z "$TOOLDIR" ]]; then
        for cand in "$NETBSD_SRC_DIR/build/tools" "$NETBSD_SRC_DIR/tools" "$NETBSD_SRC_DIR/../tools"; do
            if [[ -x "$cand/bin/x86_64--netbsd-gcc" || -x "$cand/bin/x86_64--netbsd-clang" ]]; then
                TOOLDIR="$cand"
                break
            fi
        done
    fi
    if [[ -n "$TOOLDIR" ]]; then
        if [[ -x "$TOOLDIR/bin/x86_64--netbsd-gcc" ]]; then
            CROSS_CC="$TOOLDIR/bin/x86_64--netbsd-gcc"
        elif [[ -x "$TOOLDIR/bin/x86_64--netbsd-clang" ]]; then
            CROSS_CC="$TOOLDIR/bin/x86_64--netbsd-clang"
        fi
    fi
    if [[ -z "$DESTDIR" ]]; then
        for cand in "$NETBSD_SRC_DIR/build/dest" "$NETBSD_SRC_DIR/dest" "$NETBSD_SRC_DIR/../dest"; do
            if [[ -d "$cand/usr/include" ]]; then
                DESTDIR="$cand"
                break
            fi
        done
    fi
    if [[ -z "$CROSS_CC" ]]; then
        echo "error: neither x86_64--netbsd-gcc nor x86_64--netbsd-clang found; pass -T <TOOLDIR> or omit --cross to compile inside the VM." >&2
        exit 1
    fi
    if [[ -z "$DESTDIR" || ! -d "$DESTDIR/usr/include" ]]; then
        echo "error: NetBSD sysroot not found; pass -D <DESTDIR> or omit --cross to compile inside the VM." >&2
        exit 1
    fi

    TMPDIR_WORK=$(mktemp -d)
    trap 'rm -rf "$TMPDIR_WORK"' EXIT
    "$CROSS_CC" --sysroot="$DESTDIR" -O2 -pthread "$REPRO" -o "$TMPDIR_WORK/repro.out"
    scp -P "$SSH_PORT" "${SSH_OPTS[@]}" -v \
        "$TMPDIR_WORK/repro.out" root@127.0.0.1:/tmp/repro.out
    ssh -p "$SSH_PORT" "${SSH_OPTS[@]}" \
        root@127.0.0.1 \
        "sysctl -w ddb.lines=0 ddb.maxwidth=0 >/dev/null 2>&1 || true; chmod +x /tmp/repro.out && /tmp/repro.out"
    exit 0
fi

scp -P "$SSH_PORT" "${SSH_OPTS[@]}" -v \
    "$REPRO" root@127.0.0.1:/tmp/repro.c

ssh -p "$SSH_PORT" "${SSH_OPTS[@]}" \
    root@127.0.0.1 \
    "sysctl -w ddb.lines=0 ddb.maxwidth=0 >/dev/null 2>&1 || true; cd /tmp && cc repro.c -O2 -pthread -o repro.out && chmod +x ./repro.out && ./repro.out"
