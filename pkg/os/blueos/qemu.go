package blueos

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/spf13/cobra"
)

// QEMUOpts holds all flags for `kia qemu blueos`.
type QEMUOpts struct {
	Kernel      string
	Image       string
	NoDisk      bool
	NoSnapshot  bool
	Arch        string
	Board       string
	QEMUBin     string
	SMP         int
	Mem         int
	Append      string
	Semihosting bool
	Net         bool
	NoNet       bool
	RPCDualNIC  bool
	GuestFwd    []string
	HostFwd     []string
	GDB         bool
	GDBPort     int
	LogFile     string
	AppendLog   bool
	TimeoutSec  int
}

func (t *Platform) newQEMUCommand(rt *platform.Runtime) *cobra.Command {
	o := &QEMUOpts{}
	cmd := &cobra.Command{
		Use:   "blueos [flags]",
		Short: "Cold-boot a compiled BlueOS kernel ELF under QEMU",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return t.runQEMU(cmd.Context(), rt, o)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"kernel-dir": "kernel",
		"disk":       "image",
		"cpu":        "smp",
	}))
	fs.StringVar(&o.Kernel, "kernel", "", "BlueOS kernel ELF or build directory containing kernel.all (alias: -kernel-dir)")
	fs.StringVar(&o.Image, "image", "", "optional FAT16 VirtIO block image blueos.img (alias: -disk)")
	fs.BoolVar(&o.NoDisk, "no-disk", false, "do not attach a VirtIO block device")
	fs.BoolVar(&o.NoSnapshot, "no-snapshot", false, "write block changes back to disk instead of snapshot=on")
	fs.StringVar(&o.Arch, "arch", "riscv64", "target architecture: riscv64, aarch64/arm64, riscv32, or arm")
	fs.StringVar(&o.Board, "board", "", "BlueOS board override (e.g. qemu_riscv64, qemu_virt64_aarch64, qemu_riscv32, qemu_mps2_an385, qemu_mps3_an547)")
	fs.StringVar(&o.QEMUBin, "qemu-bin", "", "QEMU system binary override (default: qemu-system-<arch>)")
	fs.IntVar(&o.SMP, "smp", 1, "vCPU count (alias: -cpu)")
	fs.IntVar(&o.Mem, "mem", 256, "guest RAM in MiB")
	fs.StringVar(&o.Append, "append", "", "kernel command line arguments (-append)")
	fs.BoolVar(&o.Semihosting, "semihosting", false, "enable -accel tcg -semihosting-config enable=on")
	fs.BoolVar(&o.Net, "net", false, "attach a user-mode VirtIO network device")
	fs.BoolVar(&o.NoNet, "no-net", false, "disable VirtIO network devices")
	fs.BoolVar(&o.RPCDualNIC, "rpc-dual-nic", false, "attach dedicated RPC NIC (52:54:00:12:34:fe) and isolated fuzzing NIC (52:54:00:12:34:01)")
	fs.StringArrayVar(&o.GuestFwd, "guestfwd", nil, "add user-net guestfwd rule (repeatable)")
	fs.StringArrayVar(&o.HostFwd, "port", nil, "forward host TCP port to guest port as HOST_PORT[:GUEST_PORT] (repeatable)")
	fs.BoolVar(&o.GDB, "gdb", false, "enable QEMU GDB stub and pause at startup (-gdb tcp::<port> -S)")
	fs.IntVar(&o.GDBPort, "gdb-port", 1234, "TCP port for -gdb stub")
	fs.StringVar(&o.LogFile, "log", "", "serial console log file (default: <repro>/kernel.log)")
	fs.BoolVar(&o.AppendLog, "append-log", false, "append serial console output to log file")
	fs.IntVar(&o.TimeoutSec, "timeout", 0, "bound QEMU execution in seconds, 0 to disable")
	return cmd
}

// BuildQEMUArgs constructs the QEMU argv slice for a BlueOS board and ELF.
func BuildQEMUArgs(board, kernelImg, diskImg string, o *QEMUOpts) (qemuBin string, args []string, err error) {
	if o.SMP <= 0 {
		return "", nil, proc.UsageError("-smp must be positive (got %d)", o.SMP)
	}
	if o.Mem <= 0 {
		return "", nil, proc.UsageError("-mem must be positive (got %d)", o.Mem)
	}

	switch board {
	case "qemu_riscv64":
		qemuBin = "qemu-system-riscv64"
		args = []string{
			"-machine", "virt",
			"-bios", "none",
			"-global", "virtio-mmio.force-legacy=false",
			"-m", strconv.Itoa(o.Mem),
			"-smp", strconv.Itoa(o.SMP),
		}
	case "qemu_virt64_aarch64":
		qemuBin = "qemu-system-aarch64"
		args = []string{
			"-machine", "virt,virtualization=on,gic-version=3",
			"-cpu", "cortex-a53",
			"-global", "virtio-mmio.force-legacy=false",
			"-m", strconv.Itoa(o.Mem),
			"-smp", strconv.Itoa(o.SMP),
		}
	case "qemu_riscv32":
		qemuBin = "qemu-system-riscv32"
		args = []string{
			"-machine", "virt",
			"-bios", "none",
			"-m", strconv.Itoa(o.Mem),
			"-smp", strconv.Itoa(o.SMP),
		}
	case "qemu_mps2_an385":
		qemuBin = "qemu-system-arm"
		args = []string{"-machine", "mps2-an385"}
	case "qemu_mps3_an547":
		qemuBin = "qemu-system-arm"
		args = []string{"-machine", "mps3-an547"}
	default:
		return "", nil, proc.UsageError("unsupported BlueOS QEMU board %q (expected qemu_riscv64, qemu_virt64_aarch64, qemu_riscv32, qemu_mps2_an385, or qemu_mps3_an547)", board)
	}

	if o.QEMUBin != "" {
		qemuBin = o.QEMUBin
	}

	args = append(args,
		"-nographic",
		"-serial", "stdio",
		"-monitor", "none",
		"-display", "none",
		"-kernel", kernelImg,
	)

	if o.Semihosting {
		args = append(args, "-accel", "tcg", "-semihosting-config", "enable=on")
	}

	if !o.NoDisk && diskImg != "" {
		driveOpts := fmt.Sprintf("file=%s,format=raw,id=hd,if=none", diskImg)
		if !o.NoSnapshot {
			driveOpts += ",snapshot=on"
		}
		args = append(args, "-drive", driveOpts, "-device", "virtio-blk-device,drive=hd")
	}

	enableNet := !o.NoNet && (o.Net || o.RPCDualNIC || len(o.GuestFwd) > 0 || len(o.HostFwd) > 0)
	if enableNet {
		netdev := "user,id=net0"
		if o.RPCDualNIC || (len(o.HostFwd) == 0 && len(o.GuestFwd) == 0) {
			netdev += ",restrict=on"
		}
		for _, spec := range o.HostFwd {
			hport, gport := spec, "23"
			if idx := strings.IndexByte(spec, ':'); idx >= 0 {
				hport, gport = spec[:idx], spec[idx+1:]
			}
			if _, err1 := strconv.Atoi(hport); err1 != nil {
				return "", nil, proc.UsageError("invalid -port %q (expected HOST_PORT or HOST_PORT:GUEST_PORT)", spec)
			}
			if _, err2 := strconv.Atoi(gport); err2 != nil {
				return "", nil, proc.UsageError("invalid -port %q (expected HOST_PORT or HOST_PORT:GUEST_PORT)", spec)
			}
			netdev += fmt.Sprintf(",hostfwd=tcp:127.0.0.1:%s-:%s", hport, gport)
		}
		for _, gf := range o.GuestFwd {
			netdev += ",guestfwd=" + gf
		}
		if o.RPCDualNIC {
			args = append(args,
				"-netdev", netdev,
				"-device", "virtio-net-device,netdev=net0,mac=52:54:00:12:34:fe",
				"-netdev", "user,id=net1,restrict=on",
				"-device", "virtio-net-device,netdev=net1,mac=52:54:00:12:34:01",
			)
		} else {
			args = append(args, "-netdev", netdev, "-device", "virtio-net-device,netdev=net0")
		}
	}

	if o.Append != "" {
		args = append(args, "-append", o.Append)
	}
	if o.GDB {
		gdbPort := o.GDBPort
		if gdbPort <= 0 {
			gdbPort = 1234
		}
		args = append(args, "-gdb", fmt.Sprintf("tcp::%d", gdbPort), "-S")
	}

	return qemuBin, args, nil
}

func (t *Platform) runQEMU(ctx context.Context, rt *platform.Runtime, o *QEMUOpts) error {
	if o.TimeoutSec < 0 {
		return proc.UsageError("-timeout must be non-negative (got %d)", o.TimeoutSec)
	}

	board := o.Board
	if board == "" {
		ai, err := NormalizeArch(o.Arch)
		if err != nil {
			return err
		}
		board = ai.DefaultBoard
	}

	paths := t.DefaultPaths(rt.Workspace)
	kernelArg := o.Kernel
	if kernelArg == "" {
		kernelArg = paths.KernelDir
	}
	kernelImg, err := resolveBlueOSKernelELF(kernelArg)
	if err != nil {
		return err
	}

	diskImg := ""
	if !o.NoDisk {
		if o.Image != "" {
			resolved, err := resolveBlueOSDiskImage(o.Image)
			if err != nil {
				return err
			}
			diskImg = resolved
		} else if isRegularFile(paths.ImagePath) {
			diskImg, _ = realPathAbs(paths.ImagePath)
		}
	}

	qemuBin, qemuArgs, err := BuildQEMUArgs(board, kernelImg, diskImg, o)
	if err != nil {
		return err
	}
	if !rt.DryRun {
		if _, err := exec.LookPath(qemuBin); err != nil {
			return proc.UsageError("QEMU binary not found: %q", qemuBin)
		}
	}

	logPath := o.LogFile
	if logPath == "" {
		logPath = filepath.Join(paths.ReproDir, "kernel.log")
	}

	err = rt.Runner.Run(ctx, proc.CmdSpec{
		Name:      qemuBin,
		Args:      qemuArgs,
		LogFile:   logPath,
		AppendLog: o.AppendLog,
		Timeout:   time.Duration(o.TimeoutSec) * time.Second,
	})
	if err != nil && o.TimeoutSec > 0 && (proc.ExitCode(err) == proc.ExitTimeout || errors.Is(err, context.DeadlineExceeded)) {
		fmt.Fprintf(rt.Stderr, "[qemu] timeout (%ds) reached\n", o.TimeoutSec)
	}
	return err
}

func resolveBlueOSKernelELF(kernelArg string) (string, error) {
	if isRegularFile(kernelArg) {
		return realPathAbs(kernelArg)
	}
	if isDir(kernelArg) {
		dirAbs, err := realPathAbs(kernelArg)
		if err != nil {
			return "", err
		}
		cand := filepath.Join(dirAbs, "kernel.all")
		if isRegularFile(cand) {
			return cand, nil
		}
		return "", proc.UsageError("BlueOS kernel ELF not found at %q (build with 'kia build blueos' or pass -kernel <elf>)", cand)
	}
	return "", proc.UsageError("BlueOS kernel path not found: %q", kernelArg)
}

func resolveBlueOSDiskImage(imageArg string) (string, error) {
	if isRegularFile(imageArg) {
		return realPathAbs(imageArg)
	}
	if isDir(imageArg) {
		cand := filepath.Join(imageArg, "blueos.img")
		if isRegularFile(cand) {
			return realPathAbs(cand)
		}
		return "", proc.UsageError("blueos.img not found in %q (create it with 'kia create-image blueos')", imageArg)
	}
	return "", proc.UsageError("BlueOS disk image not found: %q", imageArg)
}
