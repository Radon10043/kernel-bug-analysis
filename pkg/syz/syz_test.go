package syz

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/Radon10043/kia/pkg/proc"
	"github.com/stretchr/testify/require"
)

func TestCleanLog(t *testing.T) {
	in := []byte("\x1b[31mBUG:\x1b[0m crash\r\nline2\r\n")
	require.Equal(t, "BUG: crash\nline2\n", string(CleanLog(in)))
}

func TestEnsureHostToolLazyDryRunAndExisting(t *testing.T) {
	tmp := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "Makefile"), []byte("all:\n"), 0o644))

	var out, errBuf bytes.Buffer
	r := &proc.Runner{DryRun: true, Stdout: &out, Stderr: &errBuf}
	p, err := EnsureHostTool(context.Background(), r, tmp, ToolProg2C, 4)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(tmp, "bin", "syz-prog2c"), p)
	require.Contains(t, out.String(), "make -C "+tmp+" generate prog2c -j4")

	// When executable already exists, no build is invoked.
	out.Reset()
	require.NoError(t, os.MkdirAll(filepath.Join(tmp, "bin"), 0o755))
	require.NoError(t, os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755))
	p2, err := EnsureHostTool(context.Background(), r, tmp, ToolProg2C, 4)
	require.NoError(t, err)
	require.Equal(t, p, p2)
	require.Empty(t, out.String())
}

func TestExtractReproLog(t *testing.T) {
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "repro.log")
	logText := `2026/12/15 10:00:00 reproducing crash 'KASAN: slab-out-of-bounds Read in foo'
2026/12/15 10:00:01 testing program (duration=10s, {Threaded:true Repeat:true Procs:4 Sandbox:none})
executing program 0:
r0 = socket(0x2, 0x1, 0x0)
write(r0, &(0x7f0000000000)='abc', 0x3)
close(r0)
program crashed: KASAN: slab-out-of-bounds Read in foo
2026/12/15 10:00:12 testing program (duration=10s, {Threaded:false Repeat:true Procs:1 Sandbox:none})
executing program 0:
r0 = socket(0x2, 0x1, 0x0)
write(r0, &(0x7f0000000000)='abc', 0x3)
program crashed: KASAN: slab-out-of-bounds Read in foo
2026/12/15 10:00:25 extracting C reproducer
`
	require.NoError(t, os.WriteFile(logPath, []byte(logText), 0o644))

	var out, errBuf bytes.Buffer
	err := Extract(ExtractOpts{
		Input:      logPath,
		Output:     "-",
		Mode:       "auto",
		ExactTitle: true,
		Index:      -1,
		Proc:       -1,
		Stdout:     &out,
		Stderr:     &errBuf,
	}, ExtractProfile{})
	require.NoError(t, err)
	require.Equal(t, "# {Threaded:false Repeat:true Procs:1 Sandbox:none}\nr0 = socket(0x2, 0x1, 0x0)\nwrite(r0, &(0x7f0000000000)='abc', 0x3)\n", out.String())
}

func TestExtractCrashLog(t *testing.T) {
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "log0")
	logText := `executing program 0 (id=10):
getpid()
executing program 1 (id=11):
r0 = openat(0xffffffffffffff9c, &(0x7f0000000000)='/dev/null', 0x0, 0x0)
BUG: KASAN: use-after-free in bar
Read of size 8 at addr ffff888000000000
`
	require.NoError(t, os.WriteFile(logPath, []byte(logText), 0o644))

	var out, errBuf bytes.Buffer
	err := Extract(ExtractOpts{
		Input:      tmp,
		Output:     "-",
		Mode:       "auto",
		Index:      -1,
		Proc:       -1,
		WithHeader: true,
		Stdout:     &out,
		Stderr:     &errBuf,
	}, ExtractProfile{
		CrashStartRe: regexp.MustCompile(`BUG:|KASAN:`),
	})
	require.NoError(t, err)
	require.Contains(t, out.String(), "# source: log=log0 proc=1 id=11")
	require.Contains(t, out.String(), "r0 = openat(")
	require.Contains(t, errBuf.String(), "BUG: KASAN: use-after-free in bar")
}

func TestValidateCrushConfigRejectsPlaceholders(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "repro.cfg")
	require.NoError(t, os.WriteFile(cfgPath, []byte(`{
  "target": "linux/amd64",
  "workdir": "__WORKDIR__",
  "syzkaller": "__SYZKALLER__",
  "vm": {
    "qemu_args": "-drive file=__IMAGE__/scratch.img"
  }
}`), 0o644))

	cfg, err := LoadCrushConfig(cfgPath)
	require.NoError(t, err)
	err = ValidateCrushConfig(cfg, cfgPath)
	require.Error(t, err)
	require.Equal(t, proc.ExitUsage, proc.ExitCode(err))
	require.Contains(t, err.Error(), "__WORKDIR__")
	require.Contains(t, err.Error(), "vm.qemu_args")
}

func TestValidateCrushConfigInitrdAndHostFuzzer(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "fuchsia.cfg")
	require.NoError(t, os.WriteFile(cfgPath, []byte(`{
  "target": "fuchsia/amd64",
  "workdir": "`+tmp+`/work",
  "syzkaller": "`+tmp+`/syz",
  "vm": {
    "initrd": "__INITRD__"
  }
}`), 0o644))

	cfg, err := LoadCrushConfig(cfgPath)
	require.NoError(t, err)
	err = ValidateCrushConfig(cfg, cfgPath)
	require.Error(t, err)
	require.Equal(t, proc.ExitUsage, proc.ExitCode(err))
	require.Contains(t, err.Error(), "vm.initrd")

	// EnsureTargetExecprog only requires syz-execprog (not syz-executor).
	syzDir := filepath.Join(tmp, "syz")
	require.NoError(t, os.MkdirAll(filepath.Join(syzDir, "bin", "fuchsia_amd64"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(syzDir, "Makefile"), []byte("all:\n"), 0o644))
	execprog := filepath.Join(syzDir, "bin", "fuchsia_amd64", "syz-execprog")
	require.NoError(t, os.WriteFile(execprog, []byte{0x7f, 'E', 'L', 'F', 0x02}, 0o755))

	var out, errBuf bytes.Buffer
	r := &proc.Runner{DryRun: false, Stdout: &out, Stderr: &errBuf}
	got, err := EnsureTargetExecprog(context.Background(), r, syzDir, "fuchsia", "amd64", 4, nil)
	require.NoError(t, err)
	require.Equal(t, execprog, got)

	// BlueOS is also a HostFuzzer target (in-kernel syz-executor linked into kernel.all).
	blueosExecprog := filepath.Join(syzDir, "bin", "blueos_riscv64", "syz-execprog")
	require.NoError(t, os.MkdirAll(filepath.Dir(blueosExecprog), 0o755))
	require.NoError(t, os.WriteFile(blueosExecprog, []byte{0x7f, 'E', 'L', 'F', 0x02}, 0o755))
	gotBlueOS, err := EnsureTargetExecprog(context.Background(), r, syzDir, "blueos", "riscv64", 4, nil)
	require.NoError(t, err)
	require.Equal(t, blueosExecprog, gotBlueOS)
}
