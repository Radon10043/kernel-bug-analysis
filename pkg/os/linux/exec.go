package linux

import (
	"context"
	"errors"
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
	"github.com/Radon10043/kia/pkg/workspace"
	"github.com/google/shlex"
	"github.com/spf13/cobra"
)

// ExecOpts holds all flags for `kia exec linux`.
type ExecOpts struct {
	platform.CommonExecOpts

	// C / Binary options
	HostCompile bool
	CC          string
	CFlags      string
	Dynamic     bool
	Binary      bool

	// Syz options
	Arch         string
	Procs        int
	Repeat       int
	Sandbox      string
	Enable       string
	Disable      string
	Threaded     bool
	NoThreaded   bool
	NoHeaderOpts bool
	SkipUpload   bool
	Syzkaller    string
}

func (t *Platform) newExecCommand(rt *platform.Runtime) *cobra.Command {
	ports := t.DefaultPorts()
	o := &ExecOpts{}
	cmd := &cobra.Command{
		Use:   "linux [flags] [FILE] [-- EXTRA_ARGS...]",
		Short: "Run a C source file, ELF binary, or .syz/.prog program inside a Linux VM",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			pos, extra, err := splitPositionalAndExtra(cmd, args, 1)
			if err != nil {
				return err
			}
			return t.runExec(cmd, rt, o, pos, extra)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"port": "ssh-port",
	}))

	platform.BindCommonExecFlags(fs, &o.CommonExecOpts, platform.CommonExecOpts{
		Mode:    "auto",
		SSHPort: ports.SSH,
		Host:    "127.0.0.1",
		Timeout: 0,
	})

	// C / Binary flags
	fs.BoolVar(&o.HostCompile, "host-compile", false, "compile C reproducer on host and upload binary")
	fs.StringVar(&o.CC, "cc", "gcc", "C compiler for host or guest compilation")
	fs.StringVar(&o.CFlags, "cflags", "", "extra C compiler/linker flags (base: -O2 -pthread [-static])")
	fs.BoolVar(&o.Dynamic, "dynamic", false, "link dynamically instead of passing -static")
	fs.BoolVar(&o.Binary, "binary", false, "shortcut for -mode binary (upload pre-compiled ELF)")

	// Syz flags
	fs.StringVar(&o.Arch, "arch", "amd64", "target syzkaller arch: amd64, arm64, riscv64, arm, 386")
	fs.IntVar(&o.Procs, "procs", 8, "syz-execprog parallel processes (default: header or 8)")
	fs.IntVar(&o.Repeat, "repeat", 0, "syz-execprog repeat count, 0=infinite (default: header or 0)")
	fs.StringVar(&o.Sandbox, "sandbox", "none", "syz-execprog sandbox: none, setuid, namespace, android")
	fs.StringVar(&o.Enable, "enable", "all", "syz-execprog -enable feature list")
	fs.StringVar(&o.Disable, "disable", "", "syz-execprog -disable feature list (mutually exclusive with -enable)")
	fs.BoolVar(&o.Threaded, "threaded", false, "force threaded mode in syz-execprog")
	fs.BoolVar(&o.NoThreaded, "no-threaded", false, "disable threaded mode in syz-execprog")
	fs.BoolVar(&o.NoHeaderOpts, "no-header-opts", false, "ignore '# {...}' options comment in .syz/.prog")
	fs.BoolVar(&o.SkipUpload, "skip-upload", false, "reuse /tmp/syz-execprog and /tmp/syz-executor already in VM")
	fs.StringVar(&o.Syzkaller, "syzkaller", "", "syzkaller checkout directory (lazily builds missing tools)")

	return cmd
}

func (t *Platform) runExec(cmd *cobra.Command, rt *platform.Runtime, o *ExecOpts, pos, extra []string) error {
	if o.Timeout < 0 {
		return proc.UsageError("-timeout must be non-negative (got %d)", o.Timeout)
	}
	if o.Threaded && o.NoThreaded {
		return proc.UsageError("-threaded and -no-threaded cannot both be specified")
	}
	if cmd.Flags().Changed("enable") && cmd.Flags().Changed("disable") {
		return proc.UsageError("-enable and -disable cannot both be specified")
	}

	reqMode, err := repro.ParseMode(o.Mode)
	if err != nil {
		return proc.UsageError("%v", err)
	}
	if o.Binary {
		reqMode = repro.ModeBinary
	}

	paths := t.DefaultPaths(rt.Workspace)
	filePath := o.File
	if len(pos) == 1 {
		filePath = pos[0]
	}

	cOnly := o.HostCompile || o.Dynamic || o.Binary ||
		cmd.Flags().Changed("cc") || cmd.Flags().Changed("cflags")
	syzOnly := cmd.Flags().Changed("procs") || cmd.Flags().Changed("repeat") ||
		cmd.Flags().Changed("sandbox") || cmd.Flags().Changed("enable") ||
		cmd.Flags().Changed("disable") || o.Threaded || o.NoThreaded ||
		o.NoHeaderOpts || o.SkipUpload || cmd.Flags().Changed("syzkaller")

	if filePath == "" {
		filePath = repro.ResolveDefaultFile(paths.ReproDir, reqMode, syzOnly && !cOnly)
	}
	if st, err := os.Stat(filePath); err != nil || st.IsDir() {
		return proc.UsageError("reproducer file %q does not exist", filePath)
	}

	keyPath := o.Key
	if keyPath == "" {
		keyPath = paths.SSHKey
	}
	if st, err := os.Stat(keyPath); err != nil || st.IsDir() {
		return proc.UsageError("SSH key %q does not exist", keyPath)
	}

	mode, err := repro.DetectMode(filePath, reqMode)
	if err != nil {
		return proc.UsageError("detect execution mode for %q: %v", filePath, err)
	}

	ctx := cmd.Context()
	if o.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(o.Timeout)*time.Second)
		defer cancel()
	}

	switch mode {
	case repro.ModeBinary:
		return t.execBinary(ctx, rt, o, filePath, keyPath, extra)
	case repro.ModeC:
		return t.execC(ctx, rt, o, filePath, keyPath, extra)
	case repro.ModeSyz:
		return t.execSyz(ctx, cmd, rt, o, paths, filePath, keyPath, extra)
	default:
		return proc.UsageError("unsupported execution mode %q", mode)
	}
}

func (t *Platform) execBinary(ctx context.Context, rt *platform.Runtime, o *ExecOpts, filePath, keyPath string, extra []string) error {
	remoteCmd := "cd /tmp && chmod +x ./repro.out && ./repro.out" + formatRemoteArgs(extra)
	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] ssh upload %s -> root@%s:%d:/tmp/repro.out\n", filePath, o.Host, o.SSHPort)
		fmt.Fprintf(rt.Stdout, "[dry-run] ssh root@%s:%d %s\n", o.Host, o.SSHPort, shellQuoteArg(remoteCmd))
		return nil
	}

	client, err := dialLinuxSSH(ctx, o.Host, o.SSHPort, keyPath)
	if err != nil {
		return err
	}
	defer client.Close()

	if err := client.UploadFile(ctx, filePath, "/tmp/repro.out", 0o755); err != nil {
		return err
	}
	return runRemoteSSH(ctx, client, remoteCmd, rt)
}

func (t *Platform) execC(ctx context.Context, rt *platform.Runtime, o *ExecOpts, filePath, keyPath string, extra []string) error {
	cflags, err := shlex.Split(o.CFlags)
	if err != nil {
		return proc.UsageError("parse -cflags %q: %v", o.CFlags, err)
	}
	cc := o.CC
	if cc == "" {
		cc = "gcc"
	}

	if o.HostCompile {
		if !rt.DryRun {
			if _, err := exec.LookPath(cc); err != nil {
				return proc.UsageError("host C compiler %q not found in PATH", cc)
			}
		}
		tmpPath := filepath.Join(os.TempDir(), "kia-linux-repro.out")
		if !rt.DryRun {
			tmpFile, err := os.CreateTemp("", "kia-linux-repro-*")
			if err != nil {
				return fmt.Errorf("create temp binary: %w", err)
			}
			tmpPath = tmpFile.Name()
			_ = tmpFile.Close()
			defer os.Remove(tmpPath)
		}

		ccArgs := []string{filePath, "-O2", "-pthread"}
		if !o.Dynamic {
			ccArgs = append(ccArgs, "-static")
		}
		ccArgs = append(ccArgs, cflags...)
		ccArgs = append(ccArgs, "-o", tmpPath)

		if err := rt.Runner.Run(ctx, proc.CmdSpec{
			Name: cc,
			Args: ccArgs,
		}); err != nil {
			return err
		}

		remoteCmd := "cd /tmp && chmod +x ./repro.out && ./repro.out" + formatRemoteArgs(extra)
		if rt.DryRun {
			fmt.Fprintf(rt.Stdout, "[dry-run] ssh upload %s -> root@%s:%d:/tmp/repro.out\n", tmpPath, o.Host, o.SSHPort)
			fmt.Fprintf(rt.Stdout, "[dry-run] ssh root@%s:%d %s\n", o.Host, o.SSHPort, shellQuoteArg(remoteCmd))
			return nil
		}

		client, err := dialLinuxSSH(ctx, o.Host, o.SSHPort, keyPath)
		if err != nil {
			return err
		}
		defer client.Close()

		if err := client.UploadFile(ctx, tmpPath, "/tmp/repro.out", 0o755); err != nil {
			return err
		}
		return runRemoteSSH(ctx, client, remoteCmd, rt)
	}

	// Default: compile inside guest VM.
	ccParts := []string{cc, "repro.c", "-O2", "-pthread"}
	if !o.Dynamic {
		ccParts = append(ccParts, "-static")
	}
	ccParts = append(ccParts, cflags...)
	ccParts = append(ccParts, "-o", "repro.out")
	remoteCmd := fmt.Sprintf("cd /tmp && %s && chmod +x ./repro.out && ./repro.out%s",
		joinShellQuoted(ccParts), formatRemoteArgs(extra))

	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] ssh upload %s -> root@%s:%d:/tmp/repro.c\n", filePath, o.Host, o.SSHPort)
		fmt.Fprintf(rt.Stdout, "[dry-run] ssh root@%s:%d %s\n", o.Host, o.SSHPort, shellQuoteArg(remoteCmd))
		return nil
	}

	client, err := dialLinuxSSH(ctx, o.Host, o.SSHPort, keyPath)
	if err != nil {
		return err
	}
	defer client.Close()

	if err := client.UploadFile(ctx, filePath, "/tmp/repro.c", 0o644); err != nil {
		return err
	}
	return runRemoteSSH(ctx, client, remoteCmd, rt)
}

// BuildExecprogFlags computes the final syz-execprog flag slice by merging
// explicit CLI flags > parsed `# {...}` header options > defaults.
func BuildExecprogFlags(
	syzArch string,
	o *ExecOpts,
	hdr *repro.HeaderOpts,
	procsChanged, repeatChanged, sandboxChanged bool,
	extra []string,
) []string {
	if hdr == nil {
		hdr = &repro.HeaderOpts{}
	}
	procs := o.Procs
	if !procsChanged && hdr.Procs != nil && *hdr.Procs >= 1 {
		procs = *hdr.Procs
	}

	repeat := o.Repeat
	if !repeatChanged && hdr.Repeat != nil {
		repeat = *hdr.Repeat
	}

	sandbox := o.Sandbox
	if !sandboxChanged && hdr.Sandbox != nil && *hdr.Sandbox != "" {
		sandbox = *hdr.Sandbox
	}

	flags := []string{
		"-os=linux",
		"-arch=" + syzArch,
		"-sandbox=" + sandbox,
		fmt.Sprintf("-repeat=%d", repeat),
		fmt.Sprintf("-procs=%d", procs),
	}

	if o.Disable != "" {
		flags = append(flags, "-disable="+o.Disable)
	} else {
		enable := o.Enable
		if enable == "" {
			enable = "all"
		}
		flags = append(flags, "-enable="+enable)
	}

	if o.Threaded {
		flags = append(flags, "-threaded=true")
	} else if o.NoThreaded {
		flags = append(flags, "-threaded=false")
	} else if hdr.Threaded != nil {
		flags = append(flags, fmt.Sprintf("-threaded=%t", *hdr.Threaded))
	}

	flags = append(flags, extra...)
	return flags
}

func (t *Platform) execSyz(ctx context.Context, cmd *cobra.Command, rt *platform.Runtime, o *ExecOpts, paths platform.Paths, filePath, keyPath string, extra []string) error {
	archInfo, err := workspace.ResolveLinuxArch(o.Arch)
	if err != nil {
		return proc.UsageError("%v", err)
	}

	syzDir := o.Syzkaller
	if syzDir == "" {
		syzDir = paths.SyzkallerDir
	}

	var execprogPath, executorPath string
	if !o.SkipUpload {
		execprogPath, executorPath, err = syz.EnsureTargetBinaries(
			ctx, rt.Runner, syzDir, "linux", archInfo.Syz, 8, t.BuildSyzTarget,
		)
		if err != nil {
			return err
		}
	}

	var hdr *repro.HeaderOpts
	if !o.NoHeaderOpts {
		hdr, err = repro.ParseHeaderFile(filePath)
		if err != nil {
			return fmt.Errorf("parse syzkaller options header in %q: %w", filePath, err)
		}
	}

	flags := BuildExecprogFlags(
		archInfo.Syz,
		o,
		hdr,
		cmd.Flags().Changed("procs"),
		cmd.Flags().Changed("repeat"),
		cmd.Flags().Changed("sandbox"),
		extra,
	)

	remoteCmd := fmt.Sprintf("cd /tmp && chmod +x ./syz-execprog ./syz-executor && ./syz-execprog %s ./repro.syz",
		joinShellQuoted(flags))

	if rt.DryRun {
		if !o.SkipUpload {
			fmt.Fprintf(rt.Stdout, "[dry-run] ssh upload %s -> root@%s:%d:/tmp/syz-execprog\n", execprogPath, o.Host, o.SSHPort)
			fmt.Fprintf(rt.Stdout, "[dry-run] ssh upload %s -> root@%s:%d:/tmp/syz-executor\n", executorPath, o.Host, o.SSHPort)
		}
		fmt.Fprintf(rt.Stdout, "[dry-run] ssh upload %s -> root@%s:%d:/tmp/repro.syz\n", filePath, o.Host, o.SSHPort)
		fmt.Fprintf(rt.Stdout, "[dry-run] ssh root@%s:%d %s\n", o.Host, o.SSHPort, shellQuoteArg(remoteCmd))
		return nil
	}

	client, err := dialLinuxSSH(ctx, o.Host, o.SSHPort, keyPath)
	if err != nil {
		return err
	}
	defer client.Close()

	if !o.SkipUpload {
		if err := client.UploadFile(ctx, execprogPath, "/tmp/syz-execprog", 0o755); err != nil {
			return err
		}
		if err := client.UploadFile(ctx, executorPath, "/tmp/syz-executor", 0o755); err != nil {
			return err
		}
	}
	if err := client.UploadFile(ctx, filePath, "/tmp/repro.syz", 0o644); err != nil {
		return err
	}
	return runRemoteSSH(ctx, client, remoteCmd, rt)
}

func dialLinuxSSH(ctx context.Context, host string, port int, keyPath string) (*kiassh.Client, error) {
	return kiassh.Dial(ctx, kiassh.Config{
		Host:           host,
		Port:           port,
		User:           "root",
		KeyPath:        keyPath,
		ConnectTimeout: 10 * time.Second,
	})
}

func runRemoteSSH(ctx context.Context, client *kiassh.Client, remoteCmd string, rt *platform.Runtime) error {
	err := client.Run(ctx, remoteCmd, rt.Stdout, rt.Stderr)
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return proc.TimeoutError(fmt.Errorf("remote command timed out"))
	}
	return err
}

func formatRemoteArgs(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return " " + joinShellQuoted(args)
}

func joinShellQuoted(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = shellQuoteArg(a)
	}
	return strings.Join(quoted, " ")
}

func shellQuoteArg(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			strings.ContainsRune("._/-:=@,+", r)) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
