package openbsd

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/qemu"
	"github.com/spf13/cobra"
)

// QEMUOpts holds all flags for `kia qemu openbsd`.
type QEMUOpts struct {
	Image       string
	SSHPort     int
	QMPPort     int
	MonitorPort int
	GDB         bool
	GDBPort     int
	Freeze      bool
	Mem         string
	SMP         int
	QEMUBin     string
	LogFile     string
	AppendLog   bool
	TimeoutSec  int
	KVM         bool
	NoKVM       bool
	NoSnapshot  bool
	NoRestrict  bool
}

func (t *Platform) newQEMUCommand(rt *platform.Runtime) *cobra.Command {
	ports := t.DefaultPorts()
	o := &QEMUOpts{}
	cmd := &cobra.Command{
		Use:   "openbsd [flags]",
		Short: "Boot an OpenBSD QCOW2 VM image under QEMU",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return t.runQEMU(cmd.Context(), rt, o)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"port": "ssh-port",
		"cpu":  "smp",
	}))
	fs.StringVar(&o.Image, "image", "", "OpenBSD QCOW2 image or CoW overlay path")
	fs.IntVar(&o.SSHPort, "ssh-port", ports.SSH, "host TCP port forwarded to guest SSH 22 (alias: -port)")
	fs.IntVar(&o.QMPPort, "qmp-port", ports.QMP, "QMP control TCP port, 0 to disable")
	fs.IntVar(&o.MonitorPort, "monitor-port", ports.Monitor, "QEMU HMP monitor TCP port, 0 to disable")
	fs.BoolVar(&o.GDB, "gdb", false, "enable QEMU GDB server")
	fs.IntVar(&o.GDBPort, "gdb-port", 1234, "TCP port for QEMU GDB server")
	fs.BoolVar(&o.Freeze, "freeze", false, "pause guest CPU at startup (-S) for GDB attach")
	fs.StringVar(&o.Mem, "mem", "2048", "VM memory (e.g. 2048 or 2G)")
	fs.IntVar(&o.SMP, "smp", 2, "number of vCPUs (alias: -cpu)")
	fs.StringVar(&o.QEMUBin, "qemu-bin", "qemu-system-x86_64", "QEMU system binary")
	fs.StringVar(&o.LogFile, "log", "", "serial console log file (default: <repro>/kernel.log)")
	fs.BoolVar(&o.AppendLog, "append-log", false, "append to serial console log instead of truncating")
	fs.IntVar(&o.TimeoutSec, "timeout", 0, "optional VM execution timeout in seconds (0 disables)")
	fs.BoolVar(&o.KVM, "kvm", false, "force KVM acceleration")
	fs.BoolVar(&o.NoKVM, "no-kvm", false, "force TCG software emulation")
	fs.BoolVar(&o.NoSnapshot, "no-snapshot", false, "disable -snapshot so disk writes persist")
	fs.BoolVar(&o.NoRestrict, "no-restrict", false, "allow guest outbound network access (omit restrict=on)")
	return cmd
}

// BuildQEMUArgs constructs the QEMU argv slice for `kia qemu openbsd`.
func BuildQEMUArgs(o *QEMUOpts, imgAbs string, enableKVM bool) []string {
	args := []string{
		"-m", o.Mem,
		"-smp", strconv.Itoa(o.SMP),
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
	if o.GDB {
		args = append(args, "-gdb", fmt.Sprintf("tcp::%d", o.GDBPort))
	}
	if o.Freeze {
		args = append(args, "-S")
	}
	if !o.NoSnapshot {
		args = append(args, "-snapshot")
	}

	netdevOpt := fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", o.SSHPort)
	if !o.NoRestrict {
		netdevOpt = fmt.Sprintf("user,id=net0,restrict=on,hostfwd=tcp:127.0.0.1:%d-:22", o.SSHPort)
	}

	args = append(args,
		"-display", "none",
		"-serial", "stdio",
		"-no-reboot",
		"-device", "virtio-rng-pci",
	)
	if enableKVM {
		args = append(args, "-enable-kvm", "-cpu", "host,migratable=off")
	} else {
		args = append(args, "-cpu", "qemu64,+smep,+smap")
	}
	args = append(args,
		"-device", "virtio-net-pci,netdev=net0",
		"-netdev", netdevOpt,
		"-hda", imgAbs,
	)
	return args
}

func (t *Platform) runQEMU(ctx context.Context, rt *platform.Runtime, o *QEMUOpts) error {
	if o.KVM && o.NoKVM {
		return proc.UsageError("-kvm and -no-kvm cannot both be specified")
	}
	if o.SMP <= 0 {
		return proc.UsageError("-smp must be positive (got %d)", o.SMP)
	}
	if o.TimeoutSec < 0 {
		return proc.UsageError("-timeout must be non-negative (got %d)", o.TimeoutSec)
	}

	paths := t.DefaultPaths(rt.Workspace)
	imgPath := o.Image
	if imgPath == "" {
		imgPath = paths.ImagePath
	}
	if !isRegularFile(imgPath) {
		return proc.UsageError("OpenBSD image %q does not exist", imgPath)
	}
	imgAbs, err := realPathAbs(imgPath)
	if err != nil {
		return err
	}

	logPath := o.LogFile
	if logPath == "" {
		logPath = filepath.Join(paths.ReproDir, "kernel.log")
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

	args := BuildQEMUArgs(o, imgAbs, enableKVM)
	err = rt.Runner.Run(ctx, proc.CmdSpec{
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
