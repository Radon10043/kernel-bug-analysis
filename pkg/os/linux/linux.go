package linux

import (
	"context"
	"fmt"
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

// Target implements platform.Platform and platform.SyzTargetBuilder for Linux.
type Platform struct{}

// Name returns the CLI target OS identifier.
func (t *Platform) Name() string { return "linux" }

// DefaultPorts returns default forwarded host ports for Linux VMs.
func (t *Platform) DefaultPorts() platform.Ports {
	return platform.Ports{
		SSH:     2324,
		QMP:     27617,
		Monitor: 27618,
	}
}

// DefaultPaths resolves default Linux kernel, config, Debian image, SSH key,
// repro, and syzkaller paths under ws.DataRoot().
func (t *Platform) DefaultPaths(ws workspace.Workspace) platform.Paths {
	imgPath := detectDefaultImage(ws)
	keyPath := detectDefaultSSHKey(ws, imgPath)
	return platform.Paths{
		KernelDir:    ws.KernelDir("linux"),
		ConfigFile:   ws.ConfigDir("linux", "linux.config"),
		ImagePath:    imgPath,
		SSHKey:       keyPath,
		ReproDir:     ws.ReproDir(),
		SyzkallerDir: ws.SyzkallerDir(),
	}
}

func detectDefaultImage(ws workspace.Workspace) string {
	dists := []string{"trixie", "bookworm", "bullseye"}
	for _, dist := range dists {
		cand := ws.ImageDir("debian", dist, dist+".img")
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand
		}
	}
	return ws.ImageDir("debian", "trixie", "trixie.img")
}

func detectDefaultSSHKey(ws workspace.Workspace, imgPath string) string {
	if imgPath != "" {
		ext := filepath.Ext(imgPath)
		sibling := strings.TrimSuffix(imgPath, ext) + ".id_rsa"
		if st, err := os.Stat(sibling); err == nil && !st.IsDir() {
			return sibling
		}
	}
	dists := []string{"trixie", "bookworm", "bullseye"}
	for _, dist := range dists {
		cand := ws.ImageDir("debian", dist, dist+".id_rsa")
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand
		}
	}
	return ws.ImageDir("debian", "trixie", "trixie.id_rsa")
}

// BuildSyzTarget lazily builds Linux target-side syz-execprog and syz-executor.
func (t *Platform) BuildSyzTarget(ctx context.Context, r *proc.Runner, syzDir, syzArch string, jobs int) error {
	if jobs <= 0 {
		jobs = 8
	}
	args := []string{
		"-C", syzDir,
		"TARGETOS=linux",
		"TARGETARCH=" + syzArch,
		"generate", "execprog", "executor",
		fmt.Sprintf("-j%d", jobs),
	}
	return r.Run(ctx, proc.CmdSpec{
		Name: "make",
		Args: args,
	})
}

// DoctorChecks inspects host prerequisites and Linux workspace readiness.
func (t *Platform) DoctorChecks(ws workspace.Workspace) []platform.DoctorCheck {
	paths := t.DefaultPaths(ws)
	hostArch, _ := workspace.ResolveLinuxArch(workspace.HostArch())
	qemuBin := "qemu-system-" + hostArch.QEMU

	var checks []platform.DoctorCheck
	addBin := func(name, bin string, required bool, hint string) {
		if p, err := exec.LookPath(bin); err == nil {
			checks = append(checks, platform.DoctorCheck{
				Scope:  "linux",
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
			Scope:  "linux",
			Name:   name,
			Status: st,
			Detail: fmt.Sprintf("%s not found in PATH", bin),
			Hint:   hint,
		})
	}

	addBin("qemu", qemuBin, true, "install QEMU system emulation package")
	if qemu.KVMAvailable(hostArch.QEMU) {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "linux",
			Name:   "kvm",
			Status: platform.DoctorOK,
			Detail: "/dev/kvm readable and writable",
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "linux",
			Name:   "kvm",
			Status: platform.DoctorWarn,
			Detail: "/dev/kvm not accessible",
			Hint:   "VMs will fall back to slower TCG emulation unless /dev/kvm is granted",
		})
	}

	addBin("clang", "clang", false, "install clang for default Linux kernel builds")
	addBin("gcc", "gcc", false, "install gcc for host-compiled C reproducers")
	addBin("ccache", "ccache", false, "install ccache to speed up incremental kernel builds")
	addBin("ssh-keygen", "ssh-keygen", false, "install openssh-client for create-image key generation")
	addBin("debootstrap", "debootstrap", false, "install debootstrap for kia create-image linux")

	checkFile := func(name, p, hint string) {
		if _, err := os.Stat(p); err == nil {
			checks = append(checks, platform.DoctorCheck{
				Scope:  "linux",
				Name:   name,
				Status: platform.DoctorOK,
				Detail: p,
			})
		} else {
			checks = append(checks, platform.DoctorCheck{
				Scope:  "linux",
				Name:   name,
				Status: platform.DoctorWarn,
				Detail: fmt.Sprintf("missing (%s)", p),
				Hint:   hint,
			})
		}
	}

	checkFile("config", paths.ConfigFile, "check config/linux/linux.config in repository")
	checkFile("kernel-image", filepath.Join(paths.KernelDir, hostArch.KernelRelPath), "build kernel with: kia build linux")
	checkFile("vmlinux", filepath.Join(paths.KernelDir, "vmlinux"), "build kernel with: kia build linux")
	checkFile("rootfs-image", paths.ImagePath, "create Debian image with: kia create-image linux")
	checkFile("ssh-key", paths.SSHKey, "create Debian image and key with: kia create-image linux")
	checkFile("syzkaller", filepath.Join(paths.SyzkallerDir, "Makefile"), "clone syzkaller into "+paths.SyzkallerDir+" or pass -syzkaller")

	return checks
}

// RegisterCommands attaches all Linux subcommands to the shared action verbs.
func (t *Platform) RegisterCommands(rt *platform.Runtime, actions *platform.ActionCommands) {
	if actions.Build != nil {
		actions.Build.AddCommand(t.newBuildCommand(rt))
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

// splitPositionalAndExtra splits Cobra args around `--`, verifying at most
// maxPositional positional arguments precede `--`.
func splitPositionalAndExtra(cmd *cobra.Command, args []string, maxPositional int) (positional []string, extra []string, err error) {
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
