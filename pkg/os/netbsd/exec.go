package netbsd

import (
	"context"
	"errors"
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
	"github.com/google/shlex"
	"github.com/spf13/cobra"
)

var (
	netbsdTunRe  = regexp.MustCompile(`syz_emit_ethernet|syz_extract_tcp_res|NetInjection:true|"tun":true`)
	netbsdVHCIRe = regexp.MustCompile(`syz_usb_|"vhci":true|vhci`)
)

// ExecOpts holds all flags for `kia exec netbsd`.
type ExecOpts struct {
	platform.CommonExecOpts

	// C / Binary NetBSD options
	Cross     bool
	SourceDir string
	ToolDir   string
	DestDir   string
	CC        string
	CFlags    string
	Binary    bool

	// Syz NetBSD options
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
		Use:   "netbsd [flags] [FILE] [-- EXTRA_ARGS...]",
		Short: "Run a C source file, ELF binary, or .syz/.prog program inside a NetBSD VM",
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
		"port":   "ssh-port",
		"source": "sourcedir",
	}))

	platform.BindCommonExecFlags(fs, &o.CommonExecOpts, platform.CommonExecOpts{
		Mode:    "auto",
		SSHPort: ports.SSH,
		Host:    "127.0.0.1",
		Timeout: 0,
	})

	// C / Binary flags
	fs.BoolVar(&o.Cross, "cross", false, "cross-compile C reproducer on host with x86_64--netbsd-gcc/clang")
	fs.StringVar(&o.SourceDir, "sourcedir", "", "NetBSD source tree used to locate tools/ and dest/ (alias: -source)")
	fs.StringVar(&o.ToolDir, "tooldir", "", "NetBSD TOOLDIR for -cross or lazy syzkaller builds")
	fs.StringVar(&o.DestDir, "destdir", "", "NetBSD DESTDIR sysroot for -cross or lazy syzkaller builds")
	fs.StringVar(&o.CC, "cc", "", "C compiler override (guest default: cc; -cross default: auto-detect)")
	fs.StringVar(&o.CFlags, "cflags", "", "extra C compiler/linker flags (base: -O2 -pthread)")
	fs.BoolVar(&o.Binary, "binary", false, "shortcut for -mode binary (upload pre-compiled ELF)")

	// Syz flags
	fs.StringVar(&o.Arch, "arch", "amd64", "target NetBSD syzkaller arch")
	fs.IntVar(&o.Procs, "procs", 8, "syz-execprog parallel processes (default: header or 8)")
	fs.IntVar(&o.Repeat, "repeat", 0, "syz-execprog repeat count, 0=infinite (default: header or 0)")
	fs.StringVar(&o.Sandbox, "sandbox", "none", "syz-execprog sandbox: none, setuid")
	fs.StringVar(&o.Enable, "enable", "", "syz-execprog -enable feature list (default: auto-detect tun/vhci_injection or none)")
	fs.StringVar(&o.Disable, "disable", "", "syz-execprog -disable feature list (mutually exclusive with -enable)")
	fs.BoolVar(&o.Threaded, "threaded", false, "force threaded mode in syz-execprog")
	fs.BoolVar(&o.NoThreaded, "no-threaded", false, "disable threaded mode in syz-execprog")
	fs.BoolVar(&o.NoHeaderOpts, "no-header-opts", false, "ignore '# {...}' options comment in .syz/.prog")
	fs.BoolVar(&o.SkipUpload, "skip-upload", false, "reuse /tmp/syz-execprog and /tmp/syz-executor already in VM")
	fs.StringVar(&o.Syzkaller, "syzkaller", "", "syzkaller checkout directory (lazily builds missing tools)")
	return cmd
}

// DetectAutoEnable inspects a NetBSD .syz/.prog program text for tun and vhci
// indicators, matching scripts/netbsd/exec-syz.sh.
func DetectAutoEnable(content string) string {
	var features []string
	if netbsdTunRe.MatchString(content) {
		features = append(features, "tun")
	}
	if netbsdVHCIRe.MatchString(content) {
		features = append(features, "vhci_injection")
	}
	if len(features) == 0 {
		return "none"
	}
	return strings.Join(features, ",")
}

// BuildExecprogFlags merges CLI > # {...} header > auto-detected defaults for NetBSD.
func BuildExecprogFlags(
	arch string,
	o *ExecOpts,
	hdr *repro.HeaderOpts,
	autoEnable string,
	procsChanged, repeatChanged, sandboxChanged bool,
	extra []string,
) []string {
	if hdr == nil {
		hdr = &repro.HeaderOpts{}
	}
	if arch == "" {
		arch = "amd64"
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
	if sandbox == "" {
		sandbox = "none"
	}

	flags := []string{
		"-os=netbsd",
		"-arch=" + arch,
		"-sandbox=" + sandbox,
	}

	if o.Disable != "" {
		flags = append(flags, "-disable="+o.Disable)
	} else {
		enable := o.Enable
		if enable == "" {
			enable = autoEnable
		}
		if enable == "" {
			enable = "none"
		}
		flags = append(flags, "-enable="+enable)
	}

	flags = append(flags,
		fmt.Sprintf("-repeat=%d", repeat),
		fmt.Sprintf("-procs=%d", procs),
	)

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

	cOnly := o.Cross || o.Binary || cmd.Flags().Changed("cc") || cmd.Flags().Changed("cflags")
	syzOnly := cmd.Flags().Changed("procs") || cmd.Flags().Changed("repeat") ||
		cmd.Flags().Changed("sandbox") || cmd.Flags().Changed("enable") ||
		cmd.Flags().Changed("disable") || o.Threaded || o.NoThreaded ||
		o.NoHeaderOpts || o.SkipUpload || cmd.Flags().Changed("syzkaller")

	if filePath == "" {
		filePath = repro.ResolveDefaultFile(paths.ReproDir, reqMode, syzOnly && !cOnly)
	}
	if !isRegularFile(filePath) {
		return proc.UsageError("reproducer file %q does not exist", filePath)
	}

	keyPath := o.Key
	if keyPath == "" {
		keyPath = paths.SSHKey
	}
	if !isRegularFile(keyPath) {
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
		return t.execC(ctx, rt, o, paths, filePath, keyPath, extra)
	case repro.ModeSyz:
		return t.execSyz(ctx, cmd, rt, o, paths, filePath, keyPath, extra)
	default:
		return proc.UsageError("unsupported execution mode %q", mode)
	}
}

const netbsdDDBPrep = "export PATH=/sbin:/usr/sbin:/bin:/usr/bin:$PATH; sysctl -w ddb.lines=0 ddb.maxwidth=0 >/dev/null 2>&1 || true"

func (t *Platform) execBinary(ctx context.Context, rt *platform.Runtime, o *ExecOpts, filePath, keyPath string, extra []string) error {
	remoteCmd := fmt.Sprintf("%s; cd /tmp && chmod +x ./repro.out && ./repro.out%s", netbsdDDBPrep, formatRemoteArgs(extra))
	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] ssh upload %s -> root@%s:%d:/tmp/repro.out\n", filePath, o.Host, o.SSHPort)
		fmt.Fprintf(rt.Stdout, "[dry-run] ssh root@%s:%d %s\n", o.Host, o.SSHPort, shellQuoteArg(remoteCmd))
		return nil
	}

	client, err := dialNetBSDSSH(ctx, o.Host, o.SSHPort, keyPath)
	if err != nil {
		return err
	}
	defer client.Close()

	if err := client.UploadFile(ctx, filePath, "/tmp/repro.out", 0o755); err != nil {
		return err
	}
	return runRemoteSSH(ctx, client, remoteCmd, rt)
}

func (t *Platform) execC(ctx context.Context, rt *platform.Runtime, o *ExecOpts, paths platform.Paths, filePath, keyPath string, extra []string) error {
	cflags, err := shlex.Split(o.CFlags)
	if err != nil {
		return proc.UsageError("parse -cflags %q: %v", o.CFlags, err)
	}

	if o.Cross {
		srcDir := o.SourceDir
		if srcDir == "" {
			srcDir = paths.KernelDir
		}
		toolDir, destDir := ResolveToolsAndDest(srcDir, o.ToolDir, o.DestDir, o.Arch, false)
		crossCC := o.CC
		if crossCC == "" {
			crossCC, _ = ResolveCrossCompilers(toolDir, o.Arch)
		}
		if crossCC == "" {
			return proc.UsageError("neither %s-gcc nor %s-clang found; pass -tooldir or omit -cross to compile inside the VM", ArchTriple(o.Arch), ArchTriple(o.Arch))
		}
		if destDir == "" || !HasSysroot(destDir) {
			return proc.UsageError("NetBSD sysroot (usr/include) not found; pass -destdir or omit -cross to compile inside the VM")
		}

		tmpPath := filepath.Join(os.TempDir(), "kia-netbsd-repro.out")
		if !rt.DryRun {
			tmpFile, err := os.CreateTemp("", "kia-netbsd-repro-*")
			if err != nil {
				return fmt.Errorf("create temp binary: %w", err)
			}
			tmpPath = tmpFile.Name()
			_ = tmpFile.Close()
			defer os.Remove(tmpPath)
		}

		ccArgs := []string{"--sysroot=" + destDir, "-O2", "-pthread"}
		ccArgs = append(ccArgs, cflags...)
		ccArgs = append(ccArgs, filePath, "-o", tmpPath)
		if err := rt.Runner.Run(ctx, proc.CmdSpec{
			Name: crossCC,
			Args: ccArgs,
		}); err != nil {
			return err
		}

		remoteCmd := fmt.Sprintf("%s; cd /tmp && chmod +x ./repro.out && ./repro.out%s", netbsdDDBPrep, formatRemoteArgs(extra))
		if rt.DryRun {
			fmt.Fprintf(rt.Stdout, "[dry-run] ssh upload %s -> root@%s:%d:/tmp/repro.out\n", tmpPath, o.Host, o.SSHPort)
			fmt.Fprintf(rt.Stdout, "[dry-run] ssh root@%s:%d %s\n", o.Host, o.SSHPort, shellQuoteArg(remoteCmd))
			return nil
		}

		client, err := dialNetBSDSSH(ctx, o.Host, o.SSHPort, keyPath)
		if err != nil {
			return err
		}
		defer client.Close()

		if err := client.UploadFile(ctx, tmpPath, "/tmp/repro.out", 0o755); err != nil {
			return err
		}
		return runRemoteSSH(ctx, client, remoteCmd, rt)
	}

	// Default: compile inside the NetBSD guest with `cc`.
	guestCC := o.CC
	if guestCC == "" {
		guestCC = "cc"
	}
	ccParts := []string{guestCC, "repro.c", "-O2", "-pthread"}
	ccParts = append(ccParts, cflags...)
	ccParts = append(ccParts, "-o", "repro.out")
	remoteCmd := fmt.Sprintf("%s; cd /tmp && %s && chmod +x ./repro.out && ./repro.out%s",
		netbsdDDBPrep, joinShellQuoted(ccParts), formatRemoteArgs(extra))

	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] ssh upload %s -> root@%s:%d:/tmp/repro.c\n", filePath, o.Host, o.SSHPort)
		fmt.Fprintf(rt.Stdout, "[dry-run] ssh root@%s:%d %s\n", o.Host, o.SSHPort, shellQuoteArg(remoteCmd))
		return nil
	}

	client, err := dialNetBSDSSH(ctx, o.Host, o.SSHPort, keyPath)
	if err != nil {
		return err
	}
	defer client.Close()

	if err := client.UploadFile(ctx, filePath, "/tmp/repro.c", 0o644); err != nil {
		return err
	}
	return runRemoteSSH(ctx, client, remoteCmd, rt)
}

func (t *Platform) execSyz(ctx context.Context, cmd *cobra.Command, rt *platform.Runtime, o *ExecOpts, paths platform.Paths, filePath, keyPath string, extra []string) error {
	arch := o.Arch
	if arch == "" {
		arch = "amd64"
	}
	syzDir := o.Syzkaller
	if syzDir == "" {
		syzDir = paths.SyzkallerDir
	}
	srcDir := o.SourceDir
	if srcDir == "" {
		srcDir = paths.KernelDir
	}

	var execprogPath, executorPath string
	var err error
	if !o.SkipUpload {
		execprogPath, executorPath, err = syz.EnsureTargetBinaries(
			ctx, rt.Runner, syzDir, "netbsd", arch, 8,
			func(bctx context.Context, br *proc.Runner, bSyzDir, bArch string, bJobs int) error {
				return t.BuildSyzTargetWithOpts(bctx, br, SyzBuildOpts{
					SourceDir:    srcDir,
					ToolDir:      o.ToolDir,
					DestDir:      o.DestDir,
					SyzkallerDir: bSyzDir,
					Arch:         bArch,
					Jobs:         bJobs,
				})
			},
		)
		if err != nil {
			return err
		}
	}

	rawProg, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("read %q: %w", filePath, err)
	}
	autoEnable := DetectAutoEnable(string(rawProg))

	var hdr *repro.HeaderOpts
	if !o.NoHeaderOpts {
		hdr = repro.ParseHeader(string(rawProg))
	}

	flags := BuildExecprogFlags(
		arch, o, hdr, autoEnable,
		cmd.Flags().Changed("procs"),
		cmd.Flags().Changed("repeat"),
		cmd.Flags().Changed("sandbox"),
		extra,
	)

	remoteCmd := fmt.Sprintf(
		"%s; ([ -e /dev/vhci ] || mknod /dev/vhci c 355 0) >/dev/null 2>&1 || true; cd /tmp && chmod +x ./syz-execprog ./syz-executor && ./syz-execprog %s ./repro.syz",
		netbsdDDBPrep, joinShellQuoted(flags),
	)

	if rt.DryRun {
		if !o.SkipUpload {
			fmt.Fprintf(rt.Stdout, "[dry-run] ssh upload %s -> root@%s:%d:/tmp/syz-execprog\n", execprogPath, o.Host, o.SSHPort)
			fmt.Fprintf(rt.Stdout, "[dry-run] ssh upload %s -> root@%s:%d:/tmp/syz-executor\n", executorPath, o.Host, o.SSHPort)
		}
		fmt.Fprintf(rt.Stdout, "[dry-run] ssh upload %s -> root@%s:%d:/tmp/repro.syz\n", filePath, o.Host, o.SSHPort)
		fmt.Fprintf(rt.Stdout, "[dry-run] ssh root@%s:%d %s\n", o.Host, o.SSHPort, shellQuoteArg(remoteCmd))
		return nil
	}

	client, err := dialNetBSDSSH(ctx, o.Host, o.SSHPort, keyPath)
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

func dialNetBSDSSH(ctx context.Context, host string, port int, keyPath string) (*kiassh.Client, error) {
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
