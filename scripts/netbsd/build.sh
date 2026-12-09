#!/usr/bin/env bash

# Cross-build (on Linux) or natively build (on NetBSD) a NetBSD kernel using
# NetBSD's ./build.sh, producing bootable `netbsd` and debug symbols `netbsd.gdb`.
# Modeled after scripts/freebsd/build.sh and scripts/openbsd/build.sh.
#
# usage:
#   scripts/netbsd/build.sh [-s <SOURCEDIR>] [-c <CONFIG>] [-j <JOBS>]

set -euo pipefail

WORKSPACE=$(cd "$(dirname "$0")/../.." && pwd)

# defaults
SOURCEDIR="${NETBSD_SRC:-$WORKSPACE/kernel/netbsd}"
if [[ -n "${NETBSD_CONFIG:-}" ]]; then
    CONFIG="$NETBSD_CONFIG"
else
    CONFIG="$WORKSPACE/config/netbsd/netbsd.config"
fi
ARCH="${NETBSD_ARCH:-amd64}"
JOBS="${JOBS:-$(nproc 2>/dev/null || sysctl -n hw.ncpu 2>/dev/null || echo 16)}"
KERNCONF="${NETBSD_KERNCONF:-}"
COMPILER="${NETBSD_COMPILER:-}"
TOOLDIR="${NETBSD_TOOLDIR:-}"
OBJDIR="${NETBSD_OBJDIR:-}"
DESTDIR="${NETBSD_DESTDIR:-}"
CLEAN=false
FORCE_TOOLS=false
BUILD_DIST=false

print_help() {
    echo "usage: $0 [ARGS]"
    echo "  args (optional, defaults to workspace paths):"
    echo "    -s, --sourcedir     <SOURCEDIR> path to NetBSD src tree           (default: $SOURCEDIR)"
    echo "    -c, --config        <CONFIG>    path to kernel config file        (default: $CONFIG)"
    echo "    -a, --arch          <ARCH>      target NetBSD machine/arch        (default: $ARCH)"
    echo "    -j, --jobs          <JOBS>      number of parallel build jobs     (default: $JOBS)"
    echo "    -k, --kernconf      <KERNCONF>  kernel config name                (default: SYZKALLER, or GENERIC if config is GENERIC)"
    echo "    -T, --tooldir       <TOOLDIR>   NetBSD build.sh TOOLDIR           (default: auto-detect sibling ../tools or SRC/build/tools)"
    echo "    -O, --objdir        <OBJDIR>    NetBSD build.sh OBJDIR            (default: SRC/build/obj)"
    echo "    -D, --destdir       <DESTDIR>   NetBSD build.sh DESTDIR           (default: auto-detect sibling ../dest or SRC/build/dest)"
    echo "        --compiler      <COMPILER>  compiler: gcc or clang            (default: auto-detect from TOOLDIR, else gcc)"
    echo "        --tools                     rebuild NetBSD cross-tools before building the kernel"
    echo "        --distribution              also build userland distribution into DESTDIR (needed for syz-executor)"
    echo "        --clean                     perform a clean rebuild (omit -u)"
    echo "    -h, --help                      print help message"
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        -s | --sourcedir)
            SOURCEDIR="$2"
            shift 2
            ;;
        -c | --config)
            CONFIG="$2"
            shift 2
            ;;
        -a | --arch)
            ARCH="$2"
            shift 2
            ;;
        -j | --jobs)
            JOBS="$2"
            shift 2
            ;;
        -k | --kernconf)
            KERNCONF="$2"
            shift 2
            ;;
        -T | --tooldir)
            TOOLDIR="$2"
            shift 2
            ;;
        -O | --objdir)
            OBJDIR="$2"
            shift 2
            ;;
        -D | --destdir)
            DESTDIR="$2"
            shift 2
            ;;
        --compiler)
            COMPILER="$2"
            shift 2
            ;;
        --tools)
            FORCE_TOOLS=true
            shift
            ;;
        --distribution)
            BUILD_DIST=true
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

if [[ ! -d "$SOURCEDIR" ]]; then
    echo "error: '$SOURCEDIR' does not exist." >&2
    exit 1
fi
if [[ ! -x "$SOURCEDIR/build.sh" ]]; then
    echo "error: '$SOURCEDIR/build.sh' not found; point -s to a NetBSD src checkout." >&2
    exit 1
fi
if [[ ! -f "$CONFIG" ]]; then
    echo "error: '$CONFIG' does not exist." >&2
    exit 1
fi
if [[ -n "$COMPILER" && "$COMPILER" != "gcc" && "$COMPILER" != "clang" ]]; then
    echo "error: unsupported --compiler '$COMPILER' (expected 'gcc' or 'clang')." >&2
    exit 1
fi

SOURCEDIR=$(realpath "$SOURCEDIR")
CONFIG=$(realpath "$CONFIG")

if [[ -z "$KERNCONF" ]]; then
    cfg_base=$(basename "$CONFIG")
    if [[ "$cfg_base" == "GENERIC" || "$cfg_base" == "ALL" || "$cfg_base" == "MICROVM" ]]; then
        KERNCONF="$cfg_base"
    else
        KERNCONF="SYZKALLER"
    fi
fi

BUILD_ROOT="$SOURCEDIR/build"
if [[ -z "$TOOLDIR" ]]; then
    if [[ ! -x "$BUILD_ROOT/tools/bin/nbconfig" && -x "$SOURCEDIR/../tools/bin/nbconfig" ]]; then
        TOOLDIR=$(realpath "$SOURCEDIR/../tools")
    else
        TOOLDIR="$BUILD_ROOT/tools"
    fi
fi
if [[ -z "$OBJDIR" ]]; then
    OBJDIR="$BUILD_ROOT/obj"
fi
if [[ -z "$DESTDIR" ]]; then
    if [[ ! -d "$BUILD_ROOT/dest/usr/include" && -d "$SOURCEDIR/../dest/usr/include" ]]; then
        DESTDIR=$(realpath "$SOURCEDIR/../dest")
    else
        DESTDIR="$BUILD_ROOT/dest"
    fi
fi

mkdir -p "$TOOLDIR" "$OBJDIR" "$DESTDIR"
TOOLDIR=$(realpath "$TOOLDIR")
OBJDIR=$(realpath "$OBJDIR")
DESTDIR=$(realpath "$DESTDIR")

TRIPLE="$ARCH--netbsd"
if [[ "$ARCH" == "amd64" ]]; then
    TRIPLE="x86_64--netbsd"
fi
if [[ -z "$COMPILER" ]]; then
    if [[ -x "$TOOLDIR/bin/${TRIPLE}-clang" && ! -x "$TOOLDIR/bin/${TRIPLE}-gcc" ]]; then
        COMPILER="clang"
    else
        COMPILER="gcc"
    fi
fi

CONF_DST="$SOURCEDIR/sys/arch/$ARCH/conf/$KERNCONF"
if [[ "$CONFIG" != "$(realpath -m "$CONF_DST")" ]]; then
    cp "$CONFIG" "$CONF_DST"
fi

BUILD_ARGS=(
    -m "$ARCH"
    -U
    -j "$JOBS"
    -T "$TOOLDIR"
    -O "$OBJDIR"
    -D "$DESTDIR"
    -V MKCTF=no
)
if [[ "$CLEAN" == false ]]; then
    BUILD_ARGS+=(-u)
fi
if [[ "$COMPILER" == "clang" ]]; then
    BUILD_ARGS+=(-V MKLLVM=yes -V MKGCC=no -V HAVE_LLVM=yes)
fi

TOOLS_STAMP="$TOOLDIR/.tools.${ARCH}.${COMPILER}.done"
NEED_TOOLS=false
if [[ "$FORCE_TOOLS" == true || "$CLEAN" == true ]]; then
    NEED_TOOLS=true
elif [[ ! -x "$TOOLDIR/bin/nbconfig" || ! -x "$TOOLDIR/bin/nbmake-${ARCH}" ]]; then
    NEED_TOOLS=true
elif [[ ! -f "$TOOLS_STAMP" && ! -x "$TOOLDIR/bin/nbmake" ]]; then
    NEED_TOOLS=true
fi

echo "building NetBSD kernel ($KERNCONF, arch=$ARCH, compiler=$COMPILER) ..."
echo "  src:     $SOURCEDIR"
echo "  tools:   $TOOLDIR"
echo "  obj:     $OBJDIR"
echo "  dest:    $DESTDIR"

cd "$SOURCEDIR"

if [[ "$NEED_TOOLS" == true ]]; then
    echo "==> building NetBSD toolchain (tools) ..."
    ./build.sh "${BUILD_ARGS[@]}" tools
    touch "$TOOLS_STAMP"
fi

if [[ "$BUILD_DIST" == true ]]; then
    echo "==> building NetBSD distribution into $DESTDIR ..."
    ./build.sh "${BUILD_ARGS[@]}" distribution
fi

echo "==> building NetBSD kernel and symbols (kernel.gdb=$KERNCONF) ..."
./build.sh "${BUILD_ARGS[@]}" "kernel.gdb=$KERNCONF"

KERNEL_DIR="$OBJDIR/sys/arch/$ARCH/compile/$KERNCONF"
if [[ ! -f "$KERNEL_DIR/netbsd" ]]; then
    FOUND_KERN=$(find "$OBJDIR" -maxdepth 6 -name netbsd -type f -path "*/$KERNCONF/netbsd" -print -quit 2>/dev/null || true)
    if [[ -n "$FOUND_KERN" ]]; then
        KERNEL_DIR=$(dirname "$FOUND_KERN")
    fi
fi

if [[ ! -f "$KERNEL_DIR/netbsd" ]]; then
    echo "error: build finished but compiled 'netbsd' was not found under '$OBJDIR'." >&2
    exit 1
fi

ln -sf "$KERNEL_DIR/netbsd" "$OBJDIR/netbsd"
if [[ -f "$KERNEL_DIR/netbsd.gdb" ]]; then
    ln -sf "$KERNEL_DIR/netbsd.gdb" "$OBJDIR/netbsd.gdb"
fi

echo "kernel built at: $KERNEL_DIR/netbsd"
if [[ -f "$KERNEL_DIR/netbsd.gdb" ]]; then
    echo "symbols built at: $KERNEL_DIR/netbsd.gdb"
fi
echo "staged links in: $OBJDIR/netbsd and $OBJDIR/netbsd.gdb"
echo "run 'make netbsd-install' (or scripts/netbsd/install-kernel.py) to install it into a NetBSD VM image"
echo "done!"
