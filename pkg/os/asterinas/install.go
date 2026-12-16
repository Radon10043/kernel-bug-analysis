package asterinas

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Radon10043/kia/pkg/image"
	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/spf13/cobra"
)

var kcovKasanLineRe = regexp.MustCompile(`KCOV=([01])\s+KASAN=([01])`)

// InstallOpts holds all flags for `kia install asterinas`.
type InstallOpts struct {
	Image  string
	Output string
	Force  bool
	Kernel string
}

type buildRecordMeta struct {
	Version string
	Commit  string
	KCOV    string
	KASAN   string
}

func (t *Platform) newInstallCommand(rt *platform.Runtime) *cobra.Command {
	o := &InstallOpts{}
	cmd := &cobra.Command{
		Use:   "asterinas [flags]",
		Short: "Install a built Asterinas bzImage into a NixOS raw disk image or sparse copy",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return t.runInstall(cmd.Context(), rt, o)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"dir": "kernel",
	}))
	fs.StringVar(&o.Image, "image", "", "base Asterinas raw disk image")
	fs.StringVar(&o.Output, "output", "", "target sparse image copy (leaves -image untouched; omit to update in-place)")
	fs.BoolVar(&o.Force, "force", false, "with -output, re-copy -image to -output before installing")
	fs.StringVar(&o.Kernel, "kernel", "", "built Asterinas source dir or bzImage file (alias: -dir)")
	return cmd
}

// VerifyBzImageHeader checks the Linux x86 boot protocol magic bytes
// (0x55 0xaa at offset 0x1FE and "HdrS" at offset 0x202).
func VerifyBzImageHeader(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	hdr := make([]byte, 0x206)
	n, err := io.ReadFull(f, hdr)
	if err != nil || n < 0x206 || !bytes.Equal(hdr[0x1FE:0x200], []byte{0x55, 0xaa}) || !bytes.Equal(hdr[0x202:0x206], []byte("HdrS")) {
		return fmt.Errorf("not a valid Linux x86 bzImage (missing 0x55aa/HdrS header): %s", path)
	}
	return nil
}

// VerifyImagesManifest checks bzImage and optional vmlinux SHA-256 digests against
// an images.sha256 manifest file produced by `kia build asterinas`.
func VerifyImagesManifest(manifestPath, bzPath, bzSHA, vmPath, vmSHA string) error {
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return err
	}
	entries := map[string]string{}
	for idx, line := range strings.Split(string(raw), "\n") {
		s := strings.TrimSpace(line)
		if s == "" {
			continue
		}
		fields := strings.Fields(s)
		if len(fields) < 2 {
			return fmt.Errorf("malformed line %d in %s: %s", idx+1, manifestPath, line)
		}
		entries[strings.TrimPrefix(fields[1], "*")] = fields[0]
	}

	bzBase := filepath.Base(bzPath)
	if want, ok := entries[bzBase]; ok && want != bzSHA {
		return fmt.Errorf("checksum mismatch for %s: manifest expects %s, got %s", bzPath, want, bzSHA)
	}
	if wantVM, ok := entries["vmlinux"]; ok {
		if vmPath == "" || !isRegularFile(vmPath) {
			return fmt.Errorf("manifest %s records vmlinux, but matching vmlinux is missing", manifestPath)
		}
		if wantVM != vmSHA {
			return fmt.Errorf("checksum mismatch for %s: manifest expects %s, got %s", vmPath, wantVM, vmSHA)
		}
	}
	return nil
}

func resolveKernelArtifacts(kernelArg string) (bzPath, kernelDir, vmlinuxPath, manifestPath, buildRecordPath string, err error) {
	if _, statErr := os.Stat(kernelArg); statErr != nil {
		return "", "", "", "", "", proc.UsageError("kernel path %q does not exist; run 'kia build asterinas' first", kernelArg)
	}
	kernelAbs, err := realPathAbs(kernelArg)
	if err != nil {
		return "", "", "", "", "", err
	}
	if isDir(kernelAbs) {
		kernelDir = kernelAbs
		bzPath = filepath.Join(kernelDir, "bzImage")
		if !isRegularFile(bzPath) {
			return "", "", "", "", "", proc.UsageError("%q does not exist; run 'kia build asterinas' first", bzPath)
		}
	} else {
		bzPath = kernelAbs
		kernelDir = filepath.Dir(kernelAbs)
	}
	if isRegularFile(filepath.Join(kernelDir, "vmlinux")) {
		vmlinuxPath = filepath.Join(kernelDir, "vmlinux")
	}
	if isRegularFile(filepath.Join(kernelDir, "images.sha256")) {
		manifestPath = filepath.Join(kernelDir, "images.sha256")
	}
	if isRegularFile(filepath.Join(kernelDir, "build-record.txt")) {
		buildRecordPath = filepath.Join(kernelDir, "build-record.txt")
	}
	return bzPath, kernelDir, vmlinuxPath, manifestPath, buildRecordPath, nil
}

func (t *Platform) runInstall(ctx context.Context, rt *platform.Runtime, o *InstallOpts) error {
	paths := t.DefaultPaths(rt.Workspace)
	imgPath := o.Image
	if imgPath == "" {
		imgPath = paths.ImagePath
	}
	if !isRegularFile(imgPath) {
		return proc.UsageError("base Asterinas image %q does not exist", imgPath)
	}
	baseImgAbs, err := realPathAbs(imgPath)
	if err != nil {
		return err
	}

	kernelArg := o.Kernel
	if kernelArg == "" {
		kernelArg = paths.KernelDir
	}
	bzPath, _, vmlinuxPath, manifestPath, buildRecordPath, err := resolveKernelArtifacts(kernelArg)
	if err != nil {
		return err
	}

	if err := VerifyBzImageHeader(bzPath); err != nil {
		return err
	}
	bzSHA, err := sha256File(bzPath)
	if err != nil {
		return err
	}
	vmSHA := ""
	if vmlinuxPath != "" {
		vmSHA, err = sha256File(vmlinuxPath)
		if err != nil {
			return err
		}
	}
	if manifestPath != "" {
		if err := VerifyImagesManifest(manifestPath, bzPath, bzSHA, vmlinuxPath, vmSHA); err != nil {
			return err
		}
	}

	targetImage := baseImgAbs
	if o.Output != "" {
		outAbs, err := filepath.Abs(o.Output)
		if err != nil {
			return err
		}
		if outAbs == baseImgAbs {
			return proc.UsageError("-output (%q) must differ from -image (%q)", outAbs, baseImgAbs)
		}
		targetImage = outAbs
	}

	if rt.DryRun {
		if o.Output != "" {
			fmt.Fprintf(rt.Stdout, "[dry-run] sparse copy %s -> %s (force=%t)\n", baseImgAbs, targetImage, o.Force)
		}
		fmt.Fprintf(rt.Stdout, "[dry-run] losetup -fP --show %s\n", targetImage)
		fmt.Fprintf(rt.Stdout, "[dry-run] mount p1 (ESP): remove /esp/NvVars & update /esp/kernels/*-{asterinas,aster-kernel}-osdk-bin with %s\n", bzPath)
		fmt.Fprintf(rt.Stdout, "[dry-run] mount p2 (rootfs): update /nix/store/*-{asterinas,aster-kernel}-osdk-bin{,/bzImage}\n")
		return nil
	}

	for _, tool := range []string{"losetup", "mount", "umount", "sync"} {
		if _, err := exec.LookPath(tool); err != nil {
			return proc.UsageError("required tool %q not found in PATH", tool)
		}
	}

	if o.Output != "" {
		if o.Force || !isRegularFile(targetImage) {
			fmt.Fprintf(rt.Stdout, "[install-kernel] copying base image to %s (sparse/reflink)...\n", targetImage)
			if err := image.CopySparse(ctx, rt.Runner, baseImgAbs, targetImage, o.Force); err != nil {
				return err
			}
		}
	}

	updatedSlots, err := installBzImageIntoDisk(ctx, rt.Runner, targetImage, bzPath, bzSHA)
	if err != nil {
		return err
	}

	rec := parseBuildRecordMeta(buildRecordPath)
	joinedSlots := strings.Join(updatedSlots, ",")

	var metaFile string
	if o.Output != "" {
		metaFile = targetImage + ".meta"
	} else {
		metaFile = filepath.Join(filepath.Dir(targetImage), "image-meta.txt")
		shaFile := filepath.Join(filepath.Dir(targetImage), "kernel.sha256")
		var shaBuf strings.Builder
		fmt.Fprintf(&shaBuf, "%s  %s\n", bzSHA, bzPath)
		if vmlinuxPath != "" && vmSHA != "" {
			fmt.Fprintf(&shaBuf, "%s  %s\n", vmSHA, vmlinuxPath)
		}
		if err := os.WriteFile(shaFile, []byte(shaBuf.String()), 0o644); err != nil {
			return err
		}
	}

	metaContent := fmt.Sprintf(
		"TIMESTAMP=%s\nBASE_IMAGE=%s\nIMAGE=%s\nBZIMAGE_PATH=%s\nBZIMAGE_SHA256=%s\n"+
			"VMLINUX_PATH=%s\nVMLINUX_SHA256=%s\nASTERINAS_VERSION=%s\nASTERINAS_COMMIT=%s\n"+
			"KCOV=%s\nKASAN=%s\nKERNEL_SLOTS=%s\n",
		time.Now().UTC().Format(time.RFC3339),
		baseImgAbs,
		targetImage,
		bzPath,
		bzSHA,
		nonEmptyOr(vmlinuxPath, "none"),
		nonEmptyOr(vmSHA, "none"),
		rec.Version,
		rec.Commit,
		rec.KCOV,
		rec.KASAN,
		joinedSlots,
	)
	if err := os.WriteFile(metaFile, []byte(metaContent), 0o644); err != nil {
		return err
	}

	fmt.Fprintf(rt.Stdout, "[install-kernel] installed %s (%s) into %s\n", bzPath, bzSHA, targetImage)
	fmt.Fprintf(rt.Stdout, "[install-kernel] updated slots: %s\n", joinedSlots)
	return nil
}

func installBzImageIntoDisk(ctx context.Context, r *proc.Runner, targetImage, bzPath, bzSHA string) ([]string, error) {
	tmpRoot, err := os.MkdirTemp("", "kia-asterinas-mnt-*")
	if err != nil {
		return nil, err
	}
	espMnt := filepath.Join(tmpRoot, "esp")
	rootMnt := filepath.Join(tmpRoot, "root")
	if err := os.MkdirAll(espMnt, 0o755); err != nil {
		_ = os.RemoveAll(tmpRoot)
		return nil, err
	}
	if err := os.MkdirAll(rootMnt, 0o755); err != nil {
		_ = os.RemoveAll(tmpRoot)
		return nil, err
	}

	loop, err := image.AttachLoop(ctx, r, targetImage)
	if err != nil {
		_ = os.RemoveAll(tmpRoot)
		return nil, err
	}

	espMounted := false
	rootMounted := false
	defer func() {
		if rootMounted {
			_, _ = r.Output(context.Background(), proc.CmdSpec{Name: "umount", Args: []string{rootMnt}})
		}
		if espMounted {
			_, _ = r.Output(context.Background(), proc.CmdSpec{Name: "umount", Args: []string{espMnt}})
		}
		loop.Detach(context.Background(), r, 1, 2)
		_ = os.RemoveAll(tmpRoot)
	}()

	if err := loop.WaitPartitions(ctx, r, 1, 2); err != nil {
		return nil, err
	}

	if err := r.Run(ctx, proc.CmdSpec{Name: "mount", Args: []string{loop.Partition(1), espMnt}}); err != nil {
		return nil, fmt.Errorf("mount ESP %s: %w", loop.Partition(1), err)
	}
	espMounted = true

	// Deleting /esp/NvVars avoids stale UEFI boot variable state across boots.
	_ = os.Remove(filepath.Join(espMnt, "NvVars"))

	var updatedSlots []string
	espPatterns := []string{
		filepath.Join(espMnt, "kernels", "*-asterinas-osdk-bin"),
		filepath.Join(espMnt, "kernels", "*-aster-kernel-osdk-bin"),
	}
	espHits := 0
	for _, pat := range espPatterns {
		matches, _ := filepath.Glob(pat)
		for _, slot := range matches {
			if isRegularNonSymlink(slot) {
				if err := overwriteSlotAndVerify(bzPath, slot, bzSHA); err != nil {
					return nil, err
				}
				updatedSlots = append(updatedSlots, "esp:"+strings.TrimPrefix(slot, espMnt))
				espHits++
			}
		}
	}
	if espHits == 0 {
		return nil, fmt.Errorf("no Asterinas kernel slot found on ESP partition of %s", targetImage)
	}

	if err := r.Run(ctx, proc.CmdSpec{Name: "mount", Args: []string{loop.Partition(2), rootMnt}}); err != nil {
		return nil, fmt.Errorf("mount ext2 rootfs %s: %w", loop.Partition(2), err)
	}
	rootMounted = true

	rootPatterns := []string{
		filepath.Join(rootMnt, "nix", "store", "*-asterinas-osdk-bin"),
		filepath.Join(rootMnt, "nix", "store", "*-aster-kernel-osdk-bin"),
		filepath.Join(rootMnt, "nix", "store", "*-asterinas-osdk-bin", "bzImage"),
		filepath.Join(rootMnt, "nix", "store", "*-aster-kernel-osdk-bin", "bzImage"),
	}
	rootHits := 0
	for _, pat := range rootPatterns {
		matches, _ := filepath.Glob(pat)
		for _, slot := range matches {
			if isRegularNonSymlink(slot) {
				if err := overwriteSlotAndVerify(bzPath, slot, bzSHA); err != nil {
					return nil, err
				}
				updatedSlots = append(updatedSlots, "rootfs:"+strings.TrimPrefix(slot, rootMnt))
				rootHits++
			}
		}
	}
	if rootHits == 0 {
		return nil, fmt.Errorf("no Asterinas kernel slot found on ext2 rootfs of %s", targetImage)
	}

	_, _ = r.Output(ctx, proc.CmdSpec{Name: "sync"})
	if err := r.Run(ctx, proc.CmdSpec{Name: "umount", Args: []string{rootMnt}}); err != nil {
		return nil, err
	}
	rootMounted = false
	if err := r.Run(ctx, proc.CmdSpec{Name: "umount", Args: []string{espMnt}}); err != nil {
		return nil, err
	}
	espMounted = false
	return updatedSlots, nil
}

func overwriteSlotAndVerify(src, dst, expectedSHA string) error {
	origPerm := os.FileMode(0o644)
	if st, err := os.Stat(dst); err == nil {
		origPerm = st.Mode().Perm()
		_ = os.Chmod(dst, origPerm|0o200)
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, origPerm|0o200)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	_ = os.Chmod(dst, origPerm)

	actualSHA, err := sha256File(dst)
	if err != nil {
		return err
	}
	if actualSHA != expectedSHA {
		return fmt.Errorf("verification failed after writing %s: expected %s, got %s", dst, expectedSHA, actualSHA)
	}
	return nil
}

func isRegularNonSymlink(path string) bool {
	st, err := os.Lstat(path)
	return err == nil && st.Mode().IsRegular()
}

func parseBuildRecordMeta(path string) buildRecordMeta {
	meta := buildRecordMeta{
		Version: "unknown",
		Commit:  "unknown",
		KCOV:    "unknown",
		KASAN:   "unknown",
	}
	if path == "" {
		return meta
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return meta
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "Asterinas version: ") && meta.Version == "unknown" {
			if v := strings.TrimSpace(strings.TrimPrefix(line, "Asterinas version: ")); v != "" {
				meta.Version = v
			}
		} else if strings.HasPrefix(line, "Asterinas commit: ") && meta.Commit == "unknown" {
			if v := strings.TrimSpace(strings.TrimPrefix(line, "Asterinas commit: ")); v != "" {
				meta.Commit = v
			}
		} else if m := kcovKasanLineRe.FindStringSubmatch(line); len(m) == 3 && meta.KCOV == "unknown" {
			meta.KCOV = m[1]
			meta.KASAN = m[2]
		}
	}
	return meta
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

func nonEmptyOr(val, fallback string) string {
	if val == "" {
		return fallback
	}
	return val
}
