#!/usr/bin/env bash

# Execute a syzkaller program (.syz or .prog) against RuxOS using either:
# - Host syz-execprog + QEMU user-net guestfwd TCP runner mode when a RuxOS
#   syz-executor binary is present (rootfs/bin/syz-executor or --executor), or
# - Automatic C conversion (--via-c) via scripts/ruxos/prog2c.sh + exec-c.sh
#   when --via-c is passed or RuxOS syz-executor is absent.

set -euo pipefail

WORKSPACE=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)

ARCH="${RUXOS_ARCH:-${ARCH:-x86_64}}"
if [[ -n "${REPRO:-}" ]]; then
    DEFAULT_REPRO="$REPRO"
elif [[ -f "$WORKSPACE/repro/repro.syz" ]]; then
    DEFAULT_REPRO="$WORKSPACE/repro/repro.syz"
elif [[ -f "$WORKSPACE/repro/repro.prog" ]]; then
    DEFAULT_REPRO="$WORKSPACE/repro/repro.prog"
else
    DEFAULT_REPRO="$WORKSPACE/repro/repro.syz"
fi
REPRO_FILE="$DEFAULT_REPRO"
KERNEL_DIR="${RUXOS_SRC:-$WORKSPACE/kernel/ruxos}"
IMAGE_DIR="${RUXOS_IMAGE_DIR:-$WORKSPACE/image/ruxos}"
ROOTFS="${RUXOS_ROOTFS:-}"
SYZKALLER_DIR="${SYZKALLER_DIR:-$WORKSPACE/syzkaller}"
EXECUTOR_CLI=""
VIA_C="${VIA_C:-0}"
PROCS_EXPLICIT=0
if [[ -n "${PROCS+x}" ]]; then PROCS_EXPLICIT=1; fi
PROCS="${PROCS:-1}"
REPEAT_EXPLICIT=0
if [[ -n "${REPEAT+x}" ]]; then REPEAT_EXPLICIT=1; fi
REPEAT="${REPEAT:-1}"
SANDBOX_EXPLICIT=0
if [[ -n "${SANDBOX+x}" ]]; then SANDBOX_EXPLICIT=1; fi
SANDBOX="${SANDBOX:-none}"
FEATURES_EXPLICIT=0
if [[ -n "${ENABLE+x}" || -n "${DISABLE+x}" ]]; then FEATURES_EXPLICIT=1; fi
ENABLE="${ENABLE:-none}"
DISABLE="${DISABLE:-}"
VM_TYPE="${VM_TYPE:-qemudirect}"
THREADED_CLI=""
SEGV_CLI=""
FORK_MODE_CLI=""
LOG="${LOG:-$WORKSPACE/repro/kernel.log}"
TIMEOUT="${TIMEOUT:-20}"
STRICT_TIMEOUT=0
GUEST_IP="${GUEST_IP:-10.0.2.100}"
GUEST_PORT="${GUEST_PORT:-12345}"
declare -a QEMU_PASSTHRU=()
declare -a EXTRA_ARGS=()

print_help() {
    cat <<EOF
usage: $0 [options] [-- SYZ_EXECPROG_ARGS...]

options:
  -f, --file FILE                 Path to syzkaller .syz or .prog file (default: $DEFAULT_REPRO)
  -k, --kernel-dir, --kernel DIR  RuxOS build directory or kernel image (default: $KERNEL_DIR)
      --rootfs DIR                RuxOS 9p rootfs directory (default: $IMAGE_DIR/rootfs)
  -i, --image-dir DIR             RuxOS image directory (default: $IMAGE_DIR)
  -d, --disk, --scratch IMG       VirtIO block image to attach
      --no-disk                   Do not attach a VirtIO block device
      --no-snapshot               Write block changes back to DISK
      --arch ARCH                 Target architecture: x86_64, riscv64, or aarch64 (default: $ARCH)
      --syzkaller DIR             Syzkaller checkout directory (default: $SYZKALLER_DIR)
      --executor FILE             Explicit RuxOS syz-executor binary for runner mode
      --via-c                     Convert program with scripts/ruxos/prog2c.sh and run via exec-c.sh
      --no-fork                   Force --no-fork when converting via prog2c.sh (default)
      --fork                      Keep upstream fork() loop when converting via prog2c.sh
  -p, --procs N                   Parallel worker processes (default: repro.prog header or $PROCS)
  -n, --repeat N                  Repeat count, 0 for infinite loop (default: repro.prog header or $REPEAT)
  -r VALUE                        Repeat count when numeric, or rootfs directory path
      --sandbox MODE              Sandbox mode (default: repro.prog header or $SANDBOX)
      --type VM_TYPE              vminfo VM type for runner mode (default: $VM_TYPE)
      --enable FEATURES           Enabled syzkaller features (default: $ENABLE)
      --disable FEATURES          Disabled syzkaller features (overrides --enable)
      --threaded                  Force threaded mode
      --no-threaded               Disable threaded mode
      --segv                      Catch and ignore SIGSEGV when converting with --via-c
      --cpu, --smp N              vCPU count forwarded to qemu.sh
      --mem MB                    Guest RAM in MiB forwarded to qemu.sh
      --accel tcg|kvm             QEMU accelerator forwarded to qemu.sh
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
            REPRO_FILE="$2"
            shift 2
            ;;
        -k | --kernel-dir | --kernel)
            need_arg "$@"
            KERNEL_DIR="$2"
            shift 2
            ;;
        --rootfs)
            need_arg "$@"
            ROOTFS="$2"
            shift 2
            ;;
        -r)
            need_arg "$@"
            if [[ "$2" =~ ^[0-9]+$ && ! -d "$2" ]]; then
                REPEAT="$2"
                REPEAT_EXPLICIT=1
            else
                ROOTFS="$2"
            fi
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
        --cpu | --smp | --mem | --accel)
            need_arg "$@"
            QEMU_PASSTHRU+=("$1" "$2")
            shift 2
            ;;
        --arch)
            need_arg "$@"
            ARCH="$2"
            shift 2
            ;;
        --syzkaller)
            need_arg "$@"
            SYZKALLER_DIR="$2"
            shift 2
            ;;
        --executor)
            need_arg "$@"
            EXECUTOR_CLI="$2"
            shift 2
            ;;
        --via-c)
            VIA_C=1
            shift
            ;;
        --no-fork)
            FORK_MODE_CLI="--no-fork"
            shift
            ;;
        --fork)
            FORK_MODE_CLI="--fork"
            shift
            ;;
        -p | --procs)
            need_arg "$@"
            PROCS="$2"
            PROCS_EXPLICIT=1
            shift 2
            ;;
        -n | --repeat)
            need_arg "$@"
            REPEAT="$2"
            REPEAT_EXPLICIT=1
            shift 2
            ;;
        --sandbox)
            if [[ $# -lt 2 ]]; then
                echo "error: $1 requires an argument." >&2
                print_help >&2
                exit 1
            fi
            SANDBOX="$2"
            SANDBOX_EXPLICIT=1
            shift 2
            ;;
        --type)
            if [[ $# -lt 2 ]]; then
                echo "error: $1 requires an argument." >&2
                print_help >&2
                exit 1
            fi
            VM_TYPE="$2"
            shift 2
            ;;
        --enable)
            need_arg "$@"
            ENABLE="$2"
            DISABLE=""
            FEATURES_EXPLICIT=1
            shift 2
            ;;
        --disable)
            need_arg "$@"
            DISABLE="$2"
            FEATURES_EXPLICIT=1
            shift 2
            ;;
        --threaded)
            THREADED_CLI="1"
            shift
            ;;
        --no-threaded)
            THREADED_CLI="0"
            shift
            ;;
        --segv)
            SEGV_CLI="1"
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
            EXTRA_ARGS+=("$@")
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
    x86_64) syz_arch="amd64" ;;
    riscv64) syz_arch="riscv64" ;;
    aarch64) syz_arch="arm64" ;;
    *)
        echo "error: unsupported architecture '$ARCH' (expected x86_64, riscv64, or aarch64)" >&2
        exit 1
        ;;
esac

if [[ ! -f "$REPRO_FILE" ]]; then
    echo "error: syzkaller program '$REPRO_FILE' does not exist." >&2
    exit 1
fi
if [[ ! "$PROCS" =~ ^[1-9][0-9]*$ ]]; then
    echo "error: --procs must be a positive integer (got: '$PROCS')" >&2
    exit 1
fi
if [[ ! "$REPEAT" =~ ^[0-9]+$ ]]; then
    echo "error: --repeat must be a non-negative integer (got: '$REPEAT')" >&2
    exit 1
fi
if [[ ! "$TIMEOUT" =~ ^[0-9]+$ ]]; then
    echo "error: --timeout must be a non-negative integer in seconds (got: '$TIMEOUT')" >&2
    exit 1
fi

# Parse '# {...}' option header from repro.prog when -p/-r/--sandbox/--threaded were not overridden.
if command -v python3 >/dev/null 2>&1; then
    mapfile -d '' -t HEADER_PARSED < <(python3 - \
        "$REPRO_FILE" \
        "$PROCS_EXPLICIT" \
        "$PROCS" \
        "$REPEAT_EXPLICIT" \
        "$REPEAT" \
        "$SANDBOX_EXPLICIT" \
        "$SANDBOX" \
        "$THREADED_CLI" <<'PY'
import json
import pathlib
import re
import sys

(
    repro_s,
    procs_exp_s,
    procs_cur,
    repeat_exp_s,
    repeat_cur,
    sb_exp_s,
    sb_cur,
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
            opts = loaded
            break
    except json.JSONDecodeError:
        pass
    flat = re.sub(r"\b[A-Za-z0-9_]+:\{[^{}]*\}", "", body[1:-1])
    for m in re.finditer(r"\b([A-Za-z0-9_]+):([^\s{}]+)", flat):
        k, v = m.group(1), m.group(2).strip(",")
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


def pick(*keys, default=None):
    for k in keys:
        if k in opts:
            return opts[k]
    return default


procs_out = procs_cur
if procs_exp_s != "1":
    p = pick("Procs", "procs")
    if isinstance(p, int) and p >= 1:
        procs_out = str(p)

repeat_out = repeat_cur
if repeat_exp_s != "1":
    rep = pick("Repeat", "repeat")
    rep_times = pick("RepeatTimes", "repeat_times", default=0)
    if rep is True:
        repeat_out = str(rep_times) if isinstance(rep_times, int) and rep_times > 0 else "0"
    elif rep is False:
        repeat_out = "1"
    elif isinstance(rep, int) and not isinstance(rep, bool) and rep >= 0:
        repeat_out = str(rep)

sb_out = sb_cur
if sb_exp_s != "1":
    sb = pick("Sandbox", "sandbox")
    if isinstance(sb, str) and sb != "":
        sb_out = sb

thr_out = thr_cur
if thr_out == "":
    thr = pick("Threaded", "threaded")
    if isinstance(thr, bool):
        thr_out = "1" if thr else "0"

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

resolved_rootfs="$ROOTFS"
if [[ -z "$resolved_rootfs" ]]; then
    resolved_rootfs="$IMAGE_DIR/rootfs"
elif [[ -d "$resolved_rootfs/rootfs" && ! -d "$resolved_rootfs/lib" ]]; then
    IMAGE_DIR="$resolved_rootfs"
    resolved_rootfs="$resolved_rootfs/rootfs"
fi

resolve_syz_execprog() {
    local host_goarch="amd64"
    case "$(uname -m)" in
        x86_64) host_goarch="amd64" ;;
        aarch64 | arm64) host_goarch="arm64" ;;
        riscv64) host_goarch="riscv64" ;;
    esac

    local cand
    for cand in \
        "$SYZKALLER_DIR/bin/syz-execprog" \
        "$SYZKALLER_DIR/bin/linux_${host_goarch}/syz-execprog" \
        "$SYZKALLER_DIR/bin/linux_${syz_arch}/syz-execprog"; do
        if [[ -x "$cand" ]]; then
            printf '%s\n' "$cand"
            return 0
        fi
    done

    if [[ -d "$SYZKALLER_DIR/tools/syz-execprog" ]] && command -v go >/dev/null 2>&1; then
        local cache_dir="${XDG_CACHE_HOME:-${TMPDIR:-/tmp}/.cache}/syz-tools-ruxos"
        mkdir -p "$cache_dir"
        local rev_key
        rev_key=$(
            {
                printf '%s\n' "$SYZKALLER_DIR" "syz-execprog"
                git -C "$SYZKALLER_DIR" rev-parse HEAD 2>/dev/null || true
                git -C "$SYZKALLER_DIR" status --porcelain -- pkg tools/syz-execprog 2>/dev/null || true
            } | sha256sum | awk '{print substr($1, 1, 16)}'
        )
        local cached_bin="$cache_dir/syz-execprog-${rev_key}"
        if [[ -x "$cached_bin" ]]; then
            printf '%s\n' "$cached_bin"
            return 0
        fi
        local tmp_bin
        tmp_bin=$(mktemp "${cache_dir}/.syz-execprog.XXXXXX")
        echo "[exec-syz] building cached syz-execprog in $cache_dir ..." >&2
        if (cd "$SYZKALLER_DIR" && go build -mod=readonly -o "$tmp_bin" ./tools/syz-execprog); then
            chmod 0755 "$tmp_bin"
            mv -f "$tmp_bin" "$cached_bin"
            printf '%s\n' "$cached_bin"
            return 0
        fi
        rm -f "$tmp_bin"
    fi

    for cand in \
        "$WORKSPACE/syzkaller/bin/syz-execprog" \
        "$WORKSPACE/syzkaller/bin/linux_${host_goarch}/syz-execprog"; do
        if [[ -x "$cand" ]]; then
            printf '%s\n' "$cand"
            return 0
        fi
    done
    return 1
}

kernel_check_dir="$KERNEL_DIR"
if [[ -f "$kernel_check_dir" ]]; then
    kernel_check_dir=$(dirname "$kernel_check_dir")
fi
kernel_lacks_runner_support=0
if [[ -d "$kernel_check_dir/ulib/ruxmusl/src" ]]; then
    if [[ ! -d "$kernel_check_dir/apps/c/syz-loader" ]] ||
        ! grep -qi 'FTRUNCATE' "$kernel_check_dir/ulib/ruxmusl/src/x86_64/syscall_id.rs" 2>/dev/null; then
        kernel_lacks_runner_support=1
    fi
fi

executor_bin=""
stage_executor=0
if [[ "$VIA_C" -eq 0 ]]; then
    if [[ -n "$EXECUTOR_CLI" ]]; then
        if [[ ! -f "$EXECUTOR_CLI" ]]; then
            echo "error: specified --executor binary not found: $EXECUTOR_CLI" >&2
            exit 1
        fi
        executor_bin=$(realpath "$EXECUTOR_CLI")
        stage_executor=1
    elif [[ "$kernel_lacks_runner_support" -eq 1 ]]; then
        echo "[exec-syz] unpatched RuxOS tree lacks shmem ftruncate for syz-executor; falling back to --via-c (prog2c.sh + exec-c.sh)" >&2
        VIA_C=1
    elif [[ -x "$resolved_rootfs/bin/syz-executor" ]]; then
        executor_bin=$(realpath "$resolved_rootfs/bin/syz-executor")
    elif [[ -x "$SYZKALLER_DIR/bin/linux_${syz_arch}/syz-executor-ruxos" ]]; then
        executor_bin=$(realpath "$SYZKALLER_DIR/bin/linux_${syz_arch}/syz-executor-ruxos")
        stage_executor=1
    else
        echo "[exec-syz] RuxOS syz-executor not found; falling back to --via-c (prog2c.sh + exec-c.sh)" >&2
        VIA_C=1
    fi
fi

tmp_dir=$(mktemp -d "${TMPDIR:-/tmp}/ruxos-exec-syz.XXXXXX")
cleanup() {
    if [[ -n "${tmp_dir:-}" && -d "${tmp_dir}" ]]; then
        pkill -KILL -f "${tmp_dir}/ruxos-rootfs\." 2>/dev/null || true
        rm -rf "${tmp_dir}"
    fi
}
trap cleanup EXIT

if [[ "$VIA_C" -eq 1 ]]; then
    tmp_c="$tmp_dir/repro.c"
    prog2c_cmd=(
        bash "$WORKSPACE/scripts/ruxos/prog2c.sh"
        -f "$REPRO_FILE"
        -o "$tmp_c"
        -a "$syz_arch"
        --syzkaller "$SYZKALLER_DIR"
    )
    if [[ -n "$FORK_MODE_CLI" ]]; then
        prog2c_cmd+=("$FORK_MODE_CLI")
    fi
    if [[ "$REPEAT_EXPLICIT" -eq 1 ]]; then
        prog2c_cmd+=(-repeat="$REPEAT")
    fi
    if [[ "$PROCS_EXPLICIT" -eq 1 ]]; then
        prog2c_cmd+=(-procs="$PROCS")
    fi
    if [[ "$SANDBOX_EXPLICIT" -eq 1 ]]; then
        prog2c_cmd+=(-sandbox="$SANDBOX")
    fi
    if [[ "$FEATURES_EXPLICIT" -eq 1 ]]; then
        if [[ -n "$DISABLE" ]]; then
            prog2c_cmd+=(-disable="$DISABLE")
        else
            prog2c_cmd+=(-enable="$ENABLE")
        fi
    fi
    if [[ "$THREADED_CLI" == "1" ]]; then
        prog2c_cmd+=(--threaded)
    elif [[ "$THREADED_CLI" == "0" ]]; then
        prog2c_cmd+=(--no-threaded)
    fi
    if [[ "$SEGV_CLI" == "1" ]]; then
        prog2c_cmd+=(--segv)
    fi

    TMPDIR="$tmp_dir" "${prog2c_cmd[@]}"

    exec_c_cmd=(
        bash "$WORKSPACE/scripts/ruxos/exec-c.sh"
        -f "$tmp_c"
        --arch "$ARCH"
        -k "$KERNEL_DIR"
        -i "$IMAGE_DIR"
        -l "$LOG"
        -t "$TIMEOUT"
    )
    if [[ -n "$ROOTFS" ]]; then
        exec_c_cmd+=(-r "$ROOTFS")
    fi
    if [[ "$STRICT_TIMEOUT" -eq 1 ]]; then
        exec_c_cmd+=(--strict-timeout)
    fi
    if [[ ${#QEMU_PASSTHRU[@]} -gt 0 ]]; then
        exec_c_cmd+=("${QEMU_PASSTHRU[@]}")
    fi
    set +e
    TMPDIR="$tmp_dir" "${exec_c_cmd[@]}"
    rc=$?
    set -e
    exit "$rc"
fi

if ! execprog_bin=$(resolve_syz_execprog); then
    echo "error: syz-execprog not found in '$SYZKALLER_DIR/bin' (build with 'make syzutils-ruxos')" >&2
    exit 1
fi

mkdir -p "$(dirname "$LOG")"
: >"$LOG"

wrapper_script="$tmp_dir/ruxos-runner-wrapper.sh"
cat >"$wrapper_script" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail

if [[ "${1:-}" != "runner" || $# -lt 4 ]]; then
    echo "error: unexpected syz-executor invocation (expected: runner ID HOST PORT, got: $*)" >&2
    exit 1
fi

RUNNER_ID="$2"
RPC_PORT="$4"
if [[ ! "$RUNNER_ID" =~ ^[0-9]+$ || ! "$RPC_PORT" =~ ^[0-9]+$ ]]; then
    echo "error: invalid runner arguments: $*" >&2
    exit 1
fi

if [[ -n "${RUXOS_RUNNER_TMPDIR:-}" ]]; then
    export TMPDIR="$RUXOS_RUNNER_TMPDIR"
fi

qemu_args=(
    bash "$RUXOS_RUNNER_QEMU_SH"
    --arch "$RUXOS_RUNNER_ARCH"
    -k "$RUXOS_RUNNER_KERNEL_DIR"
    -i "$RUXOS_RUNNER_IMAGE_DIR"
    -l "$RUXOS_RUNNER_LOG"
    --append-log
    --guestfwd "tcp:${RUXOS_RUNNER_GUEST_IP}:${RUXOS_RUNNER_GUEST_PORT}-tcp:127.0.0.1:${RPC_PORT}"
)
if [[ -n "${RUXOS_RUNNER_ROOTFS:-}" ]]; then
    qemu_args+=(-r "$RUXOS_RUNNER_ROOTFS")
fi
if [[ -n "${RUXOS_RUNNER_STAGE_EXECUTOR:-}" ]]; then
    qemu_args+=(--stage "${RUXOS_RUNNER_STAGE_EXECUTOR}:/bin/syz-executor")
fi
if [[ -n "${RUXOS_RUNNER_PASSTHRU_FILE:-}" && -f "${RUXOS_RUNNER_PASSTHRU_FILE}" ]]; then
    mapfile -d '' -t extra_qemu <"$RUXOS_RUNNER_PASSTHRU_FILE"
    if [[ ${#extra_qemu[@]} -gt 0 ]]; then
        qemu_args+=("${extra_qemu[@]}")
    fi
fi
qemu_args+=(-- /bin/syz-executor runner "$RUNNER_ID" "$RUXOS_RUNNER_GUEST_IP" "$RUXOS_RUNNER_GUEST_PORT")
exec "${qemu_args[@]}"
EOF
chmod 0755 "$wrapper_script"

passthru_file="$tmp_dir/qemu-passthru.nul"
if [[ ${#QEMU_PASSTHRU[@]} -gt 0 ]]; then
    printf '%s\0' "${QEMU_PASSTHRU[@]}" >"$passthru_file"
fi

execprog_args=(
    "-executor=${wrapper_script}"
    "-os=linux"
    "-arch=${syz_arch}"
    "-sandbox=${SANDBOX}"
    "-procs=${PROCS}"
    "-repeat=${REPEAT}"
    "-output"
)
if [[ -n "$VM_TYPE" ]]; then
    execprog_args+=("-type=${VM_TYPE}")
fi
if [[ -n "$DISABLE" ]]; then
    execprog_args+=("-disable=${DISABLE}")
else
    execprog_args+=("-enable=${ENABLE}")
fi
if [[ "$THREADED_CLI" == "0" ]]; then
    execprog_args+=("-threaded=false")
fi
if [[ ${#EXTRA_ARGS[@]} -gt 0 ]]; then
    execprog_args+=("${EXTRA_ARGS[@]}")
fi
execprog_args+=("$REPRO_FILE")

export RUXOS_RUNNER_QEMU_SH="$WORKSPACE/scripts/ruxos/qemu.sh"
export RUXOS_RUNNER_TMPDIR="$tmp_dir"
export RUXOS_RUNNER_ARCH="$ARCH"
export RUXOS_RUNNER_KERNEL_DIR="$KERNEL_DIR"
export RUXOS_RUNNER_IMAGE_DIR="$IMAGE_DIR"
export RUXOS_RUNNER_ROOTFS="$ROOTFS"
export RUXOS_RUNNER_LOG="$LOG"
export RUXOS_RUNNER_GUEST_IP="$GUEST_IP"
export RUXOS_RUNNER_GUEST_PORT="$GUEST_PORT"
export RUXOS_RUNNER_STAGE_EXECUTOR=""
if [[ "$stage_executor" -eq 1 ]]; then
    export RUXOS_RUNNER_STAGE_EXECUTOR="$executor_bin"
fi
export RUXOS_RUNNER_PASSTHRU_FILE=""
if [[ -f "$passthru_file" ]]; then
    export RUXOS_RUNNER_PASSTHRU_FILE="$passthru_file"
fi

set +e
if ((TIMEOUT > 0)); then
    timeout --foreground -k 5 "${TIMEOUT}s" "$execprog_bin" "${execprog_args[@]}"
    rc=$?
else
    "$execprog_bin" "${execprog_args[@]}"
    rc=$?
fi
set -e

if ((TIMEOUT > 0)) && [[ "$rc" -eq 124 || "$rc" -eq 137 ]]; then
    echo "[exec-syz] execution bounded at ${TIMEOUT}s timeout (serial log: $LOG)" >&2
    if [[ "$STRICT_TIMEOUT" -eq 1 ]]; then
        exit "$rc"
    fi
    exit 0
fi
exit "$rc"
