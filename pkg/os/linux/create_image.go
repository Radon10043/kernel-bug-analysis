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
	"github.com/Radon10043/kia/pkg/workspace"
	"github.com/spf13/cobra"
)

const (
	defaultPreinstallPkgs = "openssh-server,curl,tar,gcc,libc6-dev,time,strace,sudo,less,psmisc,selinux-utils,policycoreutils,checkpolicy,selinux-policy-default,firmware-atheros,debian-ports-archive-keyring"
	defaultFullExtraPkgs  = "make,sysbench,git,vim,tmux,usbutils,tcpdump"
)

// CreateImageOpts holds all flags for `kia create-image linux`.
type CreateImageOpts struct {
	Arch         string
	Distribution string
	OutputDir    string
	Feature      string
	AddPackages  string
	Output       string
	AddPerf      bool
	Kernel       string
	SeekMB       int
	CleanChroot  bool
}

func (t *Platform) newCreateImageCommand(rt *platform.Runtime) *cobra.Command {
	o := &CreateImageOpts{}
	cmd := &cobra.Command{
		Use:   "linux [flags]",
		Short: "Create a Debian ext4 rootfs image and SSH key using debootstrap",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return t.runCreateImage(cmd, rt, o)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"dir": "output-dir",
	}))
	fs.StringVar(&o.Arch, "arch", workspace.HostQEMUArch(), "target architecture (e.g. x86_64, aarch64, riscv64, arm, i386)")
	fs.StringVar(&o.Distribution, "distribution", "trixie", "Debian distribution codename")
	fs.StringVar(&o.OutputDir, "output-dir", "", "directory for chroot, <output>.img, and <output>.id_rsa[.pub] (alias: -dir)")
	fs.StringVar(&o.Feature, "feature", "minimal", "package set: minimal or full")
	fs.StringVar(&o.AddPackages, "add-packages", defaultFullExtraPkgs, "comma-separated extra packages installed when -feature full")
	fs.StringVar(&o.Output, "output", "", "output file prefix (default: value of -distribution)")
	fs.BoolVar(&o.AddPerf, "add-perf", false, "build and install Linux perf inside the chroot (requires -kernel)")
	fs.StringVar(&o.Kernel, "kernel", "", "Linux kernel source directory used by -add-perf")
	fs.IntVar(&o.SeekMB, "seek", 2048, "ext4 disk image size in MB")
	fs.BoolVar(&o.CleanChroot, "clean-chroot", false, "remove chroot directory after packing .img")
	return cmd
}

// MapDebianArch maps a QEMU / uname -m architecture name to its Debian arch.
func MapDebianArch(arch string) string {
	switch arch {
	case "ppc64le":
		return "ppc64el"
	case "aarch64", "arm64":
		return "arm64"
	case "arm":
		return "armel"
	case "x86_64", "amd64":
		return "amd64"
	default:
		return arch
	}
}

// IsForeignDebianArch reports whether targetArch requires qemu-user-static on hostArch.
func IsForeignDebianArch(targetArch, hostArch string) bool {
	if targetArch == hostArch {
		return false
	}
	if (targetArch == "i386" || targetArch == "386") && hostArch == "x86_64" {
		return false
	}
	return true
}

// BuildDebootstrapArgs constructs the debootstrap command arguments for primary
// installation (and optional archive.debian.org fallback for EoL releases).
func BuildDebootstrapArgs(o *CreateImageOpts, debArch, chrootDir string, foreign, archiveFallback bool) []string {
	pkgs := defaultPreinstallPkgs
	if o.Feature == "full" && strings.TrimSpace(o.AddPackages) != "" {
		pkgs += "," + strings.TrimSpace(o.AddPackages)
	}

	var args []string
	if archiveFallback {
		args = append(args, "--keyring", "/usr/share/keyrings/debian-archive-removed-keys.gpg")
	}
	if debArch == "riscv64" {
		args = append(args,
			"--keyring", "/usr/share/keyrings/debian-ports-archive-keyring.gpg",
			"--exclude", "firmware-atheros",
		)
	}
	if foreign {
		args = append(args, "--foreign")
	}
	args = append(args,
		"--arch="+debArch,
		"--include="+pkgs,
		"--components=main,contrib,non-free,non-free-firmware",
		o.Distribution,
		chrootDir,
	)
	if debArch == "riscv64" {
		args = append(args, "http://deb.debian.org/debian-ports")
	} else if archiveFallback {
		args = append(args, "https://archive.debian.org/debian-archive/debian/")
	}
	return args
}

func (t *Platform) runCreateImage(cmd *cobra.Command, rt *platform.Runtime, o *CreateImageOpts) error {
	if o.Feature != "minimal" && o.Feature != "full" {
		return proc.UsageError("-feature must be 'minimal' or 'full' (got %q)", o.Feature)
	}
	if o.SeekMB < 2 {
		return proc.UsageError("-seek must be at least 2 MB (got %d)", o.SeekMB)
	}

	prefix := o.Output
	if prefix == "" {
		prefix = o.Distribution
	}
	if prefix == "" || strings.Contains(prefix, "/") || strings.Contains(prefix, " ") || prefix == "." || prefix == ".." {
		return proc.UsageError("-output prefix %q cannot be empty, contain '/' or spaces, or be '.' or '..'", prefix)
	}

	paths := t.DefaultPaths(rt.Workspace)
	outDir := o.OutputDir
	if outDir == "" {
		outDir = rt.Workspace.ImageDir("debian", o.Distribution)
	}
	outDirAbs, err := filepath.Abs(outDir)
	if err != nil {
		return fmt.Errorf("resolve output dir %q: %w", outDir, err)
	}

	arch := o.Arch
	if arch == "" {
		arch = workspace.HostQEMUArch()
	}
	debArch := MapDebianArch(arch)
	hostArch := workspace.HostQEMUArch()
	foreign := IsForeignDebianArch(arch, hostArch)

	var qemuStaticPath string
	if foreign {
		if p, err := exec.LookPath("qemu-" + arch + "-static"); err == nil {
			qemuStaticPath = p
		} else if !rt.DryRun {
			return proc.UsageError("please install qemu static binary 'qemu-%s-static' (package 'qemu-user-static')", arch)
		} else {
			qemuStaticPath = "/usr/bin/qemu-" + arch + "-static"
		}
		binfmt := "/proc/sys/fs/binfmt_misc/qemu-" + arch
		if !rt.DryRun {
			if _, err := os.Stat(binfmt); err != nil {
				return proc.UsageError("binfmt entry %q does not exist", binfmt)
			}
		}
	}

	kernelSrc := o.Kernel
	if o.AddPerf {
		if kernelSrc == "" {
			kernelSrc = paths.KernelDir
		}
		if st, err := os.Stat(kernelSrc); err != nil || !st.IsDir() {
			return proc.UsageError("-add-perf requires an existing Linux kernel source directory (-kernel %q not found)", kernelSrc)
		}
		kernelSrc, err = realPathAbs(kernelSrc)
		if err != nil {
			return err
		}
	}

	if !rt.DryRun {
		if err := os.MkdirAll(outDirAbs, 0o755); err != nil {
			return fmt.Errorf("create output dir %q: %w", outDirAbs, err)
		}
	}

	chrootDir := filepath.Join(outDirAbs, prefix)
	imgPath := filepath.Join(outDirAbs, prefix+".img")
	keyPath := filepath.Join(outDirAbs, prefix+".id_rsa")
	needSudo := os.Geteuid() != 0
	ctx := cmd.Context()

	runRoot := func(preserveProxy bool, name string, args ...string) error {
		if needSudo {
			sudoArgs := []string{}
			if preserveProxy {
				sudoArgs = append(sudoArgs, "--preserve-env=http_proxy,https_proxy,ftp_proxy,no_proxy")
			}
			sudoArgs = append(sudoArgs, name)
			sudoArgs = append(sudoArgs, args...)
			return rt.Runner.Run(ctx, proc.CmdSpec{Name: "sudo", Args: sudoArgs})
		}
		return rt.Runner.Run(ctx, proc.CmdSpec{Name: name, Args: args})
	}

	// Clean previous chroot directory and prepare target.
	if err := runRoot(false, "rm", "-rf", chrootDir); err != nil {
		return err
	}
	if err := runRoot(false, "mkdir", "-p", chrootDir); err != nil {
		return err
	}
	if err := runRoot(false, "chmod", "0755", chrootDir); err != nil {
		return err
	}

	// Primary debootstrap stage with EoL archive fallback for non-riscv64.
	primaryArgs := BuildDebootstrapArgs(o, debArch, chrootDir, foreign, false)
	if err := runRoot(true, "debootstrap", primaryArgs...); err != nil {
		if debArch == "riscv64" {
			return err
		}
		fallbackArgs := BuildDebootstrapArgs(o, debArch, chrootDir, foreign, true)
		if err := runRoot(true, "debootstrap", fallbackArgs...); err != nil {
			return err
		}
	}

	// Foreign architecture second stage.
	if foreign {
		dstStatic := filepath.Join(chrootDir, strings.TrimPrefix(qemuStaticPath, "/"))
		if err := runRoot(false, "mkdir", "-p", filepath.Dir(dstStatic)); err != nil {
			return err
		}
		if err := runRoot(false, "cp", qemuStaticPath, dstStatic); err != nil {
			return err
		}
		if err := runRoot(false, "chroot", chrootDir, "/bin/bash", "-c", "/debootstrap/debootstrap --second-stage"); err != nil {
			return err
		}
	}

	// Configure defaults inside the chroot.
	if err := configureDebianChroot(ctx, rt, chrootDir, keyPath, needSudo, runRoot); err != nil {
		return err
	}

	// Optional perf build inside chroot.
	if o.AddPerf {
		baseName := filepath.Base(kernelSrc)
		if err := runRoot(false, "cp", "-r", kernelSrc, filepath.Join(chrootDir, "tmp")+"/"); err != nil {
			return err
		}
		perfCmds := []string{
			"apt-get update; apt-get install -y flex bison python-dev libelf-dev libunwind8-dev libaudit-dev libslang2-dev libperl-dev binutils-dev liblzma-dev libnuma-dev",
			"apt-get install -y make pkg-config systemtap-sdt-dev libssl-dev libdw-dev libpfm4-dev libtraceevent-dev",
			"apt-get install -y python3-setuptools python3-nitime",
			fmt.Sprintf("cd /tmp/%s/tools/perf/ && make", baseName),
			fmt.Sprintf("cp /tmp/%s/tools/perf/perf /usr/bin/", baseName),
		}
		for _, c := range perfCmds {
			if err := runRoot(false, "chroot", chrootDir, "/bin/bash", "-c", c); err != nil {
				return err
			}
		}
		if err := runRoot(false, "rm", "-rf", filepath.Join(chrootDir, "tmp", baseName)); err != nil {
			return err
		}
	}

	// Build ext4 disk image and copy chroot contents under guaranteed unmount.
	seekCount := o.SeekMB - 1
	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name: "dd",
		Args: []string{
			"if=/dev/zero",
			"of=" + imgPath,
			"bs=1M",
			fmt.Sprintf("seek=%d", seekCount),
			"count=1",
		},
	}); err != nil {
		return err
	}
	if err := runRoot(false, "mkfs.ext4", "-F", imgPath); err != nil {
		return err
	}

	mntDir := filepath.Join(os.TempDir(), "kia-mnt-"+prefix)
	if !rt.DryRun {
		mntDir, err = os.MkdirTemp("", "kia-mnt-"+prefix+"-*")
		if err != nil {
			return fmt.Errorf("create temp mount dir: %w", err)
		}
		defer os.Remove(mntDir)
	}

	if err := runRoot(false, "mount", "-o", "loop", imgPath, mntDir); err != nil {
		return err
	}
	unmount := func() {
		_ = runRoot(false, "umount", mntDir)
	}
	if !rt.DryRun {
		defer unmount()
	}

	if err := runRoot(false, "cp", "-a", chrootDir+"/.", mntDir+"/."); err != nil {
		return err
	}
	if rt.DryRun {
		_ = runRoot(false, "umount", mntDir)
	}

	if o.CleanChroot {
		if err := runRoot(false, "rm", "-rf", chrootDir); err != nil {
			return err
		}
	}
	return nil
}

func configureDebianChroot(
	ctx context.Context,
	rt *platform.Runtime,
	chrootDir, keyPath string,
	needSudo bool,
	runRoot func(preserveProxy bool, name string, args ...string) error,
) error {
	if err := runRoot(false, "sed", "-i", `/^root/ { s/:x:/::/ }`, filepath.Join(chrootDir, "etc", "passwd")); err != nil {
		return err
	}

	writeRootFile := func(dst, text string, appendMode bool) error {
		if rt.DryRun {
			op := "write"
			if appendMode {
				op = "append"
			}
			fmt.Fprintf(rt.Stdout, "[dry-run] %s %s\n", op, dst)
			return nil
		}
		if !needSudo {
			if appendMode {
				return appendTextFile(dst, text)
			}
			return writeTextFile(dst, text)
		}
		if err := runRoot(false, "mkdir", "-p", filepath.Dir(dst)); err != nil {
			return err
		}
		teeArgs := []string{"tee"}
		if appendMode {
			teeArgs = append(teeArgs, "-a")
		}
		teeArgs = append(teeArgs, dst)
		return rt.Runner.Run(ctx, proc.CmdSpec{
			Name:  "sudo",
			Args:  teeArgs,
			Stdin: strings.NewReader(text),
		})
	}

	appendLines := []struct {
		rel  string
		text string
	}{
		{"etc/inittab", "T0:23:respawn:/sbin/getty -L ttyS0 115200 vt100\n"},
		{"etc/network/interfaces", "\nauto eth0\niface eth0 inet dhcp\n"},
		{"etc/fstab", "/dev/root / ext4 defaults 0 0\ndebugfs /sys/kernel/debug debugfs defaults 0 0\nsecurityfs /sys/kernel/security securityfs defaults 0 0\nconfigfs /sys/kernel/config/ configfs defaults 0 0\nbinfmt_misc /proc/sys/fs/binfmt_misc binfmt_misc defaults 0 0\n"},
		{"etc/resolv.conf", "nameserver 8.8.8.8\n"},
		{"etc/udev/rules.d/50-udev-default.rules", "ATTR{name}==\"vim2m\", SYMLINK+=\"vim2m\"\n"},
	}
	writeFiles := []struct {
		rel  string
		text string
	}{
		{"etc/hosts", "127.0.0.1\tlocalhost\n"},
		{"etc/hostname", "syzkaller\n"},
	}

	for _, item := range appendLines {
		if err := writeRootFile(filepath.Join(chrootDir, item.rel), item.text, true); err != nil {
			return err
		}
	}
	for _, item := range writeFiles {
		if err := writeRootFile(filepath.Join(chrootDir, item.rel), item.text, false); err != nil {
			return err
		}
	}

	// Remove existing key pair so ssh-keygen does not prompt interactively.
	if !rt.DryRun {
		_ = os.Remove(keyPath)
		_ = os.Remove(keyPath + ".pub")
	}
	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name: "ssh-keygen",
		Args: []string{"-f", keyPath, "-t", "rsa", "-N", ""},
	}); err != nil {
		return err
	}

	sshDir := filepath.Join(chrootDir, "root", ".ssh")
	if err := runRoot(false, "mkdir", "-p", sshDir); err != nil {
		return err
	}
	authKeys := filepath.Join(sshDir, "authorized_keys")
	if err := runRoot(false, "cp", keyPath+".pub", authKeys); err != nil {
		return err
	}
	return nil
}

func appendTextFile(path, text string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(text); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func writeTextFile(path, text string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(text), 0o644)
}
