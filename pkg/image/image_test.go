package image

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Radon10043/kia/pkg/proc"
	"github.com/stretchr/testify/require"
)

func TestDetectFormatAndELF(t *testing.T) {
	tmp := t.TempDir()

	qcowPath := filepath.Join(tmp, "disk.qcow2")
	require.NoError(t, os.WriteFile(qcowPath, []byte{'Q', 'F', 'I', 0xfb, 0x00, 0x00, 0x00, 0x03}, 0o644))
	fmtName, err := DetectFormat(qcowPath)
	require.NoError(t, err)
	require.Equal(t, "qcow2", fmtName)

	rawPath := filepath.Join(tmp, "disk.img")
	require.NoError(t, os.WriteFile(rawPath, []byte("plain raw disk bytes"), 0o644))
	fmtName, err = DetectFormat(rawPath)
	require.NoError(t, err)
	require.Equal(t, "raw", fmtName)

	elfPath := filepath.Join(tmp, "repro.bin")
	require.NoError(t, os.WriteFile(elfPath, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1, 0}, 0o755))
	isELF, err := IsELF(elfPath)
	require.NoError(t, err)
	require.True(t, isELF)

	isELF, err = IsELF(rawPath)
	require.NoError(t, err)
	require.False(t, isELF)
}

func TestCreateQCOW2OverlayGuardsSamePath(t *testing.T) {
	tmp := t.TempDir()
	base := filepath.Join(tmp, "base.qcow2")
	require.NoError(t, os.WriteFile(base, []byte{'Q', 'F', 'I', 0xfb, 0, 0, 0, 3}, 0o644))

	var out bytes.Buffer
	r := &proc.Runner{DryRun: true, Stdout: &out, Stderr: &out}

	err := CreateQCOW2Overlay(context.Background(), r, base, base, true)
	require.Error(t, err)
	require.Equal(t, proc.ExitUsage, proc.ExitCode(err))

	overlay := filepath.Join(tmp, "sub", "overlay.qcow2")
	err = CreateQCOW2Overlay(context.Background(), r, base, overlay, false)
	require.NoError(t, err)
	require.Contains(t, out.String(), "qemu-img create -f qcow2 -b")
	require.Contains(t, out.String(), "-F qcow2")
}
