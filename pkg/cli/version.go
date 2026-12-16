package cli

import (
	"fmt"
	"runtime"
	"runtime/debug"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/workspace"
	"github.com/spf13/cobra"
)

// Commit can be overridden at build time via -ldflags.
var Commit = ""

func buildCommit() string {
	if Commit != "" {
		return Commit
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" && len(s.Value) >= 7 {
				if len(s.Value) > 12 {
					return s.Value[:12]
				}
				return s.Value
			}
		}
	}
	return "unknown"
}

func newVersionCommand(rt *platform.Runtime) *cobra.Command {
	var short bool

	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print kia build info and workspace root",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			commit := buildCommit()
			if short {
				fmt.Fprintf(rt.Stdout, "kia %s\n", commit)
				return nil
			}
			wsLine := "(not detected)"
			if ws, err := workspace.Discover(rt.WorkspaceOverride); err == nil {
				wsLine = ws.Root
			}
			fmt.Fprintf(rt.Stdout, "commit:    %s\n", commit)
			fmt.Fprintf(rt.Stdout, "go:        %s (%s/%s)\n", runtime.Version(), runtime.GOOS, runtime.GOARCH)
			fmt.Fprintf(rt.Stdout, "workspace: %s\n", wsLine)
			fmt.Fprintf(rt.Stdout, "platforms: %s\n", registeredNames())
			return nil
		},
	}

	cmd.Flags().BoolVar(&short, "short", false, "print only commit")
	return cmd
}
