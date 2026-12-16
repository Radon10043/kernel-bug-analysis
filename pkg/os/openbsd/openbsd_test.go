package openbsd_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Radon10043/kia/pkg/cli"
	"github.com/Radon10043/kia/pkg/os/openbsd"
	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/workspace"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupOpenBSDWorkspace(t *testing.T) string {
	t.Helper()
	ws := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(ws, "Makefile"), []byte("kia:\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(ws, "config", "openbsd"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "config", "openbsd", "openbsd.config"), []byte("include \"arch/amd64/conf/GENERIC.MP\"\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(ws, ".workdir", "kernel", "openbsd", "sys"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(ws, ".workdir", "kernel", "openbsd", "obj"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, ".workdir", "kernel", "openbsd", "obj", "bsd"), []byte("\x7fELFdummy"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(ws, ".workdir", "kernel", "openbsd", "obj", "bsd.gdb"), []byte("\x7fELFdummy"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(ws, ".workdir", "image", "openbsd"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, ".workdir", "image", "openbsd", "openbsd.qcow2"), []byte("qcow2"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(ws, ".workdir", "image", "openbsd", "openbsd.id_rsa"), []byte("key"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(ws, ".workdir", "repro"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, ".workdir", "repro", "repro.c"), []byte("int main(void){return 0;}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(ws, ".workdir", "repro", "repro.syz"), []byte("getpid()\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(ws, ".workdir", "repro", "kernel.log"), []byte("panic: test\nStopped at db_enter+0x10\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(ws, ".workdir", "syzkaller", "bin", "openbsd_amd64"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, ".workdir", "syzkaller", "Makefile"), []byte("all:\n"), 0o644))
	return ws
}

func TestOpenBSDDefaultPathsAndPorts(t *testing.T) {
	tgt := &openbsd.Platform{}
	assert.Equal(t, "openbsd", tgt.Name())
	assert.Equal(t, platform.Ports{SSH: 56736, QMP: 56737, Monitor: 56738}, tgt.DefaultPorts())

	ws := workspace.Workspace{Root: "/repo"}
	p := tgt.DefaultPaths(ws)
	assert.Equal(t, "/repo/.workdir/kernel/openbsd", p.KernelDir)
	assert.Equal(t, "/repo/config/openbsd/openbsd.config", p.ConfigFile)
	assert.Equal(t, "/repo/.workdir/image/openbsd/openbsd.qcow2", p.ImagePath)
	assert.Equal(t, "/repo/.workdir/image/openbsd/openbsd.id_rsa", p.SSHKey)
}

func TestOpenBSDZeroShortFlags(t *testing.T) {
	rt := &platform.Runtime{}
	root := cli.NewRootCommand(rt)
	cli.VisitAllFlags(root, func(c *cobra.Command, f *pflag.Flag) {
		if strings.Contains(c.CommandPath(), "openbsd") {
			assert.Empty(t, f.Shorthand, "flag -%s on %q must not have a shorthand", f.Name, c.CommandPath())
		}
	})
}

func TestChooseRemoteSrc(t *testing.T) {
	remote, flag := openbsd.ChooseRemoteSrc("/vol/workdir/kernel/openbsd")
	assert.Equal(t, "/vol/workdir/kernel/openbsd", remote)
	assert.Empty(t, flag)

	remote, flag = openbsd.ChooseRemoteSrc("/usr/src/openbsd")
	assert.Equal(t, "/root/openbsd-src", remote)
	assert.Equal(t, "-ffile-prefix-map=/root/openbsd-src=/usr/src/openbsd", flag)
}

func TestBuildQEMUArgsUsesVirtioNet(t *testing.T) {
	opts := &openbsd.QEMUOpts{
		SSHPort:     56736,
		QMPPort:     56737,
		MonitorPort: 56738,
		Mem:         "2048",
		SMP:         2,
	}
	args := openbsd.BuildQEMUArgs(opts, "/img/openbsd.qcow2", true)
	joined := strings.Join(args, " ")
	assert.Contains(t, joined, "-device virtio-net-pci,netdev=net0")
	assert.Contains(t, joined, "-device virtio-rng-pci")
	assert.Contains(t, joined, "-enable-kvm -cpu host,migratable=off")
	assert.Contains(t, joined, "restrict=on,hostfwd=tcp:127.0.0.1:56736-:22")
	assert.Contains(t, joined, "-snapshot")
}

func TestPreprocessOpenBSDLogRejoinsDDB80ColWrap(t *testing.T) {
	wrappedLine := strings.Repeat("a", 74) + "at ama" // len == 80
	raw := "panic: test\r\n" +
		"\x1b[31mStopped at db_enter+0x10\x1b[0m\n" +
		wrappedLine + "\n" +
		"p_copy+0x257\n" +
		"end trace frame: 0x0, count: 0\n"
	out := openbsd.PreprocessOpenBSDLog(raw)
	assert.NotContains(t, out, "\r")
	assert.NotContains(t, out, "\x1b[")
	assert.Contains(t, out, wrappedLine+"p_copy+0x257\n")
}

func TestPostprocessOpenBSDReportNormalizesAndDropsSpuriousUVMFault(t *testing.T) {
	raw := "TITLE: panic: kernel diagnostic assertion\n" +
		"root/openbsd-src/sys/uvm/uvm_map.c:123\n" +
		"root/openbsd-deadbeef/sys/kern/kern_fork.c:45\n" +
		"TITLE: uvm_fault\n" +
		"CORRUPTED: true\n\n" +
		"uvm_fault(0xffff, 0x0, 0, 1) at uvm_fault+0x120\n"
	out := openbsd.PostprocessOpenBSDReport(raw)
	assert.Contains(t, out, "sys/uvm/uvm_map.c:123")
	assert.Contains(t, out, "sys/kern/kern_fork.c:45")
	assert.NotContains(t, out, "TITLE: uvm_fault")
}

func TestParseSyzMakeOutput(t *testing.T) {
	raw := "export CXX=clang++\\nexport ADDCXXFLAGS=-O2 -pthread\n"
	m := openbsd.ParseSyzMakeOutput(raw)
	assert.Equal(t, "clang++", m["CXX"])
	assert.Equal(t, "-O2 -pthread", m["ADDCXXFLAGS"])
}

func TestOpenBSDDryRuns(t *testing.T) {
	ws := setupOpenBSDWorkspace(t)
	crushCfg := filepath.Join(ws, ".workdir", "repro", "crush.cfg")
	require.NoError(t, os.WriteFile(crushCfg, []byte(`{
		"target": "openbsd/amd64",
		"workdir": "`+filepath.Join(ws, ".workdir", "repro")+`",
		"kernel_obj": "`+filepath.Join(ws, ".workdir", "kernel", "openbsd", "obj")+`",
		"kernel_src": "`+filepath.Join(ws, ".workdir", "kernel", "openbsd")+`",
		"image": "`+filepath.Join(ws, ".workdir", "image", "openbsd", "openbsd.qcow2")+`",
		"sshkey": "`+filepath.Join(ws, ".workdir", "image", "openbsd", "openbsd.id_rsa")+`",
		"syzkaller": "`+filepath.Join(ws, ".workdir", "syzkaller")+`",
		"type": "qemu"
	}`), 0o644))

	cases := []struct {
		name     string
		args     []string
		contains string
	}{
		{"build", []string{"-workspace", ws, "-dry-run", "build", "openbsd"}, "compile kernconf=SYZKALLER"},
		{"install", []string{"-workspace", ws, "-dry-run", "install", "openbsd"}, "/bsd.new"},
		{"qemu", []string{"-workspace", ws, "-dry-run", "qemu", "openbsd"}, "virtio-net-pci"},
		{"exec-c", []string{"-workspace", ws, "-dry-run", "exec", "openbsd", filepath.Join(ws, ".workdir", "repro", "repro.c")}, "-lutil"},
		{"exec-syz", []string{"-workspace", ws, "-dry-run", "exec", "openbsd", filepath.Join(ws, ".workdir", "repro", "repro.syz")}, "-os=openbsd"},
		{"symbolize", []string{"-workspace", ws, "-dry-run", "symbolize", "openbsd"}, "-os=openbsd"},
		{"prog2c", []string{"-workspace", ws, "-dry-run", "prog2c", "openbsd"}, "syz-prog2c"},
		{"extract", []string{"-workspace", ws, "-dry-run", "extract", "openbsd"}, "extract openbsd"},
		{"create-image", []string{"-workspace", ws, "-dry-run", "create-image", "openbsd", "-image-version", "8.0"}, "install80.iso"},
		{"crush", []string{"-workspace", ws, "-dry-run", "crush", "openbsd", "-config", crushCfg, filepath.Join(ws, ".workdir", "repro", "repro.syz")}, "syz-crush"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			err := cli.Execute(context.Background(), tc.args, &out, &errBuf)
			require.NoError(t, err, "stderr: %s", errBuf.String())
			assert.Contains(t, out.String(), tc.contains)
		})
	}
}
