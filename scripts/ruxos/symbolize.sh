#!/usr/bin/env bash

# Parse and symbolize a RuxOS serial console or syzkaller crash log:
# - Strips CRs and ANSI CSI escape sequences
# - De-interleaves SMP guest log lines injected mid-line inside BUG: KASAN: blocks
# - Runs syz-symbolize and demangles both Rust v0 and legacy (_$LT$..$GT$) symbols
# - Annotates inlined DWARF frames on Kernel #PF, TrapFrame rip, and KASAN pc
# - Emits canonical syzkaller TITLE: lines matching description / csum.csv

set -euo pipefail

WORKSPACE=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)

ARCH="${RUXOS_ARCH:-${ARCH:-x86_64}}"
LOG="${LOG:-$WORKSPACE/repro/kernel.log}"
KERNEL_DIR="${RUXOS_SRC:-$WORKSPACE/kernel/ruxos}"
KERNEL_SRC=""
OUTPUT="${OUTPUT:-$WORKSPACE/repro/report}"
OUTDIR=""
SYZKALLER_DIR="${SYZKALLER_DIR:-$WORKSPACE/syzkaller}"

print_help() {
    cat <<EOF
usage: $0 [options]

options:
  -l, --log FILE                  Input RuxOS serial or crash log (default: $LOG)
  -k, --kernel-dir, --kernel DIR  RuxOS build directory or ELF path containing vmlinux/kernel.elf
                                  (default: $KERNEL_DIR)
  -s, --sourcedir, --kernel-src   RuxOS source directory (default: same as --kernel-dir)
  -o, --output FILE               Symbolized report output file, or '-' for stdout (default: $OUTPUT)
      --outdir DIR                Optional directory for syz-symbolize per-crash artifacts
      --arch ARCH                 Target architecture: x86_64, riscv64, or aarch64 (default: $ARCH)
      --syzkaller DIR             Syzkaller checkout directory (default: $SYZKALLER_DIR)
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
        -l | --log)
            need_arg "$@"
            LOG="$2"
            shift 2
            ;;
        -k | --kernel-dir | --kernel)
            need_arg "$@"
            KERNEL_DIR="$2"
            shift 2
            ;;
        -s | --sourcedir | --kernel-src)
            need_arg "$@"
            KERNEL_SRC="$2"
            shift 2
            ;;
        -o | --output)
            need_arg "$@"
            OUTPUT="$2"
            shift 2
            ;;
        --outdir)
            need_arg "$@"
            OUTDIR="$2"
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
    x86_64 | amd64) syz_arch="amd64" ;;
    riscv64) syz_arch="riscv64" ;;
    aarch64 | arm64) syz_arch="arm64" ;;
    *)
        echo "error: unsupported --arch '$ARCH' (expected x86_64, riscv64, or aarch64)" >&2
        exit 1
        ;;
esac

if [[ ! -f "$LOG" ]]; then
    echo "error: kernel log '$LOG' does not exist." >&2
    exit 1
fi

explicit_elf=""
if [[ -f "$KERNEL_DIR" ]]; then
    explicit_elf=$(realpath "$KERNEL_DIR")
    KERNEL_DIR=$(dirname "$explicit_elf")
elif [[ -d "$KERNEL_DIR" ]]; then
    KERNEL_DIR=$(realpath "$KERNEL_DIR")
else
    echo "error: kernel path '$KERNEL_DIR' does not exist." >&2
    exit 1
fi

if [[ -n "$KERNEL_SRC" ]]; then
    if [[ ! -d "$KERNEL_SRC" ]]; then
        echo "error: kernel source directory '$KERNEL_SRC' does not exist." >&2
        exit 1
    fi
    KERNEL_SRC=$(realpath "$KERNEL_SRC")
else
    KERNEL_SRC="$KERNEL_DIR"
fi

resolve_syz_symbolize() {
    local host_goarch="amd64"
    case "$(uname -m)" in
        x86_64) host_goarch="amd64" ;;
        aarch64 | arm64) host_goarch="arm64" ;;
        riscv64) host_goarch="riscv64" ;;
    esac

    local cand
    for cand in \
        "$SYZKALLER_DIR/bin/syz-symbolize" \
        "$SYZKALLER_DIR/bin/linux_${host_goarch}/syz-symbolize"; do
        if [[ -x "$cand" ]]; then
            printf '%s\n' "$cand"
            return 0
        fi
    done

    if [[ -f "$SYZKALLER_DIR/tools/syz-symbolize/symbolize.go" ]] && command -v go >/dev/null 2>&1; then
        local cache_dir="${XDG_CACHE_HOME:-${TMPDIR:-/tmp}/.cache}/syz-tools-ruxos"
        mkdir -p "$cache_dir"
        local rev_key
        rev_key=$(
            {
                printf '%s\n' "$SYZKALLER_DIR"
                git -C "$SYZKALLER_DIR" rev-parse HEAD 2>/dev/null || true
                git -C "$SYZKALLER_DIR" status --porcelain -- pkg tools/syz-symbolize 2>/dev/null || true
            } | sha256sum | awk '{print substr($1, 1, 16)}'
        )
        local cached_bin="$cache_dir/syz-symbolize-${rev_key}"
        if [[ -x "$cached_bin" ]]; then
            printf '%s\n' "$cached_bin"
            return 0
        fi
        local tmp_bin
        tmp_bin=$(mktemp "${cache_dir}/.syz-symbolize.XXXXXX")
        echo "[symbolize] building cached syz-symbolize in $cache_dir ..." >&2
        if (cd "$SYZKALLER_DIR" && go build -mod=readonly -o "$tmp_bin" ./tools/syz-symbolize); then
            chmod 0755 "$tmp_bin"
            mv -f "$tmp_bin" "$cached_bin"
            printf '%s\n' "$cached_bin"
            return 0
        fi
        rm -f "$tmp_bin"
    fi

    if [[ -x "$WORKSPACE/syzkaller/bin/syz-symbolize" ]]; then
        printf '%s\n' "$WORKSPACE/syzkaller/bin/syz-symbolize"
        return 0
    fi
    return 1
}

if ! syz_symbolize_bin=$(resolve_syz_symbolize); then
    echo "error: syz-symbolize not found in '$SYZKALLER_DIR/bin' (build with 'make syzutils-ruxos')" >&2
    exit 1
fi

tmp_dir=$(mktemp -d "${TMPDIR:-/tmp}/ruxos-symbolize.XXXXXX")
cleanup() {
    rm -rf "$tmp_dir"
}
trap cleanup EXIT

kernel_obj_dir="$KERNEL_DIR"
vmlinux_elf=""
if [[ -n "$explicit_elf" ]]; then
    vmlinux_elf="$explicit_elf"
    mkdir -p "$tmp_dir/obj"
    ln -s "$vmlinux_elf" "$tmp_dir/obj/vmlinux"
    kernel_obj_dir="$tmp_dir/obj"
elif [[ -f "$KERNEL_DIR/vmlinux" ]]; then
    vmlinux_elf=$(realpath "$KERNEL_DIR/vmlinux")
elif [[ -f "$KERNEL_DIR/kernel.elf" ]]; then
    vmlinux_elf="$KERNEL_DIR/kernel.elf"
    mkdir -p "$tmp_dir/obj"
    ln -s "$vmlinux_elf" "$tmp_dir/obj/vmlinux"
    kernel_obj_dir="$tmp_dir/obj"
else
    echo "error: neither vmlinux nor kernel.elf found in '$KERNEL_DIR'" >&2
    exit 1
fi

clean_log="$tmp_dir/kernel.clean.log"

# Pre-clean input log: strip CRs, strip ANSI CSI escape codes, and de-interleave
# SMP guest [timestamp cpu:tid ...] log lines injected mid-line inside BUG: KASAN: blocks.
python3 - "$LOG" "$clean_log" <<'PY'
import pathlib
import re
import sys

in_path = pathlib.Path(sys.argv[1])
out_path = pathlib.Path(sys.argv[2])

raw = in_path.read_text(encoding="utf-8", errors="replace").replace("\r", "")
ansi_re = re.compile(r"\x1b\[[0-9;]*[A-Za-z]")
text = ansi_re.sub("", raw)

kasan_chunks = (
    re.compile(r"BUG: KASAN: "),
    re.compile(
        r"(heap-buffer-overflow|heap-use-after-free|unallocated-memory-access|invalid-memory-access)"
    ),
    re.compile(r"\n?KASAN: "),
    re.compile(r"(read|write)"),
    re.compile(r"(?: of size )?"),
    re.compile(r"(\d+)?"),
    re.compile(r" at "),
    re.compile(r"(0x[0-9a-fA-F]{16})"),
    re.compile(r"\n?KASAN: pc "),
    re.compile(r"(0x[0-9a-fA-F]{16})(?:\s*(\([^)\n]+\)))?"),
    re.compile(r"\n?KASAN: shadow "),
    re.compile(r"(0x[0-9a-fA-F]{16})"),
)

clean_kasan_re = re.compile(
    r"^BUG: KASAN: (?:heap-buffer-overflow|heap-use-after-free|unallocated-memory-access|invalid-memory-access)\n"
    r"KASAN: (?:read|write)(?: of size \d+)? at 0x[0-9a-fA-F]+\n"
    r"KASAN: pc 0x[0-9a-fA-F]+(?: \([^\n]+\))?\n"
    r"KASAN: shadow 0x[0-9a-fA-F]+",
    flags=re.M,
)

marker = "BUG: KASAN:"
pos = text.find(marker)
if pos >= 0:
    window_end = min(len(text), pos + 1600)
    window = text[pos:window_end]
    if not clean_kasan_re.search(window):
        spans: list[tuple[int, int]] = []
        vals: list[re.Match[str]] = []
        cur = 0
        ok = True
        for pat in kasan_chunks:
            m = pat.search(window, cur)
            if not m:
                ok = False
                break
            vals.append(m)
            if m.start() != m.end():
                spans.append((m.start(), m.end()))
            cur = m.end()
        if ok:
            kind = vals[1].group(1)
            rw = vals[3].group(1)
            size_s = vals[5].group(1) if vals[4].group(0) else None
            addr = vals[7].group(1)
            pc = vals[9].group(1)
            pc_sym = vals[9].group(2) or ""
            shadow = vals[11].group(1)
            size_part = f" of size {size_s}" if size_s else ""
            sym_part = f" {pc_sym}" if pc_sym else ""
            rebuilt = (
                f"\nBUG: KASAN: {kind}\n"
                f"KASAN: {rw}{size_part} at {addr}\n"
                f"KASAN: pc {pc}{sym_part}\n"
                f"KASAN: shadow {shadow}\n"
            )
            last_end = spans[-1][1]
            # Rejoin any trailing half of a split guest line before rebuilt so
            # KASAN: shadow is followed cleanly by subsequent complete lines.
            rem_tail = window[last_end:]
            shut_idx = rem_tail.find("[")
            if shut_idx > 0 and not rem_tail[:shut_idx].lstrip().startswith(("KASAN:", "BUG:")):
                extra_frag = rem_tail[:shut_idx]
                last_end += shut_idx
            else:
                extra_frag = ""
            leftover = []
            prev = 0
            for s, e in spans:
                leftover.append(window[prev:s])
                prev = e
            leftover.append(extra_frag)
            left_s = re.sub(r"\n{2,}", "\n", "".join(leftover))
            text = text[:pos] + left_s + rebuilt + window[last_end:] + text[window_end:]

out_path.write_text(text, encoding="utf-8")
PY

symb_args=(
    "-os=linux"
    "-arch=${syz_arch}"
    "-kernel_obj=${kernel_obj_dir}"
    "-kernel_src=${KERNEL_SRC}"
)
if [[ -n "$OUTDIR" ]]; then
    mkdir -p "$OUTDIR"
    symb_args+=("-outdir=${OUTDIR}")
fi

raw_out="$tmp_dir/symbolize.raw"
"$syz_symbolize_bin" "${symb_args[@]}" "$clean_log" >"$raw_out" 2>/dev/null || cp "$clean_log" "$raw_out"

final_out="$tmp_dir/report.final"
python3 - "$clean_log" "$raw_out" "$final_out" "$vmlinux_elf" "$KERNEL_SRC" <<'PY'
import pathlib
import re
import shutil
import subprocess
import sys

clean_log_path = pathlib.Path(sys.argv[1])
raw_out_path = pathlib.Path(sys.argv[2])
output_path = pathlib.Path(sys.argv[3])
vmlinux_elf = sys.argv[4]
kernel_src = sys.argv[5].rstrip("/") + "/"

log_text = clean_log_path.read_text(encoding="utf-8", errors="replace")
raw_text = raw_out_path.read_text(encoding="utf-8", errors="replace").replace("\r", "")
ansi_frag_re = re.compile(r"\x1b\[[0-9;]*[A-Za-z]")
raw_text = ansi_frag_re.sub("", raw_text)


def demangle_rust_legacy(sym: str) -> str:
    s = sym.strip()
    s = re.sub(r"::h[0-9a-fA-F]{16}$", "", s)
    if "$LT$" not in s and "$u" not in s and "$C$" not in s and ".." not in s:
        return s
    s = re.sub(r"(^|[:<,(\[&* ])_\$LT\$", r"\1<", s)
    replacements = (
        ("$SP$", "@"),
        ("$BP$", "*"),
        ("$RF$", "&"),
        ("$LT$", "<"),
        ("$GT$", ">"),
        ("$LP$", "("),
        ("$RP$", ")"),
        ("$C$", ","),
    )
    for token, val in replacements:
        s = s.replace(token, val)
    s = re.sub(
        r"\$u([0-9a-fA-F]{2,6})\$",
        lambda m: chr(int(m.group(1), 16)),
        s,
    )
    s = re.sub(r"(?<!\.)\.\.(?!\.)", "::", s)
    return s


def shorten_dwarf_loc(loc: str) -> str:
    s = re.sub(r"\s*\(discriminator\s+\d+\)\s*$", "", loc.strip())
    if s.startswith(kernel_src):
        return s[len(kernel_src) :]
    m = re.search(r"/(crates|modules|api|ulib|apps)/(.+)$", s)
    if m:
        return f"{m.group(1)}/{m.group(2)}"
    m = re.search(r"/rustlib/src/rust/(library/.+)$", s)
    if m:
        return m.group(1)
    m = re.search(r"/\.cargo/registry/src/[^/]+/(.+)$", s)
    if m:
        return m.group(1)
    return s


addr_cache: dict[str, list[tuple[str, str]]] = {}


def addr2line_frames(pc_hex: str) -> list[tuple[str, str]]:
    key = pc_hex.lower()
    if key in addr_cache:
        return addr_cache[key]
    tool = shutil.which("llvm-addr2line") or shutil.which("addr2line")
    if not tool or not vmlinux_elf:
        addr_cache[key] = []
        return []
    try:
        out = subprocess.check_output(
            [tool, "-f", "-i", "-C", "-e", vmlinux_elf, pc_hex],
            text=True,
            stderr=subprocess.DEVNULL,
        ).strip()
    except Exception:
        addr_cache[key] = []
        return []

    raw_lines = [ln.strip() for ln in out.splitlines() if ln.strip()]
    frames: list[tuple[str, str]] = []
    for i in range(0, len(raw_lines) - 1, 2):
        fn_raw, loc_raw = raw_lines[i], raw_lines[i + 1]
        if fn_raw == "??" or loc_raw.startswith("??"):
            continue
        fn = demangle_rust_legacy(fn_raw)
        loc = shorten_dwarf_loc(loc_raw)
        if fn.startswith(("ruxhal::kasan::", "__asan_")):
            continue
        frames.append((fn, loc))
    addr_cache[key] = frames
    return frames


def format_inline_chain(frames: list[tuple[str, str]]) -> str:
    if not frames:
        return ""
    head = f"{frames[0][0]} at {frames[0][1]}"
    if len(frames) == 1:
        return head
    inlined = "; ".join(f"inlined in {fn} at {loc}" for fn, loc in frames[1:])
    return f"{head}; {inlined}"


def normalize_panic_reason(reason: str) -> str:
    s = re.sub(r"\b0x[0-9a-fA-F]{6,}\b", "ADDR", reason)
    s = re.sub(r"\b[0-9]+\b", "NUM", s)
    return s


def annotate_report_body(body: str) -> str:
    # Annotate KASAN: pc 0x... (plus multi-line inlined caller frames if present).
    def repl_kasan_pc(m: re.Match[str]) -> str:
        pc = m.group(1)
        existing = m.group(2)
        frames = addr2line_frames(pc)
        if not frames:
            if existing:
                return f"KASAN: pc {pc} ({demangle_rust_legacy(existing[1:-1])})"
            return m.group(0)
        head = f"KASAN: pc {pc} ({frames[0][0]} at {frames[0][1]})"
        if len(frames) == 1:
            return head
        extra = "\n".join(f"  [inline] {fn} at {loc}" for fn, loc in frames[1:])
        return f"{head}\n{extra}"

    body = re.sub(
        r"^KASAN: pc (0x[0-9a-fA-F]+)(?: (\([^\n]+\)))?[ \t]*$",
        repl_kasan_pc,
        body,
        flags=re.M,
    )

    # Annotate Kernel #PF / #GP / Unhandled exception @ 0x...
    def repl_trap_hdr(m: re.Match[str]) -> str:
        prefix, pc = m.group(1), m.group(2)
        frames = addr2line_frames(pc)
        if not frames:
            return m.group(0)
        return f"{prefix}{pc} ({format_inline_chain(frames)})"

    body = re.sub(
        r"((?:Kernel #PF|#GP|Unhandled exception [^\n@]+) @ )(0x[0-9a-fA-F]+)(?! \()",
        repl_trap_hdr,
        body,
    )

    # Annotate TrapFrame { ... rip: 0x..., ... } (or sepc / elr on riscv64 / aarch64).
    def repl_tf_pc(m: re.Match[str]) -> str:
        indent, reg, pc, comma = m.group(1), m.group(2), m.group(3), m.group(4)
        frames = addr2line_frames(pc)
        if not frames:
            return m.group(0)
        first = f"{indent}{reg}: {pc}{comma} // {frames[0][0]} at {frames[0][1]}"
        if len(frames) == 1:
            return first
        pad = " " * len(f"{indent}{reg}: {pc}{comma} ")
        rest = "\n".join(f"{pad}// inlined in {fn} at {loc}" for fn, loc in frames[1:])
        return f"{first}\n{rest}"

    body = re.sub(
        r"^([ \t]+)(rip|sepc|elr):\s*(0x[0-9a-fA-F]+)(,?)[ \t]*$",
        repl_tf_pc,
        body,
        flags=re.M,
    )
    return body


# Check whether syz-symbolize already emitted an uncorrupted, complete TITLE: header.
existing_title = ""
tm = re.search(r"^TITLE:\s*(.+)$", raw_text, flags=re.M)
is_corrupted = bool(re.search(r"^CORRUPTED:\s*true\b", raw_text, flags=re.M))
has_ruxos_kasan_pc = bool(re.search(r"^KASAN: pc 0x[0-9a-fA-F]+", log_text, flags=re.M))
if tm and not is_corrupted:
    cand = demangle_rust_legacy(tm.group(1).strip())
    corrupted_markers = (
        "ADDR.ADDR",
        "[37m",
        "[31m",
        "[32m",
        "[33m",
        "Page Fault: Access violation",
    )
    incomplete_kasan = has_ruxos_kasan_pc and cand.startswith("KASAN:") and " in " not in cand
    if cand and not incomplete_kasan and not any(tok in cand for tok in corrupted_markers):
        existing_title = cand

kasan_re = re.compile(
    r"^BUG: KASAN: (heap-buffer-overflow|heap-use-after-free|unallocated-memory-access|invalid-memory-access)\n"
    r"KASAN: (read|write)(?: of size \d+)? at 0x[0-9a-fA-F]+\n"
    r"KASAN: pc (0x[0-9a-fA-F]+)(?: \(([^\n)]+)\))?",
    flags=re.M,
)
panic_re1 = re.compile(r"panicked at '([^']+)',\s*([^\n:]+):(\d+)")
panic_re2 = re.compile(r"panicked at ([^\n:]+):(\d+)(?::\d+)?:\n[ \t]*([^\n]+)")
syzfail_re = re.compile(r"^SYZFAIL:\s*([^\n]+)", flags=re.M)

title = existing_title
report_body = ""

if existing_title:
    # Strip the existing TITLE: line so we emit a single clean header + annotated body.
    stripped_raw = re.sub(r"^TITLE:\s*.+\n*", "", raw_text, count=1, flags=re.M)
    report_body = annotate_report_body(stripped_raw)
else:
    km = kasan_re.search(log_text)
    pm1 = panic_re1.search(log_text)
    pm2 = panic_re2.search(log_text)
    sfm = syzfail_re.search(log_text)

    if km:
        kind, rw, pc, inline_sym = (
            km.group(1),
            km.group(2).capitalize(),
            km.group(3),
            km.group(4) or "",
        )
        frames = addr2line_frames(pc)
        if frames:
            fn_part = frames[0][0]
        elif inline_sym:
            fn_part = demangle_rust_legacy(inline_sym.split(" at ", 1)[0])
        else:
            fn_part = pc
        prefix_map = {
            "heap-use-after-free": f"KASAN: use-after-free {rw}",
            "heap-buffer-overflow": f"KASAN: slab-out-of-bounds {rw}",
            "unallocated-memory-access": f"KASAN: wild-memory-access {rw}",
        }
        prefix = prefix_map.get(
            kind,
            "KASAN: out-of-bounds Write" if rw == "Write" else "KASAN: invalid-access Read",
        )
        title = f"{prefix} in {fn_part}" if (frames or inline_sym) else f"{prefix} at {pc}"
        line_start = log_text.rfind("\n", 0, km.start()) + 1
        report_body = annotate_report_body(log_text[line_start: km.end() + 400])
    elif pm1 or pm2:
        if pm1:
            m = pm1
            reason_raw, file_path, _line_no = m.group(1), m.group(2), m.group(3)
        else:
            m = pm2
            file_path, _line_no, reason_raw = m.group(1), m.group(2), m.group(3)
        reason_clean = normalize_panic_reason(reason_raw.strip())
        parts = [p for p in file_path.strip().split("/") if p]
        if len(parts) > 3:
            parts = parts[-3:]
        short_path = "/".join(parts)
        title = f"panic: {reason_clean} at {short_path}:LINE"
        line_start = log_text.rfind("\n", 0, m.start()) + 1
        report_body = annotate_report_body(log_text[line_start:])
    elif sfm:
        title = f"SYZFAIL: {sfm.group(1).strip()}"
        line_start = log_text.rfind("\n", 0, sfm.start()) + 1
        report_body = log_text[line_start:]
    else:
        report_body = annotate_report_body(raw_text)

if title:
    final_text = f"TITLE: {title}\n\n{report_body.strip()}\n"
else:
    final_text = f"{report_body.rstrip()}\n" if report_body.strip() else raw_text

output_path.write_text(final_text, encoding="utf-8")
PY

if [[ "$OUTPUT" == "-" ]]; then
    cat "$final_out"
else
    mkdir -p "$(dirname "$OUTPUT")"
    cp "$final_out" "$OUTPUT"
    echo "[symbolize] wrote symbolized report to $OUTPUT" >&2
fi
