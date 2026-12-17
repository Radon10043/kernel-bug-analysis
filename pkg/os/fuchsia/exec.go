package fuchsia

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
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

// ExecOpts holds all flags for `kia exec fuchsia`.
type ExecOpts struct {
	platform.CommonExecOpts

	// Fuchsia checkout and cross-compilation options
	SourceDir string
	OutDir    string
	Arch      string
	User      string
	CC        string
	Sysroot   string
	CFlags    string
	Binary    bool

	// Syz (HostFuzzer) options
	Procs         int
	Repeat        int
	Enable        string
	Disable       string
	Threaded      bool
	NoThreaded    bool
	NoHeaderOpts  bool
	GuestExecutor string
	UploadExec    string
	Syzkaller     string
}

func (t *Platform) newExecCommand(rt *platform.Runtime) *cobra.Command {
	ports := t.DefaultPorts()
	o := &ExecOpts{}
	cmd := &cobra.Command{
		Use:   "fuchsia [flags] [FILE] [-- EXTRA_ARGS...]",
		Short: "Cross-compile and run a Zircon C/C++ or ELF reproducer, or run host syz-execprog against a Fuchsia VM",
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
		"source": "sourcedir",
		"board":  "arch",
		"port":   "ssh-port",
	}))

	platform.BindCommonExecFlags(fs, &o.CommonExecOpts, platform.CommonExecOpts{
		Mode:    "auto",
		SSHPort: ports.SSH,
		Host:    "127.0.0.1",
		Timeout: 0,
	})

	fs.StringVar(&o.SourceDir, "sourcedir", "", "Fuchsia source checkout root for prebuilt clang and Zircon sysroot (alias: -source)")
	fs.StringVar(&o.OutDir, "outdir", "", "Fuchsia GN build output directory (default: out/<board>)")
	fs.StringVar(&o.Arch, "arch", "x64", "target Fuchsia architecture: x64/amd64, arm64/aarch64, riscv64 (alias: -board)")
	fs.StringVar(&o.User, "user", "root", "SSH username for Fuchsia sshd")
	fs.StringVar(&o.CC, "cc", "", "Fuchsia cross-compiler (default: prebuilt clang/clang++ in Fuchsia tree)")
	fs.StringVar(&o.Sysroot, "sysroot", "", "Zircon C sysroot directory (default: auto-detected under out/<board>)")
	fs.StringVar(&o.CFlags, "cflags", "", "extra cross-compiler/linker flags")
	fs.BoolVar(&o.Binary, "binary", false, "shortcut for -mode binary (upload pre-compiled Fuchsia ELF)")

	// HostFuzzer syz-execprog options
	fs.IntVar(&o.Procs, "procs", 4, "syz-execprog parallel processes (default: header or 4)")
	fs.IntVar(&o.Repeat, "repeat", 0, "syz-execprog repeat count, 0=infinite (default: header or 0)")
	fs.StringVar(&o.Enable, "enable", "", "syz-execprog -enable feature list")
	fs.StringVar(&o.Disable, "disable", "", "syz-execprog -disable feature list (mutually exclusive with -enable)")
	fs.BoolVar(&o.Threaded, "threaded", false, "force threaded mode in syz-execprog")
	fs.BoolVar(&o.NoThreaded, "no-threaded", false, "disable threaded mode in syz-execprog")
	fs.BoolVar(&o.NoHeaderOpts, "no-header-opts", false, "ignore '# {...}' options comment in .syz/.prog")
	fs.StringVar(&o.GuestExecutor, "guest-executor", "syz-executor", "guest executor command invoked over SSH by host syz-execprog")
	fs.StringVar(&o.UploadExec, "upload-executor", "", "optional local Fuchsia syz-executor ELF to upload to /tmp/syz-executor before running")
	fs.StringVar(&o.Syzkaller, "syzkaller", "", "syzkaller checkout directory (lazily builds bin/fuchsia_<arch>/syz-execprog)")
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

	archInfo, err := NormalizeArch(o.Arch)
	if err != nil {
		return err
	}

	reqMode, err := repro.ParseMode(o.Mode)
	if err != nil {
		return proc.UsageError("%v", err)
	}
	if o.Binary {
		reqMode = repro.ModeBinary
	}

	paths := t.DefaultPaths(rt.Workspace)
	srcDir := o.SourceDir
	if srcDir == "" {
		srcDir = paths.KernelDir
	}
	outDir := ResolveOutDir(srcDir, o.OutDir, archInfo.Board)

	filePath := o.File
	if len(pos) == 1 {
		filePath = pos[0]
	}

	cOnly := o.Binary || cmd.Flags().Changed("cc") || cmd.Flags().Changed("cflags") || cmd.Flags().Changed("sysroot")
	syzOnly := cmd.Flags().Changed("procs") || cmd.Flags().Changed("repeat") ||
		cmd.Flags().Changed("enable") || cmd.Flags().Changed("disable") ||
		o.Threaded || o.NoThreaded || o.NoHeaderOpts ||
		cmd.Flags().Changed("guest-executor") || cmd.Flags().Changed("upload-executor") ||
		cmd.Flags().Changed("syzkaller")

	if filePath == "" {
		filePath = repro.ResolveDefaultFile(paths.ReproDir, reqMode, syzOnly && !cOnly)
	}
	if !isRegularFile(filePath) {
		return proc.UsageError("reproducer file %q does not exist", filePath)
	}

	keyPath := o.Key
	if keyPath == "" {
		keyPath = ResolveSSHKey(rt.Workspace, outDir)
	}
	if !isRegularFile(keyPath) {
		return proc.UsageError("SSH key %q does not exist (hint: run 'kia create-image fuchsia' or pass -key)", keyPath)
	}
	keyAbs, err := realPathAbs(keyPath)
	if err != nil {
		return err
	}

	mode, err := detectFuchsiaExecMode(filePath, reqMode)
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
		return t.execBinary(ctx, rt, o, filePath, keyAbs, extra)
	case repro.ModeC:
		return t.execC(ctx, rt, o, archInfo, srcDir, outDir, filePath, keyAbs, extra)
	case repro.ModeSyz:
		return t.execSyz(ctx, cmd, rt, o, archInfo, paths, filePath, keyAbs, extra)
	default:
		return proc.UsageError("unsupported execution mode %q", mode)
	}
}

func detectFuchsiaExecMode(path string, requested repro.Mode) (repro.Mode, error) {
	if requested != "" && requested != repro.ModeAuto {
		return requested, nil
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".cc", ".cpp", ".cxx":
		return repro.ModeC, nil
	}
	return repro.DetectMode(path, requested)
}

func (t *Platform) execBinary(ctx context.Context, rt *platform.Runtime, o *ExecOpts, filePath, keyPath string, extra []string) error {
	// Fuchsia core images do not ship POSIX chmod; /tmp (memfs) permits direct execution.
	remoteCmd := "/tmp/repro.out" + formatRemoteArgs(extra)
	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] ssh upload %s -> %s@%s:%d:/tmp/repro.out\n", filePath, o.User, o.Host, o.SSHPort)
		fmt.Fprintf(rt.Stdout, "[dry-run] ssh %s@%s:%d %s\n", o.User, o.Host, o.SSHPort, shellQuoteArg(remoteCmd))
		return nil
	}

	client, err := dialFuchsiaSSH(ctx, o.Host, o.SSHPort, o.User, keyPath)
	if err != nil {
		return err
	}
	defer client.Close()

	if err := client.UploadFile(ctx, filePath, "/tmp/repro.out", 0); err != nil {
		return err
	}
	return runRemoteSSH(ctx, client, remoteCmd, rt)
}

// BuildCrossCompileArgs constructs the Clang command arguments to cross-compile
// a standalone Zircon C or C++ reproducer for Fuchsia.
func BuildCrossCompileArgs(archInfo ArchInfo, srcDir, outDir, sysroot, srcFile, outBin string, extraCFlags []string) []string {
	args := []string{
		"--target=" + archInfo.ClangTarget,
		"-O2",
		"-pthread",
	}
	if sysroot != "" {
		args = append(args, "--sysroot="+sysroot)
	}
	if srcDir != "" {
		for _, inc := range []string{
			filepath.Join(srcDir, "sdk", "lib", "fdio", "include"),
			filepath.Join(srcDir, "zircon", "system", "public"),
			filepath.Join(srcDir, "zircon", "system", "ulib", "fidl", "include"),
		} {
			if isDir(inc) {
				args = append(args, "-I"+inc)
			}
		}
	}
	if outDir != "" {
		for _, libDir := range []string{
			filepath.Join(outDir, archInfo.Board+"-novariant-shared"),
			filepath.Join(outDir, archInfo.Board+"-shared"),
		} {
			if isDir(libDir) {
				args = append(args, "-L"+libDir)
			}
		}
	}
	args = append(args, srcFile, "-lzircon")
	if outDir != "" {
		if isRegularFile(filepath.Join(outDir, archInfo.Board+"-novariant-shared", "libfdio.so")) ||
			isRegularFile(filepath.Join(outDir, archInfo.Board+"-shared", "libfdio.so")) {
			args = append(args, "-lfdio")
		}
	}
	args = append(args, extraCFlags...)
	args = append(args, "-o", outBin)
	return args
}

func (t *Platform) execC(ctx context.Context, rt *platform.Runtime, o *ExecOpts, archInfo ArchInfo, srcDir, outDir, filePath, keyPath string, extra []string) error {
	cflags, err := shlex.Split(o.CFlags)
	if err != nil {
		return proc.UsageError("parse -cflags %q: %v", o.CFlags, err)
	}

	wantCC := "clang"
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".cc", ".cpp", ".cxx":
		wantCC = "clang++"
	}
	cc := o.CC
	if cc == "" {
		cc = ResolvePrebuiltTool(srcDir, outDir, wantCC)
		if cc == "" {
			if rt.DryRun {
				cc = wantCC
			} else {
				return proc.UsageError("%s not found in Fuchsia prebuilts or PATH (pass -sourcedir or -cc)", wantCC)
			}
		}
	}

	sysroot := o.Sysroot
	if sysroot == "" {
		sysroot = ResolveSysroot(outDir, archInfo.Board)
	}
	if !rt.DryRun && sysroot == "" {
		return proc.UsageError("Zircon sysroot not found under %q (hint: build Fuchsia first or pass -sysroot)", outDir)
	}

	tmpPath := filepath.Join(os.TempDir(), "kia-fuchsia-repro.out")
	if !rt.DryRun {
		tmpFile, err := os.CreateTemp("", "kia-fuchsia-repro-*")
		if err != nil {
			return fmt.Errorf("create temp binary: %w", err)
		}
		tmpPath = tmpFile.Name()
		_ = tmpFile.Close()
		defer os.Remove(tmpPath)
	}

	ccArgs := BuildCrossCompileArgs(archInfo, srcDir, outDir, sysroot, filePath, tmpPath, cflags)
	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name: cc,
		Args: ccArgs,
	}); err != nil {
		return err
	}

	return t.execBinary(ctx, rt, o, tmpPath, keyPath, extra)
}

// BuildExecprogFlags computes the final host-side Fuchsia syz-execprog flag list
// merging explicit CLI flags > parsed `# {...}` header options > defaults, and
// wraps the guest executor command with an SSH invocation (Fuchsia HostFuzzer mode).
func BuildExecprogFlags(
	archInfo ArchInfo,
	o *ExecOpts,
	hdr *repro.HeaderOpts,
	keyPath, guestExecCmd string,
	procsChanged, repeatChanged bool,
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

	sshExec := fmt.Sprintf("ssh -p %d -i %s -F /dev/null -o UserKnownHostsFile=/dev/null -o StrictHostKeyChecking=no -o IdentitiesOnly=yes %s@%s %s",
		o.SSHPort, keyPath, o.User, o.Host, guestExecCmd)

	flags := []string{
		"-os=fuchsia",
		"-arch=" + archInfo.Syz,
		"-executor=" + sshExec,
		fmt.Sprintf("-repeat=%d", repeat),
		fmt.Sprintf("-procs=%d", procs),
	}

	if o.Disable != "" {
		flags = append(flags, "-disable="+o.Disable)
	} else if o.Enable != "" {
		flags = append(flags, "-enable="+o.Enable)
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

func (t *Platform) execSyz(
	ctx context.Context,
	cmd *cobra.Command,
	rt *platform.Runtime,
	o *ExecOpts,
	archInfo ArchInfo,
	paths platform.Paths,
	filePath, keyPath string,
	extra []string,
) error {
	syzDir := o.Syzkaller
	if syzDir == "" {
		syzDir = paths.SyzkallerDir
	}

	execprogPath, err := syz.EnsureTargetExecprog(
		ctx, rt.Runner, syzDir, "fuchsia", archInfo.Syz, 8, t.BuildSyzTarget,
	)
	if err != nil {
		return err
	}

	guestExec := o.GuestExecutor
	if o.UploadExec != "" {
		if !isRegularFile(o.UploadExec) {
			return proc.UsageError("-upload-executor %q does not exist", o.UploadExec)
		}
		guestExec = "/tmp/syz-executor"
		if rt.DryRun {
			fmt.Fprintf(rt.Stdout, "[dry-run] ssh upload %s -> %s@%s:%d:/tmp/syz-executor\n", o.UploadExec, o.User, o.Host, o.SSHPort)
		} else {
			client, err := dialFuchsiaSSH(ctx, o.Host, o.SSHPort, o.User, keyPath)
			if err != nil {
				return err
			}
			err = client.UploadFile(ctx, o.UploadExec, "/tmp/syz-executor", 0)
			_ = client.Close()
			if err != nil {
				return err
			}
		}
	}

	var hdr *repro.HeaderOpts
	if !o.NoHeaderOpts {
		hdr, err = repro.ParseHeaderFile(filePath)
		if err != nil {
			return fmt.Errorf("parse syzkaller options header in %q: %w", filePath, err)
		}
	}

	progAbs, err := realPathAbs(filePath)
	if err != nil {
		return err
	}

	flags := BuildExecprogFlags(
		archInfo,
		o,
		hdr,
		keyPath,
		guestExec,
		cmd.Flags().Changed("procs"),
		cmd.Flags().Changed("repeat"),
		extra,
	)
	flags = append(flags, progAbs)

	return rt.Runner.Run(ctx, proc.CmdSpec{
		Name: execprogPath,
		Args: flags,
	})
}

func dialFuchsiaSSH(ctx context.Context, host string, port int, user, keyPath string) (*kiassh.Client, error) {
	if user == "" {
		user = "root"
	}
	return kiassh.Dial(ctx, kiassh.Config{
		Host:           host,
		Port:           port,
		User:           user,
		KeyPath:        keyPath,
		ConnectTimeout: 15 * time.Second,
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
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = shellQuoteArg(a)
	}
	return " " + strings.Join(quoted, " ")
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

// Keep strconv referenced for future numeric flag helpers without lint noise.
var _ = strconv.Itoa
