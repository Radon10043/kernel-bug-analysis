package linux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Radon10043/kia/pkg/image"
	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/qemu"
	"github.com/Radon10043/kia/pkg/workspace"
	"github.com/spf13/cobra"
)

// QEMUOpts holds all flags for `kia qemu linux`.
type QEMUOpts struct {
	platform.CommonQEMUOpts
	Kernel     string
	Disks      []string
	Initrd     string
	Arch       string
	GDB        bool
	GDBPort    int
	Freeze     bool
	KASLR      bool
	Cmdline    []string
	RawCmdline string
	NoRestrict bool
}

func (t *Platform) newQEMUCommand(rt *platform.Runtime) *cobra.Command {
	ports := t.DefaultPorts()
	o := &QEMUOpts{}
	cmd := &cobra.Command{
		Use:   "linux [flags] [-- EXTRA_QEMU_ARGS...]",
		Short: "Boot a Linux kernel and rootfs disk image under QEMU",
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
	fs.StringVar(&o.Kernel, "kernel", "", "kernel image file or build directory (resolves bzImage/Image/zImage)")
	fs.StringArrayVar(&o.Disks, "disk", nil, "extra raw/qcow2 disk image (repeatable; alias: -scratch)")
	fs.StringVar(&o.Initrd, "initrd", "", "optional initramfs image")
	fs.StringVar(&o.Arch, "arch", workspace.HostArch(), "target arch: x86_64, arm64, riscv64, arm")
	fs.BoolVar(&o.GDB, "gdb", false, "enable GDB stub on port 1234 (adds nokaslr unless -kaslr)")
	fs.IntVar(&o.GDBPort, "gdb-port", 0, "enable GDB stub on TCP port, 0 to disable")
	fs.BoolVar(&o.Freeze, "freeze", false, "freeze CPU at startup waiting for GDB (-S)")
	fs.BoolVar(&o.KASLR, "kaslr", false, "keep KASLR enabled even when GDB stub is active")
	fs.StringArrayVar(&o.Cmdline, "cmdline", nil, "extra kernel cmdline parameters (repeatable; alias: -append)")
	fs.StringVar(&o.RawCmdline, "raw-cmdline", "", "replace full default -append kernel command line")
	fs.BoolVar(&o.NoRestrict, "no-restrict", false, "disable user-net restrict=on (allow guest outbound network)")

	return cmd
}

// DiskSpec holds a resolved extra disk image path and detected QEMU format.
type DiskSpec struct {
	Path   string
	Format string
}

// ResolvedQEMU holds fully resolved Linux QEMU inputs prior to building CLI args.
type ResolvedQEMU struct {
	ArchInfo    workspace.ArchInfo
	QEMUBin     string
	KernelImage string
	RootImage   string
	RootFormat  string
	ExtraDisks  []DiskSpec
	InitrdPath  string
	EnableKVM   bool
	LogPath     string
}

// BuildQEMUArgs constructs exact QEMU command arguments for Linux across all
// four supported architectures (x86_64, aarch64, riscv64, arm).
func BuildQEMUArgs(o *QEMUOpts, res ResolvedQEMU, extraArgs []string) ([]string, error) {
	gdbPort := o.GDBPort
	if o.GDB && gdbPort == 0 {
		gdbPort = 1234
	}

	var cmdline string
	if o.RawCmdline != "" {
		cmdline = o.RawCmdline
	} else {
		parts := []string{
			"root=" + res.ArchInfo.RootDev,
			"console=" + res.ArchInfo.Console,
			"ftrace_dump_on_oops",
		}
		if gdbPort != 0 && !o.KASLR {
			parts = append(parts, "nokaslr")
		}
		parts = append(parts, o.Cmdline...)
		cmdline = strings.Join(parts, " ")
	}

	smpSpec := fmt.Sprintf("%d", o.SMP)
	if res.ArchInfo.QEMU == "x86_64" && o.SMP == 2 {
		smpSpec = "2,sockets=2,cores=1,threads=1"
	}

	args := []string{
		"-m", fmt.Sprintf("%d", o.MemMB),
		"-smp", smpSpec,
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

	netdev := "user,id=net0"
	if !o.NoRestrict {
		netdev += ",restrict=on"
	}
	if o.SSHPort != 0 {
		netdev += fmt.Sprintf(",hostfwd=tcp:127.0.0.1:%d-:22", o.SSHPort)
	}

	switch res.ArchInfo.QEMU {
	case "x86_64":
		args = append(args, "-device", "virtio-rng-pci")
		if res.EnableKVM {
			args = append(args, "-enable-kvm", "-cpu", "host,migratable=off")
		} else {
			args = append(args, "-cpu", "qemu64,+smep,+smap")
		}
		args = append(args,
			"-device", "e1000,netdev=net0",
			"-netdev", netdev,
			"-drive", fmt.Sprintf("file=%s,format=%s,index=0,media=disk", res.RootImage, res.RootFormat),
		)
		for idx, d := range res.ExtraDisks {
			args = append(args,
				"-drive", fmt.Sprintf("file=%s,format=%s,index=%d,media=disk", d.Path, d.Format, idx+1),
			)
		}
	case "aarch64":
		if res.EnableKVM {
			args = append(args, "-machine", "virt,gic-version=host", "-enable-kvm", "-cpu", "host")
		} else {
			args = append(args, "-machine", "virt,virtualization=on,gic-version=3", "-cpu", "cortex-a57")
		}
		args = append(args,
			"-device", "virtio-rng-pci",
			"-device", "virtio-net-pci,netdev=net0",
			"-netdev", netdev,
			"-drive", fmt.Sprintf("file=%s,format=%s,if=none,id=hd0", res.RootImage, res.RootFormat),
			"-device", "virtio-blk-pci,drive=hd0",
		)
		for idx, d := range res.ExtraDisks {
			id := fmt.Sprintf("hd%d", idx+1)
			args = append(args,
				"-drive", fmt.Sprintf("file=%s,format=%s,if=none,id=%s", d.Path, d.Format, id),
				"-device", fmt.Sprintf("virtio-blk-pci,drive=%s", id),
			)
		}
	case "riscv64":
		args = append(args,
			"-machine", "virt",
			"-bios", "default",
			"-device", "virtio-rng-pci",
			"-device", "virtio-net-pci,netdev=net0",
			"-netdev", netdev,
			"-drive", fmt.Sprintf("file=%s,format=%s,if=none,id=hd0", res.RootImage, res.RootFormat),
			"-device", "virtio-blk-pci,drive=hd0",
		)
		for idx, d := range res.ExtraDisks {
			id := fmt.Sprintf("hd%d", idx+1)
			args = append(args,
				"-drive", fmt.Sprintf("file=%s,format=%s,if=none,id=%s", d.Path, d.Format, id),
				"-device", fmt.Sprintf("virtio-blk-pci,drive=%s", id),
			)
		}
	case "arm":
		args = append(args,
			"-machine", "virt",
			"-cpu", "cortex-a15",
			"-device", "virtio-rng-pci",
			"-device", "virtio-net-pci,netdev=net0",
			"-netdev", netdev,
			"-drive", fmt.Sprintf("file=%s,format=%s,if=none,id=hd0", res.RootImage, res.RootFormat),
			"-device", "virtio-blk-pci,drive=hd0",
		)
		for idx, d := range res.ExtraDisks {
			id := fmt.Sprintf("hd%d", idx+1)
			args = append(args,
				"-drive", fmt.Sprintf("file=%s,format=%s,if=none,id=%s", d.Path, d.Format, id),
				"-device", fmt.Sprintf("virtio-blk-pci,drive=%s", id),
			)
		}
	default:
		return nil, proc.UsageError("unsupported Linux QEMU architecture %q (expected x86_64, arm64, riscv64, or arm)", res.ArchInfo.QEMU)
	}

	if !o.NoSnapshot {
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

	archInfo, err := workspace.ResolveLinuxArch(o.Arch)
	if err != nil {
		return proc.UsageError("%v", err)
	}
	switch archInfo.QEMU {
	case "x86_64", "aarch64", "riscv64", "arm":
	default:
		return proc.UsageError("unsupported Linux QEMU architecture %q (expected x86_64, arm64, riscv64, or arm)", o.Arch)
	}

	paths := t.DefaultPaths(rt.Workspace)
	kernelArg := o.Kernel
	if kernelArg == "" {
		kernelArg = paths.KernelDir
	}
	kernelImg, err := resolveKernelImage(kernelArg, archInfo)
	if err != nil {
		return err
	}

	rootImg := o.Image
	if rootImg == "" {
		rootImg = paths.ImagePath
	}
	if st, err := os.Stat(rootImg); err != nil || st.IsDir() {
		return proc.UsageError("disk image %q does not exist (hint: create one with 'kia create-image linux' or pass -image)", rootImg)
	}
	rootImgAbs, err := realPathAbs(rootImg)
	if err != nil {
		return err
	}
	rootFmt, err := image.DetectFormat(rootImgAbs)
	if err != nil {
		return fmt.Errorf("detect root disk format for %q: %w", rootImgAbs, err)
	}

	var extraDisks []DiskSpec
	for _, d := range o.Disks {
		if st, err := os.Stat(d); err != nil || st.IsDir() {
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

	initrdAbs := ""
	if o.Initrd != "" {
		if st, err := os.Stat(o.Initrd); err != nil || st.IsDir() {
			return proc.UsageError("initrd %q does not exist", o.Initrd)
		}
		initrdAbs, err = realPathAbs(o.Initrd)
		if err != nil {
			return err
		}
	}

	qemuBin := o.QEMUBin
	if qemuBin == "" {
		qemuBin = "qemu-system-" + archInfo.QEMU
	}
	if !rt.DryRun {
		if _, err := exec.LookPath(qemuBin); err != nil {
			return proc.UsageError("QEMU binary %q not found in PATH", qemuBin)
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
		KernelImage: kernelImg,
		RootImage:   rootImgAbs,
		RootFormat:  rootFmt,
		ExtraDisks:  extraDisks,
		InitrdPath:  initrdAbs,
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

func resolveKernelImage(kernelArg string, archInfo workspace.ArchInfo) (string, error) {
	st, err := os.Stat(kernelArg)
	if err != nil {
		return "", proc.UsageError("kernel path %q does not exist (hint: build with 'kia build linux')", kernelArg)
	}
	var candidate string
	if st.IsDir() {
		candidate = filepath.Join(kernelArg, archInfo.KernelRelPath)
	} else {
		candidate = kernelArg
	}
	cst, err := os.Stat(candidate)
	if err != nil || cst.IsDir() {
		return "", proc.UsageError("kernel image %q does not exist (hint: build with 'kia build linux')", candidate)
	}
	return realPathAbs(candidate)
}

func realPathAbs(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real, nil
	}
	return abs, nil
}
