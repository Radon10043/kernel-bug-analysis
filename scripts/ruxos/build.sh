#!/usr/bin/env bash

# Build the RuxOS kernel (kernel.elf, kernel.bin, and vmlinux symlink) from a
# RuxOS TOML build configuration file.
#
# usage:
#   scripts/ruxos/build.sh [-s <SOURCEDIR>] [-c <CONFIG>]

set -euo pipefail

WORKSPACE=$(cd "$(dirname "$0")/../.." && pwd)

SOURCE_DIR="${RUXOS_SRC:-$WORKSPACE/kernel/ruxos}"
if [[ -n "${RUXOS_CONFIG:-}" ]]; then
    CONFIG_FILE="$RUXOS_CONFIG"
else
    CONFIG_FILE="$WORKSPACE/config/ruxos/ruxos.toml"
fi
ARCH_CLI=""
LOG_LEVEL_CLI=""
JOBS_CLI="${JOBS:-}"

usage() {
    cat <<EOF
Usage: $0 [options]

Options:
  -s, --sourcedir, --source DIR  RuxOS source tree (default: $SOURCE_DIR)
  -c, --config FILE              RuxOS TOML build config (default: $CONFIG_FILE)
      --arch ARCH                Target architecture: x86_64, riscv64, or aarch64
                                 (default: config arch or x86_64)
      --log-level LEVEL          Override RuxOS LOG= level (off|error|warn|info|debug|trace)
  -j, --jobs N                   Max parallel build jobs
  -h, --help                     Show this help

Outputs written to SOURCEDIR:
  kernel.elf         Unstripped RuxOS kernel ELF with symbols and debug info
  kernel.bin         Raw binary kernel image for riscv64 / aarch64 QEMU boot
  vmlinux            Symlink to kernel.elf for syzkaller / syz-symbolize
  opensbi.bin        OpenSBI dynamic firmware image (riscv64 builds only)
  build-record.txt   Build provenance, config digest, and exact command
  build.log          Full kernel build output log
  kernel.diff        Working-tree diff against HEAD (when SOURCEDIR is a git repo)
  images.sha256      SHA-256 manifest for built kernel images
EOF
}

need_arg() {
    if [[ -z "${2:-}" || "${2}" == --* ]]; then
        echo "error: $1 requires an argument" >&2
        usage >&2
        exit 1
    fi
}

while (($#)); do
    case "$1" in
        -s | --sourcedir | --source)
            need_arg "$1" "${2-}"
            SOURCE_DIR="$2"
            shift 2
            ;;
        -c | --config)
            need_arg "$1" "${2-}"
            CONFIG_FILE="$2"
            shift 2
            ;;
        --arch)
            need_arg "$1" "${2-}"
            ARCH_CLI="$2"
            shift 2
            ;;
        --log-level)
            need_arg "$1" "${2-}"
            LOG_LEVEL_CLI="$2"
            shift 2
            ;;
        --log-level=*)
            LOG_LEVEL_CLI="${1#--log-level=}"
            shift
            ;;
        -j | --jobs)
            need_arg "$1" "${2-}"
            JOBS_CLI="$2"
            shift 2
            ;;
        -h | --help)
            usage
            exit 0
            ;;
        *)
            echo "error: unknown option: $1" >&2
            usage >&2
            exit 1
            ;;
    esac
done

if [[ -n "$JOBS_CLI" && ! "$JOBS_CLI" =~ ^[1-9][0-9]*$ ]]; then
    echo "error: --jobs must be a positive integer (got: '$JOBS_CLI')" >&2
    exit 1
fi

if [[ ! -d "$SOURCE_DIR" ]]; then
    echo "error: RuxOS source directory not found: $SOURCE_DIR" >&2
    exit 1
fi
source_dir=$(realpath "$SOURCE_DIR")
if [[ ! -f "$source_dir/Makefile" || ! -d "$source_dir/modules/ruxruntime" ]]; then
    echo "error: $source_dir does not look like a RuxOS source tree" >&2
    exit 1
fi

if [[ ! -f "$CONFIG_FILE" ]]; then
    echo "error: RuxOS build config not found: $CONFIG_FILE" >&2
    exit 1
fi
config_file=$(realpath "$CONFIG_FILE")

command -v python3 >/dev/null || {
    echo "error: required tool not found: python3" >&2
    exit 1
}

parse_ruxos_config() {
    python3 - "$config_file" "$ARCH_CLI" "$LOG_LEVEL_CLI" "$source_dir" "$WORKSPACE" <<'PY'
import json
import pathlib
import sys
import tomllib

cfg_path = pathlib.Path(sys.argv[1])
arch_cli = sys.argv[2]
log_level_cli = sys.argv[3]
source_dir = pathlib.Path(sys.argv[4])
workspace_root = pathlib.Path(sys.argv[5])

SUPPORTED_ARCHES = ("x86_64", "riscv64", "aarch64")
DEFAULT_PLATFORMS = {
    "x86_64": "x86_64-qemu-q35",
    "riscv64": "riscv64-qemu-virt",
    "aarch64": "aarch64-qemu-virt",
}
SCALAR_BUILD_KEYS = {
    "app",
    "mode",
    "log",
    "smp",
    "musl",
    "bus",
    "platform",
    "features",
    "app_features",
    "cross_compile",
    "rust_toolchain",
    "lto",
    "debug_assertions",
    "debug-assertions",
    "overflow_checks",
    "overflow-checks",
}
INSTR_KEYS = {"kcov", "kasan", "kasan_selftest", "kasan_mapping_offset"}
TOP_KEYS = SCALAR_BUILD_KEYS | INSTR_KEYS | {"arch", "instrumentation", "ruxconfig"}
ARCH_TABLE_KEYS = SCALAR_BUILD_KEYS | INSTR_KEYS | {"ruxconfig"}


def die(msg: str) -> None:
    print(f"{cfg_path}: {msg}", file=sys.stderr)
    sys.exit(1)


def parse_flag(val, key: str) -> int:
    if isinstance(val, bool):
        return 1 if val else 0
    if isinstance(val, int) and val in (0, 1):
        return val
    die(f"'{key}' must be boolean (true/false) or 0/1")


def parse_str(val, key: str) -> str:
    if not isinstance(val, str) or "\0" in val or "\n" in val or "\r" in val:
        die(f"'{key}' must be a single-line string")
    return val


def parse_features(val, key: str) -> list[str]:
    if isinstance(val, str):
        tokens = val.replace(",", " ").split()
    elif isinstance(val, list) and all(isinstance(x, str) for x in val):
        tokens = []
        for item in val:
            tokens.extend(item.replace(",", " ").split())
    else:
        die(f"'{key}' must be a list of strings or a feature string")
    for tok in tokens:
        if any(c in tok for c in ("\0", "\n", "\r")):
            die(f"'{key}' contains invalid feature token: {tok!r}")
    return tokens


def resolve_platform(val: str) -> str:
    if "/" not in val and not val.endswith(".toml"):
        return val
    p = pathlib.Path(val)
    if p.is_absolute():
        if not p.exists():
            die(f"'platform' path not found: {p}")
        return str(p)
    for base in (cfg_path.parent, source_dir, workspace_root):
        cand = base / p
        if cand.exists():
            return str(cand.resolve())
    die(f"'platform' path not found: {val}")


def format_ruxconfig_val(val, key: str) -> str:
    if isinstance(val, bool):
        return json.dumps("true" if val else "false")
    if isinstance(val, int):
        return json.dumps(str(val))
    if isinstance(val, str):
        if "\0" in val or "\n" in val or "\r" in val:
            die(f"ruxconfig '{key}' contains invalid control character")
        return json.dumps(val)
    if isinstance(val, list):
        if key not in ("mmio-regions", "virtio-mmio-regions", "pci-ranges"):
            die(f"ruxconfig array key '{key}' is unsupported")
        pairs = []
        for item in val:
            if (
                not isinstance(item, list)
                or len(item) != 2
                or not all(isinstance(x, (str, int)) and not isinstance(x, bool) for x in item)
            ):
                die(f"ruxconfig '{key}' entries must be [base, size] pairs")
            pairs.append("[" + ", ".join(json.dumps(str(x)) for x in item) + "]")
        return "[" + ", ".join(pairs) + "]"
    die(f"unsupported TOML value type for ruxconfig '{key}': {type(val).__name__}")


try:
    with cfg_path.open("rb") as f:
        data = tomllib.load(f)
except tomllib.TOMLDecodeError as exc:
    die(f"invalid TOML syntax: {exc}")

if not isinstance(data, dict):
    die("root configuration must be a TOML table")

unknown_top = sorted(set(data.keys()) - TOP_KEYS)
if unknown_top:
    die(f"unknown top-level key(s): {', '.join(unknown_top)}")

instr_tbl = data.get("instrumentation", {})
if not isinstance(instr_tbl, dict):
    die("[instrumentation] must be a TOML table")
unknown_instr = sorted(set(instr_tbl.keys()) - INSTR_KEYS)
if unknown_instr:
    die(f"unknown [instrumentation] key(s): {', '.join(unknown_instr)}")

for k in INSTR_KEYS:
    if k in data and k in instr_tbl:
        die(f"'{k}' specified both at top level and under [instrumentation]")

arch_tbl_all = data.get("arch", {})
if isinstance(arch_tbl_all, str):
    target_arch_default = arch_tbl_all
    arch_tables = {}
elif isinstance(arch_tbl_all, dict):
    target_arch_default = "x86_64"
    unknown_arches = sorted(set(arch_tbl_all.keys()) - set(SUPPORTED_ARCHES))
    if unknown_arches:
        die(f"unsupported [arch.*] table(s): {', '.join(unknown_arches)}")
    arch_tables = arch_tbl_all
else:
    die("'arch' must be an architecture string or [arch.<name>] table(s)")

arch = arch_cli or target_arch_default
if arch not in SUPPORTED_ARCHES:
    die(f"RuxOS build supports ARCH=x86_64, riscv64, or aarch64 (got '{arch}')")

arch_cfg = arch_tables.get(arch, {})
if not isinstance(arch_cfg, dict):
    die(f"[arch.{arch}] must be a TOML table")
unknown_arch_keys = sorted(set(arch_cfg.keys()) - ARCH_TABLE_KEYS)
if unknown_arch_keys:
    die(f"unknown [arch.{arch}] key(s): {', '.join(unknown_arch_keys)}")

merged = {}
for k in SCALAR_BUILD_KEYS:
    if k in data:
        merged[k] = data[k]
for k in INSTR_KEYS:
    if k in data:
        merged[k] = data[k]
    elif k in instr_tbl:
        merged[k] = instr_tbl[k]

feat_list = parse_features(merged.get("features", []), "features") if "features" in merged else []
app_feat_list = (
    parse_features(merged.get("app_features", []), "app_features")
    if "app_features" in merged
    else []
)

for k, v in arch_cfg.items():
    if k == "features":
        feat_list.extend(parse_features(v, f"arch.{arch}.features"))
    elif k == "app_features":
        app_feat_list.extend(parse_features(v, f"arch.{arch}.app_features"))
    elif k != "ruxconfig":
        merged[k] = v

feat_list = list(dict.fromkeys(feat_list))
app_feat_list = list(dict.fromkeys(app_feat_list))

app = parse_str(merged.get("app", "apps/c/dl"), "app")
if not app:
    die("'app' cannot be empty")
mode = parse_str(merged.get("mode", "reldebug"), "mode")
if mode not in ("release", "debug", "reldebug"):
    die(f"'mode' must be 'release', 'debug', or 'reldebug' (got '{mode}')")

log = log_level_cli if log_level_cli else parse_str(merged.get("log", "warn"), "log")
if log not in ("off", "error", "warn", "info", "debug", "trace"):
    die(f"log level must be one of off/error/warn/info/debug/trace (got '{log}')")

smp_explicit = "smp" in merged
smp_raw = merged.get("smp", 1)
if isinstance(smp_raw, bool) or not isinstance(smp_raw, int) or smp_raw < 1:
    die("'smp' must be an integer >= 1")
smp = str(smp_raw)

musl = parse_flag(merged.get("musl", True), "musl")

bus = parse_str(merged["bus"], "bus") if "bus" in merged else ""
if bus and bus not in ("pci", "mmio"):
    die(f"'bus' must be 'pci' or 'mmio' (got '{bus}')")

platform = (
    resolve_platform(parse_str(merged["platform"], "platform"))
    if "platform" in merged
    else DEFAULT_PLATFORMS[arch]
)
if not platform:
    die("'platform' cannot be empty")

cross_compile = (
    parse_str(merged["cross_compile"], "cross_compile")
    if "cross_compile" in merged
    else ""
)
rust_toolchain = (
    parse_str(merged["rust_toolchain"], "rust_toolchain")
    if "rust_toolchain" in merged
    else ""
)

lto = parse_flag(merged.get("lto", False), "lto")
da_raw = merged.get("debug-assertions", merged.get("debug_assertions", None))
debug_assertions = str(parse_flag(da_raw, "debug-assertions")) if da_raw is not None else ""
oc_raw = merged.get("overflow-checks", merged.get("overflow_checks", None))
overflow_checks = str(parse_flag(oc_raw, "overflow-checks")) if oc_raw is not None else ""
kcov = parse_flag(merged.get("kcov", False), "kcov")
kasan = parse_flag(merged.get("kasan", False), "kasan")
kasan_selftest = parse_flag(merged.get("kasan_selftest", False), "kasan_selftest")

if kasan_selftest == 1 and kasan != 1:
    die("'kasan_selftest' requires 'kasan' to be enabled")
if lto == 1 and (kcov == 1 or kasan == 1):
    die("'lto' must be false when 'kcov' or 'kasan' is enabled")

DEFAULT_KASAN_OFFSETS = {
    "x86_64": "0xdfffff9070000000",
    "riscv64": "0xdfffffc8dfc00000",
}
kasan_mapping_offset = ""
if kasan == 1:
    if arch == "aarch64":
        die("KASAN is unsupported on aarch64 (set kasan = false in --config or under [arch.aarch64])")
    if "kasan_mapping_offset" in merged:
        kasan_mapping_offset = parse_str(merged["kasan_mapping_offset"], "kasan_mapping_offset")
    else:
        kasan_mapping_offset = DEFAULT_KASAN_OFFSETS[arch]
    if not kasan_mapping_offset.startswith("0x"):
        die(f"'kasan_mapping_offset' must be a hex string starting with 0x (got '{kasan_mapping_offset}')")

ruxconfig_merged: dict = {}
for label, src_tbl in (
    ("ruxconfig", data.get("ruxconfig")),
    (f"arch.{arch}.ruxconfig", arch_cfg.get("ruxconfig")),
):
    if src_tbl is None:
        continue
    if not isinstance(src_tbl, dict):
        die(f"[{label}] must be a TOML table")
    for rk, rv in src_tbl.items():
        if isinstance(rv, dict):
            die(f"[{label}] does not support nested subtable '{rk}'")
        ruxconfig_merged[rk] = rv

rux_writes = []
for k, val in ruxconfig_merged.items():
    if not k or any(c in k for c in ("\0", "\n", "\r", "=")):
        die(f"invalid ruxconfig key: {k!r}")
    if k in ("arch", "platform", "family"):
        die(f"set '{k}' via --arch/platform instead of [ruxconfig]")
    if k == "smp":
        if smp_explicit:
            die("cannot set both 'smp' and 'ruxconfig.smp'")
        if isinstance(val, bool) or not isinstance(val, int) or val < 1:
            die("ruxconfig.smp must be an integer >= 1")
        smp = str(val)
        continue
    rux_writes.append(f"{k}={format_ruxconfig_val(val, k)}")

fields = [
    arch,
    app,
    mode,
    log,
    smp,
    str(musl),
    bus,
    platform,
    cross_compile,
    rust_toolchain,
    str(lto),
    str(kcov),
    str(kasan),
    str(kasan_selftest),
    kasan_mapping_offset,
    " ".join(feat_list),
    " ".join(app_feat_list),
    debug_assertions,
    overflow_checks,
    *rux_writes,
]
sys.stdout.buffer.write("\0".join(fields).encode("utf-8") + b"\0")
PY
}

cfg_tmp=$(mktemp)
kasan_shim_dir=""
cleanup() {
    rm -f "${cfg_tmp:-}"
    if [[ -n "${kasan_shim_dir:-}" && -d "${kasan_shim_dir}" ]]; then
        rm -rf "${kasan_shim_dir}"
    fi
}
trap cleanup EXIT

parse_ruxos_config >"$cfg_tmp"
mapfile -d '' -t cfg_fields <"$cfg_tmp"
rm -f "$cfg_tmp"
cfg_tmp=""

arch=${cfg_fields[0]}
app=${cfg_fields[1]}
mode=${cfg_fields[2]}
log=${cfg_fields[3]}
smp=${cfg_fields[4]}
musl=${cfg_fields[5]}
bus=${cfg_fields[6]}
platform=${cfg_fields[7]}
cross_compile=${cfg_fields[8]}
rust_toolchain=${cfg_fields[9]}
lto=${cfg_fields[10]}
kcov=${cfg_fields[11]}
kasan=${cfg_fields[12]}
kasan_selftest=${cfg_fields[13]}
kasan_mapping_offset=${cfg_fields[14]}
features=${cfg_fields[15]}
app_features=${cfg_fields[16]}
debug_assertions=${cfg_fields[17]}
overflow_checks=${cfg_fields[18]}
ruxconfig_writes=("${cfg_fields[@]:19}")

if [[ "$app" == "apps/c/syz-loader" && ! -d "$source_dir/$app" ]]; then
    if [[ -d "$source_dir/apps/c/dl" ]]; then
        echo "note: $source_dir/$app not found; falling back to apps/c/dl for unpatched RuxOS tree" >&2
        app="apps/c/dl"
    fi
fi

if [[ ! -d "$source_dir/$app" ]]; then
    echo "error: application directory not found: $source_dir/$app" >&2
    exit 1
fi
app_name=${app##*/}

# Unpatched RuxOS mounts both blkfs and virtio-9p at '/', causing init_rootfs()
# to panic when both features are active simultaneously. Drop blkfs/fatfs when
# building an unpatched tree whose app or feature set already mounts virtio-9p.
has_virtio_9p=0
if [[ " $features " == *" virtio-9p "* ]] ||
    { [[ -f "$source_dir/$app/features.txt" ]] && grep -qw 'virtio-9p' "$source_dir/$app/features.txt"; }; then
    has_virtio_9p=1
fi
if [[ "$has_virtio_9p" == "1" && " $features " == *" blkfs "* ]] &&
    ! grep -q 'try_init_blkfs' "$source_dir/modules/ruxruntime/src/lib.rs" 2>/dev/null; then
    echo "note: unpatched RuxOS cannot co-mount blkfs and virtio-9p at '/'; omitting blkfs/fatfs from FEATURES" >&2
    filtered_feats=()
    for tok in $features; do
        if [[ "$tok" != "blkfs" && "$tok" != "fatfs" ]]; then
            filtered_feats+=("$tok")
        fi
    done
    features="${filtered_feats[*]:-}"
fi

if ! command -v cargo >/dev/null 2>&1 && [[ -x "${HOME:-/root}/.cargo/bin/cargo" ]]; then
    export PATH="${HOME:-/root}/.cargo/bin:${PATH}"
fi
if ! command -v rust-objcopy >/dev/null 2>&1 && [[ -x "${HOME:-/root}/.cargo/bin/rust-objcopy" ]]; then
    export PATH="${HOME:-/root}/.cargo/bin:${PATH}"
fi

cross=${cross_compile:-${arch}-linux-musl-}
if ! command -v "${cross}gcc" >/dev/null 2>&1; then
    for cand_dir in \
        "${MUSL_CROSS_DIR:-/opt/musl-cross}/${arch}-linux-musl-cross/bin" \
        "/opt/musl-cross/${arch}-linux-musl-cross/bin"; do
        if [[ -d "$cand_dir" ]]; then
            export PATH="$cand_dir:$PATH"
            break
        fi
    done
fi

for cmd in cargo rustc rust-objcopy sha256sum; do
    if ! command -v "$cmd" >/dev/null 2>&1; then
        echo "error: required tool not found: $cmd" >&2
        exit 1
    fi
done
if ! command -v "${cross}gcc" >/dev/null 2>&1; then
    echo "error: cross compiler not found: ${cross}gcc" >&2
    exit 1
fi

readelf_bin=""
if command -v "${cross}readelf" >/dev/null 2>&1; then
    readelf_bin="${cross}readelf"
elif command -v readelf >/dev/null 2>&1; then
    readelf_bin="readelf"
else
    echo "error: required tool not found: ${cross}readelf or readelf" >&2
    exit 1
fi

if [[ -n "$rust_toolchain" && -z "${RUSTUP_TOOLCHAIN:-}" ]] && command -v rustup >/dev/null 2>&1; then
    if rustup toolchain list | grep -q "^${rust_toolchain}"; then
        export RUSTUP_TOOLCHAIN="$rust_toolchain"
    else
        echo "note: configured rust_toolchain '$rust_toolchain' not found via rustup; using active rustc" >&2
    fi
fi

if [[ "$kasan" == "1" && ! -f "$source_dir/modules/ruxhal/src/kasan.rs" ]]; then
    echo "error: KASAN is enabled in $config_file, but $source_dir/modules/ruxhal/src/kasan.rs is missing." >&2
    echo "hint: apply the RuxOS KASAN patch or set kasan = false under [instrumentation] in $config_file." >&2
    exit 1
fi
if [[ "$kcov" == "1" && ! -f "$source_dir/modules/ruxtask/src/kcov.rs" && ! -f "$source_dir/modules/ruxfs/src/kcov.rs" ]]; then
    echo "error: KCOV is enabled in $config_file, but RuxOS KCOV runtime files are missing in $source_dir." >&2
    echo "hint: apply the RuxOS KCOV patch or set kcov = false under [instrumentation] in $config_file." >&2
    exit 1
fi

kcov_wrapper=""
if [[ "$kcov" == "1" ]]; then
    if [[ -n "${KCOV_RUSTC:-}" ]]; then
        kcov_wrapper="$KCOV_RUSTC"
    elif [[ -x "$source_dir/tools/kcov-rustc.sh" ]]; then
        kcov_wrapper="$source_dir/tools/kcov-rustc.sh"
    else
        echo "error: KCOV=1 requires KCOV_RUSTC to point to an executable KCOV rustc wrapper." >&2
        echo "hint: set KCOV_RUSTC=/path/to/kcov-rustc or set kcov = false in $config_file." >&2
        exit 1
    fi
    if [[ ! -x "$kcov_wrapper" ]]; then
        echo "error: KCOV_RUSTC is not executable: $kcov_wrapper" >&2
        exit 1
    fi
    if [[ -n "${RUSTC_WRAPPER:-}" || -n "${RUSTC_WORKSPACE_WRAPPER:-}" ]]; then
        echo "error: KCOV/KASAN require exclusive use of RUSTC_WRAPPER; unset RUSTC_WRAPPER/RUSTC_WORKSPACE_WRAPPER" >&2
        exit 1
    fi
elif [[ "$kasan" == "1" ]]; then
    if [[ -n "${RUSTC_WRAPPER:-}" || -n "${RUSTC_WORKSPACE_WRAPPER:-}" ]]; then
        echo "error: KASAN requires exclusive use of RUSTC_WRAPPER; unset RUSTC_WRAPPER/RUSTC_WORKSPACE_WRAPPER" >&2
        exit 1
    fi
    if [[ -n "${KCOV_RUSTC:-}" && -x "${KCOV_RUSTC}" ]]; then
        kcov_wrapper="$KCOV_RUSTC"
    else
        kasan_shim_dir=$(mktemp -d)
        kcov_wrapper="$kasan_shim_dir/ruxos-kasan-rustc.sh"
        cat >"$kcov_wrapper" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
rustc_bin="$1"
shift
crate_name=""
target_triple=""
args=("$@")
for ((i = 0; i < ${#args[@]}; i++)); do
    case "${args[$i]}" in
        --crate-name)
            if ((i + 1 < ${#args[@]})); then
                crate_name="${args[$((i + 1))]}"
            fi
            ;;
        --crate-name=*)
            crate_name="${args[$i]#--crate-name=}"
            ;;
        --target)
            if ((i + 1 < ${#args[@]})); then
                target_triple="${args[$((i + 1))]}"
            fi
            ;;
        --target=*)
            target_triple="${args[$i]#--target=}"
            ;;
    esac
done
extra_flags=()
case "$target_triple" in
    x86_64-unknown-none | riscv64gc-unknown-none-elf)
        case "$crate_name" in
            ruxruntime | ruxmm | ruxtask | ruxnet | ruxdriver | ruxfdtable | ruxfutex | axsync)
                if [[ "${RUXOS_KASAN:-0}" == "1" && -n "${RUXOS_KASAN_MAPPING_OFFSET:-}" ]]; then
                    extra_flags+=(
                        -Z sanitizer=kernel-address
                        -C "llvm-args=-asan-mapping-offset=${RUXOS_KASAN_MAPPING_OFFSET}"
                    )
                fi
                ;;
        esac
        ;;
esac
exec "$rustc_bin" "${args[@]}" "${extra_flags[@]}"
EOF
        chmod 0755 "$kcov_wrapper"
    fi
fi

is_git_repo=0
origin_dir=""
if git -C "$source_dir" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
    is_git_repo=1
    raw_origin=$(git -C "$source_dir" config --get remote.origin.url 2>/dev/null || true)
    if [[ -n "$raw_origin" && -d "$raw_origin" ]]; then
        origin_dir=$(realpath "$raw_origin")
    fi
fi

# Seed gitignored ulib/ruxmusl/musl-1.2.3 from a local checkout when present so
# shared local clones build offline without downloading musl from the internet.
if [[ "$musl" == "1" && ! -f "$source_dir/ulib/ruxmusl/musl-1.2.3/configure" ]]; then
    for musl_cand in \
        "${MUSL_SRC_DIR:-}" \
        "${origin_dir:+$origin_dir/ulib/ruxmusl/musl-1.2.3}" \
        "$WORKSPACE/kernel/ruxos/ulib/ruxmusl/musl-1.2.3"; do
        if [[ -n "$musl_cand" && -f "$musl_cand/configure" ]]; then
            cp -a "$musl_cand" "$source_dir/ulib/ruxmusl/musl-1.2.3"
            break
        fi
    done
fi

# Seed patches/opensbi on riscv64 from a local origin repo if not initialized yet.
if [[ "$arch" == "riscv64" && ! -f "$source_dir/patches/opensbi/Makefile" && -n "$origin_dir" ]]; then
    if [[ -d "$origin_dir/.git/modules/patches/opensbi" ]]; then
        git -C "$source_dir" \
            -c "submodule.patches/opensbi.url=$origin_dir/.git/modules/patches/opensbi" \
            -c protocol.file.allow=always \
            submodule update --init --recursive patches/opensbi >/dev/null 2>&1 || true
    elif [[ -f "$origin_dir/patches/opensbi/Makefile" ]]; then
        mkdir -p "$source_dir/patches"
        rm -rf "$source_dir/patches/opensbi"
        cp -a "$origin_dir/patches/opensbi" "$source_dir/patches/opensbi"
    fi
fi

out="$source_dir"
target_root="$source_dir/target"
mkdir -p "$target_root"

unset RUXOS_KASAN RUXOS_KASAN_MAPPING_OFFSET RUX_KASAN_SELFTEST
if [[ "$lto" == "0" || "$kcov" == "1" || "$kasan" == "1" ]]; then
    export CARGO_PROFILE_DEV_LTO=false
    export CARGO_PROFILE_RELEASE_LTO=false
    export CARGO_PROFILE_RELDEBUG_LTO=false
fi
if [[ "$debug_assertions" == "1" ]]; then
    export CARGO_PROFILE_RELEASE_DEBUG_ASSERTIONS=true
    export CARGO_PROFILE_RELDEBUG_DEBUG_ASSERTIONS=true
elif [[ "$debug_assertions" == "0" ]]; then
    export CARGO_PROFILE_RELEASE_DEBUG_ASSERTIONS=false
    export CARGO_PROFILE_RELDEBUG_DEBUG_ASSERTIONS=false
fi
if [[ "$overflow_checks" == "1" ]]; then
    export CARGO_PROFILE_RELEASE_OVERFLOW_CHECKS=true
    export CARGO_PROFILE_RELDEBUG_OVERFLOW_CHECKS=true
elif [[ "$overflow_checks" == "0" ]]; then
    export CARGO_PROFILE_RELEASE_OVERFLOW_CHECKS=false
    export CARGO_PROFILE_RELDEBUG_OVERFLOW_CHECKS=false
fi

if [[ -n "$JOBS_CLI" ]]; then
    export CARGO_BUILD_JOBS="$JOBS_CLI"
fi

if [[ -n "$kcov_wrapper" ]]; then
    export RUSTC_WRAPPER="$kcov_wrapper"
else
    unset RUSTC_WRAPPER
fi

if [[ "$kasan" == "1" ]]; then
    export RUXOS_KASAN=1
    export RUXOS_KASAN_MAPPING_OFFSET="$kasan_mapping_offset"
    features="${features:+$features }kasan"
    if [[ "$kasan_selftest" == "1" ]]; then
        export RUX_KASAN_SELFTEST=1
    fi
fi

musl_yn="n"
if [[ "$musl" == "1" ]]; then
    musl_yn="y"
fi

if [[ -z "$bus" ]]; then
    case "$arch" in
        riscv64 | aarch64)
            bus="mmio"
            ;;
        *)
            bus="pci"
            ;;
    esac
fi

if [[ -f "$platform" ]]; then
    base_plat_toml="$platform"
else
    base_plat_toml="$source_dir/platforms/${platform}.toml"
    if [[ ! -f "$base_plat_toml" ]]; then
        echo "error: RuxOS platform config not found: $base_plat_toml" >&2
        exit 1
    fi
fi

out_config="$target_root/.ruxconfig.toml"
plat_name=$(python3 - "$base_plat_toml" "$out_config" "${ruxconfig_writes[@]}" <<'PY'
import json
import pathlib
import sys
import tomllib

base_path = pathlib.Path(sys.argv[1])
out_path = pathlib.Path(sys.argv[2])
overrides = sys.argv[3:]

with base_path.open("rb") as f:
    tbl = tomllib.load(f)

if not overrides:
    out_path.write_bytes(base_path.read_bytes())
    print(tbl.get("platform", ""))
    sys.exit(0)

for item in overrides:
    k, raw = item.split("=", 1)
    tbl[k] = json.loads(raw)

lines = []
for k, v in tbl.items():
    key = k if k.replace("-", "").replace("_", "").isalnum() else json.dumps(k)
    if isinstance(v, str):
        lines.append(f"{key} = {json.dumps(v)}")
    elif isinstance(v, list):
        entries = ["[" + ", ".join(json.dumps(str(x)) for x in row) + "]" for row in v]
        lines.append(f"{key} = [{', '.join(entries)}]")
    else:
        lines.append(f"{key} = {json.dumps(str(v))}")
out_path.write_text("\n".join(lines) + "\n", encoding="utf-8")
print(tbl.get("platform", ""))
PY
)
if [[ -z "$plat_name" ]]; then
    case "$arch" in
        x86_64) plat_name="x86_64-qemu-q35" ;;
        riscv64) plat_name="riscv64-qemu-virt" ;;
        aarch64) plat_name="aarch64-qemu-virt" ;;
    esac
fi

# Prevent Cargo from mixing sanitizer/KCOV artifacts across builds when the tree
# does not support per-mode TARGET_DIR overrides.
supports_target_dir=0
if grep -q 'TARGET_DIR' "$source_dir/Makefile" 2>/dev/null; then
    supports_target_dir=1
fi

instr_stamp="$target_root/.ruxos-instr-mode"
instr_val="kcov=${kcov}:kasan=${kasan}:selftest=${kasan_selftest}:lto=${lto}:da=${debug_assertions}:oc=${overflow_checks}"
if [[ "$supports_target_dir" == "0" ]]; then
    if [[ -f "$instr_stamp" && "$(<"$instr_stamp")" != "$instr_val" ]]; then
        rm -rf "$target_root/x86_64-unknown-none" \
            "$target_root/riscv64gc-unknown-none-elf" \
            "$target_root/aarch64-unknown-none"
    fi
    printf '%s\n' "$instr_val" >"$instr_stamp"
fi

c_arch_stamp="$target_root/.ruxos-${app_name}-c-arch"
stamp_val="${arch}:${mode}:${musl_yn}"
if [[ "$(cat "$c_arch_stamp" 2>/dev/null || true)" != "$stamp_val" ]]; then
    rm -f "$source_dir/$app"/*.o "$source_dir/$app"/*.d
fi
printf '%s\n' "$stamp_val" >"$c_arch_stamp"

# Track pre-existing C object files in $app so untracked objects built for C
# apps can be cleaned after linking without leaving git status dirt.
declare -A preexisting_objs=()
for obj_path in "$source_dir/$app"/*.o "$source_dir/$app"/*.d; do
    if [[ -e "$obj_path" ]]; then
        preexisting_objs["$obj_path"]=1
    fi
done

make_out_dir="$target_root/ruxos-elf"
mkdir -p "$make_out_dir"

cmd=(make -C "$source_dir")
if [[ -n "$JOBS_CLI" ]]; then
    cmd+=("-j${JOBS_CLI}")
fi
cmd+=(
    ARCH="$arch"
    BUS="$bus"
    A="$app"
    MODE="$mode"
    LOG="$log"
    SMP="$smp"
    MUSL="$musl_yn"
    CROSS_COMPILE="$cross"
    OUT_DIR="$make_out_dir"
    FEATURES="$features"
)
if [[ "$supports_target_dir" == "1" ]]; then
    cargo_target_subdir="$target_root/build-${app_name}-${mode}-kcov${kcov}-kasan${kasan}-selftest${kasan_selftest}"
    cmd+=(TARGET_DIR="$cargo_target_subdir")
fi
if ((${#ruxconfig_writes[@]} > 0)) || [[ -f "$platform" ]]; then
    cmd+=(PLATFORM="$out_config" RUX_PLATFORM="$out_config")
else
    cmd+=(PLATFORM="$platform")
fi
if [[ -n "$app_features" ]]; then
    cmd+=(APP_FEATURES="$app_features")
fi

# Skip automatic git submodule network fetches unless riscv64 OpenSBI or lwip
# is uninitialized and actually required by this build.
skip_prebuild=0
if [[ "$is_git_repo" == "0" ]]; then
    skip_prebuild=1
elif [[ "$arch" != "riscv64" && " $features " != *" lwip "* ]]; then
    skip_prebuild=1
elif [[ "$arch" == "riscv64" && -f "$source_dir/patches/opensbi/Makefile" && " $features " != *" lwip "* ]]; then
    skip_prebuild=1
fi
if [[ "$skip_prebuild" == "1" ]]; then
    cmd+=(run_prebuild=)
fi

{
    date -u +%FT%TZ
    printf 'Workspace: '
    git -C "$WORKSPACE" rev-parse --short=12 HEAD 2>/dev/null || echo "unknown"
    if [[ -e "$WORKSPACE/syzkaller/.git" ]]; then
        printf 'syzkaller: '
        git -C "$WORKSPACE/syzkaller" rev-parse --short=12 HEAD 2>/dev/null || echo "unknown"
    fi
    if [[ "$is_git_repo" == "1" ]]; then
        printf 'RuxOS commit: '
        git -C "$source_dir" rev-parse --short=12 HEAD 2>/dev/null || echo "unknown"
    else
        printf 'RuxOS commit: non-git source (%s)\n' "$source_dir"
    fi
    printf 'Config: %s\n' "$config_file"
    sha256sum "$config_file"
    (cd "$source_dir" && rustc -vV && cargo -V) 2>/dev/null || true
    "${cross}gcc" --version | head -n1 || true
    printf 'Arch=%s App=%s Mode=%s Log=%s SMP=%s MUSL=%s BUS=%s Platform=%s\n' \
        "$arch" "$app" "$mode" "$log" "$smp" "$musl_yn" "$bus" "$plat_name"
    printf 'Features=%s AppFeatures=%s\n' "${features:-none}" "${app_features:-none}"
    printf 'LTO=%s (dev=%s release=%s reldebug=%s)\n' \
        "$lto" "${CARGO_PROFILE_DEV_LTO:-default}" "${CARGO_PROFILE_RELEASE_LTO:-default}" "${CARGO_PROFILE_RELDEBUG_LTO:-default}"
    printf 'RUSTC_WRAPPER: %s\n' "${RUSTC_WRAPPER:-none}"
    printf 'KCOV=%s KASAN=%s KASAN_SELFTEST=%s\n' "$kcov" "$kasan" "$kasan_selftest"
    if [[ "$kasan" == "1" ]]; then
        printf 'KASAN mapping offset: %s\n' "$kasan_mapping_offset"
    fi
    if ((${#ruxconfig_writes[@]} > 0)); then
        printf 'ruxconfig overrides: '
        printf '%q ' "${ruxconfig_writes[@]}"
        printf '\n'
    fi
    printf 'Command: '
    printf '%q ' "${cmd[@]}"
    printf '\n'
} >"$out/build-record.txt"

"${cmd[@]}" 2>&1 | tee "$out/build.log"

built_elf="$make_out_dir/${app_name}_${plat_name}.elf"
built_bin="$make_out_dir/${app_name}_${plat_name}.bin"
if [[ ! -f "$built_elf" || ! -f "$built_bin" ]]; then
    echo "error: build failed: expected kernel artifacts not found in $make_out_dir" >&2
    exit 1
fi

if [[ "$mode" != "release" ]]; then
    if ! sections=$("$readelf_bin" -SW "$built_elf") ||
        [[ "$sections" != *".symtab"* || "$sections" != *".debug_info"* ]]; then
        echo "error: kernel ELF must be unstripped with debug info (.symtab and .debug_info): $built_elf" >&2
        exit 1
    fi
fi
if [[ "$kcov" == "1" ]]; then
    if ! symbols=$("$readelf_bin" -sW "$built_elf") ||
        ! awk '$7 != "UND" && $8 == "__sanitizer_cov_trace_pc" { found = 1 } END { exit !found }' <<<"$symbols"; then
        echo "error: KCOV=1 requires a kernel ELF defining __sanitizer_cov_trace_pc: $built_elf" >&2
        exit 1
    fi
fi

cp -f "$built_elf" "$out/kernel.elf"
cp -f "$built_bin" "$out/kernel.bin"
ln -sfn kernel.elf "$out/vmlinux"

sha_inputs=(kernel.elf kernel.bin)
if [[ "$arch" == "riscv64" ]]; then
    opensbi_fw="$source_dir/patches/opensbi/build/platform/generic/firmware/fw_dynamic.bin"
    if [[ ! -f "$opensbi_fw" ]]; then
        echo "error: OpenSBI firmware not found after riscv64 build: $opensbi_fw" >&2
        exit 1
    fi
    cp -f "$opensbi_fw" "$out/opensbi.bin"
    sha_inputs+=(opensbi.bin)
fi

# Remove newly generated untracked C app object files so SOURCEDIR git status stays clean.
for obj_path in "$source_dir/$app"/*.o "$source_dir/$app"/*.d; do
    [[ -e "$obj_path" ]] || continue
    if [[ -z "${preexisting_objs[$obj_path]:-}" ]]; then
        if [[ "$is_git_repo" == "0" ]] ||
            ! git -C "$source_dir" ls-files --error-unmatch "$obj_path" >/dev/null 2>&1; then
            rm -f "$obj_path"
        fi
    fi
done

if [[ "$is_git_repo" == "1" ]]; then
    if git -C "$source_dir" rev-parse --verify HEAD >/dev/null 2>&1; then
        git -C "$source_dir" diff HEAD >"$out/kernel.diff"
    else
        git -C "$source_dir" diff >"$out/kernel.diff"
    fi
fi

(cd "$out" && sha256sum "${sha_inputs[@]}" >images.sha256)
echo "RuxOS kernel artifacts and build record saved in $out"
