package asterinas

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/repro"
	kiassh "github.com/Radon10043/kia/pkg/ssh"
	"github.com/Radon10043/kia/pkg/syz"
	"github.com/google/shlex"
	"github.com/spf13/cobra"
)

// ExecOpts holds all flags for `kia exec asterinas`.
type ExecOpts struct {
	File         string
	Mode         string
	SSHPort      int
	Host         string
	Key          string
	TimeoutSec   int
	CC           string
	CFlags       string
	Dynamic      bool
	Binary       bool
	ViaC         bool
	Procs        int
	Repeat       int
	Sandbox      string
	Enable       string
	Disable      string
	Threaded     bool
	NoThreaded   bool
	NoHeaderOpts bool
	SkipUpload   bool
	SyzkallerDir string
}

func (t *Platform) newExecCommand(rt *platform.Runtime) *cobra.Command {
	ports := t.DefaultPorts()
	o := &ExecOpts{}
	cmd := &cobra.Command{
		Use:   "asterinas [flags] [file] [-- extra-args...]",
		Short: "Compile or upload and run a C, ELF, or .syz reproducer inside an Asterinas VM",
		RunE: func(cmd *cobra.Command, args []string) error {
			return t.runExec(cmd, rt, o, args)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"port": "ssh-port",
	}))
	fs.StringVar(&o.File, "file", "", "path to C source, ELF binary, or .syz/.prog reproducer")
	fs.StringVar(&o.Mode, "mode", "auto", "input mode: auto, c, syz, or binary")
	fs.IntVar(&o.SSHPort, "ssh-port", ports.SSH, "forwarded SSH port (alias: -port)")
	fs.StringVar(&o.Host, "host", "127.0.0.1", "SSH target host")
	fs.StringVar(&o.Key, "key", "", "SSH private key path")
	fs.IntVar(&o.TimeoutSec, "timeout", 0, "optional execution timeout in seconds (0 disables)")
	fs.StringVar(&o.CC, "cc", "gcc", "host C compiler (Asterinas builds static Linux x86_64 binaries on host)")
	fs.StringVar(&o.CFlags, "cflags", "", "extra C compiler flags (base: -O2 -pthread -static)")
	fs.BoolVar(&o.Dynamic, "dynamic", false, "link dynamically instead of -static")
	fs.BoolVar(&o.Binary, "binary", false, "shorthand for -mode binary")
	fs.BoolVar(&o.ViaC, "via-c", false, "convert .syz/.prog with syz-prog2c and compile statically on host")
	fs.IntVar(&o.Procs, "procs", 8, "parallel processes for syz mode")
	fs.IntVar(&o.Repeat, "repeat", 0, "repeat count for syz mode (0 = infinite)")
	fs.StringVar(&o.Sandbox, "sandbox", "none", "sandbox mode for syz mode")
	fs.StringVar(&o.Enable, "enable", "none", "syz-execprog / syz-prog2c -enable feature list")
	fs.StringVar(&o.Disable, "disable", "", "syz-execprog / syz-prog2c -disable feature list")
	fs.BoolVar(&o.Threaded, "threaded", false, "enable threaded mode")
	fs.BoolVar(&o.NoThreaded, "no-threaded", false, "disable threaded mode")
	fs.BoolVar(&o.NoHeaderOpts, "no-header-opts", false, "ignore '# {...}' options comment in input program")
	fs.BoolVar(&o.SkipUpload, "skip-upload", false, "reuse /tmp/syz-execprog and /tmp/syz-executor already in VM")
	fs.StringVar(&o.SyzkallerDir, "syzkaller", "", "syzkaller checkout directory")
	return cmd
}

func (t *Platform) runExec(cmd *cobra.Command, rt *platform.Runtime, o *ExecOpts, args []string) error {
	fs := cmd.Flags()
	dashIdx := cmd.ArgsLenAtDash()
	var positional, extraArgs []string
	if dashIdx >= 0 {
		positional = args[:dashIdx]
		extraArgs = args[dashIdx:]
	} else {
		positional = args
	}

	filePath := o.File
	if len(positional) > 1 {
		return proc.UsageError("expected at most 1 positional file argument, got %d", len(positional))
	}
	if len(positional) == 1 {
		if filePath != "" {
			return proc.UsageError("cannot specify both -file and a positional file argument")
		}
		filePath = positional[0]
	}

	if o.Threaded && o.NoThreaded {
		return proc.UsageError("-threaded and -no-threaded cannot both be specified")
	}
	if o.TimeoutSec < 0 {
		return proc.UsageError("-timeout must be non-negative (got %d)", o.TimeoutSec)
	}

	cOnlyFlags := fs.Changed("cc") || fs.Changed("cflags") || o.Dynamic
	syzOnlyFlags := o.ViaC || fs.Changed("procs") || fs.Changed("repeat") || fs.Changed("sandbox") ||
		fs.Changed("enable") || fs.Changed("disable") || o.Threaded || o.NoThreaded ||
		o.NoHeaderOpts || o.SkipUpload || fs.Changed("syzkaller")

	modeStr := o.Mode
	if o.Binary {
		modeStr = "binary"
	}
	mode, err := repro.ParseMode(modeStr)
	if err != nil {
		return proc.UsageError("%v", err)
	}

	paths := t.DefaultPaths(rt.Workspace)
	if filePath == "" {
		filePath = repro.ResolveDefaultFile(paths.ReproDir, mode, syzOnlyFlags && !cOnlyFlags)
	}
	if !isRegularFile(filePath) {
		return proc.UsageError("reproducer %q does not exist", filePath)
	}

	if mode == repro.ModeAuto {
		mode, err = repro.DetectMode(filePath, mode)
		if err != nil {
			if cOnlyFlags && !syzOnlyFlags {
				mode = repro.ModeC
			} else if syzOnlyFlags && !cOnlyFlags {
				mode = repro.ModeSyz
			} else {
				return proc.UsageError("%v", err)
			}
		}
	}

	if (mode == repro.ModeC || mode == repro.ModeBinary) && syzOnlyFlags {
		return proc.UsageError("syzkaller-only flags cannot be used in %s mode", mode)
	}
	if mode == repro.ModeSyz && cOnlyFlags && !o.ViaC {
		return proc.UsageError("C compiler flags (-cc/-cflags/-dynamic) require -via-c in syz mode")
	}

	keyPath := o.Key
	if keyPath == "" {
		keyPath = paths.SSHKey
	}
	if !isRegularFile(keyPath) {
		return proc.UsageError("SSH key %q does not exist", keyPath)
	}

	ctx := cmd.Context()
	if o.TimeoutSec > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(o.TimeoutSec)*time.Second)
		defer cancel()
	}

	switch mode {
	case repro.ModeC:
		return t.compileAndRunC(ctx, rt, o, filePath, keyPath, extraArgs)
	case repro.ModeBinary:
		return t.execBinary(ctx, rt, o, filePath, keyPath, extraArgs)
	case repro.ModeSyz:
		return t.execSyz(ctx, cmd, rt, o, filePath, keyPath, paths, extraArgs)
	default:
		return proc.UsageError("unsupported mode %q", mode)
	}
}

func (t *Platform) compileAndRunC(ctx context.Context, rt *platform.Runtime, o *ExecOpts, srcPath, keyPath string, extraArgs []string) error {
	cc := o.CC
	if cc == "" {
		cc = "gcc"
	}
	ccFlags := []string{"-O2", "-pthread"}
	if !o.Dynamic {
		ccFlags = append(ccFlags, "-static")
	}
	if strings.TrimSpace(o.CFlags) != "" {
		parsed, err := shlex.Split(o.CFlags)
		if err != nil {
			return proc.UsageError("invalid -cflags: %v", err)
		}
		ccFlags = append(ccFlags, parsed...)
	}

	extraQuoted := ""
	for _, a := range extraArgs {
		extraQuoted += " " + shellQuoteArg(a)
	}
	remoteCmd := "cd /tmp && chmod +x ./repro.out && ./repro.out" + extraQuoted

	if rt.DryRun {
		args := append(append([]string{}, ccFlags...), srcPath, "-o", "/tmp/repro.out")
		fmt.Fprintf(rt.Stdout, "[dry-run] %s\n", proc.FormatCommand(cc, args))
		fmt.Fprintf(rt.Stdout, "[dry-run] upload /tmp/repro.out -> root@%s:%d:/tmp/repro.out\n", o.Host, o.SSHPort)
		fmt.Fprintf(rt.Stdout, "[dry-run] ssh root@%s:%d %s\n", o.Host, o.SSHPort, shellQuoteArg(remoteCmd))
		return nil
	}

	if _, err := exec.LookPath(cc); err != nil {
		return proc.UsageError("host C compiler %q not found in PATH", cc)
	}

	tmpDir, err := os.MkdirTemp("", "kia-asterinas-c-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	outBin := filepath.Join(tmpDir, "repro.out")
	ccArgs := append(append([]string{}, ccFlags...), srcPath, "-o", outBin)
	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name:   cc,
		Args:   ccArgs,
		Stdout: rt.Stdout,
		Stderr: rt.Stderr,
	}); err != nil {
		return fmt.Errorf("compile %q: %w", srcPath, err)
	}

	return uploadAndRunRemoteBinary(ctx, rt, o.Host, o.SSHPort, keyPath, outBin, remoteCmd)
}

func (t *Platform) execBinary(ctx context.Context, rt *platform.Runtime, o *ExecOpts, binPath, keyPath string, extraArgs []string) error {
	extraQuoted := ""
	for _, a := range extraArgs {
		extraQuoted += " " + shellQuoteArg(a)
	}
	remoteCmd := "cd /tmp && chmod +x ./repro.out && ./repro.out" + extraQuoted
	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] upload %s -> root@%s:%d:/tmp/repro.out\n", binPath, o.Host, o.SSHPort)
		fmt.Fprintf(rt.Stdout, "[dry-run] ssh root@%s:%d %s\n", o.Host, o.SSHPort, shellQuoteArg(remoteCmd))
		return nil
	}
	return uploadAndRunRemoteBinary(ctx, rt, o.Host, o.SSHPort, keyPath, binPath, remoteCmd)
}

func (t *Platform) execSyz(ctx context.Context, cmd *cobra.Command, rt *platform.Runtime, o *ExecOpts, filePath, keyPath string, paths platform.Paths, extraArgs []string) error {
	fs := cmd.Flags()
	procs := o.Procs
	repeat := o.Repeat
	sandbox := o.Sandbox
	threaded := ""
	if o.Threaded {
		threaded = "true"
	} else if o.NoThreaded {
		threaded = "false"
	}

	if !o.NoHeaderOpts {
		if hdr, err := repro.ParseHeaderFile(filePath); err == nil && hdr != nil {
			if !fs.Changed("procs") && hdr.Procs != nil && *hdr.Procs >= 1 {
				procs = *hdr.Procs
			}
			if !fs.Changed("repeat") && hdr.Repeat != nil {
				repeat = *hdr.Repeat
			}
			if !fs.Changed("sandbox") && hdr.Sandbox != nil && *hdr.Sandbox != "" {
				sandbox = *hdr.Sandbox
			}
			if threaded == "" && hdr.Threaded != nil {
				if *hdr.Threaded {
					threaded = "true"
				} else {
					threaded = "false"
				}
			}
		}
	}

	if procs < 1 {
		return proc.UsageError("-procs must be >= 1 (got %d)", procs)
	}
	if repeat < 0 {
		return proc.UsageError("-repeat must be >= 0 (got %d)", repeat)
	}

	syzDir := o.SyzkallerDir
	if syzDir == "" {
		syzDir = paths.SyzkallerDir
	}

	if o.ViaC {
		prog2cFlags := []string{
			"-os=linux",
			"-arch=amd64",
			"-prog=" + filePath,
			fmt.Sprintf("-procs=%d", procs),
			fmt.Sprintf("-repeat=%d", repeat),
			"-sandbox=" + sandbox,
		}
		if o.Disable != "" {
			prog2cFlags = append(prog2cFlags, "-disable="+o.Disable)
		} else {
			prog2cFlags = append(prog2cFlags, "-enable="+o.Enable)
		}
		if threaded != "" {
			prog2cFlags = append(prog2cFlags, "-threaded="+threaded)
		}

		if rt.DryRun {
			prog2cBin := filepath.Join(syzDir, "bin", "syz-prog2c")
			fmt.Fprintf(rt.Stdout, "[dry-run] %s > /tmp/repro.c\n", proc.FormatCommand(prog2cBin, prog2cFlags))
			return t.compileAndRunC(ctx, rt, o, "/tmp/repro.c", keyPath, nil)
		}

		prog2cBin, err := syz.EnsureHostTool(ctx, rt.Runner, syzDir, syz.ToolProg2C, 8)
		if err != nil {
			return err
		}
		tmpDir, err := os.MkdirTemp("", "kia-asterinas-viac-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmpDir)

		var cBuf bytes.Buffer
		if err := rt.Runner.Run(ctx, proc.CmdSpec{
			Name:   prog2cBin,
			Args:   prog2cFlags,
			Stdout: &cBuf,
			Stderr: rt.Stderr,
		}); err != nil {
			return err
		}
		tmpC := filepath.Join(tmpDir, "repro.c")
		if err := os.WriteFile(tmpC, cBuf.Bytes(), 0o644); err != nil {
			return err
		}
		return t.compileAndRunC(ctx, rt, o, tmpC, keyPath, nil)
	}

	var execprogBin, executorBin string
	if !o.SkipUpload {
		if rt.DryRun {
			execprogBin = filepath.Join(syzDir, "bin", "linux_amd64", "syz-execprog")
			executorBin = filepath.Join(syzDir, "bin", "linux_amd64", "syz-executor")
		} else {
			var err error
			execprogBin, executorBin, err = syz.EnsureTargetBinaries(ctx, rt.Runner, syzDir, "linux", "amd64", 8, t.BuildSyzTarget)
			if err != nil {
				return err
			}
		}
	}

	flags := []string{
		"-os=linux",
		"-arch=amd64",
		"-executor=/tmp/syz-executor",
		"-sandbox=" + sandbox,
		fmt.Sprintf("-repeat=%d", repeat),
		fmt.Sprintf("-procs=%d", procs),
	}
	if o.Disable != "" {
		flags = append(flags, "-disable="+o.Disable)
	} else {
		flags = append(flags, "-enable="+o.Enable)
	}
	if threaded != "" {
		flags = append(flags, "-threaded="+threaded)
	}
	flags = append(flags, extraArgs...)

	quoted := make([]string, 0, len(flags))
	for _, f := range flags {
		quoted = append(quoted, shellQuoteArg(f))
	}
	remoteCmd := "cd /tmp && chmod +x ./syz-execprog ./syz-executor && ./syz-execprog " + strings.Join(quoted, " ") + " ./repro.syz"

	if rt.DryRun {
		if !o.SkipUpload {
			fmt.Fprintf(rt.Stdout, "[dry-run] upload %s -> root@%s:%d:/tmp/syz-execprog\n", execprogBin, o.Host, o.SSHPort)
			fmt.Fprintf(rt.Stdout, "[dry-run] upload %s -> root@%s:%d:/tmp/syz-executor\n", executorBin, o.Host, o.SSHPort)
		}
		fmt.Fprintf(rt.Stdout, "[dry-run] upload %s -> root@%s:%d:/tmp/repro.syz\n", filePath, o.Host, o.SSHPort)
		fmt.Fprintf(rt.Stdout, "[dry-run] ssh root@%s:%d %s\n", o.Host, o.SSHPort, shellQuoteArg(remoteCmd))
		return nil
	}

	client, err := kiassh.Dial(ctx, kiassh.Config{
		Host:           o.Host,
		Port:           o.SSHPort,
		User:           "root",
		KeyPath:        keyPath,
		ConnectTimeout: 10 * time.Second,
	})
	if err != nil {
		return err
	}
	defer client.Close()

	if !o.SkipUpload {
		if err := uploadFileStream(ctx, client, execprogBin, "/tmp/syz-execprog", rt.Stderr); err != nil {
			return fmt.Errorf("upload syz-execprog: %w", err)
		}
		if err := uploadFileStream(ctx, client, executorBin, "/tmp/syz-executor", rt.Stderr); err != nil {
			return fmt.Errorf("upload syz-executor: %w", err)
		}
	}
	if err := uploadFileStream(ctx, client, filePath, "/tmp/repro.syz", rt.Stderr); err != nil {
		return fmt.Errorf("upload repro.syz: %w", err)
	}
	return client.Run(ctx, remoteCmd, rt.Stdout, rt.Stderr)
}

func uploadAndRunRemoteBinary(ctx context.Context, rt *platform.Runtime, host string, port int, keyPath, localBin, remoteCmd string) error {
	client, err := kiassh.Dial(ctx, kiassh.Config{
		Host:           host,
		Port:           port,
		User:           "root",
		KeyPath:        keyPath,
		ConnectTimeout: 10 * time.Second,
	})
	if err != nil {
		return err
	}
	defer client.Close()

	if err := uploadFileStream(ctx, client, localBin, "/tmp/repro.out", rt.Stderr); err != nil {
		return fmt.Errorf("upload binary: %w", err)
	}
	return client.Run(ctx, remoteCmd, rt.Stdout, rt.Stderr)
}

func uploadFileStream(ctx context.Context, client *kiassh.Client, localPath, remotePath string, stderrWriter interface{ Write([]byte) (int, error) }) error {
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()
	return client.RunWithStdin(ctx, "cat > "+shellQuoteArg(remotePath), f, nil, stderrWriter)
}
