package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

var (
	registerTemplateOnce sync.Once
	doubleDashFlagErrRe  = regexp.MustCompile(`(^|[\s":])--([A-Za-z][A-Za-z0-9_-]*)`)
)

const singleDashUsageTemplate = `Usage:{{if .Runnable}}
  {{.UseLine}}{{end}}{{if .HasAvailableSubCommands}}
  {{.CommandPath}} [command]{{end}}{{if gt (len .Aliases) 0}}

Aliases:
  {{.NameAndAliases}}{{end}}{{if .HasExample}}

Examples:
{{.Example}}{{end}}{{if .HasAvailableSubCommands}}{{$cmds := .Commands}}{{if eq (len .Groups) 0}}

Available Commands:{{range $cmds}}{{if (or .IsAvailableCommand (eq .Name "help"))}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{else}}{{range $group := .Groups}}

{{.Title}}{{range $cmds}}{{if (and (eq .GroupID $group.ID) (or .IsAvailableCommand (eq .Name "help")))}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{end}}{{if not .AllChildCommandsHaveGroup}}

Additional Commands:{{range $cmds}}{{if (and (eq .GroupID "") (or .IsAvailableCommand (eq .Name "help")))}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{end}}{{end}}{{end}}{{if .HasAvailableLocalFlags}}

Flags:
{{singleDashFlags .LocalFlags | trimTrailingWhitespaces}}{{end}}{{if .HasAvailableInheritedFlags}}

Global Flags:
{{singleDashFlags .InheritedFlags | trimTrailingWhitespaces}}{{end}}{{if .HasHelpSubCommands}}

Additional help topics:{{range .Commands}}{{if .IsAdditionalHelpTopicCommand}}
  {{rpad .CommandPath .CommandPathPadding}} {{.Short}}{{end}}{{end}}{{end}}{{if .HasAvailableSubCommands}}

Use "{{.CommandPath}} [command] -help" for more information about a command.{{end}}
`

// NewRootCommand constructs the full `kia` Cobra command tree using all
// registered OS targets. All flags on the main CLI use single-dash long names
// (-xxx, syzkaller/Go flag style).
func NewRootCommand(rt *platform.Runtime) *cobra.Command {
	registerTemplateOnce.Do(func() {
		cobra.AddTemplateFunc("singleDashFlags", formatSingleDashFlags)
	})
	if rt == nil {
		rt = &platform.Runtime{}
	}
	if rt.Stdout == nil {
		rt.Stdout = os.Stdout
	}
	if rt.Stderr == nil {
		rt.Stderr = os.Stderr
	}

	root := &cobra.Command{
		Use:   "kia",
		Short: "Unified kernel bug analysis and reproduction CLI",
		Long: "kia unifies kernel build, VM boot, reproducer execution, crash symbolization,\n" +
			"program extraction, image creation, and syz-crush workflows across OS targets.",
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			// Skip workspace requirement for version and help commands.
			if cmd.Name() == "version" || cmd.Name() == "help" {
				return nil
			}
			return rt.EnsureReady()
		},
	}
	root.SetOut(rt.Stdout)
	root.SetErr(rt.Stderr)
	root.SetUsageTemplate(singleDashUsageTemplate)
	root.CompletionOptions.DisableDefaultCmd = true

	// Main CLI uses single-dash long-only flags with zero short flags (including -help).
	pf := root.PersistentFlags()
	pf.StringVar(&rt.WorkspaceOverride, "workspace", rt.WorkspaceOverride, "override repository root directory")
	pf.BoolVar(&rt.DryRun, "dry-run", rt.DryRun, "print resolved paths and commands without executing")
	pf.BoolVar(&rt.Verbose, "verbose", rt.Verbose, "enable verbose path and command diagnostics")
	pf.Bool("help", false, "print help for this command")

	actions := &platform.ActionCommands{
		Build:          newActionCommand("build", "Build a kernel for a target OS"),
		QEMU:           newActionCommand("qemu", "Boot a target OS VM under QEMU"),
		Exec:           newActionCommand("exec", "Run a C, ELF, or syzkaller reproducer inside a running VM"),
		Symbolize:      newActionCommand("symbolize", "Clean and symbolize a kernel console or crash log"),
		Prog2C:         newActionCommand("prog2c", "Convert a .syz or .prog file to a standalone C reproducer"),
		Extract:        newActionCommand("extract", "Extract minimal .syz programs and crash summaries from logs"),
		ExtractImage:   newActionCommand("extract-image", "Extract embedded filesystem or partition disk images from reproducers"),
		CreateImage:    newActionCommand("create-image", "Build a VM rootfs disk image and SSH key"),
		Crush:          newActionCommand("crush", "Validate a syz-crush config, ensure tools, and run syz-crush"),
		Install:        newActionCommand("install", "Install a built kernel into a VM disk image or overlay"),
		InternalRunner: newHiddenActionCommand("_runner", "Internal syz-execprog runner bridge for VM targets"),
	}

	for _, t := range platform.All() {
		t.RegisterCommands(rt, actions)
	}

	// Only expose action verbs that have at least one registered OS subcommand.
	orderedActions := []*cobra.Command{
		actions.Build,
		actions.QEMU,
		actions.Exec,
		actions.Symbolize,
		actions.Prog2C,
		actions.Extract,
		actions.ExtractImage,
		actions.CreateImage,
		actions.Crush,
		actions.Install,
		actions.InternalRunner,
	}
	for _, a := range orderedActions {
		if a.HasSubCommands() {
			root.AddCommand(a)
		}
	}

	root.AddCommand(newDoctorCommand(rt))
	root.AddCommand(newVersionCommand(rt))

	// Configure every command in the tree with long-only -help and usage error wrapping.
	configureTree(root)

	return root
}

func newActionCommand(use, short string) *cobra.Command {
	return &cobra.Command{
		Use:   use,
		Short: short,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return proc.UsageError("unknown target OS %q for %q (available: %s)",
					args[0], cmd.CommandPath(), strings.Join(subcommandNames(cmd), ", "))
			}
			return cmd.Help()
		},
	}
}

func newHiddenActionCommand(use, short string) *cobra.Command {
	cmd := newActionCommand(use, short)
	cmd.Hidden = true
	return cmd
}

func subcommandNames(cmd *cobra.Command) []string {
	var names []string
	for _, sub := range cmd.Commands() {
		if !sub.Hidden && sub.Name() != "help" {
			names = append(names, sub.Name())
		}
	}
	return names
}

func configureTree(cmd *cobra.Command) {
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return proc.UsageError("%s", formatSingleDashError(err))
	})
	if cmd.Flags().Lookup("help") == nil && cmd.PersistentFlags().Lookup("help") == nil {
		// Root persistent -help covers descendants, but ensure Cobra never injects -h.
		cmd.InitDefaultHelpFlag()
	}
	// Strip any -h shorthand if Cobra added a default help flag on a subcommand.
	if f := cmd.Flags().Lookup("help"); f != nil {
		f.Shorthand = ""
	}
	for _, sub := range cmd.Commands() {
		configureTree(sub)
	}
}

// NormalizeArgs rewrites syzkaller-style single-dash long flags (-file=x,
// -help, -dry-run) into pflag-compatible double-dash form while preserving
// flag values (including values starting with '-', like -cflags "-O2" or
// -index -1), bare '-' stdin/stdout tokens, and everything after '--'.
// Double-dash flags (--file=x) remain accepted as equivalent aliases, matching
// Go's standard flag package and syzkaller tools.
func NormalizeArgs(root *cobra.Command, args []string) []string {
	cur := root
	out := make([]string, 0, len(args))
	inHelp := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			out = append(out, args[i:]...)
			break
		}
		if arg == "-" {
			out = append(out, arg)
			continue
		}
		if strings.HasPrefix(arg, "--") {
			name, _, hasEq := strings.Cut(arg[2:], "=")
			out = append(out, arg)
			if !hasEq && flagConsumesNextArg(cur, name) && i+1 < len(args) {
				i++
				out = append(out, args[i])
			}
			continue
		}
		if strings.HasPrefix(arg, "-") {
			if len(arg) >= 2 && arg[1] >= '0' && arg[1] <= '9' {
				out = append(out, arg)
				continue
			}
			body := arg[1:]
			name, _, hasEq := strings.Cut(body, "=")
			out = append(out, "--"+body)
			if !hasEq && flagConsumesNextArg(cur, name) && i+1 < len(args) {
				i++
				out = append(out, args[i])
			}
			continue
		}
		out = append(out, arg)
		if !inHelp {
			if cur == root && arg == "help" {
				inHelp = true
			} else if sub := findDirectSubcommand(cur, arg); sub != nil {
				cur = sub
			}
		}
	}
	return out
}

func findDirectSubcommand(cmd *cobra.Command, name string) *cobra.Command {
	for _, sub := range cmd.Commands() {
		if sub.Name() == name {
			return sub
		}
		for _, alias := range sub.Aliases {
			if alias == name {
				return sub
			}
		}
	}
	return nil
}

func lookupCommandFlag(cmd *cobra.Command, name string) *pflag.Flag {
	if cmd == nil {
		return nil
	}
	if f := cmd.Flags().Lookup(name); f != nil {
		return f
	}
	for p := cmd; p != nil; p = p.Parent() {
		if f := p.PersistentFlags().Lookup(name); f != nil {
			return f
		}
	}
	return nil
}

func flagConsumesNextArg(cmd *cobra.Command, name string) bool {
	f := lookupCommandFlag(cmd, name)
	if f == nil {
		return false
	}
	return f.Value.Type() != "bool" && f.NoOptDefVal == ""
}

func formatSingleDashFlags(fs *pflag.FlagSet) string {
	type row struct {
		left  string
		usage string
	}
	var rows []row
	maxLeft := 0
	fs.VisitAll(func(f *pflag.Flag) {
		if f.Hidden || f.Deprecated != "" {
			return
		}
		varname, usage := pflag.UnquoteUsage(f)
		left := "  -" + f.Name
		if varname != "" {
			left += " " + varname
		}
		if def := formatFlagDefault(f); def != "" {
			if usage != "" {
				usage += " " + def
			} else {
				usage = def
			}
		}
		if len(left) > maxLeft {
			maxLeft = len(left)
		}
		rows = append(rows, row{left: left, usage: usage})
	})

	var b strings.Builder
	for _, r := range rows {
		b.WriteString(r.left)
		if r.usage != "" {
			pad := maxLeft - len(r.left) + 3
			lines := strings.Split(r.usage, "\n")
			b.WriteString(strings.Repeat(" ", pad))
			b.WriteString(lines[0])
			for _, cont := range lines[1:] {
				b.WriteByte('\n')
				b.WriteString(strings.Repeat(" ", maxLeft+3))
				b.WriteString(cont)
			}
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func formatFlagDefault(f *pflag.Flag) string {
	switch f.Value.Type() {
	case "bool":
		if f.DefValue == "true" {
			return "(default true)"
		}
		return ""
	case "string":
		if f.DefValue == "" {
			return ""
		}
		return fmt.Sprintf("(default %q)", f.DefValue)
	case "stringSlice", "stringArray", "intSlice":
		if f.DefValue == "" || f.DefValue == "[]" {
			return ""
		}
		return fmt.Sprintf("(default %s)", f.DefValue)
	default:
		if f.DefValue == "" || f.DefValue == "0" || f.DefValue == "0s" {
			return ""
		}
		return fmt.Sprintf("(default %s)", f.DefValue)
	}
}

func formatSingleDashError(err error) string {
	if err == nil {
		return ""
	}
	return doubleDashFlagErrRe.ReplaceAllString(err.Error(), "${1}-${2}")
}

// Execute parses args and runs the selected command, wrapping CLI parse errors
// into ExitUsage (exit code 2).
func Execute(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	rt := &platform.Runtime{
		Stdout: stdout,
		Stderr: stderr,
	}
	root := NewRootCommand(rt)
	root.SetArgs(NormalizeArgs(root, args))
	err := root.ExecuteContext(ctx)
	if err == nil {
		return nil
	}
	if isCobraUsageError(err) {
		return proc.UsageError("%s", formatSingleDashError(err))
	}
	return err
}

func isCobraUsageError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.HasPrefix(msg, "unknown command ") ||
		strings.HasPrefix(msg, "unknown flag: ") ||
		strings.HasPrefix(msg, "unknown shorthand flag: ") ||
		strings.HasPrefix(msg, "accepts ") ||
		strings.HasPrefix(msg, "requires ") ||
		strings.HasPrefix(msg, "invalid argument ") ||
		strings.HasPrefix(msg, "flag needs an argument: ")
}

// VisitAllFlags walks every command and flag in cmd's subtree, useful for
// verifying that no custom short flags exist on the main CLI.
func VisitAllFlags(cmd *cobra.Command, fn func(c *cobra.Command, f *pflag.Flag)) {
	cmd.Flags().VisitAll(func(f *pflag.Flag) {
		fn(cmd, f)
	})
	cmd.PersistentFlags().VisitAll(func(f *pflag.Flag) {
		fn(cmd, f)
	})
	for _, sub := range cmd.Commands() {
		VisitAllFlags(sub, fn)
	}
}

// PrintError writes a single concise error line to w.
func PrintError(w io.Writer, err error) {
	if err == nil {
		return
	}
	fmt.Fprintf(w, "error: %v\n", err)
}
