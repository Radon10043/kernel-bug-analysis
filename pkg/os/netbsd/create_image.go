package netbsd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/qemu"
	kiassh "github.com/Radon10043/kia/pkg/ssh"
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
)

var (
	netbsdISOUrls = []string{
		"https://cdn.NetBSD.org/pub/NetBSD/NetBSD-%s/images/%s",
		"https://archive.NetBSD.org/pub/NetBSD-archive/NetBSD-%s/images/%s",
	}
	netbsdSets = []string{
		"kern-GENERIC.tar.xz",
		"base.tar.xz",
		"etc.tar.xz",
		"comp.tar.xz",
		"modules.tar.xz",
		"text.tar.xz",
		"misc.tar.xz",
	}
	netbsdRelRe     = regexp.MustCompile(`^\d+\.\d+(?:\.\d+)?$`)
	netbsdBadNameRe = regexp.MustCompile(`[^A-Za-z0-9._-]`)
)

// CreateImageOpts holds all flags for `kia create-image netbsd`.
type CreateImageOpts struct {
	OutDir       string
	ImageVersion string
	Name         string
	Kernel       string
	Jobs         int
	Mem          string
	Netdev       string
	SSHPort      int
	Size         string
	SwapGB       int
	Password     string
	HasPassword  bool
	Force        bool
}

func (t *Platform) newCreateImageCommand(rt *platform.Runtime) *cobra.Command {
	o := &CreateImageOpts{}
	defaultJobs := runtime.NumCPU()
	if defaultJobs < 2 {
		defaultJobs = 2
	}
	if defaultJobs > 4 {
		defaultJobs = 4
	}

	cmd := &cobra.Command{
		Use:   "netbsd [flags]",
		Short: "Create an unattended NetBSD QCOW2 VM image and SSH key from an official ISO",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o.HasPassword = cmd.Flags().Changed("password")
			return t.runCreateImage(cmd.Context(), rt, o)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"output-dir": "outdir",
		"dir":        "outdir",
		"smp":        "jobs",
		"port":       "ssh-port",
	}))
	fs.StringVar(&o.OutDir, "outdir", "", "directory for images and SSH key (alias: -output-dir, -dir)")
	fs.StringVar(&o.ImageVersion, "image-version", "", "official NetBSD release ISO version to install, e.g. 10.1 (required)")
	fs.StringVar(&o.Name, "name", "", "output image basename without .qcow2 (default: netbsd)")
	fs.StringVar(&o.Kernel, "kernel", "", "optional path to prebuilt cross-compiled netbsd binary to install")
	fs.IntVar(&o.Jobs, "jobs", defaultJobs, "VM vCPUs during installation (alias: -smp)")
	fs.StringVar(&o.Mem, "mem", "4G", "VM memory during installation (e.g. 2G, 4G)")
	fs.StringVar(&o.Netdev, "netdev", "e1000", "QEMU NIC model (e.g. e1000, virtio-net-pci)")
	fs.IntVar(&o.SSHPort, "ssh-port", 4733, "host SSH port forwarded during install verification (alias: -port)")
	fs.StringVar(&o.Size, "size", "40G", "QCOW2 disk image size")
	fs.IntVar(&o.SwapGB, "swap-gb", 4, "swap partition size in GB")
	fs.StringVar(&o.Password, "password", "", "optional root password (default: empty, key-only SSH)")
	fs.BoolVar(&o.Force, "force", false, "recreate the image if it already exists")
	return cmd
}

// SanitizeImageName normalizes a NetBSD image basename matching create-image.py.
func SanitizeImageName(name string) string {
	if strings.TrimSpace(name) == "" {
		return "netbsd"
	}
	return netbsdBadNameRe.ReplaceAllString(name, "-")
}

// BuildCreateImageVMArgs constructs QEMU arguments for the NetBSD ISO installer
// or post-install verification boot.
func BuildCreateImageVMArgs(imgPath, mem string, smp, sshPort int, netdev string, enableKVM bool, extra []string) []string {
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
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		"-hda", imgPath,
		"-nographic", "-serial", "stdio", "-monitor", "none",
	)
	args = append(args, extra...)
	return args
}

func (t *Platform) runCreateImage(ctx context.Context, rt *platform.Runtime, o *CreateImageOpts) error {
	if o.ImageVersion == "" {
		return proc.UsageError("-image-version is required (e.g. -image-version 10.1)")
	}
	if !netbsdRelRe.MatchString(o.ImageVersion) {
		return proc.UsageError("invalid -image-version %q (expected X.Y or X.Y.Z)", o.ImageVersion)
	}
	if o.Jobs <= 0 {
		return proc.UsageError("-jobs must be positive (got %d)", o.Jobs)
	}
	if o.SwapGB <= 0 {
		return proc.UsageError("-swap-gb must be positive (got %d)", o.SwapGB)
	}

	var kernelAbs string
	if o.Kernel != "" {
		if !isRegularFile(o.Kernel) {
			return proc.UsageError("custom kernel %q does not exist", o.Kernel)
		}
		var err error
		kernelAbs, err = realPathAbs(o.Kernel)
		if err != nil {
			return err
		}
	}

	outDir := o.OutDir
	if outDir == "" {
		outDir = rt.Workspace.ImageDir("netbsd")
	}
	outDirAbs, err := filepath.Abs(outDir)
	if err != nil {
		return err
	}

	targetName := SanitizeImageName(o.Name)
	imagePath := filepath.Join(outDirAbs, targetName+".qcow2")
	tmpImage := imagePath + ".tmp"
	keyPath := filepath.Join(outDirAbs, "netbsd.id_rsa")
	isoName := fmt.Sprintf("NetBSD-%s-amd64.iso", o.ImageVersion)
	isoPath := filepath.Join(outDirAbs, isoName)
	logFile := filepath.Join(outDirAbs, targetName+".console.log")

	if !rt.DryRun {
		if err := os.MkdirAll(outDirAbs, 0o755); err != nil {
			return fmt.Errorf("create output dir %q: %w", outDirAbs, err)
		}
	}

	if isRegularFile(imagePath) {
		if !o.Force {
			fmt.Fprintf(rt.Stdout, "[create-image] %s already exists, skipping (use -force to recreate)\n", imagePath)
			return nil
		}
		if rt.DryRun {
			fmt.Fprintf(rt.Stdout, "[dry-run] rm -f %s\n", imagePath)
		} else {
			_ = os.Remove(imagePath)
		}
	}

	if !isRegularFile(keyPath) {
		if err := rt.Runner.Run(ctx, proc.CmdSpec{
			Name: "ssh-keygen",
			Args: []string{"-t", "rsa", "-f", keyPath, "-N", ""},
		}); err != nil {
			return err
		}
	} else if !rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[create-image] using existing ssh key at %s\n", keyPath)
	}

	if err := fetchNetBSDISO(ctx, rt, isoPath, o.ImageVersion, isoName); err != nil {
		return err
	}

	if !rt.DryRun {
		_ = os.Remove(tmpImage)
		_ = os.Remove(logFile)
	}
	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name: "qemu-img",
		Args: []string{"create", "-f", "qcow2", tmpImage, o.Size},
	}); err != nil {
		return err
	}

	enableKVM := qemu.KVMAvailable("x86_64")
	isoVMArgs := BuildCreateImageVMArgs(tmpImage, o.Mem, o.Jobs, o.SSHPort, o.Netdev, enableKVM,
		[]string{"-cdrom", isoPath, "-boot", "d", "-no-reboot"})
	verifyVMArgs := BuildCreateImageVMArgs(tmpImage, o.Mem, o.Jobs, o.SSHPort, o.Netdev, enableKVM, nil)

	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] %s\n", proc.FormatCommand("qemu-system-x86_64", isoVMArgs))
		fmt.Fprintf(rt.Stdout, "[dry-run] (serial console install: GPT wd0, newfs -O 2, extract %d sets, installboot com0, rc.conf, sshd, sysctl.conf, /fastboot)\n", len(netbsdSets))
		fmt.Fprintf(rt.Stdout, "[dry-run] %s\n", proc.FormatCommand("qemu-system-x86_64", verifyVMArgs))
		if kernelAbs != "" {
			fmt.Fprintf(rt.Stdout, "[dry-run] ssh upload %s -> /netbsd.new and reboot to verify\n", kernelAbs)
		}
		fmt.Fprintf(rt.Stdout, "[dry-run] mv %s %s\n", tmpImage, imagePath)
		return nil
	}

	pubBytes, err := os.ReadFile(keyPath + ".pub")
	if err != nil {
		return fmt.Errorf("read public key %q: %w", keyPath+".pub", err)
	}
	pubKey := strings.TrimSpace(string(pubBytes))

	if err := installNetBSDFromISO(ctx, rt, isoVMArgs, pubKey, o, logFile); err != nil {
		fmt.Fprintf(rt.Stderr, "[create-image] failed, temporary image kept at %s, see %s\n", tmpImage, logFile)
		return err
	}

	if err := verifyInstalledNetBSD(ctx, rt, verifyVMArgs, keyPath, kernelAbs, o.SSHPort, logFile); err != nil {
		fmt.Fprintf(rt.Stderr, "[create-image] failed, temporary image kept at %s, see %s\n", tmpImage, logFile)
		return err
	}

	if err := os.Rename(tmpImage, imagePath); err != nil {
		return fmt.Errorf("finalize image %q: %w", imagePath, err)
	}
	fmt.Fprintf(rt.Stdout, "[create-image] %s is ready\n", imagePath)
	return nil
}

func fetchNetBSDISO(ctx context.Context, rt *platform.Runtime, isoPath, rel, isoName string) error {
	if isRegularFile(isoPath) {
		return nil
	}
	partPath := isoPath + ".part"
	var lastErr error
	for _, tmpl := range netbsdISOUrls {
		url := fmt.Sprintf(tmpl, rel, isoName)
		err := rt.Runner.Run(ctx, proc.CmdSpec{
			Name: "wget",
			Args: []string{"-c", "--progress=dot:giga", "-O", partPath, url},
		})
		if err == nil {
			if !rt.DryRun {
				if renErr := os.Rename(partPath, isoPath); renErr != nil {
					return renErr
				}
			}
			return nil
		}
		lastErr = err
	}
	return fmt.Errorf("failed to download %s: %w", isoName, lastErr)
}

func startSerialQEMU(ctx context.Context, args []string, logFile string) (*exec.Cmd, *qemu.ConsoleSession, <-chan error, func(), error) {
	lf, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		_ = lf.Close()
		return nil, nil, nil, nil, err
	}

	cmd := exec.Command("qemu-system-x86_64", args...)
	cmd.Stdout = wPipe
	cmd.Stderr = wPipe
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = lf.Close()
		_ = rPipe.Close()
		_ = wPipe.Close()
		return nil, nil, nil, nil, err
	}

	if err := cmd.Start(); err != nil {
		_ = lf.Close()
		_ = rPipe.Close()
		_ = wPipe.Close()
		return nil, nil, nil, nil, err
	}
	_ = wPipe.Close()

	cs := qemu.NewConsoleSession(stdin, rPipe, lf)
	pgid := cmd.Process.Pid
	done := make(chan error, 1)
	go func() {
		waitErr := cmd.Wait()
		_ = rPipe.Close()
		_ = lf.Close()
		done <- waitErr
		close(done)
	}()

	stop := func() {
		_ = unix.Kill(-pgid, unix.SIGKILL)
		<-done
	}
	_ = ctx
	return cmd, cs, done, stop, nil
}

// WrapConsoleShellCR appends a split exit-status sentinel to cmd for a serial
// shell. Multiline commands (such as heredocs) are separated by a newline so
// closing delimiters remain alone on their line.
func WrapConsoleShellCR(cmd string) string {
	trimmed := strings.TrimRight(cmd, "\r\n")
	if strings.ContainsAny(trimmed, "\r\n") {
		return fmt.Sprintf("%s\necho \"__KBA_\"\"RC=$?\"\r", trimmed)
	}
	return fmt.Sprintf("%s; echo \"__KBA_\"\"RC=$?\"\r", trimmed)
}

func runConsoleShellCR(ctx context.Context, cs *qemu.ConsoleSession, cmd string, timeout time.Duration) error {
	wrapped := WrapConsoleShellCR(cmd)
	if err := cs.Send(ctx, wrapped); err != nil {
		return err
	}
	matched, err := cs.Expect(ctx, `__KBA_RC=(\d+)`, timeout)
	if err != nil {
		return fmt.Errorf("console command failed (%s): %w", cmd, err)
	}
	if matched != "__KBA_RC=0" {
		return fmt.Errorf("console command exited non-zero (%s): %s", matched, cmd)
	}
	return nil
}

func installNetBSDFromISO(ctx context.Context, rt *platform.Runtime, vmArgs []string, pubKey string, o *CreateImageOpts, logFile string) error {
	_, cs, done, stop, err := startSerialQEMU(ctx, vmArgs, logFile)
	if err != nil {
		return err
	}
	defer stop()

	sh := func(cmd string, timeout time.Duration) error {
		return runConsoleShellCR(ctx, cs, cmd, timeout)
	}

	fmt.Fprintf(rt.Stdout, "[create-image] waiting for NetBSD boot menu...\n")
	if _, err := cs.Expect(ctx, `Drop to boot prompt|Option 1 will be chosen`, 120*time.Second); err != nil {
		return err
	}
	if err := cs.Send(ctx, "3"); err != nil {
		return err
	}
	if _, err := cs.Expect(ctx, `> `, 30*time.Second); err != nil {
		return err
	}
	if err := cs.Send(ctx, "consdev com0\r"); err != nil {
		return err
	}
	if _, err := cs.Expect(ctx, `> `, 30*time.Second); err != nil {
		return err
	}
	if err := cs.Send(ctx, "boot\r"); err != nil {
		return err
	}

	fmt.Fprintf(rt.Stdout, "[create-image] booting installer kernel, waiting for terminal prompt...\n")
	if _, err := cs.Expect(ctx, `Terminal type.*:`, 600*time.Second); err != nil {
		return err
	}
	if err := cs.Send(ctx, "vt100\r"); err != nil {
		return err
	}
	if _, err := cs.Expect(ctx, `Installation messages in English`, 120*time.Second); err != nil {
		return err
	}
	if err := cs.Send(ctx, "\r"); err != nil {
		return err
	}
	if _, err := cs.Expect(ctx, `Exit Install System`, 120*time.Second); err != nil {
		return err
	}
	if err := cs.Send(ctx, "e\r"); err != nil {
		return err
	}
	if _, err := cs.Expect(ctx, `Run /bin/sh`, 60*time.Second); err != nil {
		return err
	}
	if err := cs.Send(ctx, "a\r"); err != nil {
		return err
	}
	if _, err := cs.Expect(ctx, `# `, 60*time.Second); err != nil {
		return err
	}

	fmt.Fprintf(rt.Stdout, "[create-image] partitioning wd0 with GPT and extracting NetBSD sets...\n")
	setupCmds := []struct {
		cmd     string
		timeout time.Duration
	}{
		{"set +o emacs +o vi; stty -echo", 60 * time.Second},
		{"gpt destroy wd0 >/dev/null 2>&1 || true", 60 * time.Second},
		{"gpt create -f wd0", 60 * time.Second},
		{
			fmt.Sprintf(
				`TOTAL=$(gpt show wd0 | awk '$3 == "Sec" && $4 == "GPT" && $5 == "table" {print $1; exit}'); `+
					`SWAP_SECTORS=$(( %d * 1024 * 1024 * 2 )); `+
					`ROOT_SECTORS=$(( (TOTAL - 2048 - SWAP_SECTORS) / 2048 * 2048 )); `+
					`gpt add -a 2m -b 2048 -s "$ROOT_SECTORS" -t ffs -l root wd0 && `+
					`gpt add -a 2m -t swap -l swap wd0 && `+
					`gpt biosboot -A -i 1 wd0`,
				o.SwapGB,
			),
			120 * time.Second,
		},
		{"dkctl wd0 makewedges >/dev/null 2>&1 || true; sleep 2; ls -l /dev/dk0 /dev/dk1", 60 * time.Second},
		{"newfs -O 2 /dev/rdk0", 600 * time.Second},
		{"mount /dev/dk0 /mnt", 60 * time.Second},
	}
	for _, s := range setupCmds {
		if err := sh(s.cmd, s.timeout); err != nil {
			return err
		}
	}

	for _, pkg := range netbsdSets {
		cmd := fmt.Sprintf("test ! -f /amd64/binary/sets/%s || tar -C /mnt -xpf /amd64/binary/sets/%s", pkg, pkg)
		if err := sh(cmd, 900*time.Second); err != nil {
			return err
		}
	}

	fmt.Fprintf(rt.Stdout, "[create-image] installing serial bootblocks, devices, fstab, rc.conf, sshd, and sysctl.conf...\n")
	postCmds := []struct {
		cmd     string
		timeout time.Duration
	}{
		{"cp /mnt/usr/mdec/boot /mnt/boot", 60 * time.Second},
		{"installboot -v -o console=com0,speed=9600,timeout=1 /dev/rdk0 /mnt/usr/mdec/bootxx_ffsv2", 120 * time.Second},
		{"(cd /mnt/dev && sh MAKEDEV all)", 300 * time.Second},
		{"[ -e /mnt/dev/vhci ] || mknod /mnt/dev/vhci c 355 0", 60 * time.Second},
		{"mkdir -p /mnt/kern /mnt/proc /mnt/dev/pts /mnt/var/shm", 60 * time.Second},
	}
	for _, p := range postCmds {
		if err := sh(p.cmd, p.timeout); err != nil {
			return err
		}
	}

	for _, line := range []string{
		`NAME=root\t/\tffs\trw,log\t1 1`,
		`NAME=swap\tnone\tswap\tsw,dp\t0 0`,
		`kernfs\t/kern\tkernfs\trw`,
		`ptyfs\t/dev/pts\tptyfs\trw`,
		`procfs\t/proc\tprocfs\trw`,
		`tmpfs\t/var/shm\ttmpfs\trw,-m1777,-sram%25`,
	} {
		if err := sh(fmt.Sprintf("printf '%%b\\n' '%s' >> /mnt/etc/fstab", line), 60*time.Second); err != nil {
			return err
		}
	}

	for _, line := range []string{
		"rc_configured=YES",
		"hostname=netbsd",
		"wscons=NO",
		"dhcpcd=YES",
		"sshd=YES",
		"postfix=NO",
	} {
		if err := sh(fmt.Sprintf("echo '%s' >> /mnt/etc/rc.conf", line), 60*time.Second); err != nil {
			return err
		}
	}

	for _, line := range []string{
		"ddb.onpanic=0",
		"ddb.lines=0",
		"ddb.maxwidth=0",
	} {
		if err := sh(fmt.Sprintf("echo '%s' >> /mnt/etc/sysctl.conf", line), 60*time.Second); err != nil {
			return err
		}
	}

	for _, line := range []string{
		"PermitRootLogin yes",
		"UseDNS no",
	} {
		if err := sh(fmt.Sprintf("echo '%s' >> /mnt/etc/ssh/sshd_config", line), 60*time.Second); err != nil {
			return err
		}
	}

	if err := sh("mkdir -p /mnt/root/.ssh && chmod 700 /mnt/root/.ssh", 60*time.Second); err != nil {
		return err
	}
	if err := sh(fmt.Sprintf("echo '%s' > /mnt/root/.ssh/authorized_keys && chmod 600 /mnt/root/.ssh/authorized_keys", pubKey), 60*time.Second); err != nil {
		return err
	}
	bootCfgCmd := "printf '%s\\n' " +
		"'menu=Boot normally:rndseed /var/db/entropy-file;consdev com0;boot' " +
		"'menu=Boot single user:rndseed /var/db/entropy-file;consdev com0;boot -s' " +
		"'menu=Drop to boot prompt:prompt' " +
		"'default=1' " +
		"'timeout=1' > /mnt/boot.cfg"
	if err := sh(bootCfgCmd, 60*time.Second); err != nil {
		return err
	}
	if err := sh("touch /mnt/fastboot", 60*time.Second); err != nil {
		return err
	}
	if o.HasPassword {
		pwCmd := fmt.Sprintf(`chroot /mnt sh -c 'echo "%s" | pwhash | xargs -I{} usermod -p "{}" root'`, o.Password)
		if err := sh(pwCmd, 60*time.Second); err != nil {
			return err
		}
	}
	if err := sh("sync && umount /mnt && sync", 120*time.Second); err != nil {
		return err
	}
	if err := cs.Send(ctx, "poweroff\r"); err != nil {
		return err
	}

	timer := time.NewTimer(180 * time.Second)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C:
		return proc.TimeoutError(fmt.Errorf("installer VM did not power off within 180s"))
	case <-ctx.Done():
		return ctx.Err()
	}
}

func verifyInstalledNetBSD(ctx context.Context, rt *platform.Runtime, vmArgs []string, keyPath, kernelAbs string, sshPort int, logFile string) error {
	fmt.Fprintf(rt.Stdout, "[create-image] booting installed NetBSD image to verify SSH and finish setup...\n")
	_, _, done, stop, err := startSerialQEMU(ctx, vmArgs, logFile)
	if err != nil {
		return err
	}
	defer stop()

	sshCfg := kiassh.Config{
		Host:           "127.0.0.1",
		Port:           sshPort,
		User:           "root",
		KeyPath:        keyPath,
		ConnectTimeout: 10 * time.Second,
	}
	client, err := kiassh.WaitReady(ctx, sshCfg, done, 6*time.Minute)
	if err != nil {
		return err
	}
	defer func() {
		if client != nil {
			_ = client.Close()
		}
	}()

	var outBuf bytes.Buffer
	if err := client.Run(ctx, "uname -a", &outBuf, rt.Stderr); err != nil {
		return err
	}
	fmt.Fprintf(rt.Stdout, "[create-image] installed uname: %s\n", strings.TrimSpace(outBuf.String()))

	if kernelAbs != "" {
		fmt.Fprintf(rt.Stdout, "[create-image] installing custom kernel %s...\n", kernelAbs)
		if err := client.UploadFile(ctx, kernelAbs, "/netbsd.new", 0o755); err != nil {
			return err
		}
		installCmd := "set -eux; export PATH=/sbin:/usr/sbin:/bin:/usr/bin:$PATH; chown root:wheel /netbsd.new; chmod 755 /netbsd.new; " +
			"ln -f /netbsd /onetbsd; mv -f /netbsd.new /netbsd; touch /fastboot; sync"
		if err := client.Run(ctx, installCmd, rt.Stdout, rt.Stderr); err != nil {
			return err
		}
		_ = client.Run(ctx, "/sbin/shutdown -r now", rt.Stdout, rt.Stderr)
		_ = client.Close()
		client = nil

		select {
		case <-time.After(5 * time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}

		client, err = kiassh.WaitReady(ctx, sshCfg, done, 6*time.Minute)
		if err != nil {
			return err
		}
		outBuf.Reset()
		if err := client.Run(ctx, "uname -a", &outBuf, rt.Stderr); err != nil {
			return err
		}
		fmt.Fprintf(rt.Stdout, "[create-image] custom kernel uname: %s\n", strings.TrimSpace(outBuf.String()))
	}

	_ = client.Run(ctx, "/sbin/shutdown -p now", rt.Stdout, rt.Stderr)
	_ = client.Close()
	client = nil

	timer := time.NewTimer(180 * time.Second)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C:
		return proc.TimeoutError(fmt.Errorf("verification VM did not power off within 180s"))
	case <-ctx.Done():
		return ctx.Err()
	}
}
