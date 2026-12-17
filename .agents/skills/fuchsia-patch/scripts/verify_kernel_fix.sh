#!/usr/bin/env bash
set -Eeuo pipefail

usage() {
  cat <<'USAGE'
Usage:
  verify_kernel_fix.sh -config <repro.cfg> [syz-crush-args...]
  verify_kernel_fix.sh --boot-test [--kernel-unittest <suite>] [options]
  verify_kernel_fix.sh [options] [--repro <repro.c|repro.syz|repro.elf>]

Verify a Fuchsia (Zircon or Starnix) patch by running optional formatting and
lint checks, incrementally rebuilding Fuchsia and refreshing boot artifacts via
kia (or fx build), and executing either a standalone reproducer in QEMU, Zircon
boot/core tests, or syz-crush to confirm no kernel panic, KASAN splat, lockdep
OOPS, or assertion failure occurs.

Modes:
  - Standalone QEMU + reproducer mode (default):
      Rebuilds Fuchsia (unless --skip-build), refreshes SSH ZBI / fxfs.blk /
      decompressed zircon.elf via `kia create-image fuchsia`, boots QEMU via
      `kia qemu fuchsia -no-halt-on-panic`, waits for SSH, executes --repro
      via `kia exec fuchsia`, and scans the serial console log for Zircon and
      Starnix crash signatures.
  - Zircon boot-test mode (when --boot-test is passed):
      Runs `setsid -w timeout <sec> fx run-boot-test <target>
      -c kernel.halt-on-panic=false` with detached stdin (`</dev/null`), then
      checks the log for `All tests passed` or `[  PASSED  ]` and zero crash
      signatures.
  - Multi-VM syz-crush mode (when -config is passed):
      Rebuilds and refreshes artifacts (unless --skip-build), then runs
      `kia crush fuchsia -config <cfg> ...` (or syz-crush directly).

Options:
  --source <DIR>            Fuchsia source checkout root (default: $FUCHSIA_SRC
                            or .workdir/kernel/fuchsia)
  --outdir <DIR>            GN build output directory (default: out/<arch>)
  --arch <ARCH>             Target arch: x64/amd64, arm64/aarch64, riscv64
                            (default: $FUCHSIA_ARCH or x64)
  --config-toml <FILE>      Fuchsia TOML config for `kia build fuchsia`
                            (default: config/fuchsia/fuchsia.toml)
  --kia <BIN>               Path to kia binary (default: ./bin/kia if built)
  --jobs <N>                Parallel build jobs (default: 16)
  --full-set                Run `fx set` before `fx build` (default skips
                            `fx set` and runs incremental `fx build`)
  --skip-build              Skip rebuilding Fuchsia (still refreshes artifacts
                            unless --skip-refresh is set)
  --skip-refresh            Skip `kia create-image fuchsia` artifact staging
  --embed-syz-executor      Pass -embed-syz-executor during artifact staging
  --repro, -f <FILE>        Standalone reproducer (.c, .cc, .syz, .prog, or ELF)
  --ssh-port <PORT>         Host SSH port for QEMU (default: 38241)
  --mem <MB>                QEMU RAM in MiB (default: 2048)
  --smp <N>                 QEMU vCPU count (default: 2)
  --no-kvm                  Disable KVM (force TCG emulation)
  --duration <SEC>          Max reproducer/boot-test duration in seconds
                            (default: 90 for QEMU repro, 1800 for --boot-test)
  --boot-test               Run Zircon `fx run-boot-test` instead of QEMU+SSH
  --boot-target <NAME>      Boot test target name (default: core-tests.eng)
  --kernel-unittest <SUITE> Pass --kernel-unittest <SUITE> to fx run-boot-test
  --format-check            Run `scripts/fx format-code --dry-run` before build
  --lint                    Run `scripts/fx lint` before build
  --clippy                  Run `scripts/fx clippy` before build
  -h, --help                Show this help

Environment variables:
  FUCHSIA_SRC, FUCHSIA_ARCH, FUCHSIA_CONFIG, KIA_BIN, SYZKALLER_DIR, LOG_DIR

Logs are written under ${TMPDIR:-/tmp}/fuchsia-patch-logs by default.
USAGE
}

if [[ "${1:-}" == "-h" || "${1:-}" == "--help" ]]; then
  usage
  exit 0
fi

export FUCHSIA_ANALYTICS_DISABLED=1

fuchsia_src="${FUCHSIA_SRC:-.workdir/kernel/fuchsia}"
out_dir=""
arch="${FUCHSIA_ARCH:-x64}"
config_toml="${FUCHSIA_CONFIG:-config/fuchsia/fuchsia.toml}"
kia_bin="${KIA_BIN:-./bin/kia}"
jobs=16
full_set=0
skip_build=0
skip_refresh=0
embed_syz_executor=0
repro_file=""
ssh_port=38241
mem_mb=2048
smp=2
no_kvm=0
duration_sec=""
run_boot_test=0
boot_target="core-tests.eng"
kernel_unittest=""
run_format_check=0
run_lint=0
run_clippy=0

use_crush=0
crush_args=()

while (($# > 0)); do
  case "$1" in
    -config | --config)
      use_crush=1
      crush_args+=("-config" "${2:-}")
      shift 2
      ;;
    -config=* | --config=*)
      use_crush=1
      crush_args+=("-config=${1#*=}")
      shift
      ;;
    --source)
      fuchsia_src="${2:-}"
      shift 2
      ;;
    --outdir)
      out_dir="${2:-}"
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
    --kia)
      kia_bin="${2:-}"
      shift 2
      ;;
    --jobs)
      jobs="${2:-16}"
      shift 2
      ;;
    --full-set)
      full_set=1
      shift
      ;;
    --skip-build)
      skip_build=1
      shift
      ;;
    --skip-refresh)
      skip_refresh=1
      shift
      ;;
    --embed-syz-executor)
      embed_syz_executor=1
      shift
      ;;
    --repro | -f)
      repro_file="${2:-}"
      shift 2
      ;;
    --ssh-port)
      ssh_port="${2:-38241}"
      shift 2
      ;;
    --mem)
      mem_mb="${2:-2048}"
      shift 2
      ;;
    --smp)
      smp="${2:-2}"
      shift 2
      ;;
    --no-kvm)
      no_kvm=1
      shift
      ;;
    --duration)
      duration_sec="${2:-}"
      shift 2
      ;;
    --boot-test)
      run_boot_test=1
      shift
      ;;
    --boot-target)
      boot_target="${2:-core-tests.eng}"
      shift 2
      ;;
    --kernel-unittest)
      kernel_unittest="${2:-}"
      shift 2
      ;;
    --format-check)
      run_format_check=1
      shift
      ;;
    --lint)
      run_lint=1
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

case "$arch" in
  x64 | x86_64 | amd64)
    board="x64"
    ;;
  arm64 | aarch64)
    board="arm64"
    ;;
  riscv64 | riscv)
    board="riscv64"
    ;;
  *)
    printf 'error: unsupported arch %s (expected x64/amd64, arm64/aarch64, or riscv64)\n' "$arch" >&2
    exit 2
    ;;
esac

if [[ ! -d "$fuchsia_src" || ! -f "$fuchsia_src/scripts/fx" ]]; then
  printf 'error: Fuchsia source directory not found or missing scripts/fx: %s\n' "$fuchsia_src" >&2
  printf 'hint: pass --source <DIR> or set FUCHSIA_SRC=<DIR>\n' >&2
  exit 2
fi
fuchsia_src="$(realpath "$fuchsia_src")"
if [[ -z "$out_dir" ]]; then
  out_dir="${fuchsia_src}/out/${board}"
fi

if [[ ! -x "$kia_bin" ]]; then
  if command -v kia >/dev/null 2>&1; then
    kia_bin="$(command -v kia)"
  elif [[ "$run_boot_test" -eq 0 ]]; then
    printf 'error: kia binary not found at %s (build it with `make kia` or pass --kia)\n' "$kia_bin" >&2
    exit 2
  fi
fi

if [[ -z "$duration_sec" ]]; then
  if [[ "$run_boot_test" -eq 1 ]]; then
    duration_sec=1800
  else
    duration_sec=90
  fi
fi

if [[ "$use_crush" -eq 0 && "$run_boot_test" -eq 0 ]]; then
  if [[ -z "$repro_file" ]]; then
    for cand in ".workdir/repro/repro.c" ".workdir/repro/repro.syz" "repro/repro.c" "repro/repro.syz"; do
      if [[ -f "$cand" ]]; then
        repro_file="$cand"
        break
      fi
    done
  fi
  if [[ -z "$repro_file" || ! -f "$repro_file" ]]; then
    printf 'error: reproducer file not found (pass --repro <file>, --boot-test, or -config <repro.cfg>)\n' >&2
    exit 2
  fi
  repro_file="$(realpath "$repro_file")"
fi

log_root="${LOG_DIR:-${TMPDIR:-/tmp}/fuchsia-patch-logs}"
stamp="$(date -u +%Y%m%dT%H%M%SZ)"
log_dir="${log_root}/${stamp}"
build_log="${log_dir}/build.log"
kernel_log="${log_dir}/kernel.log"
mkdir -p "${log_dir}"

qemu_pid=""
cleanup() {
  if [[ -n "$qemu_pid" ]] && kill -0 "$qemu_pid" 2>/dev/null; then
    kill -TERM "$qemu_pid" 2>/dev/null || true
    sleep 1
    kill -KILL "$qemu_pid" 2>/dev/null || true
    wait "$qemu_pid" 2>/dev/null || true
  fi
}
trap cleanup EXIT

crash_regex='(ZIRCON KERNEL PANIC|ZIRCON KERNEL OOPS|ZIRCON UNKILLABLE TASK:|STARNIX KERNEL PANIC|ASSERT FAILED at|KASAN detected a |Circular lock dependency detected:|Lock validation failed|Supervisor Page Fault exception|page fault in kernel mode|double fault, halting|recursion in interrupt handler|KVM internal error|KERNEL PANIC \(Rust\):)'

printf 'Fuchsia source: %s\n' "${fuchsia_src}"
printf 'Board / outdir: %s (%s)\n' "${board}" "${out_dir}"
printf 'Log directory:  %s\n' "${log_dir}"

if [[ "$run_format_check" -eq 1 ]]; then
  printf '\n==> Checking formatting: scripts/fx format-code --dry-run\n'
  if ! (cd "$fuchsia_src" && scripts/fx format-code --dry-run) 2>&1 | tee "${log_dir}/format.log"; then
    printf '\nfx format-code check failed; see %s\n' "${log_dir}/format.log" >&2
    exit 1
  fi
fi

if [[ "$run_lint" -eq 1 ]]; then
  printf '\n==> Running lint: scripts/fx lint\n'
  if ! (cd "$fuchsia_src" && scripts/fx lint) 2>&1 | tee "${log_dir}/lint.log"; then
    printf '\nfx lint failed; see %s\n' "${log_dir}/lint.log" >&2
    exit 1
  fi
fi

if [[ "$run_clippy" -eq 1 ]]; then
  printf '\n==> Running Rust clippy: scripts/fx clippy\n'
  if ! (cd "$fuchsia_src" && scripts/fx clippy) 2>&1 | tee "${log_dir}/clippy.log"; then
    printf '\nfx clippy failed; see %s\n' "${log_dir}/clippy.log" >&2
    exit 1
  fi
fi

if [[ "$skip_build" -eq 0 ]]; then
  printf '\n==> Building Fuchsia (%s)\n' "$board"
  if [[ -x "$kia_bin" ]]; then
    build_cmd=("$kia_bin" build fuchsia -sourcedir "$fuchsia_src" -outdir "$out_dir" -arch "$board" -jobs "$jobs" -no-refresh)
    if [[ "$full_set" -eq 0 ]]; then
      build_cmd+=(-skip-set)
    elif [[ -f "$config_toml" ]]; then
      build_cmd+=(-config "$config_toml")
    fi
    if ! "${build_cmd[@]}" 2>&1 | tee "${build_log}"; then
      printf '\nFuchsia build failed; see %s\n' "${build_log}" >&2
      exit 1
    fi
  else
    if ! (cd "$fuchsia_src" && scripts/fx --dir "$out_dir" build -j"$jobs") 2>&1 | tee "${build_log}"; then
      printf '\nFuchsia fx build failed; see %s\n' "${build_log}" >&2
      exit 1
    fi
  fi
fi

if [[ "$run_boot_test" -eq 1 ]]; then
  boot_log="${log_dir}/boot-test.log"
  boot_cmd=("$fuchsia_src/scripts/fx" --dir "$out_dir" run-boot-test "$boot_target" -c kernel.halt-on-panic=false)
  if [[ -n "$kernel_unittest" ]]; then
    boot_cmd+=(--kernel-unittest "$kernel_unittest")
  fi
  printf '\n==> Running Zircon boot test (%s, timeout %ss)\n' "$boot_target" "$duration_sec"
  set +e
  (cd "$fuchsia_src" && setsid -w timeout "$duration_sec" "${boot_cmd[@]}" </dev/null >"${boot_log}" 2>&1)
  boot_rc=$?
  set -e

  if tr -d '\r' < "${boot_log}" | grep -Eq "${crash_regex}"; then
    printf '\nCrash signature detected during boot test; see %s\n' "${boot_log}" >&2
    exit 1
  fi
  if ! tr -d '\r' < "${boot_log}" | grep -Eq '(All tests passed|\[  PASSED  \])'; then
    printf '\nBoot test did not report passing summary (rc=%d); see %s\n' "$boot_rc" "${boot_log}" >&2
    exit 1
  fi
  printf '\nBoot test validation succeeded (rc=%d, pass summary confirmed).\n' "$boot_rc"
  printf 'Boot test log: %s\n' "${boot_log}"
  exit 0
fi

if [[ "$skip_refresh" -eq 0 ]]; then
  printf '\n==> Staging Fuchsia boot artifacts via kia create-image fuchsia\n'
  stage_cmd=("$kia_bin" create-image fuchsia -sourcedir "$fuchsia_src" -outdir "$out_dir" -arch "$board")
  if [[ "$embed_syz_executor" -eq 1 ]]; then
    stage_cmd+=(-embed-syz-executor)
  fi
  if ! "${stage_cmd[@]}" 2>&1 | tee "${log_dir}/stage.log"; then
    printf '\nArtifact staging failed; see %s\n' "${log_dir}/stage.log" >&2
    exit 1
  fi
fi

if [[ "$use_crush" -eq 1 ]]; then
  crush_log="${log_dir}/syz-crush.log"
  printf '\n==> Running kia crush fuchsia\n'
  if ! "$kia_bin" crush fuchsia "${crush_args[@]}" 2>&1 | tee "${crush_log}"; then
    printf '\nkia crush fuchsia failed or reproduced a crash; see %s\n' "${crush_log}" >&2
    exit 1
  fi
  printf '\nValidation completed successfully.\n'
  printf 'syz-crush log: %s\n' "${crush_log}"
  exit 0
fi

qemu_cmd=(
  "$kia_bin" qemu fuchsia
  -sourcedir "$fuchsia_src"
  -outdir "$out_dir"
  -arch "$board"
  -ssh-port "$ssh_port"
  -qmp-port 0
  -monitor-port 0
  -mem "$mem_mb"
  -smp "$smp"
  -no-halt-on-panic
  -log "$kernel_log"
)
if [[ "$no_kvm" -eq 1 ]]; then
  qemu_cmd+=(-no-kvm)
fi

printf '\n==> Booting Fuchsia QEMU (ssh port %s, log %s)\n' "$ssh_port" "$kernel_log"
"${qemu_cmd[@]}" </dev/null >/dev/null 2>&1 &
qemu_pid=$!

ssh_key="${out_dir}/syzkaller/fuchsia.priv"
ready=0
for _ in $(seq 1 90); do
  if ! kill -0 "$qemu_pid" 2>/dev/null; then
    printf '\nQEMU exited before SSH became ready; see %s\n' "$kernel_log" >&2
    exit 1
  fi
  if ssh -p "$ssh_port" -i "$ssh_key" -F /dev/null \
      -o BatchMode=yes -o ConnectTimeout=2 \
      -o UserKnownHostsFile=/dev/null -o StrictHostKeyChecking=no \
      -o IdentitiesOnly=yes root@127.0.0.1 true >/dev/null 2>&1; then
    ready=1
    break
  fi
  sleep 2
done

if [[ "$ready" -ne 1 ]]; then
  printf '\nTimed out waiting for Fuchsia SSH on port %s; see %s\n' "$ssh_port" "$kernel_log" >&2
  exit 1
fi

exec_log="${log_dir}/exec.log"
printf '\n==> Running reproducer via kia exec fuchsia (timeout %ss): %s\n' "$duration_sec" "$repro_file"
set +e
"$kia_bin" exec fuchsia \
    -sourcedir "$fuchsia_src" \
    -outdir "$out_dir" \
    -arch "$board" \
    -ssh-port "$ssh_port" \
    -timeout "$duration_sec" \
    "$repro_file" >"${exec_log}" 2>&1
exec_rc=$?
set -e

sleep 2
if tr -d '\r' < "${kernel_log}" | grep -Eq "${crash_regex}"; then
  printf '\nCrash reproduced in Fuchsia serial log; see %s\n' "${kernel_log}" >&2
  exit 1
fi
if [[ "$exec_rc" -ne 0 && "$exec_rc" -ne 124 ]]; then
  printf '\nReproducer execution returned non-zero status (%d); inspect %s and %s\n' "$exec_rc" "${exec_log}" "${kernel_log}" >&2
  exit 1
fi

printf '\nValidation completed successfully (no Zircon/Starnix panic, KASAN, or lockdep OOPS).\n'
printf 'Exec log:   %s\n' "${exec_log}"
printf 'Kernel log: %s\n' "${kernel_log}"
