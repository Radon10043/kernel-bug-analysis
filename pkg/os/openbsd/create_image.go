package openbsd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/qemu"
	kiassh "github.com/Radon10043/kia/pkg/ssh"
	"github.com/spf13/cobra"
)

var (
	openBSDVerRe    = regexp.MustCompile(`^\d+\.\d+$`)
	openBSDCommitRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

	openBSDISOMirrors = []string{
		"https://cdn.openbsd.org/pub/OpenBSD/%s/amd64/%s",
		"https://ftp.eu.openbsd.org/pub/OpenBSD/%s/amd64/%s",
		"https://artfiles.org/openbsd/%s/amd64/%s",
	}

	openBSDLLVMBranch = map[string]string{
		"7.8": "19",
		"7.9": "19",
		"8.0": "22",
	}

	openBSDPackages = []string{
		"wget", "bash", "curl", "git", "fastfetch", "go", "gmake",
		"ccache", "sqlite3", "bear", "py3-pip", "gdb", "cmake",
	}

	openBSDBinaries = []string{
		"wget", "bash", "curl", "git", "vim", "fastfetch", "go", "gmake",
		"ccache", "sqlite3", "bear", "python3", "pip3", "egdb", "cmake",
	}

	openBSDDisklabel = []string{
		"/ 1G-* 100%",
		"swap 16G",
	}
)

// CreateImageOpts holds all flags for `kia create-image openbsd`.
type CreateImageOpts struct {
	OutDir       string
	ImageVersion string
	KernelCommit string
	KernelRepo   string
	Config       string
	KernConf     string
	Name         string
	Jobs         int
	Mem          string
	SSHPort      int
	Size         string
	InstallURL   string
	Proxy        string
	Password     string
	Force        bool
	KVM          bool
	NoKVM        bool
}

func (t *Platform) newCreateImageCommand(rt *platform.Runtime) *cobra.Command {
	o := &CreateImageOpts{}
	defaultJobs := runtime.NumCPU()
	if defaultJobs < 1 {
		defaultJobs = 2
	}
	cmd := &cobra.Command{
		Use:   "openbsd [flags]",
		Short: "Create an unattended OpenBSD QCOW2 VM image and SSH keypair",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return t.runCreateImage(cmd.Context(), rt, o)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"output-dir": "outdir",
		"port":       "ssh-port",
		"smp":        "jobs",
	}))
	fs.StringVar(&o.OutDir, "outdir", "", "directory for output QCOW2 image and SSH key (alias: -output-dir)")
	fs.StringVar(&o.ImageVersion, "image-version", "", "OpenBSD installer release X.Y (e.g. 8.0 or 7.9, required)")
	fs.StringVar(&o.KernelCommit, "kernel-commit", "", "optional full 40-hex commit hash of openbsd/src to build inside VM")
	fs.StringVar(&o.KernelRepo, "kernel-repo", "", "local OpenBSD git repo to export -kernel-commit from")
	fs.StringVar(&o.Config, "config", "", "kernel config used with -kernel-commit")
	fs.StringVar(&o.KernConf, "kernconf", "SYZKALLER", "kernel config name under sys/arch/amd64/conf")
	fs.StringVar(&o.Name, "name", "", "output image base name (default: openbsd or first 8 chars of -kernel-commit)")
	fs.IntVar(&o.Jobs, "jobs", defaultJobs, "VM vCPUs and parallel build jobs (alias: -smp)")
	fs.StringVar(&o.Mem, "mem", "4G", "VM memory (e.g. 4G)")
	fs.IntVar(&o.SSHPort, "ssh-port", 6736, "host SSH port during provisioning (alias: -port)")
	fs.StringVar(&o.Size, "size", "100G", "QCOW2 virtual disk size (e.g. 100G)")
	fs.StringVar(&o.InstallURL, "installurl", "https://mirrors.aliyun.com/openbsd/", "OpenBSD pkg_add mirror URL")
	fs.StringVar(&o.Proxy, "proxy", "", "HTTP(S) proxy inside VM (e.g. http://10.0.2.2:7890)")
	fs.StringVar(&o.Password, "password", "", "root password inside VM (default: disabled, SSH key only)")
	fs.BoolVar(&o.Force, "force", false, "recreate output image if it already exists")
	fs.BoolVar(&o.KVM, "kvm", false, "force KVM acceleration")
	fs.BoolVar(&o.NoKVM, "no-kvm", false, "force TCG software emulation")
	return cmd
}

func (t *Platform) runCreateImage(ctx context.Context, rt *platform.Runtime, o *CreateImageOpts) error {
	if o.KVM && o.NoKVM {
		return proc.UsageError("-kvm and -no-kvm cannot both be specified")
	}
	if !openBSDVerRe.MatchString(o.ImageVersion) {
		return proc.UsageError("-image-version must be X.Y (e.g. 8.0 or 7.9, got %q)", o.ImageVersion)
	}
	if o.Jobs <= 0 {
		return proc.UsageError("-jobs must be positive (got %d)", o.Jobs)
	}

	paths := t.DefaultPaths(rt.Workspace)
	outDir := o.OutDir
	if outDir == "" {
		outDir = filepath.Dir(paths.ImagePath)
	}
	outAbs, err := filepath.Abs(outDir)
	if err != nil {
		return err
	}

	cfgPath := o.Config
	if cfgPath == "" {
		cfgPath = paths.ConfigFile
	}
	if o.KernelCommit != "" {
		if !openBSDCommitRe.MatchString(o.KernelCommit) {
			return proc.UsageError("-kernel-commit must be a full 40-hex commit hash (got %q)", o.KernelCommit)
		}
		if !isRegularFile(cfgPath) {
			return proc.UsageError("kernel config %q does not exist", cfgPath)
		}
	}
	if o.KernelRepo != "" {
		if o.KernelCommit == "" {
			return proc.UsageError("-kernel-repo requires -kernel-commit")
		}
		if !isDir(o.KernelRepo) {
			return proc.UsageError("-kernel-repo %q does not exist", o.KernelRepo)
		}
	}

	targetName := o.Name
	if targetName == "" {
		if o.KernelCommit != "" {
			targetName = o.KernelCommit[:8]
		} else {
			targetName = "openbsd"
		}
	}
	imgPath := filepath.Join(outAbs, targetName+".qcow2")
	keyPath := filepath.Join(outAbs, "openbsd.id_rsa")
	isoName := "install" + strings.ReplaceAll(o.ImageVersion, ".", "") + ".iso"
	isoPath := filepath.Join(outAbs, isoName)
	logPath := filepath.Join(outAbs, targetName+".console.log")

	enableKVM := qemu.KVMAvailable("x86_64")
	if o.KVM {
		enableKVM = true
	} else if o.NoKVM {
		enableKVM = false
	}

	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] create-image openbsd: version=%s out=%s key=%s iso=%s\n",
			o.ImageVersion, imgPath, keyPath, isoPath)
		fmt.Fprintf(rt.Stdout, "[dry-run] qemu-img create -f qcow2 %s.tmp %s\n", imgPath, o.Size)
		fmt.Fprintf(rt.Stdout, "[dry-run] drive unattended serial installer (up to 3 attempts) + SSH provisioning (port %d)\n", o.SSHPort)
		return nil
	}

	for _, tool := range []string{"qemu-system-x86_64", "qemu-img", "ssh-keygen"} {
		if _, err := exec.LookPath(tool); err != nil {
			return proc.UsageError("required tool %q not found in PATH", tool)
		}
	}
	if o.KernelRepo != "" {
		if err := rt.Runner.Run(ctx, proc.CmdSpec{
			Name: "git",
			Args: []string{"-C", o.KernelRepo, "cat-file", "-e", o.KernelCommit + "^{commit}"},
		}); err != nil {
			return proc.UsageError("commit %q not found in %q", o.KernelCommit, o.KernelRepo)
		}
	}

	if err := os.MkdirAll(outAbs, 0o755); err != nil {
		return err
	}
	if isRegularFile(imgPath) {
		if !o.Force {
			fmt.Fprintf(rt.Stdout, "[create-image] %s already exists, skipping (pass -force to recreate)\n", imgPath)
			return nil
		}
		if err := os.Remove(imgPath); err != nil {
			return err
		}
	}

	if !isRegularFile(keyPath) {
		if err := rt.Runner.Run(ctx, proc.CmdSpec{
			Name:   "ssh-keygen",
			Args:   []string{"-t", "rsa", "-f", keyPath, "-N", ""},
			Stdout: rt.Stdout,
			Stderr: rt.Stderr,
		}); err != nil {
			return fmt.Errorf("generate ssh key: %w", err)
		}
	}
	pubBytes, err := os.ReadFile(keyPath + ".pub")
	if err != nil {
		return fmt.Errorf("read ssh public key %q: %w", keyPath+".pub", err)
	}
	pubKey := strings.TrimSpace(string(pubBytes))

	if err := fetchOpenBSDISO(ctx, isoPath, o.ImageVersion, isoName, rt.Stdout); err != nil {
		return err
	}

	tmpImg := imgPath + ".tmp"
	_ = os.Remove(logPath)

	var installErr error
	for attempt := 1; attempt <= 3; attempt++ {
		_ = os.Remove(tmpImg)
		if err := rt.Runner.Run(ctx, proc.CmdSpec{
			Name:   "qemu-img",
			Args:   []string{"create", "-f", "qcow2", tmpImg, o.Size},
			Stdout: rt.Stdout,
			Stderr: rt.Stderr,
		}); err != nil {
			return err
		}
		installErr = runOpenBSDConsoleInstall(ctx, tmpImg, isoPath, pubKey, o, logPath, enableKVM, rt.Stdout)
		if installErr == nil {
			break
		}
		fmt.Fprintf(rt.Stderr, "[create-image] installation attempt %d/3 failed (%v)\n", attempt, installErr)
	}
	if installErr != nil {
		return fmt.Errorf("OpenBSD unattended install failed after 3 attempts (see %s): %w", logPath, installErr)
	}

	fmt.Fprintf(rt.Stdout, "[create-image] booting installed OpenBSD system for SSH provisioning...\n")
	if err := provisionOpenBSDImage(ctx, tmpImg, keyPath, cfgPath, o, logPath, enableKVM, rt); err != nil {
		return fmt.Errorf("provision OpenBSD image (kept at %s, log %s): %w", tmpImg, logPath, err)
	}

	if err := os.Rename(tmpImg, imgPath); err != nil {
		return err
	}
	fmt.Fprintf(rt.Stdout, "[create-image] %s is ready\n", imgPath)
	return nil
}

func fetchOpenBSDISO(ctx context.Context, dstPath, rel, isoName string, out io.Writer) error {
	if isRegularFile(dstPath) {
		return nil
	}
	client := &http.Client{Timeout: 30 * time.Minute}
	partPath := dstPath + ".part"
	var lastErr error

	for _, tmpl := range openBSDISOMirrors {
		u := fmt.Sprintf(tmpl, rel, isoName)
		fmt.Fprintf(out, "[create-image] downloading %s...\n", u)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			lastErr = err
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("HTTP %d from %s", resp.StatusCode, u)
			_ = resp.Body.Close()
			continue
		}
		f, err := os.Create(partPath)
		if err != nil {
			_ = resp.Body.Close()
			return err
		}
		_, copyErr := io.Copy(f, resp.Body)
		_ = resp.Body.Close()
		closeErr := f.Close()
		if copyErr != nil {
			_ = os.Remove(partPath)
			lastErr = copyErr
			continue
		}
		if closeErr != nil {
			_ = os.Remove(partPath)
			lastErr = closeErr
			continue
		}
		return os.Rename(partPath, dstPath)
	}
	return fmt.Errorf("failed to download %s from all mirrors: %w", isoName, lastErr)
}

func openBSDResponseFile(pubKey, password string) []string {
	pw := password
	if pw == "" {
		pw = "*************"
	}
	return []string{
		"System hostname = openbsd",
		"Password for root account = " + pw,
		"Public ssh key for root account = " + pubKey,
		"Allow root ssh login = yes",
		"Change the default console to com0 = yes",
		"Setup a user = no",
		"URL to autopartitioning template for disklabel = file:/tmp/disklabel",
		"Location of sets = cd0",
		"Directory does not contain SHA256.sig. Continue without verification = yes",
	}
}

func buildConsoleVMArgs(imgPath string, o *CreateImageOpts, enableKVM bool, extra ...string) []string {
	args := []string{}
	if enableKVM {
		args = append(args, "-enable-kvm", "-cpu", "host,migratable=off")
	} else {
		args = append(args, "-cpu", "qemu64,+smep,+smap")
	}
	args = append(args,
		"-m", o.Mem,
		"-smp", fmt.Sprintf("%d", o.Jobs),
		"-device", "virtio-rng-pci",
		"-device", "virtio-net-pci,netdev=net0",
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", o.SSHPort),
		"-drive", fmt.Sprintf("file=%s,format=qcow2", imgPath),
		"-nographic",
		"-serial", "stdio",
		"-monitor", "none",
	)
	args = append(args, extra...)
	return args
}

type consoleVM struct {
	cmd     *exec.Cmd
	sess    *qemu.ConsoleSession
	logFile *os.File
	done    chan error
}

func startConsoleVM(ctx context.Context, args []string, logPath string) (*consoleVM, error) {
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	c := exec.CommandContext(ctx, "qemu-system-x86_64", args...)
	stdin, err := c.StdinPipe()
	if err != nil {
		_ = lf.Close()
		return nil, err
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		_ = lf.Close()
		return nil, err
	}
	c.Stdout = pw
	c.Stderr = pw
	if err := c.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		_ = lf.Close()
		return nil, err
	}
	_ = pw.Close()

	sess := qemu.NewConsoleSession(stdin, pr, lf)
	done := make(chan error, 1)
	go func() {
		done <- c.Wait()
		_ = pr.Close()
		close(done)
	}()
	return &consoleVM{cmd: c, sess: sess, logFile: lf, done: done}, nil
}

func (v *consoleVM) WaitExit(timeout time.Duration) error {
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-v.done:
		return nil
	case <-t.C:
		return proc.TimeoutError(fmt.Errorf("OpenBSD VM did not exit within %s", timeout))
	}
}

func (v *consoleVM) Kill() {
	if v.cmd != nil && v.cmd.Process != nil {
		_ = v.cmd.Process.Kill()
		<-v.done
	}
	if v.logFile != nil {
		_ = v.logFile.Close()
	}
}

func runOpenBSDConsoleInstall(ctx context.Context, imgPath, isoPath, pubKey string, o *CreateImageOpts, logPath string, enableKVM bool, out io.Writer) error {
	args := buildConsoleVMArgs(imgPath, o, enableKVM, "-cdrom", isoPath, "-boot", "d", "-no-reboot")
	vm, err := startConsoleVM(ctx, args, logPath)
	if err != nil {
		return err
	}
	defer vm.Kill()

	fmt.Fprintf(out, "[create-image] waiting for OpenBSD installer boot> prompt...\n")
	if _, err := vm.sess.Expect(ctx, `boot> `, 2*time.Minute); err != nil {
		return err
	}
	if err := vm.sess.Send(ctx, "set tty com0\r"); err != nil {
		return err
	}
	if _, err := vm.sess.Expect(ctx, `boot> `, 30*time.Second); err != nil {
		return err
	}
	if err := vm.sess.Send(ctx, "boot\r"); err != nil {
		return err
	}
	if _, err := vm.sess.Expect(ctx, `\(S\)hell\? `, 5*time.Minute); err != nil {
		return err
	}
	if err := vm.sess.Send(ctx, "S\r"); err != nil {
		return err
	}
	if _, err := vm.sess.Expect(ctx, `# $`, 30*time.Second); err != nil {
		return err
	}

	fmt.Fprintf(out, "[create-image] writing autoinstall response file...\n")
	if err := vm.sess.RunShell(ctx, "stty -echo; true", 30*time.Second); err != nil {
		return err
	}
	for _, spec := range []struct {
		path  string
		lines []string
	}{
		{"/tmp/disklabel", openBSDDisklabel},
		{"/tmp/install.conf", openBSDResponseFile(pubKey, o.Password)},
	} {
		for _, line := range spec.lines {
			if err := vm.sess.RunShell(ctx, fmt.Sprintf("echo %s >> %s", shellQuoteArg(line), spec.path), 30*time.Second); err != nil {
				return err
			}
		}
	}
	if err := vm.sess.RunShell(ctx, "chmod 644 /tmp/disklabel", 30*time.Second); err != nil {
		return err
	}

	fmt.Fprintf(out, "[create-image] running unattended OpenBSD set installation...\n")
	if err := vm.sess.RunShell(ctx, "install -af /tmp/install.conf", 30*time.Minute); err != nil {
		return err
	}
	if err := vm.sess.Send(ctx, "reboot\r"); err != nil {
		return err
	}
	return vm.WaitExit(2 * time.Minute)
}

func buildProvisionScript(o *CreateImageOpts) string {
	llvm := openBSDLLVMBranch[o.ImageVersion]
	if llvm == "" {
		llvm = "22"
	}
	pkgs := append(append([]string{}, openBSDPackages...), "llvm%"+llvm)
	bins := append(append([]string{}, openBSDBinaries...), "clang-"+llvm)

	lines := []string{
		"export PATH=/sbin:/usr/sbin:/bin:/usr/bin:/usr/local/bin:$PATH",
		"set -eux",
	}
	if o.Proxy != "" {
		lines = append(lines,
			fmt.Sprintf("echo 'export http_proxy=%s' >> /root/.profile", o.Proxy),
			fmt.Sprintf("echo 'export https_proxy=%s' >> /root/.profile", o.Proxy),
			fmt.Sprintf("export http_proxy=%s https_proxy=%s", o.Proxy, o.Proxy),
		)
	}
	lines = append(lines,
		fmt.Sprintf("echo %s > /etc/installurl", shellQuoteArg(o.InstallURL)),
		"pkg_add -I "+strings.Join(pkgs, " "),
		"pkg_add -I vim--no_x11",
		"command -v vim || pkg_add -I vim--",
		"for c in "+strings.Join(bins, " ")+"; do command -v $c; done",
		"echo 'export PATH=/root/go/bin:$PATH' >> /root/.profile",
		"(cd /dev && for i in $(jot - 0 31); do [ -e tap$i ] || sh MAKEDEV tap$i; done)",
		"touch /etc/sysctl.conf",
		"grep -v -E '^ddb\\.(max_width|max_line)=' /etc/sysctl.conf > /etc/sysctl.conf.new || true",
		"printf 'ddb.max_width=0\\nddb.max_line=0\\n' >> /etc/sysctl.conf.new",
		"mv -f /etc/sysctl.conf.new /etc/sysctl.conf",
	)
	if o.KernelCommit != "" {
		src := "/root/openbsd-" + o.KernelCommit[:8]
		if o.KernelRepo == "" {
			lines = append(lines,
				fmt.Sprintf("mkdir -p %s && cd %s", src, src),
				"git init .",
				"git remote add origin https://github.com/openbsd/src",
				fmt.Sprintf("git fetch --depth 1 origin %s", o.KernelCommit),
				"git checkout FETCH_HEAD",
			)
		} else {
			lines = append(lines, "cd "+src)
		}
		lines = append(lines,
			fmt.Sprintf("cp /root/openbsd.config sys/arch/amd64/conf/%s", o.KernConf),
			fmt.Sprintf("cd sys/arch/amd64/conf && config %s", o.KernConf),
			fmt.Sprintf("cd ../compile/%s", o.KernConf),
			fmt.Sprintf("make depend && make -j%d && make install", o.Jobs),
		)
	}
	return strings.Join(lines, "\n") + "\n"
}

func provisionOpenBSDImage(ctx context.Context, imgPath, keyPath, cfgPath string, o *CreateImageOpts, logPath string, enableKVM bool, rt *platform.Runtime) error {
	args := buildConsoleVMArgs(imgPath, o, enableKVM)
	vm, err := startConsoleVM(ctx, args, logPath)
	if err != nil {
		return err
	}
	defer vm.Kill()

	if _, err := vm.sess.Expect(ctx, `login: `, 10*time.Minute); err != nil {
		return err
	}

	client, err := kiassh.WaitReady(ctx, kiassh.Config{
		Host:           "127.0.0.1",
		Port:           o.SSHPort,
		User:           "root",
		KeyPath:        keyPath,
		ConnectTimeout: 10 * time.Second,
	}, vm.done, 5*time.Minute)
	if err != nil {
		return err
	}
	defer client.Close()

	if o.KernelCommit != "" {
		if err := uploadFileStream(ctx, client, cfgPath, "/root/openbsd.config", rt.Stderr); err != nil {
			return err
		}
		if o.KernelRepo != "" {
			src := "/root/openbsd-" + o.KernelCommit[:8]
			gitCmd := exec.CommandContext(ctx, "git", "-C", o.KernelRepo, "archive", "--format=tar.gz", o.KernelCommit+"^{tree}")
			gitCmd.Stderr = rt.Stderr
			stdout, err := gitCmd.StdoutPipe()
			if err != nil {
				return err
			}
			if err := gitCmd.Start(); err != nil {
				return err
			}
			remoteUnpack := fmt.Sprintf("rm -rf %s && mkdir -p %s && tar -C %s -xzf -", src, src, src)
			runErr := client.RunWithStdin(ctx, remoteUnpack, stdout, rt.Stdout, rt.Stderr)
			_ = stdout.Close()
			if runErr != nil && gitCmd.Process != nil {
				_ = gitCmd.Process.Kill()
			}
			waitErr := gitCmd.Wait()
			if runErr != nil {
				return runErr
			}
			if waitErr != nil {
				return waitErr
			}
		}
	}

	script := buildProvisionScript(o)
	if err := client.RunWithStdin(ctx, "cat > /root/provision.sh", strings.NewReader(script), rt.Stdout, rt.Stderr); err != nil {
		return err
	}
	if err := client.Run(ctx, "sh /root/provision.sh", rt.Stdout, rt.Stderr); err != nil {
		return err
	}

	if o.KernelCommit != "" {
		fmt.Fprintf(rt.Stdout, "[create-image] rebooting into newly built OpenBSD kernel...\n")
		_ = client.Run(ctx, "/sbin/reboot", rt.Stdout, rt.Stderr)
		_ = client.Close()
		if _, err := vm.sess.Expect(ctx, `login: `, 10*time.Minute); err != nil {
			return err
		}
		client, err = kiassh.WaitReady(ctx, kiassh.Config{
			Host:           "127.0.0.1",
			Port:           o.SSHPort,
			User:           "root",
			KeyPath:        keyPath,
			ConnectTimeout: 10 * time.Second,
		}, vm.done, 5*time.Minute)
		if err != nil {
			return err
		}
		defer client.Close()
	}

	var unameBuf bytes.Buffer
	if err := client.Run(ctx, "uname -a", &unameBuf, rt.Stderr); err == nil {
		fmt.Fprintf(rt.Stdout, "[create-image] uname: %s\n", strings.TrimSpace(unameBuf.String()))
	}

	_ = client.Run(ctx, "/sbin/shutdown -p now", rt.Stdout, rt.Stderr)
	_ = client.Close()
	return vm.WaitExit(5 * time.Minute)
}
