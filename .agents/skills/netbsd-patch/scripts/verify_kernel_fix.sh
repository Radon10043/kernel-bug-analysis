#!/usr/bin/env bash
set -Eeuo pipefail

usage() {
  cat <<'USAGE'
Usage:
  verify_kernel_fix.sh -config <manager.cfg> [syz-crush-args...]
  verify_kernel_fix.sh [--repro <repro.c|repro.syz|repro.prog>] [--duration <SEC>]

Run from the kernel-bug-analysis repository root after applying a NetBSD patch.
The script runs:
  - make netbsd
  - make netbsd-install (installing /netbsd into NETBSD_OVERLAY, or a
    temporary per-run QCOW2 overlay in single-VM mode when NETBSD_OVERLAY is
    unset so the base image stays untouched)
  - Either:
     - ./syzkaller/bin/syz-crush [args...] when -config is passed; or
     - Single-VM QEMU boot + C or syz reproducer run (default: repro/repro.c)
       when -config is NOT passed, verifying no NetBSD panic, KASSERT failure,
       LOCKDEBUG error, fatal supervisor fault, KASAN/KMSAN/UBSan splat, or
       DDB break occurs.

Environment variables forwarded to make / scripts:
  NETBSD_SRC, NETBSD_CONFIG, NETBSD_ARCH, NETBSD_IMAGE, NETBSD_SSHKEY,
  NETBSD_OVERLAY, NETBSD_NETDEV, NETBSD_TOOLDIR, NETBSD_OBJDIR, NETBSD_DESTDIR,
  JOBS

Logs are written under ${TMPDIR:-/tmp}/netbsd-patch-logs by default.
Set LOG_DIR to override the log root.
USAGE
}

if [[ "${1:-}" == "-h" || "${1:-}" == "--help" ]]; then
  usage
  exit 0
fi

repo_root="$(pwd)"
if [[ ! -e "Makefile" ]]; then
  printf 'error: no Makefile found in %s; run this from the repository root\n' "${repo_root}" >&2
  exit 2
fi

use_crush=0
for arg in "$@"; do
  if [[ "$arg" == "-config" || "$arg" == -config=* || "$arg" == "--config" || "$arg" == --config=* ]]; then
    use_crush=1
    break
  fi
done

repro_file=""
duration_sec=45
if [[ "$use_crush" -eq 0 ]]; then
  args_copy=("$@")
  idx=0
  while ((idx < ${#args_copy[@]})); do
    case "${args_copy[$idx]}" in
      --repro | -f)
        repro_file="${args_copy[$((idx + 1))]:-}"
        idx=$((idx + 2))
        ;;
      --duration)
        duration_sec="${args_copy[$((idx + 1))]:-45}"
        idx=$((idx + 2))
        ;;
      *)
        if [[ -z "$repro_file" && -f "${args_copy[$idx]}" ]]; then
          repro_file="${args_copy[$idx]}"
          idx=$((idx + 1))
        else
          printf 'error: unknown argument %s\n' "${args_copy[$idx]}" >&2
          usage >&2
          exit 2
        fi
        ;;
    esac
  done
  if [[ -z "$repro_file" ]]; then
    if [[ -f "repro/repro.c" ]]; then
      repro_file="repro/repro.c"
    elif [[ -f "repro/repro.syz" ]]; then
      repro_file="repro/repro.syz"
    elif [[ -f "repro/repro.prog" ]]; then
      repro_file="repro/repro.prog"
    else
      repro_file="repro/repro.c"
    fi
  fi
  if [[ ! -f "$repro_file" ]]; then
    printf 'error: reproducer %s does not exist\n' "$repro_file" >&2
    exit 2
  fi
else
  syz_crush="./syzkaller/bin/syz-crush"
  if [[ ! -x "${syz_crush}" ]]; then
    printf 'error: %s is missing or not executable\n' "${syz_crush}" >&2
    exit 2
  fi
fi

log_root="${LOG_DIR:-${TMPDIR:-/tmp}/netbsd-patch-logs}"
stamp="$(date -u +%Y%m%dT%H%M%SZ)"
log_dir="${log_root}/${stamp}"
build_log="${log_dir}/make-netbsd.log"
install_log="${log_dir}/make-netbsd-install.log"

mkdir -p "${log_dir}"

auto_overlay=""
qemu_pid=""
ssh_port=""

cleanup() {
  if [[ -n "$qemu_pid" ]] && kill -0 "$qemu_pid" 2>/dev/null; then
    kill "$qemu_pid" 2>/dev/null || true
    wait "$qemu_pid" 2>/dev/null || true
  fi
  if [[ -n "$ssh_port" ]]; then
    pkill -TERM -f "hostfwd=tcp:127.0.0.1:${ssh_port}-:22" 2>/dev/null || true
  fi
  if [[ -n "$auto_overlay" && -f "$auto_overlay" ]]; then
    rm -f "$auto_overlay"
  fi
}
trap cleanup EXIT

if [[ "$use_crush" -eq 0 && -z "${NETBSD_OVERLAY:-}" ]]; then
  auto_overlay="${log_dir}/netbsd-test.qcow2"
  export NETBSD_OVERLAY="${auto_overlay}"
elif [[ "$use_crush" -eq 1 && -z "${NETBSD_OVERLAY:-}" ]]; then
  printf 'warning: NETBSD_OVERLAY is unset; make netbsd-install will update NETBSD_IMAGE directly\n' >&2
fi

printf 'Repository: %s\n' "${repo_root}"
printf 'Log directory: %s\n' "${log_dir}"

printf '\n==> Building NetBSD kernel: make netbsd\n'
if ! make netbsd 2>&1 | tee "${build_log}"; then
  printf '\nmake netbsd failed; see %s\n' "${build_log}" >&2
  exit 1
fi

printf '\n==> Installing NetBSD kernel into VM image: make netbsd-install\n'
if ! make netbsd-install 2>&1 | tee "${install_log}"; then
  printf '\nmake netbsd-install failed; see %s\n' "${install_log}" >&2
  exit 1
fi

if [[ "$use_crush" -eq 1 ]]; then
  crush_log="${log_dir}/syz-crush.log"
  printf '\n==> Running syz-crush: %s' "${syz_crush}"
  for arg in "$@"; do
    printf ' %q' "${arg}"
  done
  printf '\n'

  if ! "${syz_crush}" "$@" 2>&1 | tee "${crush_log}"; then
    printf '\nsyz-crush failed or reproduced a crash; see %s\n' "${crush_log}" >&2
    exit 1
  fi

  printf '\nValidation completed successfully.\n'
  printf 'Build log: %s\n' "${build_log}"
  printf 'Install log: %s\n' "${install_log}"
  printf 'syz-crush log: %s\n' "${crush_log}"
  exit 0
fi

vm_image="${NETBSD_OVERLAY:-${NETBSD_IMAGE:-image/netbsd/netbsd.qcow2}}"
ssh_key="${NETBSD_SSHKEY:-image/netbsd/netbsd.id_rsa}"
kernel_log="${log_dir}/kernel.log"
repro_log="${log_dir}/repro-exec.log"

read -r ssh_port qmp_port mon_port < <(python3 - <<'PY'
import socket
socks = []
ports = []
try:
    for _ in range(3):
        s = socket.socket()
        s.bind(("127.0.0.1", 0))
        socks.append(s)
        ports.append(str(s.getsockname()[1]))
    print(" ".join(ports))
finally:
    for s in socks:
        s.close()
PY
)

printf '\n==> Booting NetBSD VM (%s) on SSH port %s\n' "${vm_image}" "${ssh_port}"
bash scripts/netbsd/qemu.sh \
  -i "${vm_image}" \
  -s "${ssh_port}" \
  -q "${qmp_port}" \
  -m "${mon_port}" \
  -l "${kernel_log}" >/dev/null 2>&1 &
qemu_pid=$!

ssh_ready=0
for _ in $(seq 1 120); do
  if ! kill -0 "$qemu_pid" 2>/dev/null; then
    printf 'error: QEMU exited before SSH became ready; see %s\n' "${kernel_log}" >&2
    exit 1
  fi
  if ssh -p "${ssh_port}" -F /dev/null -o UserKnownHostsFile=/dev/null \
    -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=no \
    -o ConnectTimeout=2 -i "${ssh_key}" root@127.0.0.1 true >/dev/null 2>&1; then
    ssh_ready=1
    break
  fi
  sleep 2
done

if [[ "$ssh_ready" -ne 1 ]]; then
  printf 'error: timed out waiting for VM SSH; see %s\n' "${kernel_log}" >&2
  exit 1
fi

pre_lines=0
if [[ -f "${kernel_log}" ]]; then
  pre_lines="$(wc -l < "${kernel_log}")"
fi

printf '==> Running reproducer (%s) for up to %ss\n' "${repro_file}" "${duration_sec}"
set +e
if [[ "$repro_file" == *.syz || "$repro_file" == *.prog ]]; then
  timeout "${duration_sec}" bash scripts/netbsd/exec-syz.sh \
    -f "${repro_file}" -s "${ssh_port}" -k "${ssh_key}" >"${repro_log}" 2>&1
else
  timeout "${duration_sec}" bash scripts/netbsd/exec-c.sh \
    -f "${repro_file}" -s "${ssh_port}" -k "${ssh_key}" >"${repro_log}" 2>&1
fi
exec_rc=$?
set -e

sleep 2
vm_alive=1
if ! kill -0 "$qemu_pid" 2>/dev/null; then
  vm_alive=0
fi

if [[ -n "$qemu_pid" ]] && kill -0 "$qemu_pid" 2>/dev/null; then
  kill "$qemu_pid" 2>/dev/null || true
  wait "$qemu_pid" 2>/dev/null || true
fi
pkill -TERM -f "hostfwd=tcp:127.0.0.1:${ssh_port}-:22" 2>/dev/null || true
qemu_pid=""

# Match NetBSD kernel crashes while ignoring benign postfix and sysctl lines
if tr -d '\r' < "${kernel_log}" \
  | grep -Ev '(event_init: unable to initialize|ddb\.onpanic:)' \
  | grep -Eq '^(\[[[:space:]]*[0-9]+\.[0-9]+\][[:space:]]+)?(panic:[[:space:]]|fatal (page|protection|integer divide|breakpoint) fault in supervisor mode|ASan: Unauthorized Access|MSan: Uninitialized|UBSan: Undefined Behavior|Stopped in pid[[:space:]]|db\{[0-9]+\}>)'; then
  printf '\nCrash reproduced in kernel log; see %s\n' "${kernel_log}" >&2
  exit 1
fi
if tail -n +"$((pre_lines + 1))" "${kernel_log}" | tr -d '\r' \
  | grep -Eq '^(\[[[:space:]]*[0-9]+\.[0-9]+\][[:space:]]+)?cpu[0-9]+: Begin traceback'; then
  printf '\nKernel traceback reproduced during test; see %s\n' "${kernel_log}" >&2
  exit 1
fi
if [[ "$vm_alive" -eq 0 && "$exec_rc" -ne 0 && "$exec_rc" -ne 124 ]]; then
  printf '\nVM exited unexpectedly during reproduction (rc=%d); see %s\n' "${exec_rc}" "${kernel_log}" >&2
  exit 1
fi

printf '\nValidation completed successfully (no NetBSD panic, fault, LOCKDEBUG error, or sanitizer splat).\n'
printf 'Build log: %s\n' "${build_log}"
printf 'Install log: %s\n' "${install_log}"
printf 'Kernel log: %s\n' "${kernel_log}"
