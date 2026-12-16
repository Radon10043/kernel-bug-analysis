package freebsd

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

// InstallOpts holds all flags for `kia install freebsd`.
type InstallOpts struct {
	Image   string
	Output  string
	Force   bool
	Key     string
	Dist    string
	Jobs    int
	Mem     string
	SSHPort int
	LogFile string
	NoDebug bool
	KVM     bool
	NoKVM   bool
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
		Use:   "freebsd [flags]",
		Short: "Install a built FreeBSD /boot/kernel tree into a QCOW2 VM image or overlay",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return t.runInstall(cmd.Context(), rt, o)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"dir":  "dist",
		"smp":  "jobs",
		"port": "ssh-port",
	}))
	fs.StringVar(&o.Image, "image", "", "base FreeBSD QCOW2 image")
	fs.StringVar(&o.Output, "output", "", "optional QCOW2 CoW overlay backed by -image (leaves -image untouched)")
	fs.BoolVar(&o.Force, "force", false, "with -output, recreate the QCOW2 overlay from -image before installing")
	fs.StringVar(&o.Key, "key", "", "SSH private key for the FreeBSD VM image")
	fs.StringVar(&o.Dist, "dist", "", "DESTDIR containing boot/kernel from build (alias: -dir)")
	fs.IntVar(&o.Jobs, "jobs", defaultJobs, "VM vCPUs during installation (alias: -smp)")
	fs.StringVar(&o.Mem, "mem", "2G", "VM memory during installation (e.g. 2G or 2048)")
	fs.IntVar(&o.SSHPort, "ssh-port", 0, "host SSH port for install VM, 0 picks a free port (alias: -port)")
	fs.StringVar(&o.LogFile, "log", "", "serial console log file for the install VM")
	fs.BoolVar(&o.NoDebug, "no-debug", false, "skip installing /usr/lib/debug/boot/kernel into the image")
	fs.BoolVar(&o.KVM, "kvm", false, "force KVM acceleration for install VM")
	fs.BoolVar(&o.NoKVM, "no-kvm", false, "force TCG software emulation for install VM")
	return cmd
}

// BuildInstallVMArgs constructs QEMU args for the persistent FreeBSD install VM.
func BuildInstallVMArgs(targetImage, mem string, smp, sshPort int, logPath string, enableKVM bool) []string {
	args := []string{}
	if enableKVM {
		args = append(args, "-enable-kvm", "-cpu", "host")
	} else {
		args = append(args, "-cpu", "qemu64,+smep,+smap")
	}
	args = append(args,
		"-m", mem,
		"-smp", fmt.Sprintf("%d", smp),
		"-hda", targetImage,
		"-net", "nic",
		"-net", fmt.Sprintf("user,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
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
	if o.Jobs <= 0 {
		return proc.UsageError("-jobs must be positive (got %d)", o.Jobs)
	}

	paths := t.DefaultPaths(rt.Workspace)
	imgPath := o.Image
	if imgPath == "" {
		imgPath = paths.ImagePath
	}
	if !isRegularFile(imgPath) {
		return proc.UsageError("FreeBSD image %q does not exist", imgPath)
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

	distDir := o.Dist
	if distDir == "" {
		distDir = filepath.Join(paths.KernelDir, "build", "dist")
	}
	distAbs, err := realPathAbs(distDir)
	if err != nil {
		return err
	}
	kernelBin := filepath.Join(distAbs, "boot", "kernel", "kernel")
	if !isRegularFile(kernelBin) {
		return proc.UsageError("built FreeBSD kernel %q does not exist; run 'kia build freebsd' first", kernelBin)
	}

	logPath := o.LogFile
	if logPath == "" {
		logPath = filepath.Join(paths.ReproDir, "install-kernel.console.log")
	}
	logAbs, err := filepath.Abs(logPath)
	if err != nil {
		return err
	}

	relPaths := []string{"boot/kernel"}
	debugDir := filepath.Join(distAbs, "usr", "lib", "debug", "boot", "kernel")
	if !o.NoDebug {
		if st, err := os.Stat(debugDir); err == nil && st.IsDir() {
			relPaths = append(relPaths, "usr/lib/debug/boot/kernel")
		}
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
			sshPort = 37331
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

	vmArgs := BuildInstallVMArgs(targetImage, o.Mem, o.Jobs, sshPort, logAbs, enableKVM)
	prepCmd := "set -eux; export PATH=/sbin:/usr/sbin:/bin:/usr/bin:$PATH; " +
		"if [ -d /boot/kernel ] && [ ! -d /boot/kernel.old ]; then mv /boot/kernel /boot/kernel.old; fi; " +
		"rm -rf /boot/kernel && mkdir -p /boot/kernel"
	if len(relPaths) > 1 {
		prepCmd += " && rm -rf /usr/lib/debug/boot/kernel && mkdir -p /usr/lib/debug/boot/kernel"
	}
	extractCmd := "export PATH=/sbin:/usr/sbin:/bin:/usr/bin:$PATH; " +
		"tar --no-same-owner -C / -xf - && chown -R root:wheel /boot/kernel && (kldxref /boot/kernel || true) && sync"

	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] %s\n", proc.FormatCommand("qemu-system-x86_64", vmArgs))
		fmt.Fprintf(rt.Stdout, "[dry-run] ssh root@127.0.0.1:%d %s\n", sshPort, shellQuoteArg(prepCmd))
		fmt.Fprintf(rt.Stdout, "[dry-run] tar -C %s --format=ustar -cf - %s | ssh root@127.0.0.1:%d %s\n",
			distAbs, strings.Join(relPaths, " "), sshPort, shellQuoteArg(extractCmd))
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

	fmt.Fprintf(rt.Stdout, "[install-kernel] backing up /boot/kernel and preparing target...\n")
	if err := client.Run(ctx, prepCmd, rt.Stdout, rt.Stderr); err != nil {
		return fmt.Errorf("prepare /boot/kernel: %w", err)
	}

	fmt.Fprintf(rt.Stdout, "[install-kernel] streaming %s from %s...\n", strings.Join(relPaths, ", "), distAbs)
	if err := streamTarUpload(ctx, client, distAbs, relPaths, nil, extractCmd, rt); err != nil {
		return fmt.Errorf("tar upload failed: %w", err)
	}

	if err := client.Run(ctx, "ls -lh /boot/kernel/kernel", rt.Stdout, rt.Stderr); err != nil {
		return err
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
		return proc.TimeoutError(fmt.Errorf("FreeBSD install VM did not power off within 180s"))
	case <-ctx.Done():
		return ctx.Err()
	}

	fmt.Fprintf(rt.Stdout, "[install-kernel] kernel installed into %s\n", targetImage)
	return nil
}

// streamTarUpload runs local `tar -C srcDir --format=ustar [excludes...] -cf - relPaths...`
// and streams stdout straight into an SSH remote command over pure-Go x/crypto/ssh.
func streamTarUpload(ctx context.Context, client *kiassh.Client, srcDir string, relPaths, excludes []string, remoteCmd string, rt *platform.Runtime) error {
	tarArgs := []string{"-C", srcDir, "--format=ustar"}
	for _, ex := range excludes {
		tarArgs = append(tarArgs, "--exclude="+ex)
	}
	tarArgs = append(tarArgs, "-cf", "-")
	tarArgs = append(tarArgs, relPaths...)

	tarCmd := exec.CommandContext(ctx, "tar", tarArgs...)
	tarCmd.Stderr = rt.Stderr
	stdout, err := tarCmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := tarCmd.Start(); err != nil {
		return err
	}

	runErr := client.RunWithStdin(ctx, remoteCmd, stdout, rt.Stdout, rt.Stderr)
	_ = stdout.Close()
	if runErr != nil && tarCmd.Process != nil {
		_ = tarCmd.Process.Kill()
	}
	waitErr := tarCmd.Wait()
	if runErr != nil {
		return runErr
	}
	return waitErr
}
