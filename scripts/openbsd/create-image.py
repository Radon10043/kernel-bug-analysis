#!/usr/bin/env python3

# Create OpenBSD VM images for kernel bug analysis without manual VM interaction.
# Modeled after omnislash/scripts/openbsd/create-image.py and scripts/freebsd/create-image.py.
#
# usage:
#   # openbsd.qcow2: stock-kernel VM used for building syzkaller target binaries and kernels
#   scripts/openbsd/create-image.py -i 8.0
#   # dev.qcow2: explicit image name via -n
#   scripts/openbsd/create-image.py -i 8.0 -n dev
#   # b3c82daf.qcow2: VM running the kernel built from the given commit and config
#   scripts/openbsd/create-image.py -i 8.0 \
#       -k b3c82daf2103... -c config/openbsd/openbsd.config
#
# how it works:
#   - download installXY.iso and create an empty qcow2 image
#   - boot the installer, drive the serial console to switch the console to
#     com0, escape to the shell, write an autoinstall response file (including
#     our public ssh key), and run unattended installation
#   - boot the installed system and finish provisioning (packages, tap0..31,
#     ddb serial sysctls, optional kernel build, reboot, verify) over ssh

import argparse
import os
import re
import signal
import subprocess
import sys
import threading
import time

WORKSPACE = os.path.realpath(os.path.join(os.path.dirname(__file__), "..", ".."))

URLS = [
    "https://cdn.openbsd.org/pub/OpenBSD/{rel}/amd64/{file}",
    "https://ftp.eu.openbsd.org/pub/OpenBSD/{rel}/amd64/{file}",
    "https://artfiles.org/openbsd/{rel}/amd64/{file}",
]
# pkg_add cannot prompt for flavor/branch without a terminal, so ambiguous
# packages use stem--flavor or stem%branch
LLVM_BRANCH = {"7.8": "19", "7.9": "19", "8.0": "22"}
PACKAGES = [
    "wget", "bash", "curl", "git", "fastfetch", "go", "gmake",
    "ccache", "sqlite3", "bear", "py3-pip", "gdb", "cmake",
]
# pkg_add exits 0 even if a package is missing; verify installed binaries directly
BINARIES = [
    "wget", "bash", "curl", "git", "vim", "fastfetch", "go", "gmake",
    "ccache", "sqlite3", "bear", "python3", "pip3", "egdb", "cmake",
]
DISKLABEL = [
    "/ 1G-* 100%",
    "swap 16G",
]
ANSI = re.compile(r"\x1b\[[0-9;?]*[A-Za-z]")
MARK = "__KBA_"


def log(msg):
    print(f"[create-image] {msg}", flush=True)


def run(cmd, **kwargs):
    log("$ " + " ".join(cmd))
    return subprocess.run(cmd, check=True, **kwargs)


class VM:
    """qemu instance whose serial console is attached to our pipes"""

    def __init__(self, image, ssh_port, mem, smp, logfile, extra=()):
        self.buf = ""
        self.cond = threading.Condition()
        self.logfile = open(logfile, "ab")
        # -nographic makes SeaBIOS mirror the VGA text console (boot> prompt) to serial
        cmd = [
            "qemu-system-x86_64", "-enable-kvm", "-cpu", "host,migratable=off",
            "-m", mem, "-smp", str(smp),
            "-device", "virtio-rng-pci",
            "-device", "virtio-net-pci,netdev=net0",
            "-netdev", f"user,id=net0,hostfwd=tcp:127.0.0.1:{ssh_port}-:22",
            "-drive", f"file={image},format=qcow2",
            "-nographic", "-serial", "stdio", "-monitor", "none", *extra,
        ]
        log("$ " + " ".join(cmd))
        self.proc = subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                     stderr=subprocess.STDOUT, bufsize=0)
        threading.Thread(target=self._reader, daemon=True).start()

    def _reader(self):
        while True:
            assert self.proc.stdout is not None
            data = os.read(self.proc.stdout.fileno(), 4096)
            if not data:
                break
            self.logfile.write(data)
            self.logfile.flush()
            with self.cond:
                self.buf = ANSI.sub("", self.buf + data.decode("utf-8", "replace"))
                self.cond.notify_all()
        with self.cond:
            self.cond.notify_all()

    def expect(self, pattern, timeout):
        deadline = time.time() + timeout
        with self.cond:
            while True:
                m = re.search(pattern, self.buf)
                if m:
                    self.buf = self.buf[m.end():]
                    return m
                if self.proc.poll() is not None:
                    raise RuntimeError(f"qemu exited while waiting for {pattern!r}")
                remaining = deadline - time.time()
                if remaining <= 0:
                    raise RuntimeError(f"timeout waiting for {pattern!r} on the console")
                self.cond.wait(min(remaining, 1))

    def send(self, text):
        data = text.encode()
        for i in range(0, len(data), 32):
            assert self.proc.stdin is not None
            self.proc.stdin.write(data[i:i + 32])
            time.sleep(0.02)

    def sh(self, cmd, timeout=120):
        self.send(f'{cmd}; echo "{MARK}""RC=$?"\r')
        rc = self.expect(MARK + r"RC=(\d+)", timeout).group(1)
        if rc != "0":
            raise RuntimeError(f"console command failed with {rc}: {cmd}")

    def wait_exit(self, timeout):
        try:
            self.proc.wait(timeout)
        except subprocess.TimeoutExpired:
            raise RuntimeError("vm did not exit")

    def kill(self):
        if self.proc.poll() is None:
            self.proc.kill()
            self.proc.wait()


class SSH:
    def __init__(self, key, port):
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

    def output(self, cmd):
        return self.run(cmd, stdout=subprocess.PIPE, text=True).stdout.strip()

    def wait(self, timeout=300):
        deadline = time.time() + timeout
        while time.time() < deadline:
            if self.run("true", check=False, stderr=subprocess.DEVNULL).returncode == 0:
                return
            time.sleep(3)
        raise RuntimeError("timeout waiting for ssh")

    def put(self, content, path):
        self.run(f"cat > {path}", stdin=None, input=content.encode())

    def upload(self, cmd, remote):
        log("$ " + " ".join(cmd) + " | ssh " + remote)
        p1 = subprocess.Popen(cmd, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE)
        assert p1.stdout is not None
        p2 = subprocess.Popen(self.base + [remote], stdin=p1.stdout)
        p1.stdout.close()
        rc2, rc1 = p2.wait(), p1.wait()
        if rc1 or rc2:
            raise RuntimeError(f"transfer failed ({rc1}, {rc2}): {remote}")


def fetch_iso(outdir, rel):
    name = f"install{rel.replace('.', '')}.iso"
    path = os.path.join(outdir, name)
    if os.path.exists(path):
        return path
    for url in URLS:
        url = url.format(rel=rel, file=name)
        try:
            run(["wget", "-c", "--progress=dot:giga", "-O", path + ".part", url])
        except subprocess.CalledProcessError:
            continue
        os.rename(path + ".part", path)
        return path
    raise RuntimeError(f"failed to download {name}")


def response_file(pubkey, args):
    return [
        "System hostname = openbsd",
        f"Password for root account = {args.password or '*************'}",
        f"Public ssh key for root account = {pubkey}",
        "Allow root ssh login = yes",
        "Change the default console to com0 = yes",
        "Setup a user = no",
        "URL to autopartitioning template for disklabel = file:/tmp/disklabel",
        "Location of sets = cd0",
        "Directory does not contain SHA256.sig. Continue without verification = yes",
    ]


def install(image, iso, pubkey, args, logfile):
    vm = VM(image, args.ssh_port, args.mem, args.jobs, logfile,
            extra=["-cdrom", iso, "-boot", "d", "-no-reboot"])
    try:
        log("waiting for the boot prompt of the installer")
        vm.expect(r"boot> ", 120)
        vm.send("set tty com0\r")
        vm.expect(r"boot> ", 30)
        vm.send("boot\r")
        vm.expect(r"\(S\)hell\? ", 300)
        vm.send("S\r")
        vm.expect(r"# $", 30)

        log("writing the autoinstall response file through the console")
        vm.sh("stty -echo; true")
        for path, lines in [("/tmp/disklabel", DISKLABEL), ("/tmp/install.conf", response_file(pubkey, args))]:
            for line in lines:
                vm.sh(f"echo '{line}' >> {path}")
        vm.sh("chmod 644 /tmp/disklabel")

        log("installing OpenBSD sets")
        vm.sh("install -af /tmp/install.conf", timeout=1800)
        vm.send("reboot\r")
        vm.wait_exit(120)
    finally:
        vm.kill()


def provision_script(args, commit):
    llvm = LLVM_BRANCH.get(args.image_version, "22")
    packages = [*PACKAGES, f"llvm%{llvm}"]
    binaries = [*BINARIES, f"clang-{llvm}"]
    lines = ["set -eux"]
    if args.proxy:
        lines += [
            f"echo 'export http_proxy={args.proxy}' >> /root/.profile",
            f"echo 'export https_proxy={args.proxy}' >> /root/.profile",
            f"export http_proxy={args.proxy} https_proxy={args.proxy}",
        ]
    lines += [
        f"echo '{args.installurl}' > /etc/installurl",
        "pkg_add -I " + " ".join(packages),
        "pkg_add -I vim--no_x11",
        "command -v vim || pkg_add -I vim--",
        "for c in " + " ".join(binaries) + "; do command -v $c; done",
        "echo 'export PATH=/root/go/bin:$PATH' >> /root/.profile",
        # OpenBSD only creates /dev/tap0..3 by default; create tap0..31 for syzkaller net injection
        "(cd /dev && for i in $(jot - 0 31); do [ -e tap$i ] || sh MAKEDEV tap$i; done)",
        # Disable DDB line wrapping (80 cols) and pagination (--db_more--) while keeping ddb.panic=1
        "touch /etc/sysctl.conf",
        "grep -v -E '^ddb\\.(max_width|max_line)=' /etc/sysctl.conf > /etc/sysctl.conf.new || true",
        "printf 'ddb.max_width=0\\nddb.max_line=0\\n' >> /etc/sysctl.conf.new",
        "mv -f /etc/sysctl.conf.new /etc/sysctl.conf",
    ]
    if commit:
        src = f"/root/openbsd-{commit[:8]}"
        if not args.kernel_repo:
            lines += [
                f"mkdir {src} && cd {src}",
                "git init .",
                "git remote add origin https://github.com/openbsd/src",
                f"git fetch --depth 1 origin {commit}",
                "git checkout FETCH_HEAD",
            ]
        else:
            lines += [f"cd {src}"]
        lines += [
            f"cp /root/openbsd.config sys/arch/amd64/conf/{args.kernconf}",
            f"cd sys/arch/amd64/conf && config {args.kernconf}",
            f"cd ../compile/{args.kernconf}",
            f"make depend && make -j{args.jobs} && make install",
        ]
    return "\n".join(lines) + "\n"


def create(args, key):
    commit, rel = args.kernel_commit, args.image_version
    target = args.name or (commit[:8] if commit else "openbsd")
    image = os.path.join(args.outdir, f"{target}.qcow2")
    tmp = image + ".tmp"
    if os.path.exists(image):
        if not args.force:
            log(f"{image} already exists, skipping (use --force to recreate)")
            return
        os.remove(image)

    iso = fetch_iso(args.outdir, rel)
    with open(key + ".pub") as f:
        pubkey = f.read().strip()
    logfile = os.path.join(args.outdir, f"{target}.console.log")
    if os.path.exists(logfile):
        os.remove(logfile)
    try:
        for attempt in range(3):
            if os.path.exists(tmp):
                os.remove(tmp)
            run(["qemu-img", "create", "-f", "qcow2", tmp, args.size])
            try:
                install(tmp, iso, pubkey, args, logfile)
                break
            except RuntimeError as e:
                if attempt == 2:
                    raise
                log(f"installation failed ({e}), retrying")

        log("booting the installed system")
        ssh = SSH(key, args.ssh_port)
        vm = VM(tmp, args.ssh_port, args.mem, args.jobs, logfile)
        try:
            vm.expect(r"login: ", 600)
            ssh.wait()

            log("provisioning through ssh")
            if commit:
                with open(args.config) as f:
                    ssh.put(f.read(), "/root/openbsd.config")
                if args.kernel_repo:
                    src = f"/root/openbsd-{commit[:8]}"
                    ssh.upload(
                        ["git", "-C", args.kernel_repo, "archive", "--format=tar.gz", f"{commit}^{{tree}}"],
                        f"rm -rf {src} && mkdir -p {src} && tar -C {src} -xzf -",
                    )
            ssh.put(provision_script(args, commit), "/root/provision.sh")
            ssh.run("sh /root/provision.sh")

            if commit:
                log("rebooting into the new kernel")
                ssh.run("reboot", check=False)
                vm.expect(r"login: ", 600)
                ssh.wait()
            uname = ssh.output("uname -a")
            log(f"uname: {uname}")

            ssh.run("shutdown -p now", check=False)
            vm.wait_exit(300)
        finally:
            vm.kill()
    except BaseException:
        log(f"failed, the image is kept at {tmp}, see {logfile} for console output")
        raise
    os.rename(tmp, image)
    log(f"{image} is ready")


def main():
    mem_gb = os.sysconf("SC_PAGE_SIZE") * os.sysconf("SC_PHYS_PAGES") // (2 << 30)
    default_outdir = os.path.join(WORKSPACE, "image", "openbsd")
    default_config = os.path.join(WORKSPACE, "config", "openbsd", "openbsd.config")

    p = argparse.ArgumentParser(description="create an OpenBSD VM image for bug analysis")
    p.add_argument("-o", "--outdir", default=default_outdir,
                   help=f"directory for images and the ssh key (default: {default_outdir})")
    p.add_argument("-i", "--image-version", required=True, metavar="X.Y",
                   help="release of the installer (installXY.iso) to install, e.g. 8.0 or 7.9")
    p.add_argument("-k", "--kernel-commit", metavar="COMMIT",
                   help="build and install the kernel from this full commit hash of "
                        "github.com/openbsd/src; omit to keep stock kernel and save openbsd.qcow2")
    p.add_argument("--kernel-repo",
                   help="local openbsd git repository on the host to copy --kernel-commit "
                        "from instead of fetching from github.com")
    p.add_argument("-c", "--config", default=default_config,
                   help=f"kernel config used with --kernel-commit (default: {default_config})")
    p.add_argument("--kernconf", default="SYZKALLER",
                   help="kernel config name under sys/arch/amd64/conf (default: SYZKALLER)")
    p.add_argument("-n", "--name",
                   help="save image as NAME.qcow2 (default: first 8 chars of --kernel-commit, "
                        "or openbsd without --kernel-commit)")
    p.add_argument("-j", "--jobs", type=int, default=os.cpu_count(),
                   help="vm cpus and parallel build jobs (default: nproc)")
    p.add_argument("-m", "--mem", default=f"{max(mem_gb, 4)}G",
                   help="vm memory (default: half of the host memory)")
    p.add_argument("-s", "--ssh-port", type=int, default=6736,
                   help="host port forwarded to ssh of the vm (default: 6736)")
    p.add_argument("--size", default="100G", help="image size (default: 100G)")
    p.add_argument("--installurl", default="https://mirrors.aliyun.com/openbsd/",
                   help="mirror used by pkg_add (default: https://mirrors.aliyun.com/openbsd/)")
    p.add_argument("--proxy", help="http(s) proxy used inside the vm, e.g. http://10.0.2.2:7890")
    p.add_argument("--password", help="set root password (default: disabled, login with ssh key)")
    p.add_argument("-f", "--force", action="store_true", help="recreate the image if it already exists")
    args = p.parse_args()

    if not re.fullmatch(r"\d+\.\d+", args.image_version):
        p.error(f"invalid image version: {args.image_version}")
    if args.kernel_commit:
        if not re.fullmatch(r"[0-9a-f]{40}", args.kernel_commit):
            p.error(f"invalid kernel commit, a full 40-hex hash is required: {args.kernel_commit}")
        if not args.config or not os.path.isfile(args.config):
            p.error(f"kernel config '{args.config}' does not exist")
    if args.kernel_repo:
        if not args.kernel_commit:
            p.error("--kernel-repo requires -k/--kernel-commit")
        if not os.path.isdir(args.kernel_repo):
            p.error(f"'{args.kernel_repo}' does not exist")
        args.kernel_repo = os.path.realpath(args.kernel_repo)
        if subprocess.run(
            ["git", "-C", args.kernel_repo, "cat-file", "-e", f"{args.kernel_commit}^{{commit}}"],
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        ).returncode != 0:
            p.error(f"commit '{args.kernel_commit}' not found in '{args.kernel_repo}'")

    args.outdir = os.path.realpath(args.outdir)
    os.makedirs(args.outdir, exist_ok=True)
    key = os.path.join(args.outdir, "openbsd.id_rsa")
    if not os.path.exists(key):
        run(["ssh-keygen", "-t", "rsa", "-f", key, "-N", ""])
    else:
        log(f"using existing ssh key at {key}")

    create(args, key)


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(1))
    try:
        main()
    except (RuntimeError, subprocess.CalledProcessError) as e:
        sys.exit(f"error: {e}")
