package freebsd

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/syz"
	"github.com/spf13/cobra"
)

// SymbolizeOpts holds all flags for `kia symbolize freebsd`.
type SymbolizeOpts struct {
	platform.CommonSymbolizeOpts
}

func (t *Platform) newSymbolizeCommand(rt *platform.Runtime) *cobra.Command {
	o := &SymbolizeOpts{}
	cmd := &cobra.Command{
		Use:   "freebsd [flags]",
		Short: "Clean and symbolize a FreeBSD kernel console or crash log against kernel.full",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return t.runSymbolize(cmd, rt, o)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"kernel-obj": "objdir",
	}))
	platform.BindCommonSymbolizeFlags(fs, &o.CommonSymbolizeOpts, platform.CommonSymbolizeOpts{
		Arch: "amd64",
	})
	return cmd
}

func (t *Platform) runSymbolize(cmd *cobra.Command, rt *platform.Runtime, o *SymbolizeOpts) error {
	paths := t.DefaultPaths(rt.Workspace)
	logPath := o.Log
	if logPath == "" {
		logPath = filepath.Join(paths.ReproDir, "kernel.log")
	}
	if !isRegularFile(logPath) {
		return proc.UsageError("kernel log %q does not exist", logPath)
	}

	srcDir := o.SourceDir
	if srcDir == "" {
		srcDir = paths.KernelDir
	}
	arch := o.Arch
	if arch == "" {
		arch = "amd64"
	}

	outDir := o.OutDir
	if outDir == "" {
		outDir = filepath.Join(paths.ReproDir, "symbolize")
	}
	outLog := o.OutLog
	if outLog == "" {
		outLog = filepath.Join(paths.ReproDir, "symbolize.log")
	}

	useOutDir := true
	explicitOutDir := cmd.Flags().Changed("outdir")
	if o.Output != "" {
		outLog = o.Output
		if !explicitOutDir {
			useOutDir = false
		}
	}

	tmpDir, err := os.MkdirTemp("", "kia-freebsd-symbolize-*")
	if err != nil {
		return fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	objDir, err := ResolveKernelFullDir(o.ObjDir, srcDir, tmpDir)
	if err != nil {
		return err
	}

	syzDir := o.Syzkaller
	if syzDir == "" {
		syzDir = paths.SyzkallerDir
	}
	symbBin, err := syz.EnsureHostTool(cmd.Context(), rt.Runner, syzDir, syz.ToolSymbolize, 8)
	if err != nil {
		return err
	}

	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		return fmt.Errorf("read kernel log %q: %w", logPath, err)
	}
	cleanLogPath := filepath.Join(tmpDir, "kernel.clean.log")
	if err := os.WriteFile(cleanLogPath, syz.CleanLog(rawLog), 0o644); err != nil {
		return fmt.Errorf("write cleaned log: %w", err)
	}

	symbArgs := []string{
		"-os=freebsd",
		"-arch=" + arch,
		"-kernel_src=" + srcDir,
	}
	if useOutDir && outDir != "" {
		if !rt.DryRun {
			if err := os.MkdirAll(outDir, 0o755); err != nil {
				return fmt.Errorf("create outdir %q: %w", outDir, err)
			}
		}
		symbArgs = append(symbArgs, "-outdir="+outDir)
	}
	if objDir != "" {
		symbArgs = append(symbArgs, "-kernel_obj="+objDir)
	}
	symbArgs = append(symbArgs, cleanLogPath)

	rawOut, err := rt.Runner.Output(cmd.Context(), proc.CmdSpec{
		Name: symbBin,
		Args: symbArgs,
	})
	if err != nil {
		return err
	}
	if rt.DryRun {
		return nil
	}

	finalBytes := syz.StripCR(rawOut)
	if outLog == "-" {
		_, err = rt.Stdout.Write(finalBytes)
		return err
	}
	if err := os.MkdirAll(filepath.Dir(outLog), 0o755); err != nil {
		return fmt.Errorf("create parent dir for %q: %w", outLog, err)
	}
	return os.WriteFile(outLog, finalBytes, 0o644)
}
