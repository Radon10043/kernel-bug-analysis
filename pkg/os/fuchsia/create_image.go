package fuchsia

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/spf13/cobra"
)

// CreateImageOpts holds flags for `kia create-image fuchsia`.
type CreateImageOpts struct {
	SourceDir        string
	OutDir           string
	Output           string
	Arch             string
	SSHKey           string
	Size             string
	NoDecompress     bool
	EmbedSyzExecutor bool
	Force            bool
}

func (t *Platform) newCreateImageCommand(rt *platform.Runtime) *cobra.Command {
	o := &CreateImageOpts{}
	cmd := &cobra.Command{
		Use:   "fuchsia [flags]",
		Short: "Stage SSH-enabled ZBI, expanded Fxfs/FVM disk image, SSH keys, and decompressed zircon.elf from a Fuchsia build",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return t.prepareArtifacts(cmd.Context(), rt, o)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"source": "sourcedir",
		"board":  "arch",
	}))
	fs.StringVar(&o.SourceDir, "sourcedir", "", "Fuchsia source checkout root (alias: -source)")
	fs.StringVar(&o.OutDir, "outdir", "", "Fuchsia GN build output directory (default: out/<board>)")
	fs.StringVar(&o.Output, "output", "", "destination directory for staged artifacts (default: <outdir>/syzkaller)")
	fs.StringVar(&o.Arch, "arch", "x64", "target architecture: x64/amd64, arm64/aarch64, riscv64 (alias: -board)")
	fs.StringVar(&o.SSHKey, "ssh-key", "", "existing SSH private key to reuse (expects sibling .pub; default: <output>/fuchsia.priv)")
	fs.StringVar(&o.Size, "size", "2G", "target disk image size for fxfs.blk/fvm.blk expansion (e.g. 2G, 3G)")
	fs.BoolVar(&o.NoDecompress, "no-decompress", false, "skip llvm-objcopy --decompress-debug-sections on zircon.elf")
	fs.BoolVar(&o.EmbedSyzExecutor, "embed-syz-executor", false, "embed built syz-executor and Zircon shared libraries into fuchsia-ssh.zbi")
	fs.BoolVar(&o.Force, "force", false, "regenerate SSH keypair even if it already exists")
	return cmd
}

func (t *Platform) prepareArtifacts(ctx context.Context, rt *platform.Runtime, o *CreateImageOpts) error {
	archInfo, err := NormalizeArch(o.Arch)
	if err != nil {
		return err
	}

	sizeBytes, err := parseByteSize(o.Size)
	if err != nil {
		return proc.UsageError("invalid -size %q: %v", o.Size, err)
	}

	paths := t.DefaultPaths(rt.Workspace)
	srcDir := o.SourceDir
	if srcDir == "" {
		srcDir = paths.KernelDir
	}
	if srcDir != "" && isDir(srcDir) {
		if abs, err := realPathAbs(srcDir); err == nil {
			srcDir = abs
		}
	}

	outDir := ResolveOutDir(srcDir, o.OutDir, archInfo.Board)
	if outDir == "" {
		return proc.UsageError("Fuchsia build output directory could not be resolved; pass -sourcedir or -outdir")
	}
	if !rt.DryRun && !isDir(outDir) {
		return proc.UsageError("Fuchsia build output directory %q does not exist (hint: run 'kia build fuchsia' first)", outDir)
	}
	if abs, err := realPathAbs(outDir); err == nil {
		outDir = abs
	}

	stageDir := o.Output
	if stageDir == "" {
		stageDir = filepath.Join(outDir, "syzkaller")
	}
	stageAbs, err := realPathAbs(stageDir)
	if err != nil {
		return err
	}
	objDir := filepath.Join(stageAbs, "obj")

	privKey := o.SSHKey
	if privKey == "" {
		privKey = filepath.Join(stageAbs, "fuchsia.priv")
	}
	pubKey := privKey + ".pub"
	if strings.HasSuffix(privKey, ".priv") {
		altPub := strings.TrimSuffix(privKey, ".priv") + ".pub"
		if isRegularFile(altPub) || !isRegularFile(pubKey) {
			pubKey = altPub
		}
	}

	kernelELF := ResolveKernelELF(outDir, archInfo.Board, false)
	bootKernel := ResolveBootKernel(outDir, archInfo.Board, false)
	rawZBI := ResolveRawZBI(outDir, archInfo.Board)
	rawBlk, blkKind := ResolveRawBlockImage(outDir, archInfo.Board)

	if !rt.DryRun {
		if !isRegularFile(kernelELF) {
			return proc.UsageError("Zircon kernel ELF not found under %q (hint: run 'kia build fuchsia')", outDir)
		}
		if !isRegularFile(bootKernel) {
			return proc.UsageError("Fuchsia QEMU boot kernel shim not found under %q", outDir)
		}
		if !isRegularFile(rawZBI) {
			return proc.UsageError("Fuchsia base ZBI (%q) not found under %q", rawZBI, outDir)
		}
		if err := os.MkdirAll(objDir, 0o755); err != nil {
			return fmt.Errorf("create staging dir %q: %w", objDir, err)
		}
	}

	// Stage SSH keypair if missing (or when -force is specified).
	if o.Force || !isRegularFile(privKey) || !isRegularFile(pubKey) {
		keygenBin := ResolvePrebuiltTool(srcDir, outDir, "ssh-keygen")
		if keygenBin == "" {
			if rt.DryRun {
				keygenBin = "ssh-keygen"
			} else {
				return proc.UsageError("ssh-keygen not found in PATH")
			}
		}
		if !rt.DryRun {
			_ = os.Remove(privKey)
			_ = os.Remove(privKey + ".pub")
			_ = os.Remove(pubKey)
		}
		if err := rt.Runner.Run(ctx, proc.CmdSpec{
			Name: keygenBin,
			Args: []string{"-t", "ed25519", "-N", "", "-C", "kia-fuchsia", "-f", privKey},
		}); err != nil {
			return err
		}
		if !rt.DryRun && pubKey != privKey+".pub" && isRegularFile(privKey+".pub") {
			if err := os.Rename(privKey+".pub", pubKey); err != nil {
				return err
			}
		}
	}

	// Stage unstripped zircon.elf (decompressing ZSTD DWARF sections for Go debug/elf when llvm-objcopy exists).
	dstELF := filepath.Join(objDir, "zircon.elf")
	objcopyBin := ""
	if !o.NoDecompress {
		objcopyBin = ResolvePrebuiltTool(srcDir, outDir, "llvm-objcopy")
	}
	if objcopyBin != "" {
		if !rt.DryRun {
			_ = os.Remove(dstELF)
		}
		if err := rt.Runner.Run(ctx, proc.CmdSpec{
			Name: objcopyBin,
			Args: []string{"--decompress-debug-sections", kernelELF, dstELF},
		}); err != nil {
			return err
		}
	} else if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] ln -sfn %s %s\n", kernelELF, dstELF)
	} else {
		_ = os.Remove(dstELF)
		if err := os.Symlink(kernelELF, dstELF); err != nil {
			if err := copyFileSimple(kernelELF, dstELF); err != nil {
				return err
			}
		}
	}

	// Stage boot kernel shim symlink.
	dstKernel := filepath.Join(stageAbs, "kernel")
	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] ln -sfn %s %s\n", bootKernel, dstKernel)
	} else {
		_ = os.Remove(dstKernel)
		if err := os.Symlink(bootKernel, dstKernel); err != nil {
			if err := copyFileSimple(bootKernel, dstKernel); err != nil {
				return err
			}
		}
	}

	// Stage expanded block image (Fxfs or legacy FVM) if present in build output.
	dstBlk := filepath.Join(stageAbs, "fxfs.blk")
	if blkKind == "fvm" {
		dstBlk = filepath.Join(stageAbs, "fvm.blk")
	}
	if rawBlk != "" || rt.DryRun {
		switch blkKind {
		case "fxfs-sparse":
			simg2img := ResolvePrebuiltTool(srcDir, outDir, "simg2img")
			if simg2img == "" {
				if rt.DryRun {
					simg2img = "simg2img"
				} else {
					return proc.UsageError("simg2img not found in Fuchsia prebuilts or PATH (required to unpack %q)", rawBlk)
				}
			}
			if err := rt.Runner.Run(ctx, proc.CmdSpec{
				Name: simg2img,
				Args: []string{rawBlk, dstBlk},
			}); err != nil {
				return err
			}
			if rt.DryRun {
				fmt.Fprintf(rt.Stdout, "[dry-run] truncate -s %s %s\n", o.Size, dstBlk)
			} else if err := os.Truncate(dstBlk, sizeBytes); err != nil {
				return fmt.Errorf("extend %q to %s: %w", dstBlk, o.Size, err)
			}
		case "fxfs":
			if rt.DryRun {
				fmt.Fprintf(rt.Stdout, "[dry-run] cp %s %s && truncate -s %s %s\n", rawBlk, dstBlk, o.Size, dstBlk)
			} else {
				if err := copyFileSimple(rawBlk, dstBlk); err != nil {
					return err
				}
				if err := os.Truncate(dstBlk, sizeBytes); err != nil {
					return fmt.Errorf("extend %q to %s: %w", dstBlk, o.Size, err)
				}
			}
		case "fvm":
			fvmBin := ResolvePrebuiltTool(srcDir, outDir, "fvm")
			if fvmBin == "" {
				if rt.DryRun {
					fvmBin = filepath.Join(outDir, HostOutSubdir(), "fvm")
				} else {
					return proc.UsageError("fvm host tool not found under %q or PATH", outDir)
				}
			}
			if rt.DryRun {
				fmt.Fprintf(rt.Stdout, "[dry-run] cp %s %s\n", rawBlk, dstBlk)
			} else if err := copyFileSimple(rawBlk, dstBlk); err != nil {
				return err
			}
			if err := rt.Runner.Run(ctx, proc.CmdSpec{
				Name: fvmBin,
				Args: []string{dstBlk, "extend", "--length", o.Size},
			}); err != nil {
				return err
			}
		}
	}

	// Build SSH-authorized ZBI (and optionally embed syz-executor + shared libs).
	zbiBin := ResolvePrebuiltTool(srcDir, outDir, "zbi")
	if zbiBin == "" {
		if rt.DryRun {
			zbiBin = filepath.Join(outDir, HostOutSubdir(), "zbi")
		} else {
			return proc.UsageError("zbi host tool not found under %q or PATH", outDir)
		}
	}
	dstZBI := filepath.Join(stageAbs, "fuchsia-ssh.zbi")
	zbiArgs := []string{
		"-o", dstZBI,
		rawZBI,
		"--replace",
		"--entry", "data/ssh/authorized_keys=" + pubKey,
	}

	if o.EmbedSyzExecutor {
		syzExec := filepath.Join(outDir, "syz-executor")
		if isRegularFile(syzExec) || rt.DryRun {
			zbiArgs = append(zbiArgs, "--entry", "bin/syz-executor="+syzExec)
			for _, entry := range resolveSyzExecutorLibs(outDir, archInfo.Board) {
				zbiArgs = append(zbiArgs, "--entry", entry)
			}
		}
	}

	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name: zbiBin,
		Args: zbiArgs,
	}); err != nil {
		return err
	}

	if !rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[create-image] stage-dir:  %s\n", stageAbs)
		fmt.Fprintf(rt.Stdout, "[create-image] zircon.elf: %s\n", dstELF)
		fmt.Fprintf(rt.Stdout, "[create-image] kernel:     %s\n", dstKernel)
		fmt.Fprintf(rt.Stdout, "[create-image] zbi:        %s\n", dstZBI)
		if isRegularFile(dstBlk) {
			fmt.Fprintf(rt.Stdout, "[create-image] disk:       %s\n", dstBlk)
		}
		fmt.Fprintf(rt.Stdout, "[create-image] ssh-key:    %s\n", privKey)
	}
	return nil
}

func resolveSyzExecutorLibs(outDir, board string) []string {
	type libSpec struct {
		dst   string
		cands []string
	}
	specs := []libSpec{
		{
			dst: "lib/libfdio.so",
			cands: []string{
				filepath.Join(outDir, board+"-novariant-shared", "libfdio.so"),
				filepath.Join(outDir, board+"-shared", "libfdio.so"),
			},
		},
		{
			dst: "lib/libdriver.so",
			cands: []string{
				filepath.Join(outDir, board+"-novariant-shared", "libdriver.so"),
				filepath.Join(outDir, board+"-shared", "libdriver.so"),
			},
		},
		{
			dst: "lib/libtrace-engine.so",
			cands: []string{
				filepath.Join(outDir, board+"-novariant-shared", "libtrace-engine.so"),
				filepath.Join(outDir, board+"-shared", "libtrace-engine.so"),
			},
		},
		{
			dst: "lib/libzircon.so",
			cands: []string{
				filepath.Join(outDir, "user.basic_"+board+"-novariant", "libzircon.so"),
				filepath.Join(outDir, board+"-novariant", "gen", "zircon", "public", "sysroot", "lib", "libzircon.so"),
				filepath.Join(outDir, "gen", "zircon", "public", "sysroot", "lib", "libzircon.so"),
			},
		},
		{
			dst: "lib/libc.so",
			cands: []string{
				filepath.Join(outDir, "user.libc_"+board+"-novariant", "libc.so"),
				filepath.Join(outDir, board+"-novariant", "gen", "zircon", "public", "sysroot", "lib", "libc.so"),
				filepath.Join(outDir, "gen", "zircon", "public", "sysroot", "lib", "libc.so"),
			},
		},
	}

	var entries []string
	for _, sp := range specs {
		for _, c := range sp.cands {
			if isRegularFile(c) {
				entries = append(entries, sp.dst+"="+c)
				break
			}
		}
	}
	return entries
}

func parseByteSize(raw string) (int64, error) {
	s := strings.TrimSpace(strings.ToUpper(raw))
	if s == "" {
		return 0, fmt.Errorf("empty size")
	}
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "G"):
		mult = 1 << 30
		s = strings.TrimSuffix(s, "G")
	case strings.HasSuffix(s, "M"):
		mult = 1 << 20
		s = strings.TrimSuffix(s, "M")
	case strings.HasSuffix(s, "K"):
		mult = 1 << 10
		s = strings.TrimSuffix(s, "K")
	}
	val, err := strconv.ParseInt(s, 10, 64)
	if err != nil || val <= 0 {
		return 0, fmt.Errorf("expected positive integer with optional K/M/G suffix")
	}
	return val * mult, nil
}
