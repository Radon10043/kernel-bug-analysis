package openbsd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/repro"
	kiassh "github.com/Radon10043/kia/pkg/ssh"
	"github.com/Radon10043/kia/pkg/syz"
	"github.com/spf13/cobra"
)

var openBSDTunFeatureRe = regexp.MustCompile(`syz_emit_ethernet|syz_extract_tcp_res|NetInjection:true|"tun"\s*:\s*true`)

// ExecOpts holds all flags for `kia exec openbsd`.
type ExecOpts struct {
	File         string
	Mode         string
	SSHPort      int
	Host         string
	Key          string
	TimeoutSec   int
	CC           string
	CFlags       string
	Binary       bool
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
	SyzkallerDir string
}

func (t *Platform) newExecCommand(rt *platform.Runtime) *cobra.Command {
	ports := t.DefaultPorts()
	o := &ExecOpts{}
	cmd := &cobra.Command{
		Use:   "openbsd [flags] [file] [-- extra-args...]",
		Short: "Compile or upload and run a C, ELF, or .syz reproducer inside an OpenBSD VM",
		RunE: func(cmd *cobra.Command, args []string) error {
			return t.runExec(cmd, rt, o, args)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"port": "ssh-port",
	}))
	fs.StringVar(&o.File, "file", "", "path to C source, ELF binary, or .syz/.prog file")
	fs.StringVar(&o.Mode, "mode", "auto", "input mode: auto, c, syz, or binary")
	fs.IntVar(&o.SSHPort, "ssh-port", ports.SSH, "forwarded SSH port (alias: -port)")
	fs.StringVar(&o.Host, "host", "127.0.0.1", "SSH target host")
	fs.StringVar(&o.Key, "key", "", "SSH private key path")
	fs.IntVar(&o.TimeoutSec, "timeout", 0, "optional execution timeout in seconds (0 disables)")
	fs.StringVar(&o.CC, "cc", "cc", "C compiler inside OpenBSD guest")
	fs.StringVar(&o.CFlags, "cflags", "", "extra C compiler flags (base: -O2 -pthread -lutil)")
	fs.BoolVar(&o.Binary, "binary", false, "shorthand for -mode binary")
	fs.StringVar(&o.Arch, "arch", "amd64", "OpenBSD target architecture (amd64)")
	fs.IntVar(&o.Procs, "procs", 8, "parallel processes for syz-execprog")
	fs.IntVar(&o.Repeat, "repeat", 0, "repeat count for syz-execprog (0 = infinite)")
	fs.StringVar(&o.Sandbox, "sandbox", "none", "sandbox mode for syz-execprog")
	fs.StringVar(&o.Enable, "enable", "", "syz-execprog -enable feature list (default: auto-detect tun or none)")
	fs.StringVar(&o.Disable, "disable", "", "syz-execprog -disable feature list")
	fs.BoolVar(&o.Threaded, "threaded", false, "enable threaded mode in syz-execprog")
	fs.BoolVar(&o.NoThreaded, "no-threaded", false, "disable threaded mode in syz-execprog")
	fs.BoolVar(&o.NoHeaderOpts, "no-header-opts", false, "ignore '# {...}' option header in .syz/.prog")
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
	arch, err := normalizeOpenBSDArch(o.Arch)
	if err != nil {
		return err
	}

	cOnlyFlags := fs.Changed("cc") || fs.Changed("cflags")
	syzOnlyFlags := fs.Changed("procs") || fs.Changed("repeat") || fs.Changed("sandbox") ||
		fs.Changed("enable") || fs.Changed("disable") || fs.Changed("threaded") ||
		fs.Changed("no-threaded") || fs.Changed("no-header-opts") || fs.Changed("skip-upload") ||
		fs.Changed("syzkaller")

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
	if mode == repro.ModeSyz && cOnlyFlags {
		return proc.UsageError("C-only flags (-cc/-cflags) cannot be used in syz mode")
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
		return t.execC(ctx, rt, o, filePath, keyPath, extraArgs)
	case repro.ModeBinary:
		return t.execBinary(ctx, rt, o, filePath, keyPath, extraArgs)
	case repro.ModeSyz:
		return t.execSyz(ctx, cmd, rt, o, filePath, keyPath, arch, paths, extraArgs)
	default:
		return proc.UsageError("unsupported mode %q", mode)
	}
}

func (t *Platform) execC(ctx context.Context, rt *platform.Runtime, o *ExecOpts, filePath, keyPath string, extraArgs []string) error {
	cc := o.CC
	if cc == "" {
		cc = "cc"
	}
	cflags := "-O2 -pthread -lutil"
	if strings.TrimSpace(o.CFlags) != "" {
		cflags += " " + strings.TrimSpace(o.CFlags)
	}
	extraQuoted := ""
	for _, a := range extraArgs {
		extraQuoted += " " + shellQuoteArg(a)
	}
	remoteCmd := fmt.Sprintf(
		"export PATH=/sbin:/usr/sbin:/bin:/usr/bin:$PATH; "+
			"sysctl ddb.max_width=0 ddb.max_line=0 >/dev/null 2>&1 || true; "+
			"%s /tmp/repro.c %s -o /tmp/repro.out && /tmp/repro.out%s",
		cc, cflags, extraQuoted,
	)

	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] upload %s -> root@%s:%d:/tmp/repro.c\n", filePath, o.Host, o.SSHPort)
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

	if err := uploadFileStream(ctx, client, filePath, "/tmp/repro.c", rt.Stderr); err != nil {
		return fmt.Errorf("upload repro.c: %w", err)
	}
	return client.Run(ctx, remoteCmd, rt.Stdout, rt.Stderr)
}

func (t *Platform) execBinary(ctx context.Context, rt *platform.Runtime, o *ExecOpts, filePath, keyPath string, extraArgs []string) error {
	extraQuoted := ""
	for _, a := range extraArgs {
		extraQuoted += " " + shellQuoteArg(a)
	}
	remoteCmd := fmt.Sprintf(
		"export PATH=/sbin:/usr/sbin:/bin:/usr/bin:$PATH; "+
			"sysctl ddb.max_width=0 ddb.max_line=0 >/dev/null 2>&1 || true; "+
			"chmod +x /tmp/repro.out && /tmp/repro.out%s",
		extraQuoted,
	)
	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] upload %s -> root@%s:%d:/tmp/repro.out\n", filePath, o.Host, o.SSHPort)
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

	if err := uploadFileStream(ctx, client, filePath, "/tmp/repro.out", rt.Stderr); err != nil {
		return fmt.Errorf("upload binary: %w", err)
	}
	return client.Run(ctx, remoteCmd, rt.Stdout, rt.Stderr)
}

func (t *Platform) execSyz(ctx context.Context, cmd *cobra.Command, rt *platform.Runtime, o *ExecOpts, filePath, keyPath, arch string, paths platform.Paths, extraArgs []string) error {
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
		if hdr, err := repro.ParseHeaderFile(filePath); err == nil {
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

	// OpenBSD syz-execprog defaults to -enable=tun if the program uses tun/net injection, else none.
	enable := o.Enable
	disable := o.Disable
	if !fs.Changed("enable") && !fs.Changed("disable") {
		if needsOpenBSDTun(filePath) {
			enable = "tun"
		} else {
			enable = "none"
		}
	}

	syzDir := o.SyzkallerDir
	if syzDir == "" {
		syzDir = paths.SyzkallerDir
	}

	var execprogBin, executorBin string
	if !o.SkipUpload {
		if rt.DryRun {
			execprogBin = filepath.Join(syzDir, "bin", "openbsd_"+arch, "syz-execprog")
			executorBin = filepath.Join(syzDir, "bin", "openbsd_"+arch, "syz-executor")
		} else {
			var err error
			execprogBin, executorBin, err = syz.EnsureTargetBinaries(ctx, rt.Runner, syzDir, "openbsd", arch, 8, t.BuildSyzTarget)
			if err != nil {
				return err
			}
		}
	}

	flags := []string{
		"-os=openbsd",
		"-arch=" + arch,
		"-executor=/tmp/syz-executor",
		"-sandbox=" + sandbox,
		fmt.Sprintf("-procs=%d", procs),
		fmt.Sprintf("-repeat=%d", repeat),
	}
	if disable != "" {
		flags = append(flags, "-disable="+disable)
	} else if enable != "" {
		flags = append(flags, "-enable="+enable)
	}
	if threaded != "" {
		flags = append(flags, "-threaded="+threaded)
	}
	flags = append(flags, extraArgs...)

	quotedFlags := make([]string, 0, len(flags))
	for _, f := range flags {
		quotedFlags = append(quotedFlags, shellQuoteArg(f))
	}

	remoteCmd := "export PATH=/sbin:/usr/sbin:/bin:/usr/bin:$PATH; " +
		"sysctl ddb.max_width=0 ddb.max_line=0 >/dev/null 2>&1 || true; " +
		"(cd /dev && for i in $(jot - 0 31); do [ -e tap$i ] || sh MAKEDEV tap$i; done) >/dev/null 2>&1 || true; " +
		"chmod +x /tmp/syz-execprog /tmp/syz-executor && " +
		"/tmp/syz-execprog " + strings.Join(quotedFlags, " ") + " /tmp/repro.syz"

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

func needsOpenBSDTun(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return openBSDTunFeatureRe.Match(data)
}
