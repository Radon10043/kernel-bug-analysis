#!/usr/bin/env python3

# Create NetBSD VM images for kernel bug analysis without manual VM interaction.
# Modeled after scripts/openbsd/create-image.py and scripts/freebsd/create-image.py.
#
# usage:
#   # netbsd.qcow2: stock-kernel VM configured with serial console, SSH, and DDB
#   scripts/netbsd/create-image.py -i 10.1
#   # dev.qcow2: explicit output image name via -n
#   scripts/netbsd/create-image.py -i 10.1 -n dev
#   # custom-kernel image built from a cross-built kernel binary:
#   scripts/netbsd/create-image.py -i 10.1 -n 10.1-kasan \
#       -k kernel/netbsd/build/obj/netbsd
#
# how it works:
#   - download NetBSD-<rel>-amd64.iso and create an empty qcow2 image
#   - boot the installer over serial console (`3` -> `consdev com0` -> `boot`),
#     drop to the utility shell, partition wd0 with GPT (FFSv2 root + swap),
#     extract base/kern/etc/comp/modules sets, install serial bootblocks, and
#     configure rc.conf, sshd, authorized_keys, sysctl.conf, and /fastboot
#   - boot the installed disk image, verify SSH and uname, optionally install
#     a custom cross-built /netbsd kernel, and power off cleanly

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
    "https://cdn.NetBSD.org/pub/NetBSD/NetBSD-{rel}/images/{file}",
    "https://archive.NetBSD.org/pub/NetBSD-archive/NetBSD-{rel}/images/{file}",
]
SETS = [
    "kern-GENERIC.tar.xz",
    "base.tar.xz",
    "etc.tar.xz",
    "comp.tar.xz",
    "modules.tar.xz",
    "text.tar.xz",
    "misc.tar.xz",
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

    def __init__(self, image, ssh_port, mem, smp, netdev, logfile, extra=()):
        self.buf = ""
        self.cond = threading.Condition()
        self.logfile = open(logfile, "ab")
        # -nographic makes SeaBIOS mirror the VGA text console (boot menu) to serial
        cmd = [
            "qemu-system-x86_64", "-enable-kvm", "-cpu", "host,migratable=off",
            "-m", mem, "-smp", str(smp),
            "-device", "virtio-rng-pci",
            "-device", f"{netdev},netdev=net0",
            "-netdev", f"user,id=net0,hostfwd=tcp:127.0.0.1:{ssh_port}-:22",
            "-hda", image,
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

    def sh(self, cmd, timeout=300):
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

    def output(self, cmd):
        return self.run(cmd, stdout=subprocess.PIPE, text=True).stdout.strip()

    def wait(self, timeout=300):
        deadline = time.time() + timeout
        while time.time() < deadline:
            if self.vm.proc.poll() is not None:
                raise RuntimeError("qemu exited while waiting for ssh")
            if self.run("true", check=False, stderr=subprocess.DEVNULL).returncode == 0:
                return
            time.sleep(3)
        raise RuntimeError("timeout waiting for ssh")

    def upload_file(self, local_path, remote_path):
        log(f"$ ssh 'cat > {remote_path}' < {local_path}")
        with open(local_path, "rb") as src:
            self.run(f"cat > {remote_path}", stdin=src)


def fetch_iso(outdir, rel):
    name = f"NetBSD-{rel}-amd64.iso"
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


def install_from_iso(image, iso, pubkey, args, logfile):
    vm = VM(image, args.ssh_port, args.mem, args.jobs, args.netdev, logfile,
            extra=["-cdrom", iso, "-boot", "d", "-no-reboot"])
    try:
        log("waiting for the NetBSD boot menu")
        vm.expect(r"Drop to boot prompt|Option 1 will be chosen", 120)
        vm.send("3")
        vm.expect(r"> ", 30)
        vm.send("consdev com0\r")
        vm.expect(r"> ", 30)
        vm.send("boot\r")

        log("booting installer kernel, waiting for terminal prompt")
        vm.expect(r"Terminal type.*:", 600)
        vm.send("vt100\r")
        vm.expect(r"Installation messages in English", 120)
        vm.send("\r")
        vm.expect(r"Install NetBSD to hard disk", 120)
        # Utility menu -> Run /bin/sh
        vm.send("e")
        vm.expect(r"Run /bin/sh", 60)
        vm.send("a")
        vm.expect(r"# ", 60)

        log("partitioning wd0 with GPT and installing NetBSD sets")
        vm.sh("set +o emacs +o vi; stty -echo")
        vm.sh("gpt destroy wd0 >/dev/null 2>&1 || true")
        vm.sh("gpt create -f wd0")
        # Leave swap at the end of the disk, allocating the rest to FFSv2 root
        vm.sh(
            f'TOTAL=$(gpt show wd0 | awk \'$3 == "Sec" && $4 == "GPT" && $5 == "table" {{print $1; exit}}\'); '
            f'SWAP_SECTORS=$(( {args.swap_gb} * 1024 * 1024 * 2 )); '
            f'ROOT_SECTORS=$(( (TOTAL - 2048 - SWAP_SECTORS) / 2048 * 2048 )); '
            f'gpt add -a 2m -b 2048 -s "$ROOT_SECTORS" -t ffs -l root wd0 && '
            f'gpt add -a 2m -t swap -l swap wd0 && '
            f'gpt biosboot -A -i 1 wd0'
        )
        vm.sh("dkctl wd0 makewedges >/dev/null 2>&1 || true; sleep 2; ls -l /dev/dk0 /dev/dk1")
        vm.sh("newfs -O 2 /dev/rdk0", timeout=600)
        vm.sh("mount /dev/dk0 /mnt")

        for pkg in SETS:
            vm.sh(f"test ! -f /amd64/binary/sets/{pkg} || tar -C /mnt -xpf /amd64/binary/sets/{pkg}", timeout=900)

        log("installing serial bootblocks, devices, fstab, rc.conf, sshd, and sysctl.conf")
        vm.sh("cp /mnt/usr/mdec/boot /mnt/boot")
        vm.sh("installboot -v -o console=com0,speed=9600,timeout=1 /dev/rdk0 /mnt/usr/mdec/bootxx_ffsv2")
        vm.sh("(cd /mnt/dev && sh MAKEDEV all)", timeout=300)
        vm.sh("[ -e /mnt/dev/vhci ] || mknod /mnt/dev/vhci c 355 0")

        for line in [
            "NAME=root\t/\tffs\trw,log\t1 1",
            "NAME=swap\tnone\tswap\tsw,dp\t0 0",
            "kernfs\t/kern\tkernfs\trw",
            "ptyfs\t/dev/pts\tptyfs\trw",
            "procfs\t/proc\tprocfs\trw",
            "tmpfs\t/var/shm\ttmpfs\trw,-m1777,-sram%25",
        ]:
            vm.sh(f"printf '{line}\\n' >> /mnt/etc/fstab")

        for line in [
            "rc_configured=YES",
            "hostname=netbsd",
            "wscons=NO",
            "dhcpcd=YES",
            "sshd=YES",
            "postfix=NO",
        ]:
            vm.sh(f"echo '{line}' >> /mnt/etc/rc.conf")

        for line in [
            "ddb.onpanic=0",
            "ddb.lines=0",
            "ddb.maxwidth=0",
        ]:
            vm.sh(f"echo '{line}' >> /mnt/etc/sysctl.conf")

        for line in [
            "PermitRootLogin yes",
            "UseDNS no",
        ]:
            vm.sh(f"echo '{line}' >> /mnt/etc/ssh/sshd_config")

        vm.sh("mkdir -p /mnt/root/.ssh && chmod 700 /mnt/root/.ssh")
        vm.sh(f"echo '{pubkey}' > /mnt/root/.ssh/authorized_keys && chmod 600 /mnt/root/.ssh/authorized_keys")
        vm.sh(
            "cat > /mnt/boot.cfg <<'EOF'\n"
            "menu=Boot normally:rndseed /var/db/entropy-file;consdev com0;boot\n"
            "menu=Boot single user:rndseed /var/db/entropy-file;consdev com0;boot -s\n"
            "menu=Drop to boot prompt:prompt\n"
            "default=1\n"
            "timeout=1\n"
            "EOF"
        )
        vm.sh("touch /mnt/fastboot")
        if args.password is not None:
            vm.sh(f"chroot /mnt sh -c 'echo \"{args.password}\" | pwhash | xargs -I{{}} usermod -p \"{{}}\" root'")
        vm.sh("sync && umount /mnt && sync")
        vm.send("poweroff\r")
        vm.wait_exit(180)
    finally:
        vm.kill()


def create(args, key):
    target = re.sub(r"[^A-Za-z0-9._-]", "-", args.name) if args.name else "netbsd"
    image = os.path.join(args.outdir, f"{target}.qcow2")
    tmp = image + ".tmp"
    if os.path.exists(image):
        if not args.force:
            log(f"{image} already exists, skipping (use --force to recreate)")
            return
        os.remove(image)

    iso = fetch_iso(args.outdir, args.image_version)
    if os.path.exists(tmp):
        os.remove(tmp)
    run(["qemu-img", "create", "-f", "qcow2", tmp, args.size])

    with open(key + ".pub") as f:
        pubkey = f.read().strip()

    logfile = os.path.join(args.outdir, f"{target}.console.log")
    if os.path.exists(logfile):
        os.remove(logfile)

    install_from_iso(tmp, iso, pubkey, args, logfile)

    log("booting installed NetBSD image to verify SSH and finish setup")
    vm = VM(tmp, args.ssh_port, args.mem, args.jobs, args.netdev, logfile)
    ssh = SSH(key, args.ssh_port, vm)
    try:
        ssh.wait(timeout=360)
        uname = ssh.output("uname -a")
        log(f"installed uname: {uname}")

        if args.kernel:
            log(f"installing custom kernel {args.kernel}")
            ssh.upload_file(args.kernel, "/netbsd.new")
            ssh.run(
                "set -eux; chown root:wheel /netbsd.new && chmod 755 /netbsd.new; "
                "ln -f /netbsd /onetbsd; mv -f /netbsd.new /netbsd; touch /fastboot; sync"
            )
            ssh.run("shutdown -r now", check=False)
            time.sleep(5)
            ssh.wait(timeout=360)
            uname = ssh.output("uname -a")
            log(f"custom kernel uname: {uname}")

        ssh.run("shutdown -p now", check=False)
        vm.wait_exit(180)
    except BaseException:
        log(f"failed, temporary image kept at {tmp}, see {logfile}")
        raise
    finally:
        vm.kill()

    os.rename(tmp, image)
    log(f"{image} is ready")


def main():
    mem_gb = os.sysconf("SC_PAGE_SIZE") * os.sysconf("SC_PHYS_PAGES") // (2 << 30)
    default_outdir = os.path.join(WORKSPACE, "image", "netbsd")

    p = argparse.ArgumentParser(description="create a NetBSD VM image for bug analysis")
    p.add_argument("-o", "--outdir", default=default_outdir,
                   help=f"directory for images and the ssh key (default: {default_outdir})")
    p.add_argument("-i", "--image-version", required=True, metavar="X.Y",
                   help="official NetBSD release ISO to install from, e.g. 10.1")
    p.add_argument("-n", "--name",
                   help="output image basename without .qcow2 (default: netbsd)")
    p.add_argument("-k", "--kernel",
                   help="optional path to a prebuilt cross-compiled netbsd kernel binary to install")
    p.add_argument("-j", "--jobs", type=int, default=min(os.cpu_count() or 2, 4),
                   help="vm vCPUs (default: min(nproc, 4))")
    p.add_argument("-m", "--mem", default=f"{max(min(mem_gb, 8), 2)}G",
                   help="vm memory (default: 2G-8G)")
    p.add_argument("--netdev", default=os.environ.get("NETBSD_NETDEV", "e1000"),
                   help="QEMU network device model (default: e1000; alternative: virtio-net-pci)")
    p.add_argument("-s", "--ssh-port", type=int, default=4733,
                   help="host port forwarded to ssh of the vm (default: 4733)")
    p.add_argument("--size", default="40G", help="image size (default: 40G)")
    p.add_argument("--swap-gb", type=int, default=4, help="swap partition size in GB (default: 4)")
    p.add_argument("--password", help="optional root password (default: empty, key-only SSH login)")
    p.add_argument("-f", "--force", action="store_true", help="recreate the image if it already exists")
    args = p.parse_args()

    if not re.fullmatch(r"\d+\.\d+(?:\.\d+)?", args.image_version):
        p.error(f"invalid image version: {args.image_version}")
    if args.kernel and not os.path.isfile(args.kernel):
        p.error(f"kernel '{args.kernel}' does not exist")

    args.outdir = os.path.realpath(args.outdir)
    os.makedirs(args.outdir, exist_ok=True)
    key = os.path.join(args.outdir, "netbsd.id_rsa")
    if not os.path.exists(key):
        run(["ssh-keygen", "-t", "rsa", "-f", key, "-N", ""])
    else:
        log(f"using existing ssh key at {key}")

    if args.kernel:
        args.kernel = os.path.realpath(args.kernel)

    create(args, key)


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(1))
    try:
        main()
    except (RuntimeError, subprocess.CalledProcessError) as e:
        sys.exit(f"error: {e}")
