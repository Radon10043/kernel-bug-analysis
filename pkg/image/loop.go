package image

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Radon10043/kia/pkg/proc"
	"golang.org/x/sys/unix"
)

// LoopDevice manages a Linux loop block device attached with `-P` (partition scan)
// and synchronizes `/dev/loopXpN` partition nodes from sysfs inside containers
// where udev does not automatically create partition device nodes.
type LoopDevice struct {
	Dev string
}

// AttachLoop attaches imgPath to a free loop device using `losetup -fP --show`.
func AttachLoop(ctx context.Context, r *proc.Runner, imgPath string) (*LoopDevice, error) {
	out, err := r.Output(ctx, proc.CmdSpec{
		Name: "losetup",
		Args: []string{"-fP", "--show", imgPath},
	})
	if err != nil {
		return nil, fmt.Errorf("losetup -fP --show %q: %w", imgPath, err)
	}
	dev := strings.TrimSpace(string(out))
	if dev == "" {
		return nil, fmt.Errorf("losetup returned empty device name for %q", imgPath)
	}
	return &LoopDevice{Dev: dev}, nil
}

// Partition returns the path for 1-based partition n (e.g. /dev/loop0p1).
func (l *LoopDevice) Partition(n int) string {
	return fmt.Sprintf("%sp%d", l.Dev, n)
}

// SyncPartitionNode ensures /dev/loopXpN matches /sys/class/block/loopXpN/dev
// major:minor numbers, removing stale nodes or calling mknod when missing.
func SyncPartitionNode(devPath string) error {
	devName := strings.TrimPrefix(devPath, "/dev/")
	sysfsDev := filepath.Join("/sys/class/block", devName, "dev")
	raw, err := os.ReadFile(sysfsDev)
	if err != nil {
		if st, serr := os.Stat(devPath); serr == nil && (st.Mode()&os.ModeDevice != 0) {
			_ = os.Remove(devPath)
		}
		return nil
	}
	parts := strings.Split(strings.TrimSpace(string(raw)), ":")
	if len(parts) != 2 {
		return fmt.Errorf("unexpected sysfs dev format in %s: %q", sysfsDev, string(raw))
	}
	maj, err1 := strconv.ParseUint(parts[0], 10, 32)
	min, err2 := strconv.ParseUint(parts[1], 10, 32)
	if err1 != nil || err2 != nil {
		return fmt.Errorf("invalid major:minor in %s: %q", sysfsDev, string(raw))
	}
	wantDev := unix.Mkdev(uint32(maj), uint32(min))

	if st, err := os.Stat(devPath); err == nil {
		if st.Mode()&os.ModeDevice != 0 && st.Mode()&os.ModeCharDevice == 0 {
			if sys, ok := st.Sys().(*syscall.Stat_t); ok && uint64(sys.Rdev) == wantDev {
				return nil
			}
		}
		_ = os.Remove(devPath)
	}
	return unix.Mknod(devPath, unix.S_IFBLK|0o660, int(wantDev))
}

// WaitPartitions rereads the partition table and waits until all requested
// 1-based partition device nodes exist in both sysfs and /dev.
func (l *LoopDevice) WaitPartitions(ctx context.Context, r *proc.Runner, parts ...int) error {
	for attempt := 0; attempt < 20; attempt++ {
		_, _ = r.Output(ctx, proc.CmdSpec{Name: "blockdev", Args: []string{"--rereadpt", l.Dev}})
		if _, err := exec.LookPath("partprobe"); err == nil {
			_, _ = r.Output(ctx, proc.CmdSpec{Name: "partprobe", Args: []string{l.Dev}})
		}
		if _, err := exec.LookPath("partx"); err == nil {
			if _, err := r.Output(ctx, proc.CmdSpec{Name: "partx", Args: []string{"-a", l.Dev}}); err != nil {
				_, _ = r.Output(ctx, proc.CmdSpec{Name: "partx", Args: []string{"-u", l.Dev}})
			}
		}
		if _, err := exec.LookPath("udevadm"); err == nil {
			_, _ = r.Output(ctx, proc.CmdSpec{Name: "udevadm", Args: []string{"settle"}})
		}

		allReady := true
		for _, p := range parts {
			devPath := l.Partition(p)
			_ = SyncPartitionNode(devPath)
			devName := strings.TrimPrefix(devPath, "/dev/")
			st, err := os.Stat(devPath)
			if err != nil || (st.Mode()&os.ModeDevice == 0) || (st.Mode()&os.ModeCharDevice != 0) {
				allReady = false
				break
			}
			if _, err := os.Stat(filepath.Join("/sys/class/block", devName)); err != nil {
				allReady = false
				break
			}
		}
		if allReady {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return fmt.Errorf("failed to expose GPT partitions %v on %s", parts, l.Dev)
}

// Detach releases the loop device and cleans up stale /dev/loopXpN device nodes.
func (l *LoopDevice) Detach(ctx context.Context, r *proc.Runner, parts ...int) {
	if l == nil || l.Dev == "" {
		return
	}
	_, _ = r.Output(ctx, proc.CmdSpec{Name: "losetup", Args: []string{"-d", l.Dev}})
	for _, p := range parts {
		devPath := l.Partition(p)
		devName := strings.TrimPrefix(devPath, "/dev/")
		if _, err := os.Stat(filepath.Join("/sys/class/block", devName)); os.IsNotExist(err) {
			_ = os.Remove(devPath)
		}
	}
	l.Dev = ""
}
