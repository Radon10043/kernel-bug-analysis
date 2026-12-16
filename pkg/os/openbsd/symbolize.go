package openbsd

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/syz"
	"github.com/spf13/cobra"
)

var (
	ansiCSIOpenBSDRe     = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)
	ddbFrameStartRe      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\(.*\) at `)
	ddbContRe            = regexp.MustCompile(`^[0-9A-Za-z_+x,()]+$`)
	vmOpenBSDPrefixRe    = regexp.MustCompile(`\broot/openbsd-[A-Za-z0-9._-]+/sys/`)
	vmOpenBSDSrcPrefixRe = regexp.MustCompile(`\broot/openbsd-src/sys/`)
	uvmFaultFrameRe      = regexp.MustCompile(`\n\nuvm_fault\([^)]*\) at uvm_fault\+0x`)
)

// SymbolizeOpts holds all flags for `kia symbolize openbsd`.
type SymbolizeOpts struct {
	LogFile      string
	OutDir       string
	OutLog       string
	Output       string
	SourceDir    string
	ObjDir       string
	Arch         string
	SyzkallerDir string
}

func (t *Platform) newSymbolizeCommand(rt *platform.Runtime) *cobra.Command {
	o := &SymbolizeOpts{}
	cmd := &cobra.Command{
		Use:   "openbsd [flags] [logfile]",
		Short: "Clean DDB line wraps and symbolize an OpenBSD console or crash log",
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
	fs.StringVar(&o.LogFile, "log", "", "input OpenBSD console or crash log (default: <repro>/kernel.log)")
	fs.StringVar(&o.OutDir, "outdir", "", "directory for per-crash syz-symbolize output files")
	fs.StringVar(&o.OutLog, "outlog", "", "symbolized report file or '-' for stdout")
	fs.StringVar(&o.Output, "output", "", "alias for -outlog (omits -outdir unless -outdir is passed)")
	fs.StringVar(&o.SourceDir, "sourcedir", "", "OpenBSD kernel source directory (alias: -source)")
	fs.StringVar(&o.ObjDir, "objdir", "", "directory containing bsd.gdb or path to bsd.gdb (aliases: -kernel, -kernel-obj)")
	fs.StringVar(&o.Arch, "arch", "amd64", "OpenBSD architecture (amd64)")
	fs.StringVar(&o.SyzkallerDir, "syzkaller", "", "syzkaller checkout directory")
	return cmd
}

// PreprocessOpenBSDLog strips CR and ANSI CSI escape sequences and rejoins
// 80-column DDB-wrapped stack-trace frames inside `Stopped at` .. `end trace frame`.
func PreprocessOpenBSDLog(raw string) string {
	cleaned := strings.ReplaceAll(raw, "\r\n", "\n")
	cleaned = strings.ReplaceAll(cleaned, "\r", "")
	cleaned = ansiCSIOpenBSDRe.ReplaceAllString(cleaned, "")
	lines := strings.Split(cleaned, "\n")

	out := make([]string, 0, len(lines))
	inTrace := false
	for i := 0; i < len(lines); {
		line := lines[i]
		if strings.HasPrefix(line, "Stopped at") {
			inTrace = true
		} else if strings.HasPrefix(line, "end trace frame") ||
			strings.HasPrefix(line, "ddb{") ||
			strings.HasPrefix(line, "ddb>") {
			inTrace = false
		}

		if inTrace && len(line) >= 76 && len(line) <= 80 && i+1 < len(lines) {
			nxt := lines[i+1]
			if nxt != "" &&
				!strings.HasPrefix(nxt, "end of kernel") &&
				!strings.HasPrefix(nxt, "end trace frame") &&
				!strings.HasPrefix(nxt, "Stopped at") &&
				!strings.HasPrefix(nxt, "ddb") &&
				!strings.HasPrefix(nxt, "https://") &&
				!ddbFrameStartRe.MatchString(nxt) &&
				ddbContRe.MatchString(nxt) {
				out = append(out, line+nxt)
				i += 2
				continue
			}
		}
		out = append(out, line)
		i++
	}
	return strings.Join(out, "\n")
}

// PostprocessOpenBSDReport normalizes VM-internal build paths (root/openbsd-*/sys/)
// and drops spurious CORRUPTED `TITLE: uvm_fault` blocks emitted when a uvm_fault
// stack frame appears inside an earlier panic's DDB backtrace.
func PostprocessOpenBSDReport(raw string) string {
	text := strings.ReplaceAll(raw, "\r", "")
	text = vmOpenBSDPrefixRe.ReplaceAllString(text, "sys/")
	text = vmOpenBSDSrcPrefixRe.ReplaceAllString(text, "sys/")

	blocks := splitTitleBlocks(text)
	if len(blocks) <= 1 {
		return text
	}
	kept := make([]string, 0, len(blocks))
	for _, blk := range blocks {
		if len(kept) > 0 &&
			strings.HasPrefix(blk, "TITLE: uvm_fault\nCORRUPTED: true") &&
			uvmFaultFrameRe.MatchString(blk) {
			continue
		}
		kept = append(kept, blk)
	}
	return strings.Join(kept, "")
}

func splitTitleBlocks(text string) []string {
	var blocks []string
	start := 0
	for i := 0; i < len(text); i++ {
		if (i == 0 || text[i-1] == '\n') && strings.HasPrefix(text[i:], "TITLE: ") && i > start {
			blocks = append(blocks, text[start:i])
			start = i
		}
	}
	blocks = append(blocks, text[start:])
	return blocks
}

func (t *Platform) runSymbolize(cmd *cobra.Command, rt *platform.Runtime, o *SymbolizeOpts, args []string) error {
	fs := cmd.Flags()
	arch, err := normalizeOpenBSDArch(o.Arch)
	if err != nil {
		return err
	}

	paths := t.DefaultPaths(rt.Workspace)
	logFile := o.LogFile
	if len(args) == 1 {
		if logFile != "" {
			return proc.UsageError("cannot specify both -log and a positional logfile argument")
		}
		logFile = args[0]
	}
	if logFile == "" {
		logFile = filepath.Join(paths.ReproDir, "kernel.log")
	}
	if !isRegularFile(logFile) {
		return proc.UsageError("kernel log %q does not exist", logFile)
	}

	srcDir := o.SourceDir
	if srcDir == "" {
		srcDir = paths.KernelDir
	}

	syzDir := o.SyzkallerDir
	if syzDir == "" {
		syzDir = paths.SyzkallerDir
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

	tmpDir, err := os.MkdirTemp("", "kia-openbsd-sym-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	objDir, err := ResolveBSDGDBDir(o.ObjDir, srcDir, tmpDir)
	if err != nil {
		return err
	}

	var symBin string
	if rt.DryRun {
		symBin = filepath.Join(syzDir, "bin", "syz-symbolize")
	} else {
		symBin, err = syz.EnsureHostTool(cmd.Context(), rt.Runner, syzDir, syz.ToolSymbolize, 8)
		if err != nil {
			return err
		}
	}

	cleanLog := filepath.Join(tmpDir, "kernel.clean.log")
	symbArgs := []string{
		"-os=openbsd",
		"-arch=" + arch,
		"-kernel_src=" + srcDir,
	}
	if useOutDir && outDir != "" {
		symbArgs = append(symbArgs, "-outdir="+outDir)
	}
	if objDir != "" {
		symbArgs = append(symbArgs, "-kernel_obj="+objDir)
	}
	symbArgs = append(symbArgs, cleanLog)

	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] preprocess %s -> %s\n", logFile, cleanLog)
		fmt.Fprintf(rt.Stdout, "[dry-run] %s > %s\n", proc.FormatCommand(symBin, symbArgs), outLog)
		return nil
	}

	rawBytes, err := os.ReadFile(logFile)
	if err != nil {
		return fmt.Errorf("read %q: %w", logFile, err)
	}
	if err := os.WriteFile(cleanLog, []byte(PreprocessOpenBSDLog(string(rawBytes))), 0o644); err != nil {
		return err
	}
	if useOutDir && outDir != "" {
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			return err
		}
	}

	var stdoutBuf bytes.Buffer
	err = rt.Runner.Run(cmd.Context(), proc.CmdSpec{
		Name:   symBin,
		Args:   symbArgs,
		Stdout: &stdoutBuf,
		Stderr: rt.Stderr,
	})
	if err != nil {
		return err
	}

	processed := PostprocessOpenBSDReport(stdoutBuf.String())
	if outLog == "-" {
		_, err = rt.Stdout.Write([]byte(processed))
		return err
	}
	if err := os.MkdirAll(filepath.Dir(outLog), 0o755); err != nil {
		return err
	}
	return os.WriteFile(outLog, []byte(processed), 0o644)
}
