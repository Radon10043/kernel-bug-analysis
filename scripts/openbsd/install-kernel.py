#!/usr/bin/env python3

# Install a built OpenBSD kernel (`bsd` from scripts/openbsd/build.sh) into an
# OpenBSD QCOW2 VM image over SSH, without manual VM interaction.
# Modeled after scripts/freebsd/install-kernel.py.
#
# Because QEMU boots OpenBSD from `/bsd` inside the FFS root partition rather
# than `-kernel`, the rebuilt `bsd` binary must be placed inside the disk image
# (and `/var/db/kernel.SHA256` updated) before booting with qemu.sh or syz-crush.
#
# usage:
#   # Install into a copy-on-write QCOW2 overlay (leaves base image untouched):
#   scripts/openbsd/install-kernel.py -i image/openbsd/openbsd.qcow2 \
#       -o repro/openbsd-test.qcow2
#
#   # Install in-place into an existing image:
#   scripts/openbsd/install-kernel.py -i repro/openbsd-test.qcow2

import argparse
import os
import signal
import socket
import subprocess
import sys
import time

WORKSPACE = os.path.realpath(os.path.join(os.path.dirname(__file__), "..", ".."))


def log(msg):
    print(f"[install-kernel] {msg}", flush=True)


def run(cmd, **kwargs):
    log("$ " + " ".join(cmd))
    return subprocess.run(cmd, check=True, **kwargs)


class VM:
    """qemu instance booted persistently (no -snapshot), console goes to logfile"""

    def __init__(self, image, ssh_port, mem, smp, logfile):
        cmd = [
            "qemu-system-x86_64", "-enable-kvm", "-cpu", "host,migratable=off",
            "-m", mem, "-smp", str(smp),
            "-device", "virtio-rng-pci",
            "-device", "virtio-net-pci,netdev=net0",
            "-netdev", f"user,id=net0,restrict=on,hostfwd=tcp:127.0.0.1:{ssh_port}-:22",
            "-hda", image,
            "-display", "none", "-serial", f"file:{logfile}", "-monitor", "none",
        ]
        log("$ " + " ".join(cmd))
        self.proc = subprocess.Popen(cmd, stdin=subprocess.DEVNULL)

    def wait_exit(self, timeout=180):
        try:
            self.proc.wait(timeout)
        except subprocess.TimeoutExpired:
            raise RuntimeError("vm did not power off cleanly")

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

    def wait(self, timeout=300):
        deadline = time.time() + timeout
        while time.time() < deadline:
            if self.vm.proc.poll() is not None:
                raise RuntimeError("qemu exited while waiting for ssh")
            if self.run("true", check=False, stderr=subprocess.DEVNULL).returncode == 0:
                return
            time.sleep(2)
        raise RuntimeError("timeout waiting for ssh")

    def upload_file(self, local_path, remote_path):
        log(f"$ ssh 'cat > {remote_path}' < {local_path}")
        with open(local_path, "rb") as src:
            self.run(f"cat > {remote_path}", stdin=src)


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def resolve_bsd_binary(path):
    if os.path.isfile(path):
        return path
    for cand in (
        os.path.join(path, "bsd"),
        os.path.join(path, "obj", "bsd"),
    ):
        if os.path.isfile(cand):
            return cand
    return os.path.join(path, "bsd")


def install(args, target_image, bsd_bin, key):
    port = args.ssh_port or free_port()
    os.makedirs(os.path.dirname(args.log), exist_ok=True)
    vm = VM(target_image, port, args.mem, args.jobs, args.log)
    ssh = SSH(key, port, vm)
    try:
        log(f"waiting for ssh on port {port}")
        ssh.wait()

        log(f"uploading {bsd_bin} to /bsd.new")
        ssh.upload_file(bsd_bin, "/bsd.new")

        log("installing /bsd, updating /var/db/kernel.SHA256, and configuring ddb serial sysctls")
        install_cmd = (
            "set -eux; "
            "chown root:wheel /bsd.new && chmod 700 /bsd.new; "
            "if [ -f /bsd ] && [ ! -f /obsd ]; then ln -f /bsd /obsd; fi; "
            "mv -f /bsd.new /bsd; "
            "mkdir -p /var/db && sha256 -h /var/db/kernel.SHA256 /bsd; "
            "touch /etc/sysctl.conf; "
            "grep -v -E '^ddb\\.(max_width|max_line)=' /etc/sysctl.conf > /etc/sysctl.conf.new || true; "
            "printf 'ddb.max_width=0\\nddb.max_line=0\\n' >> /etc/sysctl.conf.new; "
            "mv -f /etc/sysctl.conf.new /etc/sysctl.conf; "
            "(cd /dev && for i in $(jot - 0 31); do [ -e tap$i ] || sh MAKEDEV tap$i; done); "
            "ls -lh /bsd && sync"
        )
        ssh.run(install_cmd)

        log("powering off vm cleanly")
        ssh.run("shutdown -p now", check=False)
        vm.wait_exit(180)
    except BaseException:
        log(f"failed, see {args.log} for console output")
        vm.kill()
        raise
    finally:
        vm.kill()
    log(f"kernel installed into {target_image}")


def main():
    default_img = os.environ.get(
        "OPENBSD_IMAGE",
        os.path.join(WORKSPACE, "image", "openbsd", "openbsd.qcow2"),
    )
    default_key = os.environ.get(
        "OPENBSD_SSHKEY",
        os.path.join(WORKSPACE, "image", "openbsd", "openbsd.id_rsa"),
    )
    default_src = os.environ.get(
        "OPENBSD_SRC",
        os.path.join(WORKSPACE, "kernel", "openbsd"),
    )
    default_dir = os.path.join(default_src, "obj")
    default_log = os.path.join(WORKSPACE, "repro", "install-kernel.console.log")

    p = argparse.ArgumentParser(description="install a built OpenBSD kernel into a QCOW2 VM image")
    p.add_argument("-i", "--image", default=default_img,
                   help=f"base OpenBSD qcow2 image (default: {default_img})")
    p.add_argument("-o", "--output", default=os.environ.get("OPENBSD_OVERLAY") or None,
                   help="optional QCOW2 overlay path backed by --image (leaves --image untouched)")
    p.add_argument("-f", "--force", action="store_true",
                   help="with -o/--output, recreate the QCOW2 overlay from --image before installing")
    p.add_argument("-k", "--key", default=default_key,
                   help=f"ssh private key of the image (default: {default_key})")
    p.add_argument("-d", "--dir", "--kernel", dest="kernel_dir", default=default_dir,
                   help=f"directory containing built bsd (or direct path to bsd) (default: {default_dir})")
    p.add_argument("-j", "--jobs", type=int, default=min(os.cpu_count() or 2, 4),
                   help="vm vCPUs (default: min(nproc, 4))")
    p.add_argument("-m", "--mem", default="2G",
                   help="vm memory (default: 2G)")
    p.add_argument("-s", "--ssh-port", type=int, default=0,
                   help="host port forwarded to ssh of the vm (default: pick a free one)")
    p.add_argument("-l", "--log", default=default_log,
                   help=f"console log of the vm (default: {default_log})")
    args = p.parse_args()

    if not os.path.isfile(args.image):
        p.error(f"image '{args.image}' does not exist")
    if not os.path.isfile(args.key):
        p.error(f"ssh key '{args.key}' does not exist")
    bsd_bin = resolve_bsd_binary(args.kernel_dir)
    if not os.path.isfile(bsd_bin):
        p.error(f"built kernel '{bsd_bin}' does not exist; run 'make openbsd' first")

    args.image = os.path.realpath(args.image)
    args.key = os.path.realpath(args.key)
    bsd_bin = os.path.realpath(bsd_bin)
    args.log = os.path.realpath(args.log)

    if args.output:
        target_image = os.path.realpath(args.output)
        if target_image == args.image:
            p.error("--output must differ from --image")
        os.makedirs(os.path.dirname(target_image), exist_ok=True)
        if args.force and os.path.exists(target_image):
            os.remove(target_image)
        if not os.path.exists(target_image):
            run(["qemu-img", "create", "-f", "qcow2", "-b", args.image, "-F", "qcow2", target_image])
    else:
        target_image = args.image

    install(args, target_image, bsd_bin, args.key)


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(1))
    try:
        main()
    except (RuntimeError, subprocess.CalledProcessError) as e:
        sys.exit(f"error: {e}")
