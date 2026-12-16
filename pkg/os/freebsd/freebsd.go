package freebsd

import (
	"bufio"
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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

var identRe = regexp.MustCompile(`^\s*ident\s+(\S+)`)

// Target implements platform.Platform and platform.SyzTargetBuilder for FreeBSD.
type Platform struct{}

// Name returns the CLI target OS identifier.
func (t *Platform) Name() string { return "freebsd" }

// DefaultPorts returns default forwarded host ports for FreeBSD VMs.
func (t *Platform) DefaultPorts() platform.Ports {
	return platform.Ports{
		SSH:     37331,
		QMP:     37332,
		Monitor: 37333,
	}
}

// DefaultPaths resolves default FreeBSD kernel, config, QCOW2 image, SSH key,
// repro, and syzkaller paths under ws.DataRoot().
func (t *Platform) DefaultPaths(ws workspace.Workspace) platform.Paths {
	return platform.Paths{
		KernelDir:    ws.KernelDir("freebsd"),
		ConfigFile:   ws.ConfigDir("freebsd", "freebsd.config"),
		ImagePath:    ws.ImageDir("freebsd", "freebsd.qcow2"),
		SSHKey:       ws.ImageDir("freebsd", "freebsd.id_rsa"),
		ReproDir:     ws.ReproDir(),
		SyzkallerDir: ws.SyzkallerDir(),
	}
}

// DefaultDevImage returns dev.qcow2 if present alongside freebsd.qcow2, else
// freebsd.qcow2.
func DefaultDevImage(ws workspace.Workspace) string {
	dev := ws.ImageDir("freebsd", "dev.qcow2")
	if isRegularFile(dev) {
		return dev
	}
	return ws.ImageDir("freebsd", "freebsd.qcow2")
}

// ParseKernConf reads the `ident <NAME>` directive from a FreeBSD kernel config
// file, falling back to SYZKALLER when absent.
func ParseKernConf(configPath string) string {
	f, err := os.Open(configPath)
	if err != nil {
		return "SYZKALLER"
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if m := identRe.FindStringSubmatch(sc.Text()); len(m) == 2 {
			return m[1]
		}
	}
	return "SYZKALLER"
}

// ResolveKernelFullDir locates the directory containing `kernel.full` under
// srcDir/build (or resolves an explicit objArg directory or file).
func ResolveKernelFullDir(objArg, srcDir, tmpDir string) (string, error) {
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
		if filepath.Base(realFile) == "kernel.full" {
			return filepath.Dir(realFile), nil
		}
		linkDir := filepath.Join(tmpDir, "obj")
		if err := os.MkdirAll(linkDir, 0o755); err != nil {
			return "", err
		}
		if err := os.Symlink(realFile, filepath.Join(linkDir, "kernel.full")); err != nil {
			return "", err
		}
		return linkDir, nil
	}

	buildDir := filepath.Join(srcDir, "build")
	if found := findFileBoundedDepth(buildDir, "kernel.full", 10); found != "" {
		if realFile, err := realPathAbs(found); err == nil {
			return filepath.Dir(realFile), nil
		}
		return filepath.Dir(found), nil
	}
	return "", nil
}

func findFileBoundedDepth(root, targetName string, maxDepth int) string {
	st, err := os.Stat(root)
	if err != nil || !st.IsDir() {
		return ""
	}
	var found string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		if rel != "." {
			depth := strings.Count(rel, string(filepath.Separator)) + 1
			if d.IsDir() && depth >= maxDepth {
				return filepath.SkipDir
			}
		}
		if !d.IsDir() && d.Name() == targetName {
			found = p
			return fs.SkipAll
		}
		return nil
	})
	return found
}

// BuildSyzTarget satisfies platform.SyzTargetBuilder using default paths.
func (t *Platform) BuildSyzTarget(ctx context.Context, r *proc.Runner, syzDir, syzArch string, jobs int) error {
	return t.BuildSyzTargetWithOpts(ctx, r, SyzBuildOpts{
		SyzkallerDir: syzDir,
		Arch:         syzArch,
		Jobs:         jobs,
	})
}

// DoctorChecks inspects host prerequisites and FreeBSD workspace readiness.
func (t *Platform) DoctorChecks(ws workspace.Workspace) []platform.DoctorCheck {
	paths := t.DefaultPaths(ws)
	var checks []platform.DoctorCheck

	addBin := func(name, bin string, required bool, hint string) {
		if p, err := exec.LookPath(bin); err == nil {
			checks = append(checks, platform.DoctorCheck{
				Scope:  "freebsd",
				Name:   name,
				Status: platform.DoctorOK,
				Detail: p,
			})
			return
		}
		st := platform.DoctorWarn
		if required {
			st = platform.DoctorFail
		}
		checks = append(checks, platform.DoctorCheck{
			Scope:  "freebsd",
			Name:   name,
			Status: st,
			Detail: fmt.Sprintf("%s not found in PATH", bin),
			Hint:   hint,
		})
	}

	addBin("qemu", "qemu-system-x86_64", true, "install QEMU x86_64 system package")
	addBin("qemu-img", "qemu-img", true, "install qemu-utils for QCOW2 overlays and resizing")
	if qemu.KVMAvailable("x86_64") {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "freebsd",
			Name:   "kvm",
			Status: platform.DoctorOK,
			Detail: "/dev/kvm readable and writable",
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "freebsd",
			Name:   "kvm",
			Status: platform.DoctorWarn,
			Detail: "/dev/kvm not accessible",
			Hint:   "VMs will fall back to TCG emulation unless /dev/kvm is granted",
		})
	}
	addBin("clang", "clang", false, "install LLVM/clang for cross-building FreeBSD on Linux")
	addBin("cpp", "cpp", false, "install GNU cpp for kia prog2c freebsd")
	addBin("ssh-keygen", "ssh-keygen", false, "install openssh-client for create-image key generation")
	addBin("wget", "wget", false, "install wget for downloading FreeBSD VM images")

	checkFile := func(name, p, hint string) {
		if _, err := os.Stat(p); err == nil {
			checks = append(checks, platform.DoctorCheck{
				Scope:  "freebsd",
				Name:   name,
				Status: platform.DoctorOK,
				Detail: p,
			})
		} else {
			checks = append(checks, platform.DoctorCheck{
				Scope:  "freebsd",
				Name:   name,
				Status: platform.DoctorWarn,
				Detail: fmt.Sprintf("missing (%s)", p),
				Hint:   hint,
			})
		}
	}

	checkFile("config", paths.ConfigFile, "check config/freebsd/freebsd.config in repository")
	checkFile("source", filepath.Join(paths.KernelDir, "tools", "build", "make.py"), "clone freebsd-src into "+paths.KernelDir)
	checkFile("kernel", filepath.Join(paths.KernelDir, "build", "dist", "boot", "kernel", "kernel"), "build kernel with: kia build freebsd")
	checkFile("image", paths.ImagePath, "create FreeBSD image with: kia create-image freebsd -image-version 15.0")
	checkFile("ssh-key", paths.SSHKey, "create FreeBSD image and key with: kia create-image freebsd -image-version 15.0")
	checkFile("syzkaller", filepath.Join(paths.SyzkallerDir, "Makefile"), "clone syzkaller into "+paths.SyzkallerDir+" or pass -syzkaller")

	return checks
}

// RegisterCommands attaches all FreeBSD subcommands to the shared action verbs.
func (t *Platform) RegisterCommands(rt *platform.Runtime, actions *platform.ActionCommands) {
	if actions.Build != nil {
		actions.Build.AddCommand(t.newBuildCommand(rt))
	}
	if actions.Install != nil {
		actions.Install.AddCommand(t.newInstallCommand(rt))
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
	if actions.CreateImage != nil {
		actions.CreateImage.AddCommand(t.newCreateImageCommand(rt))
	}
	if actions.Crush != nil {
		actions.Crush.AddCommand(t.newCrushCommand(rt))
	}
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

func realPathAbs(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real, nil
	}
	return abs, nil
}

func isRegularFile(p string) bool {
	if p == "" {
		return false
	}
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func isExecutableFile(p string) bool {
	if p == "" {
		return false
	}
	st, err := os.Stat(p)
	return err == nil && !st.IsDir() && (st.Mode().Perm()&0o111 != 0)
}
