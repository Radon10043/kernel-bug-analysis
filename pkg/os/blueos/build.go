package blueos

import (
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/pelletier/go-toml/v2"
	"github.com/spf13/cobra"
)

var (
	validBoardNameRe  = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	validGNArgNameRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	validKconfigKeyRe = regexp.MustCompile(`^CONFIG_[A-Z0-9_]+$`)
	defaultKasanOffs  = map[string]string{
		"riscv64": "0xdffffc0000000000",
	}
)

// BuildOpts holds all flags for `kia build blueos`.
type BuildOpts struct {
	SourceDir    string
	Config       string
	Arch         string
	Board        string
	BuildType    string
	SyscallMode  string
	App          string
	Target       string
	BinName      string
	Sysroot      string
	SyzkallerDir string
	KcovRustc    string
	MuslCrossDir string
	NoGnrtSync   bool
	Jobs         int
}

// ParsedBuildConfig holds validated effective settings parsed from blueos.toml.
type ParsedBuildConfig struct {
	Arch               ArchInfo
	App                string
	Target             string
	BinName            string
	Board              string
	BuildType          string
	SyscallMode        string
	CrossCompile       string
	Sysroot            string
	DefconfigFiles     []string
	LTO                bool
	KCOV               bool
	KASAN              bool
	KASANMappingOffset string
	GNArgs             []string
	KconfigLines       []string
}

func (t *Platform) newBuildCommand(rt *platform.Runtime) *cobra.Command {
	o := &BuildOpts{}
	cmd := &cobra.Command{
		Use:   "blueos [flags]",
		Short: "Build BlueOS kernel.all and kernel.bin via gnrt, GN, and Ninja from a BlueOS TOML config",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return t.runBuild(cmd.Context(), rt, o)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"source": "sourcedir",
	}))
	fs.StringVar(&o.SourceDir, "sourcedir", "", "BlueOS source tree (alias: -source)")
	fs.StringVar(&o.Config, "config", "", "BlueOS TOML build config (default: config/blueos/blueos.toml)")
	fs.StringVar(&o.Arch, "arch", "", "target architecture: riscv64, aarch64/arm64, riscv32, or arm")
	fs.StringVar(&o.Board, "board", "", "override BlueOS board (e.g. qemu_riscv64, qemu_virt64_aarch64, qemu_riscv32, qemu_mps2_an385)")
	fs.StringVar(&o.BuildType, "build-type", "", "override build type: debug, release, coverage, or profile")
	fs.StringVar(&o.SyscallMode, "syscall-mode", "", "override syscall_mode GN arg: dsc, swi, or linux_abi")
	fs.StringVar(&o.App, "app", "", "override BlueOS app target name (e.g. shell, syz_runner)")
	fs.StringVar(&o.Target, "target", "", "explicit GN build target (e.g. //shell:shell, //kernel/kernel:kernel_image)")
	fs.StringVar(&o.BinName, "bin-name", "", "override ELF output filename under <gn_out>/bin/")
	fs.StringVar(&o.Sysroot, "sysroot", "", "BlueOS custom toolchain sysroot (default: $BLUEOS_SYSROOT or /opt/sysroot)")
	fs.StringVar(&o.SyzkallerDir, "syzkaller", "", "syzkaller checkout used when linking in-kernel syz_runner")
	fs.StringVar(&o.KcovRustc, "kcov-rustc", "", "explicit KCOV/KASAN RUSTC_WRAPPER path")
	fs.StringVar(&o.MuslCrossDir, "musl-cross-dir", "/opt/musl-cross", "directory containing <arch>-linux-musl-cross toolchains")
	fs.BoolVar(&o.NoGnrtSync, "no-gnrt-sync", false, "skip automatic gnrt sync --all check")
	fs.IntVar(&o.Jobs, "jobs", 0, "max parallel Ninja jobs (0 uses ninja default)")
	return cmd
}

// ParseBuildConfig strictly parses and validates a BlueOS TOML build config.
func ParseBuildConfig(
	cfgPath, archCLI, boardCLI, buildTypeCLI, syscallModeCLI, appCLI, targetCLI, binNameCLI, srcDir, wsRoot string,
) (*ParsedBuildConfig, error) {
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", cfgPath, err)
	}
	var data map[string]any
	if err := toml.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("%s: invalid TOML syntax: %w", cfgPath, err)
	}
	if data == nil {
		data = map[string]any{}
	}

	scalarKeys := strSet(
		"app", "target", "bin_name", "board", "build_type", "syscall_mode",
		"defconfig_files", "cross_compile", "sysroot", "lto",
	)
	instrKeys := strSet("kcov", "kasan", "kasan_mapping_offset")
	topKeys := mergeKeySets(scalarKeys, instrKeys, strSet("arch", "instrumentation", "gn_args", "kconfig"))
	archTableKeys := mergeKeySets(scalarKeys, instrKeys, strSet("gn_args", "kconfig"))

	if unk := unknownKeys(data, topKeys); len(unk) > 0 {
		return nil, fmt.Errorf("%s: unknown top-level key(s): %s", cfgPath, strings.Join(unk, ", "))
	}

	instrTbl, err := asTable(data["instrumentation"], cfgPath, "[instrumentation]")
	if err != nil {
		return nil, err
	}
	if unk := unknownKeys(instrTbl, instrKeys); len(unk) > 0 {
		return nil, fmt.Errorf("%s: unknown [instrumentation] key(s): %s", cfgPath, strings.Join(unk, ", "))
	}
	for k := range instrKeys {
		if _, inTop := data[k]; inTop {
			if _, inSub := instrTbl[k]; inSub {
				return nil, fmt.Errorf("%s: '%s' specified both at top level and under [instrumentation]", cfgPath, k)
			}
		}
	}

	targetArchDefault := "riscv64"
	archTables := map[string]any{}
	if av, exists := data["arch"]; exists {
		switch tv := av.(type) {
		case string:
			targetArchDefault = tv
		case map[string]any:
			if unk := unknownKeys(tv, strSet("riscv64", "aarch64", "riscv32", "arm")); len(unk) > 0 {
				return nil, fmt.Errorf("%s: unsupported [arch.*] table(s): %s", cfgPath, strings.Join(unk, ", "))
			}
			archTables = tv
		default:
			return nil, fmt.Errorf("%s: 'arch' must be an architecture string or [arch.<name>] table(s)", cfgPath)
		}
	}

	rawArch := archCLI
	if rawArch == "" && boardCLI != "" {
		if inferred, ok := BoardToArch(boardCLI); ok {
			rawArch = inferred.Canonical
		}
	}
	if rawArch == "" {
		rawArch = targetArchDefault
	}
	archInfo, err := NormalizeArch(rawArch)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", cfgPath, err)
	}

	archCfg, err := asTable(archTables[archInfo.Canonical], cfgPath, fmt.Sprintf("[arch.%s]", archInfo.Canonical))
	if err != nil {
		return nil, err
	}
	if unk := unknownKeys(archCfg, archTableKeys); len(unk) > 0 {
		return nil, fmt.Errorf("%s: unknown [arch.%s] key(s): %s", cfgPath, archInfo.Canonical, strings.Join(unk, ", "))
	}

	merged := map[string]any{}
	for k := range scalarKeys {
		if v, ok := data[k]; ok {
			merged[k] = v
		}
	}
	for k := range instrKeys {
		if v, ok := data[k]; ok {
			merged[k] = v
		} else if v, ok := instrTbl[k]; ok {
			merged[k] = v
		}
	}

	var defconfigs []string
	if v, ok := merged["defconfig_files"]; ok {
		items, err := parseDefconfigs(v, cfgPath, "defconfig_files", srcDir, wsRoot)
		if err != nil {
			return nil, err
		}
		defconfigs = append(defconfigs, items...)
	}
	for k, v := range archCfg {
		switch k {
		case "defconfig_files":
			items, err := parseDefconfigs(v, cfgPath, fmt.Sprintf("arch.%s.defconfig_files", archInfo.Canonical), srcDir, wsRoot)
			if err != nil {
				return nil, err
			}
			defconfigs = append(defconfigs, items...)
		case "gn_args", "kconfig":
		default:
			merged[k] = v
		}
	}

	out := &ParsedBuildConfig{
		Arch:           archInfo,
		App:            "shell",
		Board:          archInfo.DefaultBoard,
		BuildType:      "debug",
		DefconfigFiles: dedupeStrings(defconfigs),
	}

	if v, ok := merged["app"]; ok {
		s, err := parseSingleLineStr(v, cfgPath, "app", false)
		if err != nil {
			return nil, err
		}
		out.App = s
	}
	if appCLI != "" {
		out.App = appCLI
	}
	out.App = strings.Trim(out.App, "/")
	if strings.HasPrefix(out.App, "apps/") {
		out.App = strings.TrimPrefix(out.App, "apps/")
	}

	if v, ok := merged["target"]; ok {
		s, err := parseSingleLineStr(v, cfgPath, "target", true)
		if err != nil {
			return nil, err
		}
		out.Target = s
	}
	if targetCLI != "" {
		out.Target = targetCLI
	}

	if v, ok := merged["bin_name"]; ok {
		s, err := parseSingleLineStr(v, cfgPath, "bin_name", true)
		if err != nil {
			return nil, err
		}
		out.BinName = s
	}
	if binNameCLI != "" {
		out.BinName = binNameCLI
	}

	if v, ok := merged["board"]; ok {
		s, err := parseSingleLineStr(v, cfgPath, "board", false)
		if err != nil {
			return nil, err
		}
		out.Board = s
	}
	if boardCLI != "" {
		out.Board = boardCLI
	}
	if !validBoardNameRe.MatchString(out.Board) {
		return nil, fmt.Errorf("%s: invalid 'board' name %q", cfgPath, out.Board)
	}

	if v, ok := merged["build_type"]; ok {
		s, err := parseSingleLineStr(v, cfgPath, "build_type", false)
		if err != nil {
			return nil, err
		}
		out.BuildType = s
	}
	if buildTypeCLI != "" {
		out.BuildType = buildTypeCLI
	}
	switch out.BuildType {
	case "debug", "release", "coverage", "profile":
	default:
		return nil, fmt.Errorf("%s: 'build_type' must be one of debug/release/coverage/profile (got %q)", cfgPath, out.BuildType)
	}

	if v, ok := merged["syscall_mode"]; ok {
		s, err := parseSingleLineStr(v, cfgPath, "syscall_mode", true)
		if err != nil {
			return nil, err
		}
		out.SyscallMode = s
	}
	if syscallModeCLI != "" {
		out.SyscallMode = syscallModeCLI
	}
	if out.SyscallMode != "" {
		switch out.SyscallMode {
		case "dsc", "swi", "linux_abi":
		default:
			return nil, fmt.Errorf("%s: 'syscall_mode' must be dsc, swi, or linux_abi (got %q)", cfgPath, out.SyscallMode)
		}
		if out.Board == "none" && out.SyscallMode != "swi" {
			return nil, fmt.Errorf("%s: board 'none' only supports syscall_mode 'swi'", cfgPath)
		}
		if out.SyscallMode == "linux_abi" && out.Board != "qemu_riscv64" && out.Board != "qemu_virt64_aarch64" && out.Board != "rk3568" {
			return nil, fmt.Errorf("%s: syscall_mode 'linux_abi' is only supported on qemu_riscv64, qemu_virt64_aarch64, and rk3568 (got %q)", cfgPath, out.Board)
		}
	}

	if v, ok := merged["cross_compile"]; ok {
		s, err := parseSingleLineStr(v, cfgPath, "cross_compile", true)
		if err != nil {
			return nil, err
		}
		out.CrossCompile = s
	}
	if v, ok := merged["sysroot"]; ok {
		s, err := parseSingleLineStr(v, cfgPath, "sysroot", true)
		if err != nil {
			return nil, err
		}
		out.Sysroot = s
	}
	if v, ok := merged["lto"]; ok {
		b, err := parseBoolOrInt(v, cfgPath, "lto")
		if err != nil {
			return nil, err
		}
		out.LTO = b
	}
	if v, ok := merged["kcov"]; ok {
		b, err := parseBoolOrInt(v, cfgPath, "kcov")
		if err != nil {
			return nil, err
		}
		out.KCOV = b
	}
	if v, ok := merged["kasan"]; ok {
		b, err := parseBoolOrInt(v, cfgPath, "kasan")
		if err != nil {
			return nil, err
		}
		out.KASAN = b
	}

	if out.LTO && (out.KCOV || out.KASAN) {
		return nil, fmt.Errorf("%s: 'lto' must be false when 'kcov' or 'kasan' is enabled", cfgPath)
	}
	if out.KASAN {
		if v, ok := merged["kasan_mapping_offset"]; ok {
			s, err := parseSingleLineStr(v, cfgPath, "kasan_mapping_offset", false)
			if err != nil {
				return nil, err
			}
			out.KASANMappingOffset = s
		} else if defOff, ok := defaultKasanOffs[archInfo.Canonical]; ok {
			out.KASANMappingOffset = defOff
		} else {
			return nil, fmt.Errorf("%s: KASAN is unsupported on %s without explicit kasan_mapping_offset", cfgPath, archInfo.Canonical)
		}
		if !strings.HasPrefix(out.KASANMappingOffset, "0x") {
			return nil, fmt.Errorf("%s: 'kasan_mapping_offset' must start with 0x (got %q)", cfgPath, out.KASANMappingOffset)
		}
	}

	// Merge [gn_args] and [arch.<arch>.gn_args].
	gnMerged := map[string]string{}
	for _, entry := range []struct {
		label string
		raw   any
	}{
		{"gn_args", data["gn_args"]},
		{fmt.Sprintf("arch.%s.gn_args", archInfo.Canonical), archCfg["gn_args"]},
	} {
		if entry.raw == nil {
			continue
		}
		tbl, err := asTable(entry.raw, cfgPath, "["+entry.label+"]")
		if err != nil {
			return nil, err
		}
		for k, v := range tbl {
			if !validGNArgNameRe.MatchString(k) {
				return nil, fmt.Errorf("%s: invalid GN argument name %q in [%s]", cfgPath, k, entry.label)
			}
			if k == "board" || k == "build_type" || k == "defconfig_files" || k == "syscall_mode" {
				return nil, fmt.Errorf("%s: set %q at top level instead of [%s]", cfgPath, k, entry.label)
			}
			formatted, err := formatGNValue(v, cfgPath, k)
			if err != nil {
				return nil, err
			}
			gnMerged[k] = formatted
		}
	}
	gnKeys := make([]string, 0, len(gnMerged))
	for k := range gnMerged {
		gnKeys = append(gnKeys, k)
	}
	sort.Strings(gnKeys)
	for _, k := range gnKeys {
		out.GNArgs = append(out.GNArgs, fmt.Sprintf("%s=%s", k, gnMerged[k]))
	}

	// Merge [kconfig] and [arch.<arch>.kconfig].
	kcMerged := map[string]string{}
	for _, entry := range []struct {
		label string
		raw   any
	}{
		{"kconfig", data["kconfig"]},
		{fmt.Sprintf("arch.%s.kconfig", archInfo.Canonical), archCfg["kconfig"]},
	} {
		if entry.raw == nil {
			continue
		}
		tbl, err := asTable(entry.raw, cfgPath, "["+entry.label+"]")
		if err != nil {
			return nil, err
		}
		for k, v := range tbl {
			normKey, line, err := formatKconfigEntry(k, v, cfgPath)
			if err != nil {
				return nil, err
			}
			kcMerged[normKey] = line
		}
	}
	kcKeys := make([]string, 0, len(kcMerged))
	for k := range kcMerged {
		kcKeys = append(kcKeys, k)
	}
	sort.Strings(kcKeys)
	for _, k := range kcKeys {
		out.KconfigLines = append(out.KconfigLines, kcMerged[k])
	}

	return out, nil
}

// ResolveBuildTarget maps a parsed config onto the concrete Ninja target name,
// expected output ELF basename under <gn_out>/bin/, and whether in-kernel
// libblueos_executor.a needs to be cross-compiled.
func ResolveBuildTarget(srcDir string, cfg *ParsedBuildConfig) (ninjaTarget, binName string, needsExecutor bool, err error) {
	if cfg.Target != "" {
		clean := strings.TrimPrefix(cfg.Target, "//")
		bn := cfg.BinName
		if bn == "" {
			if idx := strings.LastIndexByte(clean, ':'); idx >= 0 {
				bn = clean[idx+1:]
			} else {
				bn = filepath.Base(clean)
			}
		}
		needsExec := bn == "syz_runner" || strings.Contains(clean, "syz_runner")
		return clean, bn, needsExec, nil
	}

	app := cfg.App
	if app == "" {
		app = "shell"
	}
	if app == "syz_runner" {
		if isDir(filepath.Join(srcDir, "apps", "syz_runner")) {
			bn := cfg.BinName
			if bn == "" {
				bn = "syz_runner"
			}
			return "syz_runner", bn, true, nil
		}
		return "", "", false, proc.UsageError("missing %s/apps/syz_runner; apply BlueOS fuzzing patches or build an upstream target such as -app shell or -target //kernel/kernel:kernel_image", srcDir)
	}

	if app == "shell" {
		bn := cfg.BinName
		if bn == "" {
			bn = "shell"
		}
		if isRegularFile(filepath.Join(srcDir, "shell", "BUILD.gn")) {
			return "shell:shell", bn, false, nil
		}
		if isDir(filepath.Join(srcDir, "apps", "shell")) {
			return "shell", bn, false, nil
		}
		return "shell:shell", bn, false, nil
	}

	if isDir(filepath.Join(srcDir, "apps", app)) {
		bn := cfg.BinName
		if bn == "" {
			bn = app
		}
		return app, bn, false, nil
	}
	if isRegularFile(filepath.Join(srcDir, "example", app, "BUILD.gn")) {
		bn := cfg.BinName
		if bn == "" {
			bn = app + "_example"
		}
		return fmt.Sprintf("example/%s:%s", app, bn), bn, false, nil
	}
	bn := cfg.BinName
	if bn == "" {
		bn = filepath.Base(app)
	}
	return app, bn, false, nil
}

// ValidateBlueOSELF verifies the compiled BlueOS ELF has valid headers, DWARF
// symbols on debug builds, and __sanitizer_cov_trace_pc when KCOV is enabled.
func ValidateBlueOSELF(elfPath, buildType string, requireKCOV bool) error {
	f, err := elf.Open(elfPath)
	if err != nil {
		return fmt.Errorf("open BlueOS ELF %q: %w", elfPath, err)
	}
	defer f.Close()
	if buildType == "debug" {
		if f.Section(".symtab") == nil || f.Section(".debug_info") == nil {
			return fmt.Errorf("debug BlueOS ELF must be unstripped with .symtab and .debug_info: %s", elfPath)
		}
	}
	if requireKCOV {
		syms, err := f.Symbols()
		if err != nil {
			return fmt.Errorf("read ELF symbols from %q: %w", elfPath, err)
		}
		found := false
		for _, s := range syms {
			if s.Section != elf.SHN_UNDEF && s.Name == "__sanitizer_cov_trace_pc" {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("KCOV=1 requires a BlueOS ELF defining __sanitizer_cov_trace_pc: %s", elfPath)
		}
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
		return proc.UsageError("BlueOS source directory not found: %q", srcDir)
	}
	srcAbs, err := realPathAbs(srcDir)
	if err != nil {
		return err
	}
	if !isBlueOSSourceTree(srcAbs) {
		return proc.UsageError("%q does not look like a BlueOS (vivoblueos/kernel) source tree", srcAbs)
	}

	cfgPath := o.Config
	if cfgPath == "" {
		cfgPath = paths.ConfigFile
	}
	if !isRegularFile(cfgPath) {
		return proc.UsageError("BlueOS build config not found: %q", cfgPath)
	}
	cfgAbs, err := realPathAbs(cfgPath)
	if err != nil {
		return err
	}

	cfg, err := ParseBuildConfig(
		cfgAbs, o.Arch, o.Board, o.BuildType, o.SyscallMode,
		o.App, o.Target, o.BinName, srcAbs, rt.Workspace.Root,
	)
	if err != nil {
		return err
	}

	boardGNI := filepath.Join(srcAbs, "build", "boards", cfg.Board+".gni")
	if !isRegularFile(boardGNI) {
		return proc.UsageError("BlueOS board definition not found: %q", boardGNI)
	}

	ninjaTarget, binName, needsExecutor, err := ResolveBuildTarget(srcAbs, cfg)
	if err != nil {
		return err
	}

	sysroot := ResolveSysroot(o.Sysroot)
	if o.Sysroot == "" && cfg.Sysroot != "" {
		sysroot = cfg.Sysroot
	}
	pathEnv := BuildToolchainPATH(os.Getenv("PATH"), sysroot, srcAbs, cfg.Arch.Canonical, o.MuslCrossDir)

	supportsSyscallMode := treeSupportsSyscallMode(srcAbs)
	effSyscallMode := cfg.SyscallMode
	if effSyscallMode != "" && !supportsSyscallMode && o.SyscallMode == "" {
		// Legacy checkouts (such as pinned 97d5d25531ec) do not declare syscall_mode.
		effSyscallMode = ""
	}

	gnSubdir := fmt.Sprintf("%s-%s-kcov%s-kasan%s", cfg.Board, cfg.BuildType, boolTo01(cfg.KCOV), boolTo01(cfg.KASAN))
	if effSyscallMode != "" {
		gnSubdir = fmt.Sprintf("%s-%s-%s-kcov%s-kasan%s", cfg.Board, cfg.BuildType, effSyscallMode, boolTo01(cfg.KCOV), boolTo01(cfg.KASAN))
	}
	gnOut := filepath.Join(srcAbs, "out", gnSubdir)

	var defconfigChain []string
	var kconfigOverrideFile string
	if len(cfg.DefconfigFiles) > 0 || len(cfg.KconfigLines) > 0 {
		baseDefconfig := filepath.Join(srcAbs, "kernel", "kconfig", "config", cfg.Board, cfg.BuildType, "defconfig")
		if !isRegularFile(baseDefconfig) {
			return proc.UsageError("base board defconfig not found: %q", baseDefconfig)
		}
		defconfigChain = append(defconfigChain, baseDefconfig)
		defconfigChain = append(defconfigChain, cfg.DefconfigFiles...)
		if len(cfg.KconfigLines) > 0 {
			kconfigOverrideFile = filepath.Join(srcAbs, "out", fmt.Sprintf("kia-kconfig-%s.conf", gnSubdir))
			defconfigChain = append(defconfigChain, kconfigOverrideFile)
		}
	}

	gnArgsParts := []string{
		fmt.Sprintf(`board="%s"`, cfg.Board),
		fmt.Sprintf(`build_type="%s"`, cfg.BuildType),
	}
	if effSyscallMode != "" && cfg.Board != "none" {
		gnArgsParts = append(gnArgsParts, fmt.Sprintf(`syscall_mode="%s"`, effSyscallMode))
	}
	if len(defconfigChain) > 0 {
		gnArgsParts = append(gnArgsParts, fmt.Sprintf(`defconfig_files="%s"`, strings.Join(defconfigChain, ",")))
	}
	gnArgsParts = append(gnArgsParts, cfg.GNArgs...)
	gnArgsStr := strings.Join(gnArgsParts, " ")

	syzDir := o.SyzkallerDir
	if syzDir == "" {
		syzDir = paths.SyzkallerDir
	}

	cross := cfg.CrossCompile
	if cross == "" {
		cross = cfg.Arch.CrossPrefix
	}

	ninjaArgs := []string{"-C", gnOut}
	if o.Jobs > 0 {
		ninjaArgs = append(ninjaArgs, fmt.Sprintf("-j%d", o.Jobs))
	}
	ninjaArgs = append(ninjaArgs, ninjaTarget)

	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] BlueOS arch=%s board=%s build_type=%s syscall_mode=%s target=%s bin=%s kcov=%t kasan=%t\n",
			cfg.Arch.Canonical, cfg.Board, cfg.BuildType, effSyscallMode, ninjaTarget, binName, cfg.KCOV, cfg.KASAN)
		if needsExecutor {
			fmt.Fprintf(rt.Stdout, "[dry-run] cross-compile libblueos_executor.a from %s using %sg++\n", syzDir, cross)
		}
		if !o.NoGnrtSync {
			fmt.Fprintf(rt.Stdout, "[dry-run] (cd %s) env -u RUSTUP_TOOLCHAIN -u RUSTFLAGS -u RUSTC_BOOTSTRAP gnrt sync --all\n", srcAbs)
		}
		fmt.Fprintf(rt.Stdout, "[dry-run] (cd %s) %s\n", srcAbs,
			proc.FormatCommand("env", []string{"-u", "RUSTUP_TOOLCHAIN", "-u", "RUSTFLAGS", "-u", "RUSTC_BOOTSTRAP", "gn", "gen", gnOut, "--args=" + gnArgsStr}))
		fmt.Fprintf(rt.Stdout, "[dry-run] (cd %s) %s\n", srcAbs,
			proc.FormatCommand("env", append([]string{"-u", "RUSTUP_TOOLCHAIN", "-u", "RUSTFLAGS", "-u", "RUSTC_BOOTSTRAP", "ninja"}, ninjaArgs...)))
		return nil
	}

	gnBin := lookPathIn("gn", pathEnv)
	ninjaBin := lookPathIn("ninja", pathEnv)
	rustcBin := lookPathIn("rustc", pathEnv)
	cargoBin := lookPathIn("cargo", pathEnv)
	for _, req := range []struct{ name, path string }{
		{"gn", gnBin},
		{"ninja", ninjaBin},
		{"rustc", rustcBin},
		{"cargo", cargoBin},
	} {
		if req.path == "" {
			return proc.UsageError("required build tool not found in PATH or %s: %s", sysroot, req.name)
		}
	}

	if cfg.Board != "none" {
		checkTargets := exec.Command("env", "-u", "RUSTUP_TOOLCHAIN", "-u", "RUSTFLAGS", "-u", "RUSTC_BOOTSTRAP", rustcBin, "--print", "target-list")
		checkTargets.Env = append(os.Environ(), "PATH="+pathEnv)
		outBytes, err := checkTargets.Output()
		if err != nil || !hasLine(string(outBytes), cfg.Arch.RustTarget) {
			return proc.UsageError("active rustc (%s) lacks target %q; install BlueOS custom toolchain under %s",
				rustcBin, cfg.Arch.RustTarget, sysroot)
		}
	}

	var kcovWrapper string
	if cfg.KCOV || cfg.KASAN {
		kcovWrapper = o.KcovRustc
		if kcovWrapper == "" {
			for _, cand := range []string{
				filepath.Join(rt.Workspace.Root, "bin", "kcov-rustc"),
				filepath.Join(srcAbs, "tools", "kcov-rustc"),
			} {
				if isExecutableFile(cand) {
					kcovWrapper = cand
					break
				}
			}
		}
		if kcovWrapper == "" || !isExecutableFile(kcovWrapper) {
			return proc.UsageError("KCOV/KASAN enabled in %q, but kcov-rustc wrapper not found (pass -kcov-rustc)", cfgAbs)
		}
		kcovWrapper, _ = realPathAbs(kcovWrapper)
	}

	buildEnv := []string{"PATH=" + pathEnv}
	if os.Getenv("LIBCLANG_PATH") == "" {
		llvmHome := os.Getenv("LLVM_HOME")
		if llvmHome == "" {
			llvmHome = "/llvm-19"
		}
		if isDir(filepath.Join(llvmHome, "lib")) {
			buildEnv = append(buildEnv, "LIBCLANG_PATH="+filepath.Join(llvmHome, "lib"))
		}
	}
	if !cfg.LTO || cfg.KCOV || cfg.KASAN {
		buildEnv = append(buildEnv,
			"CARGO_PROFILE_DEV_LTO=false",
			"CARGO_PROFILE_RELEASE_LTO=false",
			"CARGO_PROFILE_RELDEBUG_LTO=false",
		)
	}

	var execLib string
	if needsExecutor {
		if !isDir(syzDir) {
			return proc.UsageError("syzkaller directory not found: %q (required to link syz_runner)", syzDir)
		}
		syzAbs, err := realPathAbs(syzDir)
		if err != nil {
			return err
		}
		execLib, err = buildBlueOSExecutorLib(ctx, rt, srcAbs, syzAbs, cross, pathEnv)
		if err != nil {
			return err
		}
		buildEnv = append(buildEnv, "BLUEOS_SYZ_EXECUTOR_LIB="+execLib)
	}

	if cfg.KCOV || cfg.KASAN {
		buildEnv = append(buildEnv, "RUSTC_WRAPPER="+kcovWrapper, "SYZOXIDE_KCOV="+boolTo01(cfg.KCOV))
	}
	if cfg.KASAN {
		buildEnv = append(buildEnv, "BLUEOS_KASAN=1", "BLUEOS_KASAN_MAPPING_OFFSET="+cfg.KASANMappingOffset)
	}

	if err := os.MkdirAll(gnOut, 0o755); err != nil {
		return err
	}
	if kconfigOverrideFile != "" {
		content := strings.Join(cfg.KconfigLines, "\n") + "\n"
		if err := os.WriteFile(kconfigOverrideFile, []byte(content), 0o644); err != nil {
			return err
		}
	}

	if !o.NoGnrtSync {
		if err := ensureGnrtSynced(ctx, rt, srcAbs, sysroot, pathEnv, cargoBin); err != nil {
			return err
		}
	}

	buildLog := filepath.Join(srcAbs, "build.log")
	gnEnvArgs := []string{"-u", "RUSTUP_TOOLCHAIN", "-u", "RUSTFLAGS", "-u", "RUSTC_BOOTSTRAP", gnBin, "gen", gnOut, "--args=" + gnArgsStr}
	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name:    "env",
		Args:    gnEnvArgs,
		Dir:     srcAbs,
		Env:     buildEnv,
		LogFile: buildLog,
	}); err != nil {
		return err
	}

	// Invalidate stale reload_autoconf_and_build stamps when executor or kconfig inputs changed.
	expectedELF := filepath.Join(gnOut, "bin", binName)
	if shouldInvalidateStamp(expectedELF, execLib, kconfigOverrideFile) {
		_ = os.Remove(filepath.Join(gnOut, binName+".stamp"))
		_ = os.Remove(filepath.Join(gnOut, "gen", "apps", binName, "bin", binName+"_pass"))
	}

	ninjaEnvArgs := append([]string{"-u", "RUSTUP_TOOLCHAIN", "-u", "RUSTFLAGS", "-u", "RUSTC_BOOTSTRAP", ninjaBin}, ninjaArgs...)
	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name:      "env",
		Args:      ninjaEnvArgs,
		Dir:       srcAbs,
		Env:       buildEnv,
		LogFile:   buildLog,
		AppendLog: true,
	}); err != nil {
		return err
	}

	if !isRegularFile(expectedELF) {
		return fmt.Errorf("expected BlueOS ELF not found after ninja build: %s", expectedELF)
	}
	if err := ValidateBlueOSELF(expectedELF, cfg.BuildType, cfg.KCOV); err != nil {
		return err
	}

	dstAll := filepath.Join(srcAbs, "kernel.all")
	dstBin := filepath.Join(srcAbs, "kernel.bin")
	if err := copyFileSimple(expectedELF, dstAll); err != nil {
		return err
	}
	if rawBin := expectedELF + ".bin"; isRegularFile(rawBin) {
		if err := copyFileSimple(rawBin, dstBin); err != nil {
			return err
		}
	} else if err := copyFileSimple(expectedELF, dstBin); err != nil {
		return err
	}

	stagedCfg := filepath.Join(srcAbs, "kernel-config.toml")
	if cfgAbs != stagedCfg {
		_ = copyFileSimple(cfgAbs, stagedCfg)
	}
	writeBlueOSBuildRecord(srcAbs, cfgAbs, cfg, effSyscallMode, ninjaTarget, gnArgsStr, execLib, dstAll, dstBin)

	fmt.Fprintf(rt.Stdout, "BlueOS build complete: %s (and %s)\n", dstAll, dstBin)
	return nil
}

func buildBlueOSExecutorLib(ctx context.Context, rt *platform.Runtime, srcAbs, syzAbs, cross, pathEnv string) (string, error) {
	cxxBin := os.Getenv("CXX")
	if cxxBin == "" {
		cxxBin = lookPathIn(cross+"g++", pathEnv)
	}
	if cxxBin == "" {
		return "", proc.UsageError("required C++ cross compiler not found: %sg++", cross)
	}
	arBin := findFirstExecutableIn(pathEnv, "llvm-ar", "ar")
	if arBin == "" {
		return "", proc.UsageError("required archive tool not found: llvm-ar or ar")
	}

	syzRev := "unknown"
	if out, err := exec.Command("git", "-C", syzAbs, "rev-parse", "HEAD").Output(); err == nil {
		syzRev = strings.TrimSpace(string(out))
		if diffOut, err := exec.Command("git", "-C", syzAbs, "diff", "--shortstat").Output(); err == nil && strings.TrimSpace(string(diffOut)) != "" {
			syzRev += "+"
		}
	}

	execBuildDir := filepath.Join(srcAbs, "out", "exec-build")
	if err := os.MkdirAll(execBuildDir, 0o755); err != nil {
		return "", err
	}
	execLib := filepath.Join(srcAbs, "libblueos_executor.a")
	cxxFlags := []string{
		"-std=c++17", "-O2", "-fno-omit-frame-pointer",
		"-fno-exceptions", "-fno-rtti", "-fno-use-cxa-atexit",
		"-ffunction-sections", "-fdata-sections",
		"-march=rv64imac", "-mabi=lp64", "-mcmodel=medany",
		"-I" + syzAbs,
		"-I" + filepath.Join(syzAbs, "executor", "_include"),
		"-DGOOS_blueos=1",
		"-DGOARCH_riscv64=1",
		"-DHOSTGOOS_linux=1",
		fmt.Sprintf(`-DGIT_REVISION="%s"`, syzRev),
	}

	execObj := filepath.Join(execBuildDir, "executor.o")
	rtObj := filepath.Join(execBuildDir, "executor_blueos_rt.o")
	env := []string{"PATH=" + pathEnv}

	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name: cxxBin,
		Args: append(append([]string{}, cxxFlags...), "-c", filepath.Join(syzAbs, "executor", "executor.cc"), "-o", execObj),
		Env:  env,
	}); err != nil {
		return "", err
	}
	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name: cxxBin,
		Args: append(append([]string{}, cxxFlags...), "-c", filepath.Join(syzAbs, "executor", "executor_blueos_rt.cc"), "-o", rtObj),
		Env:  env,
	}); err != nil {
		return "", err
	}
	_ = os.Remove(execLib)
	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name: arBin,
		Args: []string{"rcs", execLib, execObj, rtObj},
		Env:  env,
	}); err != nil {
		return "", err
	}
	return execLib, nil
}

func ensureGnrtSynced(ctx context.Context, rt *platform.Runtime, srcAbs, sysroot, pathEnv, cargoBin string) error {
	checkScript := filepath.Join(srcAbs, "build", "scripts", "check_gnrt_sync.py")
	if !isRegularFile(checkScript) {
		return nil
	}
	stateFile := filepath.Join(srcAbs, "external", "vendor", "gnrt_sync_state.json")
	if isRegularFile(stateFile) {
		cmd := exec.CommandContext(ctx, "python3", checkScript, "--root", srcAbs, "--state", "external/vendor/gnrt_sync_state.json")
		cmd.Env = append(os.Environ(), "PATH="+pathEnv)
		if out, err := cmd.Output(); err == nil {
			var res struct {
				Valid bool `json:"valid"`
			}
			if json.Unmarshal(out, &res) == nil && res.Valid {
				return nil
			}
		}
	}

	cleanUnset := []string{
		"-u", "RUSTUP_TOOLCHAIN", "-u", "RUSTFLAGS", "-u", "RUSTC_BOOTSTRAP",
		"-u", "RUSTC_WRAPPER", "-u", "SYZOXIDE_KCOV", "-u", "BLUEOS_KASAN", "-u", "BLUEOS_KASAN_MAPPING_OFFSET",
	}
	gnrtBin := lookPathIn("gnrt", pathEnv)
	if gnrtBin == "" {
		localGnrt := filepath.Join(srcAbs, "out", "host-tools", "bin", "gnrt")
		if isExecutableFile(localGnrt) {
			gnrtBin = localGnrt
		} else if isRegularFile(filepath.Join(srcAbs, "external", "gnrt", "Cargo.toml")) {
			gnrtRoot := filepath.Join(srcAbs, "out", "host-tools")
			installArgs := append(append([]string{}, cleanUnset...),
				cargoBin, "install", "--path", filepath.Join(srcAbs, "external", "gnrt"),
				"--locked", "--bin", "gnrt",
				"--root", gnrtRoot,
				"--target-dir", filepath.Join(srcAbs, "out", "host-tools", "cargo"),
			)
			if err := rt.Runner.Run(ctx, proc.CmdSpec{
				Name: "env",
				Args: installArgs,
				Dir:  srcAbs,
				Env:  []string{"PATH=" + pathEnv},
			}); err != nil {
				return fmt.Errorf("install gnrt: %w", err)
			}
			gnrtBin = filepath.Join(gnrtRoot, "bin", "gnrt")
		} else {
			return proc.UsageError("gnrt not found in PATH and %s/external/gnrt/Cargo.toml is missing", srcAbs)
		}
	}

	syncArgs := append(append([]string{}, cleanUnset...), gnrtBin, "sync", "--all")
	return rt.Runner.Run(ctx, proc.CmdSpec{
		Name: "env",
		Args: syncArgs,
		Dir:  srcAbs,
		Env:  []string{"PATH=" + pathEnv},
	})
}

func treeSupportsSyscallMode(srcAbs string) bool {
	raw, err := os.ReadFile(filepath.Join(srcAbs, "kernel", "scal", "features.gni"))
	if err != nil {
		return false
	}
	return strings.Contains(string(raw), "syscall_mode")
}

func shouldInvalidateStamp(elfPath, execLib, kconfigFile string) bool {
	elfInfo, err := os.Stat(elfPath)
	if err != nil {
		return true
	}
	for _, dep := range []string{execLib, kconfigFile} {
		if dep == "" {
			continue
		}
		if st, err := os.Stat(dep); err == nil && st.ModTime().After(elfInfo.ModTime()) {
			return true
		}
	}
	return false
}

func writeBlueOSBuildRecord(srcAbs, cfgAbs string, cfg *ParsedBuildConfig, syscallMode, ninjaTarget, gnArgsStr, execLib, dstAll, dstBin string) {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n", time.Now().UTC().Format(time.RFC3339))
	if out, err := exec.Command("git", "-C", srcAbs, "rev-parse", "--short=12", "HEAD").Output(); err == nil {
		fmt.Fprintf(&b, "BlueOS: %s\n", strings.TrimSpace(string(out)))
	}
	fmt.Fprintf(&b, "Config: %s\n", cfgAbs)
	fmt.Fprintf(&b, "Arch=%s Board=%s BuildType=%s SyscallMode=%s Target=%s\n",
		cfg.Arch.Canonical, cfg.Board, cfg.BuildType, syscallMode, ninjaTarget)
	fmt.Fprintf(&b, "LTO=%t KCOV=%t KASAN=%t\n", cfg.LTO, cfg.KCOV, cfg.KASAN)
	if cfg.KASAN {
		fmt.Fprintf(&b, "KASAN mapping offset: %s\n", cfg.KASANMappingOffset)
	}
	fmt.Fprintf(&b, "GN args: %s\n", gnArgsStr)
	_ = os.WriteFile(filepath.Join(srcAbs, "build-record.txt"), []byte(b.String()), 0o644)

	var shaBuf strings.Builder
	for _, p := range []string{dstAll, dstBin, execLib} {
		if p == "" || !isRegularFile(p) {
			continue
		}
		if sum, err := sha256File(p); err == nil {
			fmt.Fprintf(&shaBuf, "%s  %s\n", sum, filepath.Base(p))
		}
	}
	if shaBuf.Len() > 0 {
		_ = os.WriteFile(filepath.Join(srcAbs, "images.sha256"), []byte(shaBuf.String()), 0o644)
	}
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func strSet(items ...string) map[string]struct{} {
	s := make(map[string]struct{}, len(items))
	for _, it := range items {
		s[it] = struct{}{}
	}
	return s
}

func mergeKeySets(sets ...map[string]struct{}) map[string]struct{} {
	out := map[string]struct{}{}
	for _, s := range sets {
		for k := range s {
			out[k] = struct{}{}
		}
	}
	return out
}

func unknownKeys(m map[string]any, allowed map[string]struct{}) []string {
	var unk []string
	for k := range m {
		if _, ok := allowed[k]; !ok {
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
	tbl, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: %s must be a TOML table", cfgPath, label)
	}
	return tbl, nil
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

func parseDefconfigs(v any, cfgPath, key, srcDir, wsRoot string) ([]string, error) {
	var rawItems []string
	switch tv := v.(type) {
	case string:
		for _, p := range strings.Split(tv, ",") {
			if s := strings.TrimSpace(p); s != "" {
				rawItems = append(rawItems, s)
			}
		}
	case []any:
		for _, elem := range tv {
			s, err := parseSingleLineStr(elem, cfgPath, key, false)
			if err != nil {
				return nil, err
			}
			for _, p := range strings.Split(s, ",") {
				if trimmed := strings.TrimSpace(p); trimmed != "" {
					rawItems = append(rawItems, trimmed)
				}
			}
		}
	default:
		return nil, fmt.Errorf("%s: '%s' must be a comma-separated string or list of strings", cfgPath, key)
	}

	var resolved []string
	for _, item := range rawItems {
		if filepath.IsAbs(item) {
			if _, err := os.Stat(item); err != nil {
				return nil, fmt.Errorf("%s: '%s' path not found: %s", cfgPath, key, item)
			}
			resolved = append(resolved, item)
			continue
		}
		found := ""
		for _, base := range []string{filepath.Dir(cfgPath), srcDir, wsRoot} {
			if base == "" {
				continue
			}
			cand := filepath.Join(base, item)
			if _, err := os.Stat(cand); err == nil {
				abs, _ := realPathAbs(cand)
				found = abs
				break
			}
		}
		if found == "" {
			return nil, fmt.Errorf("%s: '%s' path not found: %s", cfgPath, key, item)
		}
		resolved = append(resolved, found)
	}
	return resolved, nil
}

func formatGNValue(v any, cfgPath, key string) (string, error) {
	switch tv := v.(type) {
	case bool:
		return strconv.FormatBool(tv), nil
	case int64:
		return strconv.FormatInt(tv, 10), nil
	case string:
		if strings.ContainsAny(tv, "\x00\n\r") {
			return "", fmt.Errorf("%s: gn_args '%s' contains invalid control character", cfgPath, key)
		}
		jb, _ := json.Marshal(tv)
		return string(jb), nil
	case []any:
		elems := make([]string, 0, len(tv))
		for _, x := range tv {
			ex, err := formatGNValue(x, cfgPath, key)
			if err != nil {
				return "", err
			}
			elems = append(elems, ex)
		}
		return "[" + strings.Join(elems, ", ") + "]", nil
	default:
		return "", fmt.Errorf("%s: unsupported TOML value type for gn_args '%s'", cfgPath, key)
	}
}

func formatKconfigEntry(rawKey string, v any, cfgPath string) (string, string, error) {
	key := rawKey
	if !strings.HasPrefix(key, "CONFIG_") {
		key = "CONFIG_" + key
	}
	if !validKconfigKeyRe.MatchString(key) {
		return "", "", fmt.Errorf("%s: invalid kconfig symbol name %q (expected CONFIG_<UPPER_SNAKE>)", cfgPath, rawKey)
	}
	switch tv := v.(type) {
	case bool:
		if tv {
			return key, key + "=y", nil
		}
		return key, "# " + key + " is not set", nil
	case int64:
		return key, fmt.Sprintf("%s=%d", key, tv), nil
	case string:
		if strings.ContainsAny(tv, "\x00\n\r\"") {
			return "", "", fmt.Errorf("%s: kconfig '%s' contains invalid character", cfgPath, rawKey)
		}
		if tv == "y" {
			return key, key + "=y", nil
		}
		if tv == "n" {
			return key, "# " + key + " is not set", nil
		}
		return key, fmt.Sprintf(`%s="%s"`, key, tv), nil
	default:
		return "", "", fmt.Errorf("%s: unsupported TOML value type for kconfig '%s'", cfgPath, rawKey)
	}
}

func dedupeStrings(items []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range items {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func boolTo01(b bool) string {
	if b {
		return "1"
	}
	return "0"
}
