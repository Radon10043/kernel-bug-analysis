package ruxos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/repro"
	"github.com/google/shlex"
	"github.com/spf13/cobra"
)

// ExecOpts holds all flags for `kia exec ruxos`.
type ExecOpts struct {
	File           string
	Mode           string
	KernelDir      string
	Rootfs         string
	ImageDir       string
	Disk           string
	NoDisk         bool
	NoSnapshot     bool
	Stage          []string
	Arch           string
	CC             string
	CFlags         string
	Static         bool
	NoRelocateMmap bool
	SMP            int
	Mem            int
	Accel          string
	KVM            bool
	NoKVM          bool
	Net            bool
	NoNet          bool
	HostFwd        []string
	LogFile        string
	TimeoutSec     int
	StrictTimeout  bool
	SyzkallerDir   string
	Executor       string
	ViaC           bool
	NoFork         bool
	Fork           bool
	Procs          int
	Repeat         int
	Sandbox        string
	VMType         string
	Enable         string
	Disable        string
	Threaded       bool
	NoThreaded     bool
	Segv           bool
	GuestIP        string
	GuestPort      int
}

type runnerBridgeConfig struct {
	Arch          string   `json:"arch"`
	KernelDir     string   `json:"kernel_dir"`
	ImageDir      string   `json:"image_dir"`
	Rootfs        string   `json:"rootfs"`
	LogFile       string   `json:"log_file"`
	GuestIP       string   `json:"guest_ip"`
	GuestPort     int      `json:"guest_port"`
	StageExecutor string   `json:"stage_executor"`
	Disk          string   `json:"disk"`
	NoDisk        bool     `json:"no_disk"`
	NoSnapshot    bool     `json:"no_snapshot"`
	SMP           int      `json:"smp"`
	Mem           int      `json:"mem"`
	Accel         string   `json:"accel"`
	KVM           bool     `json:"kvm"`
	NoKVM         bool     `json:"no_kvm"`
	Stage         []string `json:"stage"`
	HostFwd       []string `json:"host_fwd"`
}

func (t *Platform) newExecCommand(rt *platform.Runtime) *cobra.Command {
	o := &ExecOpts{}
	cmd := &cobra.Command{
		Use:   "ruxos [flags] [file] [-- extra-args...]",
		Short: "Compile or convert and run a C, ELF, or .syz reproducer under RuxOS QEMU",
		RunE: func(cmd *cobra.Command, args []string) error {
			return t.runExec(cmd, rt, o, args)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"kernel-dir": "kernel",
		"scratch":    "disk",
		"cpu":        "smp",
	}))
	fs.StringVar(&o.File, "file", "", "path to C source, ELF binary, or .syz/.prog reproducer")
	fs.StringVar(&o.Mode, "mode", "auto", "input mode: auto, c, syz, or binary")
	fs.StringVar(&o.KernelDir, "kernel", "", "RuxOS build directory or kernel image path (alias: -kernel-dir)")
	fs.StringVar(&o.Rootfs, "rootfs", "", "RuxOS 9p rootfs directory")
	fs.StringVar(&o.ImageDir, "image-dir", "", "RuxOS image directory containing rootfs/ and scratch.img")
	fs.StringVar(&o.Disk, "disk", "", "VirtIO block image to attach (alias: -scratch)")
	fs.BoolVar(&o.NoDisk, "no-disk", false, "do not attach a VirtIO block device")
	fs.BoolVar(&o.NoSnapshot, "no-snapshot", false, "write block changes back to disk")
	fs.StringArrayVar(&o.Stage, "stage", nil, "additional host file/dir to stage into rootfs")
	fs.StringVar(&o.Arch, "arch", "x86_64", "target architecture: x86_64, riscv64, or aarch64")
	fs.StringVar(&o.CC, "cc", "", "explicit musl C compiler (default: <arch>-linux-musl-gcc)")
	fs.StringVar(&o.CFlags, "cflags", "", "override base C compiler flags (default: -O2 -Wno-stringop-overflow -pthread)")
	fs.BoolVar(&o.Static, "static", false, "compile as static PIE (-static-pie) instead of dynamic musl PIE")
	fs.BoolVar(&o.NoRelocateMmap, "no-relocate-mmap", false, "do not relocate syzkaller lower-half MAP_FIXED addresses")
	fs.IntVar(&o.SMP, "smp", 2, "vCPU count (alias: -cpu)")
	fs.IntVar(&o.Mem, "mem", 2048, "guest RAM in MiB")
	fs.StringVar(&o.Accel, "accel", "tcg", "QEMU accelerator: tcg or kvm")
	fs.BoolVar(&o.KVM, "kvm", false, "alias for -accel kvm")
	fs.BoolVar(&o.NoKVM, "no-kvm", false, "alias for -accel tcg")
	fs.BoolVar(&o.Net, "net", true, "enable user-mode VirtIO network device")
	fs.BoolVar(&o.NoNet, "no-net", false, "disable VirtIO network device")
	fs.StringArrayVar(&o.HostFwd, "port", nil, "forward host TCP port to guest port")
	fs.StringVar(&o.LogFile, "log", "", "serial console log file (default: <repro>/kernel.log)")
	fs.IntVar(&o.TimeoutSec, "timeout", 20, "execution timeout in seconds, 0 to disable")
	fs.BoolVar(&o.StrictTimeout, "strict-timeout", false, "exit with code 124 when -timeout expires")
	fs.StringVar(&o.SyzkallerDir, "syzkaller", "", "syzkaller checkout directory")
	fs.StringVar(&o.Executor, "executor", "", "explicit RuxOS syz-executor binary for runner mode")
	fs.BoolVar(&o.ViaC, "via-c", false, "convert .syz/.prog via RuxOS prog2c and run as C")
	fs.BoolVar(&o.NoFork, "no-fork", true, "force -no-fork when converting via prog2c")
	fs.BoolVar(&o.Fork, "fork", false, "keep upstream fork() loop when converting via prog2c")
	fs.IntVar(&o.Procs, "procs", 1, "parallel worker processes in syz mode")
	fs.IntVar(&o.Repeat, "repeat", 1, "repeat count in syz mode (0 = infinite)")
	fs.StringVar(&o.Sandbox, "sandbox", "none", "sandbox mode in syz mode")
	fs.StringVar(&o.VMType, "type", "qemudirect", "vminfo VM type for runner mode")
	fs.StringVar(&o.Enable, "enable", "none", "enabled syzkaller features")
	fs.StringVar(&o.Disable, "disable", "", "disabled syzkaller features")
	fs.BoolVar(&o.Threaded, "threaded", false, "force threaded mode")
	fs.BoolVar(&o.NoThreaded, "no-threaded", false, "disable threaded mode")
	fs.BoolVar(&o.Segv, "segv", false, "catch and ignore SIGSEGV when converting with -via-c")
	fs.StringVar(&o.GuestIP, "guest-ip", "10.0.2.100", "SLiRP guestfwd IP for runner mode")
	fs.IntVar(&o.GuestPort, "guest-port", 12345, "SLiRP guestfwd port for runner mode")
	return cmd
}

func (t *Platform) newInternalRunnerCommand(rt *platform.Runtime) *cobra.Command {
	var cfgPath string
	cmd := &cobra.Command{
		Use:    "ruxos -config-file <json> -- runner <ID> <HOST> <PORT>",
		Short:  "Internal SLiRP guestfwd runner bridge invoked by host syz-execprog",
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return t.runInternalRunner(cmd.Context(), rt, cfgPath, args)
		},
	}
	cmd.Flags().StringVar(&cfgPath, "config-file", "", "JSON runner bridge configuration file")
	return cmd
}

// RelocateRuxOSMmap rewrites syzkaller lower-half MAP_FIXED DataOffset literals
// into RuxOS's upper canonical user VMA space (0xffffa00000000000 on x86_64/aarch64
// or 0xffffffe000000000 on riscv64) and replaces "./syzkaller." with "/tmp/syzkaller.".
func RelocateRuxOSMmap(src, ruxArch string) (updated string, count int, origBase, targetBase uint64) {
	targetBase = 0xFFFFA00000000000
	if ruxArch == "riscv64" {
		targetBase = 0xFFFFFFE000000000
	}

	has7f := strings.Contains(src, "0x7f0000000000") ||
		strings.Contains(src, "0x7efffffff000") ||
		strings.Contains(src, "0x7efffefff000") ||
		(strings.Contains(src, "0x7f0000") && (strings.Contains(src, "mmap") || strings.Contains(src, "mremap") || strings.Contains(src, "munmap") || strings.Contains(src, "NONFAILING")))
	has64 := !has7f && (strings.Contains(src, "0x200000000000") || strings.Contains(src, "0x1ffffffff000"))
	has32 := !has7f && !has64 && strings.Contains(src, "mmap") && (strings.Contains(src, "0x20000000") || strings.Contains(src, "0x1ffff000"))

	if !has7f && !has64 && !has32 {
		return src, 0, 0, targetBase
	}

	var lo, hi uint64
	if has7f {
		origBase, lo, hi = 0x7F0000000000, 0x7EFF00000000, 0x7F0100000000
	} else if has64 {
		origBase, lo, hi = 0x200000000000, 0x1FFFF0000000, 0x200100000000
	} else {
		origBase, lo, hi = 0x20000000, 0x1FFF0000, 0x22000000
	}

	updated = hexLitRe.ReplaceAllStringFunc(src, func(m string) string {
		sub := hexLitRe.FindStringSubmatch(m)
		val, err := strconv.ParseUint(sub[1], 16, 64)
		if err != nil || val < lo || val >= hi {
			return m
		}
		count++
		reloc := targetBase + (val - origBase)
		suf := sub[2]
		if suf == "" {
			suf = "ul"
		}
		return fmt.Sprintf("0x%x%s", reloc, suf)
	})
	updated = strings.ReplaceAll(updated, "./syzkaller.", "/tmp/syzkaller.")
	return updated, count, origBase, targetBase
}

func (t *Platform) runExec(cmd *cobra.Command, rt *platform.Runtime, o *ExecOpts, args []string) error {
	fs := cmd.Flags()
	dashIdx := cmd.ArgsLenAtDash()
	var positional, extraArgs []string
	if dashIdx >= 0 {
		positional = args[:dashIdx]
		extraArgs = args[dashIdx:]
	} else {
		positional = args
	}

	filePath := o.File
	if len(positional) > 1 {
		return proc.UsageError("expected at most 1 positional file argument, got %d", len(positional))
	}
	if len(positional) == 1 {
		if filePath != "" {
			return proc.UsageError("cannot specify both -file and a positional file argument")
		}
		filePath = positional[0]
	}

	if o.TimeoutSec < 0 {
		return proc.UsageError("-timeout must be non-negative (got %d)", o.TimeoutSec)
	}
	ruxArch, syzArch, err := NormalizeArch(o.Arch)
	if err != nil {
		return err
	}

	mode, err := repro.ParseMode(o.Mode)
	if err != nil {
		return proc.UsageError("%v", err)
	}
	syzHint := o.ViaC || o.Executor != "" || fs.Changed("procs") || fs.Changed("repeat") || fs.Changed("sandbox") || fs.Changed("enable") || fs.Changed("disable")
	cHint := fs.Changed("cc") || fs.Changed("cflags") || o.Static || o.NoRelocateMmap

	paths := t.DefaultPaths(rt.Workspace)
	if filePath == "" {
		filePath = repro.ResolveDefaultFile(paths.ReproDir, mode, syzHint && !cHint)
	}
	if !isRegularFile(filePath) {
		return proc.UsageError("reproducer %q does not exist", filePath)
	}

	if mode == repro.ModeAuto {
		mode, err = repro.DetectMode(filePath, mode)
		if err != nil {
			if cHint && !syzHint {
				mode = repro.ModeC
			} else if syzHint && !cHint {
				mode = repro.ModeSyz
			} else {
				return proc.UsageError("%v", err)
			}
		}
	}

	switch mode {
	case repro.ModeC:
		return t.execC(cmd.Context(), rt, o, filePath, ruxArch, extraArgs)
	case repro.ModeBinary:
		return t.execBinary(cmd.Context(), rt, o, filePath, ruxArch, extraArgs)
	case repro.ModeSyz:
		return t.execSyz(cmd, rt, o, filePath, ruxArch, syzArch, paths, extraArgs)
	default:
		return proc.UsageError("unsupported mode %q", mode)
	}
}

func (t *Platform) execC(ctx context.Context, rt *platform.Runtime, o *ExecOpts, srcPath, ruxArch string, guestArgs []string) error {
	muslCC := findMuslCC(ruxArch, o.CC)
	if !rt.DryRun && muslCC == "" {
		want := o.CC
		if want == "" {
			want = ruxArch + "-linux-musl-gcc"
		}
		return proc.UsageError("musl C compiler %q not found", want)
	}
	if muslCC == "" {
		muslCC = ruxArch + "-linux-musl-gcc"
	}

	var baseFlags []string
	if strings.TrimSpace(o.CFlags) != "" {
		parsed, err := shlex.Split(o.CFlags)
		if err != nil {
			return proc.UsageError("invalid -cflags: %v", err)
		}
		baseFlags = parsed
	} else {
		baseFlags = []string{"-O2", "-Wno-stringop-overflow", "-pthread"}
	}

	var linkFlags []string
	if o.Static {
		linkFlags = []string{"-static-pie"}
	} else if !containsAny(baseFlags, "-pie", "-static", "-static-pie") {
		linkFlags = []string{"-fPIE", "-pie"}
	}
	if ruxArch == "x86_64" && !containsAny(baseFlags, "-mno-red-zone", "-mred-zone") {
		baseFlags = append(baseFlags, "-mno-red-zone")
	}

	if rt.DryRun {
		ccArgs := append(append([]string{}, baseFlags...), linkFlags...)
		ccArgs = append(ccArgs, srcPath, "-o", "/tmp/repro")
		fmt.Fprintf(rt.Stdout, "[dry-run] %s (relocate-mmap=%t)\n", proc.FormatCommand(muslCC, ccArgs), !o.NoRelocateMmap)
		qemuOpts := o.toQEMUOpts(ruxArch, "/tmp/repro:/bin/repro")
		return t.runQEMU(ctx, rt, qemuOpts, append([]string{"/bin/repro"}, guestArgs...))
	}

	tmpDir, err := os.MkdirTemp("", "kia-ruxos-exec-c-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	compileSrc := srcPath
	if !o.NoRelocateMmap {
		if raw, err := os.ReadFile(srcPath); err == nil {
			reloc, cnt, origBase, tgtBase := RelocateRuxOSMmap(string(raw), ruxArch)
			if cnt > 0 {
				relocPath := filepath.Join(tmpDir, "repro-relocated.c")
				if err := os.WriteFile(relocPath, []byte(reloc), 0o644); err == nil {
					fmt.Fprintf(rt.Stderr, "[exec-c] relocated %d syzkaller lower-half address literal(s) (0x%x -> 0x%x) for RuxOS user VMA layout\n",
						cnt, origBase, tgtBase)
					compileSrc = relocPath
				}
			}
		}
	}

	reproBin := filepath.Join(tmpDir, "repro")
	ccArgs := append(append([]string{}, baseFlags...), linkFlags...)
	ccArgs = append(ccArgs, compileSrc, "-o", reproBin)
	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name:   muslCC,
		Args:   ccArgs,
		Stdout: rt.Stdout,
		Stderr: rt.Stderr,
	}); err != nil {
		if o.Static {
			fmt.Fprintf(rt.Stderr, "[exec-c] retrying with -static...\n")
			retryArgs := append(append([]string{}, baseFlags...), "-static", compileSrc, "-o", reproBin)
			if rerr := rt.Runner.Run(ctx, proc.CmdSpec{
				Name:   muslCC,
				Args:   retryArgs,
				Stdout: rt.Stdout,
				Stderr: rt.Stderr,
			}); rerr != nil {
				return rerr
			}
		} else {
			return err
		}
	}
	_ = os.Chmod(reproBin, 0o755)

	qemuOpts := o.toQEMUOpts(ruxArch, reproBin+":/bin/repro")
	err = t.runQEMU(ctx, rt, qemuOpts, append([]string{"/bin/repro"}, guestArgs...))
	return handleBoundedTimeout(rt, o.TimeoutSec, o.StrictTimeout, o.LogFile, "exec-c", err)
}

func (t *Platform) execBinary(ctx context.Context, rt *platform.Runtime, o *ExecOpts, binPath, ruxArch string, guestArgs []string) error {
	qemuOpts := o.toQEMUOpts(ruxArch, binPath+":/bin/repro")
	err := t.runQEMU(ctx, rt, qemuOpts, append([]string{"/bin/repro"}, guestArgs...))
	return handleBoundedTimeout(rt, o.TimeoutSec, o.StrictTimeout, o.LogFile, "exec-binary", err)
}

func (t *Platform) execSyz(cmd *cobra.Command, rt *platform.Runtime, o *ExecOpts, filePath, ruxArch, syzArch string, paths platform.Paths, extraArgs []string) error {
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
	imgDir := o.ImageDir
	if imgDir == "" {
		imgDir = paths.ImagePath
	}
	rootfs := o.Rootfs
	if rootfs == "" {
		rootfs = filepath.Join(imgDir, "rootfs")
	} else if isDir(filepath.Join(rootfs, "rootfs")) && !isDir(filepath.Join(rootfs, "lib")) {
		imgDir = rootfs
		rootfs = filepath.Join(rootfs, "rootfs")
	}

	kernelCheckDir := o.KernelDir
	if kernelCheckDir == "" {
		kernelCheckDir = paths.KernelDir
	}
	if isRegularFile(kernelCheckDir) {
		kernelCheckDir = filepath.Dir(kernelCheckDir)
	}
	kernelLacksRunner := false
	if isDir(filepath.Join(kernelCheckDir, "ulib", "ruxmusl", "src")) {
		scBytes, _ := os.ReadFile(filepath.Join(kernelCheckDir, "ulib", "ruxmusl", "src", "x86_64", "syscall_id.rs"))
		if !isDir(filepath.Join(kernelCheckDir, "apps", "c", "syz-loader")) || !strings.Contains(strings.ToUpper(string(scBytes)), "FTRUNCATE") {
			kernelLacksRunner = true
		}
	}

	viaC := o.ViaC
	var executorBin string
	stageExecutor := false
	if !viaC {
		if o.Executor != "" {
			if !isRegularFile(o.Executor) {
				return proc.UsageError("specified -executor binary not found: %q", o.Executor)
			}
			executorBin, _ = realPathAbs(o.Executor)
			stageExecutor = true
		} else if kernelLacksRunner {
			fmt.Fprintf(rt.Stderr, "[exec-syz] unpatched RuxOS tree lacks shmem ftruncate for syz-executor; falling back to -via-c\n")
			viaC = true
		} else if isExecutableFile(filepath.Join(rootfs, "bin", "syz-executor")) {
			executorBin, _ = realPathAbs(filepath.Join(rootfs, "bin", "syz-executor"))
		} else if isExecutableFile(filepath.Join(syzDir, "bin", "linux_"+syzArch, "syz-executor-ruxos")) {
			executorBin, _ = realPathAbs(filepath.Join(syzDir, "bin", "linux_"+syzArch, "syz-executor-ruxos"))
			stageExecutor = true
		} else {
			fmt.Fprintf(rt.Stderr, "[exec-syz] RuxOS syz-executor not found; falling back to -via-c\n")
			viaC = true
		}
	}

	if viaC {
		p2cOpts := &Prog2COpts{
			NoFork:     o.NoFork && !o.Fork,
			Fork:       o.Fork,
			Repeat:     repeat,
			Procs:      procs,
			Sandbox:    sandbox,
			Enable:     o.Enable,
			Disable:    o.Disable,
			Threaded:   threaded == "1",
			NoThreaded: threaded == "0",
			Segv:       o.Segv,
		}
		if rt.DryRun {
			_ = t.generateRuxOSC(cmd.Context(), rt, filePath, "/tmp/repro.c", syzArch, syzDir, p2cOpts, fs.Changed("repeat"), fs.Changed("procs"), fs.Changed("sandbox"), nil)
			return t.execC(cmd.Context(), rt, o, "/tmp/repro.c", ruxArch, nil)
		}
		tmpDir, err := os.MkdirTemp("", "kia-ruxos-viac-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmpDir)
		tmpC := filepath.Join(tmpDir, "repro.c")
		if err := t.generateRuxOSC(cmd.Context(), rt, filePath, tmpC, syzArch, syzDir, p2cOpts, fs.Changed("repeat"), fs.Changed("procs"), fs.Changed("sandbox"), nil); err != nil {
			return err
		}
		return t.execC(cmd.Context(), rt, o, tmpC, ruxArch, nil)
	}

	logPath := o.LogFile
	if logPath == "" {
		logPath = filepath.Join(paths.ReproDir, "kernel.log")
	}

	execprogArgs := []string{
		"-os=linux",
		"-arch=" + syzArch,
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
	}
	execprogArgs = append(execprogArgs, extraArgs...)
	execprogArgs = append(execprogArgs, filePath)

	if rt.DryRun {
		execprogBin := filepath.Join(syzDir, "bin", fmt.Sprintf("%s_%s", runtime.GOOS, runtime.GOARCH), "syz-execprog")
		fmt.Fprintf(rt.Stdout, "[dry-run] %s (executor bridge -> kia _runner ruxos, guest=%s:%d)\n",
			proc.FormatCommand(execprogBin, execprogArgs), o.GuestIP, o.GuestPort)
		return nil
	}

	execprogBin, err := ensureHostExecprog(cmd.Context(), rt, syzDir, 8)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(logPath, nil, 0o644); err != nil {
		return err
	}

	tmpDir, err := os.MkdirTemp("", "kia-ruxos-runner-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	bridgeCfg := runnerBridgeConfig{
		Arch:       ruxArch,
		KernelDir:  o.KernelDir,
		ImageDir:   imgDir,
		Rootfs:     o.Rootfs,
		LogFile:    logPath,
		GuestIP:    o.GuestIP,
		GuestPort:  o.GuestPort,
		Disk:       o.Disk,
		NoDisk:     o.NoDisk,
		NoSnapshot: o.NoSnapshot,
		SMP:        o.SMP,
		Mem:        o.Mem,
		Accel:      o.Accel,
		KVM:        o.KVM,
		NoKVM:      o.NoKVM,
		Stage:      o.Stage,
		HostFwd:    o.HostFwd,
	}
	if stageExecutor {
		bridgeCfg.StageExecutor = executorBin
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
	wrapperPath := filepath.Join(tmpDir, "ruxos-runner-bridge.sh")
	wrapperBody := fmt.Sprintf("#!/usr/bin/env bash\nexec %s -workspace %s _runner ruxos -config-file %s -- \"$@\"\n",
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
		return proc.UsageError("-config-file is required for 'kia _runner ruxos'")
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

	stage := append([]string{}, cfg.Stage...)
	if cfg.StageExecutor != "" {
		stage = append(stage, cfg.StageExecutor+":/bin/syz-executor")
	}
	qemuOpts := &QEMUOpts{
		Arch:       cfg.Arch,
		KernelDir:  cfg.KernelDir,
		ImageDir:   cfg.ImageDir,
		Rootfs:     cfg.Rootfs,
		Disk:       cfg.Disk,
		NoDisk:     cfg.NoDisk,
		NoSnapshot: cfg.NoSnapshot,
		Stage:      stage,
		SMP:        cfg.SMP,
		Mem:        cfg.Mem,
		Accel:      cfg.Accel,
		KVM:        cfg.KVM,
		NoKVM:      cfg.NoKVM,
		LogFile:    cfg.LogFile,
		AppendLog:  true,
		Net:        true,
		HostFwd:    cfg.HostFwd,
		GuestFwd:   []string{fmt.Sprintf("tcp:%s:%d-tcp:127.0.0.1:%s", cfg.GuestIP, cfg.GuestPort, rpcPort)},
	}
	guestCmd := []string{"/bin/syz-executor", "runner", runnerID, cfg.GuestIP, strconv.Itoa(cfg.GuestPort)}
	return t.runQEMU(ctx, rt, qemuOpts, guestCmd)
}

func (o *ExecOpts) toQEMUOpts(ruxArch, extraStage string) *QEMUOpts {
	stage := append([]string{}, o.Stage...)
	if extraStage != "" {
		stage = append(stage, extraStage)
	}
	return &QEMUOpts{
		Arch:       ruxArch,
		KernelDir:  o.KernelDir,
		Rootfs:     o.Rootfs,
		ImageDir:   o.ImageDir,
		Disk:       o.Disk,
		NoDisk:     o.NoDisk,
		NoSnapshot: o.NoSnapshot,
		Stage:      stage,
		SMP:        o.SMP,
		Mem:        o.Mem,
		Accel:      o.Accel,
		KVM:        o.KVM,
		NoKVM:      o.NoKVM,
		Net:        o.Net,
		NoNet:      o.NoNet,
		HostFwd:    o.HostFwd,
		LogFile:    o.LogFile,
		TimeoutSec: o.TimeoutSec,
	}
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

func ensureHostExecprog(ctx context.Context, rt *platform.Runtime, syzDir string, jobs int) (string, error) {
	candidates := []string{
		filepath.Join(syzDir, "bin", "syz-execprog"),
		filepath.Join(syzDir, "bin", fmt.Sprintf("%s_%s", runtime.GOOS, runtime.GOARCH), "syz-execprog"),
	}
	for _, cand := range candidates {
		if isExecutableFile(cand) {
			return cand, nil
		}
	}
	mk := filepath.Join(syzDir, "Makefile")
	if st, err := os.Stat(mk); err != nil || st.IsDir() {
		return "", proc.UsageError("syzkaller checkout not found at %q (missing Makefile); clone syzkaller there or pass -syzkaller", syzDir)
	}
	if jobs <= 0 {
		jobs = 8
	}
	fmt.Fprintf(rt.Stderr, "[kia] host syz-execprog missing; lazily building in %s...\n", syzDir)
	err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name: "make",
		Args: []string{
			"-C", syzDir,
			"generate", "execprog",
			"TARGETOS=" + runtime.GOOS,
			"TARGETARCH=" + runtime.GOARCH,
			fmt.Sprintf("-j%d", jobs),
		},
	})
	if err != nil {
		return "", fmt.Errorf("lazy-build host syz-execprog: %w", err)
	}
	for _, cand := range candidates {
		if isExecutableFile(cand) {
			return cand, nil
		}
	}
	return "", fmt.Errorf("lazy-build finished but syz-execprog is still missing under %q", filepath.Join(syzDir, "bin"))
}

func containsAny(slice []string, targets ...string) bool {
	for _, s := range slice {
		for _, t := range targets {
			if s == t {
				return true
			}
		}
	}
	return false
}
