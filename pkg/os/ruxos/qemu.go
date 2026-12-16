package ruxos

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/spf13/cobra"
)

// QEMUOpts holds all flags for `kia qemu ruxos`.
type QEMUOpts struct {
	KernelDir     string
	Rootfs        string
	ImageDir      string
	InPlaceRootfs bool
	Disk          string
	NoDisk        bool
	NoSnapshot    bool
	Stage         []string
	Arch          string
	QEMUBin       string
	Bios          string
	SMP           int
	Mem           int
	Accel         string
	KVM           bool
	NoKVM         bool
	LogFile       string
	AppendLog     bool
	TimeoutSec    int
	Net           bool
	NoNet         bool
	GuestFwd      []string
	HostFwd       []string
}

func (t *Platform) newQEMUCommand(rt *platform.Runtime) *cobra.Command {
	o := &QEMUOpts{}
	cmd := &cobra.Command{
		Use:   "ruxos [flags] [--] [GUEST_ELF [GUEST_ARGS...]]",
		Short: "Boot RuxOS in QEMU with an isolated temporary 9p rootfs copy",
		RunE: func(cmd *cobra.Command, args []string) error {
			return t.runQEMU(cmd.Context(), rt, o, args)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"kernel-dir": "kernel",
		"scratch":    "disk",
		"cpu":        "smp",
	}))
	fs.StringVar(&o.KernelDir, "kernel", "", "RuxOS build directory or kernel image path (alias: -kernel-dir)")
	fs.StringVar(&o.Rootfs, "rootfs", "", "RuxOS 9p rootfs directory (default: <image-dir>/rootfs)")
	fs.StringVar(&o.ImageDir, "image-dir", "", "RuxOS image directory containing rootfs/ and scratch.img")
	fs.BoolVar(&o.InPlaceRootfs, "in-place-rootfs", false, "use -rootfs directly instead of copying to a temporary dir")
	fs.StringVar(&o.Disk, "disk", "", "VirtIO block image (alias: -scratch)")
	fs.BoolVar(&o.NoDisk, "no-disk", false, "do not attach a VirtIO block device")
	fs.BoolVar(&o.NoSnapshot, "no-snapshot", false, "write block changes back to disk instead of snapshot=on")
	fs.StringArrayVar(&o.Stage, "stage", nil, "stage host file/dir into rootfs as SRC[:DST] (repeatable)")
	fs.StringVar(&o.Arch, "arch", "x86_64", "target architecture: x86_64, riscv64, or aarch64")
	fs.StringVar(&o.QEMUBin, "qemu-bin", "", "QEMU system binary override (default: qemu-system-<arch>)")
	fs.StringVar(&o.Bios, "bios", "", "OpenSBI firmware image for riscv64 (default: <kernel-dir>/opensbi.bin)")
	fs.IntVar(&o.SMP, "smp", 2, "vCPU count (alias: -cpu)")
	fs.IntVar(&o.Mem, "mem", 2048, "guest RAM in MiB")
	fs.StringVar(&o.Accel, "accel", "tcg", "QEMU accelerator: tcg or kvm")
	fs.BoolVar(&o.KVM, "kvm", false, "alias for -accel kvm")
	fs.BoolVar(&o.NoKVM, "no-kvm", false, "alias for -accel tcg")
	fs.StringVar(&o.LogFile, "log", "", "serial console log file (default: <repro>/kernel.log)")
	fs.BoolVar(&o.AppendLog, "append-log", false, "append serial console output to log file")
	fs.IntVar(&o.TimeoutSec, "timeout", 0, "bound QEMU execution in seconds, 0 to disable")
	fs.BoolVar(&o.Net, "net", true, "attach user-mode VirtIO network device")
	fs.BoolVar(&o.NoNet, "no-net", false, "do not attach a VirtIO network device")
	fs.StringArrayVar(&o.GuestFwd, "guestfwd", nil, "add user-net guestfwd rule (repeatable)")
	fs.StringArrayVar(&o.HostFwd, "port", nil, "forward host TCP port to guest port as HOST_PORT[:GUEST_PORT] (repeatable)")
	return cmd
}

// BuildQEMUArgs constructs the exact QEMU argv slice for RuxOS across x86_64, riscv64, and aarch64.
func BuildQEMUArgs(ruxArch, accel, kernelImg, biosPath, activeRootfs, diskImg string, o *QEMUOpts, guestCmd []string) ([]string, error) {
	virtio9p := "virtio-9p-device"
	virtioBlk := "virtio-blk-device"
	virtioNet := "virtio-net-device"
	if ruxArch == "x86_64" {
		virtio9p = "virtio-9p-pci"
		virtioBlk = "virtio-blk-pci"
		virtioNet = "virtio-net-pci"
	}

	args := []string{
		"-m", strconv.Itoa(o.Mem),
		"-smp", strconv.Itoa(o.SMP),
		"-display", "none",
		"-monitor", "none",
		"-serial", "stdio",
	}

	switch ruxArch {
	case "x86_64":
		args = append(args, "-machine", "q35", "-accel", accel, "-kernel", kernelImg)
		if accel == "kvm" {
			args = append(args, "-cpu", "host")
		}
	case "riscv64":
		args = append(args, "-machine", "virt", "-accel", accel, "-bios", biosPath,
			"-global", "virtio-mmio.force-legacy=false", "-kernel", kernelImg)
	case "aarch64":
		args = append(args, "-machine", "virt,gic-version=2", "-accel", accel,
			"-cpu", "cortex-a72", "-global", "virtio-mmio.force-legacy=false", "-kernel", kernelImg)
	}

	args = append(args,
		"-fsdev", fmt.Sprintf("local,id=root,path=%s,security_model=none", activeRootfs),
		"-device", fmt.Sprintf("%s,fsdev=root,mount_tag=rootfs", virtio9p),
	)

	if !o.NoDisk && diskImg != "" {
		driveOpts := fmt.Sprintf("file=%s,format=raw,if=none,id=blk0", diskImg)
		if !o.NoSnapshot {
			driveOpts += ",snapshot=on"
		}
		args = append(args, "-drive", driveOpts, "-device", fmt.Sprintf("%s,drive=blk0", virtioBlk))
	}

	enableNet := (o.Net && !o.NoNet) || len(o.GuestFwd) > 0 || len(o.HostFwd) > 0
	if enableNet {
		netdev := "user,id=net0"
		if len(o.HostFwd) == 0 && len(o.GuestFwd) == 0 {
			netdev += ",restrict=on"
		}
		for _, spec := range o.HostFwd {
			hport, gport := spec, "8080"
			if idx := strings.IndexByte(spec, ':'); idx >= 0 {
				hport, gport = spec[:idx], spec[idx+1:]
			}
			if _, err1 := strconv.Atoi(hport); err1 != nil {
				return nil, proc.UsageError("invalid -port %q (expected HOST_PORT or HOST_PORT:GUEST_PORT)", spec)
			}
			if _, err2 := strconv.Atoi(gport); err2 != nil {
				return nil, proc.UsageError("invalid -port %q (expected HOST_PORT or HOST_PORT:GUEST_PORT)", spec)
			}
			netdev += fmt.Sprintf(",hostfwd=tcp:127.0.0.1:%s-:%s", hport, gport)
		}
		for _, gf := range o.GuestFwd {
			netdev += ",guestfwd=" + gf
		}
		args = append(args, "-netdev", netdev, "-device", fmt.Sprintf("%s,netdev=net0", virtioNet))
	}

	args = append(args, "-append", ";"+strings.Join(guestCmd, ",")+";")
	return args, nil
}

func (t *Platform) runQEMU(ctx context.Context, rt *platform.Runtime, o *QEMUOpts, guestCmd []string) error {
	if o.KVM && o.NoKVM {
		return proc.UsageError("-kvm and -no-kvm cannot both be specified")
	}
	if o.SMP <= 0 {
		return proc.UsageError("-smp must be positive (got %d)", o.SMP)
	}
	if o.Mem <= 0 {
		return proc.UsageError("-mem must be positive (got %d)", o.Mem)
	}
	if o.TimeoutSec < 0 {
		return proc.UsageError("-timeout must be non-negative (got %d)", o.TimeoutSec)
	}

	ruxArch, _, err := NormalizeArch(o.Arch)
	if err != nil {
		return err
	}

	accel := o.Accel
	if o.KVM {
		accel = "kvm"
	} else if o.NoKVM {
		accel = "tcg"
	}
	if accel != "tcg" && accel != "kvm" {
		return proc.UsageError("-accel must be 'tcg' or 'kvm' (got %q)", accel)
	}

	paths := t.DefaultPaths(rt.Workspace)
	kernelArg := o.KernelDir
	if kernelArg == "" {
		kernelArg = paths.KernelDir
	}
	var kernelDir, kernelImg string
	if isRegularFile(kernelArg) {
		kernelImg, _ = realPathAbs(kernelArg)
		kernelDir = filepath.Dir(kernelImg)
	} else if isDir(kernelArg) {
		kernelDir, _ = realPathAbs(kernelArg)
		if ruxArch == "x86_64" {
			kernelImg = filepath.Join(kernelDir, "kernel.elf")
		} else {
			kernelImg = filepath.Join(kernelDir, "kernel.bin")
		}
	} else {
		return proc.UsageError("kernel path not found: %q", kernelArg)
	}
	if !isRegularFile(kernelImg) {
		return proc.UsageError("RuxOS kernel image not found: %q", kernelImg)
	}

	biosPath := o.Bios
	if ruxArch == "riscv64" {
		if biosPath == "" {
			biosPath = filepath.Join(kernelDir, "opensbi.bin")
		}
		if !isRegularFile(biosPath) {
			return proc.UsageError("riscv64 OpenSBI firmware not found: %q", biosPath)
		}
		biosPath, _ = realPathAbs(biosPath)
	}

	imageDir := o.ImageDir
	if imageDir == "" {
		imageDir = paths.ImagePath
	}
	rootfs := o.Rootfs
	if rootfs == "" {
		rootfs = filepath.Join(imageDir, "rootfs")
	} else if isDir(filepath.Join(rootfs, "rootfs")) && !isDir(filepath.Join(rootfs, "lib")) {
		imageDir = rootfs
		rootfs = filepath.Join(rootfs, "rootfs")
	} else {
		absR, _ := filepath.Abs(rootfs)
		imageDir = filepath.Dir(absR)
	}
	if !isDir(rootfs) {
		return proc.UsageError("RuxOS rootfs directory not found: %q (create it with 'kia create-image ruxos')", rootfs)
	}
	rootfsAbs, _ := realPathAbs(rootfs)

	diskImg := o.Disk
	if !o.NoDisk {
		if diskImg != "" {
			if !isRegularFile(diskImg) {
				return proc.UsageError("disk image not found: %q", diskImg)
			}
			diskImg, _ = realPathAbs(diskImg)
		} else if isRegularFile(filepath.Join(imageDir, "scratch.img")) {
			diskImg, _ = realPathAbs(filepath.Join(imageDir, "scratch.img"))
		} else if isRegularFile(filepath.Join(paths.ImagePath, "scratch.img")) {
			diskImg, _ = realPathAbs(filepath.Join(paths.ImagePath, "scratch.img"))
		}
	}

	qemuBin := o.QEMUBin
	if qemuBin == "" {
		qemuBin = "qemu-system-" + ruxArch
	}
	if !rt.DryRun {
		if _, err := exec.LookPath(qemuBin); err != nil {
			return proc.UsageError("QEMU binary not found: %q", qemuBin)
		}
	}

	stagedRepro := false
	for _, spec := range o.Stage {
		src, dst := splitStageSpec(spec)
		if !rt.DryRun {
			if _, err := os.Stat(src); err != nil {
				return proc.UsageError("-stage source path does not exist: %q", src)
			}
		}
		if dst == "" || !strings.HasPrefix(dst, "/") {
			return proc.UsageError("-stage destination must be an absolute guest path (got %q)", dst)
		}
		if strings.Contains(dst, "/..") {
			return proc.UsageError("-stage destination must not contain '..': %q", dst)
		}
		if dst == "/bin/repro" {
			stagedRepro = true
		}
	}

	cmdArgs := append([]string{}, guestCmd...)
	if len(cmdArgs) == 0 {
		if stagedRepro || isExecutableFile(filepath.Join(rootfsAbs, "bin", "repro")) {
			cmdArgs = []string{"/bin/repro"}
		} else {
			return proc.UsageError("guest ELF path is required (or stage /bin/repro via -stage)")
		}
	}
	if !strings.HasPrefix(cmdArgs[0], "/") {
		return proc.UsageError("guest ELF path must be absolute (got %q)", cmdArgs[0])
	}
	for _, a := range cmdArgs {
		if strings.ContainsAny(a, ",;") {
			return proc.UsageError("guest arguments cannot contain ',' or ';' (got %q)", a)
		}
	}

	logPath := o.LogFile
	if logPath == "" {
		logPath = filepath.Join(paths.ReproDir, "kernel.log")
	}

	activeRootfs := rootfsAbs
	var tmpRootfs string
	if !o.InPlaceRootfs {
		if rt.DryRun {
			activeRootfs = filepath.Join(os.TempDir(), "ruxos-rootfs.dryrun")
		} else {
			var err error
			tmpRootfs, err = os.MkdirTemp("", "ruxos-rootfs.*")
			if err != nil {
				return err
			}
			defer os.RemoveAll(tmpRootfs)
			if err := rt.Runner.Run(ctx, proc.CmdSpec{Name: "cp", Args: []string{"-a", rootfsAbs + "/.", tmpRootfs + "/"}}); err != nil {
				return fmt.Errorf("copy rootfs to temp dir: %w", err)
			}
			activeRootfs = tmpRootfs
		}
	}

	if !rt.DryRun {
		for _, spec := range o.Stage {
			src, dst := splitStageSpec(spec)
			targetPath := filepath.Join(activeRootfs, strings.TrimPrefix(dst, "/"))
			if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
				return err
			}
			if isDir(src) {
				_ = os.RemoveAll(targetPath)
				if err := rt.Runner.Run(ctx, proc.CmdSpec{Name: "cp", Args: []string{"-a", src, targetPath}}); err != nil {
					return err
				}
			} else {
				if err := copyFileSimple(src, targetPath); err != nil {
					return err
				}
				if strings.HasPrefix(dst, "/bin/") || isExecutableFile(src) {
					_ = os.Chmod(targetPath, 0o755)
				}
			}
		}
	}

	qemuArgs, err := BuildQEMUArgs(ruxArch, accel, kernelImg, biosPath, activeRootfs, diskImg, o, cmdArgs)
	if err != nil {
		return err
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

func splitStageSpec(spec string) (src, dst string) {
	if idx := strings.IndexByte(spec, ':'); idx >= 0 {
		return spec[:idx], spec[idx+1:]
	}
	return spec, "/bin/" + filepath.Base(spec)
}
