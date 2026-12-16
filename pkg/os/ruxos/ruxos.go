package ruxos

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
)

func init() {
	platform.Register(&Platform{})
}

// Target implements platform.Platform and platform.SyzTargetBuilder for RuxOS.
type Platform struct{}

// Name returns the CLI target OS identifier.
func (t *Platform) Name() string { return "ruxos" }

// DefaultPorts returns zero ports because RuxOS uses 9p rootfs + SLiRP guestfwd (no SSH).
func (t *Platform) DefaultPorts() platform.Ports {
	return platform.Ports{}
}

// DefaultPaths resolves default RuxOS kernel, config, image dir, repro, and syzkaller paths.
func (t *Platform) DefaultPaths(ws workspace.Workspace) platform.Paths {
	return platform.Paths{
		KernelDir:    ws.KernelDir("ruxos"),
		ConfigFile:   ws.ConfigDir("ruxos", "ruxos.toml"),
		ImagePath:    ws.ImageDir("ruxos"),
		ReproDir:     ws.ReproDir(),
		SyzkallerDir: ws.SyzkallerDir(),
	}
}

// NormalizeArch converts x86_64/amd64, riscv64, or aarch64/arm64 into canonical
// (ruxArch, syzArch).
func NormalizeArch(raw string) (ruxArch, syzArch string, err error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "x86_64", "amd64":
		return "x86_64", "amd64", nil
	case "riscv64":
		return "riscv64", "riscv64", nil
	case "aarch64", "arm64":
		return "aarch64", "arm64", nil
	default:
		return "", "", proc.UsageError("unsupported RuxOS architecture %q (expected x86_64, riscv64, or aarch64)", raw)
	}
}

// DoctorChecks reports RuxOS host toolchain and workspace asset health.
func (t *Platform) DoctorChecks(ws workspace.Workspace) []platform.DoctorCheck {
	paths := t.DefaultPaths(ws)
	checks := []platform.DoctorCheck{}

	checks = append(checks, checkBinary("ruxos", "qemu-system-x86_64", "install qemu-system-x86 to boot x86_64 RuxOS"))
	checks = append(checks, checkBinary("ruxos", "cargo", "install Rust / Cargo toolchain to build RuxOS"))
	checks = append(checks, checkBinary("ruxos", "rust-objcopy", "install cargo-binutils for rust-objcopy"))

	if findMuslCC("x86_64", "") != "" {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "ruxos",
			Name:   "x86_64-linux-musl-gcc",
			Status: platform.DoctorOK,
			Detail: findMuslCC("x86_64", ""),
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "ruxos",
			Name:   "x86_64-linux-musl-gcc",
			Status: platform.DoctorWarn,
			Detail: "not found in PATH or /opt/musl-cross",
			Hint:   "install x86_64-linux-musl-cross toolchain",
		})
	}

	if addrTool := findAddr2line(); addrTool != "" {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "ruxos",
			Name:   "addr2line",
			Status: platform.DoctorOK,
			Detail: addrTool,
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "ruxos",
			Name:   "addr2line",
			Status: platform.DoctorWarn,
			Detail: "neither llvm-addr2line nor addr2line found in PATH",
		})
	}

	if isDir(filepath.Join(paths.KernelDir, "modules", "ruxruntime")) {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "ruxos",
			Name:   "kernel-src",
			Status: platform.DoctorOK,
			Detail: paths.KernelDir,
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "ruxos",
			Name:   "kernel-src",
			Status: platform.DoctorWarn,
			Detail: fmt.Sprintf("missing %s/modules/ruxruntime", paths.KernelDir),
			Hint:   "clone RuxOS or pass -sourcedir",
		})
	}

	if isRegularFile(paths.ConfigFile) {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "ruxos",
			Name:   "kernel-config",
			Status: platform.DoctorOK,
			Detail: paths.ConfigFile,
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "ruxos",
			Name:   "kernel-config",
			Status: platform.DoctorWarn,
			Detail: fmt.Sprintf("missing %s", paths.ConfigFile),
		})
	}

	if isDir(filepath.Join(paths.ImagePath, "rootfs")) {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "ruxos",
			Name:   "rootfs",
			Status: platform.DoctorOK,
			Detail: filepath.Join(paths.ImagePath, "rootfs"),
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "ruxos",
			Name:   "rootfs",
			Status: platform.DoctorWarn,
			Detail: fmt.Sprintf("missing %s/rootfs", paths.ImagePath),
			Hint:   "run 'kia create-image ruxos'",
		})
	}

	return checks
}

// RegisterCommands attaches all RuxOS subcommands to the shared action verbs.
func (t *Platform) RegisterCommands(rt *platform.Runtime, actions *platform.ActionCommands) {
	actions.Build.AddCommand(t.newBuildCommand(rt))
	actions.CreateImage.AddCommand(t.newCreateImageCommand(rt))
	actions.QEMU.AddCommand(t.newQEMUCommand(rt))
	actions.Exec.AddCommand(t.newExecCommand(rt))
	actions.Prog2C.AddCommand(t.newProg2CCommand(rt))
	actions.Extract.AddCommand(t.newExtractCommand(rt))
	actions.Symbolize.AddCommand(t.newSymbolizeCommand(rt))
	actions.Crush.AddCommand(t.newCrushCommand(rt))
	if actions.InternalRunner != nil {
		actions.InternalRunner.AddCommand(t.newInternalRunnerCommand(rt))
	}
}

// BuildSyzTarget builds Linux-ABI syz-execprog and optional RuxOS executor_ruxos target.
func (t *Platform) BuildSyzTarget(ctx context.Context, r *proc.Runner, syzDir, syzArch string, jobs int) error {
	if syzArch == "" {
		syzArch = "amd64"
	}
	if jobs <= 0 {
		jobs = 8
	}
	if err := r.Run(ctx, proc.CmdSpec{
		Name:   "make",
		Args:   []string{"-C", syzDir, "TARGETOS=linux", "TARGETARCH=" + syzArch, "generate", "execprog", "executor", fmt.Sprintf("-j%d", jobs)},
		Stdout: r.Stdout,
		Stderr: r.Stderr,
	}); err != nil {
		return err
	}
	if raw, err := os.ReadFile(filepath.Join(syzDir, "Makefile")); err == nil &&
		strings.Contains(string(raw), "\nexecutor_ruxos:") {
		_ = r.Run(ctx, proc.CmdSpec{
			Name:   "make",
			Args:   []string{"-C", syzDir, "TARGETOS=linux", "TARGETARCH=" + syzArch, "executor_ruxos"},
			Stdout: r.Stdout,
			Stderr: r.Stderr,
		})
	}
	return nil
}

func checkBinary(scope, name, hint string) platform.DoctorCheck {
	if path, err := exec.LookPath(name); err == nil {
		return platform.DoctorCheck{
			Scope:  scope,
			Name:   name,
			Status: platform.DoctorOK,
			Detail: path,
		}
	}
	return platform.DoctorCheck{
		Scope:  scope,
		Name:   name,
		Status: platform.DoctorWarn,
		Detail: "not found in PATH",
		Hint:   hint,
	}
}

func findMuslCC(ruxArch, explicit string) string {
	name := explicit
	if name == "" {
		name = ruxArch + "-linux-musl-gcc"
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	cand := filepath.Join("/opt/musl-cross", ruxArch+"-linux-musl-cross", "bin", filepath.Base(name))
	if isExecutableFile(cand) {
		return cand
	}
	return ""
}

func findAddr2line() string {
	for _, tool := range []string{"llvm-addr2line", "addr2line"} {
		if p, err := exec.LookPath(tool); err == nil {
			return p
		}
	}
	return ""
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
