package asterinas_test

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Radon10043/kia/pkg/cli"
	"github.com/Radon10043/kia/pkg/os/asterinas"
	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/workspace"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeValidBzImage(t *testing.T, path string) {
	t.Helper()
	buf := make([]byte, 0x300)
	buf[0x1FE] = 0x55
	buf[0x1FF] = 0xAA
	copy(buf[0x202:0x206], []byte("HdrS"))
	require.NoError(t, os.WriteFile(path, buf, 0o644))
}

func zlibCompress(t *testing.T, payload []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := zlib.NewWriter(&b)
	_, err := zw.Write(payload)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return b.Bytes()
}

func setupAsterinasWorkspace(t *testing.T) string {
	t.Helper()
	ws := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(ws, "Makefile"), []byte("kia:\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(ws, "config", "asterinas"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "config", "asterinas", "asterinas.toml"), []byte(`
rust_toolchain = "nightly-2026-07-21"
lto = false

[instrumentation]
kcov = false
kasan = false

[build]
profile = "dev"
strip_elf = true
override_configs = ["profile.dev.opt-level=2"]

[boot]
method = "vmm-direct"
kcmd_args = ["loglevel=error", "earlycon", "console=ttyS0"]

[grub]
boot_protocol = "linux"

[arch.x86_64]
ostd_task_stack_size_in_pages = 64
`), 0o644))

	kdir := filepath.Join(ws, ".workdir", "kernel", "asterinas")
	require.NoError(t, os.MkdirAll(filepath.Join(kdir, "osdk"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(kdir, "kernel"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(kdir, "VERSION"), []byte("0.18.1\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(kdir, "osdk", "Cargo.toml"), []byte("[package]\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(kdir, "kernel", "Cargo.toml"), []byte("[package]\n"), 0o644))
	makeValidBzImage(t, filepath.Join(kdir, "bzImage"))
	require.NoError(t, os.WriteFile(filepath.Join(kdir, "vmlinux"), []byte("\x7fELFdummy"), 0o644))

	imgDir := filepath.Join(ws, ".workdir", "image", "asterinas")
	require.NoError(t, os.MkdirAll(imgDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(imgDir, "asterinas.img"), make([]byte, 1024), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(imgDir, "asterinas.id_rsa"), []byte("key"), 0o600))

	reproDir := filepath.Join(ws, ".workdir", "repro")
	require.NoError(t, os.MkdirAll(reproDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(reproDir, "repro.c"), []byte("int main(void){return 0;}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(reproDir, "repro.syz"), []byte("getpid()\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(reproDir, "kernel.log"), []byte("panicked at kernel/src/main.rs:1\n"), 0o644))

	syzDir := filepath.Join(ws, ".workdir", "syzkaller")
	require.NoError(t, os.MkdirAll(filepath.Join(syzDir, "bin", "linux_amd64"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(syzDir, "Makefile"), []byte("all:\n"), 0o644))
	return ws
}

func TestAsterinasDefaultPathsAndPorts(t *testing.T) {
	tgt := &asterinas.Platform{}
	assert.Equal(t, "asterinas", tgt.Name())
	assert.Equal(t, platform.Ports{SSH: 10022, QMP: 10023, Monitor: 10024}, tgt.DefaultPorts())

	ws := workspace.Workspace{Root: "/repo"}
	p := tgt.DefaultPaths(ws)
	assert.Equal(t, "/repo/.workdir/kernel/asterinas", p.KernelDir)
	assert.Equal(t, "/repo/config/asterinas/asterinas.toml", p.ConfigFile)
	assert.Equal(t, "/repo/.workdir/image/asterinas/asterinas.img", p.ImagePath)
	assert.Equal(t, "/repo/.workdir/image/asterinas/asterinas.id_rsa", p.SSHKey)
}

func TestAsterinasZeroShortFlags(t *testing.T) {
	rt := &platform.Runtime{}
	root := cli.NewRootCommand(rt)
	cli.VisitAllFlags(root, func(c *cobra.Command, f *pflag.Flag) {
		if strings.Contains(c.CommandPath(), "asterinas") {
			assert.Empty(t, f.Shorthand, "flag -%s on %q must not have a shorthand", f.Name, c.CommandPath())
		}
	})
}

func TestParseBuildConfigValidation(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.toml")
	require.NoError(t, os.WriteFile(good, []byte(`
rust_toolchain = "nightly-2026-07-21"
lto = false
[instrumentation]
kcov = true
kasan = false
[build]
profile = "dev"
features = ["foo"]
[boot]
method = "vmm-direct"
kcmd_args = ["loglevel=error", "console=ttyS0"]
[arch.x86_64]
ostd_task_stack_size_in_pages = 128
[arch.x86_64.build]
features = ["bar"]
`), 0o644))

	cfg, err := asterinas.ParseBuildConfig(good, "", "debug")
	require.NoError(t, err)
	assert.Equal(t, "x86_64", cfg.Arch)
	assert.True(t, cfg.KCOV)
	assert.Equal(t, 128, cfg.OSTDStackPages)
	assert.Equal(t, []string{"foo", "bar"}, cfg.Features)
	assert.Contains(t, cfg.KcmdArgs, "loglevel=debug")

	// Unknown top-level key rejected.
	badKey := filepath.Join(dir, "badkey.toml")
	require.NoError(t, os.WriteFile(badKey, []byte("bogus = 1\n"), 0o644))
	_, err = asterinas.ParseBuildConfig(badKey, "", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown top-level key")

	// LTO override rejected when lto=false.
	badLto := filepath.Join(dir, "badlto.toml")
	require.NoError(t, os.WriteFile(badLto, []byte("lto = false\n[build]\noverride_configs = [\"profile.dev.lto=true\"]\n"), 0o644))
	_, err = asterinas.ParseBuildConfig(badLto, "", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not enable LTO")
}

func TestBuildQEMUArgsModernVirtioAndOffloads(t *testing.T) {
	opts := &asterinas.QEMUOpts{
		SSHPort:      10022,
		QMPPort:      10023,
		MonitorPort:  10024,
		OVMF:         "/usr/share/qemu/OVMF.fd",
		SMP:          2,
		Mem:          "4096",
		VirtiofsSock: "/tmp/vfs.sock",
		VirtiofsTag:  "aster-virtiofs",
	}
	args := asterinas.BuildQEMUArgs(opts, "/img/asterinas.img", "raw", "/img/ext2.img", "/img/exfat.img", true, 5, true)
	joined := strings.Join(args, " ")
	assert.Contains(t, joined, "-machine q35,kernel-irqchip=split")
	assert.Contains(t, joined, "-bios /usr/share/qemu/OVMF.fd")
	assert.Contains(t, joined, "disable-legacy=on,disable-modern=off")
	assert.Contains(t, joined, "csum=off,ctrl_guest_offloads=off")
	assert.Contains(t, joined, "queue_reset=off")
	assert.Contains(t, joined, "nvme,serial=syz0,drive=nvme0")
	assert.Contains(t, joined, "vhost-vsock-pci,guest-cid=5,disable-legacy=on,disable-modern=off")
	assert.Contains(t, joined, "memory-backend-memfd,id=mem0,size=4096M,share=on")
	assert.Contains(t, joined, "vhost-user-fs-pci,chardev=char0,tag=aster-virtiofs")
}

func TestExtractImagesFromSyzAndCWithTruncatedAdler32(t *testing.T) {
	payload := []byte("EXFAT_FAKE_SUPERBLOCK_DATA_1234567890")
	compressed := zlibCompress(t, payload)
	// Corrupt the trailing adler32 checksum to prove raw DEFLATE extraction still succeeds.
	mutated := append([]byte{}, compressed[:len(compressed)-2]...)
	b64 := base64.StdEncoding.EncodeToString(mutated)

	syzText := fmt.Sprintf("syz_mount_image$exfat(0x0, 0x0, 0x%x, &(0x7f000000)=\"$%s\", 0x0, 0x0)\n", len(mutated), b64)
	imgs, err := asterinas.ExtractImagesFromSyz(syzText)
	require.NoError(t, err)
	require.Len(t, imgs, 1)
	assert.Equal(t, "exfat", imgs[0].FSType)
	assert.Equal(t, payload, imgs[0].Raw)

	// C reproducer with memcpy + syz_mount_image.
	var hexEsc strings.Builder
	for _, b := range mutated {
		fmt.Fprintf(&hexEsc, "\\x%02x", b)
	}
	cText := fmt.Sprintf(`
memcpy((void*)0x20000000, "ext2\000", 5);
memcpy((void*)0x20001000, "%s", %d);
syz_mount_image(0x20000000, 0, 0, 0, 0, %d, 0x20001000);
`, hexEsc.String(), len(mutated), len(mutated))
	cImgs, err := asterinas.ExtractImagesFromC(cText)
	require.NoError(t, err)
	require.Len(t, cImgs, 1)
	assert.Equal(t, "ext2", cImgs[0].FSType)
	assert.Equal(t, payload, cImgs[0].Raw)

	// End-to-end CLI extract-image with --pad-512.
	ws := setupAsterinasWorkspace(t)
	inC := filepath.Join(ws, ".workdir", "repro", "embedded.c")
	outImg := filepath.Join(ws, ".workdir", "repro", "out.img")
	require.NoError(t, os.WriteFile(inC, []byte(cText), 0o644))

	var out, errBuf bytes.Buffer
	err = cli.Execute(context.Background(), []string{
		"-workspace", ws, "extract-image", "asterinas",
		"-pad-512", "-output", outImg, inC,
	}, &out, &errBuf)
	require.NoError(t, err, "stderr: %s", errBuf.String())
	written, err := os.ReadFile(outImg)
	require.NoError(t, err)
	assert.Equal(t, 512, len(written))
	assert.True(t, bytes.HasPrefix(written, payload))
}

func TestAsterinasDryRuns(t *testing.T) {
	ws := setupAsterinasWorkspace(t)
	crushCfg := filepath.Join(ws, ".workdir", "repro", "crush.cfg")
	require.NoError(t, os.WriteFile(crushCfg, []byte(`{
		"target": "linux/amd64",
		"workdir": "`+filepath.Join(ws, ".workdir", "repro")+`",
		"kernel_obj": "`+filepath.Join(ws, ".workdir", "kernel", "asterinas")+`",
		"kernel_src": "`+filepath.Join(ws, ".workdir", "kernel", "asterinas")+`",
		"image": "`+filepath.Join(ws, ".workdir", "image", "asterinas", "asterinas.img")+`",
		"sshkey": "`+filepath.Join(ws, ".workdir", "image", "asterinas", "asterinas.id_rsa")+`",
		"syzkaller": "`+filepath.Join(ws, ".workdir", "syzkaller")+`",
		"type": "qemu"
	}`), 0o644))

	cases := []struct {
		name     string
		args     []string
		contains string
	}{
		{"build", []string{"--workspace", ws, "--dry-run", "build", "asterinas"}, "cargo-osdk"},
		{"install", []string{"-workspace", ws, "-dry-run", "install", "asterinas"}, "/esp/NvVars"},
		{"qemu", []string{"-workspace", ws, "-dry-run", "qemu", "asterinas", "-vsock-cid", "7"}, "vhost-vsock-pci,guest-cid=7"},
		{"exec-c", []string{"-workspace", ws, "-dry-run", "exec", "asterinas", filepath.Join(ws, ".workdir", "repro", "repro.c")}, "-static"},
		{"exec-syz-via-c", []string{"-workspace", ws, "-dry-run", "exec", "asterinas", "-via-c", filepath.Join(ws, ".workdir", "repro", "repro.syz")}, "syz-prog2c"},
		{"symbolize", []string{"-workspace", ws, "-dry-run", "symbolize", "asterinas"}, "syz-symbolize"},
		{"create-image", []string{"-workspace", ws, "-dry-run", "create-image", "asterinas"}, "scratch-exfat.img"},
		{"crush", []string{"-workspace", ws, "-dry-run", "crush", "asterinas", "-config", crushCfg, filepath.Join(ws, ".workdir", "repro", "repro.syz")}, "syz-crush"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			err := cli.Execute(context.Background(), tc.args, &out, &errBuf)
			require.NoError(t, err, "stderr: %s", errBuf.String())
			assert.Contains(t, out.String(), tc.contains)
		})
	}
}
