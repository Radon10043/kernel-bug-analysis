package netbsd_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Radon10043/kia/pkg/cli"
	"github.com/Radon10043/kia/pkg/os/netbsd"
	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/workspace"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

func setupNetBSDWorkspace(t *testing.T) string {
	t.Helper()
	ws := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(ws, "Makefile"), []byte("all:\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(ws, "config", "netbsd"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "config", "netbsd", "netbsd.config"), []byte("include \"arch/amd64/conf/GENERIC\"\noptions KASAN\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "config", "netbsd", "repro.cfg"), []byte(`{"target":"netbsd/amd64","workdir":"__WORKDIR__"}`), 0o644))
	return ws
}

func setupFakeNetBSDSrc(t *testing.T, srcDir string, withTools, withDest, withKernel bool) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(srcDir, "sys", "arch", "amd64", "conf"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "build.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755))

	if withTools {
		toolBin := filepath.Join(srcDir, "build", "tools", "bin")
		require.NoError(t, os.MkdirAll(toolBin, 0o755))
		for _, tool := range []string{"nbconfig", "nbmake", "nbmake-amd64", "x86_64--netbsd-gcc", "x86_64--netbsd-g++"} {
			require.NoError(t, os.WriteFile(filepath.Join(toolBin, tool), []byte("#!/bin/sh\nexit 0\n"), 0o755))
		}
	}
	if withDest {
		require.NoError(t, os.MkdirAll(filepath.Join(srcDir, "build", "dest", "usr", "include"), 0o755))
	}
	if withKernel {
		objDir := filepath.Join(srcDir, "build", "obj")
		require.NoError(t, os.MkdirAll(objDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(objDir, "netbsd"), []byte{0x7f, 'E', 'L', 'F', 0x02}, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(objDir, "netbsd.gdb"), []byte{0x7f, 'E', 'L', 'F', 0x02}, 0o644))
	}
}

func setupFakeSyz(t *testing.T, syzDir string, withBins bool) {
	t.Helper()
	require.NoError(t, os.MkdirAll(syzDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(syzDir, "Makefile"), []byte("all:\n"), 0o644))
	if withBins {
		require.NoError(t, os.MkdirAll(filepath.Join(syzDir, "bin", "netbsd_amd64"), 0o755))
		for _, p := range []string{
			filepath.Join(syzDir, "bin", "syz-symbolize"),
			filepath.Join(syzDir, "bin", "syz-prog2c"),
			filepath.Join(syzDir, "bin", "syz-crush"),
			filepath.Join(syzDir, "bin", "netbsd_amd64", "syz-execprog"),
			filepath.Join(syzDir, "bin", "netbsd_amd64", "syz-executor"),
		} {
			require.NoError(t, os.WriteFile(p, []byte{0x7f, 'E', 'L', 'F', 0x02}, 0o755))
		}
	}
}

func TestNetBSDRegisteredActionsHiddenBuildSyzAndZeroShorthands(t *testing.T) {
	root := cli.NewRootCommand(&platform.Runtime{})

	visible := map[string]bool{}
	allCmds := map[string]*cobra.Command{}
	for _, c := range root.Commands() {
		allCmds[c.Name()] = c
		if !c.Hidden {
			visible[c.Name()] = true
		}
	}

	for _, name := range []string{"build", "install", "qemu", "exec", "symbolize", "prog2c", "extract", "create-image", "crush", "doctor", "version"} {
		require.True(t, visible[name], "missing visible top-level command %q", name)
	}
	for _, forbidden := range []string{"_build-syz", "build-syz", "syz-cfg", "verify", "clean-repro"} {
		require.Nil(t, allCmds[forbidden], "forbidden command %q must not exist", forbidden)
	}

	cli.VisitAllFlags(root, func(c *cobra.Command, f *pflag.Flag) {
		require.Empty(t, f.Shorthand, "command %q flag -%s must not define a shorthand", c.CommandPath(), f.Name)
	})
}

func TestDefaultPathsWorkdir(t *testing.T) {
	wsRoot := setupNetBSDWorkspace(t)
	nt := &netbsd.Platform{}

	pWork := nt.DefaultPaths(workspace.Workspace{Root: wsRoot})
	require.Equal(t, filepath.Join(wsRoot, ".workdir", "kernel", "netbsd"), pWork.KernelDir)
	require.Equal(t, filepath.Join(wsRoot, ".workdir", "image", "netbsd", "netbsd.qcow2"), pWork.ImagePath)
	require.Equal(t, filepath.Join(wsRoot, ".workdir", "image", "netbsd", "netbsd.id_rsa"), pWork.SSHKey)
	require.Equal(t, filepath.Join(wsRoot, "config", "netbsd", "netbsd.config"), pWork.ConfigFile)
	require.Equal(t, filepath.Join(wsRoot, ".workdir", "repro"), pWork.ReproDir)
}

func TestBuildNetBSDDryRunAndSiblingAutoDetect(t *testing.T) {
	ws := setupNetBSDWorkspace(t)
	srcDir := filepath.Join(ws, ".workdir", "kernel", "netbsd")
	setupFakeNetBSDSrc(t, srcDir, false, false, false)

	// Sibling ../tools and ../dest should be auto-detected when build/{tools,dest} lack them.
	sibToolsBin := filepath.Join(ws, ".workdir", "kernel", "tools", "bin")
	require.NoError(t, os.MkdirAll(sibToolsBin, 0o755))
	for _, tool := range []string{"nbconfig", "nbmake", "nbmake-amd64", "x86_64--netbsd-clang"} {
		require.NoError(t, os.WriteFile(filepath.Join(sibToolsBin, tool), []byte("#!/bin/sh\n"), 0o755))
	}
	require.NoError(t, os.MkdirAll(filepath.Join(ws, ".workdir", "kernel", "dest", "usr", "include"), 0o755))

	var out, errOut bytes.Buffer
	err := cli.Execute(context.Background(), []string{
		"-workspace", ws, "-dry-run",
		"build", "netbsd", "-jobs", "8",
	}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "-T "+filepath.Join(ws, ".workdir", "kernel", "tools"))
	require.Contains(t, out.String(), "-D "+filepath.Join(ws, ".workdir", "kernel", "dest"))
	require.Contains(t, out.String(), "-V MKLLVM=yes -V MKGCC=no -V HAVE_LLVM=yes")
	require.Contains(t, out.String(), "kernel.gdb=SYZKALLER")
	require.Contains(t, out.String(), "-u")
	require.NotContains(t, out.String(), " tools\n")

	// --clean omits -u and triggers tools rebuild
	out.Reset()
	err = cli.Execute(context.Background(), []string{
		"-workspace", ws, "-dry-run",
		"build", "netbsd", "-compiler", "gcc", "-clean", "-distribution",
	}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "./build.sh")
	require.Contains(t, out.String(), " tools")
	require.Contains(t, out.String(), " distribution")
	require.NotContains(t, out.String(), " -u ")
}

func TestInstallNetBSDDryRunAndRemoteCmd(t *testing.T) {
	ws := setupNetBSDWorkspace(t)
	srcDir := filepath.Join(ws, ".workdir", "kernel", "netbsd")
	setupFakeNetBSDSrc(t, srcDir, false, false, true)

	imgDir := filepath.Join(ws, ".workdir", "image", "netbsd")
	require.NoError(t, os.MkdirAll(imgDir, 0o755))
	imgPath := filepath.Join(imgDir, "netbsd.qcow2")
	keyPath := filepath.Join(imgDir, "netbsd.id_rsa")
	require.NoError(t, os.WriteFile(imgPath, []byte("QFI\xfb"), 0o644))
	require.NoError(t, os.WriteFile(keyPath, []byte("key"), 0o600))

	overlay := filepath.Join(ws, ".workdir", "repro", "netbsd-test.qcow2")
	var out, errOut bytes.Buffer
	err := cli.Execute(context.Background(), []string{
		"-workspace", ws, "-dry-run",
		"install", "netbsd", "-output", overlay, "-ddb-onpanic", "1", "-netdev", "virtio-net-pci",
	}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "qemu-img create -f qcow2 -b "+imgPath+" -F qcow2 "+overlay)
	require.Contains(t, out.String(), "virtio-net-pci,netdev=net0")
	require.Contains(t, out.String(), "/netbsd.new")
	require.Contains(t, out.String(), "ddb.onpanic=1")
	require.Contains(t, out.String(), "show registers;bt;show panic;ps;show all locks")
	require.Contains(t, out.String(), "mknod /dev/vhci c 355 0")

	// Guard against --output == --image
	err = cli.Execute(context.Background(), []string{
		"-workspace", ws, "-dry-run",
		"install", "netbsd", "-output", imgPath,
	}, &out, &errOut)
	require.Error(t, err)
	require.Equal(t, proc.ExitUsage, proc.ExitCode(err))

	// Check --no-sysctl omits sysctl updates
	cmdNoSysctl := netbsd.BuildInstallRemoteCmd(0, true)
	require.Contains(t, cmdNoSysctl, "touch /fastboot")
	require.NotContains(t, cmdNoSysctl, "/etc/sysctl.conf")
}

func TestQEMUNetBSDArgsAndDryRun(t *testing.T) {
	args := netbsd.BuildQEMUArgs(&netbsd.QEMUOpts{
		CommonQEMUOpts: platform.CommonQEMUOpts{
			SSHPort:     47331,
			QMPPort:     47332,
			MonitorPort: 47333,
			MemMB:       2048,
			SMP:         2,
		},
		Netdev: "virtio-net-pci",
		GDB:    true,
	}, "/img/netbsd.qcow2", true, []string{"-d", "guest_errors"})
	require.Contains(t, args, "-enable-kvm")
	require.Contains(t, args, "host,migratable=off")
	require.Contains(t, args, "-snapshot")
	require.Contains(t, args, "virtio-net-pci,netdev=net0")
	require.Contains(t, args, "user,id=net0,restrict=on,hostfwd=tcp:127.0.0.1:47331-:22")
	require.Contains(t, args, "tcp:127.0.0.1:1234")
	require.Contains(t, args, "/img/netbsd.qcow2")

	tcgArgs := netbsd.BuildQEMUArgs(&netbsd.QEMUOpts{
		CommonQEMUOpts: platform.CommonQEMUOpts{
			SSHPort:    47331,
			MemMB:      2048,
			SMP:        2,
			NoSnapshot: true,
		},
		NoRestrict: true,
	}, "/img/netbsd.qcow2", false, nil)
	require.NotContains(t, tcgArgs, "-enable-kvm")
	require.Contains(t, tcgArgs, "qemu64,+smep,+smap")
	require.NotContains(t, tcgArgs, "-snapshot")
	require.Contains(t, tcgArgs, "user,id=net0,hostfwd=tcp:127.0.0.1:47331-:22")
}

func TestExecNetBSDDryRunCrossAndSyzAutoEnable(t *testing.T) {
	require.Equal(t, "none", netbsd.DetectAutoEnable("getpid()\n"))
	require.Equal(t, "tun", netbsd.DetectAutoEnable("syz_emit_ethernet(0x0, 0x0)\n"))
	require.Equal(t, "tun,vhci_injection", netbsd.DetectAutoEnable("# {\"tun\":true,\"vhci\":true}\ngetpid()\n"))

	ws := setupNetBSDWorkspace(t)
	srcDir := filepath.Join(ws, ".workdir", "kernel", "netbsd")
	setupFakeNetBSDSrc(t, srcDir, true, true, true)
	syzDir := filepath.Join(ws, ".workdir", "syzkaller")
	setupFakeSyz(t, syzDir, false)

	imgDir := filepath.Join(ws, ".workdir", "image", "netbsd")
	require.NoError(t, os.MkdirAll(imgDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(imgDir, "netbsd.id_rsa"), []byte("key"), 0o600))

	reproDir := filepath.Join(ws, ".workdir", "repro")
	require.NoError(t, os.MkdirAll(reproDir, 0o755))
	cFile := filepath.Join(reproDir, "repro.c")
	require.NoError(t, os.WriteFile(cFile, []byte("int main(void){return 0;}\n"), 0o644))

	// --cross dry-run
	var out, errOut bytes.Buffer
	err := cli.Execute(context.Background(), []string{
		"-workspace", ws, "-dry-run",
		"exec", "netbsd", cFile, "-cross",
	}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "x86_64--netbsd-gcc --sysroot=")
	require.Contains(t, out.String(), "sysctl -w ddb.lines=0 ddb.maxwidth=0")

	// Syz mode with missing netbsd_amd64 triggers lazy cross-build + auto vhci_injection
	syzFile := filepath.Join(reproDir, "usb.syz")
	require.NoError(t, os.WriteFile(syzFile, []byte("# {\"procs\":2,\"repeat\":false}\nsyz_usb_connect(0x0)\n"), 0o644))
	out.Reset()
	err = cli.Execute(context.Background(), []string{
		"-workspace", ws, "-dry-run",
		"exec", "netbsd", syzFile,
	}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "TARGETOS=netbsd TARGETARCH=amd64 TARGETVMARCH=amd64")
	require.Contains(t, out.String(), "-os=netbsd -arch=amd64 -sandbox=none -enable=vhci_injection -repeat=1 -procs=2")
	require.Contains(t, out.String(), "mknod /dev/vhci c 355 0")
}

func TestSymbolizeProg2CExtractCreateImageAndCrushNetBSD(t *testing.T) {
	ws := setupNetBSDWorkspace(t)
	srcDir := filepath.Join(ws, ".workdir", "kernel", "netbsd")
	setupFakeNetBSDSrc(t, srcDir, true, true, true)
	syzDir := filepath.Join(ws, ".workdir", "syzkaller")
	setupFakeSyz(t, syzDir, true)

	// NormalizeSymbolizeOutput collapses absolute NetBSD paths
	norm := netbsd.NormalizeSymbolizeOutput(
		[]byte("panic at /some/build/root/sys/kern/kern_sig.c:123\r\nin '/other/common/lib/libc.c:5'\r\n"),
		srcDir,
	)
	require.Equal(t, "panic at sys/kern/kern_sig.c:123\nin 'common/lib/libc.c:5'\n", norm)

	// symbolize dry-run auto-finds netbsd.gdb and omits -outdir when --output is used alone
	reproDir := filepath.Join(ws, ".workdir", "repro")
	require.NoError(t, os.MkdirAll(reproDir, 0o755))
	logPath := filepath.Join(reproDir, "kernel.log")
	require.NoError(t, os.WriteFile(logPath, []byte("[ 1.234] panic: kernel diagnostic assertion\r\n"), 0o644))

	var out, errOut bytes.Buffer
	err := cli.Execute(context.Background(), []string{
		"-workspace", ws, "-dry-run",
		"symbolize", "netbsd", "-output", "-",
	}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "syz-symbolize -os=netbsd -arch=amd64")
	require.Contains(t, out.String(), "-kernel_obj="+filepath.Join(srcDir, "build", "obj"))
	require.NotContains(t, out.String(), "-outdir=")

	// prog2c dry-run with vhci header + --build sets SOURCEDIR_NETBSD
	syzFile := filepath.Join(reproDir, "repro.syz")
	require.NoError(t, os.WriteFile(syzFile, []byte("# {\"threaded\":true,\"repeat\":true,\"procs\":4,\"vhci\":true}\ngetpid()\n"), 0o644))
	out.Reset()
	err = cli.Execute(context.Background(), []string{
		"-workspace", ws, "-dry-run",
		"prog2c", "netbsd", syzFile, "-build",
	}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "SOURCEDIR_NETBSD="+filepath.Join(srcDir, "build"))
	require.Contains(t, out.String(), "-os=netbsd -arch=amd64")
	require.Contains(t, out.String(), "-enable=vhci_injection")
	require.Contains(t, out.String(), "-build")

	// extract on NetBSD panic log
	crashLog := filepath.Join(reproDir, "netbsd_crash.log")
	require.NoError(t, os.WriteFile(crashLog, []byte(
		"executing program 0:\ngetpid()\n[  12.3456789] ASan: Unauthorized Access In 0xffffffff81234567: Addr 0x10\n",
	), 0o644))
	out.Reset()
	err = cli.Execute(context.Background(), []string{
		"-workspace", ws,
		"extract", "netbsd", crashLog, "-quiet",
	}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "getpid()")

	// create-image dry-run & invalid version rejection
	out.Reset()
	err = cli.Execute(context.Background(), []string{
		"-workspace", ws, "-dry-run",
		"create-image", "netbsd", "-image-version", "10.1", "-name", "dev",
	}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "NetBSD-10.1-amd64.iso")
	require.Contains(t, out.String(), "qemu-img create -f qcow2")
	require.Contains(t, out.String(), "dev.qcow2")

	err = cli.Execute(context.Background(), []string{
		"-workspace", ws, "-dry-run",
		"create-image", "netbsd", "-image-version", "bad-ver",
	}, &out, &errOut)
	require.Error(t, err)
	require.Equal(t, proc.ExitUsage, proc.ExitCode(err))

	// crush dry-run with valid NetBSD repro.cfg
	imgDir := filepath.Join(ws, ".workdir", "image", "netbsd")
	require.NoError(t, os.MkdirAll(imgDir, 0o755))
	imgPath := filepath.Join(imgDir, "netbsd.qcow2")
	keyPath := filepath.Join(imgDir, "netbsd.id_rsa")
	require.NoError(t, os.WriteFile(imgPath, []byte("QFI\xfb"), 0o644))
	require.NoError(t, os.WriteFile(keyPath, []byte("key"), 0o600))

	cfg := map[string]any{
		"target":     "netbsd/amd64",
		"workdir":    filepath.Join(reproDir, "workdir"),
		"kernel_obj": filepath.Join(srcDir, "build", "obj"),
		"kernel_src": srcDir,
		"image":      imgPath,
		"sshkey":     keyPath,
		"syzkaller":  syzDir,
	}
	cfgBytes, err := json.MarshalIndent(cfg, "", "  ")
	require.NoError(t, err)
	cfgPath := filepath.Join(reproDir, "repro.cfg")
	require.NoError(t, os.WriteFile(cfgPath, cfgBytes, 0o644))

	out.Reset()
	err = cli.Execute(context.Background(), []string{
		"-workspace", ws, "-dry-run",
		"crush", "netbsd", "-config", cfgPath, "-infinite=false", "-restart-time", "3m", syzFile,
	}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "syz-crush -config "+cfgPath+" -infinite=false -restart_time=3m "+syzFile)
}

func TestWrapConsoleShellCR(t *testing.T) {
	require.Equal(t,
		"mount /dev/dk0 /mnt; echo \"__KBA_\"\"RC=$?\"\r",
		netbsd.WrapConsoleShellCR("mount /dev/dk0 /mnt\n"),
	)
	require.Equal(t,
		"cat <<'EOF'\nline1\nEOF\necho \"__KBA_\"\"RC=$?\"\r",
		netbsd.WrapConsoleShellCR("cat <<'EOF'\nline1\nEOF\n"),
	)
}
