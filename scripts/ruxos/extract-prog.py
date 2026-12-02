#!/usr/bin/env python3
"""Summarize RuxOS syzkaller crash logs and extract recent executing programs.

Many RuxOS crashes (such as KASAN use-after-free splats and SMP races) have no
minimized repro.prog file, leaving multi-megabyte log0..logN files filled with
ANSI color sequences and repetitive guest page-fault or unsupported-syscall
diagnostics interleaved with 'executing program <proc> (id=<id>):' blocks.

This script accepts either a crash log file (log0) or a crash directory
(crashes/<hash>), strips ANSI escapes and repetitive guest log spam, prints a
clean crash summary alongside the last N executed programs, and extracts a
chosen program (--last, --id, --proc) or the latest program per active proc
(--out-dir).
"""

from __future__ import annotations

import argparse
import dataclasses
import pathlib
import re
import sys

ANSI_CSI_RE = re.compile(r"\x1b\[[0-9;]*[A-Za-z]")

EXEC_HDR_RE = re.compile(
    r"^(?:(?P<ago>[0-9a-zA-Z.]+)\s+ago:\s+)?"
    r"(?:\[\d{4}/\d{2}/\d{2}\s+\d{2}:\d{2}:\d{2}\]\s+)?"
    r"executing program (?P<proc>\d+)(?:\s*\(id=(?P<id>\d+)\))?:\s*$"
)

AXLOG_LINE_RE = re.compile(
    r"^\[(?P<ts>\d+\.\d+)\s+(?:(?P<cpu_tid>\d+:\d+)\s+)?(?P<loc>[A-Za-z0-9_:]+:\d+)\]\s*(?P<body>.*)$"
)

CALL_NAME_RE = re.compile(r"^(?:r\d+\s*=\s*)?([A-Za-z0-9_$]+)\s*\(")

DURATION_TOKEN_RE = re.compile(r"(\d+(?:\.\d+)?)(ns|us|µs|ms|s|m|h)")

KASAN_CHUNKS = (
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


@dataclasses.dataclass
class ProgEntry:
    index: int
    log_name: str
    ago: str
    ago_seconds: float | None
    proc: int
    prog_id: int | None
    lines: list[str]
    calls: list[str]

    @property
    def text(self) -> str:
        return "\n".join(self.lines) + ("\n" if self.lines else "")


def parse_ago_seconds(ago: str) -> float | None:
    if not ago:
        return None
    total = 0.0
    matched = False
    unit_scale = {
        "ns": 1e-9,
        "us": 1e-6,
        "µs": 1e-6,
        "ms": 1e-3,
        "s": 1.0,
        "m": 60.0,
        "h": 3600.0,
    }
    for m in DURATION_TOKEN_RE.finditer(ago):
        matched = True
        total += float(m.group(1)) * unit_scale[m.group(2)]
    return total if matched else None


def strip_ansi(text: str) -> str:
    return ANSI_CSI_RE.sub("", text.replace("\r", ""))


def deinterleave_kasan(text: str) -> str:
    marker = "BUG: KASAN:"
    pos = text.find(marker)
    if pos < 0:
        return text

    window_end = min(len(text), pos + 1600)
    window = text[pos:window_end]

    # Check if already clean.
    clean_kasan_re = re.compile(
        r"^BUG: KASAN: (?:heap-buffer-overflow|heap-use-after-free|unallocated-memory-access|invalid-memory-access)\n"
        r"KASAN: (?:read|write)(?: of size \d+)? at 0x[0-9a-fA-F]+\n"
        r"KASAN: pc 0x[0-9a-fA-F]+(?: \([^\n]+\))?\n"
        r"KASAN: shadow 0x[0-9a-fA-F]+",
        flags=re.M,
    )
    if clean_kasan_re.search(window):
        return text

    spans: list[tuple[int, int]] = []
    cur = 0
    vals: list[re.Match[str]] = []
    for pat in KASAN_CHUNKS:
        m = pat.search(window, cur)
        if not m:
            return text
        vals.append(m)
        if m.start() != m.end():
            spans.append((m.start(), m.end()))
        cur = m.end()

    kind = vals[1].group(1)
    rw = vals[3].group(1)
    size_s = vals[5].group(1) if vals[4].group(0) else None
    addr = vals[7].group(1)
    pc = vals[9].group(1)
    pc_sym = vals[9].group(2) or ""
    shadow = vals[11].group(1)

    size_part = f" of size {size_s}" if size_s else ""
    sym_part = f" {pc_sym}" if pc_sym else ""
    rebuilt_kasan = (
        f"\nBUG: KASAN: {kind}\n"
        f"KASAN: {rw}{size_part} at {addr}\n"
        f"KASAN: pc {pc}{sym_part}\n"
        f"KASAN: shadow {shadow}\n"
    )

    last_end = spans[-1][1]
    leftover_parts: list[str] = []
    prev = 0
    for s, e in spans:
        leftover_parts.append(window[prev:s])
        prev = e
    leftover = "".join(leftover_parts)
    leftover = re.sub(r"\n{2,}", "\n", leftover)

    return text[:pos] + leftover + rebuilt_kasan + window[last_end:] + text[window_end:]


def parse_log_file(log_path: pathlib.Path) -> tuple[list[ProgEntry], list[str], int]:
    raw_text = log_path.read_text(encoding="utf-8", errors="replace")
    cleaned = deinterleave_kasan(strip_ansi(raw_text))

    console_marker = "kernel console output (not intermixed with test programs):"
    marker_idx = cleaned.find(console_marker)
    if marker_idx >= 0:
        prog_section = cleaned[:marker_idx]
        console_section = cleaned[marker_idx + len(console_marker) :]
    else:
        prog_section = cleaned
        console_section = cleaned

    entries: list[ProgEntry] = []
    cur_hdr: tuple[str, int, int | None] | None = None
    cur_lines: list[str] = []

    def flush_current() -> None:
        nonlocal cur_hdr, cur_lines
        if cur_hdr is None:
            return
        ago_s, proc_num, prog_id = cur_hdr
        trimmed = list(cur_lines)
        while trimmed and not trimmed[-1].strip():
            trimmed.pop()
        calls: list[str] = []
        for ln in trimmed:
            cm = CALL_NAME_RE.match(ln.strip())
            if cm:
                calls.append(cm.group(1))
        if trimmed:
            entries.append(
                ProgEntry(
                    index=len(entries),
                    log_name=log_path.name,
                    ago=ago_s,
                    ago_seconds=parse_ago_seconds(ago_s),
                    proc=proc_num,
                    prog_id=prog_id,
                    lines=trimmed,
                    calls=calls,
                )
            )
        cur_hdr = None
        cur_lines = []

    for line in prog_section.splitlines():
        hm = EXEC_HDR_RE.match(line.strip())
        if hm:
            flush_current()
            ago_s = hm.group("ago") or ""
            proc_num = int(hm.group("proc"))
            id_raw = hm.group("id")
            prog_id = int(id_raw) if id_raw is not None else None
            cur_hdr = (ago_s, proc_num, prog_id)
            continue

        if cur_hdr is not None:
            stripped = line.strip()
            if not stripped:
                flush_current()
                continue
            if AXLOG_LINE_RE.match(stripped) or stripped.startswith(
                ("BUG: KASAN:", "KASAN: ", "SYZFAIL:", "last executing test programs:")
            ):
                flush_current()
                continue
            cur_lines.append(line)

    flush_current()

    # Extract clean crash summary from console_section while counting suppressed spam lines.
    spam_count = 0
    crash_lines: list[str] = []
    in_trapframe = False
    in_panic = False

    spam_prefixes = (
        "Page Fault:",
        "Page Fault not match:",
        "vaddr=",
        "unsupported ",
        "unimplemented ",
        "[AxError::",
        "AlreadyExists ",
        "sys_",
    )

    for line in console_section.splitlines():
        s = line.strip()
        if not s or s == "last executing test programs:":
            continue
        if EXEC_HDR_RE.match(s) or CALL_NAME_RE.match(s):
            if marker_idx < 0:
                continue

        if in_trapframe:
            crash_lines.append(line)
            if s == "}":
                in_trapframe = False
            continue

        axm = AXLOG_LINE_RE.match(s)
        if axm:
            body = axm.group("body").strip()
            if "panicked at " in body:
                crash_lines.append(s)
                in_panic = True
                continue
            if body == "Shutting down...":
                if crash_lines:
                    crash_lines.append(s)
                in_panic = False
                continue
            if body.startswith(spam_prefixes):
                spam_count += 1
                continue
            spam_count += 1
            continue

        if s.startswith(("BUG: KASAN:", "KASAN: ", "SYZFAIL:", "Kernel #PF @", "#GP @", "Unhandled exception")):
            crash_lines.append(s)
            continue
        if s.startswith("TrapFrame {"):
            crash_lines.append(line)
            in_trapframe = True
            continue
        if in_panic:
            crash_lines.append(line)
            continue
        if re.match(r"^(?:call_num=|slot=|\(errno )", s):
            crash_lines.append(s)
            continue
        # Stray fragmented spam tail (e.g. '1mPage Fault: Access violation...')
        if "Page Fault: Access violation" in s:
            spam_count += 1
            continue

    return entries, crash_lines, spam_count


def log_sort_key(p: pathlib.Path) -> tuple[int, int, str]:
    m = re.fullmatch(r"log(\d+)", p.name)
    if m:
        return (0, int(m.group(1)), p.name)
    if p.name == "repro.log":
        return (1, 0, p.name)
    return (2, 0, p.name)


def resolve_logs(target: pathlib.Path, scan_all: bool) -> tuple[list[pathlib.Path], pathlib.Path | None]:
    if target.is_file():
        return [target], target.parent
    if not target.is_dir():
        raise FileNotFoundError(f"target path does not exist: {target}")

    cand_logs = sorted(
        [
            p
            for p in target.iterdir()
            if p.is_file() and (re.fullmatch(r"log\d+", p.name) or p.name == "repro.log")
        ],
        key=log_sort_key,
    )
    if not cand_logs and (target / "kernel.log").is_file():
        cand_logs = [target / "kernel.log"]
    if not cand_logs:
        raise FileNotFoundError(f"no log0..logN, repro.log, or kernel.log found in {target}")

    if scan_all:
        return cand_logs, target
    return [cand_logs[0]], target


def format_prog_output(entry: ProgEntry, with_header: bool) -> str:
    hdr_lines: list[str] = []
    if with_header:
        hdr_lines.append(
            "# {Threaded:false Repeat:true RepeatTimes:0 Procs:1 Sandbox:none "
            "CloseFDs:true UseTmpDir:true HandleSegv:true}"
        )
    meta_bits = [f"log={entry.log_name}", f"proc={entry.proc}"]
    if entry.prog_id is not None:
        meta_bits.append(f"id={entry.prog_id}")
    if entry.ago:
        meta_bits.append(f"ago={entry.ago}")
    hdr_lines.append("# source: " + " ".join(meta_bits))
    return "\n".join(hdr_lines) + "\n" + entry.text


def select_active_proc_entries(
    entries: list[ProgEntry], recent_window_sec: float, recent_tail: int, all_procs: bool
) -> list[ProgEntry]:
    latest_by_proc: dict[int, ProgEntry] = {}
    tail_cutoff = max(0, len(entries) - max(recent_tail, 8))
    for idx, ent in enumerate(entries):
        is_persistent_worker = ent.proc < 32
        is_recent_time = ent.ago_seconds is not None and ent.ago_seconds <= recent_window_sec
        is_recent_tail = idx >= tail_cutoff
        if all_procs or is_persistent_worker or is_recent_time or is_recent_tail:
            latest_by_proc[ent.proc] = ent
    return [latest_by_proc[p] for p in sorted(latest_by_proc)]


def build_arg_parser(default_target: pathlib.Path) -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description=(
            "Strip ANSI/guest log spam from RuxOS syzkaller crash logs, summarize the "
            "crash report alongside recent 'executing program' entries, and extract "
            "candidate .prog files."
        )
    )
    parser.add_argument(
        "target",
        nargs="?",
        help=f"Crash log file (log0) or crash directory (default: {default_target})",
    )
    parser.add_argument(
        "-f",
        "-l",
        "--file",
        "--log",
        dest="file_opt",
        help="Crash log file or crash directory (alternative to positional TARGET)",
    )
    parser.add_argument(
        "-n",
        "--count",
        type=int,
        default=8,
        help="Number of recent 'executing program' entries to display (default: 8)",
    )
    parser.add_argument(
        "--scan-all",
        action="store_true",
        help="Scan all log0..logN files when TARGET is a crash directory",
    )
    parser.add_argument(
        "--last",
        action="store_true",
        help="Select the final executed program before the crash",
    )
    parser.add_argument(
        "--id",
        dest="prog_id",
        type=int,
        help="Select the executed program matching (id=ID)",
    )
    parser.add_argument(
        "--proc",
        dest="proc_id",
        type=int,
        help="Select the latest executed program on proc P",
    )
    parser.add_argument(
        "-o",
        "--output",
        help="Write the selected program to FILE, or '-' for stdout",
    )
    parser.add_argument(
        "--out-dir",
        help="Dump the latest program per active proc into DIR",
    )
    parser.add_argument(
        "--all-procs",
        action="store_true",
        help="Include stale ephemeral proc IDs (>=32) when dumping with --out-dir",
    )
    parser.add_argument(
        "--with-header",
        action="store_true",
        help="Prepend a RuxOS '# {...}' option header to extracted .prog output",
    )
    parser.add_argument(
        "-q",
        "--quiet",
        action="store_true",
        help="Suppress summary output when extracting to -o or --out-dir",
    )
    return parser


def main() -> int:
    workspace = pathlib.Path(__file__).resolve().parents[2]
    default_log = workspace / "repro" / "kernel.log"
    default_target = default_log if default_log.exists() else (workspace / "repro")

    parser = build_arg_parser(default_target)
    args = parser.parse_args()

    if args.count < 0:
        print("error: --count must be >= 0", file=sys.stderr)
        return 1

    target_str = args.file_opt or args.target or str(default_target)
    target_path = pathlib.Path(target_str)

    try:
        logs_to_read, crash_dir = resolve_logs(target_path, args.scan_all)
    except FileNotFoundError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1

    all_logs_in_dir: list[pathlib.Path] = []
    if crash_dir and crash_dir.is_dir():
        all_logs_in_dir = sorted(
            [p for p in crash_dir.iterdir() if p.is_file() and re.fullmatch(r"log\d+", p.name)],
            key=log_sort_key,
        )

    entries: list[ProgEntry] = []
    crash_reports: list[tuple[str, list[str], int]] = []
    for lp in logs_to_read:
        ents, clines, spam_n = parse_log_file(lp)
        for e in ents:
            e.index = len(entries)
            entries.append(e)
        crash_reports.append((lp.name, clines, spam_n))

    # If user requested --id on a crash directory without --scan-all and log0 lacked it,
    # automatically search remaining log1..logN files in that directory.
    if (
        args.prog_id is not None
        and target_path.is_dir()
        and not args.scan_all
        and not any(e.prog_id == args.prog_id for e in entries)
    ):
        for extra_lp in all_logs_in_dir:
            if extra_lp in logs_to_read:
                continue
            ents, clines, spam_n = parse_log_file(extra_lp)
            if any(e.prog_id == args.prog_id for e in ents):
                for e in ents:
                    e.index = len(entries)
                    entries.append(e)
                crash_reports.append((extra_lp.name, clines, spam_n))
                break

    writing_prog_to_stdout = (
        args.output == "-"
        or (args.output is None and (args.last or args.prog_id is not None or args.proc_id is not None))
    )
    summary_stream = sys.stderr if args.output == "-" else sys.stdout

    if not args.quiet and args.output != "-":
        desc_text = ""
        if crash_dir and (crash_dir / "description").is_file():
            desc_text = (crash_dir / "description").read_text(encoding="utf-8", errors="replace").strip()

        if desc_text:
            print(f"Description: {desc_text}", file=summary_stream)
        if crash_dir and target_path.is_dir() and len(all_logs_in_dir) > 1 and not args.scan_all:
            print(
                f"Source: {logs_to_read[0]} ({len(all_logs_in_dir)} log* files in directory; pass --scan-all to scan all)",
                file=summary_stream,
            )
        else:
            joined_logs = ", ".join(str(p) for p in logs_to_read)
            print(f"Source: {joined_logs}", file=summary_stream)

        total_spam = sum(sp for _, _, sp in crash_reports)
        print(
            f"Executed programs parsed: {len(entries)} (suppressed guest log spam lines: {total_spam})",
            file=summary_stream,
        )

        # Print clean crash report summary (from first log or matching report0 if crash_lines empty).
        primary_log_name, primary_crash_lines, _ = crash_reports[0]
        if not primary_crash_lines and crash_dir:
            rep_match = re.fullmatch(r"log(\d+)", primary_log_name)
            cand_rep = crash_dir / (f"report{rep_match.group(1)}" if rep_match else "report0")
            if cand_rep.is_file():
                rep_clean = deinterleave_kasan(
                    strip_ansi(cand_rep.read_text(encoding="utf-8", errors="replace"))
                )
                primary_crash_lines = [
                    ln
                    for ln in rep_clean.splitlines()
                    if ln.strip() and "tail report" not in ln
                ]

        print("\n=== Crash Report Summary ===", file=summary_stream)
        if primary_crash_lines:
            for ln in primary_crash_lines[:30]:
                print(ln, file=summary_stream)
        else:
            print("(no panic / KASAN / SYZFAIL block found in log)", file=summary_stream)

        if args.count > 0 and not (
            writing_prog_to_stdout and args.output is None
        ):
            shown = entries[-args.count :]
            print(
                f"\n=== Last {len(shown)} Executing Programs ===",
                file=summary_stream,
            )
            for ent in shown:
                ago_disp = f"{ent.ago} ago" if ent.ago else "n/a"
                id_disp = f"id={ent.prog_id}" if ent.prog_id is not None else "id=?"
                calls_preview = ", ".join(ent.calls[:8])
                if len(ent.calls) > 8:
                    calls_preview += f", ... (+{len(ent.calls) - 8} more)"
                print(
                    f"[{ent.log_name}] {ago_disp:<18} proc={ent.proc:<4} {id_disp:<9} "
                    f"calls={len(ent.calls):<2} : {calls_preview}",
                    file=summary_stream,
                )

    # Handle single-program selection / extraction.
    want_extract = (
        args.output is not None
        or args.last
        or args.prog_id is not None
        or args.proc_id is not None
    )
    if want_extract:
        candidates = list(entries)
        if args.prog_id is not None:
            candidates = [e for e in candidates if e.prog_id == args.prog_id]
            if not candidates:
                print(f"error: no program with id={args.prog_id} found", file=sys.stderr)
                return 1
        if args.proc_id is not None:
            candidates = [e for e in candidates if e.proc == args.proc_id]
            if not candidates:
                print(f"error: no program on proc={args.proc_id} found", file=sys.stderr)
                return 1
        if not candidates:
            print("error: no 'executing program' entries found in log", file=sys.stderr)
            return 1

        chosen = candidates[-1]
        formatted = format_prog_output(chosen, args.with_header)
        if args.output is None or args.output == "-":
            if args.output is None and not args.quiet:
                print("\n=== Selected Program ===", file=sys.stdout)
            sys.stdout.write(formatted)
        else:
            out_file = pathlib.Path(args.output)
            out_file.parent.mkdir(parents=True, exist_ok=True)
            out_file.write_text(formatted, encoding="utf-8")
            if not args.quiet:
                id_note = f" id={chosen.prog_id}" if chosen.prog_id is not None else ""
                print(
                    f"\nwrote program (proc={chosen.proc}{id_note}) to {out_file}",
                    file=sys.stderr,
                )

    # Handle --out-dir per-active-proc extraction.
    if args.out_dir is not None:
        if not entries:
            print("error: no 'executing program' entries found to dump", file=sys.stderr)
            return 1
        out_dir = pathlib.Path(args.out_dir)
        out_dir.mkdir(parents=True, exist_ok=True)
        active_entries = select_active_proc_entries(
            entries,
            recent_window_sec=15.0,
            recent_tail=max(args.count, 8),
            all_procs=args.all_procs,
        )
        for ent in active_entries:
            id_suffix = f"-id{ent.prog_id}" if ent.prog_id is not None else ""
            fname = f"proc{ent.proc}{id_suffix}.prog"
            (out_dir / fname).write_text(
                format_prog_output(ent, args.with_header),
                encoding="utf-8",
            )
        if not args.quiet:
            print(
                f"dumped {len(active_entries)} active per-proc program(s) into {out_dir}",
                file=sys.stderr,
            )

    return 0


if __name__ == "__main__":
    sys.exit(main())
