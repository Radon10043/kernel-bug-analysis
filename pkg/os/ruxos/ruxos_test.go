package ruxos_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Radon10043/kia/pkg/cli"
	"github.com/Radon10043/kia/pkg/os/ruxos"
	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/workspace"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupRuxOSWorkspace(t *testing.T) string {
	t.Helper()
	ws := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(ws, "Makefile"), []byte("kia:\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(ws, "config", "ruxos"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "config", "ruxos", "ruxos.toml"), []byte(`
app = "apps/c/dl"
mode = "reldebug"
log = "warn"
smp = 1
musl = true
features = ["net", "select", "epoll"]
lto = false
debug-assertions = true
overflow-checks = true

[instrumentation]
kcov = false
kasan = false
kasan_selftest = false

[arch.x86_64]
platform = "x86_64-qemu-q35"
bus = "pci"
`), 0o644))

	kdir := filepath.Join(ws, ".workdir", "kernel", "ruxos")
	require.NoError(t, os.MkdirAll(filepath.Join(kdir, "modules", "ruxruntime", "src"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(kdir, "apps", "c", "dl"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(kdir, "platforms"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(kdir, "Makefile"), []byte("TARGET_DIR ?=\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(kdir, "platforms", "x86_64-qemu-q35.toml"), []byte("platform = \"x86_64-qemu-q35\"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(kdir, "kernel.elf"), []byte("\x7fELFdummy"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(kdir, "kernel.bin"), []byte("bin"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(kdir, "opensbi.bin"), []byte("sbi"), 0o644))

	imgDir := filepath.Join(ws, ".workdir", "image", "ruxos")
	require.NoError(t, os.MkdirAll(filepath.Join(imgDir, "rootfs", "bin"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(imgDir, "rootfs", "lib"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(imgDir, "scratch.img"), make([]byte, 512), 0o644))

	reproDir := filepath.Join(ws, ".workdir", "repro")
	require.NoError(t, os.MkdirAll(reproDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(reproDir, "repro.c"), []byte("int main(void){return 0;}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(reproDir, "repro.syz"), []byte("getpid()\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(reproDir, "kernel.log"), []byte("[0.123 0:1 ruxtask:42] panicked at modules/ruxtask/src/run_queue.rs:42:\n  assertion failed\n"), 0o644))

	syzDir := filepath.Join(ws, ".workdir", "syzkaller")
	require.NoError(t, os.MkdirAll(filepath.Join(syzDir, "bin", "linux_amd64"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(syzDir, "Makefile"), []byte("all:\n"), 0o644))
	return ws
}

func TestRuxOSDefaultPathsAndZeroShortFlags(t *testing.T) {
	tgt := &ruxos.Platform{}
	assert.Equal(t, "ruxos", tgt.Name())
	assert.Equal(t, platform.Ports{}, tgt.DefaultPorts())

	ws := workspace.Workspace{Root: "/repo"}
	p := tgt.DefaultPaths(ws)
	assert.Equal(t, "/repo/.workdir/kernel/ruxos", p.KernelDir)
	assert.Equal(t, "/repo/config/ruxos/ruxos.toml", p.ConfigFile)
	assert.Equal(t, "/repo/.workdir/image/ruxos", p.ImagePath)

	rt := &platform.Runtime{}
	root := cli.NewRootCommand(rt)
	cli.VisitAllFlags(root, func(c *cobra.Command, f *pflag.Flag) {
		if strings.Contains(c.CommandPath(), "ruxos") {
			assert.Empty(t, f.Shorthand, "flag -%s on %q must not have a shorthand", f.Name, c.CommandPath())
		}
	})
}

func TestParseRuxOSBuildConfigAndRuxconfigMerge(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "ruxos.toml")
	require.NoError(t, os.WriteFile(cfgPath, []byte(`
app = "apps/c/dl"
mode = "reldebug"
smp = 2
features = ["net"]
[instrumentation]
kasan = true
kasan_selftest = true
[arch.x86_64]
platform = "x86_64-qemu-q35"
features = ["epoll"]
[ruxconfig]
task-stack-size = "0x80000"
`), 0o644))

	cfg, err := ruxos.ParseBuildConfig(cfgPath, "x86_64", "debug", dir, dir)
	require.NoError(t, err)
	assert.Equal(t, "x86_64", cfg.Arch)
	assert.Equal(t, "debug", cfg.Log)
	assert.Equal(t, 2, cfg.SMP)
	assert.True(t, cfg.KASAN)
	assert.Equal(t, "0xdfffff9070000000", cfg.KASANMappingOffset)
	assert.Equal(t, []string{"net", "epoll"}, cfg.Features)
	assert.Equal(t, "0x80000", cfg.RuxconfigOverrides["task-stack-size"])

	// Reject KASAN on aarch64.
	_, err = ruxos.ParseBuildConfig(cfgPath, "aarch64", "", dir, dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported on aarch64")

	// Merge [ruxconfig] onto platform TOML.
	basePlat := filepath.Join(dir, "plat.toml")
	outPlat := filepath.Join(dir, "out.toml")
	require.NoError(t, os.WriteFile(basePlat, []byte("platform = \"x86_64-qemu-q35\"\nticks-per-sec = \"100\"\n"), 0o644))
	pname, err := ruxos.MergePlatformConfig(basePlat, outPlat, cfg.RuxconfigOverrides)
	require.NoError(t, err)
	assert.Equal(t, "x86_64-qemu-q35", pname)
	mergedRaw, err := os.ReadFile(outPlat)
	require.NoError(t, err)
	assert.Contains(t, string(mergedRaw), `task-stack-size = "0x80000"`)
}

func TestRelocateRuxOSMmap(t *testing.T) {
	src := `
mmap((void*)0x7f0000000000ul, 0x1000000, PROT_READ|PROT_WRITE, MAP_FIXED, -1, 0);
memcpy((void*)0x7f0000000100, "./syzkaller.0", 13);
int x = 0x1234;
`
	reloc, cnt, origBase, tgtBase := ruxos.RelocateRuxOSMmap(src, "x86_64")
	assert.Equal(t, 2, cnt)
	assert.Equal(t, uint64(0x7F0000000000), origBase)
	assert.Equal(t, uint64(0xFFFFA00000000000), tgtBase)
	assert.Contains(t, reloc, "0xffffa00000000000ul")
	assert.Contains(t, reloc, "0xffffa00000000100ul")
	assert.Contains(t, reloc, `"/tmp/syzkaller.0"`)
	assert.Contains(t, reloc, "0x1234")

	relocRV, cntRV, _, tgtRV := ruxos.RelocateRuxOSMmap(src, "riscv64")
	assert.Equal(t, 2, cntRV)
	assert.Equal(t, uint64(0xFFFFFFE000000000), tgtRV)
	assert.Contains(t, relocRV, "0xffffffe000000000ul")
}

func TestPostprocessRuxOSCNoForkAndRelocation(t *testing.T) {
	raw := `#define _GNU_SOURCE
#include <stdio.h>
static unsigned long long procid;
uint64_t r[2] = {0xffffffffffffffff, 0xffffffffffffffff};
static void use_temporary_dir(void)
{
  mkdir("foo", 0777);
}
static int do_sandbox_none(void)
{
  fork();
  loop();
  return 0;
}
static void execute_one(void)
{
  mmap((void*)0x200000000000ul, 0x1000, 3, 0x32, -1, 0);
}
static void loop(void)
{
  for (int iter = 0;; iter++) {
    int pid = fork();
    if (pid == 0) execute_one();
  }
}
int main(void)
{
  for (procid = 0; procid < 4; procid++) {
    if (fork() == 0) {
      use_temporary_dir();
      do_sandbox_none();
    }
  }
  sleep(1000000);
  return 0;
}
`
	out := ruxos.PostprocessRuxOSC(raw, 4, false, true)
	assert.Contains(t, out, "0x7f0000000000ul")
	assert.Contains(t, out, "static __thread unsigned long long procid;")
	assert.Contains(t, out, "static __thread uint64_t r[2]")
	assert.Contains(t, out, "pthread_create(&ruxos_workers[ruxos_started]")
	assert.Contains(t, out, "ruxos_proc_worker")
	assert.NotContains(t, out, "if (fork() == 0)")
}

func TestDeinterleaveKASANAndDemangleRust(t *testing.T) {
	interleaved := "\x1b[31mBUG: KASAN: [0.500 1:2 ruxmm:10] Page Fault: Access violation\n" +
		"heap-use-after-free\nKASAN: read of size 8 at 0xffff800001234568\n" +
		"KASAN: pc 0xffffffff80123456\nKASAN: shadow 0xdfffff9070001234\x1b[0m\n"
	cleaned := ruxos.DeinterleaveKASAN(ruxos.StripANSI(interleaved))
	assert.Contains(t, cleaned, "BUG: KASAN: heap-use-after-free\nKASAN: read of size 8 at 0xffff800001234568\nKASAN: pc 0xffffffff80123456\nKASAN: shadow 0xdfffff9070001234\n")

	assert.Equal(t, "<ruxfs::File as core::ops::Drop>::drop",
		ruxos.DemangleRustSymbol("_$LT$ruxfs..File$u20$as$u20$core..ops..Drop$GT$::drop::h0123456789abcdef"))

	rep := ruxos.BuildRuxOSReport(cleaned, "", "", "/src")
	assert.Contains(t, rep, "TITLE: KASAN: use-after-free Read at 0xffffffff80123456")
}

func TestBuildQEMUArgsMultiArch(t *testing.T) {
	opts := &ruxos.QEMUOpts{SMP: 2, Mem: 2048, Net: true}
	argsX86, err := ruxos.BuildQEMUArgs("x86_64", "tcg", "/k/kernel.elf", "", "/tmp/rf", "/img/scratch.img", opts, []string{"/bin/repro", "arg1"})
	require.NoError(t, err)
	joinedX86 := strings.Join(argsX86, " ")
	assert.Contains(t, joinedX86, "-machine q35 -accel tcg -kernel /k/kernel.elf")
	assert.Contains(t, joinedX86, "virtio-9p-pci,fsdev=root,mount_tag=rootfs")
	assert.Contains(t, joinedX86, "-append ;/bin/repro,arg1;")

	argsRV, err := ruxos.BuildQEMUArgs("riscv64", "tcg", "/k/kernel.bin", "/k/opensbi.bin", "/tmp/rf", "", opts, []string{"/bin/repro"})
	require.NoError(t, err)
	assert.Contains(t, strings.Join(argsRV, " "), "-bios /k/opensbi.bin")
	assert.Contains(t, strings.Join(argsRV, " "), "virtio-9p-device")

	argsARM, err := ruxos.BuildQEMUArgs("aarch64", "tcg", "/k/kernel.bin", "", "/tmp/rf", "", opts, []string{"/bin/repro"})
	require.NoError(t, err)
	assert.Contains(t, strings.Join(argsARM, " "), "-machine virt,gic-version=2")
	assert.Contains(t, strings.Join(argsARM, " "), "-cpu cortex-a72")
}

func TestRuxOSDryRuns(t *testing.T) {
	ws := setupRuxOSWorkspace(t)
	crushCfg := filepath.Join(ws, ".workdir", "repro", "crush.cfg")
	require.NoError(t, os.WriteFile(crushCfg, []byte(`{
		"target": "linux/amd64",
		"workdir": "`+filepath.Join(ws, ".workdir", "repro")+`",
		"kernel_obj": "`+filepath.Join(ws, ".workdir", "kernel", "ruxos")+`",
		"kernel_src": "`+filepath.Join(ws, ".workdir", "kernel", "ruxos")+`",
		"syzkaller": "`+filepath.Join(ws, ".workdir", "syzkaller")+`",
		"type": "qemudirect",
		"vm": {
			"rootfs": "`+filepath.Join(ws, ".workdir", "image", "ruxos", "rootfs")+`",
			"kernel": "`+filepath.Join(ws, ".workdir", "kernel", "ruxos", "kernel.elf")+`"
		}
	}`), 0o644))

	cases := []struct {
		name     string
		args     []string
		contains string
	}{
		{"build", []string{"-workspace", ws, "-dry-run", "build", "ruxos"}, "ARCH=x86_64"},
		{"create-image", []string{"-workspace", ws, "-dry-run", "create-image", "ruxos"}, "scratch.img"},
		{"qemu", []string{"-workspace", ws, "-dry-run", "qemu", "ruxos", "--", "/bin/repro"}, ";/bin/repro;"},
		{"exec-c", []string{"-workspace", ws, "-dry-run", "exec", "ruxos", filepath.Join(ws, ".workdir", "repro", "repro.c")}, "-mno-red-zone"},
		{"exec-syz-via-c", []string{"-workspace", ws, "-dry-run", "exec", "ruxos", "-via-c", filepath.Join(ws, ".workdir", "repro", "repro.syz")}, "syz-prog2c"},
		{"prog2c", []string{"-workspace", ws, "-dry-run", "prog2c", "ruxos"}, "no-fork=true"},
		{"extract", []string{"-workspace", ws, "-dry-run", "extract", "ruxos"}, "extract ruxos"},
		{"symbolize", []string{"-workspace", ws, "-dry-run", "symbolize", "ruxos"}, "syz-symbolize"},
		{"crush", []string{"-workspace", ws, "-dry-run", "crush", "ruxos", "-config", crushCfg, filepath.Join(ws, ".workdir", "repro", "repro.syz")}, "syz-crush"},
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
