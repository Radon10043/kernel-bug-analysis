package blueos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/repro"
	"github.com/Radon10043/kia/pkg/syz"
	"github.com/spf13/cobra"
)

// ExecOpts holds all flags for `kia exec blueos`.
type ExecOpts struct {
	File          string
	Mode          string
	KasanSelftest bool
	Kernel        string
	Image         string
	NoDisk        bool
	NoSnapshot    bool
	Arch          string
	Board         string
	QEMUBin       string
	SMP           int
	Mem           int
	Append        string
	Semihosting   bool
	LogFile       string
	TimeoutSec    int
	StrictTimeout bool
	SyzkallerDir  string
	Procs         int
	Repeat        int
	Sandbox       string
	VMType        string
	Enable        string
	Disable       string
	Threaded      bool
	NoThreaded    bool
	GuestIP       string
	GuestPort     int
}

type runnerBridgeConfig struct {
	Arch       string `json:"arch"`
	Board      string `json:"board"`
	QEMUBin    string `json:"qemu_bin"`
	Kernel     string `json:"kernel"`
	Image      string `json:"image"`
	NoDisk     bool   `json:"no_disk"`
	NoSnapshot bool   `json:"no_snapshot"`
	SMP        int    `json:"smp"`
	Mem        int    `json:"mem"`
	LogFile    string `json:"log_file"`
	GuestIP    string `json:"guest_ip"`
	GuestPort  int    `json:"guest_port"`
}

func (t *Platform) newExecCommand(rt *platform.Runtime) *cobra.Command {
	o := &ExecOpts{}
	cmd := &cobra.Command{
		Use:   "blueos [flags] [file] [-- extra-args...]",
		Short: "Execute a .syz/.prog reproducer, standalone BlueOS ELF, or KASAN selftest in QEMU",
		RunE: func(cmd *cobra.Command, args []string) error {
			return t.runExec(cmd, rt, o, args)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"kernel-dir": "kernel",
		"disk":       "image",
		"cpu":        "smp",
	}))
	fs.StringVar(&o.File, "file", "", "path to .syz/.prog program or standalone BlueOS ELF binary")
	fs.StringVar(&o.Mode, "mode", "auto", "input mode: auto, syz, or binary")
	fs.BoolVar(&o.KasanSelftest, "kasan-selftest", false, "boot KASAN-instrumented kernel.all with -append kasan_selftest")
	fs.StringVar(&o.Kernel, "kernel", "", "BlueOS kernel ELF or build directory containing kernel.all (alias: -kernel-dir)")
	fs.StringVar(&o.Image, "image", "", "FAT16 disk image blueos.img (alias: -disk)")
	fs.BoolVar(&o.NoDisk, "no-disk", false, "do not attach a VirtIO block device")
	fs.BoolVar(&o.NoSnapshot, "no-snapshot", false, "write block changes back to disk instead of snapshot=on")
	fs.StringVar(&o.Arch, "arch", "riscv64", "target architecture: riscv64, aarch64/arm64, riscv32, or arm")
	fs.StringVar(&o.Board, "board", "", "BlueOS board override (default derived from -arch)")
	fs.StringVar(&o.QEMUBin, "qemu-bin", "", "QEMU system binary override")
	fs.IntVar(&o.SMP, "smp", 1, "vCPU count (alias: -cpu)")
	fs.IntVar(&o.Mem, "mem", 256, "guest RAM in MiB")
	fs.StringVar(&o.Append, "append", "", "extra kernel command line for -mode binary")
	fs.BoolVar(&o.Semihosting, "semihosting", false, "enable semihosting when booting a standalone ELF")
	fs.StringVar(&o.LogFile, "log", "", "serial console log file (default: <repro>/kernel.log)")
	fs.IntVar(&o.TimeoutSec, "timeout", 30, "execution timeout in seconds, 0 to disable")
	fs.BoolVar(&o.StrictTimeout, "strict-timeout", false, "exit with code 124 when -timeout expires")
	fs.StringVar(&o.SyzkallerDir, "syzkaller", "", "syzkaller checkout directory")
	fs.IntVar(&o.Procs, "procs", 1, "parallel worker processes in syz mode")
	fs.IntVar(&o.Repeat, "repeat", 1, "repeat count in syz mode (0 = infinite)")
	fs.StringVar(&o.Sandbox, "sandbox", "none", "sandbox mode in syz mode")
	fs.StringVar(&o.VMType, "type", "qemudirect", "vminfo VM type for runner mode")
	fs.StringVar(&o.Enable, "enable", "none", "enabled syzkaller features")
	fs.StringVar(&o.Disable, "disable", "", "disabled syzkaller features")
	fs.BoolVar(&o.Threaded, "threaded", false, "force threaded mode in syz mode")
	fs.BoolVar(&o.NoThreaded, "no-threaded", false, "disable threaded mode in syz mode")
	fs.StringVar(&o.GuestIP, "guest-ip", "10.0.2.100", "SLiRP guestfwd IP for runner mode")
	fs.IntVar(&o.GuestPort, "guest-port", 12345, "SLiRP guestfwd port for runner mode")
	return cmd
}

func (t *Platform) newInternalRunnerCommand(rt *platform.Runtime) *cobra.Command {
	var cfgPath string
	cmd := &cobra.Command{
		Use:    "blueos -config-file <json> -- runner <ID> <HOST> <PORT>",
		Short:  "Internal dual-NIC SLiRP guestfwd runner bridge invoked by host syz-execprog",
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return t.runInternalRunner(cmd.Context(), rt, cfgPath, args)
		},
	}
	cmd.Flags().StringVar(&cfgPath, "config-file", "", "JSON runner bridge configuration file")
	return cmd
}

func (t *Platform) runExec(cmd *cobra.Command, rt *platform.Runtime, o *ExecOpts, args []string) error {
	if o.TimeoutSec < 0 {
		return proc.UsageError("-timeout must be non-negative (got %d)", o.TimeoutSec)
	}
	if o.Threaded && o.NoThreaded {
		return proc.UsageError("-threaded and -no-threaded cannot both be specified")
	}

	archInfo, err := NormalizeArch(o.Arch)
	if err != nil {
		return err
	}

	paths := t.DefaultPaths(rt.Workspace)
	if o.KasanSelftest {
		return t.execKasanSelftest(cmd.Context(), rt, o, archInfo, paths)
	}

	positional, extraArgs, err := splitPositionalAndExtra(cmd, args, 1)
	if err != nil {
		return err
	}

	filePath := o.File
	if len(positional) == 1 {
		if filePath != "" {
			return proc.UsageError("cannot specify both -file and a positional file argument")
		}
		filePath = positional[0]
	}

	mode, err := repro.ParseMode(o.Mode)
	if err != nil {
		return proc.UsageError("%v", err)
	}
	if filePath == "" {
		filePath = repro.ResolveDefaultFile(paths.ReproDir, mode, true)
	}
	if !isRegularFile(filePath) {
		return proc.UsageError("reproducer %q does not exist", filePath)
	}

	if mode == repro.ModeAuto {
		mode, err = repro.DetectMode(filePath, mode)
		if err != nil {
			return proc.UsageError("%v", err)
		}
	}

	switch mode {
	case repro.ModeBinary:
		return t.execBinary(cmd.Context(), rt, o, filePath, archInfo, paths)
	case repro.ModeSyz:
		return t.execSyz(cmd, rt, o, filePath, archInfo, paths, extraArgs)
	case repro.ModeC:
		return proc.UsageError("BlueOS runs as a single-address-space RTOS without a dynamic ELF loader or fork(); build a standalone GN app target with 'kia build blueos -target ...' and boot it via 'kia exec blueos -mode binary <elf>', or execute a .syz program via 'kia exec blueos -mode syz <file>'")
	default:
		return proc.UsageError("unsupported mode %q", mode)
	}
}

func (t *Platform) execBinary(ctx context.Context, rt *platform.Runtime, o *ExecOpts, elfPath string, archInfo ArchInfo, paths platform.Paths) error {
	logPath := o.LogFile
	if logPath == "" {
		logPath = filepath.Join(paths.ReproDir, "kernel.log")
	}
	qemuOpts := &QEMUOpts{
		Kernel:      elfPath,
		Image:       o.Image,
		NoDisk:      o.NoDisk,
		NoSnapshot:  o.NoSnapshot,
		Arch:        archInfo.Canonical,
		Board:       o.Board,
		QEMUBin:     o.QEMUBin,
		SMP:         o.SMP,
		Mem:         o.Mem,
		Append:      o.Append,
		Semihosting: o.Semihosting,
		LogFile:     logPath,
		TimeoutSec:  o.TimeoutSec,
	}
	err := t.runQEMU(ctx, rt, qemuOpts)
	return handleBoundedTimeout(rt, o.TimeoutSec, o.StrictTimeout, logPath, "exec-binary", err)
}

func (t *Platform) execKasanSelftest(ctx context.Context, rt *platform.Runtime, o *ExecOpts, archInfo ArchInfo, paths platform.Paths) error {
	logPath := o.LogFile
	if logPath == "" {
		logPath = filepath.Join(paths.ReproDir, "kernel.log")
	}
	qemuOpts := &QEMUOpts{
		Kernel:      o.Kernel,
		Image:       o.Image,
		NoDisk:      o.NoDisk,
		NoSnapshot:  o.NoSnapshot,
		Arch:        archInfo.Canonical,
		Board:       o.Board,
		QEMUBin:     o.QEMUBin,
		SMP:         o.SMP,
		Mem:         o.Mem,
		Append:      "kasan_selftest",
		Semihosting: o.Semihosting,
		LogFile:     logPath,
		TimeoutSec:  o.TimeoutSec,
	}
	err := t.runQEMU(ctx, rt, qemuOpts)
	if rt.DryRun {
		return err
	}
	err = handleBoundedTimeout(rt, o.TimeoutSec, o.StrictTimeout, logPath, "kasan-selftest", err)
	if err != nil {
		return err
	}
	raw, rerr := os.ReadFile(logPath)
	if rerr != nil {
		return fmt.Errorf("read kasan-selftest serial log %q: %w", logPath, rerr)
	}
	cleaned := string(syz.CleanLog(raw))
	if !strings.Contains(cleaned, "BUG: KASAN:") {
		return fmt.Errorf("KASAN selftest did not emit 'BUG: KASAN:' in %s (rebuild with kasan = true)", logPath)
	}
	fmt.Fprintf(rt.Stdout, "BlueOS KASAN selftest triggered BUG: KASAN: cleanly (log: %s)\n", logPath)
	return nil
}

func (t *Platform) execSyz(cmd *cobra.Command, rt *platform.Runtime, o *ExecOpts, filePath string, archInfo ArchInfo, paths platform.Paths, extraArgs []string) error {
	fs := cmd.Flags()
	procs := o.Procs
	repeat := o.Repeat
	sandbox := o.Sandbox
	threaded := ""
	if o.Threaded {
		threaded = "1"
	} else if o.NoThreaded {
		threaded = "0"
	}

	if hdr, err := repro.ParseHeaderFile(filePath); err == nil && hdr != nil {
		if !fs.Changed("procs") && hdr.Procs != nil && *hdr.Procs >= 1 {
			procs = *hdr.Procs
		}
		if !fs.Changed("repeat") && hdr.Repeat != nil {
			repeat = *hdr.Repeat
		}
		if !fs.Changed("sandbox") && hdr.Sandbox != nil && *hdr.Sandbox != "" {
			sandbox = *hdr.Sandbox
		}
		if threaded == "" && hdr.Threaded != nil {
			if *hdr.Threaded {
				threaded = "1"
			} else {
				threaded = "0"
			}
		}
	}
	if procs < 1 {
		return proc.UsageError("-procs must be >= 1 (got %d)", procs)
	}
	if repeat < 0 {
		return proc.UsageError("-repeat must be >= 0 (got %d)", repeat)
	}

	syzDir := o.SyzkallerDir
	if syzDir == "" {
		syzDir = paths.SyzkallerDir
	}
	logPath := o.LogFile
	if logPath == "" {
		logPath = filepath.Join(paths.ReproDir, "kernel.log")
	}

	kernelArg := o.Kernel
	if kernelArg == "" {
		kernelArg = paths.KernelDir
	}
	kernelELF, err := resolveBlueOSKernelELF(kernelArg)
	if err != nil {
		return err
	}

	diskImg := ""
	if !o.NoDisk {
		if o.Image != "" {
			diskImg, err = resolveBlueOSDiskImage(o.Image)
			if err != nil {
				return err
			}
		} else if isRegularFile(paths.ImagePath) {
			diskImg, _ = realPathAbs(paths.ImagePath)
		}
	}

	execprogArgs := []string{
		"-os=blueos",
		"-arch=" + archInfo.Syz,
		"-sandbox=" + sandbox,
		fmt.Sprintf("-procs=%d", procs),
		fmt.Sprintf("-repeat=%d", repeat),
		"-output",
	}
	if o.VMType != "" {
		execprogArgs = append(execprogArgs, "-type="+o.VMType)
	}
	if o.Disable != "" {
		execprogArgs = append(execprogArgs, "-disable="+o.Disable)
	} else {
		execprogArgs = append(execprogArgs, "-enable="+o.Enable)
	}
	if threaded == "0" {
		execprogArgs = append(execprogArgs, "-threaded=false")
	} else if threaded == "1" {
		execprogArgs = append(execprogArgs, "-threaded=true")
	}
	execprogArgs = append(execprogArgs, extraArgs...)
	execprogArgs = append(execprogArgs, filePath)

	if rt.DryRun {
		execprogBin := filepath.Join(syzDir, "bin", "blueos_"+archInfo.Syz, "syz-execprog")
		fmt.Fprintf(rt.Stdout, "[dry-run] %s (executor bridge -> kia _runner blueos, kernel=%s, guest=%s:%d)\n",
			proc.FormatCommand(execprogBin, execprogArgs), kernelELF, o.GuestIP, o.GuestPort)
		return nil
	}

	execprogBin, err := syz.EnsureTargetExecprog(cmd.Context(), rt.Runner, syzDir, "blueos", archInfo.Syz, 8, t.BuildSyzTarget)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(logPath, nil, 0o644); err != nil {
		return err
	}

	tmpDir, err := os.MkdirTemp("", "kia-blueos-runner-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	bridgeCfg := runnerBridgeConfig{
		Arch:       archInfo.Canonical,
		Board:      o.Board,
		QEMUBin:    o.QEMUBin,
		Kernel:     kernelELF,
		Image:      diskImg,
		NoDisk:     o.NoDisk,
		NoSnapshot: o.NoSnapshot,
		SMP:        o.SMP,
		Mem:        o.Mem,
		LogFile:    logPath,
		GuestIP:    o.GuestIP,
		GuestPort:  o.GuestPort,
	}
	cfgJSON, err := json.Marshal(&bridgeCfg)
	if err != nil {
		return err
	}
	cfgFile := filepath.Join(tmpDir, "runner.json")
	if err := os.WriteFile(cfgFile, cfgJSON, 0o644); err != nil {
		return err
	}

	selfExe, err := os.Executable()
	if err != nil {
		return err
	}
	wrapperPath := filepath.Join(tmpDir, "blueos-runner-bridge.sh")
	wrapperBody := fmt.Sprintf("#!/usr/bin/env bash\nexec %s -workspace %s _runner blueos -config-file %s -- \"$@\"\n",
		shellQuoteArg(selfExe), shellQuoteArg(rt.Workspace.Root), shellQuoteArg(cfgFile))
	if err := os.WriteFile(wrapperPath, []byte(wrapperBody), 0o755); err != nil {
		return err
	}

	fullArgs := append([]string{"-executor=" + wrapperPath}, execprogArgs...)
	err = rt.Runner.Run(cmd.Context(), proc.CmdSpec{
		Name:    execprogBin,
		Args:    fullArgs,
		Timeout: time.Duration(o.TimeoutSec) * time.Second,
		Stdout:  rt.Stdout,
		Stderr:  rt.Stderr,
	})
	return handleBoundedTimeout(rt, o.TimeoutSec, o.StrictTimeout, logPath, "exec-syz", err)
}

func (t *Platform) runInternalRunner(ctx context.Context, rt *platform.Runtime, cfgPath string, args []string) error {
	if cfgPath == "" {
		return proc.UsageError("-config-file is required for 'kia _runner blueos'")
	}
	if len(args) < 4 || args[0] != "runner" {
		return proc.UsageError("unexpected syz-executor invocation (expected: runner ID HOST PORT, got: %v)", args)
	}
	runnerID, rpcPort := args[1], args[3]
	if _, err := strconv.Atoi(runnerID); err != nil {
		return proc.UsageError("invalid runner ID %q", runnerID)
	}
	if _, err := strconv.Atoi(rpcPort); err != nil {
		return proc.UsageError("invalid RPC port %q", rpcPort)
	}

	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return err
	}
	var cfg runnerBridgeConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return err
	}

	qemuOpts := &QEMUOpts{
		Arch:       cfg.Arch,
		Board:      cfg.Board,
		QEMUBin:    cfg.QEMUBin,
		Kernel:     cfg.Kernel,
		Image:      cfg.Image,
		NoDisk:     cfg.NoDisk,
		NoSnapshot: cfg.NoSnapshot,
		SMP:        cfg.SMP,
		Mem:        cfg.Mem,
		LogFile:    cfg.LogFile,
		AppendLog:  true,
		RPCDualNIC: true,
		GuestFwd:   []string{fmt.Sprintf("tcp:%s:%d-tcp:127.0.0.1:%s", cfg.GuestIP, cfg.GuestPort, rpcPort)},
		Append:     fmt.Sprintf(";syz-executor,runner,%s,%s,%d;", runnerID, cfg.GuestIP, cfg.GuestPort),
	}
	return t.runQEMU(ctx, rt, qemuOpts)
}

func handleBoundedTimeout(rt *platform.Runtime, timeoutSec int, strict bool, logFile, tag string, err error) error {
	if err == nil || timeoutSec <= 0 {
		return err
	}
	if proc.ExitCode(err) == proc.ExitTimeout || errors.Is(err, context.DeadlineExceeded) {
		fmt.Fprintf(rt.Stderr, "[%s] execution bounded at %ds timeout (serial log: %s)\n", tag, timeoutSec, logFile)
		if strict {
			return err
		}
		return nil
	}
	return err
}
