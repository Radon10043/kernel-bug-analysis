package openbsd

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/qemu"
	"github.com/Radon10043/kia/pkg/workspace"
	"github.com/spf13/cobra"
)

func init() {
	platform.Register(&Platform{})
}

// Target implements platform.Platform and platform.SyzTargetBuilder for OpenBSD.
type Platform struct{}

// Name returns the CLI target OS identifier.
func (t *Platform) Name() string { return "openbsd" }

// DefaultPorts returns default forwarded host ports for OpenBSD VMs.
func (t *Platform) DefaultPorts() platform.Ports {
	return platform.Ports{
		SSH:     56736,
		QMP:     56737,
		Monitor: 56738,
	}
}

// DefaultPaths resolves default OpenBSD kernel, config, QCOW2 image, SSH key,
// repro, and syzkaller paths under ws.DataRoot().
func (t *Platform) DefaultPaths(ws workspace.Workspace) platform.Paths {
	return platform.Paths{
		KernelDir:    ws.KernelDir("openbsd"),
		ConfigFile:   ws.ConfigDir("openbsd", "openbsd.config"),
		ImagePath:    ws.ImageDir("openbsd", "openbsd.qcow2"),
		SSHKey:       ws.ImageDir("openbsd", "openbsd.id_rsa"),
		ReproDir:     ws.ReproDir(),
		SyzkallerDir: ws.SyzkallerDir(),
	}
}

// DefaultDevImage returns dev.qcow2 if present alongside openbsd.qcow2, else
// openbsd.qcow2.
func DefaultDevImage(ws workspace.Workspace) string {
	dev := ws.ImageDir("openbsd", "dev.qcow2")
	if isRegularFile(dev) {
		return dev
	}
	return ws.ImageDir("openbsd", "openbsd.qcow2")
}

// ResolveBSDGDBDir locates the directory containing `bsd.gdb` under srcDir
// (or resolves an explicit objArg directory or file).
func ResolveBSDGDBDir(objArg, srcDir, tmpDir string) (string, error) {
	if objArg != "" {
		st, err := os.Stat(objArg)
		if err != nil {
			return "", proc.UsageError("kernel obj path %q does not exist", objArg)
		}
		if st.IsDir() {
			return realPathAbs(objArg)
		}
		realFile, err := realPathAbs(objArg)
		if err != nil {
			return "", err
		}
		if filepath.Base(realFile) == "bsd.gdb" {
			return filepath.Dir(realFile), nil
		}
		linkDir := filepath.Join(tmpDir, "obj")
		if err := os.MkdirAll(linkDir, 0o755); err != nil {
			return "", err
		}
		if err := os.Symlink(realFile, filepath.Join(linkDir, "bsd.gdb")); err != nil {
			return "", err
		}
		return linkDir, nil
	}

	candidates := []string{
		filepath.Join(srcDir, "obj", "bsd.gdb"),
		filepath.Join(srcDir, "build", "bsd.gdb"),
		filepath.Join(srcDir, "sys", "arch", "amd64", "compile", "SYZKALLER", "obj", "bsd.gdb"),
		filepath.Join(srcDir, "sys", "arch", "amd64", "compile", "SYZKALLER", "bsd.gdb"),
		filepath.Join(srcDir, "sys", "arch", "amd64", "compile", "OMNISLASH", "obj", "bsd.gdb"),
		filepath.Join(srcDir, "sys", "arch", "amd64", "compile", "OMNISLASH", "bsd.gdb"),
	}
	for _, cand := range candidates {
		if isRegularFile(cand) {
			if realFile, err := realPathAbs(cand); err == nil {
				return filepath.Dir(realFile), nil
			}
			return filepath.Dir(cand), nil
		}
	}

	compileRoot := filepath.Join(srcDir, "sys", "arch", "amd64", "compile")
	if found := findFileBoundedDepth(compileRoot, "bsd.gdb", 3); found != "" {
		if realFile, err := realPathAbs(found); err == nil {
			return filepath.Dir(realFile), nil
		}
		return filepath.Dir(found), nil
	}
	return "", nil
}

// ResolveBSDBinary resolves a directory or direct path to a built `bsd` file.
func ResolveBSDBinary(path string) string {
	if isRegularFile(path) {
		return path
	}
	for _, cand := range []string{
		filepath.Join(path, "bsd"),
		filepath.Join(path, "obj", "bsd"),
	} {
		if isRegularFile(cand) {
			return cand
		}
	}
	return filepath.Join(path, "bsd")
}

// DoctorChecks reports OpenBSD host toolchain and workspace asset health.
func (t *Platform) DoctorChecks(ws workspace.Workspace) []platform.DoctorCheck {
	paths := t.DefaultPaths(ws)
	checks := []platform.DoctorCheck{}

	checks = append(checks, checkBinary("openbsd", "qemu-system-x86_64", "install qemu-system-x86 to boot OpenBSD VMs"))
	checks = append(checks, checkBinary("openbsd", "qemu-img", "install qemu-utils to create OpenBSD QCOW2 overlays"))
	checks = append(checks, checkBinary("openbsd", "tar", "install tar for streaming files into OpenBSD VMs"))
	checks = append(checks, checkBinary("openbsd", "go", "install Go to cross-build openbsd/amd64 syzkaller Go tools"))

	if qemu.KVMAvailable("x86_64") {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "openbsd",
			Name:   "kvm",
			Status: platform.DoctorOK,
			Detail: "/dev/kvm is readable and writable",
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "openbsd",
			Name:   "kvm",
			Status: platform.DoctorWarn,
			Detail: "/dev/kvm is not accessible; OpenBSD VMs will fall back to TCG",
			Hint:   "pass -no-kvm or grant read/write access to /dev/kvm",
		})
	}

	if isDir(filepath.Join(paths.KernelDir, "sys")) {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "openbsd",
			Name:   "kernel-src",
			Status: platform.DoctorOK,
			Detail: paths.KernelDir,
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "openbsd",
			Name:   "kernel-src",
			Status: platform.DoctorWarn,
			Detail: fmt.Sprintf("missing %s/sys", paths.KernelDir),
			Hint:   "clone openbsd/src or pass -sourcedir",
		})
	}

	if isRegularFile(paths.ConfigFile) {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "openbsd",
			Name:   "kernel-config",
			Status: platform.DoctorOK,
			Detail: paths.ConfigFile,
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "openbsd",
			Name:   "kernel-config",
			Status: platform.DoctorWarn,
			Detail: fmt.Sprintf("missing %s", paths.ConfigFile),
		})
	}

	if isRegularFile(paths.ImagePath) {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "openbsd",
			Name:   "image",
			Status: platform.DoctorOK,
			Detail: paths.ImagePath,
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "openbsd",
			Name:   "image",
			Status: platform.DoctorWarn,
			Detail: fmt.Sprintf("missing %s", paths.ImagePath),
			Hint:   "run 'kia create-image openbsd -image-version 8.0' or pass -image",
		})
	}

	if isRegularFile(paths.SSHKey) {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "openbsd",
			Name:   "ssh-key",
			Status: platform.DoctorOK,
			Detail: paths.SSHKey,
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "openbsd",
			Name:   "ssh-key",
			Status: platform.DoctorWarn,
			Detail: fmt.Sprintf("missing %s", paths.SSHKey),
		})
	}

	if objDir, _ := ResolveBSDGDBDir("", paths.KernelDir, ""); objDir != "" {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "openbsd",
			Name:   "bsd.gdb",
			Status: platform.DoctorOK,
			Detail: filepath.Join(objDir, "bsd.gdb"),
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "openbsd",
			Name:   "bsd.gdb",
			Status: platform.DoctorWarn,
			Detail: fmt.Sprintf("not built under %s/obj", paths.KernelDir),
			Hint:   "run 'kia build openbsd'",
		})
	}

	syzTargetDir := filepath.Join(paths.SyzkallerDir, "bin", "openbsd_amd64")
	if isRegularFile(filepath.Join(syzTargetDir, "syz-execprog")) &&
		isRegularFile(filepath.Join(syzTargetDir, "syz-executor")) {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "openbsd",
			Name:   "syzkaller-target-bins",
			Status: platform.DoctorOK,
			Detail: syzTargetDir,
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "openbsd",
			Name:   "syzkaller-target-bins",
			Status: platform.DoctorWarn,
			Detail: fmt.Sprintf("missing syz-execprog/syz-executor under %s (will build lazily on demand)", syzTargetDir),
		})
	}

	return checks
}

// RegisterCommands attaches all OpenBSD subcommands to the shared action verbs.
func (t *Platform) RegisterCommands(rt *platform.Runtime, actions *platform.ActionCommands) {
	actions.Build.AddCommand(t.newBuildCommand(rt))
	actions.Install.AddCommand(t.newInstallCommand(rt))
	actions.QEMU.AddCommand(t.newQEMUCommand(rt))
	actions.Exec.AddCommand(t.newExecCommand(rt))
	actions.Symbolize.AddCommand(t.newSymbolizeCommand(rt))
	actions.Prog2C.AddCommand(t.newProg2CCommand(rt))
	actions.Extract.AddCommand(t.newExtractCommand(rt))
	actions.CreateImage.AddCommand(t.newCreateImageCommand(rt))
	actions.Crush.AddCommand(t.newCrushCommand(rt))
}

// BuildSyzTarget implements platform.SyzTargetBuilder so pkg/syz can lazily
// build openbsd/amd64 syz-execprog and syz-executor binaries when absent.
func (t *Platform) BuildSyzTarget(ctx context.Context, r *proc.Runner, syzDir, syzArch string, jobs int) error {
	if syzArch == "" {
		syzArch = "amd64"
	}
	if syzArch != "amd64" {
		return proc.UsageError("OpenBSD syzkaller target build currently supports arch=amd64 (got %q)", syzArch)
	}
	ws, err := workspace.Discover("")
	if err != nil {
		return fmt.Errorf("discover workspace for OpenBSD syz target build: %w", err)
	}
	img := DefaultDevImage(ws)
	key := ws.ImageDir("openbsd", "openbsd.id_rsa")
	return runBuildSyzTarget(ctx, r, &SyzBuildOpts{
		Image:        img,
		Key:          key,
		SyzkallerDir: syzDir,
		Arch:         syzArch,
		OutDir:       filepath.Join(syzDir, "bin"),
		Jobs:         jobs,
		Mem:          "2G",
	})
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
		Status: platform.DoctorFail,
		Detail: "not found in PATH",
		Hint:   hint,
	}
}

func isRegularFile(path string) bool {
	if path == "" {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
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

func findFileBoundedDepth(root, name string, maxDepth int) string {
	if !isDir(root) {
		return ""
	}
	cleanRoot := filepath.Clean(root)
	var found string
	_ = filepath.WalkDir(cleanRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if path != cleanRoot {
			rel, relErr := filepath.Rel(cleanRoot, path)
			if relErr == nil {
				depth := strings.Count(rel, string(os.PathSeparator)) + 1
				if d.IsDir() && depth >= maxDepth {
					return filepath.SkipDir
				}
			}
		}
		if !d.IsDir() && d.Name() == name {
			found = path
			return fs.SkipAll
		}
		return nil
	})
	return found
}

func shellQuoteArg(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func normalizeOpenBSDArch(arch string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(arch)) {
	case "", "amd64", "x86_64":
		return "amd64", nil
	default:
		return "", proc.UsageError("OpenBSD currently supports arch amd64 (got %q)", arch)
	}
}

func openBSDTargetOrCompile(cmd *cobra.Command) context.Context {
	if cmd == nil || cmd.Context() == nil {
		return context.Background()
	}
	return cmd.Context()
}
