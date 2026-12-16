package openbsd

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/syz"
	"github.com/spf13/cobra"
)

var openBSDCrashStartRe = regexp.MustCompile(
	`^(?:panic:|uvm_fault\(|kernel:\s+.*trap|witness:|lock order reversal:|cleaned vnode:|Stopped at\s)`,
)

// ExtractOpts holds all flags for `kia extract openbsd`.
type ExtractOpts struct {
	File       string
	Output     string
	OutDir     string
	Mode       string
	Last       int
	Proc       int
	ID         string
	Index      int
	ExactTitle bool
	WithHeader bool
	Quiet      bool
}

func (t *Platform) newExtractCommand(rt *platform.Runtime) *cobra.Command {
	o := &ExtractOpts{}
	cmd := &cobra.Command{
		Use:   "openbsd [flags] [INPUT]",
		Short: "Extract minimal .syz programs and crash summaries from OpenBSD logs",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			return t.runExtract(rt, o, args)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"log": "file",
	}))
	fs.StringVar(&o.File, "file", "", "crash log file or directory (alias: -log)")
	fs.StringVar(&o.Output, "output", "-", "output .syz file path, or '-' for stdout")
	fs.StringVar(&o.OutDir, "out-dir", "", "batch export per-proc programs into <dir>/proc<N>.syz")
	fs.StringVar(&o.Mode, "mode", "auto", "extraction mode: auto, repro, crash")
	fs.IntVar(&o.Last, "last", 5, "number of recent executed programs to list in summary")
	fs.IntVar(&o.Proc, "proc", -1, "filter programs by proc number (-1 for all)")
	fs.StringVar(&o.ID, "id", "", "filter programs by execution id")
	fs.IntVar(&o.Index, "index", -1, "select Nth matched program (negative indexes from end)")
	fs.BoolVar(&o.ExactTitle, "exact-title", false, "require exact crash title match in repro mode")
	fs.BoolVar(&o.WithHeader, "with-header", false, "prepend default '# {...}' options header and source comment")
	fs.BoolVar(&o.Quiet, "quiet", false, "suppress summary output on stderr")
	return cmd
}

func (t *Platform) runExtract(rt *platform.Runtime, o *ExtractOpts, args []string) error {
	paths := t.DefaultPaths(rt.Workspace)
	input := o.File
	if len(args) == 1 {
		if input != "" {
			return proc.UsageError("cannot specify both -file/-log and a positional input argument")
		}
		input = args[0]
	}
	if input == "" {
		cand := filepath.Join(paths.ReproDir, "kernel.log")
		if _, err := os.Stat(cand); err == nil {
			input = cand
		} else {
			input = paths.ReproDir
		}
	}
	if _, err := os.Stat(input); err != nil {
		return proc.UsageError("input log or directory %q does not exist", input)
	}
	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] extract openbsd input=%s mode=%s output=%s\n", input, o.Mode, o.Output)
		return nil
	}

	return syz.Extract(syz.ExtractOpts{
		Input:      input,
		Output:     o.Output,
		OutDir:     o.OutDir,
		Mode:       o.Mode,
		Last:       o.Last,
		Proc:       o.Proc,
		ID:         o.ID,
		Index:      o.Index,
		ExactTitle: o.ExactTitle,
		WithHeader: o.WithHeader,
		Quiet:      o.Quiet,
		Stdout:     rt.Stdout,
		Stderr:     rt.Stderr,
	}, syz.ExtractProfile{
		CrashStartRe:    openBSDCrashStartRe,
		MaxExcerptLines: 18,
	})
}
