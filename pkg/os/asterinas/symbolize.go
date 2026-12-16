package asterinas

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/syz"
	"github.com/spf13/cobra"
)

// SymbolizeOpts holds all flags for `kia symbolize asterinas`.
type SymbolizeOpts struct {
	LogFile      string
	OutDir       string
	OutLog       string
	Output       string
	SourceDir    string
	ObjDir       string
	SyzkallerDir string
}

func (t *Platform) newSymbolizeCommand(rt *platform.Runtime) *cobra.Command {
	o := &SymbolizeOpts{}
	cmd := &cobra.Command{
		Use:   "asterinas [flags] [logfile]",
		Short: "Clean and symbolize an Asterinas kernel serial console or crash log",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return t.runSymbolize(cmd, rt, o, args)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"source":     "sourcedir",
		"kernel":     "objdir",
		"kernel-obj": "objdir",
	}))
	fs.StringVar(&o.LogFile, "log", "", "input Asterinas console or crash log (default: <repro>/kernel.log)")
	fs.StringVar(&o.OutDir, "outdir", "", "directory for per-crash syz-symbolize reports")
	fs.StringVar(&o.OutLog, "outlog", "", "symbolized report output path, or '-' for stdout")
	fs.StringVar(&o.Output, "output", "", "alias for -outlog (omits -outdir unless -outdir is passed)")
	fs.StringVar(&o.SourceDir, "sourcedir", "", "Asterinas kernel source directory (alias: -source)")
	fs.StringVar(&o.ObjDir, "objdir", "", "directory containing Asterinas vmlinux or direct ELF path")
	fs.StringVar(&o.SyzkallerDir, "syzkaller", "", "syzkaller checkout directory")
	return cmd
}

func (t *Platform) runSymbolize(cmd *cobra.Command, rt *platform.Runtime, o *SymbolizeOpts, args []string) error {
	fs := cmd.Flags()
	paths := t.DefaultPaths(rt.Workspace)

	logPath := o.LogFile
	if len(args) == 1 {
		if logPath != "" {
			return proc.UsageError("cannot specify both -log and a positional logfile")
		}
		logPath = args[0]
	}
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
	objArg := o.ObjDir
	if objArg == "" {
		objArg = srcDir
	}

	tmpDir, err := os.MkdirTemp("", "kia-asterinas-sym-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	objDir := objArg
	if isRegularFile(objArg) {
		realELF, err := realPathAbs(objArg)
		if err != nil {
			return err
		}
		if filepath.Base(realELF) == "vmlinux" {
			objDir = filepath.Dir(realELF)
		} else {
			linkDir := filepath.Join(tmpDir, "obj")
			if err := os.MkdirAll(linkDir, 0o755); err != nil {
				return err
			}
			if err := os.Symlink(realELF, filepath.Join(linkDir, "vmlinux")); err != nil {
				return err
			}
			objDir = linkDir
		}
	}

	outLog := o.OutLog
	useOutDir := true
	if o.Output != "" {
		outLog = o.Output
		if !fs.Changed("outdir") {
			useOutDir = false
		}
	}
	if outLog == "" {
		outLog = filepath.Join(paths.ReproDir, "symbolize.log")
	}
	outDir := o.OutDir
	if outDir == "" && useOutDir {
		outDir = filepath.Join(paths.ReproDir, "symbolize")
	}

	syzDir := o.SyzkallerDir
	if syzDir == "" {
		syzDir = paths.SyzkallerDir
	}
	symBin, err := syz.EnsureHostTool(cmd.Context(), rt.Runner, syzDir, syz.ToolSymbolize, 8)
	if err != nil {
		return err
	}

	cleanLogPath := filepath.Join(tmpDir, "kernel.clean.log")
	symbArgs := []string{
		"-os=linux",
		"-arch=amd64",
		"-kernel_src=" + srcDir,
		"-kernel_obj=" + objDir,
	}
	if useOutDir && outDir != "" {
		symbArgs = append(symbArgs, "-outdir="+outDir)
	}
	symbArgs = append(symbArgs, cleanLogPath)

	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] %s > %s\n", proc.FormatCommand(symBin, symbArgs), outLog)
		return nil
	}

	raw, err := os.ReadFile(logPath)
	if err != nil {
		return err
	}
	if err := os.WriteFile(cleanLogPath, syz.CleanLog(raw), 0o644); err != nil {
		return err
	}
	if useOutDir && outDir != "" {
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			return err
		}
	}

	outBytes, err := rt.Runner.Output(cmd.Context(), proc.CmdSpec{
		Name: symBin,
		Args: symbArgs,
	})
	if err != nil {
		return err
	}
	final := syz.StripCR(outBytes)
	if outLog == "-" {
		_, err = rt.Stdout.Write(final)
		return err
	}
	if err := os.MkdirAll(filepath.Dir(outLog), 0o755); err != nil {
		return err
	}
	return os.WriteFile(outLog, final, 0o644)
}
