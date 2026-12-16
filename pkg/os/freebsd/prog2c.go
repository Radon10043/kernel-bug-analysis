package freebsd

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/repro"
	"github.com/Radon10043/kia/pkg/syz"
	"github.com/spf13/cobra"
)

// Prog2COpts holds all flags for `kia prog2c freebsd`.
type Prog2COpts struct {
	File         string
	Output       string
	Arch         string
	CPP          string
	Procs        int
	Repeat       int
	Sandbox      string
	Enable       string
	Disable      string
	Threaded     bool
	NoThreaded   bool
	Segv         bool
	NoSegv       bool
	TmpDir       bool
	NoTmpDir     bool
	CloseFds     bool
	NoCloseFds   bool
	NoHeaderOpts bool
	Syzkaller    string
}

func (t *Platform) newProg2CCommand(rt *platform.Runtime) *cobra.Command {
	o := &Prog2COpts{}
	cmd := &cobra.Command{
		Use:   "freebsd [flags] [FILE] [-- EXTRA_PROG2C_ARGS...]",
		Short: "Convert a FreeBSD .syz or .prog file into standalone C reproducer code",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			pos, extra, err := splitPositionalAndExtra(cmd, args, 1)
			if err != nil {
				return err
			}
			return t.runProg2C(cmd, rt, o, pos, extra)
		},
	}

	fs := cmd.Flags()
	fs.StringVar(&o.File, "file", "", "input .syz or .prog file (default: repro.syz fallback repro.prog)")
	fs.StringVar(&o.Output, "output", "", "output C file path, or '-' for stdout (default: <repro>/repro.c)")
	fs.StringVar(&o.Arch, "arch", "amd64", "target FreeBSD arch")
	fs.StringVar(&o.CPP, "cpp", "", "GNU cpp/g++ binary for preprocessing (default: auto-detect)")
	fs.IntVar(&o.Procs, "procs", 0, "override generated parallel process count")
	fs.IntVar(&o.Repeat, "repeat", 0, "override repeat count (0=infinite)")
	fs.StringVar(&o.Sandbox, "sandbox", "", "override sandbox mode: none, setuid")
	fs.StringVar(&o.Enable, "enable", "", "syz-prog2c -enable feature list")
	fs.StringVar(&o.Disable, "disable", "", "syz-prog2c -disable feature list")
	fs.BoolVar(&o.Threaded, "threaded", false, "enable threaded mode in generated C code")
	fs.BoolVar(&o.NoThreaded, "no-threaded", false, "disable threaded mode in generated C code")
	fs.BoolVar(&o.Segv, "segv", false, "enable SIGSEGV handler in generated C code")
	fs.BoolVar(&o.NoSegv, "no-segv", false, "disable SIGSEGV handler in generated C code")
	fs.BoolVar(&o.TmpDir, "tmpdir", false, "enable temp working dir isolation in generated C code")
	fs.BoolVar(&o.NoTmpDir, "no-tmpdir", false, "disable temp working dir isolation in generated C code")
	fs.BoolVar(&o.CloseFds, "close-fds", false, "include close_fds feature in generated C code")
	fs.BoolVar(&o.NoCloseFds, "no-close-fds", false, "exclude close_fds feature in generated C code")
	fs.BoolVar(&o.NoHeaderOpts, "no-header-opts", false, "ignore '# {...}' options comment in input file")
	fs.StringVar(&o.Syzkaller, "syzkaller", "", "syzkaller checkout directory (lazily builds syz-prog2c)")
	return cmd
}

func resolveCPP(explicit string) (string, error) {
	if explicit != "" {
		if !isExecutableFile(explicit) {
			return "", proc.UsageError("preprocessor %q is not executable", explicit)
		}
		return realPathAbs(explicit)
	}
	for _, cand := range []string{"cpp", "g++"} {
		if p, err := exec.LookPath(cand); err == nil {
			return p, nil
		}
	}
	return "", proc.UsageError("neither GNU 'cpp' nor 'g++' found in PATH")
}

// BuildProg2CArgs builds syz-prog2c arguments for FreeBSD merging CLI > header > default.
func BuildProg2CArgs(
	cmd *cobra.Command,
	arch, progAbs string,
	o *Prog2COpts,
	hdr *repro.HeaderOpts,
	extra []string,
) []string {
	if hdr == nil {
		hdr = &repro.HeaderOpts{}
	}
	if arch == "" {
		arch = "amd64"
	}

	args := []string{
		"-os=freebsd",
		"-arch=" + arch,
		"-prog=" + progAbs,
	}

	changed := func(name string) bool {
		return cmd != nil && cmd.Flags().Changed(name)
	}
	hasExtraFlag := func(names ...string) bool {
		for _, a := range extra {
			for _, n := range names {
				if a == n || strings.HasPrefix(a, n+"=") {
					return true
				}
			}
		}
		return false
	}

	if changed("procs") {
		args = append(args, fmt.Sprintf("-procs=%d", o.Procs))
	} else if !hasExtraFlag("-procs", "--procs") && hdr.Procs != nil && *hdr.Procs > 0 {
		args = append(args, fmt.Sprintf("-procs=%d", *hdr.Procs))
	}

	if changed("repeat") {
		args = append(args, fmt.Sprintf("-repeat=%d", o.Repeat))
	} else if !hasExtraFlag("-repeat", "--repeat") && hdr.Repeat != nil {
		args = append(args, fmt.Sprintf("-repeat=%d", *hdr.Repeat))
	}

	if changed("sandbox") {
		args = append(args, "-sandbox="+o.Sandbox)
	} else if !hasExtraFlag("-sandbox", "--sandbox") && hdr.Sandbox != nil && *hdr.Sandbox != "" {
		args = append(args, "-sandbox="+*hdr.Sandbox)
	}

	if o.Threaded {
		args = append(args, "-threaded")
	} else if !o.NoThreaded && !hasExtraFlag("-threaded", "--threaded") && hdr.Threaded != nil && *hdr.Threaded {
		args = append(args, "-threaded")
	}

	if o.Segv {
		args = append(args, "-segv")
	} else if !o.NoSegv && !hasExtraFlag("-segv", "--segv") && hdr.HandleSegv != nil && *hdr.HandleSegv {
		args = append(args, "-segv")
	}

	if o.TmpDir {
		args = append(args, "-tmpdir")
	} else if !o.NoTmpDir && !hasExtraFlag("-tmpdir", "--tmpdir") && hdr.UseTmpDir != nil && *hdr.UseTmpDir {
		args = append(args, "-tmpdir")
	}

	if changed("disable") {
		dis := splitCommaSet(o.Disable)
		if o.NoCloseFds {
			dis = addUnique(dis, "close_fds")
		}
		if o.CloseFds {
			dis = removeItem(dis, "close_fds")
		}
		if len(dis) > 0 {
			args = append(args, "-disable="+strings.Join(dis, ","))
		}
	} else if changed("enable") {
		en := splitCommaSet(o.Enable)
		if o.CloseFds {
			en = addUnique(en, "close_fds")
		}
		if o.NoCloseFds {
			en = removeItem(en, "close_fds")
		}
		if len(en) > 0 {
			args = append(args, "-enable="+strings.Join(en, ","))
		}
	} else if !hasExtraFlag("-enable", "--enable", "-disable", "--disable") {
		var en []string
		if hdr.Tun != nil && *hdr.Tun {
			en = addUnique(en, "tun")
		}
		if hdr.CloseFDs != nil && *hdr.CloseFDs {
			en = addUnique(en, "close_fds")
		}
		if o.CloseFds {
			en = addUnique(en, "close_fds")
		}
		if o.NoCloseFds {
			en = removeItem(en, "close_fds")
		}
		if len(en) > 0 {
			args = append(args, "-enable="+strings.Join(en, ","))
		}
	}

	args = append(args, extra...)
	return args
}

func (t *Platform) runProg2C(cmd *cobra.Command, rt *platform.Runtime, o *Prog2COpts, pos, extra []string) error {
	for _, a := range extra {
		if a == "-build" || a == "-build=true" || a == "--build" || a == "--build=true" {
			if runtime.GOOS != "freebsd" {
				return proc.UsageError("-build is not supported on %s; compile the generated .c inside the FreeBSD VM ('kia exec freebsd')", runtime.GOOS)
			}
		}
	}
	if o.Threaded && o.NoThreaded {
		return proc.UsageError("-threaded and -no-threaded cannot both be specified")
	}
	if o.Segv && o.NoSegv {
		return proc.UsageError("-segv and -no-segv cannot both be specified")
	}
	if o.TmpDir && o.NoTmpDir {
		return proc.UsageError("-tmpdir and -no-tmpdir cannot both be specified")
	}
	if o.CloseFds && o.NoCloseFds {
		return proc.UsageError("-close-fds and -no-close-fds cannot both be specified")
	}
	if cmd.Flags().Changed("enable") && cmd.Flags().Changed("disable") {
		return proc.UsageError("-enable and -disable cannot both be specified")
	}

	paths := t.DefaultPaths(rt.Workspace)
	filePath := o.File
	if len(pos) == 1 {
		filePath = pos[0]
	}
	if filePath == "" {
		filePath = repro.ResolveDefaultFile(paths.ReproDir, repro.ModeSyz, true)
	}
	if !isRegularFile(filePath) {
		return proc.UsageError("input program %q does not exist", filePath)
	}
	progAbs, err := realPathAbs(filePath)
	if err != nil {
		return err
	}

	outPath := o.Output
	if outPath == "" {
		outPath = filepath.Join(paths.ReproDir, "repro.c")
	}

	cppBin, err := resolveCPP(o.CPP)
	if err != nil {
		if rt.DryRun {
			cppBin = "/usr/bin/cpp"
		} else {
			return err
		}
	}

	syzDir := o.Syzkaller
	if syzDir == "" {
		syzDir = paths.SyzkallerDir
	}
	prog2cBin, err := syz.EnsureHostTool(cmd.Context(), rt.Runner, syzDir, syz.ToolProg2C, 8)
	if err != nil {
		return err
	}

	var hdr *repro.HeaderOpts
	if !o.NoHeaderOpts {
		hdr, err = repro.ParseHeaderFile(progAbs)
		if err != nil {
			return fmt.Errorf("parse header in %q: %w", progAbs, err)
		}
	}

	// Shim syzkaller's spoiled CPP binary name (`cant-build-freebsd-on-<hostos>`)
	// to GNU cpp so pure macro expansion works on Linux hosts.
	shimDir := filepath.Join(os.TempDir(), "kia-freebsd-cpp-shim")
	if !rt.DryRun {
		shimDir, err = os.MkdirTemp("", "kia-freebsd-cpp-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(shimDir)
		shimName := fmt.Sprintf("cant-build-freebsd-on-%s", runtime.GOOS)
		if err := os.Symlink(cppBin, filepath.Join(shimDir, shimName)); err != nil {
			return err
		}
	}

	args := BuildProg2CArgs(cmd, o.Arch, progAbs, o, hdr, extra)
	outBytes, err := rt.Runner.Output(cmd.Context(), proc.CmdSpec{
		Name: prog2cBin,
		Args: args,
		Env:  []string{"PATH=" + shimDir + ":" + os.Getenv("PATH")},
	})
	if err != nil {
		return err
	}
	if rt.DryRun {
		return nil
	}

	if outPath == "-" {
		_, err = io.WriteString(rt.Stdout, string(outBytes))
		return err
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return fmt.Errorf("create output dir for %q: %w", outPath, err)
	}
	if err := os.WriteFile(outPath, outBytes, 0o644); err != nil {
		return err
	}
	fmt.Fprintf(rt.Stderr, "generated: %s\n", outPath)
	return nil
}

func splitCommaSet(raw string) []string {
	var res []string
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item != "" && !slices.Contains(res, item) {
			res = append(res, item)
		}
	}
	return res
}

func addUnique(list []string, item string) []string {
	if slices.Contains(list, item) {
		return list
	}
	return append(list, item)
}

func removeItem(list []string, item string) []string {
	out := make([]string, 0, len(list))
	for _, x := range list {
		if x != item {
			out = append(out, x)
		}
	}
	return out
}
