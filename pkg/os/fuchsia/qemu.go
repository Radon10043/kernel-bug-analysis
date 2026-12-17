package fuchsia

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Radon10043/kia/pkg/image"
	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/qemu"
	"github.com/spf13/cobra"
)

// QEMUOpts holds all flags for `kia qemu fuchsia`.
type QEMUOpts struct {
	platform.CommonQEMUOpts
	SourceDir     string
	OutDir        string
	Kernel        string
	Initrd        string
	Disks         []string
	Arch          string
	GDB           bool
	GDBPort       int
	Freeze        bool
	Cmdline       []string
	RawCmdline    string
	NoHaltOnPanic bool
	Restrict      bool
}

func (t *Platform) newQEMUCommand(rt *platform.Runtime) *cobra.Command {
	ports := t.DefaultPorts()
	o := &QEMUOpts{}
	cmd := &cobra.Command{
		Use:   "fuchsia [flags] [-- EXTRA_QEMU_ARGS...]",
		Short: "Boot a Fuchsia (Zircon) kernel shim, SSH ZBI, and Fxfs/FVM disk image under QEMU",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			_, extra, err := splitPositionalAndExtra(cmd, args, 0)
			if err != nil {
				return err
			}
			return t.runQEMU(cmd, rt, o, extra)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"source":  "sourcedir",
		"board":   "arch",
		"zbi":     "initrd",
		"port":    "ssh-port",
		"cpu":     "smp",
		"scratch": "disk",
		"append":  "cmdline",
	}))

	platform.BindCommonQEMUFlags(fs, &o.CommonQEMUOpts, platform.CommonQEMUOpts{
		SSHPort:     ports.SSH,
		QMPPort:     ports.QMP,
		MonitorPort: ports.Monitor,
		MemMB:       2048,
		SMP:         2,
	})
	fs.StringVar(&o.SourceDir, "sourcedir", "", "Fuchsia source checkout root for auto-resolving out/<board> artifacts (alias: -source)")
	fs.StringVar(&o.OutDir, "outdir", "", "Fuchsia GN build output directory (default: out/<board>)")
	fs.StringVar(&o.Kernel, "kernel", "", "QEMU boot kernel shim (linux-x86-boot-shim.bin, qemu-boot-shim.bin, or multiboot.bin)")
	fs.StringVar(&o.Initrd, "initrd", "", "Fuchsia ZBI image (fuchsia-ssh.zbi or fuchsia.zbi; alias: -zbi)")
	fs.StringArrayVar(&o.Disks, "disk", nil, "extra raw/qcow2 virtio-blk disk image (repeatable; alias: -scratch)")
	fs.StringVar(&o.Arch, "arch", "x64", "target Fuchsia arch: x64/x86_64/amd64, arm64/aarch64, riscv64 (alias: -board)")
	fs.BoolVar(&o.GDB, "gdb", false, "enable QEMU GDB stub on TCP port 1234")
	fs.IntVar(&o.GDBPort, "gdb-port", 0, "enable QEMU GDB stub on custom TCP port, 0 to disable")
	fs.BoolVar(&o.Freeze, "freeze", false, "freeze CPU at startup waiting for GDB (-S)")
	fs.StringArrayVar(&o.Cmdline, "cmdline", nil, "extra Zircon kernel cmdline parameters (repeatable; alias: -append)")
	fs.StringVar(&o.RawCmdline, "raw-cmdline", "", "replace full default Zircon -append kernel command line")
	fs.BoolVar(&o.NoHaltOnPanic, "no-halt-on-panic", false, "pass kernel.halt-on-panic=false so Zircon exits QEMU on panic instead of dropping to panic shell")
	fs.BoolVar(&o.Restrict, "restrict", false, "enable SLiRP restrict=on (blocks guest outbound network)")
	return cmd
}

// DiskSpec holds a resolved extra disk image path and detected QEMU format.
type DiskSpec struct {
	Path   string
	Format string
}

// ResolvedQEMU holds fully resolved Fuchsia QEMU inputs prior to building CLI args.
type ResolvedQEMU struct {
	ArchInfo    ArchInfo
	QEMUBin     string
	KernelImage string
	InitrdPath  string
	RootImage   string
	RootFormat  string
	ExtraDisks  []DiskSpec
	EnableKVM   bool
	LogPath     string
}

// DefaultZirconCmdline returns the default Zircon kernel boot command line
// matching syzkaller/vm/qemu and Zircon test automation defaults.
func DefaultZirconCmdline(archInfo ArchInfo, haltOnPanic bool) []string {
	haltVal := "true"
	if !haltOnPanic {
		haltVal = "false"
	}
	return []string{
		archInfo.SerialOpt,
		"kernel.halt-on-panic=" + haltVal,
		"kernel.lockup-detector.critical-section-threshold-ms=300000",
		"kernel.lockup-detector.critical-section-fatal-threshold-ms=300000",
		"kernel.lockup-detector.heartbeat-age-threshold-ms=300000",
		"kernel.lockup-detector.heartbeat-age-fatal-threshold-ms=300000",
	}
}

// BuildQEMUArgs constructs exact QEMU command arguments for Fuchsia across x64,
// arm64, and riscv64.
func BuildQEMUArgs(o *QEMUOpts, res ResolvedQEMU, extraArgs []string) ([]string, error) {
	gdbPort := o.GDBPort
	if o.GDB && gdbPort == 0 {
		gdbPort = 1234
	}

	var cmdline string
	if o.RawCmdline != "" {
		cmdline = o.RawCmdline
	} else {
		parts := DefaultZirconCmdline(res.ArchInfo, !o.NoHaltOnPanic)
		parts = append(parts, o.Cmdline...)
		cmdline = strings.Join(parts, " ")
	}

	args := []string{
		"-m", fmt.Sprintf("%d", o.MemMB),
		"-smp", fmt.Sprintf("%d", o.SMP),
		"-display", "none",
		"-serial", "stdio",
		"-no-reboot",
	}

	if o.QMPPort != 0 {
		args = append(args,
			"-chardev", fmt.Sprintf("socket,id=QMP,server=on,wait=off,host=127.0.0.1,port=%d", o.QMPPort),
			"-mon", "chardev=QMP,mode=control",
		)
	}
	if o.MonitorPort != 0 {
		args = append(args,
			"-chardev", fmt.Sprintf("socket,id=HMP,server=on,wait=off,host=127.0.0.1,port=%d", o.MonitorPort),
			"-mon", "chardev=HMP,mode=readline",
		)
	}
	if gdbPort != 0 {
		args = append(args, "-gdb", fmt.Sprintf("tcp:127.0.0.1:%d", gdbPort))
	}
	if o.Freeze {
		args = append(args, "-S")
	}

	restrict := "off"
	if o.Restrict {
		restrict = "on"
	}
	netdev := "user,id=net0,restrict=" + restrict
	if o.SSHPort != 0 {
		netdev += fmt.Sprintf(",hostfwd=tcp:127.0.0.1:%d-:22", o.SSHPort)
	}

	switch res.ArchInfo.QEMU {
	case "x86_64":
		args = append(args, "-machine", "q35", "-device", "virtio-rng-pci")
		if res.EnableKVM {
			args = append(args, "-enable-kvm", "-cpu", "host,migratable=off")
		} else {
			args = append(args, "-cpu", "Haswell,+smap,-check,-fsgsbase")
		}
	case "aarch64":
		if res.EnableKVM {
			args = append(args, "-machine", "virt,gic-version=host", "-enable-kvm", "-cpu", "host")
		} else {
			args = append(args, "-machine", "virt,virtualization=on,gic-version=3", "-cpu", "cortex-a57")
		}
		args = append(args, "-device", "virtio-rng-pci")
	case "riscv64":
		args = append(args, "-machine", "virt", "-bios", "default", "-device", "virtio-rng-pci")
	default:
		return nil, proc.UsageError("unsupported Fuchsia QEMU architecture %q", res.ArchInfo.QEMU)
	}

	args = append(args,
		"-device", "virtio-net-pci,netdev=net0",
		"-netdev", netdev,
	)

	if res.RootImage != "" {
		rootFmt := res.RootFormat
		if rootFmt == "" {
			rootFmt = "raw"
		}
		args = append(args,
			"-device", "virtio-blk-pci,drive=hd0",
			"-drive", fmt.Sprintf("if=none,format=%s,id=hd0,file=%s", rootFmt, res.RootImage),
		)
	}
	for idx, d := range res.ExtraDisks {
		id := fmt.Sprintf("hd%d", idx+1)
		args = append(args,
			"-device", fmt.Sprintf("virtio-blk-pci,drive=%s", id),
			"-drive", fmt.Sprintf("if=none,format=%s,id=%s,file=%s", d.Format, id, d.Path),
		)
	}

	if !o.NoSnapshot && (res.RootImage != "" || len(res.ExtraDisks) > 0) {
		args = append(args, "-snapshot")
	}
	if res.InitrdPath != "" {
		args = append(args, "-initrd", res.InitrdPath)
	}
	args = append(args,
		"-kernel", res.KernelImage,
		"-append", cmdline,
	)
	args = append(args, extraArgs...)
	return args, nil
}

func (t *Platform) runQEMU(cmd *cobra.Command, rt *platform.Runtime, o *QEMUOpts, extra []string) error {
	if o.KVM && o.NoKVM {
		return proc.UsageError("-kvm and -no-kvm cannot both be specified")
	}
	if o.Timeout < 0 {
		return proc.UsageError("-timeout must be non-negative (got %d)", o.Timeout)
	}
	if o.MemMB <= 0 {
		return proc.UsageError("-mem must be positive (got %d)", o.MemMB)
	}
	if o.SMP <= 0 {
		return proc.UsageError("-smp must be positive (got %d)", o.SMP)
	}

	archInfo, err := NormalizeArch(o.Arch)
	if err != nil {
		return err
	}

	paths := t.DefaultPaths(rt.Workspace)
	srcDir := o.SourceDir
	if srcDir == "" {
		srcDir = paths.KernelDir
	}
	outDir := ResolveOutDir(srcDir, o.OutDir, archInfo.Board)

	kernelImg := o.Kernel
	if kernelImg == "" {
		kernelImg = ResolveBootKernel(outDir, archInfo.Board, true)
	}
	if !isRegularFile(kernelImg) {
		return proc.UsageError("Fuchsia boot kernel %q does not exist (hint: build with 'kia build fuchsia' or pass -kernel)", kernelImg)
	}
	kernelAbs, err := realPathAbs(kernelImg)
	if err != nil {
		return err
	}

	zbiPath := o.Initrd
	if zbiPath == "" {
		zbiPath = ResolveBootZBI(rt.Workspace, outDir, archInfo.Board)
	}
	if !isRegularFile(zbiPath) {
		return proc.UsageError("Fuchsia ZBI image %q does not exist (hint: stage with 'kia create-image fuchsia' or pass -initrd)", zbiPath)
	}
	zbiAbs, err := realPathAbs(zbiPath)
	if err != nil {
		return err
	}

	rootImg := o.Image
	if rootImg == "" {
		cand := ResolveDiskImage(rt.Workspace, outDir, archInfo.Board)
		if isRegularFile(cand) {
			rootImg = cand
		}
	}
	rootImgAbs := ""
	rootFmt := ""
	if rootImg != "" {
		if !isRegularFile(rootImg) {
			return proc.UsageError("Fuchsia disk image %q does not exist (hint: stage with 'kia create-image fuchsia' or pass -image)", rootImg)
		}
		rootImgAbs, err = realPathAbs(rootImg)
		if err != nil {
			return err
		}
		rootFmt, err = image.DetectFormat(rootImgAbs)
		if err != nil {
			return fmt.Errorf("detect disk format for %q: %w", rootImgAbs, err)
		}
	}

	var extraDisks []DiskSpec
	for _, d := range o.Disks {
		if !isRegularFile(d) {
			return proc.UsageError("extra disk image %q does not exist", d)
		}
		dAbs, err := realPathAbs(d)
		if err != nil {
			return err
		}
		dFmt, err := image.DetectFormat(dAbs)
		if err != nil {
			return fmt.Errorf("detect disk format for %q: %w", dAbs, err)
		}
		extraDisks = append(extraDisks, DiskSpec{Path: dAbs, Format: dFmt})
	}

	qemuBin := o.QEMUBin
	if qemuBin == "" {
		want := "qemu-system-" + archInfo.QEMU
		if resolved := ResolvePrebuiltTool(srcDir, outDir, want); resolved != "" {
			qemuBin = resolved
		} else if rt.DryRun {
			qemuBin = want
		} else {
			return proc.UsageError("QEMU binary %q not found in Fuchsia prebuilts or PATH", want)
		}
	} else if !rt.DryRun {
		if _, err := os.Stat(qemuBin); err != nil {
			if resolved := ResolvePrebuiltTool(srcDir, outDir, qemuBin); resolved != "" {
				qemuBin = resolved
			} else {
				return proc.UsageError("QEMU binary %q not found", qemuBin)
			}
		}
	}

	enableKVM := qemu.KVMAvailable(archInfo.QEMU)
	if o.KVM {
		enableKVM = true
	} else if o.NoKVM {
		enableKVM = false
	}

	logPath := o.LogFile
	if logPath == "" {
		logPath = filepath.Join(paths.ReproDir, "kernel.log")
	}

	args, err := BuildQEMUArgs(o, ResolvedQEMU{
		ArchInfo:    archInfo,
		QEMUBin:     qemuBin,
		KernelImage: kernelAbs,
		InitrdPath:  zbiAbs,
		RootImage:   rootImgAbs,
		RootFormat:  rootFmt,
		ExtraDisks:  extraDisks,
		EnableKVM:   enableKVM,
		LogPath:     logPath,
	}, extra)
	if err != nil {
		return err
	}

	err = rt.Runner.Run(cmd.Context(), proc.CmdSpec{
		Name:      qemuBin,
		Args:      args,
		LogFile:   logPath,
		AppendLog: o.AppendLog,
		Timeout:   time.Duration(o.Timeout) * time.Second,
	})
	if err != nil && o.Timeout > 0 && (proc.ExitCode(err) == proc.ExitTimeout || errors.Is(err, context.DeadlineExceeded)) {
		fmt.Fprintf(rt.Stderr, "[qemu] timeout (%ds) reached\n", o.Timeout)
	}
	return err
}
