package linux

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/syz"
	"github.com/Radon10043/kia/pkg/workspace"
	"github.com/spf13/cobra"
)

// SymbolizeOpts holds all flags for `kia symbolize linux`.
type SymbolizeOpts struct {
	platform.CommonSymbolizeOpts
	DecodeStacktrace bool
}

func (t *Platform) newSymbolizeCommand(rt *platform.Runtime) *cobra.Command {
	o := &SymbolizeOpts{}
	cmd := &cobra.Command{
		Use:   "linux [flags]",
		Short: "Clean and symbolize a Linux kernel serial console or crash log",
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
	fs.BoolVar(&o.DecodeStacktrace, "decode-stacktrace", false, "use Linux scripts/decode_stacktrace.sh instead of syz-symbolize")
	return cmd
}

func (t *Platform) runSymbolize(cmd *cobra.Command, rt *platform.Runtime, o *SymbolizeOpts) error {
	archInfo, err := workspace.ResolveLinuxArch(o.Arch)
	if err != nil {
		return proc.UsageError("%v", err)
	}

	paths := t.DefaultPaths(rt.Workspace)
	logPath := o.Log
	if logPath == "" {
		logPath = filepath.Join(paths.ReproDir, "kernel.log")
	}
	if st, err := os.Stat(logPath); err != nil || st.IsDir() {
		return proc.UsageError("kernel log %q does not exist", logPath)
	}

	srcDir := o.SourceDir
	if srcDir == "" {
		srcDir = paths.KernelDir
	}
	if st, err := os.Stat(srcDir); err != nil || !st.IsDir() {
		return proc.UsageError("kernel source directory %q does not exist", srcDir)
	}
	srcAbs, err := realPathAbs(srcDir)
	if err != nil {
		return err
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

	tmpDir, err := os.MkdirTemp("", "kia-linux-symbolize-*")
	if err != nil {
		return fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	objAbs, err := resolveLinuxObjDir(o.ObjDir, srcAbs, tmpDir)
	if err != nil {
		return err
	}
	vmlinuxPath := filepath.Join(objAbs, "vmlinux")
	if st, err := os.Stat(vmlinuxPath); err != nil || st.IsDir() {
		return proc.UsageError("%q not found (hint: build kernel with 'kia build linux' or pass -objdir)", vmlinuxPath)
	}

	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		return fmt.Errorf("read kernel log %q: %w", logPath, err)
	}
	cleaned := syz.CleanLog(rawLog)
	cleanLogPath := filepath.Join(tmpDir, "kernel.clean.log")
	if err := os.WriteFile(cleanLogPath, []byte(cleaned), 0o644); err != nil {
		return fmt.Errorf("write cleaned log: %w", err)
	}

	ctx := cmd.Context()
	var rawOut []byte

	if o.DecodeStacktrace {
		decodeSH := filepath.Join(srcAbs, "scripts", "decode_stacktrace.sh")
		if st, err := os.Stat(decodeSH); err != nil || st.IsDir() {
			return proc.UsageError("%q not found in kernel source tree", decodeSH)
		}
		rawOut, err = rt.Runner.Output(ctx, proc.CmdSpec{
			Name:  "bash",
			Args:  []string{decodeSH, vmlinuxPath, srcAbs},
			Stdin: bytes.NewReader([]byte(cleaned)),
		})
		if err != nil {
			return err
		}
	} else {
		syzDir := o.Syzkaller
		if syzDir == "" {
			syzDir = paths.SyzkallerDir
		}
		symbBin, err := syz.EnsureHostTool(ctx, rt.Runner, syzDir, syz.ToolSymbolize, 8)
		if err != nil {
			return err
		}
		symbArgs := []string{
			"-os=linux",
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

func resolveLinuxObjDir(objArg, srcAbs, tmpDir string) (string, error) {
	if objArg == "" {
		return srcAbs, nil
	}
	st, err := os.Stat(objArg)
	if err != nil {
		return "", proc.UsageError("kernel obj path %q does not exist", objArg)
	}
	if st.IsDir() {
		return realPathAbs(objArg)
	}
	realFile, err := realPathAbs(objArg)
	if err != nil {
		return "", err
	}
	if filepath.Base(realFile) == "vmlinux" {
		return filepath.Dir(realFile), nil
	}
	linkDir := filepath.Join(tmpDir, "obj")
	if err := os.MkdirAll(linkDir, 0o755); err != nil {
		return "", err
	}
	if err := os.Symlink(realFile, filepath.Join(linkDir, "vmlinux")); err != nil {
		return "", err
	}
	return linkDir, nil
}
