package blueos

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/workspace"
	"github.com/spf13/cobra"
)

const defaultSysroot = "/opt/sysroot"

func init() {
	platform.Register(&Platform{})
}

// Platform implements platform.Platform and platform.SyzTargetBuilder for BlueOS.
type Platform struct{}

// Name returns the CLI target OS identifier.
func (t *Platform) Name() string { return "blueos" }

// DefaultPorts returns zero ports because BlueOS runs without guest SSH (using
// serial console / semihosting / SLiRP guestfwd RPC).
func (t *Platform) DefaultPorts() platform.Ports {
	return platform.Ports{}
}

// DefaultPaths resolves default BlueOS kernel, config, FAT16 disk image, repro,
// and syzkaller paths under ws.DataRoot().
func (t *Platform) DefaultPaths(ws workspace.Workspace) platform.Paths {
	return platform.Paths{
		KernelDir:    ws.KernelDir("blueos"),
		ConfigFile:   ws.ConfigDir("blueos", "blueos.toml"),
		ImagePath:    ws.ImageDir("blueos", "blueos.img"),
		ReproDir:     ws.ReproDir(),
		SyzkallerDir: ws.SyzkallerDir(),
	}
}

// ArchInfo holds normalized BlueOS architecture identifiers across GN boards,
// Rust target triples, QEMU binaries, syzkaller, and cross compilers.
type ArchInfo struct {
	Canonical    string // riscv64, aarch64, riscv32, arm
	Syz          string // riscv64, arm64, riscv32, arm
	QEMU         string // riscv64, aarch64, riscv32, arm
	DefaultBoard string // qemu_riscv64, qemu_virt64_aarch64, qemu_riscv32, qemu_mps2_an385
	RustTarget   string // riscv64-vivo-blueos, aarch64-vivo-blueos-newlib, ...
	CrossPrefix  string // riscv64-linux-musl-, aarch64-none-elf-, ...
}

// NormalizeArch converts riscv64/riscv, aarch64/arm64, riscv32, or arm/thumbv7m
// into canonical BlueOS architecture identifiers.
func NormalizeArch(raw string) (ArchInfo, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "riscv64", "riscv":
		return ArchInfo{
			Canonical:    "riscv64",
			Syz:          "riscv64",
			QEMU:         "riscv64",
			DefaultBoard: "qemu_riscv64",
			RustTarget:   "riscv64-vivo-blueos",
			CrossPrefix:  "riscv64-linux-musl-",
		}, nil
	case "aarch64", "arm64":
		return ArchInfo{
			Canonical:    "aarch64",
			Syz:          "arm64",
			QEMU:         "aarch64",
			DefaultBoard: "qemu_virt64_aarch64",
			RustTarget:   "aarch64-vivo-blueos-newlib",
			CrossPrefix:  "aarch64-none-elf-",
		}, nil
	case "riscv32":
		return ArchInfo{
			Canonical:    "riscv32",
			Syz:          "riscv32",
			QEMU:         "riscv32",
			DefaultBoard: "qemu_riscv32",
			RustTarget:   "riscv32imc-vivo-blueos",
			CrossPrefix:  "riscv32-linux-musl-",
		}, nil
	case "arm", "thumbv7m", "thumbv8m", "cortex-m":
		return ArchInfo{
			Canonical:    "arm",
			Syz:          "arm",
			QEMU:         "arm",
			DefaultBoard: "qemu_mps2_an385",
			RustTarget:   "thumbv7m-vivo-blueos-newlibeabi",
			CrossPrefix:  "arm-none-eabi-",
		}, nil
	default:
		return ArchInfo{}, proc.UsageError("unsupported BlueOS architecture %q (expected riscv64, aarch64/arm64, riscv32, or arm)", raw)
	}
}

// BoardToArch maps a known BlueOS board name to its architecture metadata.
func BoardToArch(board string) (ArchInfo, bool) {
	switch strings.TrimSpace(board) {
	case "qemu_riscv64":
		ai, _ := NormalizeArch("riscv64")
		return ai, true
	case "qemu_virt64_aarch64", "rk3568":
		ai, _ := NormalizeArch("aarch64")
		return ai, true
	case "qemu_riscv32", "seeed_xiao_esp32c3", "esp32c6_devkitc_1", "gd32vw553_eval":
		ai, _ := NormalizeArch("riscv32")
		return ai, true
	case "qemu_mps2_an385", "qemu_mps3_an547", "newlib_mps3_an547", "gd32e507_eval", "raspberry_pico2_cortexm":
		ai, _ := NormalizeArch("arm")
		return ai, true
	default:
		return ArchInfo{}, false
	}
}

// ResolveSysroot returns the effective BlueOS custom toolchain sysroot directory.
func ResolveSysroot(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if env := strings.TrimSpace(os.Getenv("BLUEOS_SYSROOT")); env != "" {
		return env
	}
	return defaultSysroot
}

// BuildToolchainPATH prepends BlueOS sysroot tool directories and optional
// musl-cross / source .envrc paths onto basePath without duplicating entries.
func BuildToolchainPATH(basePath, sysroot, srcDir, arch, muslCrossDir string) string {
	var prepend []string
	if sysroot != "" {
		for _, sub := range []string{
			filepath.Join(sysroot, "usr", "local", "lib", "rustlib", "x86_64-unknown-linux-gnu", "bin"),
			filepath.Join(sysroot, "usr", "local", "bin"),
		} {
			if isDir(sub) {
				prepend = append(prepend, sub)
			}
		}
	}
	if srcDir != "" {
		if raw, err := os.ReadFile(filepath.Join(srcDir, ".envrc")); err == nil {
			for _, ln := range strings.Split(string(raw), "\n") {
				s := strings.TrimSpace(ln)
				s = strings.Trim(s, `"'`)
				if strings.HasPrefix(s, "/") && isDir(s) {
					prepend = append(prepend, s)
				}
			}
		}
		if hostTools := filepath.Join(srcDir, "out", "host-tools", "bin"); isDir(hostTools) {
			prepend = append(prepend, hostTools)
		}
	}
	if arch != "" {
		for _, rootDir := range []string{muslCrossDir, "/opt/musl-cross"} {
			if rootDir == "" {
				continue
			}
			cand := filepath.Join(rootDir, arch+"-linux-musl-cross", "bin")
			if isDir(cand) {
				prepend = append(prepend, cand)
			}
		}
	}

	seen := map[string]bool{}
	var parts []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		parts = append(parts, p)
	}
	for _, p := range prepend {
		add(p)
	}
	for _, p := range strings.Split(basePath, string(os.PathListSeparator)) {
		add(p)
	}
	return strings.Join(parts, string(os.PathListSeparator))
}

// BuildSyzTarget lazily builds host-side BlueOS syz-execprog
// (`bin/blueos_<arch>/syz-execprog`). BlueOS uses HostFuzzer=true in syzkaller:
// syz-execprog runs on the Linux host while syz-executor is linked in-kernel
// into kernel.all (apps/syz_runner).
func (t *Platform) BuildSyzTarget(ctx context.Context, r *proc.Runner, syzDir, syzArch string, jobs int) error {
	if syzArch == "" {
		syzArch = "riscv64"
	}
	if jobs <= 0 {
		jobs = 8
	}
	return r.Run(ctx, proc.CmdSpec{
		Name: "make",
		Args: []string{
			"-C", syzDir,
			"TARGETOS=blueos",
			"TARGETARCH=" + syzArch,
			"generate", "execprog",
			fmt.Sprintf("-j%d", jobs),
		},
	})
}

// DoctorChecks reports BlueOS host toolchain and workspace asset health.
func (t *Platform) DoctorChecks(ws workspace.Workspace) []platform.DoctorCheck {
	paths := t.DefaultPaths(ws)
	sysroot := ResolveSysroot("")
	pathEnv := BuildToolchainPATH(os.Getenv("PATH"), sysroot, paths.KernelDir, "riscv64", "/opt/musl-cross")
	checks := []platform.DoctorCheck{}

	checkInPath := func(name, bin, hint string) {
		if p := lookPathIn(bin, pathEnv); p != "" {
			checks = append(checks, platform.DoctorCheck{
				Scope:  "blueos",
				Name:   name,
				Status: platform.DoctorOK,
				Detail: p,
			})
			return
		}
		checks = append(checks, platform.DoctorCheck{
			Scope:  "blueos",
			Name:   name,
			Status: platform.DoctorWarn,
			Detail: fmt.Sprintf("%s not found in PATH or %s", bin, sysroot),
			Hint:   hint,
		})
	}

	checkInPath("qemu", "qemu-system-riscv64", "install qemu-system-misc to boot riscv64 BlueOS")
	checkInPath("gn", "gn", "install GN (generate-ninja) or set BLUEOS_SYSROOT")
	checkInPath("ninja", "ninja", "install ninja-build to compile BlueOS")

	if rustcPath := lookPathIn("rustc", pathEnv); rustcPath != "" {
		cmd := exec.Command("env", "-u", "RUSTUP_TOOLCHAIN", "-u", "RUSTFLAGS", "-u", "RUSTC_BOOTSTRAP", rustcPath, "--print", "target-list")
		cmd.Env = append(os.Environ(), "PATH="+pathEnv)
		if out, err := cmd.Output(); err == nil && hasLine(string(out), "riscv64-vivo-blueos") {
			checks = append(checks, platform.DoctorCheck{
				Scope:  "blueos",
				Name:   "rustc-blueos",
				Status: platform.DoctorOK,
				Detail: fmt.Sprintf("%s (supports riscv64-vivo-blueos)", rustcPath),
			})
		} else {
			checks = append(checks, platform.DoctorCheck{
				Scope:  "blueos",
				Name:   "rustc-blueos",
				Status: platform.DoctorWarn,
				Detail: fmt.Sprintf("%s lacks riscv64-vivo-blueos target", rustcPath),
				Hint:   "install BlueOS Rust toolchain under " + sysroot + " or use ghcr.io/vivoblueos/kernel:latest",
			})
		}
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "blueos",
			Name:   "rustc-blueos",
			Status: platform.DoctorWarn,
			Detail: "rustc not found in PATH or " + sysroot,
			Hint:   "install BlueOS custom Rust toolchain under " + sysroot,
		})
	}

	checkInPath("riscv64-musl-g++", "riscv64-linux-musl-g++", "install riscv64-linux-musl-cross to build in-kernel libblueos_executor.a")

	if mkfs := findFirstExecutableIn(pathEnv, "mkfs.vfat", "/usr/sbin/mkfs.vfat", "/sbin/mkfs.vfat", "mkfs.fat", "/usr/sbin/mkfs.fat", "/sbin/mkfs.fat"); mkfs != "" {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "blueos",
			Name:   "mkfs.vfat",
			Status: platform.DoctorOK,
			Detail: mkfs,
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "blueos",
			Name:   "mkfs.vfat",
			Status: platform.DoctorWarn,
			Detail: "mkfs.vfat / mkfs.fat not found",
			Hint:   "install dosfstools for 'kia create-image blueos'",
		})
	}

	if mmd := lookPathIn("mmd", pathEnv); mmd != "" && lookPathIn("mcopy", pathEnv) != "" {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "blueos",
			Name:   "mtools",
			Status: platform.DoctorOK,
			Detail: mmd,
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "blueos",
			Name:   "mtools",
			Status: platform.DoctorWarn,
			Detail: "mmd/mcopy not found in PATH",
			Hint:   "install mtools to seed FAT16 blueos.img",
		})
	}

	if addrTool := findSymbolizerTool(pathEnv); addrTool != "" {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "blueos",
			Name:   "addr2line",
			Status: platform.DoctorOK,
			Detail: addrTool,
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "blueos",
			Name:   "addr2line",
			Status: platform.DoctorWarn,
			Detail: "neither llvm-addr2line nor addr2line found in PATH",
		})
	}

	if isRegularFile(paths.ConfigFile) {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "blueos",
			Name:   "kernel-config",
			Status: platform.DoctorOK,
			Detail: paths.ConfigFile,
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "blueos",
			Name:   "kernel-config",
			Status: platform.DoctorWarn,
			Detail: fmt.Sprintf("missing %s", paths.ConfigFile),
		})
	}

	if isBlueOSSourceTree(paths.KernelDir) {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "blueos",
			Name:   "kernel-src",
			Status: platform.DoctorOK,
			Detail: paths.KernelDir,
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "blueos",
			Name:   "kernel-src",
			Status: platform.DoctorWarn,
			Detail: fmt.Sprintf("missing %s/BUILD.gn or kernel/kernel", paths.KernelDir),
			Hint:   "clone https://github.com/vivoblueos/kernel into " + paths.KernelDir + " or pass -sourcedir",
		})
	}

	kernelELF := filepath.Join(paths.KernelDir, "kernel.all")
	if isRegularFile(kernelELF) {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "blueos",
			Name:   "kernel-elf",
			Status: platform.DoctorOK,
			Detail: kernelELF,
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "blueos",
			Name:   "kernel-elf",
			Status: platform.DoctorWarn,
			Detail: fmt.Sprintf("missing %s", kernelELF),
			Hint:   "build BlueOS with 'kia build blueos'",
		})
	}

	if isRegularFile(paths.ImagePath) {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "blueos",
			Name:   "disk-image",
			Status: platform.DoctorOK,
			Detail: paths.ImagePath,
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "blueos",
			Name:   "disk-image",
			Status: platform.DoctorWarn,
			Detail: fmt.Sprintf("missing %s", paths.ImagePath),
			Hint:   "create FAT16 disk image with 'kia create-image blueos'",
		})
	}

	if isRegularFile(filepath.Join(paths.SyzkallerDir, "Makefile")) {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "blueos",
			Name:   "syzkaller",
			Status: platform.DoctorOK,
			Detail: paths.SyzkallerDir,
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "blueos",
			Name:   "syzkaller",
			Status: platform.DoctorWarn,
			Detail: fmt.Sprintf("missing %s/Makefile", paths.SyzkallerDir),
			Hint:   "clone BlueOS-enabled syzkaller into " + paths.SyzkallerDir + " or pass -syzkaller",
		})
	}

	return checks
}

// RegisterCommands attaches all BlueOS subcommands to the shared action verbs.
func (t *Platform) RegisterCommands(rt *platform.Runtime, actions *platform.ActionCommands) {
	if actions.Build != nil {
		actions.Build.AddCommand(t.newBuildCommand(rt))
	}
	if actions.CreateImage != nil {
		actions.CreateImage.AddCommand(t.newCreateImageCommand(rt))
	}
	if actions.QEMU != nil {
		actions.QEMU.AddCommand(t.newQEMUCommand(rt))
	}
	if actions.Exec != nil {
		actions.Exec.AddCommand(t.newExecCommand(rt))
	}
	if actions.Symbolize != nil {
		actions.Symbolize.AddCommand(t.newSymbolizeCommand(rt))
	}
	if actions.Prog2C != nil {
		actions.Prog2C.AddCommand(t.newProg2CCommand(rt))
	}
	if actions.Extract != nil {
		actions.Extract.AddCommand(t.newExtractCommand(rt))
	}
	if actions.Crush != nil {
		actions.Crush.AddCommand(t.newCrushCommand(rt))
	}
	if actions.InternalRunner != nil {
		actions.InternalRunner.AddCommand(t.newInternalRunnerCommand(rt))
	}
}

func isBlueOSSourceTree(dir string) bool {
	if dir == "" {
		return false
	}
	if _, err := os.Stat(filepath.Join(dir, "BUILD.gn")); err != nil {
		return false
	}
	return isDir(filepath.Join(dir, "kernel", "kernel"))
}

func lookPathIn(bin, pathEnv string) string {
	if bin == "" {
		return ""
	}
	if strings.ContainsRune(bin, os.PathSeparator) {
		if isExecutableFile(bin) {
			return bin
		}
		return ""
	}
	for _, dir := range strings.Split(pathEnv, string(os.PathListSeparator)) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, bin)
		if isExecutableFile(cand) {
			return cand
		}
	}
	return ""
}

func findFirstExecutableIn(pathEnv string, cands ...string) string {
	for _, c := range cands {
		if p := lookPathIn(c, pathEnv); p != "" {
			return p
		}
	}
	return ""
}

func findSymbolizerTool(pathEnv string) string {
	return findFirstExecutableIn(pathEnv, "llvm-addr2line", "addr2line")
}

func hasLine(text, want string) bool {
	for _, ln := range strings.Split(text, "\n") {
		if strings.TrimSpace(ln) == want {
			return true
		}
	}
	return false
}

func splitPositionalAndExtra(cmd *cobra.Command, args []string, maxPositional int) (positional, extra []string, err error) {
	dash := cmd.ArgsLenAtDash()
	if dash < 0 {
		positional = args
	} else {
		positional = args[:dash]
		extra = args[dash:]
	}
	if len(positional) > maxPositional {
		return nil, nil, proc.UsageError("expected at most %d positional argument(s) before --, got %d", maxPositional, len(positional))
	}
	return positional, extra, nil
}

func isRegularFile(path string) bool {
	if path == "" {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

func isExecutableFile(path string) bool {
	if path == "" {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && !st.IsDir() && (st.Mode().Perm()&0o111 != 0)
}

func isDir(path string) bool {
	if path == "" {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

func realPathAbs(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved, nil
	}
	return abs, nil
}

func copyFileSimple(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func shellQuoteArg(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
