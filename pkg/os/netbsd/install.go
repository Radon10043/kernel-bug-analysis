package netbsd

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Radon10043/kia/pkg/image"
	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/qemu"
	kiassh "github.com/Radon10043/kia/pkg/ssh"
	"github.com/spf13/cobra"
)

// InstallOpts holds all flags for `kia install netbsd`.
type InstallOpts struct {
	Image      string
	Output     string
	Force      bool
	Key        string
	Dir        string
	Arch       string
	Jobs       int
	Mem        string
	Netdev     string
	DDBOnPanic int
	NoSysctl   bool
	SSHPort    int
	LogFile    string
	KVM        bool
	NoKVM      bool
}

func (t *Platform) newInstallCommand(rt *platform.Runtime) *cobra.Command {
	o := &InstallOpts{}
	defaultJobs := runtime.NumCPU()
	if defaultJobs < 2 {
		defaultJobs = 2
	}
	if defaultJobs > 4 {
		defaultJobs = 4
	}

	cmd := &cobra.Command{
		Use:   "netbsd [flags]",
		Short: "Install a built NetBSD /netbsd kernel into a QCOW2 VM image or overlay",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return t.runInstall(cmd.Context(), rt, o)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"kernel": "dir",
		"smp":    "jobs",
		"port":   "ssh-port",
	}))
	fs.StringVar(&o.Image, "image", "", "base NetBSD QCOW2 image")
	fs.StringVar(&o.Output, "output", "", "optional QCOW2 CoW overlay backed by -image (leaves -image untouched)")
	fs.BoolVar(&o.Force, "force", false, "with -output, recreate the QCOW2 overlay from -image before installing")
	fs.StringVar(&o.Key, "key", "", "SSH private key for the NetBSD VM image")
	fs.StringVar(&o.Dir, "dir", "", "directory containing built netbsd, or direct path to netbsd (alias: -kernel)")
	fs.StringVar(&o.Arch, "arch", "amd64", "target NetBSD architecture for kernel lookup")
	fs.IntVar(&o.Jobs, "jobs", defaultJobs, "VM vCPUs during installation (alias: -smp)")
	fs.StringVar(&o.Mem, "mem", "2G", "VM memory during installation (e.g. 2G or 2048)")
	fs.StringVar(&o.Netdev, "netdev", "e1000", "QEMU NIC model (e.g. e1000, virtio-net-pci)")
	fs.IntVar(&o.DDBOnPanic, "ddb-onpanic", 0, "ddb.onpanic value written to /etc/sysctl.conf (0 or 1)")
	fs.BoolVar(&o.NoSysctl, "no-sysctl", false, "do not modify /etc/sysctl.conf inside the VM")
	fs.IntVar(&o.SSHPort, "ssh-port", 0, "host SSH port for install VM, 0 picks a free port (alias: -port)")
	fs.StringVar(&o.LogFile, "log", "", "serial console log file for the install VM")
	fs.BoolVar(&o.KVM, "kvm", false, "force KVM acceleration for install VM")
	fs.BoolVar(&o.NoKVM, "no-kvm", false, "force TCG software emulation for install VM")
	return cmd
}

// BuildInstallRemoteCmd constructs the NetBSD shell commands run inside the VM
// after uploading /netbsd.new to install /netbsd, /fastboot, /dev/vhci, and
// ddb sysctl configuration.
func BuildInstallRemoteCmd(ddbOnPanic int, noSysctl bool) string {
	cmds := []string{
		"set -eux",
		"export PATH=/sbin:/usr/sbin:/bin:/usr/bin:$PATH",
		"chown root:wheel /netbsd.new",
		"chmod 755 /netbsd.new",
		"if [ -f /netbsd ] && [ ! -f /onetbsd ]; then ln -f /netbsd /onetbsd; fi",
		"mv -f /netbsd.new /netbsd",
		"touch /fastboot",
		"[ -e /dev/vhci ] || mknod /dev/vhci c 355 0",
	}
	if !noSysctl {
		lines := []string{
			fmt.Sprintf("ddb.onpanic=%d", ddbOnPanic),
			"ddb.lines=0",
			"ddb.maxwidth=0",
		}
		if ddbOnPanic != 0 {
			lines = append(lines, `ddb.commandonenter="show registers;bt;show panic;ps;show all locks"`)
		}
		joined := strings.Join(lines, `\n`) + `\n`
		cmds = append(cmds,
			"touch /etc/sysctl.conf",
			`grep -v -E '^ddb\.(onpanic|lines|maxwidth|commandonenter)=' /etc/sysctl.conf > /etc/sysctl.conf.new || true`,
			fmt.Sprintf("printf '%s' >> /etc/sysctl.conf.new", joined),
			"mv -f /etc/sysctl.conf.new /etc/sysctl.conf",
		)
	}
	cmds = append(cmds, "ls -lh /netbsd && sync")
	return strings.Join(cmds, "; ")
}

// BuildInstallVMArgs builds QEMU arguments for the persistent NetBSD install VM.
func BuildInstallVMArgs(targetImage, mem string, smp, sshPort int, netdev, logPath string, enableKVM bool) []string {
	args := []string{}
	if enableKVM {
		args = append(args, "-enable-kvm", "-cpu", "host,migratable=off")
	} else {
		args = append(args, "-cpu", "qemu64,+smep,+smap")
	}
	args = append(args,
		"-m", mem,
		"-smp", fmt.Sprintf("%d", smp),
		"-device", "virtio-rng-pci",
		"-device", fmt.Sprintf("%s,netdev=net0", netdev),
		"-netdev", fmt.Sprintf("user,id=net0,restrict=on,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		"-hda", targetImage,
		"-display", "none",
		"-serial", "file:"+logPath,
		"-monitor", "none",
	)
	return args
}

func (t *Platform) runInstall(ctx context.Context, rt *platform.Runtime, o *InstallOpts) error {
	if o.KVM && o.NoKVM {
		return proc.UsageError("-kvm and -no-kvm cannot both be specified")
	}
	if o.DDBOnPanic != 0 && o.DDBOnPanic != 1 {
		return proc.UsageError("-ddb-onpanic must be 0 or 1 (got %d)", o.DDBOnPanic)
	}
	if o.Jobs <= 0 {
		return proc.UsageError("-jobs must be positive (got %d)", o.Jobs)
	}

	paths := t.DefaultPaths(rt.Workspace)
	imgPath := o.Image
	if imgPath == "" {
		imgPath = paths.ImagePath
	}
	if !isRegularFile(imgPath) {
		return proc.UsageError("NetBSD image %q does not exist", imgPath)
	}
	imgAbs, err := realPathAbs(imgPath)
	if err != nil {
		return err
	}

	keyPath := o.Key
	if keyPath == "" {
		keyPath = paths.SSHKey
	}
	if !isRegularFile(keyPath) {
		return proc.UsageError("SSH key %q does not exist", keyPath)
	}
	keyAbs, err := realPathAbs(keyPath)
	if err != nil {
		return err
	}

	kernDir := o.Dir
	if kernDir == "" {
		kernDir = filepath.Join(paths.KernelDir, "build", "obj")
	}
	kernelBin := ResolveNetBSDBinary(kernDir, o.Arch)
	if !isRegularFile(kernelBin) {
		return proc.UsageError("built NetBSD kernel %q does not exist; run 'kia build netbsd' first", kernelBin)
	}
	kernelAbs, err := realPathAbs(kernelBin)
	if err != nil {
		return err
	}

	logPath := o.LogFile
	if logPath == "" {
		logPath = filepath.Join(paths.ReproDir, "install-kernel.console.log")
	}
	logAbs, err := filepath.Abs(logPath)
	if err != nil {
		return err
	}

	targetImage := imgAbs
	if o.Output != "" {
		outAbs, err := realPathAbs(o.Output)
		if err != nil {
			return err
		}
		if outAbs == imgAbs {
			return proc.UsageError("-output (%q) must differ from -image (%q)", outAbs, imgAbs)
		}
		targetImage = outAbs

		_, statErr := os.Stat(targetImage)
		if o.Force || os.IsNotExist(statErr) {
			if err := image.CreateQCOW2Overlay(ctx, rt.Runner, imgAbs, targetImage, o.Force); err != nil {
				return err
			}
		}
	}

	sshPort := o.SSHPort
	if sshPort == 0 {
		if rt.DryRun {
			sshPort = 47331
		} else {
			sshPort, err = qemu.FreePort()
			if err != nil {
				return err
			}
		}
	}

	if !rt.DryRun {
		if _, err := exec.LookPath("qemu-system-x86_64"); err != nil {
			return proc.UsageError("qemu-system-x86_64 not found in PATH")
		}
		if err := os.MkdirAll(filepath.Dir(logAbs), 0o755); err != nil {
			return fmt.Errorf("create log dir for %q: %w", logAbs, err)
		}
	}

	enableKVM := qemu.KVMAvailable("x86_64")
	if o.KVM {
		enableKVM = true
	} else if o.NoKVM {
		enableKVM = false
	}

	vmArgs := BuildInstallVMArgs(targetImage, o.Mem, o.Jobs, sshPort, o.Netdev, logAbs, enableKVM)
	remoteCmd := BuildInstallRemoteCmd(o.DDBOnPanic, o.NoSysctl)

	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] %s\n", proc.FormatCommand("qemu-system-x86_64", vmArgs))
		fmt.Fprintf(rt.Stdout, "[dry-run] ssh upload %s -> root@127.0.0.1:%d:/netbsd.new\n", kernelAbs, sshPort)
		fmt.Fprintf(rt.Stdout, "[dry-run] ssh root@127.0.0.1:%d %s\n", sshPort, shellQuoteArg(remoteCmd))
		fmt.Fprintf(rt.Stdout, "[dry-run] ssh root@127.0.0.1:%d '/sbin/shutdown -p now'\n", sshPort)
		return nil
	}

	fmt.Fprintf(rt.Stdout, "[install-kernel] booting %s (ssh port %d, log %s)\n", targetImage, sshPort, logAbs)
	vmProc, err := rt.Runner.Start(ctx, proc.CmdSpec{
		Name: "qemu-system-x86_64",
		Args: vmArgs,
	})
	if err != nil {
		return fmt.Errorf("start install VM: %w", err)
	}
	vmDone := make(chan error, 1)
	go func() {
		vmDone <- vmProc.Err()
		close(vmDone)
	}()

	cleanExit := false
	defer func() {
		if !cleanExit {
			fmt.Fprintf(rt.Stderr, "[install-kernel] failed, see %s for console output\n", logAbs)
		}
		_ = vmProc.Stop(5 * time.Second)
	}()

	fmt.Fprintf(rt.Stdout, "[install-kernel] waiting for SSH on 127.0.0.1:%d...\n", sshPort)
	client, err := kiassh.WaitReady(ctx, kiassh.Config{
		Host:           "127.0.0.1",
		Port:           sshPort,
		User:           "root",
		KeyPath:        keyAbs,
		ConnectTimeout: 10 * time.Second,
	}, vmDone, 5*time.Minute)
	if err != nil {
		return err
	}
	defer client.Close()

	fmt.Fprintf(rt.Stdout, "[install-kernel] uploading %s to /netbsd.new...\n", kernelAbs)
	if err := client.UploadFile(ctx, kernelAbs, "/netbsd.new", 0o755); err != nil {
		return fmt.Errorf("upload /netbsd.new: %w", err)
	}

	fmt.Fprintf(rt.Stdout, "[install-kernel] installing /netbsd, creating /fastboot and /dev/vhci, updating ddb sysctls...\n")
	if err := client.Run(ctx, remoteCmd, rt.Stdout, rt.Stderr); err != nil {
		return fmt.Errorf("remote install failed: %w", err)
	}

	fmt.Fprintf(rt.Stdout, "[install-kernel] powering off VM cleanly...\n")
	_ = client.Run(ctx, "/sbin/shutdown -p now", rt.Stdout, rt.Stderr)
	_ = client.Close()

	timer := time.NewTimer(180 * time.Second)
	defer timer.Stop()
	select {
	case <-vmProc.Done():
		cleanExit = true
	case <-timer.C:
		return proc.TimeoutError(fmt.Errorf("NetBSD install VM did not power off within 180s"))
	case <-ctx.Done():
		return ctx.Err()
	}

	fmt.Fprintf(rt.Stdout, "[install-kernel] kernel installed into %s\n", targetImage)
	return nil
}
