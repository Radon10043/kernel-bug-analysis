package freebsd

import (
	"bytes"
	"context"
	"fmt"
	"io"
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
	"github.com/ulikunitz/xz"
	"golang.org/x/sys/unix"
)

var (
	freebsdImageURLs = []string{
		"https://archive.freebsd.org/old-releases/VM-IMAGES/%s-RELEASE/amd64/Latest/%s",
		"https://download.freebsd.org/releases/VM-IMAGES/%s-RELEASE/amd64/Latest/%s",
	}
	freebsdPackages = []string{
		"bash", "curl", "gcc", "git", "gmake", "go", "golangci-lint", "llvm", "cmake",
		"vim", "dnsmasq", "wget", "tmux", "ccache", "pkgconf", "sqlite3", "python3",
	}
	freebsdImgRelRe  = regexp.MustCompile(`^\d+\.\d+$`)
	freebsdSemVerRe  = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	freebsdBadNameRe = regexp.MustCompile(`[^A-Za-z0-9._-]`)
)

// CreateImageOpts holds all flags for `kia create-image freebsd`.
type CreateImageOpts struct {
	OutDir        string
	ImageVersion  string
	KernelVersion string
	Config        string
	Jobs          int
	Mem           string
	SSHPort       int
	Size          string
	Proxy         string
	Password      string
	HasPassword   bool
	Force         bool
}

func (t *Platform) newCreateImageCommand(rt *platform.Runtime) *cobra.Command {
	o := &CreateImageOpts{}
	defaultJobs := runtime.NumCPU()
	if defaultJobs <= 0 {
		defaultJobs = 4
	}

	cmd := &cobra.Command{
		Use:   "freebsd [flags]",
		Short: "Create an unattended FreeBSD QCOW2 VM image and SSH key from an official release image",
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
	fs.StringVar(&o.ImageVersion, "image-version", "", "official FreeBSD release VM image version, e.g. 15.0 (required)")
	fs.StringVar(&o.KernelVersion, "kernel-version", "", "optional kernel version/branch to build inside VM (e.g. 15.0.0, main)")
	fs.StringVar(&o.Config, "config", "", "kernel config used with -kernel-version (default: <ws>/config/freebsd/freebsd.config)")
	fs.IntVar(&o.Jobs, "jobs", defaultJobs, "VM vCPUs and parallel build jobs (alias: -smp)")
	fs.StringVar(&o.Mem, "mem", "4G", "VM memory during image creation (e.g. 4G)")
	fs.IntVar(&o.SSHPort, "ssh-port", 3733, "host SSH port forwarded during provisioning (alias: -port)")
	fs.StringVar(&o.Size, "size", "100G", "resized QCOW2 disk size")
	fs.StringVar(&o.Proxy, "proxy", "", "http(s) proxy used inside the VM, e.g. http://10.0.2.2:7890")
	fs.StringVar(&o.Password, "password", "", "optional root password (default: empty, key-only SSH)")
	fs.BoolVar(&o.Force, "force", false, "recreate image if it already exists")
	return cmd
}

// BuildProvisionScript generates the FreeBSD provisioning shell script executed over SSH.
func BuildProvisionScript(o *CreateImageOpts, kernConf string) string {
	lines := []string{"set -eux", "export PATH=/sbin:/usr/sbin:/bin:/usr/bin:/usr/local/bin:$PATH"}
	if o.Proxy != "" {
		lines = append(lines,
			fmt.Sprintf("echo 'export http_proxy=%s' >> /root/.shrc", o.Proxy),
			fmt.Sprintf("echo 'export https_proxy=%s' >> /root/.shrc", o.Proxy),
			fmt.Sprintf("export http_proxy=%s https_proxy=%s", o.Proxy, o.Proxy),
		)
	}
	lines = append(lines,
		"export ASSUME_ALWAYS_YES=true",
		"pkg update -f",
		"pkg install "+strings.Join(freebsdPackages, " "),
	)
	if o.KernelVersion != "" {
		branch := o.KernelVersion
		if freebsdSemVerRe.MatchString(branch) {
			branch = "release/" + branch
		}
		srcDir := freebsdBadNameRe.ReplaceAllString(o.KernelVersion, "_")
		lines = append(lines,
			"cd /root",
			fmt.Sprintf("git clone -b %s --depth 1 --progress https://github.com/freebsd/freebsd-src %s", branch, srcDir),
			"cd "+srcDir,
			fmt.Sprintf("cp /root/freebsd.config sys/amd64/conf/%s", kernConf),
			fmt.Sprintf("cd sys/amd64/conf && config %s", kernConf),
			fmt.Sprintf("cd ../compile/%s", kernConf),
			"make cleandepend && make depend",
			fmt.Sprintf("make -j%d && make install", o.Jobs),
		)
	}
	return strings.Join(lines, "\n") + "\n"
}

func (t *Platform) runCreateImage(ctx context.Context, rt *platform.Runtime, o *CreateImageOpts) error {
	if o.ImageVersion == "" {
		return proc.UsageError("-image-version is required (e.g. -image-version 15.0)")
	}
	if !freebsdImgRelRe.MatchString(o.ImageVersion) {
		return proc.UsageError("invalid -image-version %q (expected X.Y)", o.ImageVersion)
	}
	if o.Jobs <= 0 {
		return proc.UsageError("-jobs must be positive (got %d)", o.Jobs)
	}

	paths := t.DefaultPaths(rt.Workspace)
	cfgPath := o.Config
	if cfgPath == "" {
		cfgPath = paths.ConfigFile
	}
	var kernConf string
	if o.KernelVersion != "" {
		if !isRegularFile(cfgPath) {
			return proc.UsageError("kernel config %q does not exist", cfgPath)
		}
		kernConf = ParseKernConf(cfgPath)
	}

	outDir := o.OutDir
	if outDir == "" {
		outDir = rt.Workspace.ImageDir("freebsd")
	}
	outDirAbs, err := filepath.Abs(outDir)
	if err != nil {
		return err
	}

	targetName := "freebsd"
	if o.KernelVersion != "" {
		targetName = freebsdBadNameRe.ReplaceAllString(o.KernelVersion, "-")
	}
	imagePath := filepath.Join(outDirAbs, targetName+".qcow2")
	tmpImage := imagePath + ".tmp"
	keyPath := filepath.Join(outDirAbs, "freebsd.id_rsa")
	xzName := fmt.Sprintf("FreeBSD-%s-RELEASE-amd64-ufs.qcow2.xz", o.ImageVersion)
	xzPath := filepath.Join(outDirAbs, xzName)
	logFile := filepath.Join(outDirAbs, targetName+".console.log")

	if !rt.DryRun {
		if err := os.MkdirAll(outDirAbs, 0o755); err != nil {
			return err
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
	}

	if err := fetchFreeBSDImage(ctx, rt, xzPath, o.ImageVersion, xzName); err != nil {
		return err
	}

	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] xz-decompress %s -> %s\n", xzPath, tmpImage)
	} else {
		fmt.Fprintf(rt.Stdout, "[create-image] extracting %s -> %s...\n", xzPath, tmpImage)
		if err := extractXZFile(xzPath, tmpImage); err != nil {
			return fmt.Errorf("extract %q: %w", xzPath, err)
		}
	}

	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name: "qemu-img",
		Args: []string{"resize", tmpImage, o.Size},
	}); err != nil {
		return err
	}

	enableKVM := qemu.KVMAvailable("x86_64")
	vmArgs := []string{}
	if enableKVM {
		vmArgs = append(vmArgs, "-enable-kvm", "-cpu", "host")
	} else {
		vmArgs = append(vmArgs, "-cpu", "qemu64,+smep,+smap")
	}
	vmArgs = append(vmArgs,
		"-m", o.Mem,
		"-smp", fmt.Sprintf("%d", o.Jobs),
		"-hda", tmpImage,
		"-net", "nic",
		"-net", fmt.Sprintf("user,hostfwd=tcp:127.0.0.1:%d-:22", o.SSHPort),
		"-nographic", "-serial", "stdio", "-monitor", "none",
	)

	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] %s\n", proc.FormatCommand("qemu-system-x86_64", vmArgs))
		fmt.Fprintf(rt.Stdout, "[dry-run] (serial bootstrap: comconsole, growfs, sshd, authorized_keys)\n")
		fmt.Fprintf(rt.Stdout, "[dry-run] ssh provision packages%s\n", func() string {
			if o.KernelVersion != "" {
				return fmt.Sprintf(" + kernel %s (%s)", o.KernelVersion, kernConf)
			}
			return ""
		}())
		fmt.Fprintf(rt.Stdout, "[dry-run] mv %s %s\n", tmpImage, imagePath)
		return nil
	}

	pubBytes, err := os.ReadFile(keyPath + ".pub")
	if err != nil {
		return err
	}
	pubKey := strings.TrimSpace(string(pubBytes))

	if err := provisionFreeBSDVM(ctx, rt, vmArgs, pubKey, keyPath, cfgPath, kernConf, o, logFile); err != nil {
		fmt.Fprintf(rt.Stderr, "[create-image] failed, temporary image kept at %s, see %s\n", tmpImage, logFile)
		return err
	}

	if err := os.Rename(tmpImage, imagePath); err != nil {
		return err
	}
	fmt.Fprintf(rt.Stdout, "[create-image] %s is ready\n", imagePath)
	return nil
}

func fetchFreeBSDImage(ctx context.Context, rt *platform.Runtime, xzPath, rel, xzName string) error {
	if isRegularFile(xzPath) {
		return nil
	}
	partPath := xzPath + ".part"
	var lastErr error
	for _, tmpl := range freebsdImageURLs {
		url := fmt.Sprintf(tmpl, rel, xzName)
		err := rt.Runner.Run(ctx, proc.CmdSpec{
			Name: "wget",
			Args: []string{"-c", "--progress=dot:giga", "-O", partPath, url},
		})
		if err == nil {
			if !rt.DryRun {
				if renErr := os.Rename(partPath, xzPath); renErr != nil {
					return renErr
				}
			}
			return nil
		}
		lastErr = err
	}
	return fmt.Errorf("failed to download %s: %w", xzName, lastErr)
}

func extractXZFile(srcPath, dstPath string) error {
	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()

	zr, err := xz.NewReader(in)
	if err != nil {
		return err
	}
	out, err := os.Create(dstPath)
	if err != nil {
		return err
	}
	buf := make([]byte, 4<<20)
	if _, err := io.CopyBuffer(out, zr, buf); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func startSerialQEMU(args []string, logFile string) (*qemu.ConsoleSession, <-chan error, func(), error) {
	lf, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, nil, nil, err
	}
	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		_ = lf.Close()
		return nil, nil, nil, err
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
		return nil, nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = lf.Close()
		_ = rPipe.Close()
		_ = wPipe.Close()
		return nil, nil, nil, err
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
	return cs, done, stop, nil
}

func runConsoleShellCR(ctx context.Context, cs *qemu.ConsoleSession, cmd string, timeout time.Duration) error {
	wrapped := fmt.Sprintf("%s; echo \"__KBA_\"\"RC=$?\"\r", strings.TrimRight(cmd, "\r\n"))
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

func provisionFreeBSDVM(
	ctx context.Context,
	rt *platform.Runtime,
	vmArgs []string,
	pubKey, keyPath, cfgPath, kernConf string,
	o *CreateImageOpts,
	logFile string,
) error {
	cs, done, stop, err := startSerialQEMU(vmArgs, logFile)
	if err != nil {
		return err
	}
	defer stop()

	sh := func(cmd string) error {
		return runConsoleShellCR(ctx, cs, cmd, 120*time.Second)
	}

	fmt.Fprintf(rt.Stdout, "[create-image] waiting for FreeBSD loader menu...\n")
	if _, err := cs.Expect(ctx, `Autoboot|Escape to loader|Boot Multi`, 120*time.Second); err != nil {
		return err
	}
	if err := cs.Send(ctx, "3"); err != nil {
		return err
	}
	if _, err := cs.Expect(ctx, `OK\s*$`, 30*time.Second); err != nil {
		return err
	}
	if err := cs.Send(ctx, "set console=\"comconsole\"\r"); err != nil {
		return err
	}
	if _, err := cs.Expect(ctx, `OK\s*$`, 30*time.Second); err != nil {
		return err
	}
	if err := cs.Send(ctx, "boot\r"); err != nil {
		return err
	}

	fmt.Fprintf(rt.Stdout, "[create-image] booting, waiting for login prompt...\n")
	if _, err := cs.Expect(ctx, `login: `, 600*time.Second); err != nil {
		return err
	}
	if err := cs.Send(ctx, "root\r"); err != nil {
		return err
	}
	if _, err := cs.Expect(ctx, `root@\S*:~ # `, 60*time.Second); err != nil {
		return err
	}

	fmt.Fprintf(rt.Stdout, "[create-image] configuring loader, growfs, and sshd...\n")
	if err := sh("set +o emacs +o vi; stty -echo"); err != nil {
		return err
	}
	for _, cmd := range []string{
		`echo 'autoboot_delay="-1"' >> /boot/loader.conf`,
		`echo 'console="comconsole"' >> /boot/loader.conf`,
		`/etc/rc.d/growfs onestart`,
		`echo 'PermitRootLogin yes' >> /etc/ssh/sshd_config`,
		`echo 'PermitEmptyPasswords yes' >> /etc/ssh/sshd_config`,
		`echo 'PasswordAuthentication yes' >> /etc/ssh/sshd_config`,
		`echo 'UseDNS no' >> /etc/ssh/sshd_config`,
		`echo 'GSSAPIAuthentication no' >> /etc/ssh/sshd_config`,
		`grep -q '^Subsystem' /etc/ssh/sshd_config || echo 'Subsystem sftp /usr/libexec/sftp-server' >> /etc/ssh/sshd_config`,
		`mkdir -p /root/.ssh && chmod 700 /root/.ssh`,
		fmt.Sprintf("echo '%s' >> /root/.ssh/authorized_keys", pubKey),
		`chmod 600 /root/.ssh/authorized_keys`,
		`sysrc sshd_enable=YES ifconfig_DEFAULT=DHCP`,
		`service sshd start`,
	} {
		if err := sh(cmd); err != nil {
			return err
		}
	}
	if o.HasPassword {
		if err := sh(fmt.Sprintf("echo '%s' | pw usermod root -h 0", o.Password)); err != nil {
			return err
		}
	}

	sshCfg := kiassh.Config{
		Host:           "127.0.0.1",
		Port:           o.SSHPort,
		User:           "root",
		KeyPath:        keyPath,
		ConnectTimeout: 10 * time.Second,
	}
	client, err := kiassh.WaitReady(ctx, sshCfg, done, 5*time.Minute)
	if err != nil {
		return err
	}
	defer func() {
		if client != nil {
			_ = client.Close()
		}
	}()

	fmt.Fprintf(rt.Stdout, "[create-image] provisioning packages and kernel over SSH...\n")
	if o.KernelVersion != "" {
		if err := client.UploadFile(ctx, cfgPath, "/root/freebsd.config", 0o644); err != nil {
			return err
		}
	}
	script := BuildProvisionScript(o, kernConf)
	if err := client.RunWithStdin(ctx, "cat > /root/provision.sh", strings.NewReader(script), rt.Stdout, rt.Stderr); err != nil {
		return err
	}
	if err := client.Run(ctx, "sh /root/provision.sh", rt.Stdout, rt.Stderr); err != nil {
		return err
	}

	if o.KernelVersion != "" {
		fmt.Fprintf(rt.Stdout, "[create-image] rebooting into newly built kernel...\n")
		_ = client.Run(ctx, "/sbin/shutdown -r now", rt.Stdout, rt.Stderr)
		_ = client.Close()
		client = nil

		if _, err := cs.Expect(ctx, `login: `, 600*time.Second); err != nil {
			return err
		}
		client, err = kiassh.WaitReady(ctx, sshCfg, done, 5*time.Minute)
		if err != nil {
			return err
		}
		var outBuf bytes.Buffer
		if err := client.Run(ctx, "uname -a", &outBuf, rt.Stderr); err != nil {
			return err
		}
		fmt.Fprintf(rt.Stdout, "[create-image] uname: %s\n", strings.TrimSpace(outBuf.String()))
	}

	_ = client.Run(ctx, "/sbin/shutdown -p now", rt.Stdout, rt.Stderr)
	_ = client.Close()
	client = nil

	timer := time.NewTimer(300 * time.Second)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C:
		return proc.TimeoutError(fmt.Errorf("FreeBSD create-image VM did not power off within 300s"))
	case <-ctx.Done():
		return ctx.Err()
	}
}
