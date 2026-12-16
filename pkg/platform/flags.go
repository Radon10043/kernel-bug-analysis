package platform

import (
	"github.com/spf13/pflag"
)

// CommonQEMUOpts holds QEMU options shared across OS targets via struct embedding.
type CommonQEMUOpts struct {
	Image       string
	SSHPort     int
	QMPPort     int
	MonitorPort int
	MemMB       int
	SMP         int
	LogFile     string
	AppendLog   bool
	NoSnapshot  bool
	KVM         bool
	NoKVM       bool
	Timeout     int
	QEMUBin     string
}

// BindCommonQEMUFlags registers shared single-dash long QEMU flags using per-OS defaults.
func BindCommonQEMUFlags(fs *pflag.FlagSet, o *CommonQEMUOpts, def CommonQEMUOpts) {
	fs.StringVar(&o.Image, "image", def.Image, "path to rootfs or VM disk image")
	fs.IntVar(&o.SSHPort, "ssh-port", def.SSHPort, "forwarded host SSH port (alias: -port)")
	fs.IntVar(&o.QMPPort, "qmp-port", def.QMPPort, "QMP TCP port, 0 to disable")
	fs.IntVar(&o.MonitorPort, "monitor-port", def.MonitorPort, "HMP monitor TCP port, 0 to disable")
	fs.IntVar(&o.MemMB, "mem", def.MemMB, "VM memory in MB")
	fs.IntVar(&o.SMP, "smp", def.SMP, "number of vCPUs (alias: -cpu)")
	fs.StringVar(&o.LogFile, "log", def.LogFile, "serial console log file")
	fs.BoolVar(&o.AppendLog, "append-log", def.AppendLog, "append to serial log instead of truncating")
	fs.BoolVar(&o.NoSnapshot, "no-snapshot", def.NoSnapshot, "disable -snapshot (persist disk writes)")
	fs.BoolVar(&o.KVM, "kvm", def.KVM, "force KVM acceleration")
	fs.BoolVar(&o.NoKVM, "no-kvm", def.NoKVM, "force TCG software emulation")
	fs.IntVar(&o.Timeout, "timeout", def.Timeout, "bound QEMU run in seconds, 0=unlimited")
	fs.StringVar(&o.QEMUBin, "qemu-bin", def.QEMUBin, "override QEMU system binary")
}

// CommonExecOpts holds execution options shared across SSH-based OS targets.
type CommonExecOpts struct {
	File    string
	Mode    string
	SSHPort int
	Key     string
	Host    string
	Timeout int
}

// BindCommonExecFlags registers shared single-dash long exec flags using per-OS defaults.
func BindCommonExecFlags(fs *pflag.FlagSet, o *CommonExecOpts, def CommonExecOpts) {
	fs.StringVar(&o.File, "file", def.File, "path to C, ELF, or .syz/.prog reproducer")
	fs.StringVar(&o.Mode, "mode", def.Mode, "execution mode: auto, c, syz, binary")
	fs.IntVar(&o.SSHPort, "ssh-port", def.SSHPort, "forwarded SSH port (alias: -port)")
	fs.StringVar(&o.Key, "key", def.Key, "SSH private key path")
	fs.StringVar(&o.Host, "host", def.Host, "SSH target host")
	fs.IntVar(&o.Timeout, "timeout", def.Timeout, "bound execution in seconds, 0=unlimited")
}

// CommonSymbolizeOpts holds log symbolization options shared across OS targets.
type CommonSymbolizeOpts struct {
	Log       string
	OutDir    string
	OutLog    string
	Output    string
	SourceDir string
	ObjDir    string
	Arch      string
	Syzkaller string
}

// BindCommonSymbolizeFlags registers shared single-dash long symbolize flags.
func BindCommonSymbolizeFlags(fs *pflag.FlagSet, o *CommonSymbolizeOpts, def CommonSymbolizeOpts) {
	fs.StringVar(&o.Log, "log", def.Log, "input kernel console or crash log")
	fs.StringVar(&o.OutDir, "outdir", def.OutDir, "syz-symbolize crash output directory")
	fs.StringVar(&o.OutLog, "outlog", def.OutLog, "symbolized report file, or '-' for stdout")
	fs.StringVar(&o.Output, "output", def.Output, "alias for -outlog (omits -outdir unless -outdir is passed)")
	fs.StringVar(&o.SourceDir, "sourcedir", def.SourceDir, "kernel source directory")
	fs.StringVar(&o.ObjDir, "objdir", def.ObjDir, "directory or ELF file containing debug symbols (alias: -kernel-obj)")
	fs.StringVar(&o.Arch, "arch", def.Arch, "target syzkaller architecture")
	fs.StringVar(&o.Syzkaller, "syzkaller", def.Syzkaller, "syzkaller checkout directory")
}

// CommonCrushOpts holds options shared across `kia crush <os>` subcommands.
type CommonCrushOpts struct {
	File        string
	Config      string
	Infinite    bool
	RestartTime string
	Jobs        int
	NoCheck     bool
}

// BindCommonCrushFlags registers shared single-dash long crush flags.
func BindCommonCrushFlags(fs *pflag.FlagSet, o *CommonCrushOpts, def CommonCrushOpts) {
	fs.StringVar(&o.File, "file", def.File, "reproducer log or .syz/.prog passed to syz-crush")
	fs.StringVar(&o.Config, "config", def.Config, "path to user-edited syz-crush JSON config")
	fs.BoolVar(&o.Infinite, "infinite", def.Infinite, "pass -infinite=<bool> to syz-crush")
	fs.StringVar(&o.RestartTime, "restart-time", def.RestartTime, "pass -restart_time=<dur> to syz-crush")
	fs.IntVar(&o.Jobs, "jobs", def.Jobs, "parallel jobs when lazily building missing syzkaller tools")
	fs.BoolVar(&o.NoCheck, "no-check", def.NoCheck, "skip placeholder and path preflight checks on -config")
}

// NormalizeAliases returns a pflag NormalizeFunc mapping long flag aliases to
// their canonical names so Flags().Changed(canonical) works uniformly.
func NormalizeAliases(aliases map[string]string) func(*pflag.FlagSet, string) pflag.NormalizedName {
	return func(_ *pflag.FlagSet, name string) pflag.NormalizedName {
		if canonical, ok := aliases[name]; ok {
			return pflag.NormalizedName(canonical)
		}
		return pflag.NormalizedName(name)
	}
}
