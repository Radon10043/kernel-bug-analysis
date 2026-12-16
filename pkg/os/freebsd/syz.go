package freebsd

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Radon10043/kia/pkg/image"
	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/qemu"
	kiassh "github.com/Radon10043/kia/pkg/ssh"
)

// SyzBuildOpts configures FreeBSD syzkaller target building inside a -snapshot VM.
type SyzBuildOpts struct {
	Image        string
	Key          string
	SyzkallerDir string
	Arch         string
	OutDir       string
	Jobs         int
	Mem          string
	SSHPort      int
	LogFile      string
	Proxy        string
	GoProxy      string
}

// BuildSyzTargetWithOpts boots a FreeBSD VM with -snapshot, syncs syzkaller
// source via USTAR tar over SSH, runs `gmake target`, and pulls back
// `bin/freebsd_<arch>/{syz-execprog,syz-executor}`.
func (t *Platform) BuildSyzTargetWithOpts(ctx context.Context, r *proc.Runner, o SyzBuildOpts) error {
	if o.Arch == "" {
		o.Arch = "amd64"
	}
	if o.Jobs <= 0 {
		o.Jobs = 8
	}
	if o.Mem == "" {
		o.Mem = "4G"
	}
	if !isRegularFile(o.Image) {
		return proc.UsageError("FreeBSD build image %q does not exist", o.Image)
	}
	if !isRegularFile(o.Key) {
		return proc.UsageError("FreeBSD SSH key %q does not exist", o.Key)
	}
	if !isRegularFile(filepath.Join(o.SyzkallerDir, "Makefile")) {
		return proc.UsageError("%q is not a syzkaller source tree (missing Makefile)", o.SyzkallerDir)
	}

	imgAbs, err := realPathAbs(o.Image)
	if err != nil {
		return err
	}
	keyAbs, err := realPathAbs(o.Key)
	if err != nil {
		return err
	}
	syzAbs, err := realPathAbs(o.SyzkallerDir)
	if err != nil {
		return err
	}

	outDir := o.OutDir
	if outDir == "" {
		outDir = filepath.Join(syzAbs, "bin")
	}
	outAbs, err := filepath.Abs(outDir)
	if err != nil {
		return err
	}
	targetName := "freebsd_" + o.Arch
	logPath := o.LogFile
	if logPath == "" {
		logPath = filepath.Join(outAbs, targetName+".console.log")
	}
	logAbs, err := filepath.Abs(logPath)
	if err != nil {
		return err
	}

	rev, date := syzGitRevision(syzAbs)

	sshPort := o.SSHPort
	if sshPort == 0 {
		if r != nil && r.DryRun {
			sshPort = 37331
		} else {
			sshPort, err = qemu.FreePort()
			if err != nil {
				return err
			}
		}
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
		"-hda", imgAbs,
		"-snapshot",
		"-net", "nic",
		"-net", fmt.Sprintf("user,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		"-display", "none",
		"-serial", "file:"+logAbs,
		"-monitor", "none",
	)

	remoteDir := "/root/syzkaller"
	buildLines := []string{"set -eux"}
	if o.Proxy != "" {
		buildLines = append(buildLines, fmt.Sprintf("export http_proxy=%s https_proxy=%s", o.Proxy, o.Proxy))
	}
	if o.GoProxy != "" {
		buildLines = append(buildLines, fmt.Sprintf("export GOPROXY=%s", o.GoProxy))
	}
	buildLines = append(buildLines,
		"cd "+remoteDir,
		fmt.Sprintf("gmake -j%d target REV=%s GITREVDATE=%s", o.Jobs, rev, date),
	)
	buildScript := strings.Join(buildLines, "\n") + "\n"

	if r != nil && r.DryRun {
		fmt.Fprintf(r.Stdout, "[dry-run] %s\n", proc.FormatCommand("qemu-system-x86_64", vmArgs))
		fmt.Fprintf(r.Stdout, "[dry-run] tar -C %s --format=ustar --exclude=./bin --exclude=./.git --exclude=./.descriptions -cf - . | ssh root@127.0.0.1:%d 'rm -rf %s && mkdir -p %s && tar -C %s -xf -'\n",
			syzAbs, sshPort, remoteDir, remoteDir, remoteDir)
		fmt.Fprintf(r.Stdout, "[dry-run] ssh root@127.0.0.1:%d 'gmake -j%d target REV=%s GITREVDATE=%s'\n", sshPort, o.Jobs, rev, date)
		fmt.Fprintf(r.Stdout, "[dry-run] ssh root@127.0.0.1:%d 'tar -C %s/bin -cf - %s' | tar -C %s -xf -\n", sshPort, remoteDir, targetName, outAbs)
		return nil
	}

	if err := os.MkdirAll(outAbs, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(logAbs), 0o755); err != nil {
		return err
	}

	rt := &platform.Runtime{Runner: r, Stdout: r.Stdout, Stderr: r.Stderr}
	vmProc, err := r.Start(ctx, proc.CmdSpec{
		Name: "qemu-system-x86_64",
		Args: vmArgs,
	})
	if err != nil {
		return fmt.Errorf("start FreeBSD build VM: %w", err)
	}
	vmDone := make(chan error, 1)
	go func() {
		vmDone <- vmProc.Err()
		close(vmDone)
	}()
	defer func() {
		_ = vmProc.Stop(3 * time.Second)
	}()

	client, err := kiassh.WaitReady(ctx, kiassh.Config{
		Host:           "127.0.0.1",
		Port:           sshPort,
		User:           "root",
		KeyPath:        keyAbs,
		ConnectTimeout: 10 * time.Second,
	}, vmDone, 10*time.Minute)
	if err != nil {
		return err
	}
	defer client.Close()

	excludes := []string{"./bin", "./.git", "./.descriptions"}
	if err := streamTarUpload(ctx, client, syzAbs, []string{"."}, excludes,
		fmt.Sprintf("rm -rf %s && mkdir -p %s && tar -C %s -xf -", remoteDir, remoteDir, remoteDir), rt); err != nil {
		return fmt.Errorf("upload syzkaller source: %w", err)
	}

	if err := client.RunWithStdin(ctx, "sh -s", strings.NewReader(buildScript), r.Stdout, r.Stderr); err != nil {
		return fmt.Errorf("remote gmake target failed: %w", err)
	}

	staging := filepath.Join(outAbs, "."+targetName+".tmp")
	_ = os.RemoveAll(staging)
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return err
	}
	if err := streamTarDownload(ctx, client, fmt.Sprintf("tar -C %s/bin -cf - %s", remoteDir, targetName), staging, r); err != nil {
		return fmt.Errorf("download bin/%s: %w", targetName, err)
	}

	for _, name := range []string{"syz-executor", "syz-execprog"} {
		p := filepath.Join(staging, targetName, name)
		if !isRegularFile(p) {
			return fmt.Errorf("%s is missing in build output", p)
		}
		ok, elfErr := image.IsELF(p)
		if elfErr != nil || !ok {
			return fmt.Errorf("%s is not a valid ELF file", p)
		}
	}

	dst := filepath.Join(outAbs, targetName)
	_ = os.RemoveAll(dst)
	if err := os.Rename(filepath.Join(staging, targetName), dst); err != nil {
		return err
	}
	_ = os.Remove(staging)
	fmt.Fprintf(r.Stdout, "[build-binary] %s is ready\n", dst)
	return nil
}

func streamTarDownload(ctx context.Context, client *kiassh.Client, remoteCmd, dstDir string, r *proc.Runner) error {
	tarCmd := exec.CommandContext(ctx, "tar", "-C", dstDir, "-xf", "-")
	tarCmd.Stdout = r.Stdout
	tarCmd.Stderr = r.Stderr
	tarIn, err := tarCmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := tarCmd.Start(); err != nil {
		return err
	}
	runErr := client.Run(ctx, remoteCmd, tarIn, r.Stderr)
	_ = tarIn.Close()
	if runErr != nil && tarCmd.Process != nil {
		_ = tarCmd.Process.Kill()
	}
	waitErr := tarCmd.Wait()
	if runErr != nil {
		return runErr
	}
	return waitErr
}

func syzGitRevision(src string) (rev, date string) {
	rev = "unknown"
	date = "19700101-000000"
	if out, err := exec.Command("git", "-C", src, "rev-parse", "HEAD").Output(); err == nil {
		rev = strings.TrimSpace(string(out))
		if diffOut, err := exec.Command("git", "-C", src, "diff", "--shortstat").Output(); err == nil && strings.TrimSpace(string(diffOut)) != "" {
			rev += "+"
		}
	}
	if out, err := exec.Command("git", "-C", src, "log", "-n", "1", "--format=%cd", "--date=format:%Y%m%d-%H%M%S").Output(); err == nil {
		date = strings.TrimSpace(string(out))
	}
	return rev, date
}
