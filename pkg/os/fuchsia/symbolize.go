package fuchsia

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/syz"
	"github.com/spf13/cobra"
)

// SymbolizeOpts holds all flags for `kia symbolize fuchsia`.
type SymbolizeOpts struct {
	platform.CommonSymbolizeOpts
	OutDirOut         string
	FuchsiaSymbolizer bool
	BuildIDDirs       []string
}

func (t *Platform) newSymbolizeCommand(rt *platform.Runtime) *cobra.Command {
	o := &SymbolizeOpts{}
	cmd := &cobra.Command{
		Use:   "fuchsia [flags] [logfile]",
		Short: "Clean and symbolize a Fuchsia (Zircon or Starnix) console or crash log",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return t.runSymbolize(cmd, rt, o, args)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"source":        "sourcedir",
		"kernel":        "objdir",
		"kernel-obj":    "objdir",
		"board":         "arch",
		"ffx-symbolize": "fuchsia-symbolizer",
	}))
	platform.BindCommonSymbolizeFlags(fs, &o.CommonSymbolizeOpts, platform.CommonSymbolizeOpts{
		Arch: "x64",
	})
	fs.StringVar(&o.OutDirOut, "build-outdir", "", "Fuchsia GN build output directory (default: out/<board>)")
	fs.BoolVar(&o.FuchsiaSymbolizer, "fuchsia-symbolizer", false, "pipe log through Fuchsia's native host symbolizer / ffx debug symbolize using .build-id (alias: -ffx-symbolize)")
	fs.StringArrayVar(&o.BuildIDDirs, "build-id-dir", nil, "extra .build-id directory for -fuchsia-symbolizer (repeatable)")
	return cmd
}

func (t *Platform) runSymbolize(cmd *cobra.Command, rt *platform.Runtime, o *SymbolizeOpts, args []string) error {
	archInfo, err := NormalizeArch(o.Arch)
	if err != nil {
		return err
	}

	paths := t.DefaultPaths(rt.Workspace)
	logPath := o.Log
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
	if !isDir(srcDir) {
		return proc.UsageError("Fuchsia source directory %q does not exist", srcDir)
	}
	srcAbs, err := realPathAbs(srcDir)
	if err != nil {
		return err
	}
	buildOutDir := ResolveOutDir(srcAbs, o.OutDirOut, archInfo.Board)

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

	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		return fmt.Errorf("read kernel log %q: %w", logPath, err)
	}
	cleaned := syz.CleanLog(rawLog)

	ctx := cmd.Context()
	var rawOut []byte

	if o.FuchsiaSymbolizer {
		rawOut, err = t.runNativeFuchsiaSymbolizer(ctx, rt, srcAbs, buildOutDir, o.BuildIDDirs, cleaned)
		if err != nil {
			return err
		}
	} else {
		tmpDir, err := os.MkdirTemp("", "kia-fuchsia-symbolize-*")
		if err != nil {
			return fmt.Errorf("create temp dir: %w", err)
		}
		defer os.RemoveAll(tmpDir)

		objAbs, err := resolveFuchsiaObjDir(o.ObjDir, buildOutDir, archInfo.Board, tmpDir)
		if err != nil {
			return err
		}
		zirconELF := filepath.Join(objAbs, "zircon.elf")
		if !isRegularFile(zirconELF) {
			return proc.UsageError("%q not found (hint: build with 'kia build fuchsia', stage with 'kia create-image fuchsia', or pass -objdir)", zirconELF)
		}

		cleanLogPath := filepath.Join(tmpDir, "kernel.clean.log")
		if err := os.WriteFile(cleanLogPath, cleaned, 0o644); err != nil {
			return fmt.Errorf("write cleaned log: %w", err)
		}

		syzDir := o.Syzkaller
		if syzDir == "" {
			syzDir = paths.SyzkallerDir
		}
		symbBin, err := syz.EnsureHostTool(ctx, rt.Runner, syzDir, syz.ToolSymbolize, 8)
		if err != nil {
			return err
		}

		symbArgs := []string{
			"-os=fuchsia",
			"-arch=" + archInfo.Syz,
			"-kernel_src=" + srcAbs,
			"-kernel_obj=" + objAbs,
		}
		if useOutDir && outDir != "" {
			if !rt.DryRun {
				if err := os.MkdirAll(outDir, 0o755); err != nil {
					return fmt.Errorf("create outdir %q: %w", outDir, err)
				}
			}
			symbArgs = append(symbArgs, "-outdir="+outDir)
		}
		symbArgs = append(symbArgs, cleanLogPath)
		rawOut, err = rt.Runner.Output(ctx, proc.CmdSpec{
			Name: symbBin,
			Args: symbArgs,
		})
		if err != nil {
			return err
		}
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

func (t *Platform) runNativeFuchsiaSymbolizer(
	ctx context.Context,
	rt *platform.Runtime,
	srcAbs, buildOutDir string,
	extraBuildIDDirs []string,
	cleanedLog []byte,
) ([]byte, error) {
	var buildIDDirs []string
	if buildOutDir != "" {
		defaultBID := filepath.Join(buildOutDir, ".build-id")
		if isDir(defaultBID) {
			buildIDDirs = append(buildIDDirs, defaultBID)
		}
	}
	for _, d := range extraBuildIDDirs {
		if !isDir(d) {
			return nil, proc.UsageError("-build-id-dir %q does not exist", d)
		}
		abs, err := realPathAbs(d)
		if err != nil {
			return nil, err
		}
		buildIDDirs = append(buildIDDirs, abs)
	}

	env := []string{"FUCHSIA_ANALYTICS_DISABLED=1"}
	if symBin := ResolvePrebuiltTool(srcAbs, buildOutDir, "symbolizer"); symBin != "" {
		args := make([]string, 0, len(buildIDDirs))
		for _, d := range buildIDDirs {
			args = append(args, "--build-id-dir="+d)
		}
		return rt.Runner.Output(ctx, proc.CmdSpec{
			Name:  symBin,
			Args:  args,
			Env:   env,
			Stdin: bytes.NewReader(cleanedLog),
		})
	}
	if ffxBin := ResolvePrebuiltTool(srcAbs, buildOutDir, "ffx"); ffxBin != "" {
		return rt.Runner.Output(ctx, proc.CmdSpec{
			Name:  ffxBin,
			Args:  []string{"debug", "symbolize"},
			Dir:   srcAbs,
			Env:   env,
			Stdin: bytes.NewReader(cleanedLog),
		})
	}
	if rt.DryRun {
		args := make([]string, 0, len(buildIDDirs))
		for _, d := range buildIDDirs {
			args = append(args, "--build-id-dir="+d)
		}
		return rt.Runner.Output(ctx, proc.CmdSpec{
			Name:  "symbolizer",
			Args:  args,
			Env:   env,
			Stdin: bytes.NewReader(cleanedLog),
		})
	}
	return nil, proc.UsageError("neither Fuchsia 'symbolizer' nor 'ffx' found under %q or PATH", buildOutDir)
}

func resolveFuchsiaObjDir(objArg, buildOutDir, board, tmpDir string) (string, error) {
	if objArg != "" {
		st, err := os.Stat(objArg)
		if err != nil {
			return "", proc.UsageError("kernel obj path %q does not exist", objArg)
		}
		if st.IsDir() {
			absDir, err := realPathAbs(objArg)
			if err != nil {
				return "", err
			}
			if isRegularFile(filepath.Join(absDir, "zircon.elf")) {
				return absDir, nil
			}
			// Allow passing a directory holding vmzircon / vmzircon.with-tests / physzircon.
			for _, alt := range []string{"vmzircon.with-tests", "vmzircon", "physzircon"} {
				cand := filepath.Join(absDir, alt)
				if isRegularFile(cand) {
					return stageZirconSymlink(cand, tmpDir)
				}
			}
			return absDir, nil
		}
		realFile, err := realPathAbs(objArg)
		if err != nil {
			return "", err
		}
		if filepath.Base(realFile) == "zircon.elf" {
			return filepath.Dir(realFile), nil
		}
		return stageZirconSymlink(realFile, tmpDir)
	}

	resolved := ResolveKernelELF(buildOutDir, board, true)
	if !isRegularFile(resolved) {
		return filepath.Join(buildOutDir, "syzkaller", "obj"), nil
	}
	realFile, err := realPathAbs(resolved)
	if err != nil {
		return "", err
	}
	if filepath.Base(realFile) == "zircon.elf" {
		return filepath.Dir(realFile), nil
	}
	return stageZirconSymlink(realFile, tmpDir)
}

func stageZirconSymlink(realFile, tmpDir string) (string, error) {
	linkDir := filepath.Join(tmpDir, "obj")
	if err := os.MkdirAll(linkDir, 0o755); err != nil {
		return "", err
	}
	if err := os.Symlink(realFile, filepath.Join(linkDir, "zircon.elf")); err != nil {
		return "", err
	}
	return linkDir, nil
}
