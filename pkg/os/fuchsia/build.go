package fuchsia

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/pelletier/go-toml/v2"
	"github.com/spf13/cobra"
)

// BuildOpts holds flags for `kia build fuchsia`.
type BuildOpts struct {
	SourceDir       string
	Config          string
	OutDir          string
	Arch            string
	Product         string
	CompilationMode string
	Variants        []string
	With            []string
	WithBase        []string
	GNArgs          []string
	Targets         []string
	Jobs            int
	SkipSet         bool
	Clean           bool
	NoRefresh       bool
}

// ParsedBuildConfig holds the validated settings loaded from fuchsia.toml.
type ParsedBuildConfig struct {
	Product          string
	Board            string
	OutDir           string
	CompilationMode  string
	RBEMode          string
	IncludeClippy    bool
	Variants         []string
	With             []string
	WithBase         []string
	GNArgs           []string
	FxfsSize         string
	DecompressDWARF  bool
	EmbedSyzExecutor bool
}

type rawBuildConfig struct {
	Product         *string           `toml:"product"`
	Board           *string           `toml:"board"`
	OutDir          *string           `toml:"out_dir"`
	CompilationMode *string           `toml:"compilation_mode"`
	RBEMode         *string           `toml:"rbe_mode"`
	IncludeClippy   *bool             `toml:"include_clippy"`
	Variants        []string          `toml:"variants"`
	With            []string          `toml:"with"`
	WithBase        []string          `toml:"with_base"`
	GNArgs          []string          `toml:"gn_args"`
	Artifacts       *rawArtifactsConf `toml:"artifacts"`
}

type rawArtifactsConf struct {
	FxfsSize         *string `toml:"fxfs_size"`
	DecompressDWARF  *bool   `toml:"decompress_dwarf"`
	EmbedSyzExecutor *bool   `toml:"embed_syz_executor"`
}

func (t *Platform) newBuildCommand(rt *platform.Runtime) *cobra.Command {
	o := &BuildOpts{}
	cmd := &cobra.Command{
		Use:   "fuchsia [flags] [-- EXTRA_FX_BUILD_ARGS...]",
		Short: "Configure and build a Fuchsia (Zircon) tree via fx set and fx build",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			_, extra, err := splitPositionalAndExtra(cmd, args, 0)
			if err != nil {
				return err
			}
			return t.runBuild(cmd, rt, o, extra)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"source": "sourcedir",
		"board":  "arch",
	}))
	fs.StringVar(&o.SourceDir, "sourcedir", "", "Fuchsia source checkout root (alias: -source)")
	fs.StringVar(&o.Config, "config", "", "Fuchsia TOML build config (default: config/fuchsia/fuchsia.toml)")
	fs.StringVar(&o.OutDir, "outdir", "", "override GN build directory (default: out/<board>)")
	fs.StringVar(&o.Arch, "arch", "", "target board/architecture: x64/amd64, arm64/aarch64, riscv64 (alias: -board)")
	fs.StringVar(&o.Product, "product", "", "override Fuchsia product (default from TOML, e.g. core)")
	fs.StringVar(&o.CompilationMode, "compilation-mode", "", "override compilation mode: debug, balanced, release")
	fs.StringSliceVar(&o.Variants, "variant", nil, "GN build variant(s), e.g. kasan or kasan-sancov (repeatable)")
	fs.StringArrayVar(&o.With, "with", nil, "extra GN --with labels (repeatable)")
	fs.StringArrayVar(&o.WithBase, "with-base", nil, "extra GN --with-base labels (repeatable)")
	fs.StringArrayVar(&o.GNArgs, "gn-arg", nil, "extra GN --args entries, e.g. enable_lock_dep=true (repeatable)")
	fs.StringSliceVar(&o.Targets, "target", nil, "scoped fx build target(s), e.g. //zircon/kernel (skips full image refresh)")
	fs.IntVar(&o.Jobs, "jobs", 0, "parallel build jobs passed to fx build -j<N> (0 uses fx default)")
	fs.BoolVar(&o.SkipSet, "skip-set", false, "skip 'fx set' and run incremental 'fx build' against existing args.gn")
	fs.BoolVar(&o.Clean, "clean", false, "run 'fx clean-build' instead of incremental 'fx build'")
	fs.BoolVar(&o.NoRefresh, "no-refresh", false, "skip staging syzkaller/ boot artifacts (zircon.elf, zbi, fxfs.blk) after build")
	return cmd
}

// ParseBuildConfig strictly parses and validates a Fuchsia TOML build config.
func ParseBuildConfig(cfgPath string) (*ParsedBuildConfig, error) {
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", cfgPath, err)
	}

	var parsed rawBuildConfig
	dec := toml.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&parsed); err != nil {
		return nil, fmt.Errorf("%s: invalid Fuchsia TOML config: %w", cfgPath, err)
	}

	out := &ParsedBuildConfig{
		Product:          "core",
		Board:            "x64",
		CompilationMode:  "balanced",
		RBEMode:          "off",
		IncludeClippy:    false,
		FxfsSize:         "2G",
		DecompressDWARF:  true,
		EmbedSyzExecutor: false,
	}

	if parsed.Product != nil && strings.TrimSpace(*parsed.Product) != "" {
		out.Product = strings.TrimSpace(*parsed.Product)
	}
	if parsed.Board != nil && strings.TrimSpace(*parsed.Board) != "" {
		ai, err := NormalizeArch(*parsed.Board)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", cfgPath, err)
		}
		out.Board = ai.Board
	}
	if parsed.OutDir != nil {
		out.OutDir = strings.TrimSpace(*parsed.OutDir)
	}
	if parsed.CompilationMode != nil && strings.TrimSpace(*parsed.CompilationMode) != "" {
		mode := strings.TrimSpace(*parsed.CompilationMode)
		switch mode {
		case "debug", "balanced", "release":
			out.CompilationMode = mode
		default:
			return nil, fmt.Errorf("%s: unsupported compilation_mode %q (expected debug, balanced, or release)", cfgPath, mode)
		}
	}
	if parsed.RBEMode != nil && strings.TrimSpace(*parsed.RBEMode) != "" {
		out.RBEMode = strings.TrimSpace(*parsed.RBEMode)
	}
	if parsed.IncludeClippy != nil {
		out.IncludeClippy = *parsed.IncludeClippy
	}
	out.Variants = cleanStrList(parsed.Variants)
	out.With = cleanStrList(parsed.With)
	out.WithBase = cleanStrList(parsed.WithBase)
	out.GNArgs = cleanStrList(parsed.GNArgs)

	if parsed.Artifacts != nil {
		if parsed.Artifacts.FxfsSize != nil && strings.TrimSpace(*parsed.Artifacts.FxfsSize) != "" {
			out.FxfsSize = strings.TrimSpace(*parsed.Artifacts.FxfsSize)
		}
		if parsed.Artifacts.DecompressDWARF != nil {
			out.DecompressDWARF = *parsed.Artifacts.DecompressDWARF
		}
		if parsed.Artifacts.EmbedSyzExecutor != nil {
			out.EmbedSyzExecutor = *parsed.Artifacts.EmbedSyzExecutor
		}
	}
	return out, nil
}

// BuildFxSetArgs constructs the `scripts/fx --dir <out> set ...` argument list.
func BuildFxSetArgs(outDirArg string, cfg *ParsedBuildConfig) []string {
	args := []string{
		"--dir", outDirArg,
		"set", fmt.Sprintf("%s.%s", cfg.Product, cfg.Board),
	}
	if cfg.CompilationMode != "" {
		args = append(args, "--compilation-mode="+cfg.CompilationMode)
	}
	if cfg.RBEMode != "" {
		args = append(args, "--rbe-mode="+cfg.RBEMode)
	}
	args = append(args, fmt.Sprintf("--include-clippy=%t", cfg.IncludeClippy))

	for _, v := range cfg.Variants {
		args = append(args, "--variant="+v)
	}
	for _, w := range cfg.With {
		args = append(args, "--with", w)
	}
	for _, wb := range cfg.WithBase {
		args = append(args, "--with-base", wb)
	}
	for _, ga := range cfg.GNArgs {
		args = append(args, "--args", ga)
	}
	return args
}

func (t *Platform) runBuild(cmd *cobra.Command, rt *platform.Runtime, o *BuildOpts, extra []string) error {
	if o.Jobs < 0 {
		return proc.UsageError("-jobs must be non-negative (got %d)", o.Jobs)
	}

	paths := t.DefaultPaths(rt.Workspace)
	srcDir := o.SourceDir
	if srcDir == "" {
		srcDir = paths.KernelDir
	}
	if !isDir(srcDir) {
		return proc.UsageError("Fuchsia source directory %q does not exist (pass -sourcedir)", srcDir)
	}
	srcAbs, err := realPathAbs(srcDir)
	if err != nil {
		return err
	}
	fxBin := filepath.Join(srcAbs, "scripts", "fx")
	if !isRegularFile(fxBin) {
		return proc.UsageError("%q does not look like a Fuchsia source tree (missing scripts/fx)", srcAbs)
	}

	cfgPath := o.Config
	if cfgPath == "" {
		cfgPath = paths.ConfigFile
	}
	cfg := &ParsedBuildConfig{
		Product:         "core",
		Board:           "x64",
		CompilationMode: "balanced",
		RBEMode:         "off",
		IncludeClippy:   false,
		With:            []string{"//bundles/tools"},
		FxfsSize:        "2G",
		DecompressDWARF: true,
	}
	if isRegularFile(cfgPath) {
		cfg, err = ParseBuildConfig(cfgPath)
		if err != nil {
			return err
		}
	} else if cmd.Flags().Changed("config") {
		return proc.UsageError("Fuchsia build config %q does not exist", cfgPath)
	}

	if o.Product != "" {
		cfg.Product = strings.TrimSpace(o.Product)
	}
	if o.Arch != "" {
		ai, err := NormalizeArch(o.Arch)
		if err != nil {
			return err
		}
		cfg.Board = ai.Board
	}
	if o.CompilationMode != "" {
		switch o.CompilationMode {
		case "debug", "balanced", "release":
			cfg.CompilationMode = o.CompilationMode
		default:
			return proc.UsageError("-compilation-mode must be debug, balanced, or release (got %q)", o.CompilationMode)
		}
	}
	if cmd.Flags().Changed("variant") {
		cfg.Variants = cleanStrList(o.Variants)
	}
	if len(o.With) > 0 {
		cfg.With = appendUnique(cfg.With, cleanStrList(o.With)...)
	}
	if len(o.WithBase) > 0 {
		cfg.WithBase = appendUnique(cfg.WithBase, cleanStrList(o.WithBase)...)
	}
	if len(o.GNArgs) > 0 {
		cfg.GNArgs = appendUnique(cfg.GNArgs, cleanStrList(o.GNArgs)...)
	}

	outDirArg := o.OutDir
	if outDirArg == "" {
		if cfg.OutDir != "" {
			outDirArg = cfg.OutDir
		} else {
			outDirArg = filepath.Join("out", cfg.Board)
		}
	}
	outDirAbs := outDirArg
	if !filepath.IsAbs(outDirAbs) {
		outDirAbs = filepath.Join(srcAbs, outDirArg)
	}

	env := fuchsiaToolEnv(srcAbs)
	ctx := cmd.Context()

	if !o.SkipSet {
		setArgs := BuildFxSetArgs(outDirArg, cfg)
		if err := rt.Runner.Run(ctx, proc.CmdSpec{
			Name: fxBin,
			Args: setArgs,
			Dir:  srcAbs,
			Env:  env,
		}); err != nil {
			return err
		}
	}

	buildVerb := "build"
	if o.Clean {
		buildVerb = "clean-build"
	}
	buildArgs := []string{"--dir", outDirArg, buildVerb}
	if o.Jobs > 0 {
		buildArgs = append(buildArgs, fmt.Sprintf("-j%d", o.Jobs))
	}
	buildArgs = append(buildArgs, o.Targets...)
	buildArgs = append(buildArgs, extra...)

	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name: fxBin,
		Args: buildArgs,
		Dir:  srcAbs,
		Env:  env,
	}); err != nil {
		return err
	}

	if !o.NoRefresh && len(o.Targets) == 0 {
		embedExec := cfg.EmbedSyzExecutor
		for _, lbl := range append(append([]string{}, cfg.With...), cfg.WithBase...) {
			if strings.Contains(lbl, "fuzzing/syzkaller") {
				embedExec = true
				break
			}
		}
		if err := t.prepareArtifacts(ctx, rt, &CreateImageOpts{
			SourceDir:        srcAbs,
			OutDir:           outDirAbs,
			Arch:             cfg.Board,
			Size:             cfg.FxfsSize,
			NoDecompress:     !cfg.DecompressDWARF,
			EmbedSyzExecutor: embedExec,
		}); err != nil {
			return err
		}
	}

	if !rt.DryRun {
		elfPath := ResolveKernelELF(outDirAbs, cfg.Board, true)
		fmt.Fprintf(rt.Stdout, "[build] outdir:     %s\n", outDirAbs)
		if isRegularFile(elfPath) {
			fmt.Fprintf(rt.Stdout, "[build] zircon.elf: %s\n", elfPath)
		}
	}
	return nil
}

func fuchsiaToolEnv(srcAbs string) []string {
	jiriBin := filepath.Join(srcAbs, ".jiri_root", "bin")
	pathVal := os.Getenv("PATH")
	if pathVal == "" {
		pathVal = jiriBin
	} else {
		pathVal = jiriBin + ":" + pathVal
	}
	return []string{
		"PATH=" + pathVal,
		"FUCHSIA_ANALYTICS_DISABLED=1",
	}
}

func cleanStrList(in []string) []string {
	var out []string
	for _, item := range in {
		item = strings.TrimSpace(item)
		if item != "" {
			out = append(out, item)
		}
	}
	return out
}

func appendUnique(dst []string, items ...string) []string {
	seen := make(map[string]bool, len(dst))
	for _, d := range dst {
		seen[d] = true
	}
	for _, item := range items {
		if !seen[item] {
			dst = append(dst, item)
			seen[item] = true
		}
	}
	return dst
}
