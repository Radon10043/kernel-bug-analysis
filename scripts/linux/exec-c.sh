#!/usr/bin/env bash

# Copy, compile, and run a C reproducer (or pre-built ELF binary) inside the
# running Linux VM over SSH.
# Modeled after scripts/openbsd/exec-c.sh, scripts/freebsd/exec-c.sh, and
# scripts/asterinas/exec-c.sh.

set -euo pipefail

WORKSPACE=$(cd "$(dirname "$0")/../.." && pwd)

SSH_PORT="${SSH_PORT:-${PORT:-2324}}"
HOST="${HOST:-127.0.0.1}"

if [[ -n "${LINUX_SSHKEY:-}" ]]; then
    SSH_KEY="$LINUX_SSHKEY"
elif [[ -n "${SSHKEY:-}" ]]; then
    SSH_KEY="$SSHKEY"
elif [[ -n "${LINUX_IMAGE:-}" && -f "${LINUX_IMAGE%.*}.id_rsa" ]]; then
    SSH_KEY="${LINUX_IMAGE%.*}.id_rsa"
elif [[ -f "$WORKSPACE/image/debian/trixie/trixie.id_rsa" ]]; then
    SSH_KEY="$WORKSPACE/image/debian/trixie/trixie.id_rsa"
elif [[ -f "$WORKSPACE/image/debian/bookworm/bookworm.id_rsa" ]]; then
    SSH_KEY="$WORKSPACE/image/debian/bookworm/bookworm.id_rsa"
elif [[ -f "$WORKSPACE/image/debian/bullseye/bullseye.id_rsa" ]]; then
    SSH_KEY="$WORKSPACE/image/debian/bullseye/bullseye.id_rsa"
else
    SSH_KEY="$WORKSPACE/image/debian/trixie/trixie.id_rsa"
fi

REPRO="${REPRO:-$WORKSPACE/repro/repro.c}"
HOST_COMPILE=false
BINARY_INPUT=false
DYNAMIC_LINK=false
HOST_CC="${HOST_CC:-gcc}"
GUEST_CC="${GUEST_CC:-gcc}"
CFLAGS_STR="${CFLAGS_REPRO:-}"
TIMEOUT="${TIMEOUT:-0}"
declare -a REPRO_ARGS=()

print_help() {
    cat <<EOF
usage: $0 [ARGS] [-- REPRO_ARGS...]
  args (optional):
    -f, --file                  <FILE>      path to C reproducer or ELF binary (default: $REPRO)
    -s, -p, --ssh-port, --port  <SSH_PORT>  forwarded SSH port                 (default: $SSH_PORT)
    -k, --key                   <SSH_KEY>   SSH private key                    (default: $SSH_KEY)
        --host                  <HOST>      SSH target host                    (default: $HOST)
        --host-compile                      compile on host and upload binary instead of compiling in VM
        --cc                    <CC>        compiler for --host-compile or guest build
        --cflags                <FLAGS>     extra C compiler / linker flags (default: -O2 -pthread)
        --dynamic                           link dynamically instead of -static
        --binary                            treat --file as a pre-compiled guest executable
    -t, --timeout               <SEC>       bound execution in seconds, 0=off  (default: $TIMEOUT)
    -h, --help                              print help message
EOF
}

need_arg() {
    if [[ $# -lt 2 || -z "${2:-}" ]]; then
        echo "error: $1 requires an argument." >&2
        print_help >&2
        exit 1
    fi
}

CC_OVERRIDE=""

while [[ $# -gt 0 ]]; do
    case "$1" in
        -f | --file)
            need_arg "$@"
            REPRO="$2"
            shift 2
            ;;
        -s | -p | --ssh-port | --port)
            need_arg "$@"
            SSH_PORT="$2"
            shift 2
            ;;
        -k | --key)
            need_arg "$@"
            SSH_KEY="$2"
            shift 2
            ;;
        --host)
            need_arg "$@"
            HOST="$2"
            shift 2
            ;;
        --host-compile)
            HOST_COMPILE=true
            shift
            ;;
        --cc)
            need_arg "$@"
            CC_OVERRIDE="$2"
            shift 2
            ;;
        --cflags)
            need_arg "$@"
            CFLAGS_STR="$2"
            shift 2
            ;;
        --dynamic)
            DYNAMIC_LINK=true
            shift
            ;;
        --binary)
            BINARY_INPUT=true
            shift
            ;;
        -t | --timeout)
            need_arg "$@"
            TIMEOUT="$2"
            shift 2
            ;;
        --)
            shift
            REPRO_ARGS+=("$@")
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

if [[ ! -f "$REPRO" ]]; then
    echo "error: reproducer '$REPRO' does not exist." >&2
    exit 1
fi
if [[ ! -f "$SSH_KEY" ]]; then
    echo "error: SSH key '$SSH_KEY' does not exist." >&2
    exit 1
fi
if [[ ! "$TIMEOUT" =~ ^[0-9]+$ ]]; then
    echo "error: --timeout must be a non-negative integer in seconds (got: '$TIMEOUT')." >&2
    exit 1
fi

if [[ "$BINARY_INPUT" == false ]]; then
    magic_hex=$(head -c 4 "$REPRO" | od -An -tx1 | tr -d ' \n' || true)
    if [[ "$magic_hex" == "7f454c46" ]]; then
        BINARY_INPUT=true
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

SCP_OPTS=(-P "$SSH_PORT" "${SSH_OPTS[@]}")
if scp -O 2>&1 | grep -q "usage: scp"; then
    SCP_OPTS=(-O "${SCP_OPTS[@]}")
fi

LINK_FLAG="-static"
if [[ "$DYNAMIC_LINK" == true ]]; then
    LINK_FLAG=""
fi

REMOTE_ARGS_ESCAPED=""
if [[ ${#REPRO_ARGS[@]} -gt 0 ]]; then
    printf -v REMOTE_ARGS_ESCAPED ' %q' "${REPRO_ARGS[@]}"
fi

TMP_BIN=""
cleanup() {
    if [[ -n "$TMP_BIN" && -f "$TMP_BIN" ]]; then
        rm -f "$TMP_BIN"
    fi
}
trap cleanup EXIT

run_ssh() {
    local remote_cmd=$1
    if ((TIMEOUT > 0)); then
        timeout --foreground -k 5 "${TIMEOUT}s" \
            ssh -p "$SSH_PORT" "${SSH_OPTS[@]}" "root@${HOST}" "$remote_cmd"
    else
        ssh -p "$SSH_PORT" "${SSH_OPTS[@]}" "root@${HOST}" "$remote_cmd"
    fi
}

if [[ "$BINARY_INPUT" == true ]]; then
    scp "${SCP_OPTS[@]}" "$REPRO" "root@${HOST}:/tmp/repro.out"
    run_ssh "cd /tmp && chmod +x ./repro.out && ./repro.out${REMOTE_ARGS_ESCAPED}"
elif [[ "$HOST_COMPILE" == true ]]; then
    COMPILER="${CC_OVERRIDE:-$HOST_CC}"
    if ! command -v "$COMPILER" >/dev/null 2>&1; then
        echo "error: host C compiler '$COMPILER' not found." >&2
        exit 1
    fi
    TMP_BIN=$(mktemp "${TMPDIR:-/tmp}/linux-repro-bin.XXXXXX")
    declare -a CC_FLAGS=(-O2 -pthread)
    if [[ -n "$LINK_FLAG" ]]; then
        CC_FLAGS+=("$LINK_FLAG")
    fi
    if [[ -n "$CFLAGS_STR" ]]; then
        read -r -a EXTRA_CC_FLAGS <<<"$CFLAGS_STR"
        CC_FLAGS+=("${EXTRA_CC_FLAGS[@]}")
    fi
    "$COMPILER" "$REPRO" "${CC_FLAGS[@]}" -o "$TMP_BIN"
    scp "${SCP_OPTS[@]}" "$TMP_BIN" "root@${HOST}:/tmp/repro.out"
    run_ssh "cd /tmp && chmod +x ./repro.out && ./repro.out${REMOTE_ARGS_ESCAPED}"
else
    COMPILER="${CC_OVERRIDE:-$GUEST_CC}"
    scp "${SCP_OPTS[@]}" "$REPRO" "root@${HOST}:/tmp/repro.c"
    GUEST_FLAGS="-O2 -pthread ${LINK_FLAG} ${CFLAGS_STR}"
    run_ssh "cd /tmp && ${COMPILER} repro.c ${GUEST_FLAGS} -o repro.out && chmod +x ./repro.out && ./repro.out${REMOTE_ARGS_ESCAPED}"
fi
