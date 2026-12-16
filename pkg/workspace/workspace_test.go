package workspace

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDiscoverAndPaths(t *testing.T) {
	tmp := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "Makefile"), []byte("all:\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(tmp, "config", "linux"), 0o755))
	nested := filepath.Join(tmp, "a", "b")
	require.NoError(t, os.MkdirAll(nested, 0o755))

	origWD, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	require.NoError(t, os.Chdir(nested))

	ws, err := Discover("")
	require.NoError(t, err)
	realTmp, err := filepath.EvalSymlinks(tmp)
	require.NoError(t, err)
	require.Equal(t, realTmp, ws.Root)

	// Runtime data defaults under .workdir/, while config/ lives in the repo root.
	require.Equal(t, filepath.Join(realTmp, ".workdir", "kernel", "linux"), ws.KernelDir("linux"))
	require.Equal(t, filepath.Join(realTmp, ".workdir", "image", "debian", "trixie"), ws.ImageDir("debian", "trixie"))
	require.Equal(t, filepath.Join(realTmp, ".workdir", "repro", "kernel.log"), ws.ReproDir("kernel.log"))
	require.Equal(t, filepath.Join(realTmp, ".workdir", "syzkaller", "bin"), ws.SyzkallerDir("bin"))
	require.Equal(t, filepath.Join(realTmp, "config", "linux", "linux.config"), ws.ConfigDir("linux", "linux.config"))
}

func TestResolveLinuxArch(t *testing.T) {
	cases := []struct {
		in        string
		canonical string
		qemu      string
		syz       string
		debian    string
	}{
		{"x86_64", "x86_64", "x86_64", "amd64", "amd64"},
		{"amd64", "x86_64", "x86_64", "amd64", "amd64"},
		{"arm64", "arm64", "aarch64", "arm64", "arm64"},
		{"aarch64", "arm64", "aarch64", "arm64", "arm64"},
		{"riscv64", "riscv64", "riscv64", "riscv64", "riscv64"},
		{"armhf", "arm", "arm", "arm", "armel"},
		{"i386", "386", "i386", "386", "i386"},
	}
	for _, tc := range cases {
		info, err := ResolveLinuxArch(tc.in)
		require.NoError(t, err, tc.in)
		require.Equal(t, tc.canonical, info.Canonical)
		require.Equal(t, tc.qemu, info.QEMU)
		require.Equal(t, tc.syz, info.Syz)
		require.Equal(t, tc.debian, info.Debian)
	}

	_, err := ResolveLinuxArch("sparc64")
	require.Error(t, err)
}
