package freebsd

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/qemu"
	"github.com/spf13/cobra"
)

// QEMUOpts holds all flags for `kia qemu freebsd`.
type QEMUOpts struct {
	platform.CommonQEMUOpts
	GDB        bool
	GDBPort    int
	Freeze     bool
	NoRestrict bool
}

func (t *Platform) newQEMUCommand(rt *platform.Runtime) *cobra.Command {
	ports := t.DefaultPorts()
	o := &QEMUOpts{}
	cmd := &cobra.Command{
		Use:   "freebsd [flags] [-- EXTRA_QEMU_ARGS...]",
		Short: "Boot a FreeBSD QCOW2 VM image under QEMU",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			_, extra, err := splitPositionalAndExtra(cmd, args, 0)
			if err != nil {
				return err
			}
			return t.runQEMU(cmd.Context(), rt, o, extra)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"port": "ssh-port",
		"cpu":  "smp",
	}))

	platform.BindCommonQEMUFlags(fs, &o.CommonQEMUOpts, platform.CommonQEMUOpts{
		SSHPort:     ports.SSH,
		QMPPort:     ports.QMP,
		MonitorPort: ports.Monitor,
		MemMB:       2048,
		SMP:         2,
	})
	fs.BoolVar(&o.GDB, "gdb", false, "enable QEMU GDB stub on tcp:127.0.0.1:1234")
	fs.IntVar(&o.GDBPort, "gdb-port", 0, "enable QEMU GDB stub on TCP port, 0 to disable")
	fs.BoolVar(&o.Freeze, "freeze", false, "freeze CPU at startup waiting for GDB (-S)")
	fs.BoolVar(&o.NoRestrict, "no-restrict", false, "disable user-net restrict=on (allow guest outbound network)")
	return cmd
}

// BuildQEMUArgs constructs exact QEMU arguments for booting FreeBSD.
func BuildQEMUArgs(o *QEMUOpts, imgAbs string, enableKVM bool, extraArgs []string) []string {
	gdbPort := o.GDBPort
	if o.GDB && gdbPort == 0 {
		gdbPort = 1234
	}

	args := []string{
		"-m", fmt.Sprintf("%d", o.MemMB),
		"-smp", fmt.Sprintf("%d", o.SMP),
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

	netdev := "user,id=net0"
	if !o.NoRestrict {
		netdev += ",restrict=on"
	}
	if o.SSHPort != 0 {
		netdev += fmt.Sprintf(",hostfwd=tcp:127.0.0.1:%d-:22", o.SSHPort)
	}

	args = append(args,
		"-device", "e1000,netdev=net0",
		"-netdev", netdev,
		"-hda", imgAbs,
	)
	if !o.NoSnapshot {
		args = append(args, "-snapshot")
	}
	args = append(args, extraArgs...)
	return args
}

func (t *Platform) runQEMU(ctx context.Context, rt *platform.Runtime, o *QEMUOpts, extra []string) error {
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

	paths := t.DefaultPaths(rt.Workspace)
	imgPath := o.Image
	if imgPath == "" {
		imgPath = paths.ImagePath
	}
	if !isRegularFile(imgPath) {
		return proc.UsageError("FreeBSD image %q does not exist (hint: create one with 'kia create-image freebsd -image-version 15.0' or pass -image)", imgPath)
	}
	imgAbs, err := realPathAbs(imgPath)
	if err != nil {
		return err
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

	args := BuildQEMUArgs(o, imgAbs, enableKVM, extra)
	err = rt.Runner.Run(ctx, proc.CmdSpec{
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
