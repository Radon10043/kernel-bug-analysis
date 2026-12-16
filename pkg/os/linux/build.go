package linux

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/workspace"
	"github.com/spf13/cobra"
)

// BuildOpts holds flags for `kia build linux`.
type BuildOpts struct {
	SourceDir    string
	ObjDir       string
	Arch         string
	CC           string
	CrossCompile string
	Jobs         int
	Config       string
	Targets      []string
	Clean        bool
}

func (t *Platform) newBuildCommand(rt *platform.Runtime) *cobra.Command {
	o := &BuildOpts{}
	cmd := &cobra.Command{
		Use:   "linux [flags] [-- EXTRA_MAKE_ARGS...]",
		Short: "Build a Linux kernel (mainline or MAINTAINERS worktree)",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			_, extra, err := splitPositionalAndExtra(cmd, args, 0)
			if err != nil {
				return err
			}
			return t.runBuild(cmd, rt, o, extra)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"source": "sourcedir",
	}))
	fs.StringVar(&o.SourceDir, "sourcedir", "", "Linux kernel source directory (alias: -source)")
	fs.StringVar(&o.ObjDir, "objdir", "", "optional out-of-tree build directory (passed as O=<dir>)")
	fs.StringVar(&o.Arch, "arch", "x86_64", "target architecture: x86_64, arm64, riscv64, arm, 386")
	fs.StringVar(&o.CC, "cc", "ccache clang", "compiler command passed to make CC=...")
	fs.StringVar(&o.CrossCompile, "cross-compile", "", "cross-compiler prefix (auto-derived when cross-building)")
	fs.IntVar(&o.Jobs, "jobs", 16, "parallel make jobs")
	fs.StringVar(&o.Config, "config", "", "kernel config file copied to .config when absent or explicitly passed")
	fs.StringSliceVar(&o.Targets, "target", []string{"olddefconfig", "all"}, "make build targets (repeatable or comma-separated)")
	fs.BoolVar(&o.Clean, "clean", false, "run 'make clean' (preserving .config) before building")

	return cmd
}

func (t *Platform) runBuild(cmd *cobra.Command, rt *platform.Runtime, o *BuildOpts, extra []string) error {
	if o.Jobs <= 0 {
		return proc.UsageError("-jobs must be a positive integer (got %d)", o.Jobs)
	}
	archInfo, err := workspace.ResolveLinuxArch(o.Arch)
	if err != nil {
		return proc.UsageError("%v", err)
	}

	paths := t.DefaultPaths(rt.Workspace)
	srcDir := o.SourceDir
	if srcDir == "" {
		srcDir = paths.KernelDir
	}
	srcAbs, err := filepath.Abs(srcDir)
	if err != nil {
		return fmt.Errorf("resolve source dir %q: %w", srcDir, err)
	}
	if _, err := os.Stat(filepath.Join(srcAbs, "Makefile")); err != nil {
		return proc.UsageError("Linux kernel source directory %q does not contain a Makefile", srcAbs)
	}

	objAbs := srcAbs
	if o.ObjDir != "" {
		objAbs, err = filepath.Abs(o.ObjDir)
		if err != nil {
			return fmt.Errorf("resolve objdir %q: %w", o.ObjDir, err)
		}
		if !rt.DryRun {
			if err := os.MkdirAll(objAbs, 0o755); err != nil {
				return fmt.Errorf("create objdir %q: %w", objAbs, err)
			}
		}
	}

	cfgPath := o.Config
	if cfgPath == "" {
		cfgPath = paths.ConfigFile
	}
	dotConfig := filepath.Join(objAbs, ".config")
	_, dotConfigErr := os.Stat(dotConfig)
	copyConfig := cmd.Flags().Changed("config") || os.IsNotExist(dotConfigErr)

	if copyConfig {
		cfgAbs, err := filepath.Abs(cfgPath)
		if err != nil {
			return fmt.Errorf("resolve config %q: %w", cfgPath, err)
		}
		if _, err := os.Stat(cfgAbs); err != nil {
			return proc.UsageError("kernel config %q does not exist", cfgAbs)
		}
		if rt.DryRun {
			fmt.Fprintf(rt.Stdout, "[dry-run] cp %s %s\n", cfgAbs, dotConfig)
		} else {
			if err := copyFileBytes(cfgAbs, dotConfig); err != nil {
				return fmt.Errorf("copy config %q to %q: %w", cfgAbs, dotConfig, err)
			}
		}
	}

	baseArgs := []string{"-C", srcAbs}
	if objAbs != srcAbs {
		baseArgs = append(baseArgs, "O="+objAbs)
	}
	if o.CC != "" {
		baseArgs = append(baseArgs, "CC="+o.CC)
	}

	isCross := archInfo.QEMU != workspace.HostQEMUArch()
	if isCross || cmd.Flags().Changed("arch") {
		baseArgs = append(baseArgs, "ARCH="+archInfo.LinuxMakeArch)
	}

	crossPrefix := o.CrossCompile
	if crossPrefix == "" && isCross {
		if !(workspace.HostQEMUArch() == "x86_64" && archInfo.Canonical == "386") {
			crossPrefix = archInfo.CrossPrefix
		}
	}
	if crossPrefix != "" {
		baseArgs = append(baseArgs, "CROSS_COMPILE="+crossPrefix)
	}

	ctx := cmd.Context()
	if o.Clean {
		cleanArgs := append(append([]string{}, baseArgs...), "clean")
		if err := rt.Runner.Run(ctx, proc.CmdSpec{
			Name: "make",
			Args: cleanArgs,
		}); err != nil {
			return err
		}
	}

	targets := o.Targets
	if len(targets) == 0 {
		targets = []string{"olddefconfig", "all"}
	}
	buildArgs := append([]string{}, baseArgs...)
	buildArgs = append(buildArgs, targets...)
	buildArgs = append(buildArgs, fmt.Sprintf("-j%d", o.Jobs))
	buildArgs = append(buildArgs, extra...)

	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name: "make",
		Args: buildArgs,
	}); err != nil {
		return err
	}

	if rt.DryRun {
		return nil
	}

	if slices.Contains(targets, "all") {
		vmlinux := filepath.Join(objAbs, "vmlinux")
		kimg := filepath.Join(objAbs, archInfo.KernelRelPath)
		if _, err := os.Stat(vmlinux); err != nil {
			return fmt.Errorf("build completed but expected vmlinux %q is missing", vmlinux)
		}
		if _, err := os.Stat(kimg); err != nil {
			return fmt.Errorf("build completed but expected kernel image %q is missing", kimg)
		}
		fmt.Fprintf(rt.Stdout, "[build] vmlinux: %s\n", vmlinux)
		fmt.Fprintf(rt.Stdout, "[build] image:   %s\n", kimg)
	}
	return nil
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
