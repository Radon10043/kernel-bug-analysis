#!/usr/bin/env python3

# Summarize NetBSD syzkaller crash logs or syz-repro logs and extract
# reproducing programs (.syz).
# Modeled after scripts/openbsd/extract-prog.py and scripts/ruxos/extract-prog.py.
#
# Supports two input formats:
# - syz-repro logs (e.g. out/repro/<hash>/log0/repro.log or out/repro/<hash>):
#   rescues minimized reproducing programs and their exact csource option headers.
# - raw crash logs (e.g. out/crashes/<hash>/log0 or out/crashes/<hash>):
#   summarizes the NetBSD panic / fatal fault / KASAN / KMSAN / UBSan / LOCKDEBUG
#   report and extracts recent 'executing program <proc>:' entries.
#
# usage:
#   scripts/netbsd/extract-prog.py .workdir/netbsd/out/repro/<hash>
#   scripts/netbsd/extract-prog.py .workdir/netbsd/out/repro/<hash> -o repro/repro.syz
#   scripts/netbsd/extract-prog.py .workdir/netbsd/out/crashes/<hash> --last 5
#   scripts/netbsd/extract-prog.py .workdir/netbsd/out/crashes/<hash>/log0 --proc 0 -o repro/repro.syz

from __future__ import annotations

import argparse
from dataclasses import dataclass
import pathlib
import re
import sys

ANSI_RE = re.compile(r"\x1b\[[0-9;?]*[A-Za-z]")

# syz-repro log patterns
REPRO_TEST_RE = re.compile(
    r"reproducing crash '(?P<target>.+)': testing program "
    r"\(duration=(?P<duration>[^,]+),\s*(?P<opts>\{.*\})\):\s*(?P<summary>.*)$"
)
REPRO_CRASHED_RE = re.compile(
    r"reproducing crash '(?P<target>.+)': (?:program crashed: (?P<title>.+)|repro crashed as (?P<as_title>.+))$"
)
REPRO_NOT_CRASHED_RE = re.compile(
    r"reproducing crash '(?P<target>.+)': program did not crash$"
)
REPRO_EXTRACT_C_RE = re.compile(
    r"reproducing crash '(?P<target>.+)': extracting C reproducer$"
)

# Fuzzing execution log patterns
EXEC_HDR_RE = re.compile(
    r"^(?:(?P<ts>\d{4}/\d{2}/\d{2}\s+\d{2}:\d{2}:\d{2}(?:\.\d+)?)\s+)?"
    r"(?:(?P<ago>[0-9a-zA-Z.]+)\s+ago:\s+)?"
    r"executing program (?P<proc>\d+)(?:\s*\(id=(?P<id>\d+)\))?:\s*$"
)
CALL_LINE_RE = re.compile(r"^(?:r\d+\s*=\s*)?[A-Za-z0-9_$]+\s*\(")

# Optional NetBSD kernel timestamp prefix: "[  12.3456789] "
TS_PREFIX = r"(?:\[\s*\d+\.\d+\]\s+)?"
CRASH_START_RE = re.compile(
    r"^" + TS_PREFIX + r"(?:"
    r"panic:\s|"
    r"fatal (?:page|protection|integer divide|breakpoint) fault in supervisor mode|"
    r"ASan:\s+Unauthorized Access|"
    r"MSan:\s+Uninitialized|"
    r"UBSan:\s+Undefined Behavior|"
    r"Stopped in pid\s|"
    r"cpu\d+:\s+Begin traceback"
    r")"
)
IGNORE_CRASH_RE = re.compile(r"event_init: unable to initialize|ddb\.onpanic:")


@dataclass
class ReproAttempt:
    log_path: pathlib.Path
    index: int
    target_title: str
    duration: str
    opts_raw: str
    lines: list[str]
    crashed: bool = False
    crashed_title: str = ""
    before_extract_c: bool = False

    def render_syz(self) -> str:
        hdr = f"# {self.opts_raw}\n" if self.opts_raw else ""
        return hdr + "\n".join(self.lines) + "\n"


@dataclass
class ExecEntry:
    log_path: pathlib.Path
    index: int
    proc: int
    prog_id: int | None
    timestamp: str
    lines: list[str]

    def render_syz(self) -> str:
        return "\n".join(self.lines) + "\n"


def clean_text(path: pathlib.Path) -> list[str]:
    raw = path.read_bytes().decode("utf-8", "replace")
    raw = raw.replace("\r\n", "\n").replace("\r", "")
    raw = ANSI_RE.sub("", raw)
    return raw.splitlines()


def parse_repro_log(path: pathlib.Path) -> list[ReproAttempt]:
    lines = clean_text(path)
    attempts: list[ReproAttempt] = []
    cur: ReproAttempt | None = None
    in_prog = False

    for line in lines:
        m_test = REPRO_TEST_RE.search(line)
        if m_test:
            in_prog = False
            cur = ReproAttempt(
                log_path=path,
                index=len(attempts),
                target_title=m_test.group("target"),
                duration=m_test.group("duration"),
                opts_raw=m_test.group("opts"),
                lines=[],
            )
            attempts.append(cur)
            continue

        if cur is not None and line.startswith("executing program "):
            in_prog = True
            cur.lines = []
            continue

        if in_prog and cur is not None:
            if line.startswith("#") or CALL_LINE_RE.match(line):
                cur.lines.append(line)
                continue
            in_prog = False

        if cur is not None:
            m_crash = REPRO_CRASHED_RE.search(line)
            if m_crash:
                cur.crashed = True
                cur.crashed_title = (m_crash.group("title") or m_crash.group("as_title") or "").strip()
                continue
            if REPRO_NOT_CRASHED_RE.search(line):
                cur.crashed = False
                continue
            if REPRO_EXTRACT_C_RE.search(line):
                for prev in reversed(attempts):
                    if prev.crashed and prev.lines:
                        prev.before_extract_c = True
                        break

    return [a for a in attempts if a.lines]


def parse_crash_log(path: pathlib.Path) -> tuple[list[ExecEntry], list[str]]:
    lines = clean_text(path)
    entries: list[ExecEntry] = []
    crash_lines: list[str] = []
    cur: ExecEntry | None = None
    in_crash = False

    for line in lines:
        m_hdr = EXEC_HDR_RE.match(line)
        if m_hdr and not in_crash:
            cur = ExecEntry(
                log_path=path,
                index=len(entries),
                proc=int(m_hdr.group("proc")),
                prog_id=int(m_hdr.group("id")) if m_hdr.group("id") else None,
                timestamp=m_hdr.group("ts") or m_hdr.group("ago") or "",
                lines=[],
            )
            entries.append(cur)
            continue

        if cur is not None and not in_crash:
            if CALL_LINE_RE.match(line) or line.startswith("#"):
                cur.lines.append(line)
                continue
            cur = None

        if not in_crash and CRASH_START_RE.match(line) and not IGNORE_CRASH_RE.search(line):
            in_crash = True

        if in_crash and len(crash_lines) < 40:
            crash_lines.append(line)

    return [e for e in entries if e.lines], crash_lines


def discover_inputs(target: pathlib.Path) -> tuple[str, list[pathlib.Path]]:
    if target.is_file():
        text_head = "\n".join(clean_text(target)[:80])
        if "reproducing crash '" in text_head or target.name == "repro.log":
            return "repro", [target]
        return "crash", [target]

    if not target.is_dir():
        raise FileNotFoundError(f"'{target}' does not exist")

    repro_logs = sorted(target.glob("log*/repro.log"))
    if repro_logs:
        return "repro", repro_logs
    if (target / "repro.log").is_file():
        return "repro", [target / "repro.log"]

    crash_logs = sorted(
        (p for p in target.iterdir() if p.is_file() and re.fullmatch(r"log\d+", p.name)),
        key=lambda p: int(p.name[3:]),
    )
    if crash_logs:
        return "crash", crash_logs

    raise RuntimeError(f"no repro.log or logN files found under '{target}'")


def choose_best_repro(attempts: list[ReproAttempt], exact_title: bool) -> ReproAttempt | None:
    crashed = [a for a in attempts if a.crashed]
    if not crashed:
        return None
    if exact_title:
        exact = [a for a in crashed if a.crashed_title == a.target_title]
        if exact:
            crashed = exact
    winners = [a for a in crashed if a.before_extract_c]
    pool = winners if winners else crashed
    return min(enumerate(pool), key=lambda item: (len(item[1].lines), -item[0]))[1]


def write_output(content: str, out_path: str) -> None:
    if out_path == "-":
        sys.stdout.write(content)
        return
    dst = pathlib.Path(out_path)
    dst.parent.mkdir(parents=True, exist_ok=True)
    dst.write_text(content, encoding="utf-8")
    print(f"wrote {dst} ({len(content.splitlines())} lines)", file=sys.stderr)


def handle_repro_mode(files: list[pathlib.Path], args: argparse.Namespace) -> int:
    all_attempts: list[ReproAttempt] = []
    for f in files:
        all_attempts.extend(parse_repro_log(f))

    crashed = [a for a in all_attempts if a.crashed]
    print(f"parsed {len(files)} repro.log file(s): {len(all_attempts)} tested program(s), {len(crashed)} crashing run(s)", file=sys.stderr)
    for a in crashed[-args.last:]:
        marker = " [pre-extractC minimized]" if a.before_extract_c else ""
        print(
            f"  - {a.log_path.parent.name}/{a.log_path.name} #{a.index}: "
            f"{len(a.lines)} calls -> '{a.crashed_title}' (target: '{a.target_title}'){marker}",
            file=sys.stderr,
        )

    best = choose_best_repro(all_attempts, exact_title=args.exact_title)
    if best is None:
        print("error: no crashing program found in repro.log", file=sys.stderr)
        return 1

    print(
        f"selected: {best.log_path.parent.name}/{best.log_path.name} #{best.index} "
        f"({len(best.lines)} calls, crashed as '{best.crashed_title}')",
        file=sys.stderr,
    )
    if args.output:
        write_output(best.render_syz(), args.output)
    else:
        sys.stdout.write(best.render_syz())
    return 0


def handle_crash_mode(files: list[pathlib.Path], args: argparse.Namespace) -> int:
    chosen_file = files[0]
    entries, crash_lines = parse_crash_log(chosen_file)
    print(f"parsed {chosen_file}: {len(entries)} executed program(s)", file=sys.stderr)
    if crash_lines:
        print("--- crash excerpt ---", file=sys.stderr)
        for cl in crash_lines[:20]:
            print("  " + cl, file=sys.stderr)
        print("---------------------", file=sys.stderr)

    filtered = entries
    if args.proc is not None:
        filtered = [e for e in filtered if e.proc == args.proc]
    if args.id is not None:
        filtered = [e for e in filtered if e.prog_id == args.id]

    if not filtered:
        print("error: no matching executed programs found", file=sys.stderr)
        return 1

    print(f"last {min(args.last, len(filtered))} matching program(s):", file=sys.stderr)
    for e in filtered[-args.last:]:
        id_str = f" id={e.prog_id}" if e.prog_id is not None else ""
        ts_str = f" [{e.timestamp}]" if e.timestamp else ""
        print(f"  - #{e.index} proc={e.proc}{id_str}{ts_str}: {len(e.lines)} calls", file=sys.stderr)

    if args.out_dir:
        out_dir = pathlib.Path(args.out_dir)
        out_dir.mkdir(parents=True, exist_ok=True)
        latest_by_proc: dict[int, ExecEntry] = {}
        for e in filtered:
            latest_by_proc[e.proc] = e
        for proc_id, entry in sorted(latest_by_proc.items()):
            p = out_dir / f"proc{proc_id}.syz"
            p.write_text(entry.render_syz(), encoding="utf-8")
            print(f"wrote {p} ({len(entry.lines)} calls)", file=sys.stderr)
        return 0

    selected = filtered[args.index] if args.index is not None else filtered[-1]
    if args.output:
        write_output(selected.render_syz(), args.output)
    else:
        sys.stdout.write(selected.render_syz())
    return 0


def main() -> int:
    p = argparse.ArgumentParser(
        description="extract reproducing .syz programs from NetBSD syz-repro or crash logs"
    )
    p.add_argument("input", help="path to repro.log, crashes/<hash>/logN, out/repro/<hash>, or out/crashes/<hash>")
    p.add_argument("-o", "--output", help="write selected .syz program to FILE (default: stdout)")
    p.add_argument("--out-dir", help="for raw crash logs, write the latest program per proc into DIR/procN.syz")
    p.add_argument("--last", type=int, default=5, help="number of recent candidates to summarize on stderr (default: 5)")
    p.add_argument("--proc", type=int, help="filter raw crash log programs by proc ID")
    p.add_argument("--id", type=int, help="filter raw crash log programs by program ID")
    p.add_argument("--index", type=int, help="select specific entry index from filtered raw crash log programs")
    p.add_argument("--exact-title", action="store_true",
                   help="for repro.log inputs, prefer runs whose crash title exactly matched the target title")
    args = p.parse_args()

    mode, files = discover_inputs(pathlib.Path(args.input))
    if mode == "repro":
        return handle_repro_mode(files, args)
    return handle_crash_mode(files, args)


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (FileNotFoundError, RuntimeError) as exc:
        sys.exit(f"error: {exc}")
