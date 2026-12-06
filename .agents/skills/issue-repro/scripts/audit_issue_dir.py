#!/usr/bin/env python3

import argparse
from collections import Counter
from dataclasses import dataclass, field
import hashlib
import os
import pathlib
import re
import subprocess
import sys
import tomllib

KNOWN_OSES = (
    "arceos",
    "ruxos",
    "asterinas",
    "redoxos",
    "blueos",
    "linux",
    "android",
    "freebsd",
    "openbsd",
    "netbsd",
    "fuchsia",
)
OS_ALIASES = {"redox": "redoxos"}

TOML_OSES = {"arceos", "ruxos", "asterinas", "redoxos", "blueos"}
KCONFIG_BSD_OSES = {"linux", "android", "freebsd", "openbsd", "netbsd"}
GN_OSES = {"fuchsia"}

UNAMBIGUOUS_CONFIG_TO_OS = {
    "arceos.toml": "arceos",
    "ruxos.toml": "ruxos",
    "asterinas.toml": "asterinas",
    "redoxos.toml": "redoxos",
    "redox.toml": "redoxos",
    "blueos.toml": "blueos",
    "linux.config": "linux",
    "android.config": "android",
    "freebsd.config": "freebsd",
    "openbsd.config": "openbsd",
    "netbsd.config": "netbsd",
    "fuchsia.gn": "fuchsia",
    "args.gn": "fuchsia",
}

HASH_DIR_RE = re.compile(r"^[0-9a-f]{40}$")
DIFF_BLOCK_RE = re.compile(r"```diff[ \t]*\n(.*?)```", re.DOTALL)
TMP_TOKEN_RE = re.compile(r"(/tmp/[A-Za-z0-9_.$@{}/-]+)")
ISSUE_FILE_REF_RE = re.compile(
    r"""(?:\$\{?ISSUE_DIR\}?|\$\(dirname\s+["']?\$0["']?\))/([A-Za-z0-9_.-]+)"""
)
INTERLEAVED_DESC_RE = re.compile(
    r"(\[NUM\]|Early exit:|Disconnect received|SYZFAIL:)"
)
NON_REPRO_DOC_RE = re.compile(
    r"(/dev/loop|LoopDevice|NotEnoughResources|kasan|kcsan|kmsan|ubsan|"
    r"lockdep|PROVE_LOCKING|WITNESS|INVARIANTS|LOCKDEBUG|DIAGNOSTIC|SELinux|"
    r"kcov|syz-executor|syz_runner|syz-loader|rpc_sock|PID 1|syzkallerStage2|"
    r"harness-only|fuzzing[- ]patch|non-reproducible|unreachable|"
    r"does not trigger|cannot trigger|无法触发|不可达|未触发|未发生 Panic)",
    re.IGNORECASE,
)
ALREADY_FIXED_DOC_RE = re.compile(
    r"(already[- ]fixed|fixed upstream|fixed in commit|"
    r"fixed on\b[^\n]{0,80}\bbranch|resolved upstream|resolved in commit|"
    r"已在上游修复|已在\S*分支修复|已修复)",
    re.IGNORECASE,
)
SCOPED_KILL_MARKERS = (
    "hostfwd=",
    "guestfwd=",
    "SOCK",
    "PORT",
    "CID",
    "ROOTFS",
    "WORKER",
    "ISSUE_DIR",
    "INSTANCE",
    "ADB_SERIAL",
)


@dataclass
class IssueAuditResult:
    issue_dir: pathlib.Path
    issue_hash: str
    os_name: str
    description: str = ""
    title_status: str = "unknown"
    report_title: str = ""
    diff_notes: list[str] = field(default_factory=list)
    errors: list[str] = field(default_factory=list)
    warnings: list[str] = field(default_factory=list)

    @property
    def ok(self) -> bool:
        return not self.errors


def normalize_os_name(raw_os: str) -> str:
    cleaned = raw_os.strip().lower()
    return OS_ALIASES.get(cleaned, cleaned)


def expected_config_names(os_name: str) -> tuple[str, ...]:
    norm = normalize_os_name(os_name)
    if norm == "redoxos":
        return ("redoxos.toml", "redox.toml")
    if norm in TOML_OSES:
        return (f"{norm}.toml",)
    if norm in KCONFIG_BSD_OSES:
        return (f"{norm}.config", ".config")
    if norm in GN_OSES:
        return ("args.gn", "fuchsia.gn")
    return (
        f"{norm}.toml",
        f"{norm}.config",
        ".config",
        f"{norm}.gn",
        "args.gn",
    )


def validate_config_syntax(path: pathlib.Path) -> str | None:
    try:
        raw_text = path.read_text(encoding="utf-8")
    except (OSError, UnicodeDecodeError) as exc:
        return f"unable to read UTF-8 build config '{path.name}': {exc}"

    if not raw_text.strip():
        return f"build config '{path.name}' contains only whitespace"

    if path.suffix.lower() == ".toml":
        try:
            tomllib.loads(raw_text)
        except tomllib.TOMLDecodeError as exc:
            return f"invalid TOML syntax in {path.name}: {exc}"
    return None


def find_issue_config(
    issue_dir: pathlib.Path, os_name: str | None
) -> pathlib.Path | None:
    if os_name:
        for fname in expected_config_names(os_name):
            cand = issue_dir / fname
            if cand.is_file():
                return cand
        return None

    for fname in UNAMBIGUOUS_CONFIG_TO_OS:
        cand = issue_dir / fname
        if cand.is_file():
            return cand

    generic: list[pathlib.Path] = []
    for pattern in ("*.toml", "*.config", "*.gn"):
        for entry in sorted(issue_dir.glob(pattern)):
            if entry.is_file() and entry.name.lower() != "cargo.toml":
                generic.append(entry)
    if len(generic) == 1:
        return generic[0]

    dot_config = issue_dir / ".config"
    if dot_config.is_file():
        return dot_config
    return None


def detect_workspace_root() -> pathlib.Path:
    cwd = pathlib.Path.cwd().resolve()
    if (cwd / "AGENTS.md").is_file() or (cwd / ".agents").is_dir():
        return cwd
    for anc in pathlib.Path(__file__).resolve().parents:
        if (anc / "AGENTS.md").is_file() or (anc / ".agents").is_dir():
            return anc
    return cwd


def sha256_file(path: pathlib.Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as handle:
        for chunk in iter(lambda: handle.read(65536), b""):
            digest.update(chunk)
    return digest.hexdigest()


def is_single_issue_dir(path: pathlib.Path, os_name: str | None = None) -> bool:
    if not path.is_dir():
        return False
    if HASH_DIR_RE.fullmatch(path.name):
        return True
    return (path / "description").is_file() and find_issue_config(path, os_name) is not None


def infer_os_from_path(path: pathlib.Path) -> str | None:
    parts = path.parts
    for idx, part in enumerate(parts):
        if part == ".workdir" and idx + 1 < len(parts):
            nxt = parts[idx + 1]
            if nxt.endswith("-issues") and len(nxt) > len("-issues"):
                return normalize_os_name(nxt[: -len("-issues")])
            if nxt not in ("issue-analysis", "out") and not nxt.startswith("."):
                cand_name = normalize_os_name(nxt)
                if cand_name in KNOWN_OSES or (
                    idx + 2 < len(parts) and parts[idx + 2] in ("issue-analysis", "out")
                ):
                    return cand_name
        if part.endswith("-issues") and len(part) > len("-issues"):
            prefix = normalize_os_name(part[: -len("-issues")])
            if prefix in KNOWN_OSES:
                return prefix
    return None


def infer_os_name(
    explicit_os: str | None,
    raw_paths: list[str],
    issue_dirs: list[pathlib.Path],
) -> str | None:
    if explicit_os:
        return normalize_os_name(explicit_os)

    for raw in raw_paths:
        guessed = infer_os_from_path(pathlib.Path(raw).resolve())
        if guessed:
            return guessed

    for issue_dir in issue_dirs:
        guessed = infer_os_from_path(issue_dir)
        if guessed:
            return guessed
        cfg_file = find_issue_config(issue_dir, None)
        if cfg_file is not None:
            mapped = UNAMBIGUOUS_CONFIG_TO_OS.get(cfg_file.name)
            if mapped:
                return mapped
            if cfg_file.name != ".config" and cfg_file.stem:
                return normalize_os_name(cfg_file.stem)

    return None


def default_issue_roots(
    workspace: pathlib.Path, os_name: str | None
) -> list[pathlib.Path]:
    workdir = workspace / ".workdir"
    if os_name:
        norm = normalize_os_name(os_name)
        roots = [
            workdir / norm / "issue-analysis",
            workdir / f"{norm}-issues",
        ]
        if norm == "redoxos":
            roots.append(workdir / "redox" / "issue-analysis")
        return roots

    if not workdir.is_dir():
        return []

    populated: list[pathlib.Path] = []
    for child in sorted(workdir.iterdir()):
        if not child.is_dir():
            continue
        ia = child / "issue-analysis"
        if ia.is_dir() and any(
            sub.is_dir() and HASH_DIR_RE.fullmatch(sub.name) for sub in ia.iterdir()
        ):
            populated.append(ia)
        elif child.name.endswith("-issues") and any(
            sub.is_dir() and HASH_DIR_RE.fullmatch(sub.name) for sub in child.iterdir()
        ):
            populated.append(child)
    return populated


def resolve_issue_dirs(
    raw_paths: list[str], workspace: pathlib.Path, os_name: str | None
) -> tuple[list[pathlib.Path], list[str]]:
    errors: list[str] = []
    targets: list[pathlib.Path] = []

    if not raw_paths:
        candidates = default_issue_roots(workspace, os_name)
        chosen = next((cand for cand in candidates if cand.is_dir()), None)
        if chosen is None:
            hint = f" for --os {os_name}" if os_name else ""
            return [], [
                f"no default issue root found{hint} under {workspace / '.workdir'}"
            ]
        raw_paths = [str(chosen)]

    seen: set[pathlib.Path] = set()
    for raw in raw_paths:
        cand = pathlib.Path(raw)
        if not cand.exists():
            m = re.search(r"([A-Za-z0-9_-]+)-issues/?$", raw)
            if m:
                moved_os = normalize_os_name(m.group(1))
                alt = workspace / ".workdir" / moved_os / "issue-analysis"
                if alt.is_dir():
                    print(
                        f"note: '{cand}' moved to '{alt}'; auditing '{alt}'",
                        file=sys.stderr,
                    )
                    cand = alt
                else:
                    errors.append(f"path does not exist: {cand}")
                    continue
            else:
                errors.append(f"path does not exist: {cand}")
                continue

        resolved = cand.resolve()
        if is_single_issue_dir(resolved, os_name):
            if resolved not in seen:
                seen.add(resolved)
                targets.append(resolved)
            continue

        if not resolved.is_dir():
            errors.append(f"path is not a directory: {cand}")
            continue

        subdirs = sorted(
            entry
            for entry in resolved.iterdir()
            if entry.is_dir() and HASH_DIR_RE.fullmatch(entry.name)
        )
        if not subdirs:
            errors.append(f"no hash subdirectories found under: {cand}")
            continue

        for sub in subdirs:
            if sub not in seen:
                seen.add(sub)
                targets.append(sub)

    return targets, errors


def is_git_repo(path: pathlib.Path) -> bool:
    return path.is_dir() and (path / ".git").exists()


def is_clean_git_repo(path: pathlib.Path) -> bool:
    if not is_git_repo(path):
        return False
    proc = subprocess.run(
        ["git", "-C", str(path), "status", "--porcelain", "--untracked-files=no"],
        capture_output=True,
        text=True,
        check=False,
    )
    return proc.returncode == 0 and proc.stdout.strip() == ""


def infer_local_root_for_issues(
    issue_dirs: list[pathlib.Path], workspace: pathlib.Path
) -> pathlib.Path | None:
    if not issue_dirs:
        return workspace
    if all(idir.is_relative_to(workspace) for idir in issue_dirs):
        return workspace
    first = issue_dirs[0]
    parts = first.parts
    for idx, part in enumerate(parts):
        if part == ".workdir" and idx > 0:
            return pathlib.Path(*parts[:idx])
    return None


def resolve_canonical_config(
    explicit_cfg: str | None,
    workspace: pathlib.Path,
    os_name: str,
    issue_dirs: list[pathlib.Path],
) -> tuple[str | None, str, list[str]]:
    env_cfg = os.environ.get("ISSUE_REPRO_CANONICAL_CONFIG") or os.environ.get(
        "ISSUE_REPRO_CANONICAL_TOML"
    )
    chosen_str = explicit_cfg or env_cfg
    if chosen_str:
        chosen = pathlib.Path(chosen_str)
        if not chosen.is_file():
            return None, "", [f"canonical build config not found: {chosen}"]
        syn_err = validate_config_syntax(chosen)
        if syn_err:
            return None, "", [f"invalid canonical build config '{chosen}': {syn_err}"]
        return sha256_file(chosen), str(chosen), []

    local_root = infer_local_root_for_issues(issue_dirs, workspace)
    if local_root is not None:
        os_dirs = [os_name, "redox"] if os_name == "redoxos" else [os_name]
        for dir_name in os_dirs:
            for fname in expected_config_names(os_name):
                cand = local_root / "config" / dir_name / fname
                if cand.is_file():
                    syn_err = validate_config_syntax(cand)
                    if syn_err:
                        return None, "", [
                            f"invalid canonical build config '{cand}': {syn_err}"
                        ]
                    return sha256_file(cand), str(cand), []

    batch_digests: list[str] = []
    for issue_dir in issue_dirs:
        cpath = find_issue_config(issue_dir, os_name)
        if cpath is not None and cpath.stat().st_size > 0:
            batch_digests.append(sha256_file(cpath))

    if not batch_digests:
        return None, "batch-consensus (none present)", []

    counts = Counter(batch_digests)
    canonical_sha = max(counts.items(), key=lambda kv: kv[1])[0]
    return canonical_sha, "batch-consensus across issue directories", []


def resolve_kernel_dir(
    explicit_kernel_dir: str | None,
    workspace: pathlib.Path,
    os_name: str,
) -> tuple[pathlib.Path | None, list[str]]:
    env_dir = os.environ.get("ISSUE_REPRO_KERNEL_DIR")
    chosen_str = explicit_kernel_dir or env_dir
    if chosen_str:
        chosen = pathlib.Path(chosen_str)
        if not is_git_repo(chosen):
            return None, [f"{os_name} git repository not found: {chosen}"]
        return chosen.resolve(), []

    if os_name == "redoxos":
        dir_names = ["redoxos", "redox"]
    elif os_name == "android":
        dir_names = ["android", "linux"]
    else:
        dir_names = [os_name]

    for dname in dir_names:
        direct = workspace / "kernel" / dname
        if is_git_repo(direct):
            return direct.resolve(), []
        if direct.is_dir():
            clean_children = [
                sub for sub in sorted(direct.iterdir()) if is_clean_git_repo(sub)
            ]
            if clean_children:
                return clean_children[-1].resolve(), []
            any_children = [sub for sub in sorted(direct.iterdir()) if is_git_repo(sub)]
            if any_children:
                return any_children[-1].resolve(), []

    sibling_kernel_root = workspace.parent / "kernel"
    for dname in dir_names:
        sib = sibling_kernel_root / dname
        if is_clean_git_repo(sib):
            return sib.resolve(), []
        if sib.is_dir():
            clean_children = [
                sub for sub in sorted(sib.iterdir()) if is_clean_git_repo(sub)
            ]
            if clean_children:
                return clean_children[-1].resolve(), []

    return None, [
        f"clean {os_name} git repository not found under {workspace / 'kernel' / os_name} "
        f"(pass --kernel-dir DIR or --no-check-diff)"
    ]


def parse_cargo_git_checkouts(
    kernel_dir: pathlib.Path | None, cargo_checkouts_dir: pathlib.Path
) -> list[tuple[str, str, pathlib.Path]]:
    if kernel_dir is None:
        return []
    lock_path = kernel_dir / "Cargo.lock"
    if not lock_path.is_file() or not cargo_checkouts_dir.is_dir():
        return []

    text = lock_path.read_text(encoding="utf-8", errors="replace")
    pkg_re = re.compile(
        r'\[\[package\]\]\s*name\s*=\s*"([^"]+)"\s*version\s*=\s*"[^"]+"\s*'
        r'source\s*=\s*"git\+[^"#]+(?:\?[^"#]+)?#([0-9a-f]{7,40})"',
        re.MULTILINE,
    )
    resolved: list[tuple[str, str, pathlib.Path]] = []
    seen_dirs: set[pathlib.Path] = set()
    for match in pkg_re.finditer(text):
        pkg_name = match.group(1)
        commit_sha = match.group(2)
        short_sha = commit_sha[:7]
        pattern = f"{pkg_name}-*/{short_sha}*"
        for checkout in sorted(cargo_checkouts_dir.glob(pattern)):
            if checkout.is_dir() and checkout not in seen_dirs:
                seen_dirs.add(checkout)
                resolved.append((pkg_name, short_sha, checkout))
    return resolved


def audit_repro_sh(issue_dir: pathlib.Path, result: IssueAuditResult) -> None:
    repro_sh = issue_dir / "repro.sh"
    if not repro_sh.is_file():
        return

    text = repro_sh.read_text(encoding="utf-8", errors="replace")
    lines = text.splitlines()

    created_tmp_patterns: list[str] = []
    generated_issue_files: set[str] = {"kernel.log", "report"}

    for raw_line in lines:
        stripped = raw_line.strip()
        if not stripped or stripped.startswith("#"):
            continue

        if re.search(
            r"\b(pkill\s+(-[A-Za-z0-9]+\s+)*qemu|killall\b|ffx\s+emu\s+stop\s+--all\b)",
            stripped,
        ):
            if not any(marker in stripped for marker in SCOPED_KILL_MARKERS):
                result.errors.append(
                    "repro.sh invokes unscoped global emulator kill instead of worker-scoped PID or port/instance selector"
                )

        for gen_match in re.finditer(
            r"gen_[A-Za-z0-9_.-]+\.py[\"']?\s+[\"']?(?:\$\{?ISSUE_DIR\}?/)?([A-Za-z0-9_.-]+)",
            stripped,
        ):
            generated_issue_files.add(gen_match.group(1))

        for cc_out in re.finditer(
            r"-o\s+[\"']?(?:\$\{?ISSUE_DIR\}?/)([A-Za-z0-9_.-]+)",
            stripped,
        ):
            generated_issue_files.add(cc_out.group(1))

        if any(
            marker in stripped
            for marker in (
                "mktemp",
                "cp ",
                "cp -",
                "mcopy",
                "mkfs",
                "truncate",
                "qemu-img",
                " -o /tmp/",
                ' -o "/tmp/',
                "> /tmp/",
                '>"/tmp/',
            )
        ):
            for tok in TMP_TOKEN_RE.findall(stripped):
                created_tmp_patterns.append(tok)
        assign_match = re.match(
            r"^[A-Za-z_][A-Za-z0-9_]*=[\"']?(/tmp/[^\"'\s]+)", stripped
        )
        if assign_match:
            created_tmp_patterns.append(assign_match.group(1))

    for raw_line in lines:
        stripped = raw_line.strip()
        if not stripped or stripped.startswith("#"):
            continue

        for flag_match in re.finditer(
            r"(?:--scratch-ext2|--scratch-exfat|--rootfs|-i|--image|-f|--file|-kernel_path|-initramfs_path)\s+[\"']?(/tmp/[^\"'\s]+)",
            stripped,
        ):
            bad_arg = flag_match.group(1)
            if bad_arg not in created_tmp_patterns:
                result.errors.append(
                    f"repro.sh passes dangling /tmp input artifact: {bad_arg}"
                )

        for tok_match in TMP_TOKEN_RE.finditer(stripped):
            tok = tok_match.group(1)
            prefix = stripped[: tok_match.start()]
            if prefix.endswith(":"):
                continue
            if any(
                guest_op in stripped
                for guest_op in (
                    f"mkdir -p {tok}",
                    f"mount -t ext2 /dev/vdb {tok}",
                    f"mount -t exfat /dev/nvme0n1 {tok}",
                    f"chmod +x {tok}",
                )
            ):
                continue
            if tok in created_tmp_patterns or "rm -f" in stripped or "rm -rf" in stripped:
                continue
            if tok.endswith(
                (
                    ".img",
                    ".c",
                    ".cc",
                    ".rs",
                    ".syz",
                    ".prog",
                    ".py",
                    ".raw",
                    ".qcow2",
                    ".zbi",
                    ".elf",
                    ".bin",
                )
            ):
                stem_name = pathlib.Path(tok).name
                if not (issue_dir / stem_name).exists():
                    result.errors.append(
                        f"repro.sh references /tmp artifact missing from issue dir: {tok}"
                    )

        for ref_match in ISSUE_FILE_REF_RE.finditer(stripped):
            fname = ref_match.group(1)
            if fname in generated_issue_files:
                continue
            if not (issue_dir / fname).exists():
                result.errors.append(
                    f"repro.sh references missing issue-dir file: {fname}"
                )


def extract_diff_target_paths(diff_text: str) -> list[str]:
    targets: list[str] = []
    for line in diff_text.splitlines():
        if line.startswith("+++ b/"):
            rel = line[len("+++ b/") :].strip()
            if rel and rel != "/dev/null":
                targets.append(rel)
    return targets


def check_no_unsafe_in_kernel_diff(diff_text: str, result: IssueAuditResult) -> None:
    current_path = ""
    for line in diff_text.splitlines():
        if line.startswith("+++ b/"):
            current_path = line[len("+++ b/") :].strip()
            continue
        if line.startswith("+") and not line.startswith("+++"):
            if current_path.startswith("kernel/"):
                code_only = line[1:].split("//", maxsplit=1)[0]
                if re.search(r"\bunsafe\b", code_only):
                    result.errors.append(
                        f"README.md diff introduces unsafe in kernel/ ({current_path})"
                    )
                    return


def run_linux_checkpatch(
    kernel_dir: pathlib.Path,
    diff_text: str,
    strict_checkpatch: bool,
    result: IssueAuditResult,
) -> None:
    checkpatch = kernel_dir / "scripts/checkpatch.pl"
    if not checkpatch.is_file():
        return
    payload = diff_text if diff_text.endswith("\n") else diff_text + "\n"
    proc = subprocess.run(
        ["perl", str(checkpatch), "--no-signoff", "-"],
        input=payload,
        text=True,
        capture_output=True,
        cwd=str(kernel_dir),
        check=False,
    )
    if proc.returncode == 0:
        result.diff_notes.append("checkpatch ok")
        return
    summary_line = next(
        (
            ln.strip()
            for ln in (proc.stdout + "\n" + proc.stderr).splitlines()
            if ln.strip().startswith(("ERROR:", "WARNING:", "total:"))
        ),
        "checkpatch reported style issues",
    )
    if strict_checkpatch:
        result.errors.append(f"checkpatch.pl failed: {summary_line}")
    else:
        result.warnings.append(f"checkpatch.pl note: {summary_line}")


def run_git_apply_check(repo_dir: pathlib.Path, diff_text: str) -> tuple[bool, str, str]:
    payload = diff_text if diff_text.endswith("\n") else diff_text + "\n"
    strict = subprocess.run(
        ["git", "-C", str(repo_dir), "apply", "--check", "-"],
        input=payload,
        text=True,
        capture_output=True,
    )
    if strict.returncode == 0:
        return True, "clean", ""

    recount = subprocess.run(
        ["git", "-C", str(repo_dir), "apply", "--check", "--recount", "-"],
        input=payload,
        text=True,
        capture_output=True,
    )
    if recount.returncode == 0:
        return True, "clean (--recount)", ""

    err = strict.stderr.strip() or recount.stderr.strip()
    return False, "", err


def audit_readme_diffs(
    readme_text: str,
    os_name: str,
    kernel_dir: pathlib.Path | None,
    cargo_deps: list[tuple[str, str, pathlib.Path]],
    check_diff: bool,
    strict_checkpatch: bool,
    result: IssueAuditResult,
) -> None:
    diffs = DIFF_BLOCK_RE.findall(readme_text)
    if not diffs:
        if result.title_status == "non_panicking" and ALREADY_FIXED_DOC_RE.search(
            readme_text
        ):
            result.diff_notes.append("already fixed upstream (no patch required)")
            return
        result.errors.append("README.md contains no ```diff``` code block")
        return

    for diff_block in diffs:
        if os_name == "asterinas":
            check_no_unsafe_in_kernel_diff(diff_block, result)

        if not check_diff or kernel_dir is None:
            continue

        ok, mode, err = run_git_apply_check(kernel_dir, diff_block)
        if ok:
            result.diff_notes.append(mode)
            if os_name in ("linux", "android"):
                run_linux_checkpatch(
                    kernel_dir, diff_block, strict_checkpatch, result
                )
            continue

        targets = extract_diff_target_paths(diff_block)
        missing_in_kernel = targets and all(
            not (kernel_dir / rel).exists() for rel in targets
        )
        matched_dep = False
        if missing_in_kernel and cargo_deps:
            for pkg_name, short_sha, dep_dir in cargo_deps:
                if all((dep_dir / rel).exists() for rel in targets):
                    dep_ok, dep_mode, _ = run_git_apply_check(dep_dir, diff_block)
                    if dep_ok:
                        result.diff_notes.append(
                            f"{dep_mode} via Cargo git dep {pkg_name}@{short_sha}"
                        )
                        matched_dep = True
                        break

        if not matched_dep:
            result.errors.append(f"README.md diff failed git apply --check: {err}")


def check_foreign_kernel_paths_in_report(
    report_text: str,
    os_name: str,
    kernel_dir: pathlib.Path | None,
    result: IssueAuditResult,
) -> None:
    if kernel_dir is None:
        return
    clean_prefix = str(kernel_dir.resolve()).rstrip("/") + "/"
    os_tokens = [re.escape(os_name)]
    if os_name == "redoxos":
        os_tokens.append("redox")
    elif os_name == "android":
        os_tokens.append("linux")
    pattern = re.compile(
        rf"(/[A-Za-z0-9_./-]+/kernel/(?:{'|'.join(os_tokens)})/)"
    )
    for match in pattern.finditer(report_text):
        found_prefix = match.group(1)
        if not found_prefix.startswith(clean_prefix):
            result.errors.append(
                f"report references external kernel tree '{found_prefix}' instead of '{clean_prefix}'"
            )
            return


def audit_single_issue(
    issue_dir: pathlib.Path,
    os_name: str,
    canonical_cfg_sha: str | None,
    kernel_dir: pathlib.Path | None,
    cargo_deps: list[tuple[str, str, pathlib.Path]],
    allow_non_repro: set[str],
    allow_title_drift: set[str],
    require_title: bool,
    check_diff: bool,
    strict_checkpatch: bool,
) -> IssueAuditResult:
    result = IssueAuditResult(
        issue_dir=issue_dir, issue_hash=issue_dir.name, os_name=os_name
    )

    if not os.access(issue_dir, os.W_OK):
        result.errors.append("issue directory is not writable (run chmod -R u+w)")

    for req in ("description", "kernel.log", "report", "README.md"):
        fpath = issue_dir / req
        if not fpath.is_file():
            result.errors.append(f"missing required file: {req}")
        elif fpath.stat().st_size == 0:
            result.errors.append(f"required file is empty: {req}")

    cfg_names = expected_config_names(os_name)
    cfg_path = find_issue_config(issue_dir, os_name)
    if cfg_path is None:
        expected_label = " or ".join(cfg_names)
        result.errors.append(f"missing required file: {expected_label}")
    elif cfg_path.stat().st_size == 0:
        result.errors.append(f"required file is empty: {cfg_path.name}")
    else:
        syn_err = validate_config_syntax(cfg_path)
        if syn_err:
            result.errors.append(syn_err)
        if canonical_cfg_sha is not None:
            actual_sha = sha256_file(cfg_path)
            if actual_sha != canonical_cfg_sha:
                result.errors.append(
                    f"{cfg_path.name} digest mismatch: got {actual_sha}, expected {canonical_cfg_sha}"
                )

    repro_files = sorted(
        entry.name
        for entry in issue_dir.iterdir()
        if entry.is_file()
        and entry.name.startswith("repro")
        and entry.stat().st_size > 0
    )
    if not repro_files:
        result.errors.append("no non-empty repro* file found in issue directory")

    audit_repro_sh(issue_dir, result)

    desc_path = issue_dir / "description"
    readme_path = issue_dir / "README.md"
    report_path = issue_dir / "report"

    desc_text = (
        desc_path.read_text(encoding="utf-8", errors="replace").strip()
        if desc_path.is_file()
        else ""
    )
    result.description = desc_text
    if desc_path.is_file() and not desc_text:
        result.errors.append("description contains only whitespace")

    readme_text = (
        readme_path.read_text(encoding="utf-8", errors="replace")
        if readme_path.is_file()
        else ""
    )
    if readme_path.is_file() and not readme_text.strip():
        result.errors.append("README.md contains only whitespace")

    if report_path.is_file() and report_path.stat().st_size > 0:
        raw_report = report_path.read_bytes()
        if b"\r" in raw_report:
            result.errors.append(
                "report contains raw CR (\\r) characters; strip with tr -d '\\r'"
            )
        report_text = raw_report.decode("utf-8", errors="replace")
        check_foreign_kernel_paths_in_report(report_text, os_name, kernel_dir, result)

        if "BUG: KASAN:" in report_text and "KASAN" not in desc_text:
            result.errors.append(
                "report contains stale KASAN output from fuzzing build"
            )

        first_line = (
            report_text.splitlines()[0].strip() if report_text.splitlines() else ""
        )
        if first_line.startswith("TITLE: "):
            rep_title = first_line[len("TITLE: ") :].strip()
            result.report_title = rep_title
            if rep_title == desc_text:
                result.title_status = "exact_title"
            else:
                desc_prefix = desc_text.split(" at ", maxsplit=1)[0]
                rep_prefix = rep_title.split(" at ", maxsplit=1)[0]
                documented_interleave = (
                    desc_prefix == rep_prefix
                    and bool(INTERLEAVED_DESC_RE.search(desc_text))
                    and rep_title in readme_text
                )
                if result.issue_hash in allow_title_drift or documented_interleave:
                    result.title_status = "interleaved_title"
                    result.warnings.append(
                        f"clean TITLE ('{rep_title}') differs from serial-interleaved description ('{desc_text}')"
                    )
                else:
                    result.title_status = "title_mismatch"
                    result.errors.append(
                        f"report TITLE mismatch: got '{rep_title}', description expects '{desc_text}'"
                    )
        else:
            result.title_status = "non_panicking"
            if require_title and result.issue_hash not in allow_non_repro:
                result.errors.append(
                    "report has no TITLE: header (--require-title is enabled and hash not in --allow-non-repro)"
                )
            elif (
                result.issue_hash not in allow_non_repro
                and not NON_REPRO_DOC_RE.search(readme_text)
                and not ALREADY_FIXED_DOC_RE.search(readme_text)
            ):
                result.errors.append(
                    "report has no TITLE: header and README.md does not document clean-environment non-reproducibility or an upstream fix"
                )

    if readme_text.strip():
        audit_readme_diffs(
            readme_text=readme_text,
            os_name=os_name,
            kernel_dir=kernel_dir,
            cargo_deps=cargo_deps,
            check_diff=check_diff,
            strict_checkpatch=strict_checkpatch,
            result=result,
        )

    return result


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description=(
            "Audit one or more kernel issue reproduction directories across ArceOS, "
            "RuxOS, Asterinas, RedoxOS, BlueOS, Linux, Android, FreeBSD, OpenBSD, "
            "NetBSD, Fuchsia, or custom targets for required artifacts, canonical "
            "build-config digest consistency, standalone repro.sh hygiene, "
            "syz-symbolize report TITLE consistency, OS-specific safety/style "
            "checks, and clean git apply checks on README.md patch diffs."
        )
    )
    parser.add_argument(
        "paths",
        nargs="*",
        metavar="PATH",
        help=(
            "Issue hash directory or parent directory containing hash subdirectories "
            "(defaults to .workdir/<os>/issue-analysis)"
        ),
    )
    parser.add_argument(
        "--os",
        dest="os_name",
        metavar="NAME",
        default=None,
        help=(
            "Target kernel name: arceos, ruxos, asterinas, redoxos, blueos, linux, "
            "android, freebsd, openbsd, netbsd, fuchsia, or custom "
            "(auto-detected from path or per-issue config file when omitted)"
        ),
    )
    parser.add_argument(
        "--canonical-config",
        "--canonical-toml",
        dest="canonical_config",
        metavar="FILE",
        default=None,
        help=(
            "Canonical clean build config path (<os>.toml, <os>.config/.config, or "
            "args.gn/fuchsia.gn; defaults to config/<os>/... when present, otherwise "
            "verifies single digest consensus across the batch)"
        ),
    )
    parser.add_argument(
        "--kernel-dir",
        metavar="DIR",
        default=None,
        help=(
            "Clean target kernel git repository or worktree for git apply --check "
            "(defaults to kernel/<os>)"
        ),
    )
    parser.add_argument(
        "--cargo-checkouts-dir",
        metavar="DIR",
        default=None,
        help=(
            "Cargo git checkouts root for external crate diffs "
            "(default: ~/.cargo/git/checkouts)"
        ),
    )
    parser.add_argument(
        "--allow-non-repro",
        action="append",
        default=[],
        metavar="HASH",
        help="Explicitly permit an issue hash whose clean report has no TITLE header",
    )
    parser.add_argument(
        "--allow-title-drift",
        action="append",
        default=[],
        metavar="HASH",
        help="Explicitly permit an issue hash whose clean TITLE differs from description",
    )
    parser.add_argument(
        "--require-title",
        action="store_true",
        help="Fail any issue directory without a report TITLE header unless listed in --allow-non-repro",
    )
    parser.add_argument(
        "--no-check-diff",
        action="store_true",
        help="Skip running git apply --check on fenced diff blocks in README.md",
    )
    parser.add_argument(
        "--strict-checkpatch",
        action="store_true",
        help="Treat Linux/Android scripts/checkpatch.pl findings on README.md diffs as errors",
    )
    parser.add_argument(
        "--quiet",
        action="store_true",
        help="Print only failures, non-standard TITLE candidates, and the summary breakdown",
    )
    return parser


def main() -> int:
    parser = build_parser()
    args = parser.parse_args()

    workspace = detect_workspace_root()
    explicit_os = normalize_os_name(args.os_name) if args.os_name else None

    issue_dirs, resolve_errors = resolve_issue_dirs(args.paths, workspace, explicit_os)
    if resolve_errors:
        for err in resolve_errors:
            print(f"error: {err}", file=sys.stderr)
        return 2

    os_name = infer_os_name(explicit_os, args.paths, issue_dirs)
    if not os_name:
        print(
            "error: unable to infer target OS from path or build config file; pass --os <name>",
            file=sys.stderr,
        )
        return 2

    canonical_sha, canonical_source, cfg_errors = resolve_canonical_config(
        args.canonical_config, workspace, os_name, issue_dirs
    )
    if cfg_errors:
        for err in cfg_errors:
            print(f"error: {err}", file=sys.stderr)
        return 2

    kernel_dir: pathlib.Path | None = None
    if not args.no_check_diff:
        kernel_dir, kernel_errors = resolve_kernel_dir(
            args.kernel_dir, workspace, os_name
        )
        if kernel_errors:
            for err in kernel_errors:
                print(f"error: {err}", file=sys.stderr)
            return 2
    elif args.kernel_dir:
        cand_kdir = pathlib.Path(args.kernel_dir)
        if cand_kdir.exists():
            kernel_dir = cand_kdir.resolve()

    cargo_home = pathlib.Path(
        os.environ.get("CARGO_HOME", pathlib.Path.home() / ".cargo")
    )
    cargo_checkouts_dir = (
        pathlib.Path(args.cargo_checkouts_dir)
        if args.cargo_checkouts_dir
        else cargo_home / "git/checkouts"
    )
    cargo_deps = (
        []
        if args.no_check_diff
        else parse_cargo_git_checkouts(kernel_dir, cargo_checkouts_dir)
    )

    results: list[IssueAuditResult] = []
    for issue_dir in issue_dirs:
        res = audit_single_issue(
            issue_dir=issue_dir,
            os_name=os_name,
            canonical_cfg_sha=canonical_sha,
            kernel_dir=kernel_dir,
            cargo_deps=cargo_deps,
            allow_non_repro=set(args.allow_non_repro),
            allow_title_drift=set(args.allow_title_drift),
            require_title=args.require_title,
            check_diff=not args.no_check_diff,
            strict_checkpatch=args.strict_checkpatch,
        )
        results.append(res)
        if not res.ok:
            print(f"[FAIL] {res.issue_hash}")
            for err in res.errors:
                print(f"  - error: {err}")
        elif not args.quiet:
            diff_summary = ", ".join(res.diff_notes) if res.diff_notes else "skipped"
            print(f"[PASS] {res.issue_hash} ({res.title_status}; diff: {diff_summary})")
            for warn in res.warnings:
                print(f"  - note: {warn}")

    exact_count = sum(r.title_status == "exact_title" for r in results)
    interleaved_list = [r for r in results if r.title_status == "interleaved_title"]
    non_repro_list = [r for r in results if r.title_status == "non_panicking"]
    failed_list = [r for r in results if not r.ok]

    if interleaved_list:
        print("\nSerial-Interleaved Description Candidates:")
        for item in interleaved_list:
            print(
                f"  - {item.issue_hash}: report TITLE='{item.report_title}' "
                f"vs description='{item.description}'"
            )

    if non_repro_list:
        print("\nNon-TITLE / Environment-Specific Candidates:")
        for item in non_repro_list:
            status_tag = "FAIL" if not item.ok else "DOCUMENTED"
            print(f"  - {item.issue_hash} [{status_tag}]: {item.description}")

    print("\nAudit Summary:")
    print(f"  - Target OS: {os_name} (canonical config: {canonical_source})")
    print(f"  - Total issue directories audited: {len(results)}")
    print(f"  - Passed all checks: {len(results) - len(failed_list)}")
    print(f"  - Failed checks: {len(failed_list)}")
    print(f"  - Reproduced with exact TITLE match: {exact_count}")
    print(f"  - Reproduced with documented interleaved TITLE: {len(interleaved_list)}")
    print(f"  - Non-panicking / environment-proven candidates: {len(non_repro_list)}")

    return 1 if failed_list else 0


if __name__ == "__main__":
    sys.exit(main())
