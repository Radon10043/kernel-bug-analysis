# workspace for kernel bug analysis

## Setup

Clone the kernel trees and syzkaller:
```bash
git clone https://github.com/torvalds/linux kernel/linux
git clone https://github.com/freebsd/freebsd-src kernel/freebsd
git clone https://github.com/openbsd/src kernel/openbsd
git clone https://github.com/NetBSD/src kernel/netbsd
git clone https://github.com/asterinas/asterinas kernel/asterinas
git clone https://github.com/google/syzkaller
```

Set max size of ccache:
```bash
ccache -M 50G
```

### Linux

```bash
# Build syzkaller host + linux_amd64 tools
make syzutils-linux

# Create Debian VM image under image/debian/trixie/
scripts/linux/create-image.sh -D image/debian/trixie

# Build Linux kernel
make linux

# Single-shot repro
scripts/linux/qemu.sh        # pass -g to enable GDB stub on 127.0.0.1:1234 (nokaslr)
scripts/linux/exec-c.sh      # or scripts/linux/exec-syz.sh
scripts/linux/symbolize.sh
```

### FreeBSD

```bash
# Create FreeBSD VM image(s) under image/freebsd/ (or symlink existing images there)
# dev.qcow2 (stock kernel, used to build syzkaller freebsd_amd64 binaries):
scripts/freebsd/create-image.py -i 15.0
# 15.0.0.qcow2 (with custom KCOV/KASAN kernel):
scripts/freebsd/create-image.py -i 15.0 -k 15.0.0 -c config/freebsd/freebsd.config

# Build syzkaller host tools + bin/freebsd_amd64 inside the FreeBSD VM
make syzutils-freebsd

# Cross-build FreeBSD kernel on Linux host (outputs to kernel/freebsd/build/dist/boot/kernel)
make freebsd

# Install the newly built kernel into a QCOW2 overlay (leaves base image untouched)
FREEBSD_IMAGE=image/freebsd/15.0.0.qcow2 \
FREEBSD_OVERLAY=repro/freebsd-test.qcow2 \
    make freebsd-install

# Single-shot repro
scripts/freebsd/qemu.sh -i repro/freebsd-test.qcow2
scripts/freebsd/exec-c.sh    # or scripts/freebsd/exec-syz.sh
scripts/freebsd/symbolize.sh
```

### OpenBSD

```bash
# Create OpenBSD VM image(s) under image/openbsd/ (or symlink existing images there)
# openbsd.qcow2 (stock kernel, used to build syzkaller openbsd_amd64 binaries and kernels):
scripts/openbsd/create-image.py -i 8.0
# Custom KCOV/WITNESS kernel image at a specific commit:
scripts/openbsd/create-image.py -i 8.0 -k <40-hex-commit> -c config/openbsd/openbsd.config

# Build syzkaller host tools + bin/openbsd_amd64 inside the OpenBSD VM
make syzutils-openbsd

# Build OpenBSD kernel (outputs bsd and unstripped bsd.gdb to kernel/openbsd/obj)
make openbsd

# Install the newly built kernel into a QCOW2 overlay (leaves base image untouched)
OPENBSD_IMAGE=image/openbsd/openbsd.qcow2 \
OPENBSD_OVERLAY=repro/openbsd-test.qcow2 \
    make openbsd-install

# Single-shot repro
scripts/openbsd/qemu.sh -i repro/openbsd-test.qcow2
scripts/openbsd/exec-c.sh    # or scripts/openbsd/exec-syz.sh
scripts/openbsd/symbolize.sh
```

### NetBSD

```bash
# Create NetBSD VM image under image/netbsd/ (or symlink existing images there)
scripts/netbsd/create-image.py -i 10.1

# Cross-build NetBSD kernel on Linux host (outputs netbsd and netbsd.gdb to kernel/netbsd/build/obj)
# Pass --distribution once when you also need the sysroot for `make syzutils-netbsd` or `exec-c.sh --cross`:
make netbsd

# Cross-build syzkaller host tools + bin/netbsd_amd64 on Linux (requires tools/ and dest/ sysroot)
make syzutils-netbsd

# Install the newly built /netbsd into a QCOW2 overlay (leaves base image untouched)
NETBSD_IMAGE=image/netbsd/netbsd.qcow2 \
NETBSD_OVERLAY=repro/netbsd-test.qcow2 \
    make netbsd-install

# Single-shot repro
scripts/netbsd/qemu.sh -i repro/netbsd-test.qcow2
scripts/netbsd/exec-c.sh     # or scripts/netbsd/exec-syz.sh
scripts/netbsd/symbolize.sh
```

### Asterinas

```bash
# Build syzkaller host + linux_amd64 tools
make syzutils-asterinas

# Build Asterinas kernel (outputs bzImage and unstripped vmlinux to kernel/asterinas/)
# Uses config/asterinas/asterinas.toml (kcov = false, kasan = false) by default:
make asterinas

# Create NixOS VM image under image/asterinas/ (or symlink an existing image dir there)
scripts/asterinas/create-image.sh -k kernel/asterinas -o image/asterinas

# Install the newly built kernel into a sparse image copy (leaves base image untouched)
ASTERINAS_IMAGE=image/asterinas/asterinas.img \
ASTERINAS_OVERLAY=image/asterinas/asterinas-test.img \
    make asterinas-install

# Single-shot repro
scripts/asterinas/qemu.sh -i image/asterinas/asterinas-test.img
scripts/asterinas/exec-c.sh
```

## How to print debug messages with low cost

### Linux

Use `trace_printk` (same usage as `printk`), e.g.:
```c
trace_printk("ptr=%p\n", ptr);
```

Remember to add `ftrace_dump_on_oops` to the QEMU command (already included in `scripts/linux/qemu.sh`); debug info will be printed after a kernel crash:
```bash
qemu-system-x86_64 \
    ...
    -append "root=/dev/sda console=ttyS0 ftrace_dump_on_oops"
```

### FreeBSD

Use `printf()` (or `CTR*` with `options KTR`) for kernel diagnostics; FreeBSD KDB automatically prints symbolic stack backtraces to the serial console on panic/trap.

### OpenBSD

Use `printf()` (or `db_printf()`) for kernel diagnostics; OpenBSD DDB automatically prints symbolic stack backtraces (`Stopped at ...`) to the serial console on panic/trap when `ddb.panic=1` (`ddb.max_width=0` and `ddb.max_line=0` disable 80-column wrapping and `--db_more--` pagination).

### NetBSD

Use `printf()` (or `db_printf()`) for kernel diagnostics; NetBSD DDB automatically prints symbolic stack backtraces (`cpuN: Begin traceback...`) to the serial console on panic (`ddb.lines=0` and `ddb.maxwidth=0` disable pagination and 80-column wrapping, and `ddb.onpanic=0` prints the traceback and exits cleanly under QEMU `-no-reboot`).

### Asterinas

Use `ostd::early_println!()` (or `log::error!()`, since default `loglevel=error`) to print directly to the `ttyS0` serial console without raising the global log level:
```rust
ostd::early_println!("len={:#x}", len);
```
