#!/usr/bin/env python3

# Build OpenBSD syzkaller target binaries (syzkaller/bin/openbsd_amd64)
# without manual interaction with the VM or guest internet access.
# Modeled after omnislash/scripts/openbsd/build-binary.py and scripts/freebsd/build-binary.py.
#
# usage:
#   scripts/openbsd/build-binary.py [-i image/openbsd/dev.qcow2] \
#       [-k image/openbsd/openbsd.id_rsa] [--syzkaller syzkaller]
#
# how it works:
#   - generate syscall descriptions on the host and cross-compile Pure-Go
#     openbsd/amd64 binaries (syz-execprog and syz-make) on the host using the
#     host Go toolchain and local Go module cache (no guest network required)
#   - boot the OpenBSD image with -snapshot, so the image is never modified
#   - stream executor/, pkg/flatrpc/, and syz-make into the VM over ssh, probe
#     OpenBSD's C++ compiler flags via syz-make, compile syz-executor natively
#     inside the VM, and copy syz-executor back alongside syz-execprog

import argparse
import os
import platform
import shlex
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time

WORKSPACE = os.path.realpath(os.path.join(os.path.dirname(__file__), "..", ".."))

OS = "openbsd"
ARCH = "amd64"
TARGET = f"{OS}_{ARCH}"
REMOTE = "/root/syzkaller"
BINARIES = ["syz-executor", "syz-execprog"]


def log(msg):
    print(f"[build-binary] {msg}", flush=True)


def run(cmd, **kwargs):
    log("$ " + " ".join(cmd))
    return subprocess.run(cmd, check=True, **kwargs)


class VM:
    """qemu instance booted from a snapshot of the image, console goes to logfile"""

    def __init__(self, image, ssh_port, mem, smp, logfile):
        cmd = [
            "qemu-system-x86_64", "-enable-kvm", "-cpu", "host,migratable=off",
            "-m", mem, "-smp", str(smp),
            "-device", "virtio-rng-pci",
            "-device", "virtio-net-pci,netdev=net0",
            "-netdev", f"user,id=net0,hostfwd=tcp:127.0.0.1:{ssh_port}-:22",
            "-hda", image, "-snapshot",
            "-display", "none", "-serial", f"file:{logfile}", "-monitor", "none",
        ]
        log("$ " + " ".join(cmd))
        self.proc = subprocess.Popen(cmd, stdin=subprocess.DEVNULL)

    def kill(self):
        if self.proc.poll() is None:
            self.proc.kill()
            self.proc.wait()


class SSH:
    def __init__(self, key, port, vm):
        self.vm = vm
        self.base = [
            "ssh", "-F", "/dev/null", "-i", key, "-p", str(port),
            "-o", "UserKnownHostsFile=/dev/null", "-o", "StrictHostKeyChecking=no",
            "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes", "-o", "LogLevel=ERROR",
            "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=30",
            "root@127.0.0.1",
        ]

    def run(self, cmd, check=True, **kwargs):
        kwargs.setdefault("stdin", subprocess.DEVNULL)
        return subprocess.run(self.base + [cmd], check=check, **kwargs)

    def wait(self, timeout=600):
        deadline = time.time() + timeout
        while time.time() < deadline:
            if self.vm.proc.poll() is not None:
                raise RuntimeError("qemu exited while waiting for ssh")
            if self.run("true", check=False, stderr=subprocess.DEVNULL).returncode == 0:
                return
            time.sleep(2)
        raise RuntimeError("timeout waiting for ssh")

    def pipe(self, local, remote, upload):
        """tar stream between a local command and a remote command"""
        log("$ " + " ".join(local) + (" | ssh " if upload else " <- ssh ") + remote)
        src, dst = (local, self.base + [remote]) if upload else (self.base + [remote], local)
        p1 = subprocess.Popen(src, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE)
        assert p1.stdout is not None
        p2 = subprocess.Popen(dst, stdin=p1.stdout)
        p1.stdout.close()
        rc2, rc1 = p2.wait(), p1.wait()
        if rc1 or rc2:
            raise RuntimeError(f"transfer failed ({rc1}, {rc2}): {remote}")

    def upload_file(self, local_path, remote_path):
        log(f"$ ssh 'cat > {remote_path}' < {local_path}")
        with open(local_path, "rb") as src:
            self.run(f"cat > {shlex.quote(remote_path)}", stdin=src)

    def download_file(self, remote_path, local_path):
        log(f"$ ssh cat {remote_path} > {local_path}")
        with open(local_path, "wb") as out:
            self.run(f"cat {shlex.quote(remote_path)}", stdout=out)


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def git_revision(src):
    """REV and GITREVDATE as computed by tools/version.mk"""
    def git(*args):
        return subprocess.run(["git", "-C", src, *args], check=True,
                              stdout=subprocess.PIPE, text=True).stdout.strip()
    rev = git("rev-parse", "HEAD")
    if git("diff", "--shortstat"):
        rev += "+"
    date = git("log", "-n", "1", "--format=%cd", "--date=format:%Y%m%d-%H%M%S")
    return rev, date


def host_goos():
    out = subprocess.run(["go", "env", "GOHOSTOS"], stdout=subprocess.PIPE, text=True, check=False)
    if out.returncode == 0 and out.stdout.strip():
        return out.stdout.strip()
    return platform.system().lower()


def cross_build_go_tools(syz_dir, rev, date, execprog_out, syz_make_out):
    ldflags = (
        f"-s -w "
        f"-X github.com/google/syzkaller/prog.GitRevision={rev} "
        f"-X github.com/google/syzkaller/prog.gitRevisionDate={date}"
    )
    env = os.environ.copy()
    env["CGO_ENABLED"] = "0"
    env["GOOS"] = OS
    env["GOARCH"] = ARCH
    run(
        ["go", "-C", syz_dir, "build", f"-ldflags={ldflags}", "-o", execprog_out, "./tools/syz-execprog"],
        env=env,
    )
    run(
        ["go", "-C", syz_dir, "build", "-ldflags=-s -w", "-o", syz_make_out, "./tools/syz-make"],
        env=env,
    )


def parse_syz_make_output(raw):
    env_vars = {}
    for line in raw.replace("\\n", "\n").splitlines():
        line = line.strip()
        if not line.startswith("export ") or "=" not in line:
            continue
        k, _, v = line[len("export "):].partition("=")
        env_vars[k.strip()] = v.strip()
    return env_vars


def build(args, key):
    rev, date = git_revision(args.syzkaller)
    hostos = host_goos()
    log(f"syzkaller revision: {rev} ({date})")
    run(["make", "-C", args.syzkaller, "descriptions"])

    staging = os.path.join(args.out, f".{TARGET}.tmp")
    shutil.rmtree(staging, ignore_errors=True)
    os.makedirs(os.path.join(staging, TARGET), exist_ok=True)

    with tempfile.TemporaryDirectory(prefix="openbsd-syz-") as tmpdir:
        syz_make_bin = os.path.join(tmpdir, "syz-make")
        execprog_dst = os.path.join(staging, TARGET, "syz-execprog")
        log("cross-compiling OpenBSD syz-execprog and syz-make on host")
        cross_build_go_tools(args.syzkaller, rev, date, execprog_dst, syz_make_bin)

        port = args.ssh_port or free_port()
        vm = VM(args.image, port, args.mem, args.jobs, args.log)
        ssh = SSH(key, port, vm)
        try:
            log(f"waiting for ssh on port {port}")
            ssh.wait()

            log("uploading executor sources and syz-make into the vm")
            ssh.pipe(
                ["tar", "-C", args.syzkaller, "--format=ustar", "-cf", "-", "executor", "pkg/flatrpc"],
                f"rm -rf {REMOTE} && mkdir -p {REMOTE} && tar -C {REMOTE} -xf -",
                upload=True,
            )
            ssh.upload_file(syz_make_bin, f"{REMOTE}/syz-make")

            log("probing OpenBSD C++ flags and compiling syz-executor inside the VM")
            probe_res = ssh.run(
                f". /root/.profile 2>/dev/null || true; cd {REMOTE} && chmod +x ./syz-make && "
                f"HOSTOS={shlex.quote(hostos)} TARGETOS={OS} TARGETARCH={ARCH} ./syz-make",
                stdout=subprocess.PIPE,
                text=True,
            )
            mk = parse_syz_make_output(probe_res.stdout)
            if mk.get("SYZERROR"):
                raise RuntimeError(f"syz-make failed: {mk['SYZERROR']}")
            if mk.get("NO_CROSS_COMPILER"):
                raise RuntimeError(f"OpenBSD compiler check failed: {mk['NO_CROSS_COMPILER']}")
            cxx = mk.get("CXX") or "c++"
            cxxflags = mk.get("ADDCXXFLAGS") or ""
            compile_cmd = (
                f". /root/.profile 2>/dev/null || true; set -eux; cd {REMOTE} && "
                f"mkdir -p ./bin/{TARGET} && "
                f"{shlex.quote(cxx)} -o ./bin/{TARGET}/syz-executor executor/executor.cc "
                f"{cxxflags} -DGOOS_{OS}=1 -DGOARCH_{ARCH}=1 "
                f"-DHOSTGOOS_{hostos}=1 -DGIT_REVISION='\"{rev}\"'"
            )
            ssh.run(compile_cmd)

            log("downloading syz-executor from the vm")
            ssh.download_file(
                f"{REMOTE}/bin/{TARGET}/syz-executor",
                os.path.join(staging, TARGET, "syz-executor"),
            )
            os.chmod(os.path.join(staging, TARGET, "syz-executor"), 0o755)
        except BaseException:
            log(f"failed, see {args.log} for console output")
            raise
        finally:
            vm.kill()

    for name in BINARIES:
        path = os.path.join(staging, TARGET, name)
        if not os.path.isfile(path):
            raise RuntimeError(f"{name} is missing in the build output")
        with open(path, "rb") as f:
            if f.read(4) != b"\x7fELF":
                raise RuntimeError(f"{name} is not an elf file")
    dst = os.path.join(args.out, TARGET)
    shutil.rmtree(dst, ignore_errors=True)
    os.rename(os.path.join(staging, TARGET), dst)
    os.rmdir(staging)
    log(f"{dst} is ready: {' '.join(sorted(os.listdir(dst)))}")


def main():
    dev_img = os.path.join(WORKSPACE, "image", "openbsd", "dev.qcow2")
    fallback_img = os.environ.get(
        "OPENBSD_IMAGE",
        os.path.join(WORKSPACE, "image", "openbsd", "openbsd.qcow2"),
    )
    default_img = os.environ.get(
        "OPENBSD_DEV_IMAGE",
        dev_img if os.path.isfile(dev_img) else fallback_img,
    )
    default_key = os.environ.get(
        "OPENBSD_SSHKEY",
        os.path.join(WORKSPACE, "image", "openbsd", "openbsd.id_rsa"),
    )
    default_syz = os.path.join(WORKSPACE, "syzkaller")

    p = argparse.ArgumentParser(description=f"build the {OS} binaries required by syzkaller")
    p.add_argument("-i", "--image", default=default_img,
                   help=f"image used to build, booted with -snapshot and never modified (default: {default_img})")
    p.add_argument("--syzkaller", default=default_syz,
                   help=f"path to the syzkaller source tree on the host (default: {default_syz})")
    p.add_argument("-o", "--out",
                   help=f"binaries are saved to OUT/{TARGET} (default: SYZKALLER/bin)")
    p.add_argument("-k", "--key", default=default_key,
                   help=f"ssh key of the image (default: {default_key})")
    p.add_argument("-j", "--jobs", type=int, default=min(os.cpu_count() or 2, 4),
                   help="vm vCPUs (default: min(nproc, 4))")
    p.add_argument("-m", "--mem", default="2G",
                   help="vm memory (default: 2G)")
    p.add_argument("-s", "--ssh-port", type=int, default=0,
                   help="host port forwarded to ssh of the vm (default: pick a free one)")
    p.add_argument("-l", "--log",
                   help=f"console log of the vm (default: OUT/{TARGET}.console.log)")
    p.add_argument("--proxy", help="unused compatibility flag for guest http(s) proxy")
    p.add_argument("--goproxy", help="GOPROXY used on the host if needed")
    args = p.parse_args()

    if args.goproxy:
        os.environ["GOPROXY"] = args.goproxy
    if not os.path.isfile(args.image):
        p.error(f"'{args.image}' does not exist")
    if not os.path.isfile(os.path.join(args.syzkaller, "Makefile")):
        p.error(f"'{args.syzkaller}' is not a syzkaller source tree")
    args.image = os.path.realpath(args.image)
    args.syzkaller = os.path.realpath(args.syzkaller)
    args.out = os.path.realpath(args.out or os.path.join(args.syzkaller, "bin"))
    os.makedirs(args.out, exist_ok=True)
    args.log = os.path.realpath(args.log or os.path.join(args.out, f"{TARGET}.console.log"))
    if not os.path.isfile(args.key):
        p.error(f"ssh key '{args.key}' does not exist")

    build(args, os.path.realpath(args.key))


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(1))
    try:
        main()
    except (RuntimeError, subprocess.CalledProcessError) as e:
        sys.exit(f"error: {e}")
