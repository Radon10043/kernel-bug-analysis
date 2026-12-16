package workspace

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Workspace represents the resolved kernel-bug-analysis repository root.
// All untracked runtime data (kernels, images, repro artifacts, syzkaller)
// defaults under <Root>/.workdir/.
type Workspace struct {
	Root string
}

// Discover finds the repository root either from an explicit override or by
// walking upward from the current working directory and executable path until
// a directory containing both Makefile and config/ is found.
func Discover(override string) (Workspace, error) {
	if override != "" {
		abs, err := resolveDir(override)
		if err != nil {
			return Workspace{}, fmt.Errorf("invalid workspace %q: %w", override, err)
		}
		return Workspace{Root: abs}, nil
	}

	if wd, err := os.Getwd(); err == nil {
		if root, ok := walkUpForRoot(wd); ok {
			return Workspace{Root: root}, nil
		}
	}

	if exe, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		if root, ok := walkUpForRoot(filepath.Dir(exe)); ok {
			return Workspace{Root: root}, nil
		}
	}

	return Workspace{}, fmt.Errorf("could not locate workspace root (directory containing Makefile and config/); pass -workspace")
}

func resolveDir(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("not a directory")
	}
	return abs, nil
}

func walkUpForRoot(start string) (string, bool) {
	cur, err := filepath.Abs(start)
	if err != nil {
		return "", false
	}
	for {
		if isWorkspaceRoot(cur) {
			if real, err := filepath.EvalSymlinks(cur); err == nil {
				return real, true
			}
			return cur, true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		cur = parent
	}
}

func isWorkspaceRoot(dir string) bool {
	if st, err := os.Stat(filepath.Join(dir, "Makefile")); err != nil || st.IsDir() {
		return false
	}
	if st, err := os.Stat(filepath.Join(dir, "config")); err != nil || !st.IsDir() {
		return false
	}
	return true
}

// Workdir returns <root>/.workdir.
func (w Workspace) Workdir() string {
	return filepath.Join(w.Root, ".workdir")
}

// DataRoot returns <root>/.workdir.
func (w Workspace) DataRoot() string {
	return w.Workdir()
}

// KernelDir returns the default kernel source/build directory for an OS.
func (w Workspace) KernelDir(osName string) string {
	return filepath.Join(w.DataRoot(), "kernel", osName)
}

// ImageDir returns a path inside the default image directory.
func (w Workspace) ImageDir(parts ...string) string {
	elems := append([]string{w.DataRoot(), "image"}, parts...)
	return filepath.Join(elems...)
}

// ReproDir returns a path inside the default repro directory.
func (w Workspace) ReproDir(parts ...string) string {
	elems := append([]string{w.DataRoot(), "repro"}, parts...)
	return filepath.Join(elems...)
}

// SyzkallerDir returns a path inside the default syzkaller directory.
func (w Workspace) SyzkallerDir(parts ...string) string {
	elems := append([]string{w.DataRoot(), "syzkaller"}, parts...)
	return filepath.Join(elems...)
}

// ConfigDir returns a path inside the git-tracked config/ directory.
func (w Workspace) ConfigDir(parts ...string) string {
	elems := append([]string{w.Root, "config"}, parts...)
	return filepath.Join(elems...)
}

// ArchInfo holds normalized architecture identifiers across QEMU, Linux make,
// syzkaller, and Debian tooling.
type ArchInfo struct {
	Canonical     string
	QEMU          string
	Syz           string
	LinuxMakeArch string
	Debian        string
	KernelRelPath string
	Console       string
	RootDev       string
	CrossPrefix   string
}

// HostArch returns the normalized host architecture (e.g. x86_64, arm64).
func HostArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "arm64"
	case "riscv64":
		return "riscv64"
	case "arm":
		return "arm"
	case "386":
		return "386"
	default:
		return runtime.GOARCH
	}
}

// HostQEMUArch returns the QEMU target arch matching the running host CPU.
func HostQEMUArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	case "riscv64":
		return "riscv64"
	case "arm":
		return "arm"
	case "386":
		return "i386"
	default:
		return runtime.GOARCH
	}
}

// ResolveLinuxArch normalizes a Linux architecture name across QEMU, kernel
// builds, syzkaller, and Debian image creation.
func ResolveLinuxArch(raw string) (ArchInfo, error) {
	if strings.TrimSpace(raw) == "" {
		raw = HostArch()
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "x86_64", "amd64":
		return ArchInfo{
			Canonical:     "x86_64",
			QEMU:          "x86_64",
			Syz:           "amd64",
			LinuxMakeArch: "x86_64",
			Debian:        "amd64",
			KernelRelPath: filepath.Join("arch", "x86", "boot", "bzImage"),
			Console:       "ttyS0",
			RootDev:       "/dev/sda",
			CrossPrefix:   "x86_64-linux-gnu-",
		}, nil
	case "arm64", "aarch64":
		return ArchInfo{
			Canonical:     "arm64",
			QEMU:          "aarch64",
			Syz:           "arm64",
			LinuxMakeArch: "arm64",
			Debian:        "arm64",
			KernelRelPath: filepath.Join("arch", "arm64", "boot", "Image"),
			Console:       "ttyAMA0",
			RootDev:       "/dev/vda",
			CrossPrefix:   "aarch64-linux-gnu-",
		}, nil
	case "riscv64", "riscv":
		return ArchInfo{
			Canonical:     "riscv64",
			QEMU:          "riscv64",
			Syz:           "riscv64",
			LinuxMakeArch: "riscv",
			Debian:        "riscv64",
			KernelRelPath: filepath.Join("arch", "riscv", "boot", "Image"),
			Console:       "ttyS0",
			RootDev:       "/dev/vda",
			CrossPrefix:   "riscv64-linux-gnu-",
		}, nil
	case "arm", "armhf", "armel":
		return ArchInfo{
			Canonical:     "arm",
			QEMU:          "arm",
			Syz:           "arm",
			LinuxMakeArch: "arm",
			Debian:        "armel",
			KernelRelPath: filepath.Join("arch", "arm", "boot", "zImage"),
			Console:       "ttyAMA0",
			RootDev:       "/dev/vda",
			CrossPrefix:   "arm-linux-gnueabi-",
		}, nil
	case "386", "i386":
		return ArchInfo{
			Canonical:     "386",
			QEMU:          "i386",
			Syz:           "386",
			LinuxMakeArch: "i386",
			Debian:        "i386",
			KernelRelPath: filepath.Join("arch", "x86", "boot", "bzImage"),
			Console:       "ttyS0",
			RootDev:       "/dev/sda",
			CrossPrefix:   "i686-linux-gnu-",
		}, nil
	default:
		return ArchInfo{}, fmt.Errorf("unsupported Linux architecture %q (expected x86_64/amd64, arm64/aarch64, riscv64, arm, or 386)", raw)
	}
}
