package blueos_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Radon10043/kia/pkg/cli"
	"github.com/Radon10043/kia/pkg/os/blueos"
	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/repro"
	"github.com/Radon10043/kia/pkg/syz"
	"github.com/Radon10043/kia/pkg/workspace"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

func setupFakeWorkspace(t *testing.T) string {
	t.Helper()
	ws := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(ws, "Makefile"), []byte("kia:\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(ws, "config", "blueos"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "config", "blueos", "blueos.toml"), []byte(`
app = "shell"
build_type = "debug"
syscall_mode = "dsc"
lto = false

[instrumentation]
kcov = false
kasan = false

[arch.riscv64]
board = "qemu_riscv64"
kasan_mapping_offset = "0xdffffc0000000000"

[arch.aarch64]
board = "qemu_virt64_aarch64"

[arch.riscv32]
board = "qemu_riscv32"

[arch.arm]
board = "qemu_mps2_an385"
`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "config", "blueos", "repro.cfg"), []byte(`{
  "name": "blueos",
  "target": "blueos/riscv64",
  "workdir": "__WORKDIR__",
  "kernel_obj": "__KERNEL__",
  "kernel_src": "__KERNEL__",
  "syzkaller": "__SYZKALLER__",
  "type": "qemudirect",
  "vm": {
    "rootfs": "__IMAGE__/blueos.img",
    "kernel": "__KERNEL__/kernel.all"
  }
}`), 0o644))
	return ws
}

func writeFakeBlueOSTree(t *testing.T, dir string, withSyzRunner, withSyscallMode bool) {
	t.Helper()
	for _, sub := range []string{
		filepath.Join(dir, "build", "boards"),
		filepath.Join(dir, "kernel", "kernel", "src"),
		filepath.Join(dir, "kernel", "kconfig", "config", "qemu_riscv64", "debug"),
		filepath.Join(dir, "kernel", "kconfig", "config", "qemu_virt64_aarch64", "debug"),
		filepath.Join(dir, "kernel", "scal"),
		filepath.Join(dir, "shell"),
	} {
		require.NoError(t, os.MkdirAll(sub, 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "BUILD.gn"), []byte("group(\"default\") {}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "build", "boards", "qemu_riscv64.gni"), []byte("board_default_toolchain = \"blueos_riscv64\"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "build", "boards", "qemu_virt64_aarch64.gni"), []byte("board_default_toolchain = \"blueos_aarch64\"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kernel", "kconfig", "config", "qemu_riscv64", "debug", "defconfig"), []byte("CONFIG_ENABLE_VFS=y\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kernel", "kconfig", "config", "qemu_virt64_aarch64", "debug", "defconfig"), []byte("CONFIG_ENABLE_VFS=y\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "shell", "BUILD.gn"), []byte("reload_autoconf_and_build(\"shell\") {}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kernel.all"), []byte{0x7f, 'E', 'L', 'F', 0x02}, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kernel.bin"), []byte("bin"), 0o644))
	if withSyscallMode {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "kernel", "scal", "features.gni"), []byte("declare_args() { syscall_mode = \"dsc\" }\n"), 0o644))
	}
	if withSyzRunner {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "apps", "syz_runner"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "apps", "syz_runner", "BUILD.gn"), []byte("reload_autoconf_and_build(\"syz_runner\") {}\n"), 0o644))
	}
}

func writeFakeSyzDir(t *testing.T, dir string, withBinaries bool) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Makefile"), []byte("all:\n"), 0o644))
	if withBinaries {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "bin", "blueos_riscv64"), 0o755))
		for _, p := range []string{
			filepath.Join(dir, "bin", "syz-symbolize"),
			filepath.Join(dir, "bin", "syz-prog2c"),
			filepath.Join(dir, "bin", "syz-crush"),
			filepath.Join(dir, "bin", "blueos_riscv64", "syz-execprog"),
		} {
			require.NoError(t, os.WriteFile(p, []byte{0x7f, 'E', 'L', 'F', 0x02}, 0o755))
		}
	}
}

func TestPlatformMetadataAndZeroShorthands(t *testing.T) {
	tgt, ok := platform.Get("blueos")
	require.True(t, ok)
	require.Equal(t, "blueos", tgt.Name())
	require.Equal(t, platform.Ports{}, tgt.DefaultPorts())

	wsRoot := setupFakeWorkspace(t)
	paths := tgt.DefaultPaths(workspace.Workspace{Root: wsRoot})
	require.Equal(t, filepath.Join(wsRoot, ".workdir", "kernel", "blueos"), paths.KernelDir)
	require.Equal(t, filepath.Join(wsRoot, "config", "blueos", "blueos.toml"), paths.ConfigFile)
	require.Equal(t, filepath.Join(wsRoot, ".workdir", "image", "blueos", "blueos.img"), paths.ImagePath)
	require.Empty(t, paths.SSHKey)

	root := cli.NewRootCommand(&platform.Runtime{})
	expectedVerbs := []string{"build", "create-image", "qemu", "exec", "symbolize", "prog2c", "extract", "crush", "_runner"}
	for _, verb := range expectedVerbs {
		foundVerb := false
		for _, c := range root.Commands() {
			if c.Name() == verb {
				foundVerb = true
				foundBlueOS := false
				for _, sub := range c.Commands() {
					if sub.Name() == "blueos" {
						foundBlueOS = true
						break
					}
				}
				require.True(t, foundBlueOS, "expected subcommand %q under %q", "blueos", verb)
			}
		}
		require.True(t, foundVerb, "missing action command %q", verb)
	}

	cli.VisitAllFlags(root, func(c *cobra.Command, f *pflag.Flag) {
		if strings.Contains(c.CommandPath(), "blueos") {
			require.Empty(t, f.Shorthand, "command %q flag -%s must not define a shorthand", c.CommandPath(), f.Name)
		}
	})
}

func TestNormalizeArchAndBoardToArch(t *testing.T) {
	ai, err := blueos.NormalizeArch("")
	require.NoError(t, err)
	require.Equal(t, "riscv64", ai.Canonical)
	require.Equal(t, "qemu_riscv64", ai.DefaultBoard)
	require.Equal(t, "riscv64-vivo-blueos", ai.RustTarget)

	ai, err = blueos.NormalizeArch("arm64")
	require.NoError(t, err)
	require.Equal(t, "aarch64", ai.Canonical)
	require.Equal(t, "arm64", ai.Syz)
	require.Equal(t, "qemu_virt64_aarch64", ai.DefaultBoard)

	ai, err = blueos.NormalizeArch("riscv32")
	require.NoError(t, err)
	require.Equal(t, "qemu_riscv32", ai.DefaultBoard)

	ai, err = blueos.NormalizeArch("thumbv7m")
	require.NoError(t, err)
	require.Equal(t, "arm", ai.Canonical)
	require.Equal(t, "qemu_mps2_an385", ai.DefaultBoard)

	_, err = blueos.NormalizeArch("sparc64")
	require.Error(t, err)
	require.Equal(t, proc.ExitUsage, proc.ExitCode(err))

	inferred, ok := blueos.BoardToArch("qemu_virt64_aarch64")
	require.True(t, ok)
	require.Equal(t, "aarch64", inferred.Canonical)

	_, ok = blueos.BoardToArch("unknown_board")
	require.False(t, ok)
}

func TestParseBuildConfigAndValidation(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "blueos.toml")
	require.NoError(t, os.WriteFile(cfgPath, []byte(`
app = "apps/syz_runner"
build_type = "debug"
syscall_mode = "dsc"
lto = false

[instrumentation]
kcov = true
kasan = true

[arch.riscv64]
board = "qemu_riscv64"
kasan_mapping_offset = "0xdffffc0000000000"

[gn_args]
gnrt_mode = "build"

[kconfig]
CONFIG_TICKS_PER_SECOND = 100
MAIN_THREAD_STACK_SIZE = 65536
ENABLE_DEBUG_LOG = false
`), 0o644))

	cfg, err := blueos.ParseBuildConfig(cfgPath, "riscv64", "", "", "", "", "", "", dir, dir)
	require.NoError(t, err)
	require.Equal(t, "riscv64", cfg.Arch.Canonical)
	require.Equal(t, "syz_runner", cfg.App)
	require.Equal(t, "qemu_riscv64", cfg.Board)
	require.Equal(t, "debug", cfg.BuildType)
	require.Equal(t, "dsc", cfg.SyscallMode)
	require.True(t, cfg.KCOV)
	require.True(t, cfg.KASAN)
	require.Equal(t, "0xdffffc0000000000", cfg.KASANMappingOffset)
	require.Equal(t, []string{`gnrt_mode="build"`}, cfg.GNArgs)
	require.Equal(t, []string{
		"# CONFIG_ENABLE_DEBUG_LOG is not set",
		"CONFIG_MAIN_THREAD_STACK_SIZE=65536",
		"CONFIG_TICKS_PER_SECOND=100",
	}, cfg.KconfigLines)

	// Reject LTO + KASAN combination.
	badLTO := filepath.Join(dir, "bad-lto.toml")
	require.NoError(t, os.WriteFile(badLTO, []byte("lto = true\n[instrumentation]\nkasan = true\n"), 0o644))
	_, err = blueos.ParseBuildConfig(badLTO, "", "", "", "", "", "", "", dir, dir)
	require.Error(t, err)
	require.Contains(t, err.Error(), "lto")

	// Reject duplicate instrumentation key at top-level and under [instrumentation].
	dupKey := filepath.Join(dir, "dup.toml")
	require.NoError(t, os.WriteFile(dupKey, []byte("kcov = true\n[instrumentation]\nkcov = false\n"), 0o644))
	_, err = blueos.ParseBuildConfig(dupKey, "", "", "", "", "", "", "", dir, dir)
	require.Error(t, err)
	require.Contains(t, err.Error(), "both at top level")

	// Reject linux_abi on Cortex-M board.
	_, err = blueos.ParseBuildConfig(cfgPath, "arm", "qemu_mps2_an385", "", "linux_abi", "", "", "", dir, dir)
	require.Error(t, err)
	require.Contains(t, err.Error(), "linux_abi")

	// Reject unknown top-level key.
	unkKey := filepath.Join(dir, "unk.toml")
	require.NoError(t, os.WriteFile(unkKey, []byte("bogus_key = 1\n"), 0o644))
	_, err = blueos.ParseBuildConfig(unkKey, "", "", "", "", "", "", "", dir, dir)
	require.Error(t, err)
	require.Contains(t, err.Error(), "unknown top-level key")
}

func TestBuildQEMUArgsMatrix(t *testing.T) {
	bin, args, err := blueos.BuildQEMUArgs("qemu_riscv64", "/k/kernel.all", "/img/blueos.img", &blueos.QEMUOpts{
		SMP:        1,
		Mem:        256,
		RPCDualNIC: true,
		GuestFwd:   []string{"tcp:10.0.2.100:12345-tcp:127.0.0.1:44444"},
		Append:     ";syz-executor,runner,0,10.0.2.100,12345;",
	})
	require.NoError(t, err)
	require.Equal(t, "qemu-system-riscv64", bin)
	joined := strings.Join(args, " ")
	require.Contains(t, joined, "-machine virt -bios none -global virtio-mmio.force-legacy=false")
	require.Contains(t, joined, "file=/img/blueos.img,format=raw,id=hd,if=none,snapshot=on")
	require.Contains(t, joined, "mac=52:54:00:12:34:fe")
	require.Contains(t, joined, "mac=52:54:00:12:34:01")
	require.Contains(t, joined, "guestfwd=tcp:10.0.2.100:12345-tcp:127.0.0.1:44444")
	require.Contains(t, joined, "-append ;syz-executor,runner,0,10.0.2.100,12345;")

	binA64, argsA64, err := blueos.BuildQEMUArgs("qemu_virt64_aarch64", "/k/kernel.all", "", &blueos.QEMUOpts{
		SMP:         4,
		Mem:         512,
		Semihosting: true,
		GDB:         true,
		GDBPort:     2345,
	})
	require.NoError(t, err)
	require.Equal(t, "qemu-system-aarch64", binA64)
	joinedA64 := strings.Join(argsA64, " ")
	require.Contains(t, joinedA64, "-machine virt,virtualization=on,gic-version=3 -cpu cortex-a53")
	require.Contains(t, joinedA64, "-semihosting-config enable=on")
	require.Contains(t, joinedA64, "-gdb tcp::2345 -S")

	binARM, argsARM, err := blueos.BuildQEMUArgs("qemu_mps2_an385", "/k/kernel.all", "", &blueos.QEMUOpts{SMP: 1, Mem: 64})
	require.NoError(t, err)
	require.Equal(t, "qemu-system-arm", binARM)
	require.Contains(t, strings.Join(argsARM, " "), "-machine mps2-an385")
}

func TestBuildBlueOSReportAndDemangle(t *testing.T) {
	require.Equal(t, "blueos::vfs::path::resolve", blueos.DemangleRustSymbol("_ZN6blueos3vfs4path7resolve17h1234567890abcdefE"))

	panicLog := "\x1b[31mpanicked at ../../kernel/kernel/src/vfs/procfs/stat.rs:115:17:\x1b[0m\r\n" +
		"attempt to subtract with overflow\r\n" +
		"Oops: attempt to subtract with overflow\r\n" +
		"---- Begin stack unwinding ----\r\n" +
		"   0:         0x800137da - <unknown>\r\n" +
		"---- Ended stack unwinding ----\r\n"
	rep := blueos.BuildBlueOSReport(string(syz.CleanLog([]byte(panicLog))), "", "", "")
	require.Contains(t, rep, "TITLE: panic: attempt to subtract with overflow at vfs/procfs/stat.rs:115")

	trapLog := "[C#0:0x80200000] Unexpected trap: context: Context { mepc: 0x80012340, ra: 0x80010010 }, mcause: 0x5, mtval: 0x0\n"
	repTrap := blueos.BuildBlueOSReport(trapLog, "", "", "")
	require.Contains(t, repTrap, "TITLE: panic: Unexpected trap (mcause 5) at 0x80012340")

	kasanLog := "==================================================================\n" +
		"BUG: KASAN: heap-use-after-free in 0x8002abcd\n" +
		"Read of size 8 at addr 0x80401234\n" +
		"  [<0x8002abcd>]\n" +
		"==================================================================\n"
	repKasan := blueos.BuildBlueOSReport(kasanLog, "", "", "")
	require.Contains(t, repKasan, "TITLE: KASAN: use-after-free Read at 0x8002abcd")
}

func TestDryRunSubcommandsAndErrors(t *testing.T) {
	ws := setupFakeWorkspace(t)
	kdir := filepath.Join(ws, ".workdir", "kernel", "blueos")
	writeFakeBlueOSTree(t, kdir, true, true)
	syzDir := filepath.Join(ws, ".workdir", "syzkaller")
	writeFakeSyzDir(t, syzDir, true)

	imgDir := filepath.Join(ws, ".workdir", "image", "blueos")
	require.NoError(t, os.MkdirAll(imgDir, 0o755))
	imgPath := filepath.Join(imgDir, "blueos.img")
	require.NoError(t, os.WriteFile(imgPath, make([]byte, 512), 0o644))

	reproDir := filepath.Join(ws, ".workdir", "repro")
	require.NoError(t, os.MkdirAll(reproDir, 0o755))
	syzProg := filepath.Join(reproDir, "repro.syz")
	require.NoError(t, os.WriteFile(syzProg, []byte("# {Threaded:false Repeat:true Procs:1 Sandbox:none}\nopen(&(0x85000000)='/tmp/a', 0x0, 0x0)\n"), 0o644))
	cFile := filepath.Join(reproDir, "repro.c")
	require.NoError(t, os.WriteFile(cFile, []byte("#include <stdio.h>\nint main(void){return 0;}\n"), 0o644))
	klog := filepath.Join(reproDir, "kernel.log")
	require.NoError(t, os.WriteFile(klog, []byte("executing program 0 (id=7):\nopen(&(0x85000000)='/tmp/a', 0x0, 0x0)\npanicked at kernel/kernel/src/vfs/syscalls.rs:42:5:\nindex out of bounds\nOops: index out of bounds\n"), 0o644))

	runCLI := func(args ...string) (string, string, error) {
		var out, errOut bytes.Buffer
		full := append([]string{"-workspace=" + ws}, args...)
		err := cli.Execute(context.Background(), full, &out, &errOut)
		return out.String(), errOut.String(), err
	}

	// build (upstream shell target)
	out, _, err := runCLI("-dry-run", "build", "blueos")
	require.NoError(t, err)
	require.Contains(t, out, "board=qemu_riscv64")
	require.Contains(t, out, "syscall_mode=dsc")
	require.Contains(t, out, "target=shell:shell")
	require.Contains(t, out, "gnrt sync --all")

	// build (SyzOxide syz_runner target)
	out, _, err = runCLI("-dry-run", "build", "blueos", "-app", "syz_runner", "-no-gnrt-sync")
	require.NoError(t, err)
	require.Contains(t, out, "cross-compile libblueos_executor.a")
	require.NotContains(t, out, "gnrt sync --all")

	// create-image
	out, _, err = runCLI("-dry-run", "create-image", "blueos", "-disk-size-mb", "64")
	require.NoError(t, err)
	require.Contains(t, out, "FAT16")
	require.Contains(t, out, "blueos.img")

	// create-image rejects out-of-range size
	_, _, err = runCLI("-dry-run", "create-image", "blueos", "-disk-size-mb", "8")
	require.Error(t, err)
	require.Equal(t, proc.ExitUsage, proc.ExitCode(err))

	// qemu
	out, _, err = runCLI("-dry-run", "qemu", "blueos", "-append", "kasan_selftest")
	require.NoError(t, err)
	require.Contains(t, out, "qemu-system-riscv64")
	require.Contains(t, out, "kasan_selftest")

	// exec -mode syz
	out, _, err = runCLI("-dry-run", "exec", "blueos", syzProg)
	require.NoError(t, err)
	require.Contains(t, out, "syz-execprog")
	require.Contains(t, out, "-os=blueos")
	require.Contains(t, out, "_runner blueos")

	// exec -mode binary
	out, _, err = runCLI("-dry-run", "exec", "blueos", "-mode", "binary", filepath.Join(kdir, "kernel.all"))
	require.NoError(t, err)
	require.Contains(t, out, "qemu-system-riscv64")

	// exec -kasan-selftest
	out, _, err = runCLI("-dry-run", "exec", "blueos", "-kasan-selftest")
	require.NoError(t, err)
	require.Contains(t, out, "-append kasan_selftest")

	// exec -mode c rejected with clear usage error
	_, _, err = runCLI("-dry-run", "exec", "blueos", "-mode", "c", cFile)
	require.Error(t, err)
	require.Equal(t, proc.ExitUsage, proc.ExitCode(err))
	require.Contains(t, err.Error(), "single-address-space")

	// prog2c
	out, _, err = runCLI("-dry-run", "prog2c", "blueos", syzProg)
	require.NoError(t, err)
	require.Contains(t, out, "-os=blueos")
	require.Contains(t, out, "-arch=riscv64")

	// symbolize
	out, _, err = runCLI("-dry-run", "symbolize", "blueos", klog)
	require.NoError(t, err)
	require.Contains(t, out, "-os=blueos")
	require.Contains(t, out, "-arch=riscv64")

	// extract (live, no external tools needed)
	out, errOut, err := runCLI("extract", "blueos", "-with-header", klog)
	require.NoError(t, err)
	require.Contains(t, out, "open(&(0x85000000)='/tmp/a', 0x0, 0x0)")
	require.Contains(t, errOut, "panicked at kernel/kernel/src/vfs/syscalls.rs:42:5:")

	// crush rejects unedited placeholders
	placeholderCfg := filepath.Join(reproDir, "repro.cfg")
	rawTpl, err := os.ReadFile(filepath.Join(ws, "config", "blueos", "repro.cfg"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(placeholderCfg, rawTpl, 0o644))
	_, _, err = runCLI("-dry-run", "crush", "blueos", "-config", placeholderCfg, syzProg)
	require.Error(t, err)
	require.Equal(t, proc.ExitUsage, proc.ExitCode(err))
	require.Contains(t, err.Error(), "unreplaced placeholder")

	// crush succeeds in dry-run with resolved paths (HostFuzzer only requires syz-execprog, not syz-executor)
	resolvedCfg := filepath.Join(reproDir, "resolved.cfg")
	edited := strings.NewReplacer(
		"__WORKDIR__", filepath.Join(reproDir, "crush-work"),
		"__KERNEL__", kdir,
		"__IMAGE__", imgDir,
		"__SYZKALLER__", syzDir,
	).Replace(string(rawTpl))
	require.NoError(t, os.WriteFile(resolvedCfg, []byte(edited), 0o644))
	out, _, err = runCLI("-dry-run", "crush", "blueos", "-config", resolvedCfg, "-infinite=false", syzProg)
	require.NoError(t, err)
	require.Contains(t, out, "syz-crush")
	require.Contains(t, out, "-infinite=false")

	// doctor blueos -json
	out, _, err = runCLI("doctor", "blueos", "-json")
	require.NoError(t, err)
	var checks []platform.DoctorCheck
	require.NoError(t, json.Unmarshal([]byte(out), &checks))
	require.NotEmpty(t, checks)

	// BuildProg2CArgs merges header + CLI options cleanly.
	procs := 2
	hdr := &repro.HeaderOpts{Procs: &procs}
	pArgs := blueos.BuildProg2CArgs(nil, "riscv64", "/tmp/p.syz", &blueos.Prog2COpts{Sandbox: "none"}, hdr, nil)
	require.Contains(t, pArgs, "-os=blueos")
	require.Contains(t, pArgs, "-procs=2")
	require.Contains(t, pArgs, "-sandbox=none")
}
