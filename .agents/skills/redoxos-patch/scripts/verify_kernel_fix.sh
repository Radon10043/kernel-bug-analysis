#!/usr/bin/env bash
set -Eeuo pipefail

usage() {
  cat <<'USAGE'
Usage:
  verify_kernel_fix.sh -config <manager.cfg> [syz-crush-args...]
  verify_kernel_fix.sh [options] [--repro <repro.c|repro.sh|repro-bin>]

Verify a Redox OS kernel patch by building the kernel, installing it into a
disposable sysroot or test image (never mutating base VM images), and running
the reproducer to confirm no KERNEL PANIC or KASAN splat occurs.

Modes:
  - syz-crush mode (when -config is passed):
      Builds the kernel (and optionally assembles a test image when
      --create-image is set), then runs ${SYZKALLER_DIR:-./syzkaller}/bin/syz-crush.
  - QEMU image mode (when --image <redox.img> or --create-image is passed):
      Boots a Redox disk image under QEMU (-snapshot, --auto-boot with ephemeral
      SSH and QMP ports), copies the compiled reproducer into /root/repro on
      RedoxFS (not /tmp, which lacks mmap), runs it over SSH, and scans the
      serial kernel log for crashes.
  - Standalone redoxer mode (default when neither -config nor --image is set):
      Builds via `make ARCH=<arch>`, installs into a per-run temporary sysroot
      (`DESTDIR=... make install`), cross-compiles C reproducers with
      `<arch>-unknown-redox-gcc`, and executes inside a throwaway Redox VM via
      `REDOXER_SYSROOT=... redoxer exec`, scanning the console log for crashes.

Options:
  --source <DIR>       RedoxOS kernel source tree (default: $REDOX_SRC or kernel/redoxos)
  --arch <ARCH>        Target architecture (default: $REDOX_ARCH or x86_64)
  --config-toml <FILE> Optional TOML build config for scripts/redoxos/build.sh
  --scripts-dir <DIR>  Directory containing RedoxOS helper scripts (build.sh,
                       create-image.sh, qemu.sh; default: $REDOX_SCRIPTS_DIR
                       or scripts/redoxos if present)
  --repro, -f <FILE>   Reproducer (.c, .sh, or precompiled Redox ELF binary;
                       default: repro/repro.c if present)
  --image <FILE>       Existing redox.img to boot with -snapshot (QEMU mode)
  --ssh-key <FILE>     SSH private key matching --image (default: alongside
                       --image as redox.id_ed25519 or $REDOX_SSHKEY)
  --create-image       Build a disposable redox.img in the log directory from
                       the freshly built kernel using create-image.sh
  --duration <SEC>     Max reproducer execution time in seconds (default: 45)
  --no-kvm             Disable KVM (TCG emulation; useful for timing/race bugs)
  --fmt-check          Run `cargo fmt --check` before building
  --check-profiling    Run `make check KERNEL_CHECK_FEATURES=profiling`
  --clippy             Run `redoxer clippy` (or ./clippy.sh) after building
  -h, --help           Show this help

Environment variables:
  REDOX_SRC, REDOX_ARCH, REDOX_CONFIG, REDOX_SCRIPTS_DIR, REDOX_IMAGE,
  REDOX_SSHKEY, SYZKALLER_DIR, REDOXER, REDOXER_HOME, LOG_DIR

Logs are written under ${TMPDIR:-/tmp}/redoxos-patch-logs by default.
USAGE
}

if [[ "${1:-}" == "-h" || "${1:-}" == "--help" ]]; then
  usage
  exit 0
fi

kernel_src="${REDOX_SRC:-kernel/redoxos}"
arch="${REDOX_ARCH:-x86_64}"
config_toml="${REDOX_CONFIG:-}"
scripts_dir="${REDOX_SCRIPTS_DIR:-}"
repro_file=""
vm_image="${REDOX_IMAGE:-}"
ssh_key="${REDOX_SSHKEY:-}"
syzkaller_dir="${SYZKALLER_DIR:-./syzkaller}"
duration_sec=45
no_kvm=0
create_image=0
run_fmt_check=0
run_check_profiling=0
run_clippy=0

use_crush=0
crush_args=()

while (($# > 0)); do
  case "$1" in
    -config | --config)
      use_crush=1
      crush_args+=("$1" "${2:-}")
      shift 2
      ;;
    -config=* | --config=*)
      use_crush=1
      crush_args+=("$1")
      shift
      ;;
    --source)
      kernel_src="${2:-}"
      shift 2
      ;;
    --arch)
      arch="${2:-}"
      shift 2
      ;;
    --config-toml)
      config_toml="${2:-}"
      shift 2
      ;;
    --scripts-dir)
      scripts_dir="${2:-}"
      shift 2
      ;;
    --repro | -f)
      repro_file="${2:-}"
      shift 2
      ;;
    --image)
      vm_image="${2:-}"
      shift 2
      ;;
    --ssh-key)
      ssh_key="${2:-}"
      shift 2
      ;;
    --create-image)
      create_image=1
      shift
      ;;
    --duration)
      duration_sec="${2:-45}"
      shift 2
      ;;
    --no-kvm)
      no_kvm=1
      shift
      ;;
    --fmt-check)
      run_fmt_check=1
      shift
      ;;
    --check-profiling)
      run_check_profiling=1
      shift
      ;;
    --clippy)
      run_clippy=1
      shift
      ;;
    -h | --help)
      usage
      exit 0
      ;;
    *)
      if [[ "$use_crush" -eq 1 ]]; then
        crush_args+=("$1")
        shift
      elif [[ -z "$repro_file" && -f "$1" ]]; then
        repro_file="$1"
        shift
      else
        printf 'error: unknown argument %s\n' "$1" >&2
        usage >&2
        exit 2
      fi
      ;;
  esac
done

if [[ ! -d "$kernel_src" ]]; then
  printf 'error: RedoxOS kernel source directory not found: %s\n' "$kernel_src" >&2
  printf 'hint: pass --source <DIR> or set REDOX_SRC=<DIR>\n' >&2
  exit 2
fi
kernel_src="$(realpath "$kernel_src")"
if [[ ! -f "$kernel_src/Makefile" || ! -f "$kernel_src/Cargo.toml" || ! -d "$kernel_src/src" ]]; then
  printf 'error: %s does not look like a redox-os/kernel checkout\n' "$kernel_src" >&2
  exit 2
fi

if [[ -z "$scripts_dir" && -d "scripts/redoxos" ]]; then
  scripts_dir="scripts/redoxos"
fi
if [[ -n "$scripts_dir" ]]; then
  scripts_dir="$(realpath "$scripts_dir")"
fi

redoxer_home="${REDOXER_HOME:-${HOME}}"
redox_tc_bin="${redoxer_home}/.redoxer/${arch}-unknown-redox/toolchain/bin"
if [[ -d "$redox_tc_bin" && ":$PATH:" != *":${redox_tc_bin}:"* ]]; then
  export PATH="${PATH}:${redox_tc_bin}"
fi

if [[ "$use_crush" -eq 0 ]]; then
  if [[ -z "$repro_file" && -f "repro/repro.c" ]]; then
    repro_file="repro/repro.c"
  fi
  if [[ -n "$repro_file" && ! -f "$repro_file" ]]; then
    printf 'error: reproducer %s does not exist\n' "$repro_file" >&2
    exit 2
  fi
else
  syz_crush="${syzkaller_dir}/bin/syz-crush"
  if [[ ! -x "$syz_crush" ]]; then
    printf 'error: %s is missing or not executable\n' "$syz_crush" >&2
    printf 'hint: set SYZKALLER_DIR to a Redox-enabled syzkaller checkout\n' >&2
    exit 2
  fi
fi

log_root="${LOG_DIR:-${TMPDIR:-/tmp}/redoxos-patch-logs}"
stamp="$(date -u +%Y%m%dT%H%M%SZ)"
log_dir="${log_root}/${stamp}"
build_log="${log_dir}/build.log"
install_log="${log_dir}/install.log"
kernel_log="${log_dir}/kernel.log"
repro_log="${log_dir}/repro-exec.log"

mkdir -p "${log_dir}"

qemu_pid=""
ssh_port=""
tmp_work="$(mktemp -d "${log_dir}/work.XXXXXX")"

cleanup() {
  if [[ -n "$qemu_pid" ]] && kill -0 "$qemu_pid" 2>/dev/null; then
    kill "$qemu_pid" 2>/dev/null || true
    wait "$qemu_pid" 2>/dev/null || true
  fi
  if [[ -n "$ssh_port" ]]; then
    pkill -TERM -f "hostfwd=tcp:127.0.0.1:${ssh_port}-:22" 2>/dev/null || true
  fi
  if [[ -d "$tmp_work" ]]; then
    rm -rf "$tmp_work"
  fi
}
trap cleanup EXIT

printf 'Kernel source: %s\n' "${kernel_src}"
printf 'Architecture:  %s\n' "${arch}"
printf 'Log directory: %s\n' "${log_dir}"

if [[ "$run_fmt_check" -eq 1 ]]; then
  printf '\n==> Checking formatting: cargo fmt --check\n'
  if ! (cd "$kernel_src" && cargo fmt --check) 2>&1 | tee "${log_dir}/fmt.log"; then
    printf '\ncargo fmt --check failed; see %s\n' "${log_dir}/fmt.log" >&2
    exit 1
  fi
fi

printf '\n==> Building RedoxOS kernel\n'
if [[ -n "$config_toml" ]]; then
  if [[ -z "$scripts_dir" || ! -x "$scripts_dir/build.sh" ]]; then
    printf 'error: --config-toml requires build.sh in --scripts-dir\n' >&2
    exit 2
  fi
  if ! bash "$scripts_dir/build.sh" \
      --source "$kernel_src" \
      --config "$config_toml" \
      --arch "$arch" 2>&1 | tee "${build_log}"; then
    printf '\nRedoxOS TOML build failed; see %s\n' "${build_log}" >&2
    exit 1
  fi
else
  if ! make -C "$kernel_src" ARCH="$arch" 2>&1 | tee "${build_log}"; then
    printf '\nmake ARCH=%s failed; see %s\n' "$arch" "${build_log}" >&2
    exit 1
  fi
fi

if [[ "$run_check_profiling" -eq 1 ]]; then
  printf '\n==> Checking profiling feature build\n'
  if ! make -C "$kernel_src" ARCH="$arch" check KERNEL_CHECK_FEATURES=profiling \
      2>&1 | tee "${log_dir}/check-profiling.log"; then
    printf '\nprofiling feature check failed; see %s\n' "${log_dir}/check-profiling.log" >&2
    exit 1
  fi
fi

if [[ "$run_clippy" -eq 1 ]]; then
  printf '\n==> Running clippy\n'
  if command -v "${REDOXER:-redoxer}" >/dev/null 2>&1; then
    if ! (cd "$kernel_src" && ARCH="$arch" "${REDOXER:-redoxer}" clippy) \
        2>&1 | tee "${log_dir}/clippy.log"; then
      printf '\nredoxer clippy failed; see %s\n' "${log_dir}/clippy.log" >&2
      exit 1
    fi
  elif [[ -x "$kernel_src/clippy.sh" && "$arch" == "x86_64" ]]; then
    if ! (cd "$kernel_src" && bash ./clippy.sh) 2>&1 | tee "${log_dir}/clippy.log"; then
      printf '\nclippy.sh failed; see %s\n' "${log_dir}/clippy.log" >&2
      exit 1
    fi
  else
    printf 'warning: neither redoxer nor clippy.sh available for %s; skipping clippy\n' "$arch" >&2
  fi
fi

if [[ "$create_image" -eq 1 ]]; then
  if [[ -z "$scripts_dir" || ! -x "$scripts_dir/create-image.sh" ]]; then
    printf 'error: --create-image requires create-image.sh in --scripts-dir\n' >&2
    exit 2
  fi
  disposable_img_dir="${tmp_work}/image"
  mkdir -p "$disposable_img_dir"
  kernel_arg="$kernel_src"
  if [[ ! -f "$kernel_src/kernel.bin" && -f "$kernel_src/build/$arch/kernel" ]]; then
    kernel_arg="$kernel_src/build/$arch/kernel"
  fi
  printf '\n==> Assembling disposable RedoxOS image in %s\n' "$disposable_img_dir"
  if ! SYZKALLER="$syzkaller_dir" bash "$scripts_dir/create-image.sh" \
      --kernel "$kernel_arg" \
      --arch "$arch" \
      --out "$disposable_img_dir" \
      --force 2>&1 | tee "${install_log}"; then
    printf '\ncreate-image.sh failed; see %s\n' "${install_log}" >&2
    exit 1
  fi
  vm_image="${disposable_img_dir}/redox.img"
  ssh_key="${disposable_img_dir}/redox.id_ed25519"
fi

if [[ "$use_crush" -eq 1 ]]; then
  crush_log="${log_dir}/syz-crush.log"
  printf '\n==> Running syz-crush: %s' "${syz_crush}"
  for arg in "${crush_args[@]}"; do
    printf ' %q' "${arg}"
  done
  printf '\n'
  if ! "${syz_crush}" "${crush_args[@]}" 2>&1 | tee "${crush_log}"; then
    printf '\nsyz-crush failed or reproduced a crash; see %s\n' "${crush_log}" >&2
    exit 1
  fi
  printf '\nValidation completed successfully.\n'
  printf 'Build log:     %s\n' "${build_log}"
  printf 'syz-crush log: %s\n' "${crush_log}"
  exit 0
fi

stage_repro() {
  local stage_dir="$1"
  mkdir -p "$stage_dir"
  repro_guest_cmd=()
  if [[ -z "$repro_file" ]]; then
    cat >"${stage_dir}/run.sh" <<'EOF'
#!/bin/sh
set -e
uname -a
EOF
    chmod 755 "${stage_dir}/run.sh"
    repro_guest_cmd=(uname -a)
    return 0
  fi

  case "$repro_file" in
    *.c)
      local cc_bin="${arch}-unknown-redox-gcc"
      if ! command -v "$cc_bin" >/dev/null 2>&1; then
        printf 'error: %s not found; install via `redoxer toolchain` or add to PATH\n' "$cc_bin" >&2
        exit 2
      fi
      printf '==> Cross-compiling %s with %s\n' "$repro_file" "$cc_bin"
      "$cc_bin" -O2 -pthread "$repro_file" -o "${stage_dir}/repro"
      cat >"${stage_dir}/run.sh" <<'EOF'
#!/bin/sh
cd /root/repro
exec /root/repro/repro
EOF
      chmod 755 "${stage_dir}/run.sh"
      repro_guest_cmd=(/root/repro/repro)
      ;;
    *.sh)
      cp "$repro_file" "${stage_dir}/run.sh"
      chmod 755 "${stage_dir}/run.sh"
      repro_guest_cmd=(/bin/sh /root/repro/run.sh)
      ;;
    *)
      cp "$repro_file" "${stage_dir}/repro"
      chmod 755 "${stage_dir}/repro"
      cat >"${stage_dir}/run.sh" <<'EOF'
#!/bin/sh
cd /root/repro
exec /root/repro/repro
EOF
      chmod 755 "${stage_dir}/run.sh"
      repro_guest_cmd=(/root/repro/repro)
      ;;
  esac
}

crash_regex='(KERNEL PANIC:|BUG: KASAN:|KASAN: (read|write)|fatal exception: kernel|panicked at[[:space:]])'

stage_dir="${tmp_work}/repro"
stage_repro "$stage_dir"

if [[ -n "$vm_image" ]]; then
  if [[ ! -f "$vm_image" ]]; then
    printf 'error: VM image not found: %s\n' "$vm_image" >&2
    exit 2
  fi
  if [[ -z "$ssh_key" ]]; then
    cand_key="$(dirname "$vm_image")/redox.id_ed25519"
    if [[ -f "$cand_key" ]]; then
      ssh_key="$cand_key"
    fi
  fi
  if [[ -z "$ssh_key" || ! -f "$ssh_key" ]]; then
    printf 'error: SSH private key not found; pass --ssh-key <FILE>\n' >&2
    exit 2
  fi
  if [[ -z "$scripts_dir" || ! -x "$scripts_dir/qemu.sh" ]]; then
    printf 'error: QEMU image mode requires qemu.sh in --scripts-dir\n' >&2
    exit 2
  fi

  read -r ssh_port qmp_port < <(python3 - <<'PY'
import socket
socks = []
ports = []
try:
    for _ in range(2):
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

  qemu_opts=(-i "$vm_image" -p "$ssh_port" --auto-boot --qmp-port "$qmp_port" --cpu 2 --mem 2048)
  if [[ "$no_kvm" -eq 1 ]]; then
    qemu_opts+=(--no-kvm)
  fi

  printf '\n==> Booting RedoxOS VM (%s) on SSH port %s\n' "$vm_image" "$ssh_port"
  bash "$scripts_dir/qemu.sh" "${qemu_opts[@]}" >"${kernel_log}" 2>&1 &
  qemu_pid=$!

  ssh_opts=(
    -p "${ssh_port}"
    -F /dev/null
    -o UserKnownHostsFile=/dev/null
    -o IdentitiesOnly=yes
    -o BatchMode=yes
    -o StrictHostKeyChecking=no
    -o ConnectTimeout=2
    -i "${ssh_key}"
  )

  ssh_ready=0
  for _ in $(seq 1 90); do
    if ! kill -0 "$qemu_pid" 2>/dev/null; then
      printf 'error: QEMU exited before SSH became ready; see %s\n' "${kernel_log}" >&2
      exit 1
    fi
    if ssh "${ssh_opts[@]}" root@127.0.0.1 true >/dev/null 2>&1; then
      ssh_ready=1
      break
    fi
    sleep 2
  done

  if [[ "$ssh_ready" -ne 1 ]]; then
    printf 'error: timed out waiting for VM SSH; see %s\n' "${kernel_log}" >&2
    exit 1
  fi

  ssh "${ssh_opts[@]}" root@127.0.0.1 "mkdir -p /root/repro"
  scp -P "${ssh_port}" -F /dev/null -o UserKnownHostsFile=/dev/null \
    -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=no \
    -i "${ssh_key}" -r "${stage_dir}/." root@127.0.0.1:/root/repro/ >/dev/null

  printf '==> Running reproducer inside /root/repro for up to %ss\n' "${duration_sec}"
  set +e
  timeout "${duration_sec}" ssh "${ssh_opts[@]}" root@127.0.0.1 \
    "chmod 755 /root/repro/* && /root/repro/run.sh" >"${repro_log}" 2>&1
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

  if tr -d '\r' < "${kernel_log}" | grep -Eq "${crash_regex}"; then
    printf '\nCrash reproduced in kernel log; see %s\n' "${kernel_log}" >&2
    exit 1
  fi
  if [[ "$vm_alive" -eq 0 && "$exec_rc" -ne 0 && "$exec_rc" -ne 124 ]]; then
    printf '\nVM exited unexpectedly during reproduction (rc=%d); see %s\n' "${exec_rc}" "${kernel_log}" >&2
    exit 1
  fi

  printf '\nValidation completed successfully (no RedoxOS KERNEL PANIC or KASAN splat).\n'
  printf 'Build log:  %s\n' "${build_log}"
  printf 'Kernel log: %s\n' "${kernel_log}"
  printf 'Repro log:  %s\n' "${repro_log}"
  exit 0
fi

redoxer_bin="${REDOXER:-$(command -v redoxer || true)}"
if [[ -z "$redoxer_bin" || ! -x "$redoxer_bin" ]]; then
  printf 'error: redoxer not found; install with `cargo install redoxer --locked` or pass --image\n' >&2
  exit 2
fi

sysroot_dir="${tmp_work}/sysroot"
printf '\n==> Installing freshly built kernel into disposable sysroot: %s\n' "$sysroot_dir"
if ! make -C "$kernel_src" ARCH="$arch" DESTDIR="$sysroot_dir" install \
    2>&1 | tee "${install_log}"; then
  printf '\nmake install failed; see %s\n' "${install_log}" >&2
  exit 1
fi

printf '\n==> Executing inside throwaway Redox VM via redoxer (timeout %ss)\n' "${duration_sec}"
redoxer_env=(
  HOME="$redoxer_home"
  REDOXER_SYSROOT="$sysroot_dir"
  REDOXER_USE_FUSE="${REDOXER_USE_FUSE:-false}"
)
if [[ "$no_kvm" -eq 1 ]]; then
  redoxer_env+=(REDOXER_USE_KVM=false)
fi
if [[ -n "$scripts_dir" && -x "$scripts_dir/redoxer-qemu.sh" ]]; then
  redoxer_qmp_port="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()')"
  redoxer_env+=(
    REDOXER_QEMU_BINARY="$scripts_dir/redoxer-qemu.sh"
    QMP_PORT="$redoxer_qmp_port"
  )
fi

set +e
env "${redoxer_env[@]}" timeout "${duration_sec}" "$redoxer_bin" exec \
  -f "${stage_dir}":/root/repro -- "${repro_guest_cmd[@]}" \
  >"${kernel_log}" 2>&1
exec_rc=$?
set -e

if tr -d '\r' < "${kernel_log}" | grep -Eq "${crash_regex}"; then
  printf '\nCrash reproduced in redoxer console log; see %s\n' "${kernel_log}" >&2
  exit 1
fi
if [[ "$exec_rc" -ne 0 && "$exec_rc" -ne 124 ]]; then
  if [[ -z "$repro_file" ]] || ! tr -d '\r' < "${kernel_log}" | grep -Eq '(Redox|redoxerd|init:|kernel:)'; then
    printf '\nredoxer exec failed before clean guest run (rc=%d); inspect %s\n' "${exec_rc}" "${kernel_log}" >&2
    exit 1
  fi
  printf 'Note: guest reproducer exited with status %d without triggering a kernel panic.\n' "${exec_rc}"
fi

printf '\nValidation completed successfully (no RedoxOS KERNEL PANIC or KASAN splat).\n'
printf 'Build log:   %s\n' "${build_log}"
printf 'Install log: %s\n' "${install_log}"
printf 'Kernel log:  %s\n' "${kernel_log}"
