package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

func makeTempWorkspace(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "Makefile"), []byte("all:\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(tmp, "config"), 0o755))
	return tmp
}

func TestVersionAndDoctorCommands(t *testing.T) {
	ws := makeTempWorkspace(t)

	var out, errOut bytes.Buffer
	err := Execute(context.Background(), []string{"version"}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "commit:")
	require.Contains(t, out.String(), "go:")
	require.Contains(t, out.String(), "platforms:")
	require.NotContains(t, out.String(), "0.1.0")

	out.Reset()
	err = Execute(context.Background(), []string{"version", "-short"}, &out, &errOut)
	require.NoError(t, err)
	require.Contains(t, out.String(), "kia ")
	require.NotContains(t, out.String(), "0.1.0")

	out.Reset()
	err = Execute(context.Background(), []string{"-workspace=" + ws, "doctor", "-json"}, &out, &errOut)
	require.NoError(t, err)
	var checks []platform.DoctorCheck
	require.NoError(t, json.Unmarshal(out.Bytes(), &checks))
	require.NotEmpty(t, checks)

	out.Reset()
	err = Execute(context.Background(), []string{"-workspace", ws, "doctor", "nonexistent-os"}, &out, &errOut)
	require.Error(t, err)
	require.Equal(t, proc.ExitUsage, proc.ExitCode(err))
}

func TestSingleDashHelpAndErrors(t *testing.T) {
	var out, errOut bytes.Buffer
	err := Execute(context.Background(), []string{"-help"}, &out, &errOut)
	require.NoError(t, err)
	helpText := out.String()
	require.Contains(t, helpText, "  -dry-run")
	require.Contains(t, helpText, "  -help")
	require.Contains(t, helpText, "  -verbose")
	require.Contains(t, helpText, "  -workspace string")
	require.Contains(t, helpText, `Use "kia [command] -help"`)
	require.NotContains(t, helpText, "--dry-run")
	require.NotContains(t, helpText, "--help")
	require.NotContains(t, helpText, "--workspace")

	// Unknown single-dash flag reports single-dash name, never shorthand error.
	out.Reset()
	errOut.Reset()
	err = Execute(context.Background(), []string{"-bogus"}, &out, &errOut)
	require.Error(t, err)
	require.Equal(t, proc.ExitUsage, proc.ExitCode(err))
	require.Contains(t, err.Error(), "unknown flag: -bogus")
	require.NotContains(t, err.Error(), "--bogus")
	require.NotContains(t, err.Error(), "shorthand")

	// Short -h is rejected on main CLI (only -help is accepted).
	err = Execute(context.Background(), []string{"-h"}, &out, &errOut)
	require.Error(t, err)
	require.Equal(t, proc.ExitUsage, proc.ExitCode(err))
	require.Contains(t, err.Error(), "unknown flag: -h")

	// Missing argument reports single-dash flag name.
	err = Execute(context.Background(), []string{"-workspace"}, &out, &errOut)
	require.Error(t, err)
	require.Equal(t, proc.ExitUsage, proc.ExitCode(err))
	require.Contains(t, err.Error(), "flag needs an argument: -workspace")
}

func TestNormalizeArgsEdgeCases(t *testing.T) {
	root := NewRootCommand(&platform.Runtime{})
	sub := &cobra.Command{
		Use:  "sample",
		RunE: func(*cobra.Command, []string) error { return nil },
	}
	var fileVal, cflagsVal string
	var idxVal int
	var threaded bool
	sub.Flags().StringVar(&fileVal, "file", "", "")
	sub.Flags().StringVar(&cflagsVal, "cflags", "", "")
	sub.Flags().IntVar(&idxVal, "index", 0, "")
	sub.Flags().BoolVar(&threaded, "threaded", true, "")
	sub.Flags().SetNormalizeFunc(platform.NormalizeAliases(map[string]string{"input": "file"}))
	root.AddCommand(sub)

	got := NormalizeArgs(root, []string{
		"-dry-run",
		"-workspace", "sample",
		"sample",
		"-file=/tmp/a.c",
		"-cflags", "-O2 -Wall",
		"-index", "-1",
		"-threaded=false",
		"-input", "-",
		"--",
		"-procs=4", "-repeat=0",
	})
	require.Equal(t, []string{
		"--dry-run",
		"--workspace", "sample",
		"sample",
		"--file=/tmp/a.c",
		"--cflags", "-O2 -Wall",
		"--index", "-1",
		"--threaded=false",
		"--input", "-",
		"--",
		"-procs=4", "-repeat=0",
	}, got)

	// Double-dash remains accepted equivalently (Go flag convention).
	gotDouble := NormalizeArgs(root, []string{"--workspace", "/ws", "sample", "--cflags", "-g", "--file=/x"})
	require.Equal(t, []string{"--workspace", "/ws", "sample", "--cflags", "-g", "--file=/x"}, gotDouble)

	// Bare negative number positional argument stays untouched.
	gotNeg := NormalizeArgs(root, []string{"sample", "-1"})
	require.Equal(t, []string{"sample", "-1"}, gotNeg)

	// Check help text for registered subcommand uses single dashes.
	var helpBuf bytes.Buffer
	root.SetOut(&helpBuf)
	root.SetErr(&helpBuf)
	require.NoError(t, sub.Help())
	require.Contains(t, helpBuf.String(), "  -file string")
	require.Contains(t, helpBuf.String(), "  -threaded")
	require.Contains(t, helpBuf.String(), "(default true)")
	require.NotContains(t, helpBuf.String(), "--file")
}

func TestMainCLIRootHasZeroShorthands(t *testing.T) {
	root := NewRootCommand(&platform.Runtime{})
	VisitAllFlags(root, func(c *cobra.Command, f *pflag.Flag) {
		require.Empty(t, f.Shorthand, "command %q flag -%s must not define a shorthand", c.CommandPath(), f.Name)
	})
}
