package netbsd

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/spf13/cobra"
)

// BuildOpts holds flags for `kia build netbsd`.
type BuildOpts struct {
	SourceDir    string
	Config       string
	Arch         string
	Jobs         int
	KernConf     string
	ToolDir      string
	ObjDir       string
	DestDir      string
	Compiler     string
	Tools        bool
	Distribution bool
	Clean        bool
}

func (t *Platform) newBuildCommand(rt *platform.Runtime) *cobra.Command {
	o := &BuildOpts{}
	defaultJobs := runtime.NumCPU()
	if defaultJobs <= 0 {
		defaultJobs = 16
	}

	cmd := &cobra.Command{
		Use:   "netbsd [flags]",
		Short: "Cross-build or natively build a NetBSD kernel via ./build.sh",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return t.runBuild(cmd.Context(), rt, o)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"source": "sourcedir",
	}))
	fs.StringVar(&o.SourceDir, "sourcedir", "", "NetBSD source tree directory (alias: -source)")
	fs.StringVar(&o.Config, "config", "", "kernel configuration file (default: <ws>/config/netbsd/netbsd.config)")
	fs.StringVar(&o.Arch, "arch", "amd64", "target NetBSD machine/architecture")
	fs.IntVar(&o.Jobs, "jobs", defaultJobs, "parallel build jobs")
	fs.StringVar(&o.KernConf, "kernconf", "", "kernel config name (default: SYZKALLER, or GENERIC/ALL/MICROVM)")
	fs.StringVar(&o.ToolDir, "tooldir", "", "NetBSD build.sh TOOLDIR (default: auto-detect sibling ../tools or <src>/build/tools)")
	fs.StringVar(&o.ObjDir, "objdir", "", "NetBSD build.sh OBJDIR (default: <src>/build/obj)")
	fs.StringVar(&o.DestDir, "destdir", "", "NetBSD build.sh DESTDIR (default: auto-detect sibling ../dest or <src>/build/dest)")
	fs.StringVar(&o.Compiler, "compiler", "", "compiler: gcc or clang (default: auto-detect from TOOLDIR, else gcc)")
	fs.BoolVar(&o.Tools, "tools", false, "rebuild NetBSD cross-tools before building kernel")
	fs.BoolVar(&o.Distribution, "distribution", false, "also build userland distribution into DESTDIR")
	fs.BoolVar(&o.Clean, "clean", false, "perform a clean rebuild (omit -u and rebuild tools)")
	return cmd
}

// BuildPlan describes the resolved NetBSD ./build.sh invocation steps.
type BuildPlan struct {
	SourceDir  string
	ConfigPath string
	ConfDst    string
	Arch       string
	KernConf   string
	Compiler   string
	ToolDir    string
	ObjDir     string
	DestDir    string
	BaseArgs   []string
	NeedTools  bool
	ToolsStamp string
}

// ResolveBuildPlan validates BuildOpts and computes the exact NetBSD build.sh
// directories, compiler, and base flags.
func ResolveBuildPlan(paths platform.Paths, o *BuildOpts) (*BuildPlan, error) {
	if o.Jobs <= 0 {
		return nil, proc.UsageError("-jobs must be a positive integer (got %d)", o.Jobs)
	}
	if o.Compiler != "" && o.Compiler != "gcc" && o.Compiler != "clang" {
		return nil, proc.UsageError("unsupported -compiler %q (expected 'gcc' or 'clang')", o.Compiler)
	}

	srcDir := o.SourceDir
	if srcDir == "" {
		srcDir = paths.KernelDir
	}
	if st, err := os.Stat(srcDir); err != nil || !st.IsDir() {
		return nil, proc.UsageError("NetBSD source directory %q does not exist", srcDir)
	}
	if !isExecutableFile(filepath.Join(srcDir, "build.sh")) {
		return nil, proc.UsageError("%q is not found or not executable; point -sourcedir to a NetBSD src checkout", filepath.Join(srcDir, "build.sh"))
	}
	srcAbs, err := realPathAbs(srcDir)
	if err != nil {
		return nil, err
	}

	cfgPath := o.Config
	if cfgPath == "" {
		cfgPath = paths.ConfigFile
	}
	if !isRegularFile(cfgPath) {
		return nil, proc.UsageError("NetBSD kernel config %q does not exist", cfgPath)
	}
	cfgAbs, err := realPathAbs(cfgPath)
	if err != nil {
		return nil, err
	}

	arch := o.Arch
	if arch == "" {
		arch = "amd64"
	}

	kernConf := o.KernConf
	if kernConf == "" {
		base := filepath.Base(cfgAbs)
		switch base {
		case "GENERIC", "ALL", "MICROVM":
			kernConf = base
		default:
			kernConf = "SYZKALLER"
		}
	}

	buildRoot := filepath.Join(srcAbs, "build")
	toolDir := o.ToolDir
	if toolDir == "" {
		if !isExecutableFile(filepath.Join(buildRoot, "tools", "bin", "nbconfig")) &&
			isExecutableFile(filepath.Join(srcAbs, "..", "tools", "bin", "nbconfig")) {
			toolDir = filepath.Join(srcAbs, "..", "tools")
		} else {
			toolDir = filepath.Join(buildRoot, "tools")
		}
	}
	toolAbs, err := realPathAbs(toolDir)
	if err != nil {
		return nil, err
	}

	objDir := o.ObjDir
	if objDir == "" {
		objDir = filepath.Join(buildRoot, "obj")
	}
	objAbs, err := realPathAbs(objDir)
	if err != nil {
		return nil, err
	}

	destDir := o.DestDir
	if destDir == "" {
		if !HasSysroot(filepath.Join(buildRoot, "dest")) &&
			HasSysroot(filepath.Join(srcAbs, "..", "dest")) {
			destDir = filepath.Join(srcAbs, "..", "dest")
		} else {
			destDir = filepath.Join(buildRoot, "dest")
		}
	}
	destAbs, err := realPathAbs(destDir)
	if err != nil {
		return nil, err
	}

	triple := ArchTriple(arch)
	compiler := o.Compiler
	if compiler == "" {
		if isExecutableFile(filepath.Join(toolAbs, "bin", triple+"-clang")) &&
			!isExecutableFile(filepath.Join(toolAbs, "bin", triple+"-gcc")) {
			compiler = "clang"
		} else {
			compiler = "gcc"
		}
	}

	baseArgs := []string{
		"-m", arch,
		"-U",
		"-j", fmt.Sprintf("%d", o.Jobs),
		"-T", toolAbs,
		"-O", objAbs,
		"-D", destAbs,
		"-V", "MKCTF=no",
	}
	if !o.Clean {
		baseArgs = append(baseArgs, "-u")
	}
	if compiler == "clang" {
		baseArgs = append(baseArgs, "-V", "MKLLVM=yes", "-V", "MKGCC=no", "-V", "HAVE_LLVM=yes")
	}

	toolsStamp := filepath.Join(toolAbs, fmt.Sprintf(".tools.%s.%s.done", arch, compiler))
	needTools := false
	if o.Tools || o.Clean {
		needTools = true
	} else if !isExecutableFile(filepath.Join(toolAbs, "bin", "nbconfig")) ||
		!isExecutableFile(filepath.Join(toolAbs, "bin", "nbmake-"+arch)) {
		needTools = true
	} else if !isRegularFile(toolsStamp) && !isExecutableFile(filepath.Join(toolAbs, "bin", "nbmake")) {
		needTools = true
	}

	confDst := filepath.Join(srcAbs, "sys", "arch", arch, "conf", kernConf)
	return &BuildPlan{
		SourceDir:  srcAbs,
		ConfigPath: cfgAbs,
		ConfDst:    confDst,
		Arch:       arch,
		KernConf:   kernConf,
		Compiler:   compiler,
		ToolDir:    toolAbs,
		ObjDir:     objAbs,
		DestDir:    destAbs,
		BaseArgs:   baseArgs,
		NeedTools:  needTools,
		ToolsStamp: toolsStamp,
	}, nil
}

func (t *Platform) runBuild(ctx context.Context, rt *platform.Runtime, o *BuildOpts) error {
	paths := t.DefaultPaths(rt.Workspace)
	plan, err := ResolveBuildPlan(paths, o)
	if err != nil {
		return err
	}

	if !rt.DryRun {
		for _, d := range []string{plan.ToolDir, plan.ObjDir, plan.DestDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				return fmt.Errorf("create build dir %q: %w", d, err)
			}
		}
	}

	confDstAbs, _ := realPathAbs(plan.ConfDst)
	if plan.ConfigPath != confDstAbs {
		if rt.DryRun {
			fmt.Fprintf(rt.Stdout, "[dry-run] cp %s %s\n", plan.ConfigPath, plan.ConfDst)
		} else {
			if err := copyFileBytes(plan.ConfigPath, plan.ConfDst); err != nil {
				return fmt.Errorf("copy kernel config %q to %q: %w", plan.ConfigPath, plan.ConfDst, err)
			}
		}
	}

	if !rt.DryRun {
		fmt.Fprintf(rt.Stdout, "building NetBSD kernel (%s, arch=%s, compiler=%s) ...\n", plan.KernConf, plan.Arch, plan.Compiler)
		fmt.Fprintf(rt.Stdout, "  src:   %s\n  tools: %s\n  obj:   %s\n  dest:  %s\n",
			plan.SourceDir, plan.ToolDir, plan.ObjDir, plan.DestDir)
	}

	runBuildSH := func(extraArgs ...string) error {
		args := append(append([]string{}, plan.BaseArgs...), extraArgs...)
		return rt.Runner.Run(ctx, proc.CmdSpec{
			Name: "./build.sh",
			Args: args,
			Dir:  plan.SourceDir,
		})
	}

	if plan.NeedTools {
		if err := runBuildSH("tools"); err != nil {
			return err
		}
		if !rt.DryRun {
			_ = os.WriteFile(plan.ToolsStamp, nil, 0o644)
		}
	}

	if o.Distribution {
		if err := runBuildSH("distribution"); err != nil {
			return err
		}
	}

	if err := runBuildSH("kernel.gdb=" + plan.KernConf); err != nil {
		return err
	}
	if rt.DryRun {
		return nil
	}

	kernDir := filepath.Join(plan.ObjDir, "sys", "arch", plan.Arch, "compile", plan.KernConf)
	if !isRegularFile(filepath.Join(kernDir, "netbsd")) {
		found := findNetBSDByKernConf(plan.ObjDir, plan.KernConf)
		if found != "" {
			kernDir = filepath.Dir(found)
		}
	}
	builtKern := filepath.Join(kernDir, "netbsd")
	if !isRegularFile(builtKern) {
		return fmt.Errorf("build finished but compiled 'netbsd' was not found under %q", plan.ObjDir)
	}

	if err := forceSymlink(builtKern, filepath.Join(plan.ObjDir, "netbsd")); err != nil {
		return err
	}
	builtGDB := filepath.Join(kernDir, "netbsd.gdb")
	if isRegularFile(builtGDB) {
		if err := forceSymlink(builtGDB, filepath.Join(plan.ObjDir, "netbsd.gdb")); err != nil {
			return err
		}
	}

	fmt.Fprintf(rt.Stdout, "[build] kernel:  %s\n", builtKern)
	if isRegularFile(builtGDB) {
		fmt.Fprintf(rt.Stdout, "[build] symbols: %s\n", builtGDB)
	}
	fmt.Fprintf(rt.Stdout, "[build] staged:  %s and %s\n",
		filepath.Join(plan.ObjDir, "netbsd"), filepath.Join(plan.ObjDir, "netbsd.gdb"))
	return nil
}

func findNetBSDByKernConf(objDir, kernConf string) string {
	var found string
	suffix := string(filepath.Separator) + kernConf + string(filepath.Separator) + "netbsd"
	_ = filepath.WalkDir(objDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, rerr := filepath.Rel(objDir, p)
		if rerr == nil && rel != "." && d.IsDir() && strings.Count(rel, string(filepath.Separator))+1 >= 6 {
			return filepath.SkipDir
		}
		if !d.IsDir() && strings.HasSuffix(p, suffix) {
			found = p
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

func forceSymlink(targetPath, linkPath string) error {
	_ = os.Remove(linkPath)
	return os.Symlink(targetPath, linkPath)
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
