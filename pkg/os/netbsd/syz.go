package netbsd

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Radon10043/kia/pkg/image"
	"github.com/Radon10043/kia/pkg/proc"
)

// SyzBuildOpts configures NetBSD syzkaller target cross-compilation on Linux.
type SyzBuildOpts struct {
	SourceDir    string
	ToolDir      string
	DestDir      string
	SyzkallerDir string
	Arch         string
	OutDir       string
	Jobs         int
	BuildSysroot bool
}

// BuildSyzTargetWithOpts cross-builds syzkaller/bin/netbsd_<arch>/{syz-execprog,
// syz-executor} on a Linux host using NetBSD's TOOLDIR and DESTDIR sysroot.
func (t *Platform) BuildSyzTargetWithOpts(ctx context.Context, r *proc.Runner, o SyzBuildOpts) error {
	if o.Arch == "" {
		o.Arch = "amd64"
	}
	if o.Jobs <= 0 {
		o.Jobs = 8
	}
	if !isRegularFile(filepath.Join(o.SyzkallerDir, "Makefile")) {
		return proc.UsageError("%q is not a syzkaller source tree (missing Makefile)", o.SyzkallerDir)
	}
	syzAbs, err := realPathAbs(o.SyzkallerDir)
	if err != nil {
		return err
	}

	srcDir := o.SourceDir
	if srcDir != "" {
		if abs, err := realPathAbs(srcDir); err == nil {
			srcDir = abs
		}
	}

	toolDir, destDir := ResolveToolsAndDest(srcDir, o.ToolDir, o.DestDir, o.Arch, true)
	if toolDir == "" {
		return proc.UsageError(
			"NetBSD cross C++ compiler not found under %q or sibling ../tools; build with 'kia build netbsd --tools --distribution' or pass --tooldir and --destdir",
			filepath.Join(srcDir, "build", "tools"),
		)
	}
	if destDir == "" {
		return proc.UsageError(
			"NetBSD sysroot (usr/include) not found under %q or sibling ../dest; build with 'kia build netbsd --distribution' or pass --destdir",
			filepath.Join(srcDir, "build", "dest"),
		)
	}

	crossCC, crossCXX := ResolveCrossCompilers(toolDir, o.Arch)
	if r != nil && !r.DryRun {
		fmt.Fprintf(r.Stdout, "[build-binary] TOOLDIR=%s\n[build-binary] DESTDIR=%s\n[build-binary] CXX=%s\n",
			toolDir, destDir, crossCXX)
	}

	stageDir := filepath.Join(os.TempDir(), "kia-netbsd-sysroot-stage")
	if r == nil || !r.DryRun {
		stageDir, err = os.MkdirTemp("", "kia-netbsd-sysroot-*")
		if err != nil {
			return fmt.Errorf("create staging dir: %w", err)
		}
		defer os.RemoveAll(stageDir)
		if err := os.Symlink(toolDir, filepath.Join(stageDir, "tools")); err != nil {
			return err
		}
		if err := os.Symlink(destDir, filepath.Join(stageDir, "dest")); err != nil {
			return err
		}
	}

	env := []string{
		"SOURCEDIR=" + stageDir,
		"SOURCEDIR_NETBSD=" + stageDir,
	}
	if strings.HasSuffix(crossCXX, "clang++") {
		env = append(env,
			fmt.Sprintf("SYZ_CC_netbsd_%s=%s", o.Arch, crossCC),
			fmt.Sprintf("SYZ_CXX_netbsd_%s=%s", o.Arch, crossCXX),
		)
	}

	makeArgs := []string{
		"-C", syzAbs,
		fmt.Sprintf("-j%d", o.Jobs),
		"TARGETOS=netbsd",
		"TARGETARCH=" + o.Arch,
		"TARGETVMARCH=" + o.Arch,
		"SOURCEDIR=" + stageDir,
		"execprog", "executor",
	}

	if err := r.Run(ctx, proc.CmdSpec{
		Name: "make",
		Args: makeArgs,
		Env:  env,
	}); err != nil {
		return err
	}
	if r != nil && r.DryRun {
		return nil
	}

	targetName := "netbsd_" + o.Arch
	builtDir := filepath.Join(syzAbs, "bin", targetName)
	for _, bin := range []string{"syz-executor", "syz-execprog"} {
		p := filepath.Join(builtDir, bin)
		if !isRegularFile(p) {
			return fmt.Errorf("%s is missing in %s", bin, builtDir)
		}
		ok, elfErr := image.IsELF(p)
		if elfErr != nil || !ok {
			return fmt.Errorf("%s is not a valid ELF file", p)
		}
	}

	if o.OutDir != "" {
		outAbs, err := realPathAbs(o.OutDir)
		if err != nil {
			return err
		}
		syzBinAbs, _ := realPathAbs(filepath.Join(syzAbs, "bin"))
		if outAbs != syzBinAbs {
			dstDir := filepath.Join(outAbs, targetName)
			if err := os.RemoveAll(dstDir); err != nil {
				return err
			}
			if err := copyDirFlat(builtDir, dstDir); err != nil {
				return err
			}
			fmt.Fprintf(r.Stdout, "[build-binary] %s is ready\n", dstDir)
			return nil
		}
	}
	fmt.Fprintf(r.Stdout, "[build-binary] %s is ready\n", builtDir)
	return nil
}

func copyDirFlat(srcDir, dstDir string) error {
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		src := filepath.Join(srcDir, entry.Name())
		dst := filepath.Join(dstDir, entry.Name())
		info, err := entry.Info()
		if err != nil {
			return err
		}
		in, err := os.Open(src)
		if err != nil {
			return err
		}
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
		if err != nil {
			_ = in.Close()
			return err
		}
		_, copyErr := io.Copy(out, in)
		_ = in.Close()
		closeErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return nil
}
