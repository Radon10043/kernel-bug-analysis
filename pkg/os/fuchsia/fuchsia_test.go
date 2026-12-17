package fuchsia_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Radon10043/kia/pkg/cli"
	"github.com/Radon10043/kia/pkg/os/fuchsia"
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
	require.NoError(t, os.MkdirAll(filepath.Join(ws, "config", "fuchsia"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "config", "fuchsia", "fuchsia.toml"), []byte(`
product = "core"
board = "x64"
compilation_mode = "balanced"
rbe_mode = "off"
include_clippy = false
variants = []
with = ["//bundles/tools"]
with_base = []
gn_args = []

[artifacts]
fxfs_size = "2G"
decompress_dwarf = true
embed_syz_executor = false
`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "config", "fuchsia", "repro.cfg"), []byte(`{
  "target": "fuchsia/amd64",
  "workdir": "__WORKDIR__",
  "syzkaller": "__SYZKALLER__",
  "vm": {
    "kernel": "__KERNEL__",
    "initrd": "__INITRD__"
  }
}`), 0o644))
	return ws
}

func writeFakeFuchsiaTree(t *testing.T, dir string) {
	t.Helper()
	hostTag := fuchsia.HostPrebuiltTag()
	hostOut := fuchsia.HostOutSubdir()

	outDir := filepath.Join(dir, "out", "x64")
	sysADir := filepath.Join(outDir, "obj", "products", "core", "product_bundle.x64", "product_bundle", "system_a")
	kDir := filepath.Join(outDir, "kernel_x64.lk_debug_level_2-kasan-sancov")
	syzStage := filepath.Join(outDir, "syzkaller")
	syzObj := filepath.Join(syzStage, "obj")
	hostBin := filepath.Join(outDir, hostOut)
	clangBin := filepath.Join(dir, "prebuilt", "third_party", "clang", hostTag, "bin")
	sparseBin := filepath.Join(dir, "prebuilt", "third_party", "libsparse", "bin")
	qemuBin := filepath.Join(dir, "prebuilt", "third_party", "qemu", hostTag, "bin")
	sysroot := filepath.Join(outDir, "gen", "zircon", "public", "sysroot")
	sharedDir := filepath.Join(outDir, "x64-novariant-shared")

	for _, d := range []string{
		filepath.Join(dir, "scripts"),
		filepath.Join(dir, "sdk", "lib", "fdio", "include"),
		filepath.Join(dir, "zircon", "system", "public"),
		sysADir,
		kDir,
		syzObj,
		hostBin,
		clangBin,
		sparseBin,
		qemuBin,
		filepath.Join(sysroot, "include"),
		filepath.Join(sysroot, "lib"),
		sharedDir,
		filepath.Join(outDir, ".build-id"),
	} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}

	require.NoError(t, os.WriteFile(filepath.Join(dir, "scripts", "fx"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(kDir, "vmzircon.with-tests"), []byte{0x7f, 'E', 'L', 'F', 0x02}, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(syzObj, "zircon.elf"), []byte{0x7f, 'E', 'L', 'F', 0x02}, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(sysADir, "linux-x86-boot-shim.bin"), []byte("fake-shim"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(sysADir, "fuchsia.zbi"), []byte("fake-zbi"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(sysADir, "fxfs.sparse.blk"), []byte("fake-sparse"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(syzStage, "kernel"), []byte("fake-shim"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(syzStage, "fuchsia-ssh.zbi"), []byte("fake-ssh-zbi"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(syzStage, "fxfs.blk"), []byte("fake-fxfs"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(syzStage, "fuchsia.priv"), []byte("fake-priv-key"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(syzStage, "fuchsia.pub"), []byte("ssh-ed25519 AAAA fake"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(sharedDir, "libfdio.so"), []byte{0x7f, 'E', 'L', 'F', 0x02}, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(outDir, "syz-executor"), []byte{0x7f, 'E', 'L', 'F', 0x02}, 0o755))

	for _, tool := range []string{
		filepath.Join(hostBin, "zbi"),
		filepath.Join(hostBin, "symbolizer"),
		filepath.Join(hostBin, "ffx"),
		filepath.Join(clangBin, "clang"),
		filepath.Join(clangBin, "clang++"),
		filepath.Join(clangBin, "llvm-objcopy"),
		filepath.Join(sparseBin, "simg2img"),
		filepath.Join(qemuBin, "qemu-system-x86_64"),
	} {
		require.NoError(t, os.WriteFile(tool, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	}
}

func writeFakeSyzDir(t *testing.T, dir string, withBinaries bool) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Makefile"), []byte("all:\n"), 0o644))
	if withBinaries {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "bin", "fuchsia_amd64"), 0o755))
		for _, p := range []string{
			filepath.Join(dir, "bin", "syz-symbolize"),
			filepath.Join(dir, "bin", "syz-prog2c"),
			filepath.Join(dir, "bin", "syz-crush"),
			filepath.Join(dir, "bin", "fuchsia_amd64", "syz-execprog"),
		} {
			require.NoError(t, os.WriteFile(p, []byte{0x7f, 'E', 'L', 'F', 0x02}, 0o755))
		}
	}
}

func TestPlatformMetadataAndZeroShorthands(t *testing.T) {
	tgt, ok := platform.Get("fuchsia")
	require.True(t, ok)
	require.Equal(t, "fuchsia", tgt.Name())
	require.Equal(t, platform.Ports{SSH: 38241, QMP: 38242, Monitor: 38243}, tgt.DefaultPorts())

	wsRoot := setupFakeWorkspace(t)
	paths := tgt.DefaultPaths(workspace.Workspace{Root: wsRoot})
	require.Equal(t, filepath.Join(wsRoot, ".workdir", "kernel", "fuchsia"), paths.KernelDir)
	require.Equal(t, filepath.Join(wsRoot, "config", "fuchsia", "fuchsia.toml"), paths.ConfigFile)
	require.Equal(t, filepath.Join(wsRoot, ".workdir", "image", "fuchsia", "fxfs.blk"), paths.ImagePath)
	require.Equal(t, filepath.Join(wsRoot, ".workdir", "image", "fuchsia", "fuchsia.priv"), paths.SSHKey)

	root := cli.NewRootCommand(&platform.Runtime{})
	expectedVerbs := []string{"build", "create-image", "qemu", "exec", "symbolize", "prog2c", "extract", "crush"}
	for _, verb := range expectedVerbs {
		foundVerb := false
		for _, c := range root.Commands() {
			if c.Name() == verb {
				foundVerb = true
				foundFuchsia := false
				for _, sub := range c.Commands() {
					if sub.Name() == "fuchsia" {
						foundFuchsia = true
						break
					}
				}
				require.True(t, foundFuchsia, "expected subcommand %q under %q", "fuchsia", verb)
			}
		}
		require.True(t, foundVerb, "missing action command %q", verb)
	}

	cli.VisitAllFlags(root, func(c *cobra.Command, f *pflag.Flag) {
		if strings.Contains(c.CommandPath(), "fuchsia") {
			require.Empty(t, f.Shorthand, "command %q flag -%s must not define a shorthand", c.CommandPath(), f.Name)
		}
	})
}

func TestNormalizeArch(t *testing.T) {
	ai, err := fuchsia.NormalizeArch("amd64")
	require.NoError(t, err)
	require.Equal(t, "x64", ai.Board)
	require.Equal(t, "x86_64", ai.QEMU)
	require.Equal(t, "amd64", ai.Syz)
	require.Equal(t, "x86_64-unknown-fuchsia", ai.ClangTarget)

	ai, err = fuchsia.NormalizeArch("aarch64")
	require.NoError(t, err)
	require.Equal(t, "arm64", ai.Board)
	require.Equal(t, "aarch64", ai.QEMU)
	require.Equal(t, "arm64", ai.Syz)

	ai, err = fuchsia.NormalizeArch("riscv64")
	require.NoError(t, err)
	require.Equal(t, "riscv64", ai.Board)
	require.Equal(t, "riscv64", ai.QEMU)
	require.Equal(t, "riscv64", ai.Syz)

	_, err = fuchsia.NormalizeArch("mips64")
	require.Error(t, err)
	require.Equal(t, proc.ExitUsage, proc.ExitCode(err))
}

func TestParseBuildConfigValidation(t *testing.T) {
	tmp := t.TempDir()
	good := filepath.Join(tmp, "good.toml")
	require.NoError(t, os.WriteFile(good, []byte(`
product = "core"
board = "amd64"
compilation_mode = "release"
variants = ["kasan"]
with = ["//bundles/tools", "//src/testing/fuzzing/syzkaller"]
gn_args = ["enable_lock_dep=true"]

[artifacts]
fxfs_size = "3G"
decompress_dwarf = true
embed_syz_executor = true
`), 0o644))

	cfg, err := fuchsia.ParseBuildConfig(good)
	require.NoError(t, err)
	require.Equal(t, "core", cfg.Product)
	require.Equal(t, "x64", cfg.Board)
	require.Equal(t, "release", cfg.CompilationMode)
	require.Equal(t, []string{"kasan"}, cfg.Variants)
	require.Equal(t, "3G", cfg.FxfsSize)
	require.True(t, cfg.EmbedSyzExecutor)

	setArgs := fuchsia.BuildFxSetArgs("out/x64", cfg)
	require.Contains(t, setArgs, "core.x64")
	require.Contains(t, setArgs, "--variant=kasan")
	require.Contains(t, setArgs, "//src/testing/fuzzing/syzkaller")
	require.Contains(t, setArgs, "enable_lock_dep=true")

	badKey := filepath.Join(tmp, "bad.toml")
	require.NoError(t, os.WriteFile(badKey, []byte(`unknown_field = true`), 0o644))
	_, err = fuchsia.ParseBuildConfig(badKey)
	require.Error(t, err)

	badMode := filepath.Join(tmp, "badmode.toml")
	require.NoError(t, os.WriteFile(badMode, []byte(`compilation_mode = "fast"`), 0o644))
	_, err = fuchsia.ParseBuildConfig(badMode)
	require.Error(t, err)
}

func TestArtifactResolversAcrossFuchsiaGenerations(t *testing.T) {
	// Generation 1: mainline lk_debug_level_2 + product_bundle
	out1 := t.TempDir()
	k2 := filepath.Join(out1, "kernel_x64.lk_debug_level_2-kasan-sancov", "vmzircon.with-tests")
	require.NoError(t, os.MkdirAll(filepath.Dir(k2), 0o755))
	require.NoError(t, os.WriteFile(k2, []byte("elf"), 0o644))
	require.Equal(t, k2, fuchsia.ResolveKernelELF(out1, "x64", false))

	// Generation 2: f28/f27 physzircon + legacy multiboot.bin + fvm.blk
	out2 := t.TempDir()
	phys := filepath.Join(out2, "kernel_x64-kasan", "physzircon")
	fvm := filepath.Join(out2, "obj", "build", "images", "fuchsia", "fuchsia", "fvm.blk")
	mb := filepath.Join(out2, "multiboot.bin")
	require.NoError(t, os.MkdirAll(filepath.Dir(phys), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(fvm), 0o755))
	require.NoError(t, os.WriteFile(phys, []byte("elf"), 0o644))
	require.NoError(t, os.WriteFile(fvm, []byte("fvm"), 0o644))
	require.NoError(t, os.WriteFile(mb, []byte("mb"), 0o644))

	require.Equal(t, phys, fuchsia.ResolveKernelELF(out2, "x64", false))
	require.Equal(t, mb, fuchsia.ResolveBootKernel(out2, "x64", false))
	gotBlk, kind := fuchsia.ResolveRawBlockImage(out2, "x64")
	require.Equal(t, fvm, gotBlk)
	require.Equal(t, "fvm", kind)
}

func TestBuildQEMUArgsArchitectures(t *testing.T) {
	x64Info, err := fuchsia.NormalizeArch("x64")
	require.NoError(t, err)
	args, err := fuchsia.BuildQEMUArgs(&fuchsia.QEMUOpts{
		CommonQEMUOpts: platform.CommonQEMUOpts{
			SSHPort:     38241,
			QMPPort:     38242,
			MonitorPort: 38243,
			MemMB:       2048,
			SMP:         2,
		},
		GDB:           true,
		Freeze:        true,
		NoHaltOnPanic: true,
		Cmdline:       []string{"kernel.oom.behavior=jobkill"},
	}, fuchsia.ResolvedQEMU{
		ArchInfo:    x64Info,
		KernelImage: "/f/kernel",
		InitrdPath:  "/f/fuchsia-ssh.zbi",
		RootImage:   "/f/fxfs.blk",
		RootFormat:  "raw",
		EnableKVM:   true,
	}, []string{"-d", "guest_errors"})
	require.NoError(t, err)
	require.Contains(t, args, "-machine")
	require.Contains(t, args, "q35")
	require.Contains(t, args, "-enable-kvm")
	require.Contains(t, args, "virtio-net-pci,netdev=net0")
	require.Contains(t, args, "user,id=net0,restrict=off,hostfwd=tcp:127.0.0.1:38241-:22")
	require.Contains(t, args, "virtio-blk-pci,drive=hd0")
	require.Contains(t, args, "if=none,format=raw,id=hd0,file=/f/fxfs.blk")
	require.Contains(t, args, "-snapshot")
	require.Contains(t, args, "-initrd")
	require.Contains(t, args, "/f/fuchsia-ssh.zbi")
	require.Contains(t, args, "tcp:127.0.0.1:1234")
	require.Contains(t, args, "-S")
	appendIdx := -1
	for i, a := range args {
		if a == "-append" {
			appendIdx = i + 1
			break
		}
	}
	require.Greater(t, appendIdx, 0)
	require.Contains(t, args[appendIdx], "kernel.serial=legacy")
	require.Contains(t, args[appendIdx], "kernel.halt-on-panic=false")
	require.Contains(t, args[appendIdx], "kernel.oom.behavior=jobkill")

	armInfo, err := fuchsia.NormalizeArch("arm64")
	require.NoError(t, err)
	armArgs, err := fuchsia.BuildQEMUArgs(&fuchsia.QEMUOpts{
		CommonQEMUOpts: platform.CommonQEMUOpts{
			SSHPort:    38241,
			MemMB:      4096,
			SMP:        4,
			NoSnapshot: true,
		},
		Restrict: true,
	}, fuchsia.ResolvedQEMU{
		ArchInfo:    armInfo,
		KernelImage: "/f/qemu-boot-shim.bin",
		InitrdPath:  "/f/fuchsia-ssh.zbi",
		RootImage:   "/f/fxfs.blk",
		RootFormat:  "raw",
		EnableKVM:   false,
	}, nil)
	require.NoError(t, err)
	require.Contains(t, armArgs, "virt,virtualization=on,gic-version=3")
	require.Contains(t, armArgs, "cortex-a57")
	require.Contains(t, armArgs, "user,id=net0,restrict=on,hostfwd=tcp:127.0.0.1:38241-:22")
	require.NotContains(t, armArgs, "-snapshot")
}

func TestBuildExecprogFlagsHostFuzzer(t *testing.T) {
	x64Info, err := fuchsia.NormalizeArch("x64")
	require.NoError(t, err)
	procs := 2
	repeat := 0
	threaded := true
	hdr := &repro.HeaderOpts{Procs: &procs, Repeat: &repeat, Threaded: &threaded}
	opts := &fuchsia.ExecOpts{
		CommonExecOpts: platform.CommonExecOpts{
			Host:    "127.0.0.1",
			SSHPort: 38241,
		},
		User:  "root",
		Procs: 4,
	}
	flags := fuchsia.BuildExecprogFlags(x64Info, opts, hdr, "/k/fuchsia.priv", "syz-executor", false, false, []string{"-collide=false"})
	require.Contains(t, flags, "-os=fuchsia")
	require.Contains(t, flags, "-arch=amd64")
	require.Contains(t, flags, "-procs=2")
	require.Contains(t, flags, "-repeat=0")
	require.Contains(t, flags, "-threaded=true")
	require.Contains(t, flags, "-collide=false")
	hasExec := false
	for _, f := range flags {
		if strings.HasPrefix(f, "-executor=ssh -p 38241 -i /k/fuchsia.priv") && strings.HasSuffix(f, " root@127.0.0.1 syz-executor") {
			hasExec = true
		}
	}
	require.True(t, hasExec, "expected SSH-wrapped -executor flag, got %v", flags)
}

func TestDryRunCLISubcommandsAndExtractAndDoctor(t *testing.T) {
	ws := setupFakeWorkspace(t)
	kdir := filepath.Join(ws, ".workdir", "kernel", "fuchsia")
	syzDir := filepath.Join(ws, ".workdir", "syzkaller")
	reproDir := filepath.Join(ws, ".workdir", "repro")
	writeFakeFuchsiaTree(t, kdir)
	writeFakeSyzDir(t, syzDir, true)
	require.NoError(t, os.MkdirAll(reproDir, 0o755))

	reproC := filepath.Join(reproDir, "repro.c")
	reproSyz := filepath.Join(reproDir, "repro.syz")
	reproBin := filepath.Join(reproDir, "repro.elf")
	kernLog := filepath.Join(reproDir, "kernel.log")
	require.NoError(t, os.WriteFile(reproC, []byte("#include <zircon/syscalls.h>\nint main(void) { return 0; }\n"), 0o644))
	require.NoError(t, os.WriteFile(reproSyz, []byte("# {\"procs\":2,\"repeat\":true,\"threaded\":true}\nzx_vmo_create(0x1000, 0x0, &(0x7f0000000000))\n"), 0o644))
	require.NoError(t, os.WriteFile(reproBin, []byte{0x7f, 'E', 'L', 'F', 0x02}, 0o755))
	require.NoError(t, os.WriteFile(kernLog, []byte("executing program 0 (id=7):\nzx_vmo_create(0x1000, 0x0, &(0x7f0000000000))\n[12.345] 01234:05678> ZIRCON KERNEL PANIC\n[12.346] 01234:05678> ASSERT FAILED at (../../zircon/kernel/vm/vm_object_paged.cc:123): foo\n"), 0o644))

	crushCfg := filepath.Join(reproDir, "fuchsia.cfg")
	require.NoError(t, os.WriteFile(crushCfg, []byte(`{
  "target": "fuchsia/amd64",
  "workdir": "`+filepath.Join(reproDir, "crush-work")+`",
  "kernel_obj": "`+filepath.Join(kdir, "out", "x64", "syzkaller", "obj")+`",
  "kernel_src": "`+kdir+`",
  "image": "`+filepath.Join(kdir, "out", "x64", "syzkaller", "fxfs.blk")+`",
  "sshkey": "`+filepath.Join(kdir, "out", "x64", "syzkaller", "fuchsia.priv")+`",
  "syzkaller": "`+syzDir+`",
  "type": "qemu",
  "vm": {
    "count": 1,
    "cpu": 2,
    "mem": 2048,
    "kernel": "`+filepath.Join(kdir, "out", "x64", "syzkaller", "kernel")+`",
    "initrd": "`+filepath.Join(kdir, "out", "x64", "syzkaller", "fuchsia-ssh.zbi")+`"
  }
}`), 0o644))

	cases := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "build",
			args: []string{"-workspace", ws, "-dry-run", "build", "fuchsia", "-jobs", "8"},
			want: "core.x64",
		},
		{
			name: "create-image",
			args: []string{"-workspace", ws, "-dry-run", "create-image", "fuchsia", "-embed-syz-executor"},
			want: "data/ssh/authorized_keys=",
		},
		{
			name: "qemu",
			args: []string{"-workspace", ws, "-dry-run", "qemu", "fuchsia", "-no-halt-on-panic"},
			want: "kernel.halt-on-panic=false",
		},
		{
			name: "exec-c",
			args: []string{"-workspace", ws, "-dry-run", "exec", "fuchsia", reproC},
			want: "--target=x86_64-unknown-fuchsia",
		},
		{
			name: "exec-binary",
			args: []string{"-workspace", ws, "-dry-run", "exec", "fuchsia", reproBin},
			want: "/tmp/repro.out",
		},
		{
			name: "exec-syz",
			args: []string{"-workspace", ws, "-dry-run", "exec", "fuchsia", reproSyz},
			want: "-os=fuchsia",
		},
		{
			name: "symbolize-syz",
			args: []string{"-workspace", ws, "-dry-run", "symbolize", "fuchsia", "-log", kernLog},
			want: "-os=fuchsia",
		},
		{
			name: "symbolize-native",
			args: []string{"-workspace", ws, "-dry-run", "symbolize", "fuchsia", "-fuchsia-symbolizer", "-log", kernLog},
			want: "--build-id-dir=",
		},
		{
			name: "prog2c",
			args: []string{"-workspace", ws, "-dry-run", "prog2c", "fuchsia", reproSyz},
			want: "-os=fuchsia",
		},
		{
			name: "crush",
			args: []string{"-workspace", ws, "-dry-run", "crush", "fuchsia", "-config", crushCfg, reproSyz},
			want: "syz-crush",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			err := cli.Execute(context.Background(), tc.args, &out, &errBuf)
			require.NoError(t, err, "stderr: %s", errBuf.String())
			require.Contains(t, out.String(), tc.want)
		})
	}

	// Real extract test (non-dry-run).
	var out, errBuf bytes.Buffer
	err := cli.Execute(context.Background(), []string{"-workspace", ws, "extract", "fuchsia", "-with-header", kernLog}, &out, &errBuf)
	require.NoError(t, err)
	require.Contains(t, out.String(), "zx_vmo_create(")
	require.Contains(t, errBuf.String(), "ZIRCON KERNEL PANIC")

	// Doctor JSON check.
	out.Reset()
	errBuf.Reset()
	err = cli.Execute(context.Background(), []string{"-workspace", ws, "doctor", "-json", "fuchsia"}, &out, &errBuf)
	require.NoError(t, err)
	var checks []platform.DoctorCheck
	require.NoError(t, json.Unmarshal(out.Bytes(), &checks))
	require.NotEmpty(t, checks)
}
