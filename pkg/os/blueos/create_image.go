package blueos

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/spf13/cobra"
)

// CreateImageOpts holds all flags for `kia create-image blueos`.
type CreateImageOpts struct {
	OutDir     string
	Arch       string
	DiskSizeMB int
	NoSeed     bool
}

func (t *Platform) newCreateImageCommand(rt *platform.Runtime) *cobra.Command {
	o := &CreateImageOpts{}
	cmd := &cobra.Command{
		Use:   "blueos [flags]",
		Short: "Create a 4 KiB-cluster FAT16 VirtIO block image (blueos.img) for BlueOS QEMU",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return t.runCreateImage(cmd.Context(), rt, o)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"out":    "output-dir",
		"outdir": "output-dir",
	}))
	fs.StringVar(&o.OutDir, "output-dir", "", "output image directory (aliases: -out, -outdir; default: .workdir/image/blueos)")
	fs.StringVar(&o.Arch, "arch", "riscv64", "target architecture: riscv64, aarch64/arm64, riscv32, or arm")
	fs.IntVar(&o.DiskSizeMB, "disk-size-mb", 64, "FAT16 disk image size in MiB (valid range: 18..256 for 4 KiB clusters)")
	fs.BoolVar(&o.NoSeed, "no-seed", false, "skip populating seed directories and files with mtools")
	return cmd
}

func (t *Platform) runCreateImage(ctx context.Context, rt *platform.Runtime, o *CreateImageOpts) error {
	if _, err := NormalizeArch(o.Arch); err != nil {
		return err
	}
	if o.DiskSizeMB < 18 || o.DiskSizeMB > 256 {
		return proc.UsageError("-disk-size-mb must be an integer in [18, 256] for 4 KiB-cluster FAT16 formatting (got %d)", o.DiskSizeMB)
	}

	paths := t.DefaultPaths(rt.Workspace)
	outDir := o.OutDir
	if outDir == "" {
		outDir = filepath.Dir(paths.ImagePath)
	}
	outAbs, err := filepath.Abs(outDir)
	if err != nil {
		return err
	}
	imgPath := filepath.Join(outAbs, "blueos.img")

	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] create-image blueos: image=%s size=%dMiB fat=FAT16 (-S 512 -s 8) seed=%t\n",
			imgPath, o.DiskSizeMB, !o.NoSeed)
		return nil
	}

	pathEnv := os.Getenv("PATH")
	mkfsFat := findFirstExecutableIn(pathEnv,
		"mkfs.vfat", "/usr/sbin/mkfs.vfat", "/sbin/mkfs.vfat",
		"mkfs.fat", "/usr/sbin/mkfs.fat", "/sbin/mkfs.fat",
	)
	if mkfsFat == "" {
		return proc.UsageError("required image tool not found: mkfs.vfat (or mkfs.fat); install dosfstools")
	}

	var mmdBin, mcopyBin string
	if !o.NoSeed {
		mmdBin = lookPathIn("mmd", pathEnv)
		mcopyBin = lookPathIn("mcopy", pathEnv)
		if mmdBin == "" || mcopyBin == "" {
			return proc.UsageError("required image tools not found: mmd and mcopy (install mtools or pass -no-seed)")
		}
	}

	if err := os.MkdirAll(outAbs, 0o755); err != nil {
		return err
	}
	_ = os.Remove(imgPath)
	f, err := os.Create(imgPath)
	if err != nil {
		return err
	}
	if err := f.Truncate(int64(o.DiskSizeMB) * 1024 * 1024); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}

	// Format FAT16 with 4 KiB clusters (-S 512 -s 8) so rust-fatfs mounts the
	// volume directly (4085..65524 clusters) without reformatting at boot.
	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name: mkfsFat,
		Args: []string{"-F", "16", "-S", "512", "-s", "8", imgPath},
	}); err != nil {
		return err
	}

	if !o.NoSeed {
		if err := rt.Runner.Run(ctx, proc.CmdSpec{
			Name: mmdBin,
			Args: []string{"-i", imgPath, "::/bin", "::/tmp", "::/work", "::/dir0", "::/dir0/sub", "::/dir1"},
		}); err != nil {
			return err
		}

		seedDir, err := os.MkdirTemp("", "kia-blueos-seed-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(seedDir)

		seeds := []struct {
			localName string
			content   string
			dest      string
		}{
			{"seed0", strings.Repeat("blueos-fat-seed-0123456789abcdef\n", 4), "::/seed0"},
			{"file0", strings.Repeat("nested-fat-file-seed\n", 3), "::/dir0/file0"},
			{"lfn", "long-filename-fat-seed\n", "::/long_filename_test_0123456789.txt"},
		}
		for _, s := range seeds {
			src := filepath.Join(seedDir, s.localName)
			if err := os.WriteFile(src, []byte(s.content), 0o644); err != nil {
				return err
			}
			if err := rt.Runner.Run(ctx, proc.CmdSpec{
				Name: mcopyBin,
				Args: []string{"-i", imgPath, src, s.dest},
			}); err != nil {
				return err
			}
		}
	}

	fmt.Fprintf(rt.Stdout, "BlueOS FAT16 disk image created at %s\n", imgPath)
	return nil
}
