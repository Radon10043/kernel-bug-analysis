package openbsd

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

// InstallOpts holds all flags for `kia install openbsd`.
type InstallOpts struct {
	Image   string
	Output  string
	Force   bool
	Key     string
	Dir     string
	Jobs    int
	Mem     string
	SSHPort int
	LogFile string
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
		Use:   "openbsd [flags]",
		Short: "Install a built OpenBSD /bsd kernel into a QCOW2 VM image or overlay",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return t.runInstall(cmd.Context(), rt, o)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"kernel": "dir",
		"objdir": "dir",
		"smp":    "jobs",
		"port":   "ssh-port",
	}))
	fs.StringVar(&o.Image, "image", "", "base OpenBSD QCOW2 image")
	fs.StringVar(&o.Output, "output", "", "optional QCOW2 CoW overlay backed by -image (leaves -image untouched)")
	fs.BoolVar(&o.Force, "force", false, "with -output, recreate the QCOW2 overlay from -image before installing")
	fs.StringVar(&o.Key, "key", "", "SSH private key for the OpenBSD VM image")
	fs.StringVar(&o.Dir, "dir", "", "directory containing built bsd or direct path to bsd (aliases: -kernel, -objdir)")
	fs.IntVar(&o.Jobs, "jobs", defaultJobs, "VM vCPUs during installation (alias: -smp)")
	fs.StringVar(&o.Mem, "mem", "2G", "VM memory during installation (e.g. 2G or 2048)")
	fs.IntVar(&o.SSHPort, "ssh-port", 0, "host SSH port for install VM, 0 picks a free port (alias: -port)")
	fs.StringVar(&o.LogFile, "log", "", "serial console log file for the install VM")
	fs.BoolVar(&o.KVM, "kvm", false, "force KVM acceleration for install VM")
	fs.BoolVar(&o.NoKVM, "no-kvm", false, "force TCG software emulation for install VM")
	return cmd
}

// BuildHelperVMArgs constructs QEMU args for OpenBSD helper VMs (install/build/syz).
func BuildHelperVMArgs(imgPath, mem string, smp, sshPort int, logPath string, enableKVM, snapshot, restrictNet bool) []string {
	args := []string{}
	if enableKVM {
		args = append(args, "-enable-kvm", "-cpu", "host,migratable=off")
	} else {
		args = append(args, "-cpu", "qemu64,+smep,+smap")
	}
	netdev := fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort)
	if restrictNet {
		netdev = fmt.Sprintf("user,id=net0,restrict=on,hostfwd=tcp:127.0.0.1:%d-:22", sshPort)
	}
	args = append(args,
		"-m", mem,
		"-smp", fmt.Sprintf("%d", smp),
		"-device", "virtio-rng-pci",
		"-device", "virtio-net-pci,netdev=net0",
		"-netdev", netdev,
		"-hda", imgPath,
	)
	if snapshot {
		args = append(args, "-snapshot")
	}
	args = append(args,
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
		return proc.UsageError("OpenBSD image %q does not exist", imgPath)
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

	dirArg := o.Dir
	if dirArg == "" {
		dirArg = filepath.Join(paths.KernelDir, "obj")
	}
	bsdBin := ResolveBSDBinary(dirArg)
	if !isRegularFile(bsdBin) {
		return proc.UsageError("built OpenBSD kernel %q does not exist; run 'kia build openbsd' first", bsdBin)
	}
	bsdAbs, err := realPathAbs(bsdBin)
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
			sshPort = 56736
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

	vmArgs := BuildHelperVMArgs(targetImage, o.Mem, o.Jobs, sshPort, logAbs, enableKVM, false, true)
	installCmd := "set -eux; export PATH=/sbin:/usr/sbin:/bin:/usr/bin:$PATH; " +
		"chown root:wheel /bsd.new && chmod 700 /bsd.new; " +
		"if [ -f /bsd ] && [ ! -f /obsd ]; then ln -f /bsd /obsd; fi; " +
		"mv -f /bsd.new /bsd; " +
		"mkdir -p /var/db && sha256 -h /var/db/kernel.SHA256 /bsd; " +
		"touch /etc/sysctl.conf; " +
		"grep -v -E '^ddb\\.(max_width|max_line)=' /etc/sysctl.conf > /etc/sysctl.conf.new || true; " +
		"printf 'ddb.max_width=0\\nddb.max_line=0\\n' >> /etc/sysctl.conf.new; " +
		"mv -f /etc/sysctl.conf.new /etc/sysctl.conf; " +
		"(cd /dev && for i in $(jot - 0 31); do [ -e tap$i ] || sh MAKEDEV tap$i; done); " +
		"ls -lh /bsd && sync"

	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] %s\n", proc.FormatCommand("qemu-system-x86_64", vmArgs))
		fmt.Fprintf(rt.Stdout, "[dry-run] upload %s -> root@127.0.0.1:%d:/bsd.new\n", bsdAbs, sshPort)
		fmt.Fprintf(rt.Stdout, "[dry-run] ssh root@127.0.0.1:%d %s\n", sshPort, shellQuoteArg(installCmd))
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

	fmt.Fprintf(rt.Stdout, "[install-kernel] uploading %s to /bsd.new...\n", bsdAbs)
	if err := uploadFileStream(ctx, client, bsdAbs, "/bsd.new", rt.Stderr); err != nil {
		return fmt.Errorf("upload /bsd.new: %w", err)
	}

	fmt.Fprintf(rt.Stdout, "[install-kernel] installing /bsd, updating KARL hash, and configuring ddb sysctls...\n")
	if err := client.Run(ctx, installCmd, rt.Stdout, rt.Stderr); err != nil {
		return fmt.Errorf("install /bsd: %w", err)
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
		return proc.TimeoutError(fmt.Errorf("OpenBSD install VM did not power off within 180s"))
	case <-ctx.Done():
		return ctx.Err()
	}

	fmt.Fprintf(rt.Stdout, "[install-kernel] kernel installed into %s\n", targetImage)
	return nil
}

// uploadFileStream streams a local file into `cat > remotePath` over pure-Go SSH,
// avoiding SFTP subsystem assumptions on minimal BSD images.
func uploadFileStream(ctx context.Context, client *kiassh.Client, localPath, remotePath string, stderrWriter interface{ Write([]byte) (int, error) }) error {
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()
	return client.RunWithStdin(ctx, "cat > "+shellQuoteArg(remotePath), f, nil, stderrWriter)
}

// downloadFileStream streams `cat remotePath` from SSH into a local file.
func downloadFileStream(ctx context.Context, client *kiassh.Client, remotePath, localPath string, stderrWriter interface{ Write([]byte) (int, error) }) error {
	f, err := os.Create(localPath)
	if err != nil {
		return err
	}
	err = client.Run(ctx, "cat "+shellQuoteArg(remotePath), f, stderrWriter)
	closeErr := f.Close()
	if err != nil {
		_ = os.Remove(localPath)
		return err
	}
	return closeErr
}

// streamTarUpload runs local `tar -C srcDir --format=ustar [extraArgs...] -cf - relPaths...`
// and drains stdout sequentially into SSH before calling tarCmd.Wait().
func streamTarUpload(ctx context.Context, client *kiassh.Client, srcDir string, extraTarArgs, relPaths []string, remoteCmd string, rt *platform.Runtime) error {
	tarArgs := []string{"-C", srcDir, "--format=ustar"}
	tarArgs = append(tarArgs, extraTarArgs...)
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

// formatRemotePathCmd joins shell-quoted paths into `rm -f ...` chunks to keep
// command length bounded when deleting many files during incremental sync.
func chunkedRemoteRemove(ctx context.Context, client *kiassh.Client, remoteRoot string, relPaths []string, rt *platform.Runtime) error {
	const batchSize = 100
	for start := 0; start < len(relPaths); start += batchSize {
		end := start + batchSize
		if end > len(relPaths) {
			end = len(relPaths)
		}
		quoted := make([]string, 0, end-start)
		for _, rel := range relPaths[start:end] {
			quoted = append(quoted, shellQuoteArg(filepath.ToSlash(filepath.Join(remoteRoot, rel))))
		}
		if err := client.Run(ctx, "rm -f "+strings.Join(quoted, " "), rt.Stdout, rt.Stderr); err != nil {
			return err
		}
	}
	return nil
}
