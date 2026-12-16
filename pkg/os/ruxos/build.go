package ruxos

import (
	"bytes"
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
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/pelletier/go-toml/v2"
	"github.com/spf13/cobra"
)

var defaultRuxPlatforms = map[string]string{
	"x86_64":  "x86_64-qemu-q35",
	"riscv64": "riscv64-qemu-virt",
	"aarch64": "aarch64-qemu-virt",
}

var defaultKasanOffsets = map[string]string{
	"x86_64":  "0xdfffff9070000000",
	"riscv64": "0xdfffffc8dfc00000",
}

// BuildOpts holds all flags for `kia build ruxos`.
type BuildOpts struct {
	SourceDir     string
	Config        string
	Arch          string
	LogLevel      string
	Jobs          int
	KcovRustc     string
	MuslSrcDir    string
	MuslCrossDir  string
	RustToolchain string
}

// ParsedBuildConfig holds the validated effective settings parsed from ruxos.toml.
type ParsedBuildConfig struct {
	Arch               string
	App                string
	Mode               string
	Log                string
	SMP                int
	Musl               bool
	Bus                string
	Platform           string
	CrossCompile       string
	RustToolchain      string
	LTO                bool
	KCOV               bool
	KASAN              bool
	KASANSeftest       bool
	KASANMappingOffset string
	Features           []string
	AppFeatures        []string
	DebugAssertions    *bool
	OverflowChecks     *bool
	RuxconfigOverrides map[string]any
}

func (t *Platform) newBuildCommand(rt *platform.Runtime) *cobra.Command {
	o := &BuildOpts{}
	cmd := &cobra.Command{
		Use:   "ruxos [flags]",
		Short: "Build RuxOS kernel.elf, kernel.bin, and vmlinux symlink from a RuxOS TOML config",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return t.runBuild(cmd.Context(), rt, o)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"source": "sourcedir",
	}))
	fs.StringVar(&o.SourceDir, "sourcedir", "", "RuxOS source tree (alias: -source)")
	fs.StringVar(&o.Config, "config", "", "RuxOS TOML build config (default: config/ruxos/ruxos.toml)")
	fs.StringVar(&o.Arch, "arch", "", "target architecture: x86_64, riscv64, or aarch64")
	fs.StringVar(&o.LogLevel, "log-level", "", "override RuxOS LOG= level (off|error|warn|info|debug|trace)")
	fs.IntVar(&o.Jobs, "jobs", 0, "max parallel build jobs (0 uses make/cargo default)")
	fs.StringVar(&o.KcovRustc, "kcov-rustc", "", "explicit KCOV/KASAN rustc wrapper path")
	fs.StringVar(&o.MuslSrcDir, "musl-src", "", "local musl source directory to seed ulib/ruxmusl/musl-1.2.3 offline")
	fs.StringVar(&o.MuslCrossDir, "musl-cross-dir", "/opt/musl-cross", "directory containing <arch>-linux-musl-cross toolchains")
	fs.StringVar(&o.RustToolchain, "rust-toolchain", "", "override Rust toolchain (otherwise uses rust_toolchain from TOML)")
	return cmd
}

// ParseBuildConfig strictly parses and validates a RuxOS TOML build config.
func ParseBuildConfig(cfgPath, archCLI, logLevelCLI, srcDir, wsRoot string) (*ParsedBuildConfig, error) {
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
		"app", "mode", "log", "smp", "musl", "bus", "platform",
		"features", "app_features", "cross_compile", "rust_toolchain",
		"lto", "debug_assertions", "debug-assertions", "overflow_checks", "overflow-checks",
	)
	instrKeys := strSet("kcov", "kasan", "kasan_selftest", "kasan_mapping_offset")
	topKeys := mergeKeySets(scalarKeys, instrKeys, strSet("arch", "instrumentation", "ruxconfig"))
	archTableKeys := mergeKeySets(scalarKeys, instrKeys, strSet("ruxconfig"))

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

	targetArchDefault := "x86_64"
	archTables := map[string]any{}
	if av, exists := data["arch"]; exists {
		switch tv := av.(type) {
		case string:
			targetArchDefault = tv
		case map[string]any:
			if unk := unknownKeys(tv, strSet("x86_64", "riscv64", "aarch64")); len(unk) > 0 {
				return nil, fmt.Errorf("%s: unsupported [arch.*] table(s): %s", cfgPath, strings.Join(unk, ", "))
			}
			archTables = tv
		default:
			return nil, fmt.Errorf("%s: 'arch' must be an architecture string or [arch.<name>] table(s)", cfgPath)
		}
	}

	rawArch := archCLI
	if rawArch == "" {
		rawArch = targetArchDefault
	}
	arch, _, err := NormalizeArch(rawArch)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", cfgPath, err)
	}

	archCfg, err := asTable(archTables[arch], cfgPath, fmt.Sprintf("[arch.%s]", arch))
	if err != nil {
		return nil, err
	}
	if unk := unknownKeys(archCfg, archTableKeys); len(unk) > 0 {
		return nil, fmt.Errorf("%s: unknown [arch.%s] key(s): %s", cfgPath, arch, strings.Join(unk, ", "))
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

	var featList, appFeatList []string
	if v, ok := merged["features"]; ok {
		featList, err = parseFeatures(v, cfgPath, "features")
		if err != nil {
			return nil, err
		}
	}
	if v, ok := merged["app_features"]; ok {
		appFeatList, err = parseFeatures(v, cfgPath, "app_features")
		if err != nil {
			return nil, err
		}
	}
	for k, v := range archCfg {
		switch k {
		case "features":
			more, err := parseFeatures(v, cfgPath, fmt.Sprintf("arch.%s.features", arch))
			if err != nil {
				return nil, err
			}
			featList = append(featList, more...)
		case "app_features":
			more, err := parseFeatures(v, cfgPath, fmt.Sprintf("arch.%s.app_features", arch))
			if err != nil {
				return nil, err
			}
			appFeatList = append(appFeatList, more...)
		case "ruxconfig":
		default:
			merged[k] = v
		}
	}

	out := &ParsedBuildConfig{
		Arch:               arch,
		App:                "apps/c/dl",
		Mode:               "reldebug",
		Log:                "warn",
		SMP:                1,
		Musl:               true,
		Platform:           defaultRuxPlatforms[arch],
		Features:           dedupeStrings(featList),
		AppFeatures:        dedupeStrings(appFeatList),
		RuxconfigOverrides: map[string]any{},
	}

	if v, ok := merged["app"]; ok {
		s, err := parseSingleLineStr(v, cfgPath, "app", false)
		if err != nil {
			return nil, err
		}
		out.App = s
	}
	if v, ok := merged["mode"]; ok {
		s, err := parseSingleLineStr(v, cfgPath, "mode", false)
		if err != nil {
			return nil, err
		}
		switch s {
		case "release", "debug", "reldebug":
			out.Mode = s
		default:
			return nil, fmt.Errorf("%s: 'mode' must be 'release', 'debug', or 'reldebug' (got %q)", cfgPath, s)
		}
	}
	if logLevelCLI != "" {
		out.Log = logLevelCLI
	} else if v, ok := merged["log"]; ok {
		s, err := parseSingleLineStr(v, cfgPath, "log", false)
		if err != nil {
			return nil, err
		}
		out.Log = s
	}
	switch out.Log {
	case "off", "error", "warn", "info", "debug", "trace":
	default:
		return nil, fmt.Errorf("%s: log level must be one of off/error/warn/info/debug/trace (got %q)", cfgPath, out.Log)
	}

	smpExplicit := false
	if v, ok := merged["smp"]; ok {
		n, err := parsePosInt(v, cfgPath, "smp")
		if err != nil {
			return nil, err
		}
		out.SMP = n
		smpExplicit = true
	}
	if v, ok := merged["musl"]; ok {
		b, err := parseBoolOrInt(v, cfgPath, "musl")
		if err != nil {
			return nil, err
		}
		out.Musl = b
	}
	if v, ok := merged["bus"]; ok {
		s, err := parseSingleLineStr(v, cfgPath, "bus", true)
		if err != nil {
			return nil, err
		}
		if s != "" && s != "pci" && s != "mmio" {
			return nil, fmt.Errorf("%s: 'bus' must be 'pci' or 'mmio' (got %q)", cfgPath, s)
		}
		out.Bus = s
	}
	if out.Bus == "" {
		if arch == "riscv64" || arch == "aarch64" {
			out.Bus = "mmio"
		} else {
			out.Bus = "pci"
		}
	}
	if v, ok := merged["platform"]; ok {
		s, err := parseSingleLineStr(v, cfgPath, "platform", false)
		if err != nil {
			return nil, err
		}
		resolved, err := resolvePlatformSpec(s, cfgPath, srcDir, wsRoot)
		if err != nil {
			return nil, err
		}
		out.Platform = resolved
	}
	if v, ok := merged["cross_compile"]; ok {
		s, err := parseSingleLineStr(v, cfgPath, "cross_compile", true)
		if err != nil {
			return nil, err
		}
		out.CrossCompile = s
	}
	if v, ok := merged["rust_toolchain"]; ok {
		s, err := parseSingleLineStr(v, cfgPath, "rust_toolchain", true)
		if err != nil {
			return nil, err
		}
		out.RustToolchain = s
	}
	if v, ok := merged["lto"]; ok {
		b, err := parseBoolOrInt(v, cfgPath, "lto")
		if err != nil {
			return nil, err
		}
		out.LTO = b
	}
	if v, ok := merged["debug-assertions"]; ok {
		b, err := parseBoolOrInt(v, cfgPath, "debug-assertions")
		if err != nil {
			return nil, err
		}
		out.DebugAssertions = &b
	} else if v, ok := merged["debug_assertions"]; ok {
		b, err := parseBoolOrInt(v, cfgPath, "debug_assertions")
		if err != nil {
			return nil, err
		}
		out.DebugAssertions = &b
	}
	if v, ok := merged["overflow-checks"]; ok {
		b, err := parseBoolOrInt(v, cfgPath, "overflow-checks")
		if err != nil {
			return nil, err
		}
		out.OverflowChecks = &b
	} else if v, ok := merged["overflow_checks"]; ok {
		b, err := parseBoolOrInt(v, cfgPath, "overflow_checks")
		if err != nil {
			return nil, err
		}
		out.OverflowChecks = &b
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
	if v, ok := merged["kasan_selftest"]; ok {
		b, err := parseBoolOrInt(v, cfgPath, "kasan_selftest")
		if err != nil {
			return nil, err
		}
		out.KASANSeftest = b
	}

	if out.KASANSeftest && !out.KASAN {
		return nil, fmt.Errorf("%s: 'kasan_selftest' requires 'kasan' to be enabled", cfgPath)
	}
	if out.LTO && (out.KCOV || out.KASAN) {
		return nil, fmt.Errorf("%s: 'lto' must be false when 'kcov' or 'kasan' is enabled", cfgPath)
	}
	if out.KASAN {
		if arch == "aarch64" {
			return nil, fmt.Errorf("%s: KASAN is unsupported on aarch64", cfgPath)
		}
		if v, ok := merged["kasan_mapping_offset"]; ok {
			s, err := parseSingleLineStr(v, cfgPath, "kasan_mapping_offset", false)
			if err != nil {
				return nil, err
			}
			out.KASANMappingOffset = s
		} else {
			out.KASANMappingOffset = defaultKasanOffsets[arch]
		}
		if !strings.HasPrefix(out.KASANMappingOffset, "0x") {
			return nil, fmt.Errorf("%s: 'kasan_mapping_offset' must start with 0x (got %q)", cfgPath, out.KASANMappingOffset)
		}
	}

	// Merge [ruxconfig] and [arch.<arch>.ruxconfig].
	for _, entry := range []struct {
		label string
		raw   any
	}{
		{"ruxconfig", data["ruxconfig"]},
		{fmt.Sprintf("arch.%s.ruxconfig", arch), archCfg["ruxconfig"]},
	} {
		if entry.raw == nil {
			continue
		}
		tbl, err := asTable(entry.raw, cfgPath, "["+entry.label+"]")
		if err != nil {
			return nil, err
		}
		for rk, rv := range tbl {
			if _, isNested := rv.(map[string]any); isNested {
				return nil, fmt.Errorf("%s: [%s] does not support nested subtable %q", cfgPath, entry.label, rk)
			}
			if rk == "" || strings.ContainsAny(rk, "\x00\n\r=") {
				return nil, fmt.Errorf("%s: invalid ruxconfig key %q", cfgPath, rk)
			}
			if rk == "arch" || rk == "platform" || rk == "family" {
				return nil, fmt.Errorf("%s: set %q via -arch/platform instead of [ruxconfig]", cfgPath, rk)
			}
			if rk == "smp" {
				if smpExplicit {
					return nil, fmt.Errorf("%s: cannot set both 'smp' and 'ruxconfig.smp'", cfgPath)
				}
				n, err := parsePosInt(rv, cfgPath, "ruxconfig.smp")
				if err != nil {
					return nil, err
				}
				out.SMP = n
				continue
			}
			out.RuxconfigOverrides[rk] = rv
		}
	}

	return out, nil
}

// MergePlatformConfig loads basePlatTOML, applies [ruxconfig] overrides, writes
// outConfigTOML, and returns the resolved platform name.
func MergePlatformConfig(basePlatTOML, outConfigTOML string, overrides map[string]any) (string, error) {
	raw, err := os.ReadFile(basePlatTOML)
	if err != nil {
		return "", err
	}
	var tbl map[string]any
	if err := toml.Unmarshal(raw, &tbl); err != nil {
		return "", err
	}
	if tbl == nil {
		tbl = map[string]any{}
	}
	if len(overrides) == 0 {
		if err := os.WriteFile(outConfigTOML, raw, 0o644); err != nil {
			return "", err
		}
		if p, ok := tbl["platform"].(string); ok {
			return p, nil
		}
		return "", nil
	}
	for k, v := range overrides {
		tbl[k] = v
	}
	keys := make([]string, 0, len(tbl))
	for k := range tbl {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b strings.Builder
	for _, k := range keys {
		v := tbl[k]
		keyOut := k
		if !isSimpleKey(k) {
			jb, _ := json.Marshal(k)
			keyOut = string(jb)
		}
		switch tv := v.(type) {
		case string:
			jb, _ := json.Marshal(tv)
			fmt.Fprintf(&b, "%s = %s\n", keyOut, string(jb))
		case bool:
			fmt.Fprintf(&b, "%s = %q\n", keyOut, strconv.FormatBool(tv))
		case int64:
			fmt.Fprintf(&b, "%s = %q\n", keyOut, strconv.FormatInt(tv, 10))
		case []any:
			var pairs []string
			for _, item := range tv {
				if row, ok := item.([]any); ok {
					var elems []string
					for _, x := range row {
						jb, _ := json.Marshal(fmt.Sprint(x))
						elems = append(elems, string(jb))
					}
					pairs = append(pairs, "["+strings.Join(elems, ", ")+"]")
				}
			}
			fmt.Fprintf(&b, "%s = [%s]\n", keyOut, strings.Join(pairs, ", "))
		default:
			jb, _ := json.Marshal(fmt.Sprint(v))
			fmt.Fprintf(&b, "%s = %s\n", keyOut, string(jb))
		}
	}
	if err := os.WriteFile(outConfigTOML, []byte(b.String()), 0o644); err != nil {
		return "", err
	}
	if p, ok := tbl["platform"].(string); ok {
		return p, nil
	}
	return "", nil
}

// ValidateRuxOSELF checks unstripped debug info and optional KCOV symbol via debug/elf.
func ValidateRuxOSELF(elfPath, mode string, requireKCOV bool) error {
	f, err := elf.Open(elfPath)
	if err != nil {
		return fmt.Errorf("open RuxOS ELF %q: %w", elfPath, err)
	}
	defer f.Close()
	if mode != "release" {
		if f.Section(".symtab") == nil || f.Section(".debug_info") == nil {
			return fmt.Errorf("kernel ELF must be unstripped with debug info (.symtab and .debug_info): %s", elfPath)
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
			return fmt.Errorf("KCOV=1 requires a kernel ELF defining __sanitizer_cov_trace_pc: %s", elfPath)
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
		return proc.UsageError("RuxOS source directory not found: %q", srcDir)
	}
	srcAbs, err := realPathAbs(srcDir)
	if err != nil {
		return err
	}
	if !isRegularFile(filepath.Join(srcAbs, "Makefile")) || !isDir(filepath.Join(srcAbs, "modules", "ruxruntime")) {
		return proc.UsageError("%q does not look like a RuxOS source tree", srcAbs)
	}

	cfgPath := o.Config
	if cfgPath == "" {
		cfgPath = paths.ConfigFile
	}
	if !isRegularFile(cfgPath) {
		return proc.UsageError("RuxOS build config not found: %q", cfgPath)
	}
	cfgAbs, err := realPathAbs(cfgPath)
	if err != nil {
		return err
	}

	cfg, err := ParseBuildConfig(cfgAbs, o.Arch, o.LogLevel, srcAbs, rt.Workspace.Root)
	if err != nil {
		return err
	}
	if o.RustToolchain != "" {
		cfg.RustToolchain = o.RustToolchain
	}

	app := cfg.App
	if app == "apps/c/syz-loader" && !isDir(filepath.Join(srcAbs, app)) && isDir(filepath.Join(srcAbs, "apps", "c", "dl")) {
		fmt.Fprintf(rt.Stderr, "note: %s/%s not found; falling back to apps/c/dl for unpatched RuxOS tree\n", srcAbs, app)
		app = "apps/c/dl"
	}
	if !isDir(filepath.Join(srcAbs, app)) {
		return proc.UsageError("application directory not found: %s/%s", srcAbs, app)
	}
	appName := filepath.Base(app)

	features := append([]string{}, cfg.Features...)
	has9p := containsStr(features, "virtio-9p")
	if !has9p {
		if raw, err := os.ReadFile(filepath.Join(srcAbs, app, "features.txt")); err == nil && strings.Contains(string(raw), "virtio-9p") {
			has9p = true
		}
	}
	if has9p && containsStr(features, "blkfs") {
		rtLib, _ := os.ReadFile(filepath.Join(srcAbs, "modules", "ruxruntime", "src", "lib.rs"))
		if !strings.Contains(string(rtLib), "try_init_blkfs") {
			fmt.Fprintf(rt.Stderr, "note: unpatched RuxOS cannot co-mount blkfs and virtio-9p at '/'; omitting blkfs/fatfs\n")
			var filtered []string
			for _, f := range features {
				if f != "blkfs" && f != "fatfs" {
					filtered = append(filtered, f)
				}
			}
			features = filtered
		}
	}

	if cfg.KASAN && !isRegularFile(filepath.Join(srcAbs, "modules", "ruxhal", "src", "kasan.rs")) {
		return proc.UsageError("KASAN enabled in %q, but %s/modules/ruxhal/src/kasan.rs is missing", cfgAbs, srcAbs)
	}
	if cfg.KCOV &&
		!isRegularFile(filepath.Join(srcAbs, "modules", "ruxtask", "src", "kcov.rs")) &&
		!isRegularFile(filepath.Join(srcAbs, "modules", "ruxfs", "src", "kcov.rs")) {
		return proc.UsageError("KCOV enabled in %q, but RuxOS KCOV runtime files are missing in %s", cfgAbs, srcAbs)
	}

	cross := cfg.CrossCompile
	if cross == "" {
		cross = cfg.Arch + "-linux-musl-"
	}
	muslYN := "n"
	if cfg.Musl {
		muslYN = "y"
	}
	if cfg.KASAN {
		features = dedupeStrings(append(features, "kasan"))
	}

	basePlatTOML := cfg.Platform
	if !isRegularFile(basePlatTOML) {
		basePlatTOML = filepath.Join(srcAbs, "platforms", cfg.Platform+".toml")
		if !isRegularFile(basePlatTOML) {
			return proc.UsageError("RuxOS platform config not found: %q", basePlatTOML)
		}
	}

	targetRoot := filepath.Join(srcAbs, "target")
	outConfig := filepath.Join(targetRoot, ".ruxconfig.toml")
	makeOutDir := filepath.Join(targetRoot, "ruxos-elf")

	makeArgs := []string{"-C", srcAbs}
	if o.Jobs > 0 {
		makeArgs = append(makeArgs, fmt.Sprintf("-j%d", o.Jobs))
	}
	makeArgs = append(makeArgs,
		"ARCH="+cfg.Arch,
		"BUS="+cfg.Bus,
		"A="+app,
		"MODE="+cfg.Mode,
		"LOG="+cfg.Log,
		fmt.Sprintf("SMP=%d", cfg.SMP),
		"MUSL="+muslYN,
		"CROSS_COMPILE="+cross,
		"OUT_DIR="+makeOutDir,
		"FEATURES="+strings.Join(features, " "),
	)

	makefileBytes, _ := os.ReadFile(filepath.Join(srcAbs, "Makefile"))
	supportsTargetDir := strings.Contains(string(makefileBytes), "TARGET_DIR")
	if supportsTargetDir {
		subdir := fmt.Sprintf("build-%s-%s-kcov%s-kasan%s-selftest%s",
			appName, cfg.Mode, boolTo01(cfg.KCOV), boolTo01(cfg.KASAN), boolTo01(cfg.KASANSeftest))
		makeArgs = append(makeArgs, "TARGET_DIR="+filepath.Join(targetRoot, subdir))
	}
	if len(cfg.RuxconfigOverrides) > 0 || isRegularFile(cfg.Platform) {
		makeArgs = append(makeArgs, "PLATFORM="+outConfig, "RUX_PLATFORM="+outConfig)
	} else {
		makeArgs = append(makeArgs, "PLATFORM="+cfg.Platform)
	}
	if len(cfg.AppFeatures) > 0 {
		makeArgs = append(makeArgs, "APP_FEATURES="+strings.Join(cfg.AppFeatures, " "))
	}

	isGitRepo := exec.Command("git", "-C", srcAbs, "rev-parse", "--is-inside-work-tree").Run() == nil
	if !isGitRepo ||
		(cfg.Arch != "riscv64" && !containsStr(features, "lwip")) ||
		(cfg.Arch == "riscv64" && isRegularFile(filepath.Join(srcAbs, "patches", "opensbi", "Makefile")) && !containsStr(features, "lwip")) {
		makeArgs = append(makeArgs, "run_prebuild=")
	}

	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] RuxOS arch=%s app=%s mode=%s smp=%d kcov=%t kasan=%t\n",
			cfg.Arch, app, cfg.Mode, cfg.SMP, cfg.KCOV, cfg.KASAN)
		fmt.Fprintf(rt.Stdout, "[dry-run] %s\n", proc.FormatCommand("make", makeArgs))
		return nil
	}

	pathEnv := os.Getenv("PATH")
	home := os.Getenv("HOME")
	if home == "" {
		home = "/root"
	}
	cargoBinDir := filepath.Join(home, ".cargo", "bin")
	if isDir(cargoBinDir) && !strings.Contains(":"+pathEnv+":", ":"+cargoBinDir+":") {
		pathEnv = cargoBinDir + ":" + pathEnv
	}
	for _, candDir := range []string{
		filepath.Join(o.MuslCrossDir, cfg.Arch+"-linux-musl-cross", "bin"),
		filepath.Join("/opt/musl-cross", cfg.Arch+"-linux-musl-cross", "bin"),
	} {
		if isDir(candDir) && !strings.Contains(":"+pathEnv+":", ":"+candDir+":") {
			pathEnv = candDir + ":" + pathEnv
			break
		}
	}
	_ = os.Setenv("PATH", pathEnv)

	for _, tool := range []string{"cargo", "rustc", "rust-objcopy", cross + "gcc"} {
		if _, err := exec.LookPath(tool); err != nil {
			return proc.UsageError("required tool not found: %s", tool)
		}
	}

	var kcovWrapper string
	if cfg.KCOV {
		if o.KcovRustc != "" {
			kcovWrapper = o.KcovRustc
		} else if isExecutableFile(filepath.Join(srcAbs, "tools", "kcov-rustc.sh")) {
			kcovWrapper = filepath.Join(srcAbs, "tools", "kcov-rustc.sh")
		} else {
			return proc.UsageError("KCOV=1 requires -kcov-rustc or executable %s/tools/kcov-rustc.sh", srcAbs)
		}
		if !isExecutableFile(kcovWrapper) {
			return proc.UsageError("KCOV rustc wrapper %q is not executable", kcovWrapper)
		}
	} else if cfg.KASAN {
		if o.KcovRustc != "" && isExecutableFile(o.KcovRustc) {
			kcovWrapper = o.KcovRustc
		} else {
			shimDir, err := os.MkdirTemp("", "kia-ruxos-kasan-*")
			if err != nil {
				return err
			}
			defer os.RemoveAll(shimDir)
			kcovWrapper = filepath.Join(shimDir, "ruxos-kasan-rustc.sh")
			if err := os.WriteFile(kcovWrapper, []byte(selectiveKasanWrapperScript), 0o755); err != nil {
				return err
			}
		}
	}

	if err := os.MkdirAll(makeOutDir, 0o755); err != nil {
		return err
	}
	platName, err := MergePlatformConfig(basePlatTOML, outConfig, cfg.RuxconfigOverrides)
	if err != nil {
		return err
	}
	if platName == "" {
		platName = defaultRuxPlatforms[cfg.Arch]
	}

	// Seed offline musl sources when present.
	if cfg.Musl && !isRegularFile(filepath.Join(srcAbs, "ulib", "ruxmusl", "musl-1.2.3", "configure")) {
		for _, cand := range []string{
			o.MuslSrcDir,
			filepath.Join(rt.Workspace.Root, "kernel", "ruxos", "ulib", "ruxmusl", "musl-1.2.3"),
		} {
			if cand != "" && isRegularFile(filepath.Join(cand, "configure")) {
				_ = rt.Runner.Run(ctx, proc.CmdSpec{Name: "cp", Args: []string{"-a", cand, filepath.Join(srcAbs, "ulib", "ruxmusl", "musl-1.2.3")}})
				break
			}
		}
	}

	env := []string{"PATH=" + pathEnv}
	if cfg.RustToolchain != "" {
		if out, err := exec.Command("rustup", "toolchain", "list").Output(); err == nil {
			for _, ln := range strings.Split(string(out), "\n") {
				if strings.HasPrefix(strings.TrimSpace(ln), cfg.RustToolchain) {
					env = append(env, "RUSTUP_TOOLCHAIN="+cfg.RustToolchain)
					break
				}
			}
		}
	}
	if !cfg.LTO || cfg.KCOV || cfg.KASAN {
		env = append(env,
			"CARGO_PROFILE_DEV_LTO=false",
			"CARGO_PROFILE_RELEASE_LTO=false",
			"CARGO_PROFILE_RELDEBUG_LTO=false",
		)
	}
	if cfg.DebugAssertions != nil {
		v := strconv.FormatBool(*cfg.DebugAssertions)
		env = append(env, "CARGO_PROFILE_RELEASE_DEBUG_ASSERTIONS="+v, "CARGO_PROFILE_RELDEBUG_DEBUG_ASSERTIONS="+v)
	}
	if cfg.OverflowChecks != nil {
		v := strconv.FormatBool(*cfg.OverflowChecks)
		env = append(env, "CARGO_PROFILE_RELEASE_OVERFLOW_CHECKS="+v, "CARGO_PROFILE_RELDEBUG_OVERFLOW_CHECKS="+v)
	}
	if o.Jobs > 0 {
		env = append(env, fmt.Sprintf("CARGO_BUILD_JOBS=%d", o.Jobs))
	}
	if kcovWrapper != "" {
		env = append(env, "RUSTC_WRAPPER="+kcovWrapper)
	} else {
		env = append(env, "RUSTC_WRAPPER=")
	}
	if cfg.KASAN {
		env = append(env, "RUXOS_KASAN=1", "RUXOS_KASAN_MAPPING_OFFSET="+cfg.KASANMappingOffset)
		if cfg.KASANSeftest {
			env = append(env, "RUX_KASAN_SELFTEST=1")
		}
	} else {
		env = append(env, "RUXOS_KASAN=", "RUXOS_KASAN_MAPPING_OFFSET=", "RUX_KASAN_SELFTEST=")
	}

	// Track pre-existing C objects so newly built objects can be cleaned post-build.
	preexisting := map[string]bool{}
	for _, pat := range []string{"*.o", "*.d"} {
		matches, _ := filepath.Glob(filepath.Join(srcAbs, app, pat))
		for _, p := range matches {
			preexisting[p] = true
		}
	}

	writeRuxOSBuildRecord(rt.Workspace.Root, srcAbs, cfgAbs, cfg, app, platName, features, makeArgs)

	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name:    "make",
		Args:    makeArgs,
		Env:     env,
		LogFile: filepath.Join(srcAbs, "build.log"),
		Stdout:  rt.Stdout,
		Stderr:  rt.Stderr,
	}); err != nil {
		return err
	}

	builtELF := filepath.Join(makeOutDir, fmt.Sprintf("%s_%s.elf", appName, platName))
	builtBin := filepath.Join(makeOutDir, fmt.Sprintf("%s_%s.bin", appName, platName))
	if !isRegularFile(builtELF) || !isRegularFile(builtBin) {
		return fmt.Errorf("build failed: expected kernel artifacts not found in %s", makeOutDir)
	}
	if err := ValidateRuxOSELF(builtELF, cfg.Mode, cfg.KCOV); err != nil {
		return err
	}

	if err := copyFileSimple(builtELF, filepath.Join(srcAbs, "kernel.elf")); err != nil {
		return err
	}
	if err := copyFileSimple(builtBin, filepath.Join(srcAbs, "kernel.bin")); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(srcAbs, "vmlinux"))
	if err := os.Symlink("kernel.elf", filepath.Join(srcAbs, "vmlinux")); err != nil {
		return err
	}

	shaInputs := []string{"kernel.elf", "kernel.bin"}
	if cfg.Arch == "riscv64" {
		fw := filepath.Join(srcAbs, "patches", "opensbi", "build", "platform", "generic", "firmware", "fw_dynamic.bin")
		if !isRegularFile(fw) {
			return fmt.Errorf("OpenSBI firmware not found after riscv64 build: %s", fw)
		}
		if err := copyFileSimple(fw, filepath.Join(srcAbs, "opensbi.bin")); err != nil {
			return err
		}
		shaInputs = append(shaInputs, "opensbi.bin")
	}

	for _, pat := range []string{"*.o", "*.d"} {
		matches, _ := filepath.Glob(filepath.Join(srcAbs, app, pat))
		for _, p := range matches {
			if !preexisting[p] {
				if !isGitRepo || exec.Command("git", "-C", srcAbs, "ls-files", "--error-unmatch", p).Run() != nil {
					_ = os.Remove(p)
				}
			}
		}
	}

	if isGitRepo {
		if diffOut, err := exec.Command("git", "-C", srcAbs, "diff", "HEAD").Output(); err == nil {
			_ = os.WriteFile(filepath.Join(srcAbs, "kernel.diff"), diffOut, 0o644)
		}
	}

	var shaBuf strings.Builder
	for _, rel := range shaInputs {
		if sum, err := sha256File(filepath.Join(srcAbs, rel)); err == nil {
			fmt.Fprintf(&shaBuf, "%s  %s\n", sum, rel)
		}
	}
	_ = os.WriteFile(filepath.Join(srcAbs, "images.sha256"), []byte(shaBuf.String()), 0o644)
	fmt.Fprintf(rt.Stdout, "RuxOS kernel artifacts and build record saved in %s\n", srcAbs)
	return nil
}

const selectiveKasanWrapperScript = `#!/usr/bin/env bash
set -euo pipefail
rustc_bin="$1"
shift
crate_name=""
target_triple=""
args=("$@")
for ((i = 0; i < ${#args[@]}; i++)); do
    case "${args[$i]}" in
        --crate-name) ((i + 1 < ${#args[@]})) && crate_name="${args[$((i + 1))]}" ;;
        --crate-name=*) crate_name="${args[$i]#--crate-name=}" ;;
        --target) ((i + 1 < ${#args[@]})) && target_triple="${args[$((i + 1))]}" ;;
        --target=*) target_triple="${args[$i]#--target=}" ;;
    esac
done
extra_flags=()
case "$target_triple" in
    x86_64-unknown-none | riscv64gc-unknown-none-elf)
        case "$crate_name" in
            ruxruntime | ruxmm | ruxtask | ruxnet | ruxdriver | ruxfdtable | ruxfutex | axsync)
                if [[ "${RUXOS_KASAN:-0}" == "1" && -n "${RUXOS_KASAN_MAPPING_OFFSET:-}" ]]; then
                    extra_flags+=(-Z sanitizer=kernel-address -C "llvm-args=-asan-mapping-offset=${RUXOS_KASAN_MAPPING_OFFSET}")
                fi
                ;;
        esac
        ;;
esac
exec "$rustc_bin" "${args[@]}" "${extra_flags[@]}"
`

func writeRuxOSBuildRecord(wsRoot, srcAbs, cfgAbs string, cfg *ParsedBuildConfig, app, platName string, features, makeArgs []string) {
	var b bytes.Buffer
	fmt.Fprintf(&b, "%s\n", time.Now().UTC().Format(time.RFC3339))
	if out, err := exec.Command("git", "-C", wsRoot, "rev-parse", "--short=12", "HEAD").Output(); err == nil {
		fmt.Fprintf(&b, "Workspace: %s\n", strings.TrimSpace(string(out)))
	}
	if out, err := exec.Command("git", "-C", srcAbs, "rev-parse", "--short=12", "HEAD").Output(); err == nil {
		fmt.Fprintf(&b, "RuxOS commit: %s\n", strings.TrimSpace(string(out)))
	}
	fmt.Fprintf(&b, "Config: %s\n", cfgAbs)
	fmt.Fprintf(&b, "Arch=%s App=%s Mode=%s Log=%s SMP=%d BUS=%s Platform=%s\n",
		cfg.Arch, app, cfg.Mode, cfg.Log, cfg.SMP, cfg.Bus, platName)
	fmt.Fprintf(&b, "Features=%s\n", strings.Join(features, " "))
	fmt.Fprintf(&b, "KCOV=%s KASAN=%s KASAN_SELFTEST=%s\n", boolTo01(cfg.KCOV), boolTo01(cfg.KASAN), boolTo01(cfg.KASANSeftest))
	fmt.Fprintf(&b, "Command: %s\n", proc.FormatCommand("make", makeArgs))
	_ = os.WriteFile(filepath.Join(srcAbs, "build-record.txt"), b.Bytes(), 0o644)
}

func resolvePlatformSpec(val, cfgPath, srcDir, wsRoot string) (string, error) {
	if !strings.Contains(val, "/") && !strings.HasSuffix(val, ".toml") {
		return val, nil
	}
	if filepath.IsAbs(val) {
		if isRegularFile(val) {
			return val, nil
		}
		return "", fmt.Errorf("%s: 'platform' path not found: %s", cfgPath, val)
	}
	for _, base := range []string{filepath.Dir(cfgPath), srcDir, wsRoot} {
		if base == "" {
			continue
		}
		cand := filepath.Join(base, val)
		if isRegularFile(cand) {
			abs, _ := realPathAbs(cand)
			return abs, nil
		}
	}
	return "", fmt.Errorf("%s: 'platform' path not found: %s", cfgPath, val)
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

func strSet(keys ...string) map[string]bool {
	m := make(map[string]bool, len(keys))
	for _, k := range keys {
		m[k] = true
	}
	return m
}

func mergeKeySets(sets ...map[string]bool) map[string]bool {
	out := map[string]bool{}
	for _, s := range sets {
		for k, v := range s {
			out[k] = v
		}
	}
	return out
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
	if iv, ok := v.(int64); ok && iv >= 1 {
		return int(iv), nil
	}
	return 0, fmt.Errorf("%s: '%s' must be an integer >= 1", cfgPath, key)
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
		if strings.ContainsAny(tok, "\x00\n\r") {
			return nil, fmt.Errorf("%s: '%s' contains invalid feature token: %q", cfgPath, key, tok)
		}
	}
	return tokens, nil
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

func containsStr(slice []string, target string) bool {
	for _, s := range slice {
		if s == target {
			return true
		}
	}
	return false
}

func isSimpleKey(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return s != ""
}

func boolTo01(b bool) string {
	if b {
		return "1"
	}
	return "0"
}
