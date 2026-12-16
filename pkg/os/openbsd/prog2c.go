package openbsd

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/repro"
	"github.com/Radon10043/kia/pkg/syz"
	"github.com/spf13/cobra"
)

// Prog2COpts holds all flags for `kia prog2c openbsd`.
type Prog2COpts struct {
	File         string
	Output       string
	Arch         string
	SyzkallerDir string
	CPP          string
	Threaded     bool
	NoThreaded   bool
	Repeat       int
	Procs        int
	Sandbox      string
	Segv         bool
	NoSegv       bool
	TmpDir       bool
	NoTmpDir     bool
	CloseFDs     bool
	NoCloseFDs   bool
	Enable       string
	Disable      string
	Build        bool
	NoHeaderOpts bool
}

func (t *Platform) newProg2CCommand(rt *platform.Runtime) *cobra.Command {
	o := &Prog2COpts{}
	cmd := &cobra.Command{
		Use:   "openbsd [flags] [file] [-- extra-syz-prog2c-flags...]",
		Short: "Convert an OpenBSD .syz/.prog program to standalone C source",
		RunE: func(cmd *cobra.Command, args []string) error {
			return t.runProg2C(cmd, rt, o, args)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"prog": "file",
	}))
	fs.StringVar(&o.File, "file", "", "input .prog or .syz file (alias: -prog)")
	fs.StringVar(&o.Output, "output", "", "output C file path, or '-' for stdout (default: <repro>/repro.c)")
	fs.StringVar(&o.Arch, "arch", "amd64", "OpenBSD target architecture (amd64)")
	fs.StringVar(&o.SyzkallerDir, "syzkaller", "", "syzkaller checkout directory")
	fs.StringVar(&o.CPP, "cpp", "", "GNU cpp/g++ binary for cross-OS OpenBSD preprocessing")
	fs.BoolVar(&o.Threaded, "threaded", false, "enable threaded mode")
	fs.BoolVar(&o.NoThreaded, "no-threaded", false, "disable threaded mode")
	fs.IntVar(&o.Repeat, "repeat", 1, "repeat count (0 = infinite)")
	fs.IntVar(&o.Procs, "procs", 1, "number of parallel processes")
	fs.StringVar(&o.Sandbox, "sandbox", "", "sandbox mode (none, setuid, ...)")
	fs.BoolVar(&o.Segv, "segv", false, "catch and ignore SIGSEGV")
	fs.BoolVar(&o.NoSegv, "no-segv", false, "disable SIGSEGV handler")
	fs.BoolVar(&o.TmpDir, "tmpdir", false, "create temporary working directory")
	fs.BoolVar(&o.NoTmpDir, "no-tmpdir", false, "disable temporary working directory")
	fs.BoolVar(&o.CloseFDs, "close-fds", false, "enable close_fds feature")
	fs.BoolVar(&o.NoCloseFDs, "no-close-fds", false, "disable close_fds feature")
	fs.StringVar(&o.Enable, "enable", "", "syz-prog2c -enable feature list")
	fs.StringVar(&o.Disable, "disable", "", "syz-prog2c -disable feature list")
	fs.BoolVar(&o.Build, "build", false, "compile the generated C program (only supported on OpenBSD host)")
	fs.BoolVar(&o.NoHeaderOpts, "no-header-opts", false, "ignore '# {...}' header options in the input program")
	return cmd
}

func (t *Platform) runProg2C(cmd *cobra.Command, rt *platform.Runtime, o *Prog2COpts, args []string) error {
	fs := cmd.Flags()
	dashIdx := cmd.ArgsLenAtDash()
	var positional, extraArgs []string
	if dashIdx >= 0 {
		positional = args[:dashIdx]
		extraArgs = args[dashIdx:]
	} else {
		positional = args
	}

	progFile := o.File
	if len(positional) > 1 {
		return proc.UsageError("expected at most 1 positional program file, got %d", len(positional))
	}
	if len(positional) == 1 {
		if progFile != "" {
			return proc.UsageError("cannot specify both -file and a positional file argument")
		}
		progFile = positional[0]
	}

	if o.Build && runtime.GOOS != "openbsd" {
		return proc.UsageError("-build is only supported on an OpenBSD host; compile and run with 'kia exec openbsd'")
	}
	for _, ea := range extraArgs {
		if (ea == "-build" || ea == "-build=true" || ea == "--build" || ea == "--build=true") && runtime.GOOS != "openbsd" {
			return proc.UsageError("-build is only supported on an OpenBSD host; compile and run with 'kia exec openbsd'")
		}
	}

	arch, err := normalizeOpenBSDArch(o.Arch)
	if err != nil {
		return err
	}

	paths := t.DefaultPaths(rt.Workspace)
	if progFile == "" {
		candProg := filepath.Join(paths.ReproDir, "repro.prog")
		if isRegularFile(candProg) {
			progFile = candProg
		} else {
			progFile = filepath.Join(paths.ReproDir, "repro.syz")
		}
	}
	if !isRegularFile(progFile) {
		return proc.UsageError("input program %q does not exist", progFile)
	}

	outFile := o.Output
	if outFile == "" {
		outFile = filepath.Join(paths.ReproDir, "repro.c")
	}

	syzDir := o.SyzkallerDir
	if syzDir == "" {
		syzDir = paths.SyzkallerDir
	}

	hdr := &repro.HeaderOpts{}
	if !o.NoHeaderOpts {
		if parsed, parseErr := repro.ParseHeaderFile(progFile); parseErr == nil && parsed != nil {
			hdr = parsed
		}
	}

	threaded := false
	if o.Threaded {
		threaded = true
	} else if o.NoThreaded {
		threaded = false
	} else if hdr.Threaded != nil {
		threaded = *hdr.Threaded
	}

	repeat := o.Repeat
	if !fs.Changed("repeat") {
		if hdr.Repeat != nil {
			repeat = *hdr.Repeat
		} else {
			repeat = 1
		}
	}

	procs := o.Procs
	procsExplicit := fs.Changed("procs")
	if !procsExplicit {
		if hdr.Procs != nil && *hdr.Procs >= 1 {
			procs = *hdr.Procs
		} else {
			procs = 1
		}
	}
	if procs < 1 {
		return proc.UsageError("-procs must be >= 1 (got %d)", procs)
	}
	if procs > 1 && repeat == 1 {
		if !procsExplicit {
			procs = 1
		} else {
			repeat = 2
		}
	}

	sandbox := o.Sandbox
	if !fs.Changed("sandbox") && hdr.Sandbox != nil {
		sandbox = *hdr.Sandbox
	}
	segv := o.Segv
	if !o.Segv && !o.NoSegv && hdr.HandleSegv != nil {
		segv = *hdr.HandleSegv
	}
	tmpdir := o.TmpDir
	if !o.TmpDir && !o.NoTmpDir && hdr.UseTmpDir != nil {
		tmpdir = *hdr.UseTmpDir
	}
	closeFDs := o.CloseFDs
	if !o.CloseFDs && !o.NoCloseFDs && hdr.CloseFDs != nil {
		closeFDs = *hdr.CloseFDs
	}

	prog2cFlags := []string{
		"-os=openbsd",
		"-arch=" + arch,
		"-repeat=" + strconv.Itoa(repeat),
		"-procs=" + strconv.Itoa(procs),
	}
	if threaded {
		prog2cFlags = append(prog2cFlags, "-threaded")
	}
	if sandbox != "" {
		prog2cFlags = append(prog2cFlags, "-sandbox="+sandbox)
	}
	if segv {
		prog2cFlags = append(prog2cFlags, "-segv")
	}
	if tmpdir {
		prog2cFlags = append(prog2cFlags, "-tmpdir")
	}
	if o.Disable != "" {
		prog2cFlags = append(prog2cFlags, "-disable="+o.Disable)
	} else if o.Enable != "" {
		prog2cFlags = append(prog2cFlags, "-enable="+o.Enable)
	} else if closeFDs {
		prog2cFlags = append(prog2cFlags, "-enable=close_fds")
	} else if needsOpenBSDTun(progFile) {
		prog2cFlags = append(prog2cFlags, "-enable=tun")
	} else {
		prog2cFlags = append(prog2cFlags, "-enable=none")
	}
	if o.Build {
		prog2cFlags = append(prog2cFlags, "-build")
	}
	prog2cFlags = append(prog2cFlags, extraArgs...)
	prog2cFlags = append(prog2cFlags, "-prog="+progFile)

	var prog2cBin string
	if rt.DryRun {
		prog2cBin = filepath.Join(syzDir, "bin", "syz-prog2c")
		fmt.Fprintf(rt.Stdout, "[dry-run] %s > %s\n", proc.FormatCommand(prog2cBin, prog2cFlags), outFile)
		return nil
	}

	prog2cBin, err = syz.EnsureHostTool(cmd.Context(), rt.Runner, syzDir, syz.ToolProg2C, 8)
	if err != nil {
		return err
	}

	// On non-OpenBSD hosts syzkaller's csource invokes `ecpp` or
	// `cant-build-openbsd-on-<hostos>` to preprocess common_bsd.h.
	var env []string
	if runtime.GOOS != "openbsd" {
		shimDir, cleanup, shimErr := makeOpenBSDPreprocessorShim(o.CPP)
		if shimErr != nil {
			return shimErr
		}
		defer cleanup()
		env = []string{"PATH=" + shimDir + ":" + os.Getenv("PATH")}
	}

	var outBuf bytes.Buffer
	err = rt.Runner.Run(cmd.Context(), proc.CmdSpec{
		Name:   prog2cBin,
		Args:   prog2cFlags,
		Env:    env,
		Stdout: &outBuf,
		Stderr: rt.Stderr,
	})
	if err != nil {
		return err
	}

	if outFile == "-" {
		_, err = rt.Stdout.Write(outBuf.Bytes())
		return err
	}
	if err := os.MkdirAll(filepath.Dir(outFile), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(outFile, outBuf.Bytes(), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(rt.Stderr, "generated: %s\n", outFile)
	return nil
}

func makeOpenBSDPreprocessorShim(explicitCPP string) (string, func(), error) {
	var hostTool string
	var isCPP bool
	if explicitCPP != "" {
		p, err := exec.LookPath(explicitCPP)
		if err != nil {
			return "", func() {}, proc.UsageError("preprocessor %q not found or not executable", explicitCPP)
		}
		hostTool = p
		isCPP = strings.HasSuffix(filepath.Base(p), "cpp")
	} else {
		for _, cand := range []string{"ecpp", "cpp", "g++", "eg++", "clang++"} {
			if p, err := exec.LookPath(cand); err == nil {
				hostTool = p
				isCPP = strings.HasSuffix(cand, "cpp")
				break
			}
		}
	}
	if hostTool == "" {
		return "", func() {}, proc.UsageError("no C preprocessor (ecpp/cpp/g++/clang++) found in PATH for cross-OS OpenBSD prog2c")
	}

	tmpDir, err := os.MkdirTemp("", "kia-openbsd-cpp-*")
	if err != nil {
		return "", func() {}, err
	}

	var script string
	if isCPP {
		script = fmt.Sprintf(`#!/bin/sh
args=""
for a in "$@"; do
  if [ "$a" = "-E" ]; then continue; fi
  args="$args $(printf '%%s' "$a" | sed "s/'/'\\\\''/g; s/^/'/; s/$/'/")"
done
eval exec %s "$args"
`, shellQuoteArg(hostTool))
	} else {
		script = fmt.Sprintf("#!/bin/sh\nexec %s \"$@\"\n", shellQuoteArg(hostTool))
	}

	names := []string{
		"cant-build-openbsd-on-" + runtime.GOOS,
		"ecpp",
	}
	for _, name := range names {
		p := filepath.Join(tmpDir, name)
		if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
			_ = os.RemoveAll(tmpDir)
			return "", func() {}, err
		}
	}
	return tmpDir, func() { _ = os.RemoveAll(tmpDir) }, nil
}
