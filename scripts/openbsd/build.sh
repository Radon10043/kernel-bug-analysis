#!/usr/bin/env bash

# Build an OpenBSD kernel natively on OpenBSD or from a Linux host via an
# OpenBSD build VM over SSH, outputting bootable `bsd` and unstripped `bsd.gdb`
# into `<SOURCEDIR>/obj` without dirtying the git working tree.
# Modeled after omnislash/scripts/openbsd/build.sh and scripts/freebsd/build.sh.
#
# usage:
#   scripts/openbsd/build.sh [-s <SOURCEDIR>] [-c <CONFIG>] [-j <JOBS>]

set -euo pipefail

WORKSPACE=$(cd "$(dirname "$0")/../.." && pwd)

SOURCEDIR="${OPENBSD_SRC:-$WORKSPACE/kernel/openbsd}"
if [[ -n "${OPENBSD_CONFIG:-}" ]]; then
    CONFIG="$OPENBSD_CONFIG"
else
    CONFIG="$WORKSPACE/config/openbsd/openbsd.config"
fi
if [[ -n "${OPENBSD_DEV_IMAGE:-}" ]]; then
    DEFAULT_IMAGE="$OPENBSD_DEV_IMAGE"
elif [[ -f "$WORKSPACE/image/openbsd/dev.qcow2" ]]; then
    DEFAULT_IMAGE="$WORKSPACE/image/openbsd/dev.qcow2"
else
    DEFAULT_IMAGE="${OPENBSD_IMAGE:-$WORKSPACE/image/openbsd/openbsd.qcow2}"
fi
IMAGE="$DEFAULT_IMAGE"
SSH_KEY="${OPENBSD_SSHKEY:-$WORKSPACE/image/openbsd/openbsd.id_rsa}"
JOBS="${JOBS:-$(nproc 2>/dev/null || sysctl -n hw.ncpuonline 2>/dev/null || echo 16)}"
MEM="${MEM:-4G}"
KERNCONF="SYZKALLER"
OBJDIR=""
CLEAN=false
EPHEMERAL=false

HOSTOS=$(go env GOHOSTOS 2>/dev/null || uname -s | tr '[:upper:]' '[:lower:]')
TARGETARCH="${OPENBSD_ARCH:-amd64}"

print_help() {
    echo "usage: $0 [ARGS]"
    echo "  args (optional, defaults to workspace paths):"
    echo "    -s, --sourcedir   <SOURCEDIR> path to openbsd source directory (default: $SOURCEDIR)"
    echo "    -c, --config      <CONFIG>    path to the kernel config file   (default: $CONFIG)"
    echo "    -o, --objdir      <OBJDIR>    output directory for bsd/bsd.gdb (default: <SOURCEDIR>/obj)"
    echo "    -j, --jobs        <JOBS>      number of parallel build jobs    (default: $JOBS)"
    echo "    -k, --kernconf    <KERNCONF>  kernel config name               (default: $KERNCONF)"
    echo "    -i, --image       <IMAGE>     OpenBSD build VM image on Linux  (default: $IMAGE)"
    echo "        --key         <SSH_KEY>   SSH private key for build VM     (default: $SSH_KEY)"
    echo "        --mem         <MEM>       build VM memory on Linux         (default: $MEM)"
    echo "        --ephemeral               boot build VM with -snapshot instead of cached overlay"
    echo "        --clean                   do a clean rebuild instead of incremental build"
    echo "    -h, --help                    print help message"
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
        -s | --sourcedir)
            need_arg "$@"
            SOURCEDIR="$2"
            shift 2
            ;;
        -c | --config)
            need_arg "$@"
            CONFIG="$2"
            shift 2
            ;;
        -o | --objdir)
            need_arg "$@"
            OBJDIR="$2"
            shift 2
            ;;
        -j | --jobs)
            need_arg "$@"
            JOBS="$2"
            shift 2
            ;;
        -k | --kernconf)
            need_arg "$@"
            KERNCONF="$2"
            shift 2
            ;;
        -i | --image)
            need_arg "$@"
            IMAGE="$2"
            shift 2
            ;;
        --key)
            need_arg "$@"
            SSH_KEY="$2"
            shift 2
            ;;
        --mem)
            need_arg "$@"
            MEM="$2"
            shift 2
            ;;
        --ephemeral)
            EPHEMERAL=true
            shift
            ;;
        --clean)
            CLEAN=true
            shift
            ;;
        -h | --help)
            print_help
            exit 0
            ;;
        *)
            echo "unknown arg: $1" >&2
            print_help >&2
            exit 1
            ;;
    esac
done

if [[ ! -d "$SOURCEDIR/sys" ]]; then
    echo "error: '$SOURCEDIR/sys' does not exist (expected OpenBSD src tree at '$SOURCEDIR')." >&2
    exit 1
fi
if [[ ! -f "$CONFIG" ]]; then
    echo "error: kernel config '$CONFIG' does not exist." >&2
    exit 1
fi

SOURCEDIR=$(realpath "$SOURCEDIR")
CONFIG=$(realpath "$CONFIG")
OBJDIR=$(realpath -m "${OBJDIR:-$SOURCEDIR/obj}")
mkdir -p "$OBJDIR"

build_openbsd_on_openbsd() {
    local conf_dst="$SOURCEDIR/sys/arch/$TARGETARCH/conf/$KERNCONF"
    local compile_dir="$SOURCEDIR/sys/arch/$TARGETARCH/compile/$KERNCONF"

    if [[ "$CONFIG" != "$(realpath -m "$conf_dst")" ]]; then
        cp "$CONFIG" "$conf_dst"
    fi
    if [[ "$CLEAN" == true && -d "$compile_dir" ]]; then
        make -C "$compile_dir" cleandir || rm -rf "$compile_dir"
    fi
    (
        cd "$SOURCEDIR/sys/arch/$TARGETARCH/conf"
        config "$KERNCONF"
        cd "../compile/$KERNCONF"
        make depend
        make -j"$JOBS"
    )

    local bsd_bin=""
    local bsd_gdb=""
    for cand_dir in "$compile_dir/obj" "$compile_dir"; do
        if [[ -f "$cand_dir/bsd" && -z "$bsd_bin" ]]; then
            bsd_bin="$cand_dir/bsd"
        fi
        if [[ -f "$cand_dir/bsd.gdb" && -z "$bsd_gdb" ]]; then
            bsd_gdb="$cand_dir/bsd.gdb"
        fi
    done

    if [[ -z "$bsd_bin" ]]; then
        echo "error: built kernel 'bsd' not found under '$compile_dir'." >&2
        exit 1
    fi
    if [[ "$(realpath "$bsd_bin")" != "$OBJDIR/bsd" ]]; then
        cp -f "$bsd_bin" "$OBJDIR/bsd"
    fi
    if [[ -n "$bsd_gdb" && "$(realpath "$bsd_gdb")" != "$OBJDIR/bsd.gdb" ]]; then
        cp -f "$bsd_gdb" "$OBJDIR/bsd.gdb"
    fi

    echo "kernel outputs staged at $OBJDIR/bsd and $OBJDIR/bsd.gdb"
    echo "you can run 'make install' under '$compile_dir' or use 'make openbsd-install'"
}

build_openbsd_on_linux() {
    if [[ ! -f "$IMAGE" ]]; then
        echo "error: OpenBSD build VM image '$IMAGE' does not exist." >&2
        echo "hint: create one with 'scripts/openbsd/create-image.py -i 8.0' or set OPENBSD_IMAGE." >&2
        exit 1
    fi
    if [[ ! -f "$SSH_KEY" ]]; then
        echo "error: OpenBSD SSH key '$SSH_KEY' does not exist." >&2
        exit 1
    fi

    IMAGE=$(realpath "$IMAGE")
    SSH_KEY=$(realpath "$SSH_KEY")

    python3 - "$SOURCEDIR" "$CONFIG" "$OBJDIR" "$IMAGE" "$SSH_KEY" \
        "$TARGETARCH" "$KERNCONF" "$JOBS" "$MEM" "$CLEAN" "$EPHEMERAL" <<'PY'
import hashlib
import json
import os
import shlex
import signal
import socket
import subprocess
import sys
import tempfile
import time

(
    sourcedir,
    config_path,
    objdir,
    base_image,
    ssh_key,
    target_arch,
    kernconf,
    jobs_str,
    mem,
    clean_str,
    ephemeral_str,
) = sys.argv[1:]

jobs = int(jobs_str)
clean = clean_str == "true"
ephemeral = ephemeral_str == "true"


def log(msg: str) -> None:
    print(f"[build-openbsd] {msg}", flush=True)


def run(cmd: list[str], **kwargs):
    log("$ " + " ".join(cmd))
    return subprocess.run(cmd, check=True, **kwargs)


def free_port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def sha256_file(path: str) -> str:
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(65536), b""):
            h.update(chunk)
    return h.hexdigest()


def scan_sys_tree(src_root: str) -> dict[str, list[int]]:
    sys_dir = os.path.join(src_root, "sys")
    entries: dict[str, list[int]] = {}
    for root, dirs, files in os.walk(sys_dir):
        # Skip nested obj directories or VCS metadata inside sys/
        dirs[:] = [d for d in dirs if d not in ("obj", ".git", "CVS")]
        rel_root = os.path.relpath(root, src_root)
        if rel_root.startswith(f"sys/arch/{target_arch}/compile/"):
            dirs[:] = []
            continue
        for fname in files:
            if fname == kernconf and rel_root == f"sys/arch/{target_arch}/conf":
                continue
            full = os.path.join(root, fname)
            try:
                st = os.lstat(full)
            except OSError:
                continue
            rel = os.path.join(rel_root, fname)
            entries[rel] = [st.st_size, st.st_mtime_ns, st.st_mode]
    return entries


def choose_remote_src(host_src: str) -> tuple[str, str]:
    reserved = ("/bin/", "/sbin/", "/usr/", "/etc/", "/var/", "/dev/", "/stand/")
    norm = host_src.rstrip("/") + "/"
    if any(norm.startswith(p) for p in reserved):
        return "/root/openbsd-src", f"-ffile-prefix-map=/root/openbsd-src={host_src}"
    return host_src, ""


class VM:
    def __init__(self, image: str, snapshot: bool, ssh_port: int, smp: int, mem_spec: str, logfile: str):
        cmd = [
            "qemu-system-x86_64",
            "-enable-kvm",
            "-cpu", "host,migratable=off",
            "-m", mem_spec,
            "-smp", str(smp),
            "-device", "virtio-rng-pci",
            "-device", "virtio-net-pci,netdev=net0",
            "-netdev", f"user,id=net0,restrict=on,hostfwd=tcp:127.0.0.1:{ssh_port}-:22",
            "-hda", image,
            "-display", "none",
            "-serial", f"file:{logfile}",
            "-monitor", "none",
        ]
        if snapshot:
            cmd.append("-snapshot")
        log("$ " + " ".join(cmd))
        self.proc = subprocess.Popen(cmd, stdin=subprocess.DEVNULL)

    def wait_exit(self, timeout: int = 180) -> None:
        try:
            self.proc.wait(timeout)
        except subprocess.TimeoutExpired as exc:
            raise RuntimeError("build VM did not power off cleanly") from exc

    def kill(self) -> None:
        if self.proc.poll() is None:
            self.proc.kill()
            self.proc.wait()


class SSH:
    def __init__(self, key: str, port: int, vm: VM):
        self.vm = vm
        self.base = [
            "ssh", "-F", "/dev/null",
            "-i", key, "-p", str(port),
            "-o", "UserKnownHostsFile=/dev/null",
            "-o", "StrictHostKeyChecking=no",
            "-o", "IdentitiesOnly=yes",
            "-o", "BatchMode=yes",
            "-o", "LogLevel=ERROR",
            "-o", "ConnectTimeout=10",
            "-o", "ServerAliveInterval=30",
            "root@127.0.0.1",
        ]

    def run(self, cmd: str, check: bool = True, **kwargs):
        kwargs.setdefault("stdin", subprocess.DEVNULL)
        return subprocess.run(self.base + [cmd], check=check, **kwargs)

    def wait(self, timeout: int = 300) -> None:
        deadline = time.time() + timeout
        while time.time() < deadline:
            if self.vm.proc.poll() is not None:
                raise RuntimeError("qemu exited while waiting for ssh")
            if self.run("true", check=False, stderr=subprocess.DEVNULL).returncode == 0:
                return
            time.sleep(2)
        raise RuntimeError("timeout waiting for ssh into OpenBSD build VM")

    def put_bytes(self, data: bytes, remote_path: str) -> None:
        self.run(f"cat > {shlex.quote(remote_path)}", stdin=None, input=data)

    def pipe_tar_up(self, local_cmd: list[str], remote_cmd: str) -> None:
        log("$ " + " ".join(local_cmd[:8]) + (" ..." if len(local_cmd) > 8 else "") + " | ssh " + remote_cmd)
        p1 = subprocess.Popen(local_cmd, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE)
        assert p1.stdout is not None
        p2 = subprocess.Popen(self.base + [remote_cmd], stdin=p1.stdout)
        p1.stdout.close()
        rc2, rc1 = p2.wait(), p1.wait()
        if rc1 or rc2:
            raise RuntimeError(f"tar upload failed ({rc1}, {rc2})")

    def download_file(self, remote_path: str, local_path: str) -> None:
        log(f"$ ssh cat {remote_path} > {local_path}")
        with open(local_path, "wb") as out:
            self.run(f"cat {shlex.quote(remote_path)}", stdout=out)


signal.signal(signal.SIGTERM, lambda *_: sys.exit(1))

overlay_path = os.path.join(objdir, ".build-vm.qcow2")
dirty_path = os.path.join(objdir, ".build-vm.dirty")
manifest_path = os.path.join(objdir, ".sync-manifest.json")
build_log = os.path.join(objdir, "build-vm.console.log")

remote_src, prefix_map_flag = choose_remote_src(sourcedir)
current_tree = scan_sys_tree(sourcedir)
config_sha = sha256_file(config_path)
base_st = os.stat(base_image)
base_sig = [base_image, base_st.st_size, base_st.st_mtime_ns]

prev_manifest = None
if not ephemeral:
    if clean or os.path.exists(dirty_path):
        if os.path.exists(dirty_path):
            log("previous build VM did not shut down cleanly; recreating build cache overlay")
        for p in (overlay_path, dirty_path, manifest_path):
            if os.path.exists(p):
                os.remove(p)
    if os.path.isfile(overlay_path) and os.path.isfile(manifest_path):
        try:
            with open(manifest_path, encoding="utf-8") as mf:
                prev_manifest = json.load(mf)
        except (OSError, ValueError):
            prev_manifest = None
        if (
            prev_manifest is None
            or prev_manifest.get("base_sig") != base_sig
            or prev_manifest.get("remote_src") != remote_src
            or prev_manifest.get("target_arch") != target_arch
        ):
            log("base image or build target changed; recreating build cache overlay")
            for p in (overlay_path, manifest_path):
                if os.path.exists(p):
                    os.remove(p)
            prev_manifest = None
    elif os.path.exists(overlay_path):
        os.remove(overlay_path)

    if not os.path.exists(overlay_path):
        run(["qemu-img", "create", "-f", "qcow2", "-b", base_image, "-F", "qcow2", overlay_path])
        prev_manifest = None

vm_image = base_image if ephemeral else overlay_path
port = free_port()
if not ephemeral:
    with open(dirty_path, "w", encoding="utf-8") as df:
        df.write(f"{os.getpid()}\n")

vm = VM(vm_image, ephemeral, port, max(1, min(jobs, os.cpu_count() or jobs)), mem, build_log)
ssh = SSH(ssh_key, port, vm)
try:
    log(f"waiting for OpenBSD build VM ssh on port {port}")
    ssh.wait()

    compile_rel = f"sys/arch/{target_arch}/compile/{kernconf}"
    conf_rel = f"sys/arch/{target_arch}/conf/{kernconf}"
    need_reconfig = True

    if prev_manifest is None:
        log(f"uploading full sys/ tree into {remote_src}/sys")
        ssh.pipe_tar_up(
            [
                "tar", "-C", sourcedir, "--format=ustar",
                f"--exclude=sys/arch/{target_arch}/compile/{kernconf}",
                "--exclude=*/obj",
                "--exclude=*/CVS",
                "-cf", "-", "sys",
            ],
            f"rm -rf {shlex.quote(remote_src)} /usr/obj{shlex.quote(remote_src)} && "
            f"mkdir -p {shlex.quote(remote_src)} && "
            f"tar -C {shlex.quote(remote_src)} -xf -",
        )
    else:
        prev_files: dict[str, list[int]] = prev_manifest.get("files", {})
        changed = [p for p, meta in current_tree.items() if prev_files.get(p) != meta]
        removed = [p for p in prev_files if p not in current_tree]
        log(f"incremental sync: {len(changed)} changed/new file(s), {len(removed)} removed file(s)")

        if removed:
            rm_args = " ".join(shlex.quote(os.path.join(remote_src, p)) for p in removed)
            ssh.run(f"rm -f {rm_args}")

        if changed:
            with tempfile.NamedTemporaryFile("w", encoding="utf-8", delete=False) as tf:
                for p in changed:
                    tf.write(p + "\n")
                list_file = tf.name
            try:
                ssh.pipe_tar_up(
                    ["tar", "-C", sourcedir, "--format=ustar", "-T", list_file, "-cf", "-"],
                    f"mkdir -p {shlex.quote(remote_src)} && tar -C {shlex.quote(remote_src)} -xf -",
                )
            finally:
                os.remove(list_file)

        config_meta_changed = any(
            p.startswith("sys/conf/") or p.startswith(f"sys/arch/{target_arch}/conf/")
            for p in (*changed, *removed)
        )
        need_reconfig = (
            prev_manifest.get("config_sha") != config_sha
            or prev_manifest.get("kernconf") != kernconf
            or config_meta_changed
        )

    with open(config_path, "rb") as cf:
        config_bytes = cf.read()
    if need_reconfig or prev_manifest is None:
        ssh.put_bytes(config_bytes, f"{remote_src}/{conf_rel}")

    copts_arg = f"COPTS={shlex.quote(prefix_map_flag)}" if prefix_map_flag else ""
    build_lines = [
        ". /root/.profile 2>/dev/null || true",
        "set -eux",
        f"cd {shlex.quote(remote_src)}/sys/arch/{shlex.quote(target_arch)}/conf",
    ]
    if prev_manifest is None:
        build_lines += [
            f"rm -rf ../compile/{shlex.quote(kernconf)}",
            f"config {shlex.quote(kernconf)}",
            f"cd ../compile/{shlex.quote(kernconf)}",
            "make depend",
        ]
    elif need_reconfig:
        build_lines += [
            f"config {shlex.quote(kernconf)}",
            f"cd ../compile/{shlex.quote(kernconf)}",
            "make depend",
        ]
    else:
        build_lines += [
            f"cd ../compile/{shlex.quote(kernconf)}",
            f"if [ ! -f Makefile ] && [ ! -f obj/Makefile ]; then cd ../../conf && config {shlex.quote(kernconf)} && cd ../compile/{shlex.quote(kernconf)} && make depend; fi",
        ]
    build_lines.append(f"make -j{jobs} {copts_arg}".strip())

    log(f"compiling OpenBSD kernel ({kernconf}) with -j{jobs}")
    ssh.run("sh -s", stdin=None, input=("\n".join(build_lines) + "\n").encode())

    remote_compile = f"{remote_src}/{compile_rel}"
    probe = ssh.run(
        f"for d in {shlex.quote(remote_compile)}/obj {shlex.quote(remote_compile)}; do "
        f"if [ -f \"$d/bsd\" ]; then echo \"$d\"; exit 0; fi; done; exit 1",
        stdout=subprocess.PIPE,
        text=True,
    ).stdout.strip()

    for artifact in ("bsd", "bsd.gdb"):
        tmp_dst = os.path.join(objdir, f".{artifact}.tmp")
        final_dst = os.path.join(objdir, artifact)
        ssh.download_file(f"{probe}/{artifact}", tmp_dst)
        with open(tmp_dst, "rb") as af:
            if af.read(4) != b"\x7fELF":
                raise RuntimeError(f"downloaded {artifact} is not a valid ELF binary")
        os.replace(tmp_dst, final_dst)

    if not ephemeral:
        log("powering off build VM cleanly to persist object cache")
        ssh.run("sync && shutdown -p now", check=False)
        vm.wait_exit(180)
        with open(manifest_path, "w", encoding="utf-8") as mf:
            json.dump(
                {
                    "base_sig": base_sig,
                    "remote_src": remote_src,
                    "target_arch": target_arch,
                    "kernconf": kernconf,
                    "config_sha": config_sha,
                    "files": current_tree,
                },
                mf,
            )
        if os.path.exists(dirty_path):
            os.remove(dirty_path)
except BaseException:
    log(f"build failed; console output saved at {build_log}")
    raise
finally:
    vm.kill()

log(f"kernel artifacts ready: {os.path.join(objdir, 'bsd')} and {os.path.join(objdir, 'bsd.gdb')}")
log("run 'make openbsd-install' (or scripts/openbsd/install-kernel.py) to install into an OpenBSD VM image")
PY
}

echo "building openbsd kernel ($KERNCONF) on $HOSTOS ($TARGETARCH) ..."
case "$HOSTOS" in
    openbsd)
        build_openbsd_on_openbsd
        ;;
    linux)
        build_openbsd_on_linux
        ;;
    *)
        echo "error: unsupported host OS '$HOSTOS' (expected openbsd or linux)." >&2
        exit 1
        ;;
esac
echo "done!"
