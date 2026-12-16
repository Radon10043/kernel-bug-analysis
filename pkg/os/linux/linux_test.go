package linux_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Radon10043/kia/pkg/cli"
	"github.com/Radon10043/kia/pkg/os/linux"
	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/repro"
	"github.com/Radon10043/kia/pkg/workspace"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

func setupFakeWorkspace(t *testing.T) string {
	t.Helper()
	ws := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(ws, "Makefile"), []byte("all:\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(ws, "config", "linux"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "config", "linux", "linux.config"), []byte("CONFIG_KASAN=y\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "config", "linux", "repro.cfg"), []byte(`{"target":"linux/amd64","workdir":"__WORKDIR__"}`), 0o644))
	return ws
}

func writeFakeLinuxTree(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "arch", "x86", "boot"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "scripts"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Makefile"), []byte("VERSION = 6\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "arch", "x86", "boot", "bzImage"), []byte("fake-bzimage"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "vmlinux"), []byte{0x7f, 'E', 'L', 'F', 0x02}, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "scripts", "decode_stacktrace.sh"), []byte("#!/bin/sh\ncat\n"), 0o755))
}

func writeFakeSyzDir(t *testing.T, dir string, withBinaries bool) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Makefile"), []byte("all:\n"), 0o644))
	if withBinaries {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "bin", "linux_amd64"), 0o755))
		for _, p := range []string{
			filepath.Join(dir, "bin", "syz-symbolize"),
			filepath.Join(dir, "bin", "syz-prog2c"),
			filepath.Join(dir, "bin", "syz-crush"),
			filepath.Join(dir, "bin", "linux_amd64", "syz-execprog"),
			filepath.Join(dir, "bin", "linux_amd64", "syz-executor"),
		} {
			require.NoError(t, os.WriteFile(p, []byte{0x7f, 'E', 'L', 'F', 0x02}, 0o755))
		}
	}
}

func TestRegisteredActionsAndZeroShorthands(t *testing.T) {
	root := cli.NewRootCommand(&platform.Runtime{})

	expected := []string{"build", "qemu", "exec", "symbolize", "prog2c", "extract", "create-image", "crush", "doctor", "version"}
	got := map[string]bool{}
	for _, c := range root.Commands() {
		got[c.Name()] = true
	}
	for _, name := range expected {
		require.True(t, got[name], "missing expected top-level command %q", name)
	}
	for _, forbidden := range []string{"install", "build-syz", "syz-cfg", "verify", "clean-repro"} {
		require.False(t, got[forbidden], "unexpected command %q present in phase 1", forbidden)
	}

	// Enforce pure long-only flags across every command in the tree.
	cli.VisitAllFlags(root, func(c *cobra.Command, f *pflag.Flag) {
		require.Empty(t, f.Shorthand, "command %q flag -%s must not have a shorthand", c.CommandPath(), f.Name)
	})
}

func TestDefaultPathsWorkdir(t *testing.T) {
	wsRoot := setupFakeWorkspace(t)
	lt := &linux.Platform{}

	pWorkdir := lt.DefaultPaths(workspace.Workspace{Root: wsRoot})
	require.Equal(t, filepath.Join(wsRoot, ".workdir", "kernel", "linux"), pWorkdir.KernelDir)
	require.Equal(t, filepath.Join(wsRoot, ".workdir", "repro"), pWorkdir.ReproDir)
	require.Equal(t, filepath.Join(wsRoot, ".workdir", "syzkaller"), pWorkdir.SyzkallerDir)
	require.Equal(t, filepath.Join(wsRoot, "config", "linux", "linux.config"), pWorkdir.ConfigFile)

	// Verify trixie -> bookworm -> bullseye fallback under .workdir/image/debian.
	bwImg := filepath.Join(wsRoot, ".workdir", "image", "debian", "bookworm", "bookworm.img")
	bwKey := filepath.Join(wsRoot, ".workdir", "image", "debian", "bookworm", "bookworm.id_rsa")
	require.NoError(t, os.MkdirAll(filepath.Dir(bwImg), 0o755))
	require.NoError(t, os.WriteFile(bwImg, []byte("img"), 0o644))
	require.NoError(t, os.WriteFile(bwKey, []byte("key"), 0o600))

	pFallback := lt.DefaultPaths(workspace.Workspace{Root: wsRoot})
	require.Equal(t, bwImg, pFallback.ImagePath)
	require.Equal(t, bwKey, pFallback.SSHKey)
}

func TestBuildQEMUArgsFourArchitectures(t *testing.T) {
	// x86_64 KVM + SMP=2 + GDB (auto nokaslr) + extra qcow2 disk + initrd
	x86Info, err := workspace.ResolveLinuxArch("x86_64")
	require.NoError(t, err)
	x86Args, err := linux.BuildQEMUArgs(&linux.QEMUOpts{
		CommonQEMUOpts: platform.CommonQEMUOpts{
			SSHPort:     2324,
			QMPPort:     27617,
			MonitorPort: 27618,
			MemMB:       2048,
			SMP:         2,
		},
		GDB:     true,
		Freeze:  true,
		Cmdline: []string{"kasan_multi_shot"},
	}, linux.ResolvedQEMU{
		ArchInfo:    x86Info,
		KernelImage: "/k/bzImage",
		RootImage:   "/img/trixie.img",
		RootFormat:  "raw",
		ExtraDisks:  []linux.DiskSpec{{Path: "/img/s1.qcow2", Format: "qcow2"}},
		InitrdPath:  "/img/initrd.img",
		EnableKVM:   true,
	}, []string{"-d", "guest_errors"})
	require.NoError(t, err)
	require.Contains(t, x86Args, "2,sockets=2,cores=1,threads=1")
	require.Contains(t, x86Args, "-enable-kvm")
	require.Contains(t, x86Args, "host,migratable=off")
	require.Contains(t, x86Args, "tcp:127.0.0.1:1234")
	require.Contains(t, x86Args, "-S")
	require.Contains(t, x86Args, "e1000,netdev=net0")
	require.Contains(t, x86Args, "file=/img/s1.qcow2,format=qcow2,index=1,media=disk")
	require.Contains(t, x86Args, "-snapshot")
	require.Contains(t, x86Args, "-initrd")
	require.Contains(t, x86Args, "root=/dev/sda console=ttyS0 ftrace_dump_on_oops nokaslr kasan_multi_shot")
	require.Equal(t, []string{"-d", "guest_errors"}, x86Args[len(x86Args)-2:])

	// aarch64 TCG + --kaslr + --no-snapshot + --no-restrict
	arm64Info, err := workspace.ResolveLinuxArch("arm64")
	require.NoError(t, err)
	arm64Args, err := linux.BuildQEMUArgs(&linux.QEMUOpts{
		CommonQEMUOpts: platform.CommonQEMUOpts{
			SSHPort:    2324,
			MemMB:      4096,
			SMP:        2,
			NoSnapshot: true,
		},
		GDBPort:    1235,
		KASLR:      true,
		NoRestrict: true,
	}, linux.ResolvedQEMU{
		ArchInfo:    arm64Info,
		KernelImage: "/k/Image",
		RootImage:   "/img/arm64.img",
		RootFormat:  "raw",
		EnableKVM:   false,
	}, nil)
	require.NoError(t, err)
	require.Contains(t, arm64Args, "virt,virtualization=on,gic-version=3")
	require.Contains(t, arm64Args, "cortex-a57")
	require.Contains(t, arm64Args, "virtio-net-pci,netdev=net0")
	require.Contains(t, arm64Args, "user,id=net0,hostfwd=tcp:127.0.0.1:2324-:22")
	require.NotContains(t, arm64Args, "-snapshot")
	require.Contains(t, arm64Args, "root=/dev/vda console=ttyAMA0 ftrace_dump_on_oops")

	// riscv64
	rvInfo, err := workspace.ResolveLinuxArch("riscv64")
	require.NoError(t, err)
	rvArgs, err := linux.BuildQEMUArgs(&linux.QEMUOpts{
		CommonQEMUOpts: platform.CommonQEMUOpts{MemMB: 2048, SMP: 2},
	}, linux.ResolvedQEMU{
		ArchInfo:    rvInfo,
		KernelImage: "/k/Image",
		RootImage:   "/img/rv.img",
		RootFormat:  "raw",
	}, nil)
	require.NoError(t, err)
	require.Contains(t, rvArgs, "-bios")
	require.Contains(t, rvArgs, "default")
	require.Contains(t, rvArgs, "root=/dev/vda console=ttyS0 ftrace_dump_on_oops")

	// arm
	armInfo, err := workspace.ResolveLinuxArch("arm")
	require.NoError(t, err)
	armArgs, err := linux.BuildQEMUArgs(&linux.QEMUOpts{
		CommonQEMUOpts: platform.CommonQEMUOpts{MemMB: 1024, SMP: 1},
	}, linux.ResolvedQEMU{
		ArchInfo:    armInfo,
		KernelImage: "/k/zImage",
		RootImage:   "/img/arm.img",
		RootFormat:  "raw",
	}, nil)
	require.NoError(t, err)
	require.Contains(t, armArgs, "cortex-a15")
}

func TestBuildLinuxDryRunConfigBehaviorAndCrossCompile(t *testing.T) {
	ws := setupFakeWorkspace(t)
	srcDir := filepath.Join(ws, ".workdir", "kernel", "linux")
	writeFakeLinuxTree(t, srcDir)

	// Case 1: no .config yet -> copies default linux.config.
	var out, errOut bytes.Buffer
	err := cli.Execute(context.Background(), []string{
		"-workspace", ws, "-dry-run",
		"build", "linux", "-jobs", "8",
	}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "[dry-run] cp "+filepath.Join(ws, "config", "linux", "linux.config"))
	require.Contains(t, out.String(), "make -C "+srcDir+" 'CC=ccache clang' olddefconfig all -j8")

	// Case 2: .config already exists and --config NOT passed -> preserves .config.
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, ".config"), []byte("CONFIG_EXISTING=y\n"), 0o644))
	out.Reset()
	err = cli.Execute(context.Background(), []string{
		"-workspace", ws, "-dry-run",
		"build", "linux", "-arch", "arm64", "-clean", "--", "V=1",
	}, &out, &errOut)
	require.NoError(t, err)
	require.NotContains(t, out.String(), "[dry-run] cp ")
	require.Contains(t, out.String(), "ARCH=arm64 CROSS_COMPILE=aarch64-linux-gnu- clean")
	require.Contains(t, out.String(), "ARCH=arm64 CROSS_COMPILE=aarch64-linux-gnu- olddefconfig all -j16 V=1")
}

func TestExecLinuxDryRunModesAndHeaderPriority(t *testing.T) {
	ws := setupFakeWorkspace(t)
	reproDir := filepath.Join(ws, ".workdir", "repro")
	require.NoError(t, os.MkdirAll(reproDir, 0o755))
	keyPath := filepath.Join(ws, ".workdir", "image", "debian", "trixie", "trixie.id_rsa")
	require.NoError(t, os.MkdirAll(filepath.Dir(keyPath), 0o755))
	require.NoError(t, os.WriteFile(keyPath, []byte("fake-key"), 0o600))

	cFile := filepath.Join(reproDir, "repro.c")
	require.NoError(t, os.WriteFile(cFile, []byte("int main(void) { return 0; }\n"), 0o644))

	// C host-compile dry-run with quoted cflags
	var out, errOut bytes.Buffer
	err := cli.Execute(context.Background(), []string{
		"-workspace", ws, "-dry-run",
		"exec", "linux", cFile,
		"-host-compile", "-cc", "clang", "-cflags", `-O3 -DMSG="hi there"`, "-dynamic", "--", "arg1",
	}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "clang "+cFile+" -O2 -pthread -O3 '-DMSG=hi there' -o")
	require.NotContains(t, out.String(), "-static")
	require.Contains(t, out.String(), "./repro.out arg1")

	// Syz mode with # {...} header + CLI override + lazy build trigger (missing binaries)
	syzDir := filepath.Join(ws, ".workdir", "syzkaller")
	writeFakeSyzDir(t, syzDir, false)
	syzFile := filepath.Join(reproDir, "repro.syz")
	require.NoError(t, os.WriteFile(syzFile, []byte(
		"# {\"threaded\":true,\"repeat\":false,\"procs\":4,\"sandbox\":\"setuid\"}\ngetpid()\n",
	), 0o644))

	out.Reset()
	err = cli.Execute(context.Background(), []string{
		"-workspace", ws, "-dry-run",
		"exec", "linux", syzFile, "-procs", "2", "-disable", "vhci",
	}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "make -C "+syzDir+" TARGETOS=linux TARGETARCH=amd64 generate execprog executor -j8")
	require.Contains(t, out.String(), "-procs=2")
	require.Contains(t, out.String(), "-repeat=1")
	require.Contains(t, out.String(), "-sandbox=setuid")
	require.Contains(t, out.String(), "-disable=vhci")
	require.Contains(t, out.String(), "-threaded=true")

	// Verify BuildExecprogFlags priority directly
	p4, r1, sbNS, thrTrue := 4, 1, "namespace", true
	hdr := &repro.HeaderOpts{Procs: &p4, Repeat: &r1, Sandbox: &sbNS, Threaded: &thrTrue}
	flags := linux.BuildExecprogFlags("amd64", &linux.ExecOpts{Procs: 8, Repeat: 0, Sandbox: "none", Enable: "all"}, hdr, false, false, false, nil)
	require.Contains(t, flags, "-procs=4")
	require.Contains(t, flags, "-repeat=1")
	require.Contains(t, flags, "-sandbox=namespace")
	require.Contains(t, flags, "-threaded=true")
}

func TestSymbolizeAndProg2CDryRun(t *testing.T) {
	ws := setupFakeWorkspace(t)
	srcDir := filepath.Join(ws, ".workdir", "kernel", "linux")
	writeFakeLinuxTree(t, srcDir)
	syzDir := filepath.Join(ws, ".workdir", "syzkaller")
	writeFakeSyzDir(t, syzDir, true)

	logPath := filepath.Join(ws, ".workdir", "repro", "kernel.log")
	require.NoError(t, os.MkdirAll(filepath.Dir(logPath), 0o755))
	require.NoError(t, os.WriteFile(logPath, []byte("\x1b[31mBUG: KASAN\r\n"), 0o644))

	// --output - without --outdir must omit -outdir
	var out, errOut bytes.Buffer
	err := cli.Execute(context.Background(), []string{
		"-workspace", ws, "-dry-run",
		"symbolize", "linux", "-output", "-",
	}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "syz-symbolize -os=linux -arch=amd64")
	require.NotContains(t, out.String(), "-outdir=")

	// --decode-stacktrace uses kernel script
	out.Reset()
	err = cli.Execute(context.Background(), []string{
		"-workspace", ws, "-dry-run",
		"symbolize", "linux", "-decode-stacktrace",
	}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "decode_stacktrace.sh")

	// prog2c with header + --no-close-fds + --build
	syzFile := filepath.Join(ws, ".workdir", "repro", "repro.syz")
	require.NoError(t, os.WriteFile(syzFile, []byte(
		"# {\"threaded\":true,\"repeat\":true,\"procs\":2,\"sandbox\":\"none\",\"tun\":true,\"close_fds\":true}\ngetpid()\n",
	), 0o644))
	out.Reset()
	err = cli.Execute(context.Background(), []string{
		"-workspace", ws, "-dry-run",
		"prog2c", "linux", syzFile, "-no-close-fds", "-build",
	}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "syz-prog2c -os=linux -arch=amd64")
	require.Contains(t, out.String(), "-procs=2")
	require.Contains(t, out.String(), "-repeat=0")
	require.Contains(t, out.String(), "-threaded")
	require.Contains(t, out.String(), "-enable=tun")
	require.NotContains(t, out.String(), "close_fds")
	require.Contains(t, out.String(), "-build")
}

func TestExtractLinuxRealLog(t *testing.T) {
	ws := setupFakeWorkspace(t)
	logPath := filepath.Join(ws, "crash.log")
	sample := `executing program 0:
r0 = openat(0xffffffffffffff9c, &(0x7f0000000000)='/dev/null\x00', 0x0, 0x0)
close(r0)
[  12.345] BUG: KASAN: slab-out-of-bounds in foo+0x10/0x20
`
	require.NoError(t, os.WriteFile(logPath, []byte(sample), 0o644))

	var out, errOut bytes.Buffer
	err := cli.Execute(context.Background(), []string{
		"-workspace", ws,
		"extract", "linux", logPath, "-quiet",
	}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "openat(")
	require.Contains(t, out.String(), "close(r0)")
}

func TestCreateImageLinuxDryRunAndArgs(t *testing.T) {
	ws := setupFakeWorkspace(t)

	// riscv64 uses debian-ports and excludes firmware-atheros
	rvArgs := linux.BuildDebootstrapArgs(&linux.CreateImageOpts{
		Distribution: "sid",
		Feature:      "minimal",
	}, "riscv64", "/tmp/sid", true, false)
	require.Contains(t, rvArgs, "--foreign")
	require.Contains(t, rvArgs, "--exclude")
	require.Contains(t, rvArgs, "firmware-atheros")
	require.Contains(t, rvArgs, "http://deb.debian.org/debian-ports")

	// Dry-run native x86_64
	var out, errOut bytes.Buffer
	err := cli.Execute(context.Background(), []string{
		"-workspace", ws, "-dry-run",
		"create-image", "linux", "-distribution", "trixie", "-feature", "full", "-seek", "4096",
	}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "debootstrap")
	require.Contains(t, out.String(), "sysbench")
	require.Contains(t, out.String(), "seek=4095")
	require.Contains(t, out.String(), "mkfs.ext4")
	require.Contains(t, out.String(), "umount")

	// Invalid --output prefix rejected with ExitUsage
	err = cli.Execute(context.Background(), []string{
		"-workspace", ws, "-dry-run",
		"create-image", "linux", "-output", "../bad",
	}, &out, &errOut)
	require.Error(t, err)
	require.Equal(t, proc.ExitUsage, proc.ExitCode(err))
}

func TestCrushLinuxValidationAndDryRun(t *testing.T) {
	ws := setupFakeWorkspace(t)
	reproDir := filepath.Join(ws, ".workdir", "repro")
	require.NoError(t, os.MkdirAll(reproDir, 0o755))
	reproFile := filepath.Join(reproDir, "repro.syz")
	require.NoError(t, os.WriteFile(reproFile, []byte("getpid()\n"), 0o644))

	// Missing config hints copying from config/linux/repro.cfg
	var out, errOut bytes.Buffer
	err := cli.Execute(context.Background(), []string{
		"-workspace", ws, "-dry-run",
		"crush", "linux", reproFile,
	}, &out, &errOut)
	require.Error(t, err)
	require.Equal(t, proc.ExitUsage, proc.ExitCode(err))
	require.Contains(t, err.Error(), "repro.cfg")

	// Valid user-edited config runs lazy build (missing syz-crush) + syz-crush
	syzDir := filepath.Join(ws, ".workdir", "syzkaller")
	writeFakeSyzDir(t, syzDir, false)
	kernelDir := filepath.Join(ws, ".workdir", "kernel", "linux")
	writeFakeLinuxTree(t, kernelDir)
	imgPath := filepath.Join(ws, ".workdir", "image", "debian", "trixie", "trixie.img")
	keyPath := filepath.Join(ws, ".workdir", "image", "debian", "trixie", "trixie.id_rsa")
	require.NoError(t, os.MkdirAll(filepath.Dir(imgPath), 0o755))
	require.NoError(t, os.WriteFile(imgPath, []byte("img"), 0o644))
	require.NoError(t, os.WriteFile(keyPath, []byte("key"), 0o600))

	cfg := map[string]any{
		"target":     "linux/amd64",
		"workdir":    filepath.Join(reproDir, "workdir"),
		"kernel_obj": kernelDir,
		"kernel_src": kernelDir,
		"image":      imgPath,
		"sshkey":     keyPath,
		"syzkaller":  syzDir,
		"vm": map[string]any{
			"kernel": filepath.Join(kernelDir, "arch", "x86", "boot", "bzImage"),
		},
	}
	cfgBytes, err := json.MarshalIndent(cfg, "", "  ")
	require.NoError(t, err)
	cfgPath := filepath.Join(reproDir, "repro.cfg")
	require.NoError(t, os.WriteFile(cfgPath, cfgBytes, 0o644))

	out.Reset()
	err = cli.Execute(context.Background(), []string{
		"-workspace", ws, "-dry-run",
		"crush", "linux", "-config", cfgPath, "-infinite=false", "-restart-time", "5m", reproFile,
	}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "make -C "+syzDir+" generate crush -j8")
	require.Contains(t, out.String(), "make -C "+syzDir+" TARGETOS=linux TARGETARCH=amd64 generate execprog executor -j8")
	require.Contains(t, out.String(), "syz-crush -config "+cfgPath+" -infinite=false -restart_time=5m "+reproFile)
}
