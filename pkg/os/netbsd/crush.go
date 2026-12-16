package netbsd

import (
	"context"
	"os"
	"path/filepath"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/syz"
	"github.com/spf13/cobra"
)

// CrushOpts holds the flags for `kia crush netbsd`.
type CrushOpts struct {
	platform.CommonCrushOpts
}

func (t *Platform) newCrushCommand(rt *platform.Runtime) *cobra.Command {
	o := &CrushOpts{}
	cmd := &cobra.Command{
		Use:   "netbsd [flags] [REPRO] [-- EXTRA_CRUSH_ARGS...]",
		Short: "Validate a user-edited NetBSD syz-crush config, ensure tools, and run syz-crush",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			pos, extra, err := splitPositionalAndExtra(cmd, args, 1)
			if err != nil {
				return err
			}
			return t.runCrush(cmd, rt, o, pos, extra)
		},
	}

	platform.BindCommonCrushFlags(cmd.Flags(), &o.CommonCrushOpts, platform.CommonCrushOpts{
		Infinite: true,
		Jobs:     8,
	})
	return cmd
}

func (t *Platform) runCrush(cmd *cobra.Command, rt *platform.Runtime, o *CrushOpts, pos, extra []string) error {
	if o.Jobs <= 0 {
		return proc.UsageError("-jobs must be a positive integer (got %d)", o.Jobs)
	}

	paths := t.DefaultPaths(rt.Workspace)
	cfgPath := o.Config
	if cfgPath == "" {
		cfgPath = filepath.Join(paths.ReproDir, "repro.cfg")
	}

	reproPath := o.File
	if len(pos) == 1 {
		reproPath = pos[0]
	}
	if reproPath == "" {
		reproPath = detectDefaultCrushRepro(paths.ReproDir)
	}

	// Best-effort read kernel_src from cfg so lazy NetBSD target cross-building
	// finds tools/ and dest/ even when kernel_src points to a custom worktree.
	netbsdSrc := paths.KernelDir
	if cfg, err := syz.LoadCrushConfig(cfgPath); err == nil && cfg.KernelSrc != "" {
		netbsdSrc = cfg.KernelSrc
	}

	sampleCfg := rt.Workspace.ConfigDir("netbsd", "repro.cfg")
	return syz.RunCrush(cmd.Context(), rt.Runner, syz.CrushOpts{
		ConfigPath:  cfgPath,
		ReproFile:   reproPath,
		Infinite:    o.Infinite,
		RestartTime: o.RestartTime,
		Jobs:        o.Jobs,
		NoCheck:     o.NoCheck,
		ExtraArgs:   extra,
		TargetBuild: func(bctx context.Context, br *proc.Runner, syzDir, syzArch string, jobs int) error {
			return t.BuildSyzTargetWithOpts(bctx, br, SyzBuildOpts{
				SourceDir:    netbsdSrc,
				SyzkallerDir: syzDir,
				Arch:         syzArch,
				Jobs:         jobs,
			})
		},
	}, sampleCfg)
}

func detectDefaultCrushRepro(reproDir string) string {
	for _, name := range []string{"repro.syz", "repro.prog", "repro.log"} {
		cand := filepath.Join(reproDir, name)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand
		}
	}
	return filepath.Join(reproDir, "repro.syz")
}
