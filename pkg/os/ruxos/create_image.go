package ruxos

import (
	"bytes"
	"context"
	"debug/elf"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/spf13/cobra"
)

// CreateImageOpts holds all flags for `kia create-image ruxos`.
type CreateImageOpts struct {
	OutDir           string
	SourceDir        string
	Arch             string
	SyzkallerDir     string
	Executor         string
	WithExecutor     bool
	NoExecutor       bool
	ScratchSizeMB    int
	CrossCompile     string
	MuslCrossDir     string
	MuslSrcDir       string
	MuslNoRedZoneLib string
}

func (t *Platform) newCreateImageCommand(rt *platform.Runtime) *cobra.Command {
	o := &CreateImageOpts{}
	cmd := &cobra.Command{
		Use:   "ruxos [flags]",
		Short: "Create a RuxOS 9p rootfs directory (with musl ld-musl) and FAT32 scratch.img",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return t.runCreateImage(cmd.Context(), rt, o)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"out":    "output-dir",
		"outdir": "output-dir",
		"source": "sourcedir",
	}))
	fs.StringVar(&o.OutDir, "output-dir", "", "output image directory (aliases: -out, -outdir)")
	fs.StringVar(&o.SourceDir, "sourcedir", "", "RuxOS source tree used to locate musl sources (alias: -source)")
	fs.StringVar(&o.Arch, "arch", "x86_64", "target architecture: x86_64, riscv64, or aarch64")
	fs.StringVar(&o.SyzkallerDir, "syzkaller", "", "syzkaller checkout directory")
	fs.StringVar(&o.Executor, "executor", "", "explicit RuxOS syz-executor binary to stage")
	fs.BoolVar(&o.WithExecutor, "with-executor", false, "require staging /bin/syz-executor (fail if absent)")
	fs.BoolVar(&o.NoExecutor, "no-executor", false, "skip staging /bin/syz-executor even if available")
	fs.IntVar(&o.ScratchSizeMB, "scratch-size-mb", 64, "companion FAT32 scratch.img size in MiB")
	fs.StringVar(&o.CrossCompile, "cross-compile", "", "musl cross-compiler prefix (default: <arch>-linux-musl-)")
	fs.StringVar(&o.MuslCrossDir, "musl-cross-dir", "/opt/musl-cross", "musl-cross toolchain root directory")
	fs.StringVar(&o.MuslSrcDir, "musl-src", "", "explicit musl source directory for building x86_64 -mno-red-zone libc.so")
	fs.StringVar(&o.MuslNoRedZoneLib, "musl-no-red-zone-libc", "", "explicit prebuilt x86_64 -mno-red-zone musl libc.so")
	return cmd
}

// ValidateExecutorInterp checks via debug/elf that bin's PT_INTERP program
// header matches `/lib/ld-musl-<ruxArch>.so.1`.
func ValidateExecutorInterp(binPath, ruxArch string) error {
	f, err := elf.Open(binPath)
	if err != nil {
		return fmt.Errorf("open RuxOS executor %q: %w", binPath, err)
	}
	defer f.Close()

	expected := fmt.Sprintf("/lib/ld-musl-%s.so.1", ruxArch)
	interp := ""
	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP {
			data := make([]byte, p.Filesz)
			if _, err := p.ReadAt(data, 0); err == nil {
				interp = string(bytes.TrimRight(data, "\x00"))
			}
			break
		}
	}
	if interp != expected {
		if interp == "" {
			interp = "none"
		}
		return fmt.Errorf("invalid RuxOS syz-executor %q: dynamic linker is %q, expected %q", binPath, interp, expected)
	}
	return nil
}

func (t *Platform) runCreateImage(ctx context.Context, rt *platform.Runtime, o *CreateImageOpts) error {
	if o.WithExecutor && o.NoExecutor {
		return proc.UsageError("-with-executor and -no-executor cannot be combined")
	}
	if o.ScratchSizeMB <= 0 {
		return proc.UsageError("-scratch-size-mb must be positive (got %d)", o.ScratchSizeMB)
	}
	ruxArch, syzArch, err := NormalizeArch(o.Arch)
	if err != nil {
		return err
	}

	paths := t.DefaultPaths(rt.Workspace)
	outDir := o.OutDir
	if outDir == "" {
		outDir = paths.ImagePath
	}
	outAbs, err := filepath.Abs(outDir)
	if err != nil {
		return err
	}
	srcDir := o.SourceDir
	if srcDir == "" {
		srcDir = paths.KernelDir
	}
	syzDir := o.SyzkallerDir
	if syzDir == "" {
		syzDir = paths.SyzkallerDir
	}

	cross := o.CrossCompile
	if cross == "" {
		cross = ruxArch + "-linux-musl-"
	}

	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] create-image ruxos: arch=%s rootfs=%s/rootfs scratch=%s/scratch.img (%dMiB)\n",
			ruxArch, outAbs, outAbs, o.ScratchSizeMB)
		return nil
	}

	pathEnv := os.Getenv("PATH")
	for _, candDir := range []string{
		filepath.Join(o.MuslCrossDir, ruxArch+"-linux-musl-cross", "bin"),
		filepath.Join("/opt/musl-cross", ruxArch+"-linux-musl-cross", "bin"),
	} {
		if isDir(candDir) && !strings.Contains(":"+pathEnv+":", ":"+candDir+":") {
			pathEnv = candDir + ":" + pathEnv
			break
		}
	}
	_ = os.Setenv("PATH", pathEnv)

	crossGCC, err := exec.LookPath(cross + "gcc")
	if err != nil {
		return proc.UsageError("cross compiler not found: %sgcc", cross)
	}

	var libcSO string
	if ruxArch == "x86_64" {
		libcSO, err = ensureX86NoRedZoneLibc(ctx, rt, o, cross, crossGCC, srcDir)
		if err != nil {
			return err
		}
	} else {
		out, err := rt.Runner.Output(ctx, proc.CmdSpec{
			Name: crossGCC,
			Args: []string{"-print-file-name=libc.so"},
		})
		if err != nil {
			return err
		}
		libcSO = strings.TrimSpace(string(out))
	}
	if !isRegularFile(libcSO) {
		return fmt.Errorf("cannot locate musl libc.so for %s: %s", ruxArch, libcSO)
	}

	var executorBin string
	if !o.NoExecutor {
		if o.Executor != "" {
			if !isRegularFile(o.Executor) {
				return proc.UsageError("specified -executor binary not found: %q", o.Executor)
			}
			if err := ValidateExecutorInterp(o.Executor, ruxArch); err != nil {
				return err
			}
			executorBin, _ = realPathAbs(o.Executor)
		} else {
			candExec := filepath.Join(syzDir, "bin", "linux_"+syzArch, "syz-executor-ruxos")
			if !isRegularFile(candExec) && o.WithExecutor {
				if raw, err := os.ReadFile(filepath.Join(syzDir, "Makefile")); err == nil && strings.Contains(string(raw), "\nexecutor_ruxos:") {
					_ = rt.Runner.Run(ctx, proc.CmdSpec{
						Name:   "make",
						Args:   []string{"-C", syzDir, "TARGETOS=linux", "TARGETARCH=" + syzArch, "executor_ruxos"},
						Stdout: rt.Stderr,
						Stderr: rt.Stderr,
					})
				}
			}
			if isRegularFile(candExec) {
				if err := ValidateExecutorInterp(candExec, ruxArch); err != nil {
					return err
				}
				executorBin, _ = realPathAbs(candExec)
			} else if o.WithExecutor {
				return proc.UsageError("RuxOS syz-executor not found at %q (pass -executor FILE or omit -with-executor)", candExec)
			}
		}
	}

	rootfs := filepath.Join(outAbs, "rootfs")
	for _, sub := range []string{"bin", "lib", "tmp", "dev", "proc", "sys", "etc", "mnt"} {
		if err := os.MkdirAll(filepath.Join(rootfs, sub), 0o755); err != nil {
			return err
		}
	}
	_ = os.Chmod(filepath.Join(rootfs, "tmp"), 0o1777)

	ldDst := filepath.Join(rootfs, "lib", fmt.Sprintf("ld-musl-%s.so.1", ruxArch))
	if err := copyFileSimple(libcSO, ldDst); err != nil {
		return err
	}
	_ = os.Chmod(ldDst, 0o755)

	if executorBin != "" {
		dstExec := filepath.Join(rootfs, "bin", "syz-executor")
		if err := copyFileSimple(executorBin, dstExec); err != nil {
			return err
		}
		_ = os.Chmod(dstExec, 0o755)
	} else if !o.NoExecutor {
		fmt.Fprintf(rt.Stderr, "note: RuxOS syz-executor not present; created C-repro rootfs at %s without /bin/syz-executor\n", rootfs)
	}

	scratchImg := filepath.Join(outAbs, "scratch.img")
	_ = os.Remove(scratchImg)
	f, err := os.Create(scratchImg)
	if err != nil {
		return err
	}
	if err := f.Truncate(int64(o.ScratchSizeMB) * 1024 * 1024); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}

	mkfsFat := findFirstExecutable("mkfs.fat", "/usr/sbin/mkfs.fat", "/sbin/mkfs.fat", "mkfs.vfat", "/usr/sbin/mkfs.vfat", "/sbin/mkfs.vfat")
	if mkfsFat != "" {
		if err := rt.Runner.Run(ctx, proc.CmdSpec{Name: mkfsFat, Args: []string{"-F", "32", scratchImg}}); err != nil {
			return err
		}
	} else if mformat, err := exec.LookPath("mformat"); err == nil {
		if err := rt.Runner.Run(ctx, proc.CmdSpec{Name: mformat, Args: []string{"-i", scratchImg, "-F", "::"}}); err != nil {
			return err
		}
	} else {
		return proc.UsageError("required tool not found: mkfs.fat, mkfs.vfat, or mformat")
	}

	if mmd, err := exec.LookPath("mmd"); err == nil {
		_ = rt.Runner.Run(ctx, proc.CmdSpec{Name: mmd, Args: []string{"-i", scratchImg, "::/overlay"}})
	}

	fmt.Fprintf(rt.Stdout, "RuxOS rootfs created at %s (scratch image: %s)\n", rootfs, scratchImg)
	return nil
}

func ensureX86NoRedZoneLibc(ctx context.Context, rt *platform.Runtime, o *CreateImageOpts, cross, crossGCC, srcDir string) (string, error) {
	if o.MuslNoRedZoneLib != "" && isRegularFile(o.MuslNoRedZoneLib) {
		return o.MuslNoRedZoneLib, nil
	}
	prebuilt := filepath.Join(o.MuslCrossDir, "x86_64-linux-musl-no-red-zone", "lib", "libc.so")
	if isRegularFile(prebuilt) {
		return prebuilt, nil
	}
	cacheRoot := os.Getenv("XDG_CACHE_HOME")
	if cacheRoot == "" {
		cacheRoot = filepath.Join(os.TempDir(), ".cache")
	}
	cached := filepath.Join(cacheRoot, "musl-x86_64-no-red-zone", "lib", "libc.so")
	if isRegularFile(cached) {
		return cached, nil
	}

	buildTmp, err := os.MkdirTemp("", "kia-ruxos-musl-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(buildTmp)

	muslDir := filepath.Join(buildTmp, "musl")
	muslSrc := findMuslSourceDir(o.MuslSrcDir, srcDir, rt.Workspace.Root)
	if muslSrc != "" {
		if err := rt.Runner.Run(ctx, proc.CmdSpec{Name: "cp", Args: []string{"-a", muslSrc, muslDir}}); err != nil {
			return "", err
		}
	} else {
		const muslVer = "1.2.3"
		tarball := filepath.Join(buildTmp, "musl.tar.gz")
		if err := rt.Runner.Run(ctx, proc.CmdSpec{
			Name: "wget",
			Args: []string{"-q", fmt.Sprintf("https://musl.libc.org/releases/musl-%s.tar.gz", muslVer), "-O", tarball},
		}); err != nil {
			return "", fmt.Errorf("download musl %s: %w", muslVer, err)
		}
		extractDir := filepath.Join(buildTmp, "src")
		if err := os.MkdirAll(extractDir, 0o755); err != nil {
			return "", err
		}
		if err := rt.Runner.Run(ctx, proc.CmdSpec{Name: "tar", Args: []string{"-xzf", tarball, "-C", extractDir}}); err != nil {
			return "", err
		}
		if err := os.Rename(filepath.Join(extractDir, "musl-"+muslVer), muslDir); err != nil {
			return "", err
		}
	}

	buildDir := filepath.Join(buildTmp, "build")
	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		return "", err
	}
	fmt.Fprintf(rt.Stderr, "[create-image] building x86_64 musl libc.so with -mno-red-zone...\n")
	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name: filepath.Join(muslDir, "configure"),
		Args: []string{
			"--prefix=/usr/local/musl",
			"--exec-prefix=/usr/local/musl",
			"--syslibdir=/lib",
			"ARCH=x86_64",
			"CC=" + crossGCC,
			"CROSS_COMPILE=" + cross,
			"CFLAGS=-O3 -g -mno-red-zone",
		},
		Dir: buildDir,
	}); err != nil {
		return "", err
	}
	jobs := runtime.NumCPU()
	if jobs < 1 {
		jobs = 2
	}
	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name: "make",
		Args: []string{fmt.Sprintf("-j%d", jobs), "lib/libc.so"},
		Dir:  buildDir,
	}); err != nil {
		return "", err
	}
	if err := copyFileSimple(filepath.Join(buildDir, "lib", "libc.so"), cached); err != nil {
		return "", err
	}
	_ = os.Chmod(cached, 0o755)
	return cached, nil
}

func findMuslSourceDir(explicit, srcDir, wsRoot string) string {
	if explicit != "" && isRegularFile(filepath.Join(explicit, "configure")) {
		return explicit
	}
	roots := []string{}
	if isDir(srcDir) {
		roots = append(roots, srcDir)
	}
	if wsRoot != "" && isDir(filepath.Join(wsRoot, "kernel", "ruxos")) {
		roots = append(roots, filepath.Join(wsRoot, "kernel", "ruxos"))
	}
	for _, root := range roots {
		matches, _ := filepath.Glob(filepath.Join(root, "ulib", "ruxmusl", "musl-*"))
		for _, cand := range matches {
			if isRegularFile(filepath.Join(cand, "configure")) {
				return cand
			}
		}
	}
	return ""
}

func findFirstExecutable(cands ...string) string {
	for _, c := range cands {
		if p, err := exec.LookPath(c); err == nil {
			return p
		}
	}
	return ""
}
