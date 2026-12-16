package openbsd

import (
	"bytes"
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
)

// SyzBuildOpts configures OpenBSD syzkaller target building (offline hybrid:
// host Go cross-compile for syz-execprog + syz-make, native VM C++ compile for syz-executor).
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

// ParseSyzMakeOutput extracts exported KEY=VALUE settings printed by `syz-make`.
func ParseSyzMakeOutput(raw string) map[string]string {
	out := map[string]string{}
	normalized := strings.ReplaceAll(raw, `\n`, "\n")
	for _, line := range strings.Split(normalized, "\n") {
		s := strings.TrimSpace(line)
		if !strings.HasPrefix(s, "export ") {
			continue
		}
		kv := strings.TrimPrefix(s, "export ")
		idx := strings.IndexByte(kv, '=')
		if idx < 0 {
			continue
		}
		out[strings.TrimSpace(kv[:idx])] = strings.TrimSpace(kv[idx+1:])
	}
	return out
}

func runBuildSyzTarget(ctx context.Context, r *proc.Runner, o *SyzBuildOpts) error {
	arch, err := normalizeOpenBSDArch(o.Arch)
	if err != nil {
		return err
	}
	if o.Jobs <= 0 {
		o.Jobs = 2
	}
	if o.Mem == "" {
		o.Mem = "2G"
	}
	if !isRegularFile(o.Image) {
		return proc.UsageError("OpenBSD build image %q does not exist", o.Image)
	}
	if !isRegularFile(o.Key) {
		return proc.UsageError("OpenBSD SSH key %q does not exist", o.Key)
	}
	if !isRegularFile(filepath.Join(o.SyzkallerDir, "Makefile")) {
		return proc.UsageError("%q is not a syzkaller source tree", o.SyzkallerDir)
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
	targetName := "openbsd_" + arch
	logPath := o.LogFile
	if logPath == "" {
		logPath = filepath.Join(outAbs, targetName+".console.log")
	}
	logAbs, err := filepath.Abs(logPath)
	if err != nil {
		return err
	}

	rev, date := syzGitRevision(syzAbs)
	hostOS := runtime.GOOS
	if out, err := exec.Command("go", "env", "GOHOSTOS").Output(); err == nil && strings.TrimSpace(string(out)) != "" {
		hostOS = strings.TrimSpace(string(out))
	}

	sshPort := o.SSHPort
	if sshPort == 0 {
		if r != nil && r.DryRun {
			sshPort = 56736
		} else {
			sshPort, err = qemu.FreePort()
			if err != nil {
				return err
			}
		}
	}

	enableKVM := qemu.KVMAvailable("x86_64")
	vmArgs := BuildHelperVMArgs(imgAbs, o.Mem, o.Jobs, sshPort, logAbs, enableKVM, true, false)

	remoteDir := "/root/syzkaller"
	ldflags := fmt.Sprintf(
		"-s -w -X github.com/google/syzkaller/prog.GitRevision=%s -X github.com/google/syzkaller/prog.gitRevisionDate=%s",
		rev, date,
	)

	if r != nil && r.DryRun {
		fmt.Fprintf(r.Stdout, "[dry-run] make -C %s descriptions\n", syzAbs)
		fmt.Fprintf(r.Stdout, "[dry-run] CGO_ENABLED=0 GOOS=openbsd GOARCH=%s go -C %s build -ldflags=%q ./tools/syz-execprog & ./tools/syz-make\n",
			arch, syzAbs, ldflags)
		fmt.Fprintf(r.Stdout, "[dry-run] %s\n", proc.FormatCommand("qemu-system-x86_64", vmArgs))
		fmt.Fprintf(r.Stdout, "[dry-run] upload executor/, pkg/flatrpc/, syz-make -> %s; compile syz-executor; download -> %s/%s\n",
			remoteDir, outAbs, targetName)
		return nil
	}

	if err := r.Run(ctx, proc.CmdSpec{
		Name:   "make",
		Args:   []string{"-C", syzAbs, "descriptions"},
		Stdout: r.Stdout,
		Stderr: r.Stderr,
	}); err != nil {
		return fmt.Errorf("make descriptions: %w", err)
	}

	if err := os.MkdirAll(outAbs, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(logAbs), 0o755); err != nil {
		return err
	}

	staging := filepath.Join(outAbs, "."+targetName+".tmp")
	_ = os.RemoveAll(staging)
	if err := os.MkdirAll(filepath.Join(staging, targetName), 0o755); err != nil {
		return err
	}

	tmpDir, err := os.MkdirTemp("", "kia-openbsd-syz-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	syzMakeBin := filepath.Join(tmpDir, "syz-make")
	execprogDst := filepath.Join(staging, targetName, "syz-execprog")
	goEnv := []string{
		"CGO_ENABLED=0",
		"GOOS=openbsd",
		"GOARCH=" + arch,
	}
	if o.GoProxy != "" {
		goEnv = append(goEnv, "GOPROXY="+o.GoProxy)
	}

	fmt.Fprintf(r.Stdout, "[build-binary] cross-compiling OpenBSD syz-execprog and syz-make on host...\n")
	if err := r.Run(ctx, proc.CmdSpec{
		Name:   "go",
		Args:   []string{"-C", syzAbs, "build", "-ldflags=" + ldflags, "-o", execprogDst, "./tools/syz-execprog"},
		Env:    goEnv,
		Stdout: r.Stdout,
		Stderr: r.Stderr,
	}); err != nil {
		return fmt.Errorf("cross-build openbsd syz-execprog: %w", err)
	}
	if err := r.Run(ctx, proc.CmdSpec{
		Name:   "go",
		Args:   []string{"-C", syzAbs, "build", "-ldflags=-s -w", "-o", syzMakeBin, "./tools/syz-make"},
		Env:    goEnv,
		Stdout: r.Stdout,
		Stderr: r.Stderr,
	}); err != nil {
		return fmt.Errorf("cross-build openbsd syz-make: %w", err)
	}

	rt := &platform.Runtime{Runner: r, Stdout: r.Stdout, Stderr: r.Stderr}
	fmt.Fprintf(r.Stdout, "[build-binary] booting OpenBSD -snapshot VM for syz-executor compile (port %d)...\n", sshPort)
	vmProc, err := r.Start(ctx, proc.CmdSpec{
		Name: "qemu-system-x86_64",
		Args: vmArgs,
	})
	if err != nil {
		return fmt.Errorf("start OpenBSD syz build VM: %w", err)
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

	remoteUnpack := fmt.Sprintf("rm -rf %s && mkdir -p %s && tar -C %s -xf -", remoteDir, remoteDir, remoteDir)
	if err := streamTarUpload(ctx, client, syzAbs, nil, []string{"executor", "pkg/flatrpc"}, remoteUnpack, rt); err != nil {
		return fmt.Errorf("upload executor sources: %w", err)
	}
	if err := uploadFileStream(ctx, client, syzMakeBin, remoteDir+"/syz-make", r.Stderr); err != nil {
		return fmt.Errorf("upload syz-make: %w", err)
	}

	var probeOut bytes.Buffer
	probeCmd := fmt.Sprintf(
		"export PATH=/sbin:/usr/sbin:/bin:/usr/bin:/usr/local/bin:$PATH; . /root/.profile 2>/dev/null || true; "+
			"cd %s && chmod +x ./syz-make && HOSTOS=%s TARGETOS=openbsd TARGETARCH=%s ./syz-make",
		remoteDir, shellQuoteArg(hostOS), arch,
	)
	if err := client.Run(ctx, probeCmd, &probeOut, r.Stderr); err != nil {
		return fmt.Errorf("probe OpenBSD C++ flags via syz-make: %w", err)
	}
	mk := ParseSyzMakeOutput(probeOut.String())
	if mk["SYZERROR"] != "" {
		return fmt.Errorf("syz-make failed: %s", mk["SYZERROR"])
	}
	if mk["NO_CROSS_COMPILER"] != "" {
		return fmt.Errorf("OpenBSD compiler check failed: %s", mk["NO_CROSS_COMPILER"])
	}
	cxx := mk["CXX"]
	if cxx == "" {
		cxx = "c++"
	}
	cxxFlags := mk["ADDCXXFLAGS"]

	compileCmd := fmt.Sprintf(
		"export PATH=/sbin:/usr/sbin:/bin:/usr/bin:/usr/local/bin:$PATH; . /root/.profile 2>/dev/null || true; "+
			"set -eux; cd %s && mkdir -p ./bin/%s && "+
			"%s -o ./bin/%s/syz-executor executor/executor.cc %s -DGOOS_openbsd=1 -DGOARCH_%s=1 -DHOSTGOOS_%s=1 -DGIT_REVISION='\"%s\"'",
		remoteDir, targetName, shellQuoteArg(cxx), targetName, cxxFlags, arch, hostOS, rev,
	)
	if err := client.Run(ctx, compileCmd, r.Stdout, r.Stderr); err != nil {
		return fmt.Errorf("compile syz-executor in OpenBSD VM: %w", err)
	}

	executorDst := filepath.Join(staging, targetName, "syz-executor")
	if err := downloadFileStream(ctx, client, fmt.Sprintf("%s/bin/%s/syz-executor", remoteDir, targetName), executorDst, r.Stderr); err != nil {
		return fmt.Errorf("download syz-executor: %w", err)
	}
	if err := os.Chmod(executorDst, 0o755); err != nil {
		return err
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
