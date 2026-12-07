#!/usr/bin/env bash
set -Eeuo pipefail

usage() {
  cat <<'USAGE'
Usage:
  verify_kernel_fix.sh -config <manager.cfg> [syz-crush-args...]
  verify_kernel_fix.sh [options] [--repro <repro.c> | --app <app-dir>]

Verify an ArceOS patch by running optional CI checks, building a clean
standalone ArceOS reproducer app (or TOML config build), and booting QEMU
(or syz-crush) to confirm no kernel panic, unhandled trap, or KASAN splat
occurs.

Modes:
  - Standalone app mode (default when -config is NOT passed):
      Builds either --app <dir> (a Rust axstd or C axlibc app directory) or a
      temporary C app staged from --repro <repro.c> outside the git tree (so
      ARCEOS_SRC stays clean), attaches a disposable FAT32 disk image when
      --blk or --disk-img is set, boots QEMU with -kernel, and scans the serial
      console log for panics, CPU traps, and KASAN reports.
  - TOML + syz-crush mode (when -config is passed):
      Optionally builds ARCEOS_SRC via scripts/arceos/build.sh when
      --config-toml is passed, then runs ${SYZKALLER_DIR:-./syzkaller}/bin/syz-crush.

Options:
  --source <DIR>       ArceOS source tree (default: $ARCEOS_SRC or kernel/arceos)
  --arch <ARCH>        Target arch: x86_64, riscv64, aarch64, loongarch64
                       (default: $ARCEOS_ARCH or x86_64)
  --bus <BUS>          VirtIO bus: pci or mmio (default: pci on x86_64, mmio
                       on riscv64/aarch64/loongarch64)
  --smp <N>            vCPU count (default: $ARCEOS_SMP or 2)
  --mem <SIZE>         QEMU RAM size (default: 2G)
  --mode <MODE>        Build mode: release or debug (default: release)
  --log-level <LVL>    ArceOS LOG level: off|error|warn|info|debug|trace
                       (default: warn)
  --features <LIST>    Comma/space-separated ArceOS FEATURES (also written into
                       staged features.txt when using --repro <repro.c>)
  --app-features <LST> Comma/space-separated APP_FEATURES for Rust apps
  --app <DIR>          Standalone Rust (axstd) or C (axlibc) app directory
  --repro, -f <FILE>   Standalone C reproducer staged as main.c in a temp app
                       directory (default: repro/repro.c if present)
  --blk                Attach a virtio-blk FAT32 disk image (creates a fresh
                       64 MiB FAT32 image unless --disk-img is provided)
  --disk-img <FILE>    Existing disk image copied to a disposable per-run file
                       before attaching via virtio-blk (implies --blk)
  --net                Attach a virtio-net user-mode NIC in QEMU
  --no-dwarf           Disable DWARF=y backtrace instrumentation
  --no-kvm             Force TCG emulation on x86_64 (disable KVM)
  --duration <SEC>     Max QEMU execution time in seconds (default: 30)
  --config-toml <FILE> Optional TOML build config for scripts/arceos/build.sh
  --scripts-dir <DIR>  Directory containing ArceOS build.sh (default:
                       $ARCEOS_SCRIPTS_DIR or scripts/arceos if present)
  --fmt-check          Run `cargo fmt --all -- --check` before building
  --clippy             Run `make clippy` and `make clippy ARCH=<arch>`
  --doc-check          Run `make doc_check_missing ARCH=<arch>`
  --unittest           Run `make unittest_no_fail_fast`
  -h, --help           Show this help

Environment variables:
  ARCEOS_SRC, ARCEOS_ARCH, ARCEOS_SMP, ARCEOS_CONFIG, ARCEOS_SCRIPTS_DIR,
  SYZKALLER_DIR, CROSS_COMPILE, LOG_DIR

Logs are written under ${TMPDIR:-/tmp}/arceos-patch-logs by default.
USAGE
}

if [[ "${1:-}" == "-h" || "${1:-}" == "--help" ]]; then
  usage
  exit 0
fi

arceos_src="${ARCEOS_SRC:-kernel/arceos}"
arch="${ARCEOS_ARCH:-x86_64}"
bus=""
smp="${ARCEOS_SMP:-2}"
mem="2G"
mode="release"
log_level="warn"
features=""
app_features=""
app_dir=""
repro_file=""
use_blk=0
disk_img=""
use_net=0
use_dwarf=1
no_kvm=0
duration_sec=30
config_toml="${ARCEOS_CONFIG:-}"
scripts_dir="${ARCEOS_SCRIPTS_DIR:-}"
syzkaller_dir="${SYZKALLER_DIR:-./syzkaller}"
run_fmt_check=0
run_clippy=0
run_doc_check=0
run_unittest=0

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
      arceos_src="${2:-}"
      shift 2
      ;;
    --arch)
      arch="${2:-}"
      shift 2
      ;;
    --bus)
      bus="${2:-}"
      shift 2
      ;;
    --smp)
      smp="${2:-}"
      shift 2
      ;;
    --mem)
      mem="${2:-}"
      shift 2
      ;;
    --mode)
      mode="${2:-}"
      shift 2
      ;;
    --log-level)
      log_level="${2:-}"
      shift 2
      ;;
    --features)
      features="${2:-}"
      shift 2
      ;;
    --app-features)
      app_features="${2:-}"
      shift 2
      ;;
    --app)
      app_dir="${2:-}"
      shift 2
      ;;
    --repro | -f)
      repro_file="${2:-}"
      shift 2
      ;;
    --blk)
      use_blk=1
      shift
      ;;
    --disk-img)
      use_blk=1
      disk_img="${2:-}"
      shift 2
      ;;
    --net)
      use_net=1
      shift
      ;;
    --no-dwarf)
      use_dwarf=0
      shift
      ;;
    --no-kvm)
      no_kvm=1
      shift
      ;;
    --duration)
      duration_sec="${2:-30}"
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
    --fmt-check)
      run_fmt_check=1
      shift
      ;;
    --clippy)
      run_clippy=1
      shift
      ;;
    --doc-check)
      run_doc_check=1
      shift
      ;;
    --unittest)
      run_unittest=1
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
      elif [[ -z "$app_dir" && -d "$1" ]]; then
        app_dir="$1"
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

case "$arch" in
  x86_64)
    [[ -n "$bus" ]] || bus="pci"
    plat_default="x86-pc"
    ;;
  riscv64)
    [[ -n "$bus" ]] || bus="mmio"
    plat_default="riscv64-qemu-virt"
    ;;
  aarch64)
    [[ -n "$bus" ]] || bus="mmio"
    plat_default="aarch64-qemu-virt"
    ;;
  loongarch64)
    [[ -n "$bus" ]] || bus="mmio"
    plat_default="loongarch64-qemu-virt"
    ;;
  *)
    printf 'error: unsupported ARCH=%s (expected x86_64, riscv64, aarch64, or loongarch64)\n' "$arch" >&2
    exit 2
    ;;
esac

if [[ ! -d "$arceos_src" ]]; then
  printf 'error: ArceOS source directory not found: %s\n' "$arceos_src" >&2
  printf 'hint: pass --source <DIR> or set ARCEOS_SRC=<DIR>\n' >&2
  exit 2
fi
arceos_src="$(realpath "$arceos_src")"
if [[ ! -f "$arceos_src/Makefile" || ! -d "$arceos_src/modules/axruntime" ]]; then
  printf 'error: %s does not look like an arceos-org/arceos checkout\n' "$arceos_src" >&2
  exit 2
fi

if [[ -z "$scripts_dir" && -d "scripts/arceos" ]]; then
  scripts_dir="scripts/arceos"
fi
if [[ -n "$scripts_dir" ]]; then
  scripts_dir="$(realpath "$scripts_dir")"
fi

if [[ "$use_crush" -eq 1 ]]; then
  syz_crush="${syzkaller_dir}/bin/syz-crush"
  if [[ ! -x "$syz_crush" ]]; then
    printf 'error: %s is missing or not executable\n' "$syz_crush" >&2
    exit 2
  fi
else
  if [[ -n "$app_dir" && ! -d "$app_dir" ]]; then
    printf 'error: --app directory does not exist: %s\n' "$app_dir" >&2
    exit 2
  fi
  if [[ -n "$repro_file" && ! -f "$repro_file" ]]; then
    printf 'error: reproducer %s does not exist\n' "$repro_file" >&2
    exit 2
  fi
  if [[ -z "$app_dir" && -z "$repro_file" && -z "$config_toml" ]]; then
    if [[ -f "repro/repro.c" ]]; then
      repro_file="repro/repro.c"
    else
      app_dir="${arceos_src}/examples/helloworld"
    fi
  fi
  if [[ -n "$disk_img" && ! -f "$disk_img" ]]; then
    printf 'error: --disk-img does not exist: %s\n' "$disk_img" >&2
    exit 2
  fi
fi

log_root="${LOG_DIR:-${TMPDIR:-/tmp}/arceos-patch-logs}"
stamp="$(date -u +%Y%m%dT%H%M%SZ)"
log_dir="${log_root}/${stamp}"
build_log="${log_dir}/build.log"
kernel_log="${log_dir}/kernel.log"
mkdir -p "${log_dir}"

tmp_work="$(mktemp -d "${log_dir}/work.XXXXXX")"
cleanup() {
  if [[ -d "$tmp_work" ]]; then
    rm -rf "$tmp_work"
  fi
}
trap cleanup EXIT

printf 'ArceOS source: %s\n' "${arceos_src}"
printf 'Architecture:  %s (BUS=%s, SMP=%s, MODE=%s)\n' "${arch}" "${bus}" "${smp}" "${mode}"
printf 'Log directory: %s\n' "${log_dir}"

if [[ "$run_fmt_check" -eq 1 ]]; then
  printf '\n==> Checking formatting: cargo fmt --all -- --check\n'
  if ! (cd "$arceos_src" && cargo fmt --all -- --check) 2>&1 | tee "${log_dir}/fmt.log"; then
    printf '\ncargo fmt --all -- --check failed; see %s\n' "${log_dir}/fmt.log" >&2
    exit 1
  fi
fi

if [[ "$run_clippy" -eq 1 ]]; then
  printf '\n==> Running clippy (host + ARCH=%s)\n' "$arch"
  if ! (make -C "$arceos_src" clippy && make -C "$arceos_src" clippy ARCH="$arch") \
      2>&1 | tee "${log_dir}/clippy.log"; then
    printf '\nmake clippy failed; see %s\n' "${log_dir}/clippy.log" >&2
    exit 1
  fi
fi

if [[ "$run_doc_check" -eq 1 ]]; then
  printf '\n==> Checking docs: make doc_check_missing ARCH=%s\n' "$arch"
  if ! make -C "$arceos_src" doc_check_missing ARCH="$arch" \
      2>&1 | tee "${log_dir}/doc-check.log"; then
    printf '\nmake doc_check_missing failed; see %s\n' "${log_dir}/doc-check.log" >&2
    exit 1
  fi
fi

if [[ "$run_unittest" -eq 1 ]]; then
  printf '\n==> Running unit tests: make unittest_no_fail_fast\n'
  if ! make -C "$arceos_src" unittest_no_fail_fast \
      2>&1 | tee "${log_dir}/unittest.log"; then
    printf '\nmake unittest_no_fail_fast failed; see %s\n' "${log_dir}/unittest.log" >&2
    exit 1
  fi
fi

if [[ -n "$config_toml" ]]; then
  if [[ -z "$scripts_dir" || ! -x "$scripts_dir/build.sh" ]]; then
    printf 'error: --config-toml requires build.sh in --scripts-dir\n' >&2
    exit 2
  fi
  printf '\n==> Building ArceOS via TOML config: %s\n' "$config_toml"
  if ! bash "$scripts_dir/build.sh" \
      --source "$arceos_src" \
      --config "$config_toml" \
      --arch "$arch" \
      --syzkaller "$syzkaller_dir" 2>&1 | tee "${build_log}"; then
    printf '\nArceOS TOML build failed; see %s\n' "${build_log}" >&2
    exit 1
  fi
  out_elf="${arceos_src}/kernel.elf"
  out_bin="${arceos_src}/kernel.bin"
else
  if [[ -n "$app_dir" ]]; then
    staged_app="$(realpath "$app_dir")"
    app_name="$(basename "$staged_app")"
  else
    staged_app="${tmp_work}/repro-app"
    app_name="repro-app"
    mkdir -p "$staged_app"
    cp "$repro_file" "${staged_app}/main.c"
    if [[ -n "$features" ]]; then
      printf '%s\n' "$features" | tr ', ' '\n' | sed '/^$/d' >"${staged_app}/features.txt"
    fi
  fi

  out_dir="${tmp_work}/out"
  out_cfg="${tmp_work}/.axconfig.toml"
  target_dir="${ARCEOS_TARGET_DIR:-${arceos_src}/target}"
  mkdir -p "$out_dir"

  cross="${CROSS_COMPILE:-${arch}-linux-musl-}"
  make_cmd=(
    make -C "$arceos_src"
    ARCH="$arch"
    BUS="$bus"
    SMP="$smp"
    MODE="$mode"
    LOG="$log_level"
    A="$staged_app"
    OUT_DIR="$out_dir"
    OUT_CONFIG="$out_cfg"
    TARGET_DIR="$target_dir"
    CROSS_COMPILE="$cross"
  )
  if [[ "$use_dwarf" -eq 1 ]]; then
    make_cmd+=(DWARF=y)
  fi
  if [[ -n "$features" && -n "$app_dir" ]]; then
    make_cmd+=(FEATURES="$features")
  fi
  if [[ -n "$app_features" ]]; then
    make_cmd+=(APP_FEATURES="$app_features")
  fi

  printf '\n==> Building standalone ArceOS app: %s\n' "$staged_app"
  if ! "${make_cmd[@]}" defconfig build 2>&1 | tee "${build_log}"; then
    printf '\nArceOS build failed; see %s\n' "${build_log}" >&2
    exit 1
  fi

  plat="$(sed -n 's/^platform = "\([^"]*\)".*/\1/p' "$out_cfg" | head -n 1)"
  [[ -n "$plat" ]] || plat="$plat_default"
  out_elf="${out_dir}/${app_name}_${plat}.elf"
  out_bin="${out_dir}/${app_name}_${plat}.bin"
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

qemu_bin="qemu-system-${arch}"
if ! command -v "$qemu_bin" >/dev/null 2>&1; then
  printf 'error: %s not found on PATH\n' "$qemu_bin" >&2
  exit 2
fi

if [[ "$bus" == "mmio" ]]; then
  vdev_suffix="device"
else
  vdev_suffix="pci"
fi

qemu_args=(-m "$mem" -smp "$smp" -display none -monitor none -serial stdio)
case "$arch" in
  x86_64)
    [[ -f "$out_elf" ]] || { printf 'error: missing ELF %s\n' "$out_elf" >&2; exit 1; }
    qemu_args+=(-machine q35 -kernel "$out_elf")
    if [[ "$no_kvm" -eq 0 && -e /dev/kvm && -r /dev/kvm && -w /dev/kvm ]]; then
      qemu_args+=(-enable-kvm -cpu host)
    fi
    ;;
  riscv64)
    [[ -f "$out_bin" ]] || { printf 'error: missing binary %s\n' "$out_bin" >&2; exit 1; }
    qemu_args+=(-machine virt -bios default -global virtio-mmio.force-legacy=false -kernel "$out_bin")
    ;;
  aarch64)
    [[ -f "$out_bin" ]] || { printf 'error: missing binary %s\n' "$out_bin" >&2; exit 1; }
    qemu_args+=(-machine virt,gic-version=2 -cpu cortex-a72 -global virtio-mmio.force-legacy=false -kernel "$out_bin")
    ;;
  loongarch64)
    [[ -f "$out_bin" ]] || { printf 'error: missing binary %s\n' "$out_bin" >&2; exit 1; }
    qemu_args+=(-machine virt -kernel "$out_bin")
    ;;
esac

if [[ "$use_blk" -eq 1 ]]; then
  disposable_disk="${tmp_work}/disk.img"
  if [[ -n "$disk_img" ]]; then
    cp "$disk_img" "$disposable_disk"
  else
    command -v mkfs.fat >/dev/null 2>&1 || {
      printf 'error: mkfs.fat not found (required for --blk without --disk-img)\n' >&2
      exit 2
    }
    dd if=/dev/zero of="$disposable_disk" bs=1M count=64 status=none
    mkfs.fat -F 32 "$disposable_disk" >/dev/null
  fi
  qemu_args+=(
    -drive "file=${disposable_disk},format=raw,if=none,id=disk0"
    -device "virtio-blk-${vdev_suffix},drive=disk0"
  )
fi

if [[ "$use_net" -eq 1 ]]; then
  qemu_args+=(
    -netdev user,id=net0
    -device "virtio-net-${vdev_suffix},netdev=net0"
  )
fi

printf '\n==> Booting ArceOS in %s (timeout %ss)\n' "$qemu_bin" "$duration_sec"
set +e
timeout "${duration_sec}" "$qemu_bin" "${qemu_args[@]}" </dev/null >"${kernel_log}" 2>&1
qemu_rc=$?
set -e

crash_regex='(panicked at[[:space:]]|Unhandled #PF|#GP @|Double Fault|BUG: KASAN:|KASAN: (read|write)|Instruction page fault|Load page fault|Store/AMO page fault|Unhandled Supervisor|fatal exception)'
if tr -d '\r' < "${kernel_log}" | grep -Eq "${crash_regex}"; then
  printf '\nCrash reproduced in ArceOS serial log; see %s\n' "${kernel_log}" >&2
  exit 1
fi
if [[ "$qemu_rc" -ne 0 && "$qemu_rc" -ne 124 ]]; then
  printf '\nQEMU exited unexpectedly (rc=%d); inspect %s\n' "${qemu_rc}" "${kernel_log}" >&2
  exit 1
fi

printf '\nValidation completed successfully (no ArceOS panic, trap, or KASAN splat).\n'
printf 'Build log:  %s\n' "${build_log}"
printf 'Kernel log: %s\n' "${kernel_log}"
