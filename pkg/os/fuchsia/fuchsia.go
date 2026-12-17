package fuchsia

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

// Platform implements platform.Platform and platform.SyzTargetBuilder for Fuchsia.
type Platform struct{}

// Name returns the CLI target OS identifier.
func (t *Platform) Name() string { return "fuchsia" }

// DefaultPorts returns default forwarded host ports for Fuchsia QEMU VMs.
func (t *Platform) DefaultPorts() platform.Ports {
	return platform.Ports{
		SSH:     38241,
		QMP:     38242,
		Monitor: 38243,
	}
}

// DefaultPaths resolves default Fuchsia kernel, config, disk image, SSH key,
// repro, and syzkaller paths under ws.DataRoot().
func (t *Platform) DefaultPaths(ws workspace.Workspace) platform.Paths {
	kernelDir := ws.KernelDir("fuchsia")
	outDir := ResolveOutDir(kernelDir, "", "x64")
	return platform.Paths{
		KernelDir:    kernelDir,
		ConfigFile:   ws.ConfigDir("fuchsia", "fuchsia.toml"),
		ImagePath:    ResolveDiskImage(ws, outDir, "x64"),
		SSHKey:       ResolveSSHKey(ws, outDir),
		ReproDir:     ws.ReproDir(),
		SyzkallerDir: ws.SyzkallerDir(),
	}
}

// ArchInfo holds normalized Fuchsia architecture identifiers across GN boards,
// QEMU system binaries, syzkaller, and Clang cross-compilation targets.
type ArchInfo struct {
	Board       string // x64, arm64, riscv64
	QEMU        string // x86_64, aarch64, riscv64
	Syz         string // amd64, arm64, riscv64
	ClangArch   string // x86_64, aarch64, riscv64
	ClangTarget string // x86_64-unknown-fuchsia, ...
	SerialOpt   string // kernel.serial=...
}

// NormalizeArch converts x64/x86_64/amd64, arm64/aarch64, or riscv64 into
// canonical Fuchsia architecture identifiers.
func NormalizeArch(raw string) (ArchInfo, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "x64", "x86_64", "amd64":
		return ArchInfo{
			Board:       "x64",
			QEMU:        "x86_64",
			Syz:         "amd64",
			ClangArch:   "x86_64",
			ClangTarget: "x86_64-unknown-fuchsia",
			SerialOpt:   "kernel.serial=legacy",
		}, nil
	case "arm64", "aarch64":
		return ArchInfo{
			Board:       "arm64",
			QEMU:        "aarch64",
			Syz:         "arm64",
			ClangArch:   "aarch64",
			ClangTarget: "aarch64-unknown-fuchsia",
			SerialOpt:   "kernel.serial=pl011",
		}, nil
	case "riscv64", "riscv":
		return ArchInfo{
			Board:       "riscv64",
			QEMU:        "riscv64",
			Syz:         "riscv64",
			ClangArch:   "riscv64",
			ClangTarget: "riscv64-unknown-fuchsia",
			SerialOpt:   "kernel.serial=ns8250",
		}, nil
	default:
		return ArchInfo{}, proc.UsageError("unsupported Fuchsia architecture %q (expected x64/x86_64/amd64, arm64/aarch64, or riscv64)", raw)
	}
}

// HostPrebuiltTag returns Fuchsia's host prebuilt directory suffix (e.g. linux-x64).
func HostPrebuiltTag() string {
	switch runtime.GOARCH {
	case "arm64":
		return "linux-arm64"
	default:
		return "linux-x64"
	}
}

// HostOutSubdir returns Fuchsia's host tool output subdirectory (e.g. host_x64).
func HostOutSubdir() string {
	switch runtime.GOARCH {
	case "arm64":
		return "host_arm64"
	default:
		return "host_x64"
	}
}

// ResolveOutDir locates the Fuchsia GN output directory given source root,
// optional explicit -outdir, and board name (x64, arm64, riscv64).
func ResolveOutDir(srcDir, explicitOutDir, board string) string {
	if board == "" {
		board = "x64"
	}
	if explicitOutDir != "" {
		if filepath.IsAbs(explicitOutDir) {
			return explicitOutDir
		}
		if srcDir != "" {
			return filepath.Join(srcDir, explicitOutDir)
		}
		return explicitOutDir
	}
	if srcDir == "" {
		return ""
	}
	boardOut := filepath.Join(srcDir, "out", board)
	if isDir(boardOut) {
		return boardOut
	}
	if raw, err := os.ReadFile(filepath.Join(srcDir, ".fx-build-dir")); err == nil {
		rel := strings.TrimSpace(string(raw))
		if rel != "" {
			cand := rel
			if !filepath.IsAbs(cand) {
				cand = filepath.Join(srcDir, rel)
			}
			if isDir(cand) {
				return cand
			}
		}
	}
	defOut := filepath.Join(srcDir, "out", "default")
	if isDir(defOut) {
		return defOut
	}
	return boardOut
}

type fuchsiaImageEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Type string `json:"type"`
	CPU  string `json:"cpu"`
}

func readImagesJSON(outDir string) []fuchsiaImageEntry {
	if outDir == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(outDir, "images.json"))
	if err != nil {
		return nil
	}
	var entries []fuchsiaImageEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil
	}
	return entries
}

// ResolveKernelELF locates the best unstripped Zircon kernel ELF across modern
// mainline (lk_debug_level_2/0 vmzircon), release branches (vmzircon/physzircon),
// staged syzkaller/obj/zircon.elf, and legacy zircon.elf layouts.
func ResolveKernelELF(outDir, board string, preferStaged bool) string {
	if outDir == "" {
		return ""
	}
	if board == "" {
		board = "x64"
	}
	staged := filepath.Join(outDir, "syzkaller", "obj", "zircon.elf")
	if preferStaged && isRegularFile(staged) {
		return staged
	}

	cands := []string{
		// Mainline (lk_debug_level_2 = eng with DEBUG_ASSERT, lk_debug_level_0 = user/userdebug)
		filepath.Join(outDir, fmt.Sprintf("kernel_%s.lk_debug_level_2-kasan-sancov", board), "vmzircon.with-tests"),
		filepath.Join(outDir, fmt.Sprintf("kernel_%s.lk_debug_level_2-sancov", board), "vmzircon.with-tests"),
		filepath.Join(outDir, fmt.Sprintf("kernel_%s.lk_debug_level_2-kasan", board), "vmzircon.with-tests"),
		filepath.Join(outDir, fmt.Sprintf("kernel_%s.lk_debug_level_2", board), "vmzircon.with-tests"),
		filepath.Join(outDir, fmt.Sprintf("kernel_%s.lk_debug_level_2-kasan-sancov", board), "vmzircon"),
		filepath.Join(outDir, fmt.Sprintf("kernel_%s.lk_debug_level_2-kasan", board), "vmzircon"),
		filepath.Join(outDir, fmt.Sprintf("kernel_%s.lk_debug_level_2", board), "vmzircon"),
		filepath.Join(outDir, fmt.Sprintf("kernel_%s.lk_debug_level_0-kasan-sancov", board), "vmzircon"),
		filepath.Join(outDir, fmt.Sprintf("kernel_%s.lk_debug_level_0-sancov", board), "vmzircon"),
		filepath.Join(outDir, fmt.Sprintf("kernel_%s.lk_debug_level_0-kasan", board), "vmzircon"),
		filepath.Join(outDir, fmt.Sprintf("kernel_%s.lk_debug_level_0", board), "vmzircon"),
		// Releases f30 / f29
		filepath.Join(outDir, fmt.Sprintf("kernel_%s-kasan-sancov", board), "vmzircon"),
		filepath.Join(outDir, fmt.Sprintf("kernel_%s-sancov", board), "vmzircon"),
		filepath.Join(outDir, fmt.Sprintf("kernel_%s-kasan", board), "vmzircon"),
		filepath.Join(outDir, fmt.Sprintf("kernel_%s", board), "vmzircon"),
		// Releases f28 / f27
		filepath.Join(outDir, fmt.Sprintf("kernel_%s-kasan-sancov", board), "physzircon"),
		filepath.Join(outDir, fmt.Sprintf("kernel_%s-sancov", board), "physzircon"),
		filepath.Join(outDir, fmt.Sprintf("kernel_%s-kasan", board), "physzircon"),
		filepath.Join(outDir, fmt.Sprintf("kernel_%s", board), "physzircon"),
		// Legacy zircon.elf layouts
		filepath.Join(outDir, fmt.Sprintf("kernel_%s-kasan", board), "zircon.elf"),
		filepath.Join(outDir, fmt.Sprintf("kernel_%s", board), "zircon.elf"),
		filepath.Join(outDir, fmt.Sprintf("kernel_%s-kasan", board), "obj", "zircon", "kernel", "zircon.elf"),
		filepath.Join(outDir, fmt.Sprintf("kernel_%s", board), "obj", "zircon", "kernel", "zircon.elf"),
	}
	if !preferStaged {
		cands = append(cands, staged)
	}
	for _, c := range cands {
		if isRegularFile(c) {
			return c
		}
	}
	return staged
}

// ResolveBootKernel locates the QEMU boot kernel shim (linux-x86-boot-shim.bin,
// qemu-boot-shim.bin, or legacy multiboot.bin) inside outDir.
func ResolveBootKernel(outDir, board string, preferStaged bool) string {
	if outDir == "" {
		return ""
	}
	if board == "" {
		board = "x64"
	}
	staged := filepath.Join(outDir, "syzkaller", "kernel")
	if preferStaged && isRegularFile(staged) {
		return staged
	}

	// Prefer images.json entry named "qemu-kernel" when present.
	for _, entry := range readImagesJSON(outDir) {
		if entry.Name == "qemu-kernel" && entry.Path != "" {
			cand := filepath.Join(outDir, entry.Path)
			if isRegularFile(cand) {
				return cand
			}
		}
	}

	var cands []string
	// Product bundle system_a shims.
	for _, shimName := range []string{"linux-x86-boot-shim.bin", "qemu-boot-shim.bin", "multiboot.bin"} {
		matches, _ := filepath.Glob(filepath.Join(outDir, "obj", "products", "*", "product_bundle."+board, "product_bundle", "system_a", shimName))
		sort.Strings(matches)
		cands = append(cands, matches...)
	}
	cands = append(cands,
		filepath.Join(outDir, "kernel.phys_"+board, "linux-x86-boot-shim.bin"),
		filepath.Join(outDir, "kernel.phys_"+board, "qemu-boot-shim.bin"),
		filepath.Join(outDir, "linux-x86-boot-shim.bin"),
		filepath.Join(outDir, "qemu-boot-shim.bin"),
		filepath.Join(outDir, "multiboot.bin"),
	)
	if !preferStaged {
		cands = append(cands, staged)
	}
	for _, c := range cands {
		if isRegularFile(c) {
			return c
		}
	}
	return staged
}

// ResolveRawZBI locates the assembled product fuchsia.zbi (before SSH key injection).
func ResolveRawZBI(outDir, board string) string {
	if outDir == "" {
		return ""
	}
	if board == "" {
		board = "x64"
	}
	for _, entry := range readImagesJSON(outDir) {
		if entry.Name == "zircon-a" && entry.Type == "zbi" && entry.Path != "" {
			cand := filepath.Join(outDir, entry.Path)
			if isRegularFile(cand) {
				return cand
			}
		}
	}
	matches, _ := filepath.Glob(filepath.Join(outDir, "obj", "products", "*", "product_bundle."+board, "product_bundle", "system_a", "fuchsia.zbi"))
	sort.Strings(matches)
	cands := append(matches,
		filepath.Join(outDir, "fuchsia.zbi"),
		filepath.Join(outDir, "obj", "build", "images", "fuchsia", "fuchsia", "fuchsia.zbi"),
	)
	for _, c := range cands {
		if isRegularFile(c) {
			return c
		}
	}
	return filepath.Join(outDir, "fuchsia.zbi")
}

// ResolveBootZBI locates the SSH-enabled ZBI (fuchsia-ssh.zbi) or falls back to raw fuchsia.zbi.
func ResolveBootZBI(ws workspace.Workspace, outDir, board string) string {
	cands := []string{}
	if outDir != "" {
		cands = append(cands,
			filepath.Join(outDir, "syzkaller", "fuchsia-ssh.zbi"),
			filepath.Join(outDir, "fuchsia-ssh.zbi"),
		)
	}
	if ws.Root != "" {
		cands = append(cands, ws.ImageDir("fuchsia", "fuchsia-ssh.zbi"))
	}
	for _, c := range cands {
		if isRegularFile(c) {
			return c
		}
	}
	if raw := ResolveRawZBI(outDir, board); isRegularFile(raw) {
		return raw
	}
	if outDir != "" {
		return filepath.Join(outDir, "syzkaller", "fuchsia-ssh.zbi")
	}
	return ws.ImageDir("fuchsia", "fuchsia-ssh.zbi")
}

// ResolveRawBlockImage locates the sparse Fxfs or legacy FVM block image produced by fx build.
// Returns (path, kind) where kind is "fxfs-sparse", "fxfs", or "fvm".
func ResolveRawBlockImage(outDir, board string) (string, string) {
	if outDir == "" {
		return "", ""
	}
	if board == "" {
		board = "x64"
	}
	for _, entry := range readImagesJSON(outDir) {
		if entry.Path == "" {
			continue
		}
		cand := filepath.Join(outDir, entry.Path)
		if !isRegularFile(cand) {
			continue
		}
		switch entry.Name {
		case "fuchsia.fxfs_sparse":
			return cand, "fxfs-sparse"
		case "fxfs", "fuchsia.fxfs":
			if strings.HasSuffix(cand, ".sparse.blk") {
				return cand, "fxfs-sparse"
			}
			return cand, "fxfs"
		case "fvm.blk", "storage-full":
			return cand, "fvm"
		}
	}

	sparseMatches, _ := filepath.Glob(filepath.Join(outDir, "obj", "products", "*", "product_bundle."+board, "product_bundle", "system_a", "fxfs.sparse.blk"))
	sort.Strings(sparseMatches)
	for _, m := range sparseMatches {
		if isRegularFile(m) {
			return m, "fxfs-sparse"
		}
	}
	fxfsMatches, _ := filepath.Glob(filepath.Join(outDir, "obj", "products", "*", "product_bundle."+board, "product_bundle", "system_a", "fxfs.blk"))
	sort.Strings(fxfsMatches)
	for _, m := range fxfsMatches {
		if isRegularFile(m) {
			return m, "fxfs"
		}
	}
	fvmCands := []string{
		filepath.Join(outDir, "obj", "build", "images", "fuchsia", "fuchsia", "fvm.blk"),
		filepath.Join(outDir, "fvm.blk"),
	}
	for _, c := range fvmCands {
		if isRegularFile(c) {
			return c, "fvm"
		}
	}
	return "", ""
}

// ResolveDiskImage locates the ready-to-boot raw Fxfs or FVM disk image.
func ResolveDiskImage(ws workspace.Workspace, outDir, board string) string {
	cands := []string{}
	if outDir != "" {
		cands = append(cands,
			filepath.Join(outDir, "syzkaller", "fxfs.blk"),
			filepath.Join(outDir, "syzkaller", "fvm.blk"),
		)
	}
	if ws.Root != "" {
		cands = append(cands,
			ws.ImageDir("fuchsia", "fxfs.blk"),
			ws.ImageDir("fuchsia", "fvm.blk"),
		)
	}
	for _, c := range cands {
		if isRegularFile(c) {
			return c
		}
	}
	if ws.Root != "" {
		return ws.ImageDir("fuchsia", "fxfs.blk")
	}
	if outDir != "" {
		return filepath.Join(outDir, "syzkaller", "fxfs.blk")
	}
	return ""
}

// ResolveSSHKey locates the private SSH key used to connect to the Fuchsia guest.
func ResolveSSHKey(ws workspace.Workspace, outDir string) string {
	cands := []string{}
	if outDir != "" {
		cands = append(cands,
			filepath.Join(outDir, "syzkaller", "fuchsia.priv"),
			filepath.Join(outDir, "syzkaller", "fuchsia.id_ed25519"),
			filepath.Join(outDir, "syzkaller", "fuchsia.id_rsa"),
		)
	}
	if ws.Root != "" {
		cands = append(cands,
			ws.ImageDir("fuchsia", "fuchsia.priv"),
			ws.ImageDir("fuchsia", "fuchsia.id_ed25519"),
			ws.ImageDir("fuchsia", "fuchsia.id_rsa"),
		)
	}
	for _, c := range cands {
		if isRegularFile(c) {
			return c
		}
	}
	if ws.Root != "" {
		return ws.ImageDir("fuchsia", "fuchsia.priv")
	}
	if outDir != "" {
		return filepath.Join(outDir, "syzkaller", "fuchsia.priv")
	}
	return ""
}

// ResolvePrebuiltTool finds Fuchsia host/prebuilt tools (clang, llvm-objcopy,
// qemu-system-*, simg2img, zbi, fvm, symbolizer, ffx) inside the Fuchsia tree
// first, then falls back to PATH.
func ResolvePrebuiltTool(srcDir, outDir, name string) string {
	hostTag := HostPrebuiltTag()
	hostOut := HostOutSubdir()
	var cands []string

	if outDir != "" {
		cands = append(cands, filepath.Join(outDir, hostOut, name))
	}
	if srcDir != "" {
		switch {
		case name == "clang" || name == "clang++" || name == "llvm-objcopy" || name == "llvm-symbolizer":
			cands = append(cands, filepath.Join(srcDir, "prebuilt", "third_party", "clang", hostTag, "bin", name))
		case strings.HasPrefix(name, "qemu-system-"):
			cands = append(cands, filepath.Join(srcDir, "prebuilt", "third_party", "qemu", hostTag, "bin", name))
		case name == "simg2img":
			cands = append(cands,
				filepath.Join(srcDir, "prebuilt", "third_party", "libsparse", "bin", "simg2img"),
				filepath.Join(srcDir, "prebuilt", "third_party", "android", hostTag, "bin", "simg2img"),
			)
		case name == "jiri":
			cands = append(cands, filepath.Join(srcDir, ".jiri_root", "bin", "jiri"))
		case name == "fx":
			cands = append(cands, filepath.Join(srcDir, "scripts", "fx"))
		}
	}

	for _, c := range cands {
		if isExecutableFile(c) {
			return c
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return ""
}

// ResolveSysroot locates the compiled Zircon C sysroot (include/ + lib/) under outDir.
func ResolveSysroot(outDir, board string) string {
	if outDir == "" {
		return ""
	}
	if board == "" {
		board = "x64"
	}
	cands := []string{
		filepath.Join(outDir, "gen", "zircon", "public", "sysroot"),
		filepath.Join(outDir, board+"-novariant", "gen", "zircon", "public", "sysroot"),
		filepath.Join(outDir, "regenerator_outputs", "fuchsia_platform_sysroot", "sysroot"),
		filepath.Join(outDir, "regenerator_outputs", "fuchsia_in_tree_idk", "arch", board, "sysroot"),
		filepath.Join(outDir, "zircon_toolchain", "obj", "zircon", "public", "sysroot", "sysroot"),
	}
	for _, c := range cands {
		if isDir(filepath.Join(c, "include")) && isDir(filepath.Join(c, "lib")) {
			return c
		}
	}
	return ""
}

// BuildSyzTarget lazily builds host-side Fuchsia syz-execprog (`bin/fuchsia_<arch>/syz-execprog`).
// Fuchsia uses HostFuzzer=true in syzkaller: syz-execprog runs on the Linux host and
// invokes the guest syz-executor (built inside Fuchsia via //src/testing/fuzzing/syzkaller) over SSH.
func (t *Platform) BuildSyzTarget(ctx context.Context, r *proc.Runner, syzDir, syzArch string, jobs int) error {
	if syzArch == "" {
		syzArch = "amd64"
	}
	if jobs <= 0 {
		jobs = 8
	}
	return r.Run(ctx, proc.CmdSpec{
		Name: "make",
		Args: []string{
			"-C", syzDir,
			"TARGETOS=fuchsia",
			"TARGETARCH=" + syzArch,
			"generate", "execprog",
			fmt.Sprintf("-j%d", jobs),
		},
	})
}

// DoctorChecks inspects host prerequisites and Fuchsia workspace readiness.
func (t *Platform) DoctorChecks(ws workspace.Workspace) []platform.DoctorCheck {
	paths := t.DefaultPaths(ws)
	outDir := ResolveOutDir(paths.KernelDir, "", "x64")

	var checks []platform.DoctorCheck
	addTool := func(name, bin string, required bool, hint string) {
		if p := ResolvePrebuiltTool(paths.KernelDir, outDir, bin); p != "" {
			checks = append(checks, platform.DoctorCheck{
				Scope:  "fuchsia",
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
			Scope:  "fuchsia",
			Name:   name,
			Status: st,
			Detail: fmt.Sprintf("%s not found in Fuchsia prebuilts or PATH", bin),
			Hint:   hint,
		})
	}

	addTool("qemu", "qemu-system-x86_64", false, "install qemu-system-x86 or use Fuchsia prebuilt QEMU")
	if qemu.KVMAvailable("x86_64") {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "fuchsia",
			Name:   "kvm",
			Status: platform.DoctorOK,
			Detail: "/dev/kvm readable and writable",
		})
	} else {
		checks = append(checks, platform.DoctorCheck{
			Scope:  "fuchsia",
			Name:   "kvm",
			Status: platform.DoctorWarn,
			Detail: "/dev/kvm not accessible",
			Hint:   "Fuchsia VMs will fall back to TCG emulation unless /dev/kvm is granted",
		})
	}

	addTool("ssh-keygen", "ssh-keygen", false, "install openssh-client for SSH key generation in kia create-image fuchsia")
	addTool("clang", "clang", false, "needed for cross-compiling standalone Zircon C/C++ reproducers (or use Fuchsia prebuilt clang)")
	addTool("llvm-objcopy", "llvm-objcopy", false, "used to decompress ZSTD DWARF sections in zircon.elf for syz-symbolize")

	checkPath := func(name, p string, expectDir bool, hint string) {
		ok := false
		if expectDir {
			ok = isDir(p)
		} else {
			ok = isRegularFile(p)
		}
		if ok {
			checks = append(checks, platform.DoctorCheck{
				Scope:  "fuchsia",
				Name:   name,
				Status: platform.DoctorOK,
				Detail: p,
			})
		} else {
			checks = append(checks, platform.DoctorCheck{
				Scope:  "fuchsia",
				Name:   name,
				Status: platform.DoctorWarn,
				Detail: fmt.Sprintf("missing (%s)", p),
				Hint:   hint,
			})
		}
	}

	checkPath("config", paths.ConfigFile, false, "check config/fuchsia/fuchsia.toml in repository")
	checkPath("source", filepath.Join(paths.KernelDir, "scripts", "fx"), false, "checkout Fuchsia into "+paths.KernelDir+" or pass -sourcedir")
	checkPath("zircon-elf", ResolveKernelELF(outDir, "x64", true), false, "build Fuchsia with: kia build fuchsia")
	checkPath("boot-kernel", ResolveBootKernel(outDir, "x64", true), false, "build and stage artifacts with: kia build fuchsia / kia create-image fuchsia")
	checkPath("zbi", ResolveBootZBI(ws, outDir, "x64"), false, "inject SSH key into ZBI with: kia create-image fuchsia")
	checkPath("disk-image", paths.ImagePath, false, "stage fxfs.blk/fvm.blk with: kia create-image fuchsia")
	checkPath("ssh-key", paths.SSHKey, false, "generate SSH keypair with: kia create-image fuchsia")
	checkPath("syzkaller", filepath.Join(paths.SyzkallerDir, "Makefile"), false, "clone syzkaller into "+paths.SyzkallerDir+" or pass -syzkaller")

	return checks
}

// RegisterCommands attaches all Fuchsia subcommands to the shared action verbs.
func (t *Platform) RegisterCommands(rt *platform.Runtime, actions *platform.ActionCommands) {
	if actions.Build != nil {
		actions.Build.AddCommand(t.newBuildCommand(rt))
	}
	if actions.CreateImage != nil {
		actions.CreateImage.AddCommand(t.newCreateImageCommand(rt))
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

func isRegularFile(path string) bool {
	if path == "" {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

func isExecutableFile(path string) bool {
	if path == "" {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && !st.IsDir() && (st.Mode().Perm()&0o111 != 0)
}

func isDir(path string) bool {
	if path == "" {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

func realPathAbs(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved, nil
	}
	return abs, nil
}

func copyFileSimple(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
