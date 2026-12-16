package freebsd_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Radon10043/kia/pkg/cli"
	"github.com/Radon10043/kia/pkg/os/freebsd"
	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

func setupFreeBSDWorkspace(t *testing.T) string {
	t.Helper()
	ws := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(ws, "Makefile"), []byte("all:\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(ws, "config", "freebsd"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "config", "freebsd", "freebsd.config"), []byte("include GENERIC\nident MYFREEBSD\noptions KASAN\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "config", "freebsd", "repro.cfg"), []byte(`{"target":"freebsd/amd64","workdir":"__WORKDIR__"}`), 0o644))
	return ws
}

func setupFakeFreeBSDArtifacts(t *testing.T, ws string) (srcDir, imgPath, keyPath, syzDir string) {
	t.Helper()
	srcDir = filepath.Join(ws, ".workdir", "kernel", "freebsd")
	require.NoError(t, os.MkdirAll(filepath.Join(srcDir, "tools", "build"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(srcDir, "sys", "amd64", "conf"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(srcDir, "build", "dist", "boot", "kernel"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(srcDir, "build", "obj", "amd64", "MYFREEBSD"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "tools", "build", "make.py"), []byte("#!/usr/bin/env python3\n"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "build", "dist", "boot", "kernel", "kernel"), []byte{0x7f, 'E', 'L', 'F'}, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "build", "obj", "amd64", "MYFREEBSD", "kernel.full"), []byte{0x7f, 'E', 'L', 'F'}, 0o644))

	imgDir := filepath.Join(ws, ".workdir", "image", "freebsd")
	require.NoError(t, os.MkdirAll(imgDir, 0o755))
	imgPath = filepath.Join(imgDir, "freebsd.qcow2")
	keyPath = filepath.Join(imgDir, "freebsd.id_rsa")
	require.NoError(t, os.WriteFile(imgPath, []byte("QFI\xfb"), 0o644))
	require.NoError(t, os.WriteFile(keyPath, []byte("key"), 0o600))

	syzDir = filepath.Join(ws, ".workdir", "syzkaller")
	require.NoError(t, os.MkdirAll(filepath.Join(syzDir, "bin", "freebsd_amd64"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(syzDir, "Makefile"), []byte("all:\n"), 0o644))
	for _, p := range []string{
		filepath.Join(syzDir, "bin", "syz-symbolize"),
		filepath.Join(syzDir, "bin", "syz-prog2c"),
		filepath.Join(syzDir, "bin", "syz-crush"),
		filepath.Join(syzDir, "bin", "freebsd_amd64", "syz-execprog"),
		filepath.Join(syzDir, "bin", "freebsd_amd64", "syz-executor"),
	} {
		require.NoError(t, os.WriteFile(p, []byte{0x7f, 'E', 'L', 'F'}, 0o755))
	}
	return srcDir, imgPath, keyPath, syzDir
}

func TestFreeBSDZeroShorthandsAndSubcommands(t *testing.T) {
	root := cli.NewRootCommand(&platform.Runtime{})
	cli.VisitAllFlags(root, func(c *cobra.Command, f *pflag.Flag) {
		require.Empty(t, f.Shorthand, "command %q flag -%s must not define a shorthand", c.CommandPath(), f.Name)
	})
}

func TestFreeBSDBuildInstallQEMUExecDryRun(t *testing.T) {
	ws := setupFreeBSDWorkspace(t)
	srcDir, imgPath, _, syzDir := setupFakeFreeBSDArtifacts(t, ws)

	require.Equal(t, "MYFREEBSD", freebsd.ParseKernConf(filepath.Join(ws, "config", "freebsd", "freebsd.config")))

	// build dry-run
	var out, errOut bytes.Buffer
	err := cli.Execute(context.Background(), []string{
		"-workspace", ws, "-dry-run", "build", "freebsd", "-jobs", "8",
	}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "MAKEOBJDIRPREFIX="+filepath.Join(srcDir, "build"))
	require.Contains(t, out.String(), "kernel-toolchain")
	require.Contains(t, out.String(), "buildkernel KERNCONF=MYFREEBSD")
	require.Contains(t, out.String(), "installkernel KERNCONF=MYFREEBSD DESTDIR=")

	// install dry-run with overlay
	ov := filepath.Join(ws, ".workdir", "repro", "fb.qcow2")
	out.Reset()
	err = cli.Execute(context.Background(), []string{
		"-workspace", ws, "-dry-run", "install", "freebsd", "-output", ov, "-no-debug",
	}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "qemu-img create -f qcow2 -b "+imgPath+" -F qcow2 "+ov)
	require.Contains(t, out.String(), "tar -C "+filepath.Join(srcDir, "build", "dist")+" --format=ustar -cf - boot/kernel")
	require.Contains(t, out.String(), "/sbin/shutdown -p now")

	// qemu dry-run
	out.Reset()
	err = cli.Execute(context.Background(), []string{
		"-workspace", ws, "-dry-run", "qemu", "freebsd", "-gdb", "-qmp-port", "0",
	}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "-gdb tcp:127.0.0.1:1234")
	require.NotContains(t, out.String(), "id=QMP")
	require.Contains(t, out.String(), "-snapshot")

	// exec C + syz dry-run
	reproDir := filepath.Join(ws, ".workdir", "repro")
	require.NoError(t, os.MkdirAll(reproDir, 0o755))
	cFile := filepath.Join(reproDir, "repro.c")
	syzFile := filepath.Join(reproDir, "repro.syz")
	require.NoError(t, os.WriteFile(cFile, []byte("int main(void){return 0;}\n"), 0o644))
	require.NoError(t, os.WriteFile(syzFile, []byte("# {\"procs\":4,\"repeat\":false}\ngetpid()\n"), 0o644))

	out.Reset()
	err = cli.Execute(context.Background(), []string{"-workspace", ws, "-dry-run", "exec", "freebsd", cFile}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "cc repro.c -pthread -o repro.out")

	out.Reset()
	err = cli.Execute(context.Background(), []string{"-workspace", ws, "-dry-run", "exec", "freebsd", syzFile}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "-os=freebsd -arch=amd64 -sandbox=none -enable=all -repeat=1 -procs=4")

	// symbolize, prog2c, extract, create-image, crush dry-runs
	logFile := filepath.Join(reproDir, "kernel.log")
	require.NoError(t, os.WriteFile(logFile, []byte("executing program 0:\ngetpid()\npanic: KASAN fault\n"), 0o644))

	out.Reset()
	err = cli.Execute(context.Background(), []string{"-workspace", ws, "-dry-run", "symbolize", "freebsd", "-output", "-"}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "syz-symbolize -os=freebsd -arch=amd64")
	require.Contains(t, out.String(), "-kernel_obj="+filepath.Join(srcDir, "build", "obj", "amd64", "MYFREEBSD"))
	require.NotContains(t, out.String(), "-outdir=")

	out.Reset()
	err = cli.Execute(context.Background(), []string{"-workspace", ws, "-dry-run", "prog2c", "freebsd", syzFile}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "syz-prog2c -os=freebsd -arch=amd64")

	// -build rejected on Linux
	err = cli.Execute(context.Background(), []string{"-workspace", ws, "-dry-run", "prog2c", "freebsd", syzFile, "--", "-build"}, &out, &errOut)
	require.Error(t, err)
	require.Equal(t, proc.ExitUsage, proc.ExitCode(err))

	out.Reset()
	err = cli.Execute(context.Background(), []string{"-workspace", ws, "extract", "freebsd", logFile, "-quiet"}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "getpid()")

	out.Reset()
	err = cli.Execute(context.Background(), []string{"-workspace", ws, "-dry-run", "create-image", "freebsd", "-image-version", "15.0", "-kernel-version", "15.0.0"}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "FreeBSD-15.0-RELEASE-amd64-ufs.qcow2.xz")
	require.Contains(t, out.String(), "15.0.0.qcow2")

	cfgBytes, _ := json.Marshal(map[string]any{
		"target": "freebsd/amd64", "workdir": filepath.Join(reproDir, "w"),
		"kernel_obj": filepath.Join(srcDir, "build", "obj", "amd64", "MYFREEBSD"),
		"kernel_src": srcDir, "image": imgPath, "sshkey": filepath.Join(ws, ".workdir", "image", "freebsd", "freebsd.id_rsa"),
		"syzkaller": syzDir,
	})
	cfgPath := filepath.Join(reproDir, "repro.cfg")
	require.NoError(t, os.WriteFile(cfgPath, cfgBytes, 0o644))
	out.Reset()
	err = cli.Execute(context.Background(), []string{"-workspace", ws, "-dry-run", "crush", "freebsd", "-config", cfgPath, "-infinite=false", syzFile}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "syz-crush -config "+cfgPath+" -infinite=false "+syzFile)
}
