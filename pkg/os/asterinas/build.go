package asterinas

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/pelletier/go-toml/v2"
	"github.com/spf13/cobra"
)

var (
	asterProfileRe    = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	asterFeatureTokRe = regexp.MustCompile(`^[A-Za-z0-9_/-]+$`)
	asterProfileLtoRe = regexp.MustCompile(`^profile\.[^.]+\.lto$`)
)

// BuildOpts holds all flags for `kia build asterinas`.
type BuildOpts struct {
	SourceDir      string
	Config         string
	Arch           string
	LogLevel       string
	Jobs           int
	VDSOLibraryDir string
	RustToolchain  string
}

// ParsedBuildConfig holds the validated effective settings parsed from asterinas.toml.
type ParsedBuildConfig struct {
	Arch               string
	RustToolchain      string
	LTO                bool
	KCOV               bool
	KASAN              bool
	OSTDStackPages     int
	Profile            string
	Features           []string
	NoDefaultFeatures  bool
	StripELF           bool
	LinuxX86LegacyBoot bool
	BootMethod         string
	BootProtocol       string
	GrubMkrescue       string
	KcmdArgs           []string
	OverrideConfigs    []string
}

func (t *Platform) newBuildCommand(rt *platform.Runtime) *cobra.Command {
	o := &BuildOpts{}
	cmd := &cobra.Command{
		Use:   "asterinas [flags]",
		Short: "Build Asterinas bzImage and unstripped vmlinux from an Asterinas TOML config",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return t.runBuild(cmd.Context(), rt, o)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"source": "sourcedir",
	}))
	fs.StringVar(&o.SourceDir, "sourcedir", "", "Asterinas source tree (alias: -source)")
	fs.StringVar(&o.Config, "config", "", "Asterinas TOML build config (default: config/asterinas/asterinas.toml)")
	fs.StringVar(&o.Arch, "arch", "", "target architecture override (x86_64)")
	fs.StringVar(&o.LogLevel, "log-level", "", "override kernel cmdline loglevel= (error|warn|info|debug|trace|off)")
	fs.IntVar(&o.Jobs, "jobs", 0, "max parallel Cargo build jobs (0 uses Cargo default)")
	fs.StringVar(&o.VDSOLibraryDir, "vdso-dir", "", "directory containing vdso_<arch>.so (auto-probes /root/linux_vdso, ~/linux_vdso, /usr/local/share/asterinas/vdso)")
	fs.StringVar(&o.RustToolchain, "rust-toolchain", "", "override Rust toolchain (otherwise uses rust_toolchain from TOML)")
	return cmd
}

// ParseBuildConfig strictly parses and validates an Asterinas TOML config file.
func ParseBuildConfig(cfgPath, archCLI, logLevelCLI string) (*ParsedBuildConfig, error) {
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", cfgPath, err)
	}
	var root map[string]any
	if err := toml.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("%s: invalid TOML syntax: %w", cfgPath, err)
	}
	if root == nil {
		root = map[string]any{}
	}

	topKeys := strSet("rust_toolchain", "lto", "kcov", "kasan", "arch", "instrumentation", "build", "boot", "grub")
	instrKeys := strSet("kcov", "kasan")
	buildKeys := strSet("profile", "features", "no_default_features", "strip_elf", "linux_x86_legacy_boot", "override_configs")
	bootKeys := strSet("method", "kcmd_args")
	grubKeys := strSet("boot_protocol", "grub_mkrescue")
	archScalarKeys := strSet("rust_toolchain", "lto", "kcov", "kasan", "ostd_task_stack_size_in_pages")
	archTableKeys := strSet("rust_toolchain", "lto", "kcov", "kasan", "ostd_task_stack_size_in_pages", "build", "boot", "grub")

	if unk := unknownKeys(root, topKeys); len(unk) > 0 {
		return nil, fmt.Errorf("%s: unknown top-level key(s): %s", cfgPath, strings.Join(unk, ", "))
	}

	instrTbl, err := asTable(root["instrumentation"], cfgPath, "[instrumentation]")
	if err != nil {
		return nil, err
	}
	if unk := unknownKeys(instrTbl, instrKeys); len(unk) > 0 {
		return nil, fmt.Errorf("%s: unknown [instrumentation] key(s): %s", cfgPath, strings.Join(unk, ", "))
	}
	for k := range instrKeys {
		if _, inTop := root[k]; inTop {
			if _, inSub := instrTbl[k]; inSub {
				return nil, fmt.Errorf("%s: '%s' specified both at top level and under [instrumentation]", cfgPath, k)
			}
		}
	}

	buildTbl, err := asTable(root["build"], cfgPath, "[build]")
	if err != nil {
		return nil, err
	}
	if unk := unknownKeys(buildTbl, buildKeys); len(unk) > 0 {
		return nil, fmt.Errorf("%s: unknown [build] key(s): %s", cfgPath, strings.Join(unk, ", "))
	}

	bootTbl, err := asTable(root["boot"], cfgPath, "[boot]")
	if err != nil {
		return nil, err
	}
	if unk := unknownKeys(bootTbl, bootKeys); len(unk) > 0 {
		return nil, fmt.Errorf("%s: unknown [boot] key(s): %s", cfgPath, strings.Join(unk, ", "))
	}

	grubTbl, err := asTable(root["grub"], cfgPath, "[grub]")
	if err != nil {
		return nil, err
	}
	if unk := unknownKeys(grubTbl, grubKeys); len(unk) > 0 {
		return nil, fmt.Errorf("%s: unknown [grub] key(s): %s", cfgPath, strings.Join(unk, ", "))
	}

	targetArchDefault := "x86_64"
	archTables := map[string]any{}
	if archVal, exists := root["arch"]; exists {
		switch av := archVal.(type) {
		case string:
			targetArchDefault = av
		case map[string]any:
			if unk := unknownKeys(av, strSet("x86_64")); len(unk) > 0 {
				return nil, fmt.Errorf("%s: unsupported [arch.*] table(s): %s", cfgPath, strings.Join(unk, ", "))
			}
			archTables = av
		default:
			return nil, fmt.Errorf("%s: 'arch' must be an architecture string or [arch.<name>] table(s)", cfgPath)
		}
	}

	arch := archCLI
	if arch == "" {
		arch = targetArchDefault
	}
	if arch != "x86_64" {
		return nil, fmt.Errorf("%s: Asterinas build supports ARCH=x86_64 (got '%s')", cfgPath, arch)
	}

	archCfg, err := asTable(archTables[arch], cfgPath, fmt.Sprintf("[arch.%s]", arch))
	if err != nil {
		return nil, err
	}
	if unk := unknownKeys(archCfg, archTableKeys); len(unk) > 0 {
		return nil, fmt.Errorf("%s: unknown [arch.%s] key(s): %s", cfgPath, arch, strings.Join(unk, ", "))
	}

	mergedTop := map[string]any{}
	for _, k := range []string{"rust_toolchain", "lto"} {
		if v, ok := root[k]; ok {
			mergedTop[k] = v
		}
	}
	for _, k := range []string{"kcov", "kasan"} {
		if v, ok := root[k]; ok {
			mergedTop[k] = v
		} else if v, ok := instrTbl[k]; ok {
			mergedTop[k] = v
		}
	}
	for k := range archScalarKeys {
		if v, ok := archCfg[k]; ok {
			mergedTop[k] = v
		}
	}

	mergedBuild := cloneMap(buildTbl)
	mergedBoot := cloneMap(bootTbl)
	mergedGrub := cloneMap(grubTbl)

	mergeSub := func(name string, allowed map[string]bool, dst map[string]any) error {
		rawSub, exists := archCfg[name]
		if !exists {
			return nil
		}
		sub, serr := asTable(rawSub, cfgPath, fmt.Sprintf("[arch.%s.%s]", arch, name))
		if serr != nil {
			return serr
		}
		if unk := unknownKeys(sub, allowed); len(unk) > 0 {
			return fmt.Errorf("%s: unknown [arch.%s.%s] key(s): %s", cfgPath, arch, name, strings.Join(unk, ", "))
		}
		if name == "build" {
			if subFeats, ok := sub["features"]; ok {
				if baseFeats, hasBase := dst["features"]; hasBase {
					a, err := parseFeatures(baseFeats, cfgPath, "build.features")
					if err != nil {
						return err
					}
					b, err := parseFeatures(subFeats, cfgPath, fmt.Sprintf("arch.%s.build.features", arch))
					if err != nil {
						return err
					}
					for k, v := range sub {
						dst[k] = v
					}
					combined := append(a, b...)
					anySlice := make([]any, len(combined))
					for i, s := range combined {
						anySlice[i] = s
					}
					dst["features"] = anySlice
					return nil
				}
			}
		}
		for k, v := range sub {
			dst[k] = v
		}
		return nil
	}
	if err := mergeSub("build", buildKeys, mergedBuild); err != nil {
		return nil, err
	}
	if err := mergeSub("boot", bootKeys, mergedBoot); err != nil {
		return nil, err
	}
	if err := mergeSub("grub", grubKeys, mergedGrub); err != nil {
		return nil, err
	}

	out := &ParsedBuildConfig{
		Arch:           arch,
		OSTDStackPages: 64,
		Profile:        "dev",
		BootMethod:     "vmm-direct",
		BootProtocol:   "linux",
		KcmdArgs:       []string{"loglevel=error", "earlycon", "console=ttyS0"},
	}

	if v, ok := mergedTop["rust_toolchain"]; ok {
		s, err := parseSingleLineStr(v, cfgPath, "rust_toolchain", false)
		if err != nil {
			return nil, err
		}
		out.RustToolchain = s
	}
	if v, ok := mergedTop["lto"]; ok {
		b, err := parseBoolOrInt(v, cfgPath, "lto")
		if err != nil {
			return nil, err
		}
		out.LTO = b
	}
	if v, ok := mergedTop["kcov"]; ok {
		b, err := parseBoolOrInt(v, cfgPath, "kcov")
		if err != nil {
			return nil, err
		}
		out.KCOV = b
	}
	if v, ok := mergedTop["kasan"]; ok {
		b, err := parseBoolOrInt(v, cfgPath, "kasan")
		if err != nil {
			return nil, err
		}
		out.KASAN = b
	}
	if v, ok := mergedTop["ostd_task_stack_size_in_pages"]; ok {
		n, err := parsePosInt(v, cfgPath, "ostd_task_stack_size_in_pages")
		if err != nil {
			return nil, err
		}
		out.OSTDStackPages = n
	}

	if v, ok := mergedBuild["profile"]; ok {
		s, err := parseSingleLineStr(v, cfgPath, "build.profile", false)
		if err != nil {
			return nil, err
		}
		if !asterProfileRe.MatchString(s) {
			return nil, fmt.Errorf("%s: 'build.profile' contains invalid characters: %q", cfgPath, s)
		}
		out.Profile = s
	}
	if v, ok := mergedBuild["features"]; ok {
		feats, err := parseFeatures(v, cfgPath, "build.features")
		if err != nil {
			return nil, err
		}
		out.Features = dedupeStrings(feats)
	}
	if v, ok := mergedBuild["no_default_features"]; ok {
		b, err := parseBoolOrInt(v, cfgPath, "build.no_default_features")
		if err != nil {
			return nil, err
		}
		out.NoDefaultFeatures = b
	}
	if v, ok := mergedBuild["strip_elf"]; ok {
		b, err := parseBoolOrInt(v, cfgPath, "build.strip_elf")
		if err != nil {
			return nil, err
		}
		out.StripELF = b
	}
	if v, ok := mergedBuild["linux_x86_legacy_boot"]; ok {
		b, err := parseBoolOrInt(v, cfgPath, "build.linux_x86_legacy_boot")
		if err != nil {
			return nil, err
		}
		out.LinuxX86LegacyBoot = b
	}
	if v, ok := mergedBuild["override_configs"]; ok {
		ovs, err := parseStrList(v, cfgPath, "build.override_configs")
		if err != nil {
			return nil, err
		}
		for _, item := range ovs {
			eqIdx := strings.IndexByte(item, '=')
			if eqIdx < 0 {
				return nil, fmt.Errorf("%s: 'build.override_configs' entry must be KEY=VALUE (got %q)", cfgPath, item)
			}
			if !out.LTO || out.KCOV || out.KASAN {
				if err := checkNoOverrideLTO(cfgPath, item); err != nil {
					return nil, err
				}
			}
		}
		out.OverrideConfigs = ovs
	}

	if v, ok := mergedBoot["method"]; ok {
		s, err := parseSingleLineStr(v, cfgPath, "boot.method", false)
		if err != nil {
			return nil, err
		}
		switch s {
		case "vmm-direct", "qemu-direct", "grub-rescue-iso", "grub-qcow2":
			out.BootMethod = s
		default:
			return nil, fmt.Errorf("%s: unsupported 'boot.method' %q", cfgPath, s)
		}
	}
	if v, ok := mergedBoot["kcmd_args"]; ok {
		kargs, err := parseStrList(v, cfgPath, "boot.kcmd_args")
		if err != nil {
			return nil, err
		}
		out.KcmdArgs = kargs
	}
	if logLevelCLI != "" {
		switch logLevelCLI {
		case "error", "warn", "info", "debug", "trace", "off":
		default:
			return nil, proc.UsageError("-log-level must be one of error, warn, info, debug, trace, off (got %q)", logLevelCLI)
		}
		replaced := false
		for i, item := range out.KcmdArgs {
			if strings.HasPrefix(item, "loglevel=") {
				out.KcmdArgs[i] = "loglevel=" + logLevelCLI
				replaced = true
			}
		}
		if !replaced {
			out.KcmdArgs = append([]string{"loglevel=" + logLevelCLI}, out.KcmdArgs...)
		}
	}

	if v, ok := mergedGrub["boot_protocol"]; ok {
		s, err := parseSingleLineStr(v, cfgPath, "grub.boot_protocol", false)
		if err != nil {
			return nil, err
		}
		switch s {
		case "linux", "multiboot", "multiboot2":
			out.BootProtocol = s
		default:
			return nil, fmt.Errorf("%s: unsupported 'grub.boot_protocol' %q", cfgPath, s)
		}
	}
	if v, ok := mergedGrub["grub_mkrescue"]; ok {
		s, err := parseSingleLineStr(v, cfgPath, "grub.grub_mkrescue", false)
		if err != nil {
			return nil, err
		}
		out.GrubMkrescue = s
	}

	if (out.KCOV || out.KASAN) && (out.LTO || out.Profile == "release-lto") {
		return nil, fmt.Errorf("%s: 'lto' must be false and 'build.profile' must not be 'release-lto' when 'kcov' or 'kasan' is enabled", cfgPath)
	}
	if out.BootProtocol != "linux" {
		return nil, fmt.Errorf("%s: 'grub.boot_protocol' must be 'linux' to produce a NixOS-bootable bzImage", cfgPath)
	}
	return out, nil
}

// ValidateKernelELF verifies using Go's stdlib debug/elf that kernelELF has
// .symtab and .debug_info sections, and defines required KCOV/KASAN runtime symbols.
func ValidateKernelELF(kernelELF string, requireKCOV, requireKASAN bool) error {
	f, err := elf.Open(kernelELF)
	if err != nil {
		return fmt.Errorf("open kernel ELF %q: %w", kernelELF, err)
	}
	defer f.Close()

	if f.Section(".symtab") == nil || f.Section(".debug_info") == nil {
		return fmt.Errorf("kernel ELF must be unstripped with debug info (.symtab and .debug_info): %s", kernelELF)
	}
	if !requireKCOV && !requireKASAN {
		return nil
	}

	syms, err := f.Symbols()
	if err != nil {
		return fmt.Errorf("read symbols from kernel ELF %q: %w", kernelELF, err)
	}
	defined := map[string]bool{}
	for _, s := range syms {
		if s.Section != elf.SHN_UNDEF {
			defined[s.Name] = true
		}
	}
	if requireKCOV && !defined["__sanitizer_cov_trace_pc"] {
		return fmt.Errorf("KCOV=1 requires a kernel ELF defining __sanitizer_cov_trace_pc: %s", kernelELF)
	}
	if requireKASAN && (!defined["__asan_load1"] || !defined["__asan_store1"]) {
		return fmt.Errorf("KASAN=1 requires a kernel ELF defining __asan_load1 and __asan_store1: %s", kernelELF)
	}
	return nil
}

func (t *Platform) runBuild(ctx context.Context, rt *platform.Runtime, o *BuildOpts) error {
	if o.Jobs < 0 {
		return proc.UsageError("-jobs must be non-negative (got %d)", o.Jobs)
	}

	paths := t.DefaultPaths(rt.Workspace)
	srcDir := o.SourceDir
	if srcDir == "" {
		srcDir = paths.KernelDir
	}
	if !isDir(srcDir) {
		return proc.UsageError("Asterinas source directory not found: %q", srcDir)
	}
	srcAbs, err := realPathAbs(srcDir)
	if err != nil {
		return err
	}
	if !isRegularFile(filepath.Join(srcAbs, "VERSION")) ||
		!isRegularFile(filepath.Join(srcAbs, "osdk", "Cargo.toml")) ||
		!isRegularFile(filepath.Join(srcAbs, "kernel", "Cargo.toml")) {
		return proc.UsageError("%q does not look like an Asterinas source tree", srcAbs)
	}

	cfgPath := o.Config
	if cfgPath == "" {
		cfgPath = paths.ConfigFile
	}
	if !isRegularFile(cfgPath) {
		return proc.UsageError("Asterinas build config not found: %q", cfgPath)
	}
	cfgAbs, err := realPathAbs(cfgPath)
	if err != nil {
		return err
	}

	cfg, err := ParseBuildConfig(cfgAbs, o.Arch, o.LogLevel)
	if err != nil {
		return err
	}
	if o.RustToolchain != "" {
		cfg.RustToolchain = o.RustToolchain
	}

	verBytes, err := os.ReadFile(filepath.Join(srcAbs, "VERSION"))
	if err != nil {
		return err
	}
	actualVersion := strings.TrimSpace(string(verBytes))
	if actualVersion == "" {
		return fmt.Errorf("%s/VERSION is empty", srcAbs)
	}
	if actualVersion == "0.17.1" && cfg.BootMethod != "grub-rescue-iso" && cfg.BootMethod != "grub-qcow2" {
		return proc.UsageError("Asterinas v0.17.1 requires boot.method = 'grub-rescue-iso' or 'grub-qcow2' (got %q)", cfg.BootMethod)
	}

	if cfg.KASAN && !isRegularFile(filepath.Join(srcAbs, "ostd", "src", "mm", "kasan.rs")) {
		return proc.UsageError("KASAN is enabled in %q, but %s/ostd/src/mm/kasan.rs is missing", cfgAbs, srcAbs)
	}
	if (cfg.KCOV || cfg.KASAN) && !isExecutableFile(filepath.Join(srcAbs, "tools", "kcov-rustc.sh")) {
		return proc.UsageError("missing executable %s/tools/kcov-rustc.sh for KCOV/KASAN instrumentation", srcAbs)
	}

	vdsoDir := o.VDSOLibraryDir
	if vdsoDir == "" {
		home := os.Getenv("HOME")
		if home == "" {
			home = "/root"
		}
		for _, cand := range []string{"/root/linux_vdso", filepath.Join(home, "linux_vdso"), "/usr/local/share/asterinas/vdso"} {
			if isRegularFile(filepath.Join(cand, fmt.Sprintf("vdso_%s.so", cfg.Arch))) {
				vdsoDir = cand
				break
			}
		}
	}
	if !rt.DryRun {
		if vdsoDir == "" {
			return proc.UsageError("VDSO library directory not found (pass -vdso-dir containing vdso_%s.so)", cfg.Arch)
		}
		if !isRegularFile(filepath.Join(vdsoDir, fmt.Sprintf("vdso_%s.so", cfg.Arch))) {
			return proc.UsageError("vdso_%s.so not found in %q", cfg.Arch, vdsoDir)
		}
	}

	buildFeatures := append([]string{}, cfg.Features...)
	if cfg.KCOV {
		buildFeatures = append(buildFeatures, "kcov")
	}
	if cfg.KASAN {
		buildFeatures = append(buildFeatures, "kasan")
	}
	buildFeatures = dedupeStrings(buildFeatures)

	osdkRoot := filepath.Join(srcAbs, "target", "local-osdk")
	osdkTarget := filepath.Join(srcAbs, "target", "local-osdk-target")
	osdkBin := filepath.Join(osdkRoot, "bin", "cargo-osdk")

	osdkArgs := []string{
		"osdk", "build",
		"--target-arch=" + cfg.Arch,
		"--boot-method=" + cfg.BootMethod,
		"--grub-boot-protocol=" + cfg.BootProtocol,
	}
	grubBin := cfg.GrubMkrescue
	if (cfg.BootMethod == "grub-rescue-iso" || cfg.BootMethod == "grub-qcow2") && grubBin == "" {
		if p, err := exec.LookPath("grub-mkrescue"); err == nil {
			grubBin = p
		}
	}
	if grubBin != "" {
		osdkArgs = append(osdkArgs, "--grub-mkrescue="+grubBin)
	}
	if cfg.Profile == "release" {
		osdkArgs = append(osdkArgs, "--release")
	} else if cfg.Profile != "dev" {
		osdkArgs = append(osdkArgs, "--profile="+cfg.Profile)
	}
	if cfg.NoDefaultFeatures {
		osdkArgs = append(osdkArgs, "--no-default-features")
	}
	if len(buildFeatures) > 0 {
		osdkArgs = append(osdkArgs, "--features="+strings.Join(buildFeatures, ","))
	}
	if cfg.StripELF {
		osdkArgs = append(osdkArgs, "--strip-elf")
	}
	if cfg.LinuxX86LegacyBoot {
		osdkArgs = append(osdkArgs, "--linux-x86-legacy-boot")
	}
	for _, a := range cfg.KcmdArgs {
		osdkArgs = append(osdkArgs, "--kcmd-args="+a)
	}
	for _, ov := range cfg.OverrideConfigs {
		osdkArgs = append(osdkArgs, "--config", ov)
	}

	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] Asterinas v%s arch=%s profile=%s boot=%s kcov=%t kasan=%t\n",
			actualVersion, cfg.Arch, cfg.Profile, cfg.BootMethod, cfg.KCOV, cfg.KASAN)
		fmt.Fprintf(rt.Stdout, "[dry-run] (cd %s && %s)\n", filepath.Join(srcAbs, "kernel"), proc.FormatCommand(osdkBin, osdkArgs))
		return nil
	}

	pathEnv := os.Getenv("PATH")
	home := os.Getenv("HOME")
	if home == "" {
		home = "/root"
	}
	cargoBinDir := filepath.Join(home, ".cargo", "bin")
	if _, err := exec.LookPath("cargo"); err != nil && isExecutableFile(filepath.Join(cargoBinDir, "cargo")) {
		pathEnv = cargoBinDir + ":" + pathEnv
		_ = os.Setenv("PATH", pathEnv)
	}
	realCargo, err := exec.LookPath("cargo")
	if err != nil {
		return proc.UsageError("required tool not found: cargo")
	}
	if cfg.StripELF {
		if _, err := exec.LookPath("rust-strip"); err != nil {
			return proc.UsageError("build.strip_elf=true requires rust-strip (install cargo-binutils)")
		}
	}
	if (cfg.BootMethod == "grub-rescue-iso" || cfg.BootMethod == "grub-qcow2") && !isExecutableFile(grubBin) {
		return proc.UsageError("boot.method=%s requires grub-mkrescue", cfg.BootMethod)
	}

	toolchainEnv := ""
	if cfg.RustToolchain != "" {
		if out, err := exec.Command("rustup", "toolchain", "list").Output(); err == nil {
			for _, ln := range strings.Split(string(out), "\n") {
				if strings.HasPrefix(strings.TrimSpace(ln), cfg.RustToolchain) {
					toolchainEnv = cfg.RustToolchain
					break
				}
			}
		}
	}

	// Prevent Cargo from mixing -Zsanitizer=kernel-address artifacts across builds.
	if err := os.MkdirAll(filepath.Join(srcAbs, "target"), 0o755); err != nil {
		return err
	}
	kasanStamp := filepath.Join(srcAbs, "target", ".asterinas-kasan-mode")
	kasanVal := boolTo01(cfg.KASAN)
	if prev, err := os.ReadFile(kasanStamp); err == nil && strings.TrimSpace(string(prev)) != kasanVal {
		_ = os.RemoveAll(filepath.Join(srcAbs, "target", cfg.Arch+"-unknown-none"))
	}
	if err := os.WriteFile(kasanStamp, []byte(kasanVal+"\n"), 0o644); err != nil {
		return err
	}

	// Install or reuse cached workspace-local cargo-osdk without RUSTC_WRAPPER.
	osdkStampPath := filepath.Join(osdkRoot, ".local-osdk.sha256")
	desiredStamp, err := computeOSDKStamp(filepath.Join(srcAbs, "osdk"), nonEmptyOr(toolchainEnv, "default"))
	if err != nil {
		return err
	}
	prevStamp, _ := os.ReadFile(osdkStampPath)
	if !isExecutableFile(osdkBin) || strings.TrimSpace(string(prevStamp)) != desiredStamp {
		installEnv := []string{
			"OSDK_LOCAL_DEV=1",
			"CARGO_TARGET_DIR=" + osdkTarget,
			"RUSTC_WRAPPER=",
			"RUSTC_WORKSPACE_WRAPPER=",
			"ASTERINAS_KCOV=",
			"ASTERINAS_KASAN=",
		}
		if toolchainEnv != "" {
			installEnv = append(installEnv, "RUSTUP_TOOLCHAIN="+toolchainEnv)
		}
		if o.Jobs > 0 {
			installEnv = append(installEnv, fmt.Sprintf("CARGO_BUILD_JOBS=%d", o.Jobs))
		}
		if err := rt.Runner.Run(ctx, proc.CmdSpec{
			Name:   realCargo,
			Args:   []string{"install", "--path", "osdk", "--root", osdkRoot, "--locked", "--force"},
			Dir:    srcAbs,
			Env:    installEnv,
			Stdout: rt.Stdout,
			Stderr: rt.Stderr,
		}); err != nil {
			return fmt.Errorf("install local cargo-osdk: %w", err)
		}
		if err := os.MkdirAll(osdkRoot, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(osdkStampPath, []byte(desiredStamp+"\n"), 0o644); err != nil {
			return err
		}
	}

	// Seed Cargo.lock into generated OSDK *-base crates transparently via temporary cargo shim.
	runPath := filepath.Join(osdkRoot, "bin") + ":" + pathEnv
	var extraEnv []string
	if isRegularFile(filepath.Join(srcAbs, "Cargo.lock")) {
		shimDir, err := os.MkdirTemp("", "kia-asterinas-cargo-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(shimDir)
		shimScript := fmt.Sprintf(`#!/usr/bin/env bash
if [[ "$PWD" == *-run-base || "$PWD" == *-test-base || "$PWD" == *-base ]] &&
   [[ -f Cargo.toml && ! -f Cargo.lock && -n "${KBA_ASTERINAS_CARGO_LOCK:-}" && -f "${KBA_ASTERINAS_CARGO_LOCK}" ]]; then
    cp -f "${KBA_ASTERINAS_CARGO_LOCK}" Cargo.lock
fi
exec %s "$@"
`, shellQuoteArg(realCargo))
		if err := os.WriteFile(filepath.Join(shimDir, "cargo"), []byte(shimScript), 0o755); err != nil {
			return err
		}
		runPath = shimDir + ":" + runPath
		extraEnv = append(extraEnv, "KBA_ASTERINAS_CARGO_LOCK="+filepath.Join(srcAbs, "Cargo.lock"))
	}

	extraEnv = append(extraEnv,
		"PATH="+runPath,
		"VDSO_LIBRARY_DIR="+vdsoDir,
		"CARGO_TARGET_DIR="+filepath.Join(srcAbs, "target"),
		"OSDK_TARGET_ARCH="+cfg.Arch,
		fmt.Sprintf("OSTD_TASK_STACK_SIZE_IN_PAGES=%d", cfg.OSTDStackPages),
		"OSDK_LOCAL_DEV=1",
	)
	if toolchainEnv != "" {
		extraEnv = append(extraEnv, "RUSTUP_TOOLCHAIN="+toolchainEnv)
	}
	if o.Jobs > 0 {
		extraEnv = append(extraEnv, fmt.Sprintf("CARGO_BUILD_JOBS=%d", o.Jobs))
	}
	if !cfg.LTO || cfg.KCOV || cfg.KASAN {
		extraEnv = append(extraEnv, "CARGO_PROFILE_DEV_LTO=false", "CARGO_PROFILE_RELEASE_LTO=false")
	}
	if cfg.KCOV || cfg.KASAN {
		extraEnv = append(extraEnv,
			"RUSTC_WRAPPER="+filepath.Join(srcAbs, "tools", "kcov-rustc.sh"),
			"ASTERINAS_KCOV="+boolTo01(cfg.KCOV),
			"ASTERINAS_KASAN="+boolTo01(cfg.KASAN),
		)
	}

	writeAsterinasBuildRecord(rt.Workspace.Root, srcAbs, cfgAbs, actualVersion, cfg, buildFeatures, osdkBin, osdkArgs)

	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name:    osdkBin,
		Args:    osdkArgs,
		Dir:     filepath.Join(srcAbs, "kernel"),
		Env:     extraEnv,
		LogFile: filepath.Join(srcAbs, "build.log"),
		Stdout:  rt.Stdout,
		Stderr:  rt.Stderr,
	}); err != nil {
		return err
	}

	cargoProfDir := cfg.Profile
	if cargoProfDir == "dev" {
		cargoProfDir = "debug"
	}
	pkgName := kernelPkgNameForVersion(actualVersion)
	binName := kernelBinNameForVersion(actualVersion)

	kernelELF := filepath.Join(srcAbs, "target", cfg.Arch+"-unknown-none", cargoProfDir, binName)
	if !isRegularFile(kernelELF) {
		altName := "asterinas-osdk-bin"
		if binName != "aster-kernel-osdk-bin" {
			altName = "aster-kernel-osdk-bin"
		}
		altELF := filepath.Join(srcAbs, "target", cfg.Arch+"-unknown-none", cargoProfDir, altName)
		if isRegularFile(altELF) {
			kernelELF = altELF
		} else {
			return fmt.Errorf("build failed: unstripped kernel ELF not found: %s", kernelELF)
		}
	}

	if err := ValidateKernelELF(kernelELF, cfg.KCOV, cfg.KASAN); err != nil {
		return err
	}

	var bzCands []string
	if cfg.BootMethod == "grub-rescue-iso" || cfg.BootMethod == "grub-qcow2" {
		bzCands = []string{
			filepath.Join(srcAbs, "target", "osdk", "iso_root", "boot", binName),
			filepath.Join(srcAbs, "target", "osdk", "iso_root", "boot", "asterinas-osdk-bin"),
			filepath.Join(srcAbs, "target", "osdk", "iso_root", "boot", "aster-kernel-osdk-bin"),
		}
	} else {
		bzCands = []string{
			filepath.Join(srcAbs, "target", "osdk", pkgName, binName),
			filepath.Join(srcAbs, "target", "osdk", binName),
			filepath.Join(srcAbs, "target", "osdk", "asterinas", "asterinas-osdk-bin"),
			filepath.Join(srcAbs, "target", "osdk", "aster-kernel", "aster-kernel-osdk-bin"),
		}
	}
	builtBz := ""
	for _, c := range bzCands {
		if isRegularFile(c) {
			builtBz = c
			break
		}
	}
	if builtBz == "" {
		return fmt.Errorf("build failed: could not locate built bzImage under %s/target/osdk", srcAbs)
	}
	if err := VerifyBzImageHeader(builtBz); err != nil {
		return err
	}

	vmlinuxDst := filepath.Join(srcAbs, "vmlinux")
	bzDst := filepath.Join(srcAbs, "bzImage")
	if err := copyFileSimple(kernelELF, vmlinuxDst); err != nil {
		return err
	}
	if err := copyFileSimple(builtBz, bzDst); err != nil {
		return err
	}

	if diffOut, err := exec.Command("git", "-C", srcAbs, "diff", "HEAD").Output(); err == nil {
		_ = os.WriteFile(filepath.Join(srcAbs, "kernel.diff"), diffOut, 0o644)
	}

	vmSHA, err := sha256File(vmlinuxDst)
	if err != nil {
		return err
	}
	bzSHA, err := sha256File(bzDst)
	if err != nil {
		return err
	}
	manifest := fmt.Sprintf("%s  vmlinux\n%s  bzImage\n", vmSHA, bzSHA)
	if err := os.WriteFile(filepath.Join(srcAbs, "images.sha256"), []byte(manifest), 0o644); err != nil {
		return err
	}

	fmt.Fprintf(rt.Stdout, "Matching vmlinux, bzImage, and build record saved in %s\n", srcAbs)
	return nil
}

func computeOSDKStamp(osdkDir, toolchain string) (string, error) {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "toolchain=%s\n", toolchain)
	var files []string
	for _, rel := range []string{"Cargo.toml", "Cargo.lock"} {
		p := filepath.Join(osdkDir, rel)
		if isRegularFile(p) {
			files = append(files, p)
		}
	}
	srcDir := filepath.Join(osdkDir, "src")
	if isDir(srcDir) {
		var srcFiles []string
		_ = filepath.WalkDir(srcDir, func(path string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				srcFiles = append(srcFiles, path)
			}
			return nil
		})
		sort.Strings(srcFiles)
		files = append(files, srcFiles...)
	}
	for _, p := range files {
		rel, err := filepath.Rel(osdkDir, p)
		if err != nil {
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return "", err
		}
		_, _ = h.Write([]byte(filepath.ToSlash(rel)))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(data)
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func writeAsterinasBuildRecord(wsRoot, srcAbs, cfgAbs, version string, cfg *ParsedBuildConfig, feats []string, osdkBin string, osdkArgs []string) {
	var b bytes.Buffer
	fmt.Fprintf(&b, "%s\n", time.Now().UTC().Format(time.RFC3339))
	if out, err := exec.Command("git", "-C", wsRoot, "rev-parse", "--short=12", "HEAD").Output(); err == nil {
		fmt.Fprintf(&b, "Workspace: %s\n", strings.TrimSpace(string(out)))
	}
	fmt.Fprintf(&b, "Asterinas version: %s\n", version)
	if out, err := exec.Command("git", "-C", srcAbs, "rev-parse", "--short=12", "HEAD").Output(); err == nil {
		fmt.Fprintf(&b, "Asterinas commit: %s\n", strings.TrimSpace(string(out)))
	}
	fmt.Fprintf(&b, "Config: %s\n", cfgAbs)
	if sha, err := sha256File(cfgAbs); err == nil {
		fmt.Fprintf(&b, "%s  %s\n", sha, cfgAbs)
	}
	fmt.Fprintf(&b, "Arch=%s Profile=%s BootMethod=%s BootProtocol=%s LegacyBoot=%s StripElf=%s\n",
		cfg.Arch, cfg.Profile, cfg.BootMethod, cfg.BootProtocol, boolTo01(cfg.LinuxX86LegacyBoot), boolTo01(cfg.StripELF))
	fmt.Fprintf(&b, "Features=%s NoDefaultFeatures=%s StackPages=%d\n",
		nonEmptyOr(strings.Join(feats, ","), "none"), boolTo01(cfg.NoDefaultFeatures), cfg.OSTDStackPages)
	fmt.Fprintf(&b, "KCOV=%s KASAN=%s\n", boolTo01(cfg.KCOV), boolTo01(cfg.KASAN))
	fmt.Fprintf(&b, "Command: (cd %s && %s)\n", filepath.Join(srcAbs, "kernel"), proc.FormatCommand(osdkBin, osdkArgs))
	_ = os.WriteFile(filepath.Join(srcAbs, "build-record.txt"), b.Bytes(), 0o644)
}

func checkNoOverrideLTO(cfgPath, item string) error {
	var parsed map[string]any
	if err := toml.Unmarshal([]byte(item), &parsed); err == nil {
		if profTbl, ok := parsed["profile"].(map[string]any); ok {
			for pName, pVal := range profTbl {
				if pCfg, ok := pVal.(map[string]any); ok {
					if ltoVal, has := pCfg["lto"]; has {
						if ltoVal != false && ltoVal != "off" {
							return fmt.Errorf("%s: 'build.override_configs' must not enable LTO (profile.%s.lto=%v) when 'lto' is false or 'kasan'/'kcov' is enabled", cfgPath, pName, ltoVal)
						}
					}
				}
			}
		}
		return nil
	}
	parts := strings.SplitN(item, "=", 2)
	key := strings.TrimSpace(parts[0])
	val := strings.ToLower(strings.Trim(strings.TrimSpace(parts[1]), `"'`))
	if asterProfileLtoRe.MatchString(key) && val != "false" && val != "off" {
		return fmt.Errorf("%s: 'build.override_configs' must not enable LTO (%q) when 'lto' is false or 'kcov'/'kasan' is enabled", cfgPath, item)
	}
	return nil
}

func strSet(keys ...string) map[string]bool {
	m := make(map[string]bool, len(keys))
	for _, k := range keys {
		m[k] = true
	}
	return m
}

func unknownKeys(m map[string]any, allowed map[string]bool) []string {
	var unk []string
	for k := range m {
		if !allowed[k] {
			unk = append(unk, k)
		}
	}
	sort.Strings(unk)
	return unk
}

func asTable(v any, cfgPath, label string) (map[string]any, error) {
	if v == nil {
		return map[string]any{}, nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: %s must be a TOML table", cfgPath, label)
	}
	return m, nil
}

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func parseBoolOrInt(v any, cfgPath, key string) (bool, error) {
	switch tv := v.(type) {
	case bool:
		return tv, nil
	case int64:
		if tv == 0 {
			return false, nil
		}
		if tv == 1 {
			return true, nil
		}
	}
	return false, fmt.Errorf("%s: '%s' must be boolean (true/false) or 0/1", cfgPath, key)
}

func parsePosInt(v any, cfgPath, key string) (int, error) {
	if iv, ok := v.(int64); ok && iv > 0 {
		return int(iv), nil
	}
	return 0, fmt.Errorf("%s: '%s' must be a positive integer", cfgPath, key)
}

func parseSingleLineStr(v any, cfgPath, key string, allowEmpty bool) (string, error) {
	s, ok := v.(string)
	if !ok || strings.ContainsAny(s, "\x00\n\r") {
		return "", fmt.Errorf("%s: '%s' must be a single-line string", cfgPath, key)
	}
	if !allowEmpty && strings.TrimSpace(s) == "" {
		return "", fmt.Errorf("%s: '%s' must not be empty", cfgPath, key)
	}
	return s, nil
}

func parseFeatures(v any, cfgPath, key string) ([]string, error) {
	var tokens []string
	switch tv := v.(type) {
	case string:
		tokens = strings.Fields(strings.ReplaceAll(tv, ",", " "))
	case []any:
		for _, item := range tv {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("%s: '%s' must be a list of strings or a feature string", cfgPath, key)
			}
			tokens = append(tokens, strings.Fields(strings.ReplaceAll(s, ",", " "))...)
		}
	default:
		return nil, fmt.Errorf("%s: '%s' must be a list of strings or a feature string", cfgPath, key)
	}
	for _, tok := range tokens {
		if strings.ContainsAny(tok, "\x00\n\r") || !asterFeatureTokRe.MatchString(tok) {
			return nil, fmt.Errorf("%s: '%s' contains invalid feature token: %q", cfgPath, key, tok)
		}
	}
	return tokens, nil
}

func parseStrList(v any, cfgPath, key string) ([]string, error) {
	sl, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("%s: '%s' must be a list of strings", cfgPath, key)
	}
	out := make([]string, 0, len(sl))
	for i, item := range sl {
		s, err := parseSingleLineStr(item, cfgPath, fmt.Sprintf("%s[%d]", key, i), false)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

func dedupeStrings(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func boolTo01(b bool) string {
	if b {
		return "1"
	}
	return "0"
}
