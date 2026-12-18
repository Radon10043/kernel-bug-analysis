package syz

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Radon10043/kia/pkg/proc"
)

var placeholderRe = regexp.MustCompile(`__[A-Z0-9_]+__`)

// CrushConfig models the subset of syz-manager / syz-crush JSON configuration
// fields inspected by kia before invoking syz-crush.
type CrushConfig struct {
	Target    string `json:"target"`
	Workdir   string `json:"workdir"`
	KernelObj string `json:"kernel_obj"`
	KernelSrc string `json:"kernel_src"`
	Image     string `json:"image"`
	SSHKey    string `json:"sshkey"`
	Syzkaller string `json:"syzkaller"`
	VM        struct {
		Kernel   string `json:"kernel"`
		Initrd   string `json:"initrd"`
		Rootfs   string `json:"rootfs"`
		QEMUArgs string `json:"qemu_args"`
	} `json:"vm"`
}

// CrushOpts configures a `kia crush` invocation.
type CrushOpts struct {
	ConfigPath  string
	ReproFile   string
	Infinite    bool
	RestartTime string
	Jobs        int
	NoCheck     bool
	HostFuzzer  bool
	ExtraArgs   []string
	TargetBuild TargetBuildFunc
}

// LoadCrushConfig reads and parses a user-edited syz-crush JSON config file.
func LoadCrushConfig(path string) (*CrushConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg CrushConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse syz-crush config %q: %w", path, err)
	}
	return &cfg, nil
}

// ValidateCrushConfig verifies that cfg contains no unedited __PLACEHOLDER__
// markers and that referenced kernel, image, sshkey, and syzkaller paths exist.
func ValidateCrushConfig(cfg *CrushConfig, cfgPath string) error {
	fields := []struct {
		name string
		val  string
	}{
		{"target", cfg.Target},
		{"workdir", cfg.Workdir},
		{"kernel_obj", cfg.KernelObj},
		{"kernel_src", cfg.KernelSrc},
		{"image", cfg.Image},
		{"sshkey", cfg.SSHKey},
		{"syzkaller", cfg.Syzkaller},
		{"vm.kernel", cfg.VM.Kernel},
		{"vm.initrd", cfg.VM.Initrd},
		{"vm.rootfs", cfg.VM.Rootfs},
		{"vm.qemu_args", cfg.VM.QEMUArgs},
	}

	var unreplaced []string
	for _, f := range fields {
		if m := placeholderRe.FindString(f.val); m != "" {
			unreplaced = append(unreplaced, fmt.Sprintf("%s=%q", f.name, f.val))
		}
	}
	if len(unreplaced) > 0 {
		return proc.UsageError("config %q still contains unreplaced placeholder(s): %s; please edit the file before running kia crush",
			cfgPath, strings.Join(unreplaced, ", "))
	}

	if cfg.Syzkaller == "" {
		return proc.UsageError("config %q must set \"syzkaller\"", cfgPath)
	}
	if _, err := os.Stat(cfg.Syzkaller); err != nil {
		return proc.UsageError("syzkaller directory %q from %q does not exist", cfg.Syzkaller, cfgPath)
	}
	if cfg.KernelObj != "" {
		if _, err := os.Stat(cfg.KernelObj); err != nil {
			return proc.UsageError("kernel_obj %q from %q does not exist", cfg.KernelObj, cfgPath)
		}
	}
	if cfg.VM.Kernel != "" {
		if _, err := os.Stat(cfg.VM.Kernel); err != nil {
			return proc.UsageError("vm.kernel %q from %q does not exist", cfg.VM.Kernel, cfgPath)
		}
	}
	if cfg.VM.Initrd != "" {
		if _, err := os.Stat(cfg.VM.Initrd); err != nil {
			return proc.UsageError("vm.initrd %q from %q does not exist", cfg.VM.Initrd, cfgPath)
		}
	}
	if cfg.Image != "" {
		if _, err := os.Stat(cfg.Image); err != nil {
			return proc.UsageError("image %q from %q does not exist", cfg.Image, cfgPath)
		}
	}
	if cfg.SSHKey != "" {
		if _, err := os.Stat(cfg.SSHKey); err != nil {
			return proc.UsageError("sshkey %q from %q does not exist", cfg.SSHKey, cfgPath)
		}
	}
	if cfg.VM.Rootfs != "" {
		if _, err := os.Stat(cfg.VM.Rootfs); err != nil {
			return proc.UsageError("vm.rootfs %q from %q does not exist", cfg.VM.Rootfs, cfgPath)
		}
	}
	return nil
}

// ParseTarget splits a syzkaller "os/arch" target string.
func ParseTarget(target string) (osName, arch string, err error) {
	parts := strings.Split(strings.TrimSpace(target), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", proc.UsageError("invalid syzkaller target %q (expected <os>/<arch>, e.g. linux/amd64)", target)
	}
	return parts[0], parts[1], nil
}

// RunCrush validates cfg, lazily builds missing syz-crush and target binaries,
// and executes syz-crush through Runner.
func RunCrush(ctx context.Context, r *proc.Runner, opts CrushOpts, sampleConfigHint string) error {
	if _, err := os.Stat(opts.ConfigPath); err != nil {
		if sampleConfigHint != "" {
			return proc.UsageError("crush config %q does not exist; copy %q to %q and edit the paths",
				opts.ConfigPath, sampleConfigHint, opts.ConfigPath)
		}
		return proc.UsageError("crush config %q does not exist", opts.ConfigPath)
	}
	if _, err := os.Stat(opts.ReproFile); err != nil {
		return proc.UsageError("reproducer file %q does not exist", opts.ReproFile)
	}

	cfg, err := LoadCrushConfig(opts.ConfigPath)
	if err != nil {
		return err
	}
	if !opts.NoCheck {
		if err := ValidateCrushConfig(cfg, opts.ConfigPath); err != nil {
			return err
		}
	}

	syzDir := cfg.Syzkaller
	if syzDir == "" {
		return proc.UsageError("config %q does not specify \"syzkaller\"", opts.ConfigPath)
	}

	crushBin, err := EnsureHostTool(ctx, r, syzDir, ToolCrush, opts.Jobs)
	if err != nil {
		return err
	}
	if cfg.Target != "" {
		targetOS, targetArch, err := ParseTarget(cfg.Target)
		if err != nil {
			return err
		}
		if opts.HostFuzzer || targetOS == "fuchsia" || targetOS == "blueos" {
			if _, err := EnsureTargetExecprog(ctx, r, syzDir, targetOS, targetArch, opts.Jobs, opts.TargetBuild); err != nil {
				return err
			}
		} else {
			if _, _, err := EnsureTargetBinaries(ctx, r, syzDir, targetOS, targetArch, opts.Jobs, opts.TargetBuild); err != nil {
				return err
			}
		}
	}

	if cfg.Workdir != "" && !r.DryRun {
		if err := os.MkdirAll(cfg.Workdir, 0o755); err != nil {
			return fmt.Errorf("create workdir %q: %w", cfg.Workdir, err)
		}
	}

	cfgAbs, err := filepath.Abs(opts.ConfigPath)
	if err != nil {
		cfgAbs = opts.ConfigPath
	}
	reproAbs, err := filepath.Abs(opts.ReproFile)
	if err != nil {
		reproAbs = opts.ReproFile
	}

	args := []string{
		"-config", cfgAbs,
		fmt.Sprintf("-infinite=%t", opts.Infinite),
	}
	if opts.RestartTime != "" {
		args = append(args, "-restart_time="+opts.RestartTime)
	}
	args = append(args, opts.ExtraArgs...)
	args = append(args, reproAbs)

	return r.Run(ctx, proc.CmdSpec{
		Name: crushBin,
		Args: args,
	})
}
