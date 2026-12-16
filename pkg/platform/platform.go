package platform

import (
	"context"
	"io"
	"sort"
	"sync"

	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/workspace"
	"github.com/spf13/cobra"
)

// Ports holds default host-forwarded QEMU ports for a target OS.
type Ports struct {
	SSH     int
	QMP     int
	Monitor int
}

// Paths holds default resolved paths for a target OS.
type Paths struct {
	KernelDir    string
	ConfigFile   string
	ImagePath    string
	SSHKey       string
	ReproDir     string
	SyzkallerDir string
}

// DoctorStatus classifies a single environment check result.
type DoctorStatus string

const (
	DoctorOK   DoctorStatus = "ok"
	DoctorWarn DoctorStatus = "warn"
	DoctorFail DoctorStatus = "fail"
)

// DoctorCheck represents one diagnostic check reported by `kia doctor`.
type DoctorCheck struct {
	Scope  string       `json:"scope"`
	Name   string       `json:"name"`
	Status DoctorStatus `json:"status"`
	Detail string       `json:"detail"`
	Hint   string       `json:"hint,omitempty"`
}

// Runtime carries shared execution state initialized from global CLI flags.
type Runtime struct {
	WorkspaceOverride string
	DryRun            bool
	Verbose           bool
	Workspace         workspace.Workspace
	Runner            *proc.Runner
	Stdout            io.Writer
	Stderr            io.Writer
}

// EnsureReady resolves Workspace and Runner if they have not been initialized yet.
func (rt *Runtime) EnsureReady() error {
	if rt.Workspace.Root == "" {
		ws, err := workspace.Discover(rt.WorkspaceOverride)
		if err != nil {
			return proc.UsageError("%v", err)
		}
		rt.Workspace = ws
	}
	if rt.Runner == nil {
		rt.Runner = proc.NewRunner(rt.DryRun, rt.Verbose)
	}
	rt.Runner.DryRun = rt.DryRun
	rt.Runner.Verbose = rt.Verbose
	if rt.Stdout != nil {
		rt.Runner.Stdout = rt.Stdout
	}
	if rt.Stderr != nil {
		rt.Runner.Stderr = rt.Stderr
	}
	return nil
}

// ActionCommands holds top-level verb commands onto which each OS attaches its
// own subcommand with OS-specific long flags.
type ActionCommands struct {
	Build          *cobra.Command
	QEMU           *cobra.Command
	Exec           *cobra.Command
	Symbolize      *cobra.Command
	Prog2C         *cobra.Command
	Extract        *cobra.Command
	ExtractImage   *cobra.Command
	CreateImage    *cobra.Command
	Crush          *cobra.Command
	Install        *cobra.Command
	InternalRunner *cobra.Command
}

// Platform defines the metadata and command registration entry point implemented
// by every OS package under pkg/os/<os>.
type Platform interface {
	Name() string
	DefaultPorts() Ports
	DefaultPaths(ws workspace.Workspace) Paths
	DoctorChecks(ws workspace.Workspace) []DoctorCheck
	RegisterCommands(rt *Runtime, actions *ActionCommands)
}

// SyzTargetBuilder is an internal capability interface used by pkg/syz to
// lazily build target-side syz-execprog and syz-executor binaries when absent.
type SyzTargetBuilder interface {
	BuildSyzTarget(ctx context.Context, r *proc.Runner, syzDir, syzArch string, jobs int) error
}

var (
	regMu   sync.RWMutex
	regList = map[string]Platform{}
)

// Register adds a platform implementation to the global registry.
func Register(p Platform) {
	regMu.Lock()
	defer regMu.Unlock()
	regList[p.Name()] = p
}

// All returns all registered platforms sorted deterministically by name.
func All() []Platform {
	regMu.RLock()
	defer regMu.RUnlock()
	names := make([]string, 0, len(regList))
	for name := range regList {
		names = append(names, name)
	}
	sort.Strings(names)
	res := make([]Platform, 0, len(names))
	for _, name := range names {
		res = append(res, regList[name])
	}
	return res
}

// Get looks up a registered platform by OS name.
func Get(name string) (Platform, bool) {
	regMu.RLock()
	defer regMu.RUnlock()
	p, ok := regList[name]
	return p, ok
}
