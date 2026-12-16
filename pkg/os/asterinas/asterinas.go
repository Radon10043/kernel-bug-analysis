package asterinas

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
	"github.com/Radon10043/kia/pkg/qemu"
	"github.com/Radon10043/kia/pkg/workspace"
)

func init() {
	platform.Register(&Platform{})
}

// Target implements platform.Platform and platform.SyzTargetBuilder for Asterinas.
type Platform struct{}

// Name returns the CLI target OS identifier.
func (t *Platform) Name() string { return "asterinas" }

// DefaultPorts returns default forwarded host ports for Asterinas VMs.
func (t *Platform) DefaultPorts() platform.Ports {
	return platform.Ports{
		SSH:     10022,
		QMP:     10023,
		Monitor: 10024,
	}
}

// DefaultPaths resolves default Asterinas paths under ws.DataRoot().
func (t *Platform) DefaultPaths(ws workspace.Workspace) platform.Paths {
	return platform.Paths{
		KernelDir:    ws.KernelDir("asterinas"),
		ConfigFile:   ws.ConfigDir("asterinas", "asterinas.toml"),
		ImagePath:    ws.ImageDir("asterinas", "asterinas.img"),
		SSHKey:       ws.ImageDir("asterinas", "asterinas.id_rsa"),
		ReproDir:     ws.ReproDir(),
		SyzkallerDir: ws.SyzkallerDir(),
	}
}

// DoctorChecks reports Asterinas host toolchain and workspace asset health.
func (t *Platform) DoctorChecks(ws workspace.Workspace) []platform.DoctorCheck {
	paths := t.DefaultPaths(ws)
	checks := []platform.DoctorCheck{}

	checks = append(checks, checkBinary("asterinas", "qemu-system-x86_64", "install qemu-system-x86 to boot Asterinas VMs"))
	checks = append(checks, checkBinary("asterinas", "cargo", "install Rust / Cargo toolchain to build Asterinas"))
	checks = append(checks, checkBinary("asterinas", "gcc", "install gcc to statically compile C reproducers for Asterinas"))

	if isRegularFile("/usr/share/qemu/OVMF.fd") {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "asterinas",
			Name:   "ovmf",
			Status: platform.DoctorOK,
			Detail: "/usr/share/qemu/OVMF.fd",
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "asterinas",
			Name:   "ovmf",
			Status: platform.DoctorWarn,
			Detail: "/usr/share/qemu/OVMF.fd not found",
			Hint:   "install ovmf or pass -ovmf <path>",
		})
	}

	if qemu.KVMAvailable("x86_64") {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "asterinas",
			Name:   "kvm",
			Status: platform.DoctorOK,
			Detail: "/dev/kvm is readable and writable",
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "asterinas",
			Name:   "kvm",
			Status: platform.DoctorWarn,
			Detail: "/dev/kvm is not accessible; Asterinas will fall back to TCG",
		})
	}

	if isRegularFile(filepath.Join(paths.KernelDir, "VERSION")) {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "asterinas",
			Name:   "kernel-src",
			Status: platform.DoctorOK,
			Detail: paths.KernelDir,
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "asterinas",
			Name:   "kernel-src",
			Status: platform.DoctorWarn,
			Detail: fmt.Sprintf("missing %s/VERSION", paths.KernelDir),
			Hint:   "clone asterinas/asterinas or pass -sourcedir",
		})
	}

	if isRegularFile(paths.ConfigFile) {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "asterinas",
			Name:   "kernel-config",
			Status: platform.DoctorOK,
			Detail: paths.ConfigFile,
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "asterinas",
			Name:   "kernel-config",
			Status: platform.DoctorWarn,
			Detail: fmt.Sprintf("missing %s", paths.ConfigFile),
		})
	}

	if isRegularFile(paths.ImagePath) {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "asterinas",
			Name:   "image",
			Status: platform.DoctorOK,
			Detail: paths.ImagePath,
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "asterinas",
			Name:   "image",
			Status: platform.DoctorWarn,
			Detail: fmt.Sprintf("missing %s", paths.ImagePath),
			Hint:   "run 'kia create-image asterinas' or pass -image",
		})
	}

	if isRegularFile(paths.SSHKey) {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "asterinas",
			Name:   "ssh-key",
			Status: platform.DoctorOK,
			Detail: paths.SSHKey,
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "asterinas",
			Name:   "ssh-key",
			Status: platform.DoctorWarn,
			Detail: fmt.Sprintf("missing %s", paths.SSHKey),
		})
	}

	return checks
}

// RegisterCommands attaches all Asterinas subcommands to the shared action verbs.
func (t *Platform) RegisterCommands(rt *platform.Runtime, actions *platform.ActionCommands) {
	actions.Build.AddCommand(t.newBuildCommand(rt))
	actions.Install.AddCommand(t.newInstallCommand(rt))
	actions.QEMU.AddCommand(t.newQEMUCommand(rt))
	actions.Exec.AddCommand(t.newExecCommand(rt))
	actions.Symbolize.AddCommand(t.newSymbolizeCommand(rt))
	actions.CreateImage.AddCommand(t.newCreateImageCommand(rt))
	actions.Crush.AddCommand(t.newCrushCommand(rt))
	if actions.ExtractImage != nil {
		actions.ExtractImage.AddCommand(t.newExtractImageCommand(rt))
	}
}

// BuildSyzTarget lazily builds Linux-ABI syz-execprog and syz-executor for Asterinas.
func (t *Platform) BuildSyzTarget(ctx context.Context, r *proc.Runner, syzDir, syzArch string, jobs int) error {
	if syzArch == "" {
		syzArch = "amd64"
	}
	if jobs <= 0 {
		jobs = 8
	}
	return r.Run(ctx, proc.CmdSpec{
		Name: "make",
		Args: []string{
			"-C", syzDir,
			"TARGETOS=linux",
			"TARGETARCH=" + syzArch,
			"generate", "execprog", "executor",
			fmt.Sprintf("-j%d", jobs),
		},
		Stdout: r.Stdout,
		Stderr: r.Stderr,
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
		Status: platform.DoctorWarn,
		Detail: "not found in PATH",
		Hint:   hint,
	}
}

func kernelPkgNameForVersion(version string) string {
	if strings.HasPrefix(version, "0.17.") || version == "0.18.0" {
		return "aster-kernel"
	}
	return "asterinas"
}

func kernelBinNameForVersion(version string) string {
	return kernelPkgNameForVersion(version) + "-osdk-bin"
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
