package asterinas

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/Radon10043/kia/pkg/image"
	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/qemu"
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
)

const (
	// VHOST_VSOCK_SET_GUEST_CID Linux ioctl request code (0x4008AF60).
	vhostVsockSetGuestCID = 0x4008AF60

	// Asterinas modern-only virtio-net-pci feature mask disabling all 22 offloads.
	asterinasVirtioNetDevice = "virtio-net-pci,netdev=net0,disable-legacy=on,disable-modern=off," +
		"csum=off,ctrl_guest_offloads=off,ctrl_mac_addr=off,ctrl_rx_extra=off,ctrl_rx=off," +
		"ctrl_vlan=off,ctrl_vq=off,event_idx=off,guest_announce=off,guest_csum=off," +
		"guest_ecn=off,guest_tso4=off,guest_tso6=off,guest_ufo=off,guest_uso4=off," +
		"guest_uso6=off,host_ecn=off,host_tso4=off,host_tso6=off,host_ufo=off," +
		"host_uso=off,indirect_desc=off,mrg_rxbuf=off,queue_reset=off"
)

// QEMUOpts holds all flags for `kia qemu asterinas`.
type QEMUOpts struct {
	Image          string
	SSHPort        int
	QMPPort        int
	MonitorPort    int
	LogFile        string
	AppendLog      bool
	TimeoutSec     int
	OVMF           string
	QEMUBin        string
	SMP            int
	Mem            string
	FullDevices    bool
	MinimalDevices bool
	ScratchExt2    string
	ScratchExFAT   string
	VsockCID       int
	NoVsock        bool
	VirtiofsSock   string
	VirtiofsTag    string
	KVM            bool
	NoKVM          bool
	NoSnapshot     bool
}

func (t *Platform) newQEMUCommand(rt *platform.Runtime) *cobra.Command {
	ports := t.DefaultPorts()
	o := &QEMUOpts{}
	cmd := &cobra.Command{
		Use:   "asterinas [flags]",
		Short: "Boot an Asterinas NixOS UEFI disk image under QEMU",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return t.runQEMU(cmd, rt, o)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"port": "ssh-port",
		"cpu":  "smp",
	}))
	fs.StringVar(&o.Image, "image", "", "path to asterinas.img (raw or qcow2)")
	fs.IntVar(&o.SSHPort, "ssh-port", ports.SSH, "host TCP port forwarded to guest SSH 22 (alias: -port)")
	fs.IntVar(&o.QMPPort, "qmp-port", ports.QMP, "QMP control TCP port, 0 to disable")
	fs.IntVar(&o.MonitorPort, "monitor-port", ports.Monitor, "QEMU HMP monitor TCP port, 0 to disable")
	fs.StringVar(&o.LogFile, "log", "", "serial console log file (default: <repro>/kernel.log)")
	fs.BoolVar(&o.AppendLog, "append-log", false, "append to serial console log instead of truncating")
	fs.IntVar(&o.TimeoutSec, "timeout", 0, "optional execution timeout in seconds (0 disables)")
	fs.StringVar(&o.OVMF, "ovmf", "/usr/share/qemu/OVMF.fd", "OVMF UEFI firmware path")
	fs.StringVar(&o.QEMUBin, "qemu-bin", "qemu-system-x86_64", "QEMU system binary")
	fs.IntVar(&o.SMP, "smp", 2, "vCPU count (alias: -cpu)")
	fs.StringVar(&o.Mem, "mem", "4096", "VM memory in MB (e.g. 4096 or 4G)")
	fs.BoolVar(&o.FullDevices, "full-devices", true, "attach enlarged virtual device set")
	fs.BoolVar(&o.MinimalDevices, "minimal-devices", false, "attach only boot disk and virtio-net")
	fs.StringVar(&o.ScratchExt2, "scratch-ext2", "", "secondary raw virtio-blk disk (/dev/vdb)")
	fs.StringVar(&o.ScratchExFAT, "scratch-exfat", "", "emulated NVMe raw disk (/dev/nvme0n1)")
	fs.IntVar(&o.VsockCID, "vsock-cid", 0, "attach vhost-vsock-pci with explicit guest CID >= 3")
	fs.BoolVar(&o.NoVsock, "no-vsock", false, "skip vhost-vsock-pci")
	fs.StringVar(&o.VirtiofsSock, "virtiofs-sock", "", "attach vhost-user-fs-pci connected to virtiofsd socket")
	fs.StringVar(&o.VirtiofsTag, "virtiofs-tag", "aster-virtiofs", "mount tag for vhost-user-fs-pci")
	fs.BoolVar(&o.KVM, "kvm", false, "force KVM acceleration")
	fs.BoolVar(&o.NoKVM, "no-kvm", false, "force TCG software emulation")
	fs.BoolVar(&o.NoSnapshot, "no-snapshot", false, "write changes back to disk image instead of -snapshot")
	return cmd
}

// ProbeVsockCID checks /dev/vhost-vsock via VHOST_VSOCK_SET_GUEST_CID ioctl to
// validate a requested CID or pick an unused guest CID.
func ProbeVsockCID(requestedCID, sshPort int) (int, bool) {
	fd, err := unix.Open("/dev/vhost-vsock", unix.O_RDWR, 0)
	if err != nil {
		return 0, false
	}
	defer unix.Close(fd)

	var candidates []int
	if requestedCID > 0 {
		candidates = []int{requestedCID}
	} else {
		candidates = append(candidates, 3)
		if sshPort >= 3 && sshPort <= 65535 && sshPort != 3 {
			candidates = append(candidates, sshPort)
		}
		for cid := 10240; cid < 10300; cid++ {
			candidates = append(candidates, cid)
		}
	}

	for _, cid := range candidates {
		val := uint64(cid)
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(vhostVsockSetGuestCID), uintptr(unsafe.Pointer(&val)))
		if errno == 0 {
			return cid, true
		}
		if errno == syscall.EADDRINUSE && requestedCID == 0 {
			continue
		}
		return 0, false
	}
	return 0, false
}

// BuildQEMUArgs builds the full Asterinas QEMU argument slice.
func BuildQEMUArgs(o *QEMUOpts, imgAbs, diskFmt, scratchExt2, scratchExFAT string, fullDevices bool, resolvedVsockCID int, enableKVM bool) []string {
	args := []string{
		"-m", o.Mem,
		"-smp", strconv.Itoa(o.SMP),
		"-display", "none",
		"-serial", "stdio",
		"-no-reboot",
		"-machine", "q35,kernel-irqchip=split",
		"-bios", o.OVMF,
		"-device", "virtio-blk-pci,drive=hd0,disable-legacy=on,disable-modern=off",
		"-drive", fmt.Sprintf("if=none,format=%s,id=hd0,file=%s", diskFmt, imgAbs),
		"-device", "isa-debug-exit,iobase=0xf4,iosize=0x04",
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", o.SSHPort),
		"-device", asterinasVirtioNetDevice,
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
	if scratchExt2 != "" {
		args = append(args,
			"-drive", fmt.Sprintf("if=none,format=raw,id=hd1,file=%s", scratchExt2),
			"-device", "virtio-blk-pci,drive=hd1,disable-legacy=on,disable-modern=off",
		)
	}
	if scratchExFAT != "" {
		args = append(args,
			"-drive", fmt.Sprintf("if=none,format=raw,id=nvme0,file=%s", scratchExFAT),
			"-device", "nvme,serial=syz0,drive=nvme0",
		)
	}
	if fullDevices {
		args = append(args,
			"-vga", "none",
			"-device", "bochs-display",
			"-device", "virtio-keyboard-pci,disable-legacy=on,disable-modern=off",
			"-device", "virtio-mouse-pci,disable-legacy=on,disable-modern=off",
			"-device", "virtio-serial-pci,disable-legacy=on,disable-modern=off",
			"-chardev", "null,id=hvc0",
			"-device", "virtconsole,chardev=hvc0",
			"-object", "rng-random,filename=/dev/urandom,id=rng0",
			"-device", "virtio-rng-pci,rng=rng0,disable-legacy=on,disable-modern=off",
		)
	}
	if !o.NoVsock && resolvedVsockCID >= 3 {
		args = append(args,
			"-device", fmt.Sprintf("vhost-vsock-pci,guest-cid=%d,disable-legacy=on,disable-modern=off", resolvedVsockCID),
		)
	}
	if o.VirtiofsSock != "" {
		memSize := o.Mem
		if _, err := strconv.Atoi(memSize); err == nil {
			memSize += "M"
		}
		tag := o.VirtiofsTag
		if tag == "" {
			tag = "aster-virtiofs"
		}
		args = append(args,
			"-object", fmt.Sprintf("memory-backend-memfd,id=mem0,size=%s,share=on", memSize),
			"-numa", "node,memdev=mem0",
			"-chardev", fmt.Sprintf("socket,id=char0,path=%s", o.VirtiofsSock),
			"-device", fmt.Sprintf("vhost-user-fs-pci,chardev=char0,tag=%s", tag),
		)
	}
	if enableKVM {
		args = append(args, "-enable-kvm", "-cpu", "host")
	} else {
		args = append(args, "-cpu", "qemu64")
	}
	if !o.NoSnapshot {
		args = append(args, "-snapshot")
	}
	return args
}

func (t *Platform) runQEMU(cmd *cobra.Command, rt *platform.Runtime, o *QEMUOpts) error {
	if o.KVM && o.NoKVM {
		return proc.UsageError("-kvm and -no-kvm cannot both be specified")
	}
	if o.SMP <= 0 {
		return proc.UsageError("-smp must be positive (got %d)", o.SMP)
	}
	if o.TimeoutSec < 0 {
		return proc.UsageError("-timeout must be non-negative (got %d)", o.TimeoutSec)
	}
	if cmd.Flags().Changed("vsock-cid") && o.VsockCID < 3 {
		return proc.UsageError("-vsock-cid must be an integer >= 3 (got %d)", o.VsockCID)
	}

	paths := t.DefaultPaths(rt.Workspace)
	imgPath := o.Image
	if imgPath == "" {
		imgPath = paths.ImagePath
	}
	if !isRegularFile(imgPath) {
		return proc.UsageError("Asterinas image %q does not exist", imgPath)
	}
	if !rt.DryRun && !isRegularFile(o.OVMF) {
		return proc.UsageError("OVMF firmware %q does not exist", o.OVMF)
	}

	imgAbs, err := realPathAbs(imgPath)
	if err != nil {
		return err
	}
	imgDir := filepath.Dir(imgAbs)
	defaultImgDir := filepath.Dir(paths.ImagePath)

	diskFmt, err := image.DetectFormat(imgAbs)
	if err != nil {
		diskFmt = "raw"
	}

	fullDevices := o.FullDevices && !o.MinimalDevices

	scratchExt2 := o.ScratchExt2
	if scratchExt2 != "" {
		if !isRegularFile(scratchExt2) {
			return proc.UsageError("scratch ext2 image %q does not exist", scratchExt2)
		}
		scratchExt2, _ = realPathAbs(scratchExt2)
	} else if fullDevices {
		for _, cand := range []string{filepath.Join(imgDir, "scratch-ext2.img"), filepath.Join(defaultImgDir, "scratch-ext2.img")} {
			if isRegularFile(cand) {
				scratchExt2 = cand
				break
			}
		}
	}

	scratchExFAT := o.ScratchExFAT
	if scratchExFAT != "" {
		if !isRegularFile(scratchExFAT) {
			return proc.UsageError("scratch exfat image %q does not exist", scratchExFAT)
		}
		scratchExFAT, _ = realPathAbs(scratchExFAT)
	} else if fullDevices {
		for _, cand := range []string{filepath.Join(imgDir, "scratch-exfat.img"), filepath.Join(defaultImgDir, "scratch-exfat.img")} {
			if isRegularFile(cand) {
				scratchExFAT = cand
				break
			}
		}
	}

	if o.VirtiofsSock != "" {
		if _, err := os.Stat(o.VirtiofsSock); err != nil {
			return proc.UsageError("virtiofs socket %q does not exist", o.VirtiofsSock)
		}
	}

	resolvedVsockCID := 0
	if !o.NoVsock {
		if cmd.Flags().Changed("vsock-cid") {
			if rt.DryRun {
				resolvedVsockCID = o.VsockCID
			} else {
				cid, ok := ProbeVsockCID(o.VsockCID, o.SSHPort)
				if !ok {
					return proc.UsageError("/dev/vhost-vsock is unavailable or guest CID %d is busy", o.VsockCID)
				}
				resolvedVsockCID = cid
			}
		} else if fullDevices && !rt.DryRun {
			if cid, ok := ProbeVsockCID(0, o.SSHPort); ok {
				resolvedVsockCID = cid
			}
		}
	}

	qemuBin := o.QEMUBin
	if qemuBin == "" {
		qemuBin = "qemu-system-x86_64"
	}
	if !rt.DryRun {
		if _, err := exec.LookPath(qemuBin); err != nil {
			return proc.UsageError("QEMU binary %q not found in PATH", qemuBin)
		}
	}

	enableKVM := qemu.KVMAvailable("x86_64")
	if o.KVM {
		enableKVM = true
	} else if o.NoKVM {
		enableKVM = false
	}

	logPath := o.LogFile
	if logPath == "" {
		logPath = filepath.Join(paths.ReproDir, "kernel.log")
	}

	args := BuildQEMUArgs(o, imgAbs, diskFmt, scratchExt2, scratchExFAT, fullDevices, resolvedVsockCID, enableKVM)
	err = rt.Runner.Run(cmd.Context(), proc.CmdSpec{
		Name:      qemuBin,
		Args:      args,
		LogFile:   logPath,
		AppendLog: o.AppendLog,
		Timeout:   time.Duration(o.TimeoutSec) * time.Second,
	})
	if err != nil && o.TimeoutSec > 0 && (proc.ExitCode(err) == proc.ExitTimeout || errors.Is(err, context.DeadlineExceeded)) {
		fmt.Fprintf(rt.Stderr, "[qemu] timeout (%ds) reached\n", o.TimeoutSec)
	}
	return err
}

func shellQuoteArg(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
