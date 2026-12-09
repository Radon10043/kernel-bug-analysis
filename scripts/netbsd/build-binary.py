#!/usr/bin/env python3

# Cross-build NetBSD syzkaller target binaries (syzkaller/bin/netbsd_amd64) on
# a Linux host using NetBSD's cross-toolchain (`tools/`) and sysroot (`dest/`).
#
# Unlike FreeBSD and OpenBSD, syzkaller sets `BuildOS: Linux` for NetBSD
# (sys/targets/targets.go) and compiles `syz-executor` with
# `${SOURCEDIR}/tools/bin/x86_64--netbsd-g++ --sysroot ${SOURCEDIR}/dest/`.
#
# usage:
#   scripts/netbsd/build-binary.py [-s kernel/netbsd] [--syzkaller syzkaller]
#   scripts/netbsd/build-binary.py --tooldir /path/to/tools --destdir /path/to/dest
#   scripts/netbsd/build-binary.py --build-sysroot

import argparse
import os
import shutil
import signal
import subprocess
import sys
import tempfile

WORKSPACE = os.path.realpath(os.path.join(os.path.dirname(__file__), "..", ".."))

OS = "netbsd"
BINARIES = ["syz-executor", "syz-execprog"]


def log(msg):
    print(f"[build-binary] {msg}", flush=True)


def run(cmd, **kwargs):
    log("$ " + " ".join(cmd))
    return subprocess.run(cmd, check=True, **kwargs)


def resolve_cross_compilers(tooldir, arch):
    if not tooldir:
        return "", ""
    triple = "x86_64--netbsd" if arch == "amd64" else f"{arch}--netbsd"
    bindir = os.path.join(tooldir, "bin")
    gxx = os.path.join(bindir, f"{triple}-g++")
    gcc = os.path.join(bindir, f"{triple}-gcc")
    if os.path.isfile(gxx):
        return (gcc if os.path.isfile(gcc) else gxx), gxx
    clangxx = os.path.join(bindir, f"{triple}-clang++")
    clang = os.path.join(bindir, f"{triple}-clang")
    if os.path.isfile(clangxx):
        return (clang if os.path.isfile(clang) else clangxx), clangxx
    return "", ""


def has_cross_cxx(tooldir, arch):
    _, cxx = resolve_cross_compilers(tooldir, arch)
    return bool(cxx)


def has_sysroot(destdir):
    return bool(destdir and os.path.isdir(os.path.join(destdir, "usr", "include")))


def resolve_dirs(src, tooldir, destdir, arch):
    tool_candidates = [
        tooldir,
        os.path.join(src, "build", "tools"),
        os.path.join(src, "tools"),
        os.path.join(os.path.dirname(src), "tools"),
    ]
    dest_candidates = [
        destdir,
        os.path.join(src, "build", "dest"),
        os.path.join(src, "dest"),
        os.path.join(os.path.dirname(src), "dest"),
    ]
    found_tools = next((os.path.realpath(d) for d in tool_candidates if has_cross_cxx(d, arch)), "")
    found_dest = next((os.path.realpath(d) for d in dest_candidates if has_sysroot(d)), "")
    return found_tools, found_dest


def build(args):
    target = f"{OS}_{args.arch}"
    tooldir, destdir = resolve_dirs(args.sourcedir, args.tooldir, args.destdir, args.arch)

    if (not tooldir or not destdir) and args.build_sysroot:
        build_sh = os.path.join(WORKSPACE, "scripts", "netbsd", "build.sh")
        cmd = [
            "bash", build_sh,
            "-s", args.sourcedir,
            "-a", args.arch,
            "-j", str(args.jobs),
            "--tools",
            "--distribution",
        ]
        if args.tooldir:
            cmd.extend(["-T", args.tooldir])
        if args.destdir:
            cmd.extend(["-D", args.destdir])
        run(cmd)
        tooldir, destdir = resolve_dirs(args.sourcedir, args.tooldir, args.destdir, args.arch)

    if not tooldir:
        raise RuntimeError(
            f"NetBSD cross C++ compiler not found under '{args.sourcedir}/build/tools' or sibling '../tools'. "
            "Build it with 'scripts/netbsd/build.sh --tools --distribution' (or pass --tooldir and --destdir)."
        )
    if not destdir:
        raise RuntimeError(
            f"NetBSD sysroot (usr/include) not found under '{args.sourcedir}/build/dest' or sibling '../dest'. "
            "Build it with 'scripts/netbsd/build.sh --distribution' (or pass --destdir)."
        )

    log(f"using TOOLDIR={tooldir}")
    log(f"using DESTDIR={destdir}")
    cross_cc, cross_cxx = resolve_cross_compilers(tooldir, args.arch)
    log(f"using cross C++ compiler: {cross_cxx}")

    with tempfile.TemporaryDirectory(prefix="syz-netbsd-sysroot.") as stage:
        os.symlink(tooldir, os.path.join(stage, "tools"))
        os.symlink(destdir, os.path.join(stage, "dest"))

        env = os.environ.copy()
        env["SOURCEDIR"] = stage
        env["SOURCEDIR_NETBSD"] = stage
        if cross_cxx.endswith("clang++"):
            env[f"SYZ_CC_{OS}_{args.arch}"] = cross_cc
            env[f"SYZ_CXX_{OS}_{args.arch}"] = cross_cxx

        run(
            [
                "make", "-C", args.syzkaller,
                f"-j{args.jobs}",
                f"TARGETOS={OS}",
                f"TARGETARCH={args.arch}",
                f"TARGETVMARCH={args.arch}",
                f"SOURCEDIR={stage}",
                "execprog", "executor",
            ],
            env=env,
        )

    built_dir = os.path.join(args.syzkaller, "bin", target)
    for name in BINARIES:
        path = os.path.join(built_dir, name)
        if not os.path.isfile(path):
            raise RuntimeError(f"{name} is missing in {built_dir}")
        with open(path, "rb") as f:
            if f.read(4) != b"\x7fELF":
                raise RuntimeError(f"{name} is not an ELF file")

    if args.out and os.path.realpath(args.out) != os.path.realpath(os.path.join(args.syzkaller, "bin")):
        dst = os.path.join(os.path.realpath(args.out), target)
        os.makedirs(os.path.dirname(dst), exist_ok=True)
        shutil.rmtree(dst, ignore_errors=True)
        shutil.copytree(built_dir, dst)
        log(f"{dst} is ready: {' '.join(sorted(os.listdir(dst)))}")
    else:
        log(f"{built_dir} is ready: {' '.join(sorted(os.listdir(built_dir)))}")


def main():
    default_src = os.environ.get("NETBSD_SRC", os.path.join(WORKSPACE, "kernel", "netbsd"))
    default_syz = os.path.join(WORKSPACE, "syzkaller")

    p = argparse.ArgumentParser(description="cross-build NetBSD target binaries required by syzkaller")
    p.add_argument("-s", "--sourcedir", default=default_src,
                   help=f"NetBSD src checkout or parent directory containing tools/ and dest/ (default: {default_src})")
    p.add_argument("-T", "--tooldir", default=os.environ.get("NETBSD_TOOLDIR", ""),
                   help="explicit path to NetBSD build.sh TOOLDIR (default: auto-detect)")
    p.add_argument("-D", "--destdir", default=os.environ.get("NETBSD_DESTDIR", ""),
                   help="explicit path to NetBSD build.sh DESTDIR sysroot (default: auto-detect)")
    p.add_argument("--syzkaller", default=default_syz,
                   help=f"path to the syzkaller source tree on the host (default: {default_syz})")
    p.add_argument("-a", "--arch", default=os.environ.get("NETBSD_ARCH", "amd64"),
                   help="target NetBSD architecture (default: amd64)")
    p.add_argument("-o", "--out",
                   help="optional output root (binaries saved to OUT/netbsd_<arch>; default: SYZKALLER/bin)")
    p.add_argument("-j", "--jobs", type=int, default=os.cpu_count() or 8,
                   help="parallel build jobs (default: nproc)")
    p.add_argument("--build-sysroot", action="store_true",
                   help="run scripts/netbsd/build.sh --tools --distribution if tools/ or dest/ is missing")
    args = p.parse_args()

    if not os.path.isfile(os.path.join(args.syzkaller, "Makefile")):
        p.error(f"'{args.syzkaller}' is not a syzkaller source tree")

    args.sourcedir = os.path.realpath(args.sourcedir)
    args.syzkaller = os.path.realpath(args.syzkaller)
    build(args)


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(1))
    try:
        main()
    except (RuntimeError, subprocess.CalledProcessError) as e:
        sys.exit(f"error: {e}")
