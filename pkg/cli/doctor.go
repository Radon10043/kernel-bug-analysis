package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/workspace"
	"github.com/spf13/cobra"
)

func newDoctorCommand(rt *platform.Runtime) *cobra.Command {
	var asJSON bool
	var strict bool

	cmd := &cobra.Command{
		Use:   "doctor [os]",
		Short: "Check host tools, KVM access, images, keys, kernels, and syzkaller readiness",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var targets []platform.Platform
			if len(args) == 1 {
				t, ok := platform.Get(args[0])
				if !ok {
					return proc.UsageError("unknown target OS %q (registered: %s)", args[0], registeredNames())
				}
				targets = []platform.Platform{t}
			} else {
				targets = platform.All()
			}

			checks := hostDoctorChecks(rt.Workspace)
			for _, t := range targets {
				checks = append(checks, t.DoctorChecks(rt.Workspace)...)
			}

			if asJSON {
				enc := json.NewEncoder(rt.Stdout)
				enc.SetIndent("", "  ")
				if err := enc.Encode(checks); err != nil {
					return err
				}
			} else {
				for _, c := range checks {
					tag := strings.ToUpper(string(c.Status))
					fmt.Fprintf(rt.Stdout, "[%-4s] %-7s %-20s %s\n", tag, c.Scope, c.Name, c.Detail)
					if c.Hint != "" && c.Status != platform.DoctorOK {
						fmt.Fprintf(rt.Stdout, "       hint: %s\n", c.Hint)
					}
				}
			}

			for _, c := range checks {
				if c.Status == platform.DoctorFail {
					return &proc.ExitError{Code: proc.ExitFailure, Err: fmt.Errorf("doctor found failing prerequisite(s)")}
				}
				if strict && c.Status == platform.DoctorWarn {
					return &proc.ExitError{Code: proc.ExitFailure, Err: fmt.Errorf("doctor -strict found warning(s)")}
				}
			}
			return nil
		},
	}

	fs := cmd.Flags()
	fs.BoolVar(&asJSON, "json", false, "output check results as JSON")
	fs.BoolVar(&strict, "strict", false, "treat warnings as failures (exit code 1)")
	return cmd
}

func hostDoctorChecks(ws workspace.Workspace) []platform.DoctorCheck {
	checks := []platform.DoctorCheck{
		{
			Scope:  "host",
			Name:   "workspace",
			Status: platform.DoctorOK,
			Detail: fmt.Sprintf("root=%s data=%s", ws.Root, ws.DataRoot()),
		},
	}

	if goPath, err := exec.LookPath("go"); err == nil {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "host",
			Name:   "go",
			Status: platform.DoctorOK,
			Detail: goPath,
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "host",
			Name:   "go",
			Status: platform.DoctorWarn,
			Detail: "not found in PATH",
			Hint:   "install Go to rebuild kia or lazily build syzkaller tools",
		})
	}

	if _, err := os.Stat(ws.DataRoot()); err == nil {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "host",
			Name:   "data-root",
			Status: platform.DoctorOK,
			Detail: ws.DataRoot(),
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "host",
			Name:   "data-root",
			Status: platform.DoctorWarn,
			Detail: fmt.Sprintf("%s does not exist yet", ws.DataRoot()),
			Hint:   "will be created on demand when storing images, kernels, or repro artifacts",
		})
	}
	return checks
}

func registeredNames() string {
	all := platform.All()
	names := make([]string, 0, len(all))
	for _, t := range all {
		names = append(names, t.Name())
	}
	if len(names) == 0 {
		return "(none)"
	}
	return strings.Join(names, ", ")
}
