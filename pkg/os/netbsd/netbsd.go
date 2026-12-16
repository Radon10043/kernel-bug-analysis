package netbsd

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/qemu"
	"github.com/Radon10043/kia/pkg/workspace"
	"github.com/spf13/cobra"
)

func init() {
	platform.Register(&Platform{})
}

// Target implements platform.Platform and platform.SyzTargetBuilder for NetBSD.
type Platform struct{}

// Name returns the CLI target OS identifier.
func (t *Platform) Name() string { return "netbsd" }

// DefaultPorts returns default forwarded host ports for NetBSD VMs.
func (t *Platform) DefaultPorts() platform.Ports {
	return platform.Ports{
		SSH:     47331,
		QMP:     47332,
		Monitor: 47333,
	}
}

// DefaultPaths resolves default NetBSD kernel, config, QCOW2 image, SSH key,
// repro, and syzkaller paths under ws.DataRoot().
func (t *Platform) DefaultPaths(ws workspace.Workspace) platform.Paths {
	return platform.Paths{
		KernelDir:    ws.KernelDir("netbsd"),
		ConfigFile:   ws.ConfigDir("netbsd", "netbsd.config"),
		ImagePath:    ws.ImageDir("netbsd", "netbsd.qcow2"),
		SSHKey:       ws.ImageDir("netbsd", "netbsd.id_rsa"),
		ReproDir:     ws.ReproDir(),
		SyzkallerDir: ws.SyzkallerDir(),
	}
}

// ArchTriple returns NetBSD's GNU cross-compiler target triple for arch.
func ArchTriple(arch string) string {
	arch = strings.TrimSpace(arch)
	if arch == "" || arch == "amd64" || arch == "x86_64" {
		return "x86_64--netbsd"
	}
	return arch + "--netbsd"
}

// ResolveCrossCompilers returns (cc, cxx) executable paths inside tooldir/bin
// for the given NetBSD arch (preferring GCC over Clang, matching upstream).
func ResolveCrossCompilers(tooldir, arch string) (cc, cxx string) {
	if tooldir == "" {
		return "", ""
	}
	triple := ArchTriple(arch)
	bindir := filepath.Join(tooldir, "bin")
	gxx := filepath.Join(bindir, triple+"-g++")
	gcc := filepath.Join(bindir, triple+"-gcc")
	if isExecutableFile(gxx) {
		if isExecutableFile(gcc) {
			return gcc, gxx
		}
		return gxx, gxx
	}
	clangxx := filepath.Join(bindir, triple+"-clang++")
	clang := filepath.Join(bindir, triple+"-clang")
	if isExecutableFile(clangxx) {
		if isExecutableFile(clang) {
			return clang, clangxx
		}
		return clangxx, clangxx
	}
	if isExecutableFile(gcc) {
		return gcc, ""
	}
	if isExecutableFile(clang) {
		return clang, ""
	}
	return "", ""
}

// HasSysroot reports whether destdir contains a populated NetBSD usr/include tree.
func HasSysroot(destdir string) bool {
	if destdir == "" {
		return false
	}
	st, err := os.Stat(filepath.Join(destdir, "usr", "include"))
	return err == nil && st.IsDir()
}

// ResolveToolsAndDest locates NetBSD cross-tools (TOOLDIR) and sysroot (DESTDIR)
// checking explicit paths first, then <src>/build/{tools,dest}, <src>/{tools,dest},
// and sibling <src>/../{tools,dest}.
func ResolveToolsAndDest(src, explicitTools, explicitDest, arch string, requireCXX bool) (tooldir, destdir string) {
	toolCands := []string{
		explicitTools,
		filepath.Join(src, "build", "tools"),
		filepath.Join(src, "tools"),
		filepath.Join(filepath.Dir(src), "tools"),
	}
	for _, cand := range toolCands {
		if cand == "" {
			continue
		}
		cc, cxx := ResolveCrossCompilers(cand, arch)
		if (requireCXX && cxx != "") || (!requireCXX && (cc != "" || cxx != "")) {
			if abs, err := realPathAbs(cand); err == nil {
				tooldir = abs
			} else {
				tooldir = cand
			}
			break
		}
	}

	destCands := []string{
		explicitDest,
		filepath.Join(src, "build", "dest"),
		filepath.Join(src, "dest"),
		filepath.Join(filepath.Dir(src), "dest"),
	}
	for _, cand := range destCands {
		if HasSysroot(cand) {
			if abs, err := realPathAbs(cand); err == nil {
				destdir = abs
			} else {
				destdir = cand
			}
			break
		}
	}
	return tooldir, destdir
}

// ResolveNetBSDBinary locates a compiled `netbsd` kernel binary from either a
// direct file path or a build/source directory.
func ResolveNetBSDBinary(path, arch string) string {
	if arch == "" {
		arch = "amd64"
	}
	if isRegularFile(path) {
		return path
	}
	cands := []string{
		filepath.Join(path, "netbsd"),
		filepath.Join(path, "build", "obj", "netbsd"),
		filepath.Join(path, "obj", "netbsd"),
	}
	patterns := []string{
		filepath.Join(path, "sys", "arch", arch, "compile", "*", "netbsd"),
		filepath.Join(path, "sys", "arch", arch, "compile", "obj", "*", "netbsd"),
		filepath.Join(path, "build", "obj", "sys", "arch", arch, "compile", "*", "netbsd"),
	}
	for _, pat := range patterns {
		matches, _ := filepath.Glob(pat)
		sort.Strings(matches)
		cands = append(cands, matches...)
	}
	for _, cand := range cands {
		if isRegularFile(cand) {
			return cand
		}
	}
	return filepath.Join(path, "netbsd")
}

// ResolveGDBDir locates the directory containing `netbsd.gdb` under srcDir
// (or from an explicit objArg path). If objArg is a regular file not named
// `netbsd.gdb`, creates a symlink inside tmpDir.
func ResolveGDBDir(objArg, srcDir, arch, tmpDir string) (string, error) {
	if arch == "" {
		arch = "amd64"
	}
	if objArg != "" {
		st, err := os.Stat(objArg)
		if err != nil {
			return "", proc.UsageError("kernel obj path %q does not exist", objArg)
		}
		if st.IsDir() {
			return realPathAbs(objArg)
		}
		realFile, err := realPathAbs(objArg)
		if err != nil {
			return "", err
		}
		if filepath.Base(realFile) == "netbsd.gdb" {
			return filepath.Dir(realFile), nil
		}
		linkDir := filepath.Join(tmpDir, "obj")
		if err := os.MkdirAll(linkDir, 0o755); err != nil {
			return "", err
		}
		if err := os.Symlink(realFile, filepath.Join(linkDir, "netbsd.gdb")); err != nil {
			return "", err
		}
		return linkDir, nil
	}

	directCands := []string{
		filepath.Join(srcDir, "build", "obj", "netbsd.gdb"),
		filepath.Join(srcDir, "obj", "netbsd.gdb"),
		filepath.Join(srcDir, "build", "obj", "sys", "arch", arch, "compile", "SYZKALLER", "netbsd.gdb"),
		filepath.Join(srcDir, "build", "obj", "sys", "arch", arch, "compile", "GENERIC", "netbsd.gdb"),
		filepath.Join(srcDir, "sys", "arch", arch, "compile", "obj", "SYZKALLER", "netbsd.gdb"),
		filepath.Join(srcDir, "sys", "arch", arch, "compile", "obj", "OMNISLASH", "netbsd.gdb"),
		filepath.Join(srcDir, "sys", "arch", arch, "compile", "obj", "GENERIC_SYZKALLER", "netbsd.gdb"),
		filepath.Join(srcDir, "sys", "arch", arch, "compile", "SYZKALLER", "netbsd.gdb"),
	}
	for _, cand := range directCands {
		if isRegularFile(cand) {
			realFile, err := realPathAbs(cand)
			if err != nil {
				return filepath.Dir(cand), nil
			}
			return filepath.Dir(realFile), nil
		}
	}

	searchRoots := []string{
		filepath.Join(srcDir, "build", "obj"),
		filepath.Join(srcDir, "sys", "arch", arch, "compile"),
	}
	for _, root := range searchRoots {
		if found := findFileBoundedDepth(root, "netbsd.gdb", 6); found != "" {
			if realFile, err := realPathAbs(found); err == nil {
				return filepath.Dir(realFile), nil
			}
			return filepath.Dir(found), nil
		}
	}
	return "", nil
}

func findFileBoundedDepth(root, targetName string, maxDepth int) string {
	st, err := os.Stat(root)
	if err != nil || !st.IsDir() {
		return ""
	}
	var found string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		if rel != "." {
			depth := strings.Count(rel, string(filepath.Separator)) + 1
			if d.IsDir() && depth >= maxDepth {
				return filepath.SkipDir
			}
		}
		if !d.IsDir() && d.Name() == targetName {
			found = p
			return fs.SkipAll
		}
		return nil
	})
	return found
}

// BuildSyzTarget satisfies platform.SyzTargetBuilder using default paths.
func (t *Platform) BuildSyzTarget(ctx context.Context, r *proc.Runner, syzDir, syzArch string, jobs int) error {
	return t.BuildSyzTargetWithOpts(ctx, r, SyzBuildOpts{
		SyzkallerDir: syzDir,
		Arch:         syzArch,
		Jobs:         jobs,
	})
}

// DoctorChecks inspects host prerequisites and NetBSD workspace readiness.
func (t *Platform) DoctorChecks(ws workspace.Workspace) []platform.DoctorCheck {
	paths := t.DefaultPaths(ws)
	var checks []platform.DoctorCheck

	addBin := func(name, bin string, required bool, hint string) {
		if p, err := exec.LookPath(bin); err == nil {
			checks = append(checks, platform.DoctorCheck{
				Scope:  "netbsd",
				Name:   name,
				Status: platform.DoctorOK,
				Detail: p,
			})
			return
		}
		st := platform.DoctorWarn
		if required {
			st = platform.DoctorFail
		}
		checks = append(checks, platform.DoctorCheck{
			Scope:  "netbsd",
			Name:   name,
			Status: st,
			Detail: fmt.Sprintf("%s not found in PATH", bin),
			Hint:   hint,
		})
	}

	addBin("qemu", "qemu-system-x86_64", true, "install QEMU x86_64 system package")
	addBin("qemu-img", "qemu-img", true, "install qemu-utils for QCOW2 overlays and image creation")
	if qemu.KVMAvailable("x86_64") {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "netbsd",
			Name:   "kvm",
			Status: platform.DoctorOK,
			Detail: "/dev/kvm readable and writable",
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "netbsd",
			Name:   "kvm",
			Status: platform.DoctorWarn,
			Detail: "/dev/kvm not accessible",
			Hint:   "VMs will fall back to TCG emulation unless /dev/kvm is granted",
		})
	}
	addBin("ssh-keygen", "ssh-keygen", false, "install openssh-client for create-image key generation")
	addBin("wget", "wget", false, "install wget for downloading NetBSD release ISOs")

	checkFile := func(name, p, hint string) {
		if _, err := os.Stat(p); err == nil {
			checks = append(checks, platform.DoctorCheck{
				Scope:  "netbsd",
				Name:   name,
				Status: platform.DoctorOK,
				Detail: p,
			})
		} else {
			checks = append(checks, platform.DoctorCheck{
				Scope:  "netbsd",
				Name:   name,
				Status: platform.DoctorWarn,
				Detail: fmt.Sprintf("missing (%s)", p),
				Hint:   hint,
			})
		}
	}

	checkFile("config", paths.ConfigFile, "check config/netbsd/netbsd.config in repository")
	checkFile("source", filepath.Join(paths.KernelDir, "build.sh"), "clone NetBSD src into "+paths.KernelDir)
	checkFile("kernel", ResolveNetBSDBinary(filepath.Join(paths.KernelDir, "build", "obj"), "amd64"), "build kernel with: kia build netbsd")
	checkFile("netbsd.gdb", filepath.Join(paths.KernelDir, "build", "obj", "netbsd.gdb"), "build debug symbols with: kia build netbsd")
	checkFile("image", paths.ImagePath, "create NetBSD image with: kia create-image netbsd -image-version 10.1")
	checkFile("ssh-key", paths.SSHKey, "create NetBSD image and key with: kia create-image netbsd -image-version 10.1")
	checkFile("syzkaller", filepath.Join(paths.SyzkallerDir, "Makefile"), "clone syzkaller into "+paths.SyzkallerDir+" or pass -syzkaller")

	return checks
}

// RegisterCommands attaches all NetBSD subcommands to the shared action verbs.
func (t *Platform) RegisterCommands(rt *platform.Runtime, actions *platform.ActionCommands) {
	if actions.Build != nil {
		actions.Build.AddCommand(t.newBuildCommand(rt))
	}
	if actions.Install != nil {
		actions.Install.AddCommand(t.newInstallCommand(rt))
	}
	if actions.QEMU != nil {
		actions.QEMU.AddCommand(t.newQEMUCommand(rt))
	}
	if actions.Exec != nil {
		actions.Exec.AddCommand(t.newExecCommand(rt))
	}
	if actions.Symbolize != nil {
		actions.Symbolize.AddCommand(t.newSymbolizeCommand(rt))
	}
	if actions.Prog2C != nil {
		actions.Prog2C.AddCommand(t.newProg2CCommand(rt))
	}
	if actions.Extract != nil {
		actions.Extract.AddCommand(t.newExtractCommand(rt))
	}
	if actions.CreateImage != nil {
		actions.CreateImage.AddCommand(t.newCreateImageCommand(rt))
	}
	if actions.Crush != nil {
		actions.Crush.AddCommand(t.newCrushCommand(rt))
	}
}

func splitPositionalAndExtra(cmd *cobra.Command, args []string, maxPositional int) (positional, extra []string, err error) {
	dash := cmd.ArgsLenAtDash()
	if dash < 0 {
		positional = args
	} else {
		positional = args[:dash]
		extra = args[dash:]
	}
	if len(positional) > maxPositional {
		return nil, nil, proc.UsageError("expected at most %d positional argument(s) before --, got %d", maxPositional, len(positional))
	}
	return positional, extra, nil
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

func isRegularFile(p string) bool {
	if p == "" {
		return false
	}
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func isExecutableFile(p string) bool {
	if p == "" {
		return false
	}
	st, err := os.Stat(p)
	return err == nil && !st.IsDir() && (st.Mode().Perm()&0o111 != 0)
}
