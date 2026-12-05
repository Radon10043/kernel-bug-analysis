#!/usr/bin/env bash

# Copy syz-execprog/syz-executor and a syzkaller program (.syz or .prog) into
# the running Linux VM and execute it.
# Modeled after scripts/openbsd/exec-syz.sh, scripts/freebsd/exec-syz.sh, and
# scripts/ruxos/exec-syz.sh.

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

if [[ -n "${REPRO:-}" ]]; then
    REPRO_FILE="$REPRO"
elif [[ -f "$WORKSPACE/repro/repro.syz" || ! -f "$WORKSPACE/repro/repro.prog" ]]; then
    REPRO_FILE="$WORKSPACE/repro/repro.syz"
else
    REPRO_FILE="$WORKSPACE/repro/repro.prog"
fi

ARCH="${LINUX_ARCH:-${ARCH:-amd64}}"
SYZKALLER_DIR="${SYZKALLER_DIR:-$WORKSPACE/syzkaller}"
PROCS_EXPLICIT=false
if [[ -n "${PROCS+x}" ]]; then PROCS_EXPLICIT=true; fi
PROCS="${PROCS:-8}"
REPEAT_EXPLICIT=false
if [[ -n "${REPEAT+x}" ]]; then REPEAT_EXPLICIT=true; fi
REPEAT="${REPEAT:-0}"
SANDBOX_EXPLICIT=false
if [[ -n "${SANDBOX+x}" ]]; then SANDBOX_EXPLICIT=true; fi
SANDBOX="${SANDBOX:-none}"
FEATURES_EXPLICIT=false
if [[ -n "${ENABLE+x}" || -n "${DISABLE+x}" ]]; then FEATURES_EXPLICIT=true; fi
ENABLE="${ENABLE:-all}"
DISABLE="${DISABLE:-}"
THREADED_CLI=""
NO_HEADER_OPTS=false
SKIP_UPLOAD=false
TIMEOUT="${TIMEOUT:-0}"
declare -a EXTRA_ARGS=()

print_help() {
    cat <<EOF
usage: $0 [ARGS] [-- SYZ_EXECPROG_ARGS...]
  args (optional):
    -f, --file              <FILE>      path to .syz or .prog file   (default: $REPRO_FILE)
    -s, --ssh-port, --port  <SSH_PORT>  forwarded SSH port           (default: $SSH_PORT)
    -k, --key               <SSH_KEY>   SSH private key              (default: $SSH_KEY)
        --host              <HOST>      SSH target host              (default: $HOST)
    -a, --arch              <ARCH>      target arch: amd64, arm64, riscv64, arm, 386 (default: $ARCH)
    -p, --procs             <PROCS>     parallel processes           (default: header or $PROCS)
    -r, --repeat            <REPEAT>    repeat count (0=infinite)    (default: header or $REPEAT)
        --sandbox           <MODE>      sandbox: none, setuid, namespace, android (default: header or $SANDBOX)
    -e, --enable            <FEATURES>  syz-execprog -enable list    (default: $ENABLE)
        --disable           <FEATURES>  syz-execprog -disable list
        --threaded                      enable threaded mode
        --no-threaded                   disable threaded mode
        --no-header-opts                ignore '# {...}' options comment in input program
        --skip-upload                   reuse /tmp/syz-execprog and /tmp/syz-executor already in VM
        --syzkaller         <DIR>       syzkaller checkout directory (default: $SYZKALLER_DIR)
    -t, --timeout           <SEC>       bound execution in seconds   (default: $TIMEOUT)
    -h, --help                          print help message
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
            REPRO_FILE="$2"
            shift 2
            ;;
        -s | --ssh-port | --port)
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
        -a | --arch)
            need_arg "$@"
            ARCH="$2"
            shift 2
            ;;
        -p | --procs)
            need_arg "$@"
            PROCS="$2"
            PROCS_EXPLICIT=true
            shift 2
            ;;
        -r | --repeat)
            need_arg "$@"
            REPEAT="$2"
            REPEAT_EXPLICIT=true
            shift 2
            ;;
        --sandbox)
            need_arg "$@"
            SANDBOX="$2"
            SANDBOX_EXPLICIT=true
            shift 2
            ;;
        -e | --enable)
            need_arg "$@"
            ENABLE="$2"
            DISABLE=""
            FEATURES_EXPLICIT=true
            shift 2
            ;;
        --disable)
            need_arg "$@"
            DISABLE="$2"
            FEATURES_EXPLICIT=true
            shift 2
            ;;
        --threaded)
            THREADED_CLI="true"
            shift
            ;;
        --no-threaded)
            THREADED_CLI="false"
            shift
            ;;
        --no-header-opts)
            NO_HEADER_OPTS=true
            shift
            ;;
        --skip-upload)
            SKIP_UPLOAD=true
            shift
            ;;
        --syzkaller)
            need_arg "$@"
            SYZKALLER_DIR="$2"
            shift 2
            ;;
        -t | --timeout)
            need_arg "$@"
            TIMEOUT="$2"
            shift 2
            ;;
        --)
            shift
            EXTRA_ARGS+=("$@")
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

BIN_DIR="$SYZKALLER_DIR/bin/linux_${SYZ_ARCH}"
if [[ "$SKIP_UPLOAD" == false ]]; then
    if [[ ! -f "$BIN_DIR/syz-execprog" || ! -f "$BIN_DIR/syz-executor" ]]; then
        echo "error: Linux syzkaller target binaries not found in '$BIN_DIR'." >&2
        echo "hint: build them with 'make syzutils-linux'." >&2
        exit 1
    fi
fi
if [[ ! -f "$REPRO_FILE" ]]; then
    echo "error: reproducer '$REPRO_FILE' does not exist." >&2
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

if [[ "$NO_HEADER_OPTS" == false ]] && command -v python3 >/dev/null 2>&1; then
    mapfile -d '' -t HEADER_PARSED < <(
        python3 - \
            "$REPRO_FILE" \
            "$PROCS_EXPLICIT" "$PROCS" \
            "$REPEAT_EXPLICIT" "$REPEAT" \
            "$SANDBOX_EXPLICIT" "$SANDBOX" \
            "$THREADED_CLI" <<'PY'
import json
import pathlib
import re
import sys

(
    repro_s,
    procs_exp_s, procs_cur,
    repeat_exp_s, repeat_cur,
    sb_exp_s, sb_cur,
    thr_cur,
) = sys.argv[1:]

opts: dict = {}
for raw_line in pathlib.Path(repro_s).read_text(encoding="utf-8", errors="ignore").splitlines():
    s = raw_line.strip()
    if not s:
        continue
    if not s.startswith("#"):
        break
    body = s.lstrip("#").strip()
    if not (body.startswith("{") and body.endswith("}")):
        continue
    try:
        loaded = json.loads(body)
        if isinstance(loaded, dict):
            opts = {str(k).lower(): v for k, v in loaded.items()}
            break
    except json.JSONDecodeError:
        pass
    flat = re.sub(r"\b[A-Za-z0-9_]+:\{[^{}]*\}", "", body[1:-1])
    for m in re.finditer(r"\b([A-Za-z0-9_]+):([^\s{}]+)", flat):
        k, v = m.group(1).lower(), m.group(2).strip(",")
        vl = v.lower()
        if vl == "true":
            opts[k] = True
        elif vl == "false":
            opts[k] = False
        elif re.fullmatch(r"-?\d+", v):
            opts[k] = int(v)
        else:
            opts[k] = v.strip('"')
    if opts:
        break

procs_out = procs_cur
if procs_exp_s != "true" and isinstance(opts.get("procs"), int) and opts["procs"] >= 1:
    procs_out = str(opts["procs"])

repeat_out = repeat_cur
if repeat_exp_s != "true":
    rep = opts.get("repeat")
    rep_times = opts.get("repeattimes", opts.get("repeat_times", 0))
    if rep is True:
        repeat_out = str(rep_times) if isinstance(rep_times, int) and rep_times > 0 else "0"
    elif rep is False:
        repeat_out = "1"
    elif isinstance(rep, int) and not isinstance(rep, bool) and rep >= 0:
        repeat_out = str(rep)

sb_out = sb_cur
if sb_exp_s != "true":
    sb = opts.get("sandbox")
    if isinstance(sb, str) and sb:
        sb_out = sb

thr_out = thr_cur
if not thr_out and isinstance(opts.get("threaded"), bool):
    thr_out = "true" if opts["threaded"] else "false"

sys.stdout.buffer.write("\0".join([procs_out, repeat_out, sb_out, thr_out]).encode("utf-8") + b"\0")
PY
    )
    if [[ ${#HEADER_PARSED[@]} -ge 4 ]]; then
        PROCS="${HEADER_PARSED[0]}"
        REPEAT="${HEADER_PARSED[1]}"
        SANDBOX="${HEADER_PARSED[2]}"
        THREADED_CLI="${HEADER_PARSED[3]}"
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

if [[ "$SKIP_UPLOAD" == false ]]; then
    scp "${SCP_OPTS[@]}" \
        "$BIN_DIR/syz-execprog" \
        "$BIN_DIR/syz-executor" \
        "root@${HOST}:/tmp/"
fi

scp "${SCP_OPTS[@]}" \
    "$REPRO_FILE" "root@${HOST}:/tmp/repro.syz"

EXECPROG_FLAGS=(
    "-os=linux"
    "-arch=${SYZ_ARCH}"
    "-sandbox=${SANDBOX}"
    "-repeat=${REPEAT}"
    "-procs=${PROCS}"
)
if [[ -n "$DISABLE" ]]; then
    EXECPROG_FLAGS+=("-disable=${DISABLE}")
else
    EXECPROG_FLAGS+=("-enable=${ENABLE}")
fi
if [[ "$THREADED_CLI" == "false" ]]; then
    EXECPROG_FLAGS+=("-threaded=false")
elif [[ "$THREADED_CLI" == "true" ]]; then
    EXECPROG_FLAGS+=("-threaded=true")
fi
if [[ ${#EXTRA_ARGS[@]} -gt 0 ]]; then
    EXECPROG_FLAGS+=("${EXTRA_ARGS[@]}")
fi

REMOTE_FLAGS_ESCAPED=""
printf -v REMOTE_FLAGS_ESCAPED ' %q' "${EXECPROG_FLAGS[@]}"

REMOTE_CMD="cd /tmp && chmod +x ./syz-execprog ./syz-executor && ./syz-execprog${REMOTE_FLAGS_ESCAPED} ./repro.syz"

if ((TIMEOUT > 0)); then
    timeout --foreground -k 5 "${TIMEOUT}s" \
        ssh -p "$SSH_PORT" "${SSH_OPTS[@]}" "root@${HOST}" "$REMOTE_CMD"
else
    ssh -p "$SSH_PORT" "${SSH_OPTS[@]}" "root@${HOST}" "$REMOTE_CMD"
fi
