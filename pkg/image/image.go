package image

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Radon10043/kia/pkg/proc"
)

var (
	qcow2Magic = []byte{'Q', 'F', 'I', 0xfb}
	elfMagic   = []byte{0x7f, 'E', 'L', 'F'}
)

// DetectFormat inspects the first 4 bytes of path and returns "qcow2" if the
// QCOW2 magic header is present, or "raw" otherwise.
func DetectFormat(path string) (string, error) {
	hdr, err := readMagic(path, 4)
	if err != nil {
		return "", err
	}
	if bytes.Equal(hdr, qcow2Magic) {
		return "qcow2", nil
	}
	return "raw", nil
}

// IsELF reports whether path starts with the 4-byte ELF magic header.
func IsELF(path string) (bool, error) {
	hdr, err := readMagic(path, 4)
	if err != nil {
		return false, err
	}
	return bytes.Equal(hdr, elfMagic), nil
}

func readMagic(path string, n int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, n)
	k, err := f.Read(buf)
	if err != nil && k == 0 {
		return nil, err
	}
	return buf[:k], nil
}

// CreateQCOW2Overlay creates a copy-on-write QCOW2 overlay backed by baseImage
// without modifying the base image.
func CreateQCOW2Overlay(ctx context.Context, r *proc.Runner, baseImage, outPath string, force bool) error {
	baseAbs, err := resolvePath(baseImage)
	if err != nil {
		return fmt.Errorf("resolve base image %q: %w", baseImage, err)
	}
	outAbs, err := resolveMaybeMissing(outPath)
	if err != nil {
		return fmt.Errorf("resolve overlay path %q: %w", outPath, err)
	}
	if baseAbs == outAbs {
		return proc.UsageError("overlay output path %q must differ from base image", outPath)
	}

	if _, err := os.Stat(outAbs); err == nil {
		if !force {
			return nil
		}
		if !r.DryRun {
			if err := os.Remove(outAbs); err != nil {
				return fmt.Errorf("remove existing overlay %q: %w", outAbs, err)
			}
		}
	}

	if !r.DryRun {
		if err := os.MkdirAll(filepath.Dir(outAbs), 0o755); err != nil {
			return fmt.Errorf("create overlay dir: %w", err)
		}
	}

	backingFmt, err := DetectFormat(baseAbs)
	if err != nil {
		backingFmt = "qcow2"
	}

	return r.Run(ctx, proc.CmdSpec{
		Name: "qemu-img",
		Args: []string{"create", "-f", "qcow2", "-b", baseAbs, "-F", backingFmt, outAbs},
	})
}

// CopySparse copies a raw disk image sparsely (using reflink when supported)
// while refusing to overwrite src in place.
func CopySparse(ctx context.Context, r *proc.Runner, src, dst string, force bool) error {
	srcAbs, err := resolvePath(src)
	if err != nil {
		return fmt.Errorf("resolve source image %q: %w", src, err)
	}
	dstAbs, err := resolveMaybeMissing(dst)
	if err != nil {
		return fmt.Errorf("resolve destination image %q: %w", dst, err)
	}
	if srcAbs == dstAbs {
		return proc.UsageError("destination image %q must differ from source image", dst)
	}

	if _, err := os.Stat(dstAbs); err == nil && !force {
		return nil
	}
	if !r.DryRun {
		if err := os.MkdirAll(filepath.Dir(dstAbs), 0o755); err != nil {
			return fmt.Errorf("create destination dir: %w", err)
		}
	}

	return r.Run(ctx, proc.CmdSpec{
		Name: "cp",
		Args: []string{"--reflink=auto", "--sparse=always", srcAbs, dstAbs},
	})
}

func resolvePath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real, nil
	}
	return abs, nil
}

func resolveMaybeMissing(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real, nil
	}
	if parentReal, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		return filepath.Join(parentReal, filepath.Base(abs)), nil
	}
	return abs, nil
}
