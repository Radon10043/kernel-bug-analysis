package freebsd

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/spf13/cobra"
)

// BuildOpts holds flags for `kia build freebsd`.
type BuildOpts struct {
	SourceDir   string
	Config      string
	Arch        string
	Jobs        int
	KernConf    string
	CrossBinDir string
	Toolchain   bool
	BuildWorld  bool
	Clean       bool
}

func (t *Platform) newBuildCommand(rt *platform.Runtime) *cobra.Command {
	o := &BuildOpts{}
	defaultJobs := runtime.NumCPU()
	if defaultJobs <= 0 {
		defaultJobs = 16
	}
	defaultArch := runtime.GOARCH
	if defaultArch != "amd64" && defaultArch != "arm64" {
		defaultArch = "amd64"
	}

	cmd := &cobra.Command{
		Use:   "freebsd [flags]",
		Short: "Cross-build (on Linux) or natively build a FreeBSD kernel",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return t.runBuild(cmd.Context(), rt, o)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"source": "sourcedir",
	}))
	fs.StringVar(&o.SourceDir, "sourcedir", "", "FreeBSD source tree directory (alias: -source)")
	fs.StringVar(&o.Config, "config", "", "kernel configuration file (default: <ws>/config/freebsd/freebsd.config)")
	fs.StringVar(&o.Arch, "arch", defaultArch, "target FreeBSD architecture (amd64, arm64)")
	fs.IntVar(&o.Jobs, "jobs", defaultJobs, "parallel build jobs")
	fs.StringVar(&o.KernConf, "kernconf", "", "kernel config name (default: ident from -config, or SYZKALLER)")
	fs.StringVar(&o.CrossBinDir, "cross-bindir", "", "directory containing clang cross-toolchain (default: auto-detect from clang in PATH)")
	fs.BoolVar(&o.Toolchain, "toolchain", false, "rebuild kernel-toolchain before buildkernel (Linux host)")
	fs.BoolVar(&o.BuildWorld, "buildworld", false, "run full buildworld instead of kernel-toolchain (Linux host)")
	fs.BoolVar(&o.Clean, "clean", false, "perform a clean rebuild instead of -no-clean")
	return cmd
}

func resolveCrossBinDir(explicit string) (string, error) {
	if explicit != "" {
		if isExecutableFile(filepath.Join(explicit, "clang")) {
			return realPathAbs(explicit)
		}
		return "", proc.UsageError("clang not found in -cross-bindir %q", explicit)
	}
	if clangPath, err := exec.LookPath("clang"); err == nil {
		return filepath.Dir(clangPath), nil
	}
	return "", proc.UsageError("clang not found in PATH; install LLVM/clang or pass -cross-bindir")
}

func (t *Platform) runBuild(ctx context.Context, rt *platform.Runtime, o *BuildOpts) error {
	if o.Jobs <= 0 {
		return proc.UsageError("-jobs must be a positive integer (got %d)", o.Jobs)
	}

	paths := t.DefaultPaths(rt.Workspace)
	srcDir := o.SourceDir
	if srcDir == "" {
		srcDir = paths.KernelDir
	}
	if st, err := os.Stat(srcDir); err != nil || !st.IsDir() {
		return proc.UsageError("FreeBSD source directory %q does not exist", srcDir)
	}
	srcAbs, err := realPathAbs(srcDir)
	if err != nil {
		return err
	}

	cfgPath := o.Config
	if cfgPath == "" {
		cfgPath = paths.ConfigFile
	}
	if !isRegularFile(cfgPath) {
		return proc.UsageError("FreeBSD kernel config %q does not exist", cfgPath)
	}
	cfgAbs, err := realPathAbs(cfgPath)
	if err != nil {
		return err
	}

	arch := o.Arch
	if arch == "" {
		arch = "amd64"
	}

	kernConf := o.KernConf
	if kernConf == "" {
		kernConf = ParseKernConf(cfgAbs)
	}

	confDst := filepath.Join(srcAbs, "sys", arch, "conf", kernConf)
	confDstAbs, _ := realPathAbs(confDst)
	if cfgAbs != confDstAbs {
		if rt.DryRun {
			fmt.Fprintf(rt.Stdout, "[dry-run] cp %s %s\n", cfgAbs, confDst)
		} else {
			if err := copyFileBytes(cfgAbs, confDst); err != nil {
				return fmt.Errorf("copy config %q to %q: %w", cfgAbs, confDst, err)
			}
		}
	}

	if runtime.GOOS == "freebsd" {
		return t.buildOnFreeBSD(ctx, rt, srcAbs, arch, kernConf, o)
	}
	return t.buildOnLinux(ctx, rt, srcAbs, arch, kernConf, o)
}

func (t *Platform) buildOnLinux(ctx context.Context, rt *platform.Runtime, srcAbs, arch, kernConf string, o *BuildOpts) error {
	makePy := filepath.Join(srcAbs, "tools", "build", "make.py")
	if !isRegularFile(makePy) {
		return proc.UsageError("%q not found; point -sourcedir to a freebsd-src checkout", makePy)
	}
	crossBinDir, err := resolveCrossBinDir(o.CrossBinDir)
	if err != nil {
		if rt.DryRun {
			crossBinDir = "/usr/bin"
		} else {
			return err
		}
	}

	cleanArg := "--no-clean"
	if o.Clean {
		cleanArg = "--clean"
	}

	objDir := filepath.Join(srcAbs, "build")
	distDir := filepath.Join(objDir, "dist")
	stamp := filepath.Join(objDir, fmt.Sprintf(".kernel-toolchain.%s.done", arch))
	if !rt.DryRun {
		if err := os.MkdirAll(distDir, 0o755); err != nil {
			return err
		}
	}

	runMakePy := func(cleanFlag string, targets ...string) error {
		args := []string{
			"-j", fmt.Sprintf("%d", o.Jobs),
			cleanFlag,
			"--cross-bindir=" + crossBinDir,
			"TARGET=" + arch,
			"TARGET_ARCH=" + arch,
		}
		args = append(args, targets...)
		return rt.Runner.Run(ctx, proc.CmdSpec{
			Name: makePy,
			Args: args,
			Dir:  srcAbs,
			Env:  []string{"MAKEOBJDIRPREFIX=" + objDir},
		})
	}

	if o.BuildWorld {
		if err := runMakePy(cleanArg, "buildworld"); err != nil {
			return err
		}
		if !rt.DryRun {
			_ = os.WriteFile(stamp, nil, 0o644)
		}
	} else if o.Toolchain || o.Clean || !isRegularFile(stamp) {
		if err := runMakePy(cleanArg, "kernel-toolchain"); err != nil {
			return err
		}
		if !rt.DryRun {
			_ = os.WriteFile(stamp, nil, 0o644)
		}
	}

	if err := runMakePy(cleanArg, "buildkernel", "KERNCONF="+kernConf); err != nil {
		return err
	}

	distBoot := filepath.Join(distDir, "boot", "kernel")
	distDebug := filepath.Join(distDir, "usr", "lib", "debug", "boot", "kernel")
	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] rm -rf %s %s && mkdir -p %s\n", distBoot, distDebug, distBoot)
	} else {
		_ = os.RemoveAll(distBoot)
		_ = os.RemoveAll(distDebug)
		if err := os.MkdirAll(distBoot, 0o755); err != nil {
			return err
		}
	}

	if err := runMakePy("--no-clean", "installkernel", "KERNCONF="+kernConf, "DESTDIR="+distDir); err != nil {
		return err
	}

	if !rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[build] kernel staged at: %s\n", distBoot)
	}
	return nil
}

func (t *Platform) buildOnFreeBSD(ctx context.Context, rt *platform.Runtime, srcAbs, arch, kernConf string, o *BuildOpts) error {
	confDir := filepath.Join(srcAbs, "sys", arch, "conf")
	compileDir := filepath.Join(srcAbs, "sys", arch, "compile", kernConf)
	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name: "config",
		Args: []string{kernConf},
		Dir:  confDir,
	}); err != nil {
		return err
	}
	if o.Clean {
		if err := rt.Runner.Run(ctx, proc.CmdSpec{Name: "make", Args: []string{"cleandepend"}, Dir: compileDir}); err != nil {
			return err
		}
		if err := rt.Runner.Run(ctx, proc.CmdSpec{Name: "make", Args: []string{"depend"}, Dir: compileDir}); err != nil {
			return err
		}
	}
	return rt.Runner.Run(ctx, proc.CmdSpec{
		Name: "make",
		Args: []string{fmt.Sprintf("-j%d", o.Jobs)},
		Dir:  compileDir,
	})
}

func copyFileBytes(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
