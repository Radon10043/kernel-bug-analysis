package asterinas

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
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

const (
	defaultReleaseSubstituter = "https://aster-nixos-release.cachix.org"
	defaultReleasePubKey      = "aster-nixos-release.cachix.org-1:xB6U/f5ck5vGDJZ04kPp3zGpZ4Nro9X4+TSSMAETVFE="
	defaultDevSubstituter     = "https://aster-nixos-dev.cachix.org"
	defaultDevPubKey          = "aster-nixos-dev.cachix.org-1:xrCbE2flfliFTQCY/2HeJoT2tCO+5kMTZeLIUH9lnIA="
	scratchDiskSizeBytes      = 64 * 1024 * 1024
)

var consoleEnumRe = regexp.MustCompile(`(console\s*=\s*lib\.mkOption\s*\{\s*type\s*=\s*lib\.types\.enum\s*\[\s*)`)

// CreateImageOpts holds all flags for `kia create-image asterinas`.
type CreateImageOpts struct {
	Kernel                  string
	SourceDir               string
	OutDir                  string
	DiskSizeMB              int
	Force                   bool
	ReleaseSubstituter      string
	ReleaseTrustedPublicKey string
	DevSubstituter          string
	DevTrustedPublicKey     string
}

func (t *Platform) newCreateImageCommand(rt *platform.Runtime) *cobra.Command {
	o := &CreateImageOpts{}
	cmd := &cobra.Command{
		Use:   "asterinas [flags]",
		Short: "Create or update a bootable Asterinas NixOS disk image, SSH keypair, and scratch disks",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return t.runCreateImage(cmd.Context(), rt, o)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"out":       "output-dir",
		"outdir":    "output-dir",
		"source":    "sourcedir",
		"disk-size": "disk-size-mb",
	}))
	fs.StringVar(&o.Kernel, "kernel", "", "built Asterinas kernel directory or bzImage file")
	fs.StringVar(&o.SourceDir, "sourcedir", "", "Asterinas source tree providing distro/ and flake.lock (alias: -source)")
	fs.StringVar(&o.OutDir, "output-dir", "", "output directory for asterinas.img, keys, and scratch disks (aliases: -out, -outdir)")
	fs.IntVar(&o.DiskSizeMB, "disk-size-mb", 16384, "Asterinas NixOS disk size in MiB (alias: -disk-size)")
	fs.BoolVar(&o.Force, "force", false, "rebuild full NixOS image instead of updating an existing matching image in place")
	fs.StringVar(&o.ReleaseSubstituter, "release-substituter", defaultReleaseSubstituter, "Nix release binary cache URL")
	fs.StringVar(&o.ReleaseTrustedPublicKey, "release-trusted-public-key", defaultReleasePubKey, "Nix release binary cache public key")
	fs.StringVar(&o.DevSubstituter, "dev-substituter", defaultDevSubstituter, "Nix dev binary cache URL")
	fs.StringVar(&o.DevTrustedPublicKey, "dev-trusted-public-key", defaultDevPubKey, "Nix dev binary cache public key")
	return cmd
}

func (t *Platform) runCreateImage(ctx context.Context, rt *platform.Runtime, o *CreateImageOpts) error {
	if o.DiskSizeMB < 128 || o.DiskSizeMB > 1048576 {
		return proc.UsageError("-disk-size-mb must be in [128, 1048576] (got %d)", o.DiskSizeMB)
	}

	paths := t.DefaultPaths(rt.Workspace)
	kernelArg := o.Kernel
	if kernelArg == "" {
		kernelArg = paths.KernelDir
	}
	bzPath, kernelDir, vmlinuxPath, manifestPath, buildRecordPath, err := resolveKernelArtifacts(kernelArg)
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

	srcDir := o.SourceDir
	if srcDir == "" && isRegularFile(filepath.Join(kernelDir, "VERSION")) && isDir(filepath.Join(kernelDir, "distro", "etc_nixos")) {
		srcDir = kernelDir
	}
	if srcDir != "" {
		srcDir, err = realPathAbs(srcDir)
		if err != nil {
			return err
		}
	}

	outDir := o.OutDir
	if outDir == "" {
		outDir = filepath.Dir(paths.ImagePath)
	}
	outAbs, err := filepath.Abs(outDir)
	if err != nil {
		return err
	}

	imgPath := filepath.Join(outAbs, "asterinas.img")
	keyPath := filepath.Join(outAbs, "asterinas.id_rsa")
	metaFile := filepath.Join(outAbs, "image-meta.txt")
	shaFile := filepath.Join(outAbs, "kernel.sha256")
	scratchExt2 := filepath.Join(outAbs, "scratch-ext2.img")
	scratchExFAT := filepath.Join(outAbs, "scratch-exfat.img")

	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] create-image asterinas: kernel=%s source=%s out=%s size=%dMiB force=%t\n",
			bzPath, srcDir, outAbs, o.DiskSizeMB, o.Force)
		fmt.Fprintf(rt.Stdout, "[dry-run] outputs: %s, %s, %s, %s\n", imgPath, keyPath, scratchExt2, scratchExFAT)
		return nil
	}

	if err := os.MkdirAll(outAbs, 0o755); err != nil {
		return err
	}
	if !isRegularFile(keyPath) {
		if err := rt.Runner.Run(ctx, proc.CmdSpec{
			Name: "ssh-keygen",
			Args: []string{"-f", keyPath, "-t", "rsa", "-b", "2048", "-N", "", "-C", ""},
		}); err != nil {
			return fmt.Errorf("generate SSH key: %w", err)
		}
	}
	_ = os.Chmod(keyPath, 0o600)
	if !isRegularFile(keyPath + ".pub") {
		pubOut, err := rt.Runner.Output(ctx, proc.CmdSpec{
			Name: "ssh-keygen",
			Args: []string{"-y", "-f", keyPath},
		})
		if err != nil {
			return err
		}
		if err := os.WriteFile(keyPath+".pub", pubOut, 0o644); err != nil {
			return err
		}
	}
	pubRaw, err := os.ReadFile(keyPath + ".pub")
	if err != nil {
		return err
	}
	pubKey := strings.TrimSpace(string(pubRaw))
	pubSum := sha256.Sum256([]byte(pubKey + "\n"))
	pubKeySHA := hex.EncodeToString(pubSum[:])

	rec := parseBuildRecordMeta(buildRecordPath)
	if rec.Version == "unknown" && srcDir != "" {
		if vb, err := os.ReadFile(filepath.Join(srcDir, "VERSION")); err == nil {
			if v := strings.TrimSpace(string(vb)); v != "" {
				rec.Version = v
			}
		}
	}
	if rec.Commit == "unknown" && srcDir != "" {
		if out, err := exec.Command("git", "-C", srcDir, "rev-parse", "--short=12", "HEAD").Output(); err == nil {
			if c := strings.TrimSpace(string(out)); c != "" {
				rec.Commit = c
			}
		}
	}

	expectedBytes := int64(o.DiskSizeMB) * 1024 * 1024
	canUpdateInPlace := false
	bootLayout := "asterinas-nixos"
	if !o.Force && isRegularFile(imgPath) && isRegularFile(metaFile) {
		if st, serr := os.Stat(imgPath); serr == nil && st.Size() == expectedBytes {
			metaMap := readKVFile(metaFile)
			if metaMap["SSH_PUBKEY_SHA256"] == pubKeySHA {
				canUpdateInPlace = true
				if l := metaMap["BOOT_LAYOUT"]; l != "" {
					bootLayout = l
				} else {
					bootLayout = "legacy"
				}
			}
		}
	}

	var buildMode string
	var updatedSlots []string

	if canUpdateInPlace {
		buildMode = "in-place"
		updatedSlots, err = installBzImageIntoDisk(ctx, rt.Runner, imgPath, bzPath, bzSHA)
		if err != nil {
			return err
		}
	} else {
		buildMode = "full"
		if srcDir == "" {
			return proc.UsageError("-sourcedir is required for full NixOS image creation when -kernel is not an Asterinas source tree")
		}
		if !isRegularFile(filepath.Join(srcDir, "VERSION")) ||
			!isRegularFile(filepath.Join(srcDir, "flake.lock")) ||
			!isDir(filepath.Join(srcDir, "distro", "etc_nixos")) ||
			!isDir(filepath.Join(srcDir, "distro", "aster_nixos_installer")) {
			return proc.UsageError("%q does not look like an Asterinas source tree", srcDir)
		}
		verBytes, err := os.ReadFile(filepath.Join(srcDir, "VERSION"))
		if err != nil {
			return err
		}
		actualVersion := strings.TrimSpace(string(verBytes))
		if actualVersion == "" {
			return fmt.Errorf("%s/VERSION is empty", srcDir)
		}
		if rec.Version == "unknown" {
			rec.Version = actualVersion
		}

		slotName, err := buildFullNixOSImage(ctx, rt, o, srcDir, bzPath, imgPath, pubKey, actualVersion, expectedBytes)
		if err != nil {
			return err
		}
		updatedSlots = append(updatedSlots, "nixos-install:"+slotName)
	}

	ensureScratchDisk(ctx, rt.Runner, scratchExt2, "mkfs.ext2", []string{"-b", "4096", "-F", "-q"}, o.Force)
	ensureScratchDisk(ctx, rt.Runner, scratchExFAT, "mkfs.exfat", nil, o.Force)

	joinedSlots := strings.Join(updatedSlots, ",")
	metaText := fmt.Sprintf(
		"TIMESTAMP=%s\nBUILD_MODE=%s\nBOOT_LAYOUT=%s\nIMAGE=%s\nDISK_SIZE_MB=%d\n"+
			"SSH_PUBKEY_SHA256=%s\nBZIMAGE_PATH=%s\nBZIMAGE_SHA256=%s\nVMLINUX_PATH=%s\n"+
			"VMLINUX_SHA256=%s\nASTERINAS_VERSION=%s\nASTERINAS_COMMIT=%s\nKCOV=%s\nKASAN=%s\nKERNEL_SLOTS=%s\n",
		time.Now().UTC().Format(time.RFC3339),
		buildMode,
		bootLayout,
		imgPath,
		o.DiskSizeMB,
		pubKeySHA,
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
	if err := os.WriteFile(metaFile, []byte(metaText), 0o644); err != nil {
		return err
	}

	var shaBuf strings.Builder
	fmt.Fprintf(&shaBuf, "%s  %s\n", bzSHA, bzPath)
	if vmlinuxPath != "" && vmSHA != "" {
		fmt.Fprintf(&shaBuf, "%s  %s\n", vmSHA, vmlinuxPath)
	}
	if err := os.WriteFile(shaFile, []byte(shaBuf.String()), 0o644); err != nil {
		return err
	}

	fmt.Fprintf(rt.Stdout, "Asterinas syzkaller image is ready (%s).\n\nImage:    %s\nSSH key:  %s\nMetadata: %s\nDigests:  %s\n",
		buildMode, imgPath, keyPath, metaFile, shaFile)
	return nil
}

func buildFullNixOSImage(ctx context.Context, rt *platform.Runtime, o *CreateImageOpts, srcDir, bzPath, imgPath, pubKey, actualVersion string, expectedBytes int64) (string, error) {
	pathEnv := os.Getenv("PATH")
	for _, extraBin := range []string{"/root/.nix-profile/bin", "/nix/var/nix/profiles/default/bin"} {
		if isDir(extraBin) && !strings.Contains(":"+pathEnv+":", ":"+extraBin+":") {
			pathEnv = extraBin + ":" + pathEnv
		}
	}
	_ = os.Setenv("PATH", pathEnv)

	for _, tool := range []string{"blockdev", "losetup", "mkfs.ext2", "mkfs.fat", "nix-build", "nix-env", "nix-instantiate", "nix-store", "openssl", "parted"} {
		if _, err := exec.LookPath(tool); err != nil {
			return "", proc.UsageError("missing required command for full Asterinas NixOS image creation: %s", tool)
		}
	}

	nixKernelBin := kernelBinNameForVersion(actualVersion)
	defaultNix := filepath.Join(srcDir, "distro", "aster_nixos_installer", "default.nix")
	if raw, err := os.ReadFile(defaultNix); err == nil && strings.Contains(string(raw), "aster-kernel-osdk-bin") {
		nixKernelBin = "aster-kernel-osdk-bin"
	}

	tmpDistro, err := os.MkdirTemp("", "kia-asterinas-distro-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmpDistro)

	if err := os.MkdirAll(filepath.Join(tmpDistro, "distro"), 0o755); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Join(tmpDistro, "target", "osdk", "iso_root", "boot"), 0o755); err != nil {
		return "", err
	}
	if err := copyFileSimple(filepath.Join(srcDir, "flake.lock"), filepath.Join(tmpDistro, "flake.lock")); err != nil {
		return "", err
	}
	if err := copyFileSimple(filepath.Join(srcDir, "distro", "nixpkgs.nix"), filepath.Join(tmpDistro, "distro", "nixpkgs.nix")); err != nil {
		return "", err
	}
	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name: "cp",
		Args: []string{"-a", filepath.Join(srcDir, "distro", "aster_nixos_installer"), filepath.Join(tmpDistro, "distro", "aster_nixos_installer")},
	}); err != nil {
		return "", err
	}
	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name: "cp",
		Args: []string{"-a", filepath.Join(srcDir, "distro", "etc_nixos"), filepath.Join(tmpDistro, "distro", "etc_nixos")},
	}); err != nil {
		return "", err
	}
	if err := copyFileSimple(bzPath, filepath.Join(tmpDistro, "target", "osdk", "iso_root", "boot", nixKernelBin)); err != nil {
		return "", err
	}

	// Ensure "ttyS0" is accepted by aster_configuration.nix on unpatched upstream Asterinas.
	asterCfgNix := filepath.Join(tmpDistro, "distro", "aster_nixos_installer", "templates", "aster_configuration.nix")
	if raw, err := os.ReadFile(asterCfgNix); err == nil && !strings.Contains(string(raw), `"ttyS0"`) {
		updated := consoleEnumRe.ReplaceAllString(string(raw), `${1}"ttyS0"`+"\n          ")
		if updated == string(raw) {
			return "", fmt.Errorf("failed to locate console enum in %s", asterCfgNix)
		}
		if err := os.WriteFile(asterCfgNix, []byte(updated), 0o644); err != nil {
			return "", err
		}
	}

	randBytes := make([]byte, 32)
	_, _ = rand.Read(randBytes)
	pwOut, err := rt.Runner.Output(ctx, proc.CmdSpec{
		Name:  "openssl",
		Args:  []string{"passwd", "-6", "-stdin"},
		Stdin: strings.NewReader(hex.EncodeToString(randBytes) + "\n"),
	})
	if err != nil {
		return "", fmt.Errorf("generate root password hash: %w", err)
	}
	rootPasswordHash := strings.TrimSpace(string(pwOut))

	nixCfgBase := fmt.Sprintf("syzkaller-%s.nix", actualVersion)
	nixCfgPath := filepath.Join(tmpDistro, "distro", "etc_nixos", nixCfgBase)
	if err := os.WriteFile(nixCfgPath, []byte(renderSyzkallerNixConfig(pubKey, rootPasswordHash)), 0o644); err != nil {
		return "", err
	}

	nixSystem := "x86_64-linux"
	if script := filepath.Join(srcDir, "tools", "nixos", "print_target_nix_system.sh"); isExecutableFile(script) {
		if out, err := rt.Runner.Output(ctx, proc.CmdSpec{Name: script, Args: []string{"x86_64"}}); err == nil {
			if s := strings.TrimSpace(string(out)); s != "" {
				nixSystem = s
			}
		}
	}

	extraSub := o.ReleaseSubstituter + " " + o.DevSubstituter
	extraKeys := o.ReleaseTrustedPublicKey + " " + o.DevTrustedPublicKey
	commonNixArgs := []string{
		"--option", "extra-substituters", extraSub,
		"--option", "extra-trusted-public-keys", extraKeys,
	}

	nixpkgsOut, err := rt.Runner.Output(ctx, proc.CmdSpec{
		Name: "nix-instantiate",
		Args: []string{"--eval", "--raw", "--expr", fmt.Sprintf("builtins.storePath (import %s/distro/nixpkgs.nix {}).path", tmpDistro)},
	})
	if err != nil {
		return "", err
	}
	nixpkgsPath := strings.TrimSpace(string(nixpkgsOut))

	nixosInstallBin, err := exec.LookPath("nixos-install")
	if err != nil {
		out, berr := rt.Runner.Output(ctx, proc.CmdSpec{
			Name: "nix-build",
			Args: append([]string{nixpkgsPath, "-A", "nixos-install"}, append(commonNixArgs, "--no-out-link")...),
		})
		if berr != nil {
			return "", berr
		}
		nixosInstallBin = filepath.Join(strings.TrimSpace(string(out)), "bin", "nixos-install")
	}

	fmt.Fprintf(rt.Stdout, "[create-image] building Asterinas NixOS installer derivation...\n")
	installerArgs := []string{
		filepath.Join(tmpDistro, "distro", "aster_nixos_installer", "default.nix"),
		"--argstr", "target_platform", nixSystem,
		"--argstr", "disable-systemd", "false",
		"--argstr", "stage-2-hook", "/bin/sh -l",
		"--argstr", "log-level", "error",
		"--argstr", "console", "ttyS0",
		"--argstr", "config-file-name", nixCfgBase,
		"--argstr", "extra-substituters", extraSub,
		"--argstr", "extra-trusted-public-keys", extraKeys,
	}
	installerArgs = append(installerArgs, commonNixArgs...)
	installerArgs = append(installerArgs, "--no-out-link")
	installerOut, err := rt.Runner.Output(ctx, proc.CmdSpec{Name: "nix-build", Args: installerArgs})
	if err != nil {
		return "", err
	}
	installerDir := strings.TrimSpace(string(installerOut))

	fmt.Fprintf(rt.Stdout, "[create-image] building NixOS system closure...\n")
	sysArgs := []string{
		filepath.Join(nixpkgsPath, "nixos"),
		"-A", "system",
		"--option", "extra-platforms", nixSystem,
		"--argstr", "system", nixSystem,
		"-I", "nixos-config=" + filepath.Join(installerDir, "etc_nixos", "configuration.nix"),
	}
	sysArgs = append(sysArgs, commonNixArgs...)
	sysArgs = append(sysArgs, "--no-out-link")
	sysOut, err := rt.Runner.Output(ctx, proc.CmdSpec{Name: "nix-build", Args: sysArgs})
	if err != nil {
		return "", err
	}
	systemClosure := strings.TrimSpace(string(sysOut))

	fmt.Fprintf(rt.Stdout, "[create-image] creating and partitioning sparse image (%d MiB)...\n", o.DiskSizeMB)
	imgTmp := fmt.Sprintf("%s.tmp.%d", imgPath, os.Getpid())
	_ = os.Remove(imgTmp)
	defer os.Remove(imgTmp)

	if err := createSparseFile(imgTmp, expectedBytes); err != nil {
		return "", err
	}

	loop, err := image.AttachLoop(ctx, rt.Runner, imgTmp)
	if err != nil {
		return "", err
	}
	tmpMnt, err := os.MkdirTemp("", "kia-asterinas-root-*")
	if err != nil {
		loop.Detach(context.Background(), rt.Runner, 1, 2)
		return "", err
	}
	bootMounted := false
	rootMounted := false
	defer func() {
		if bootMounted {
			_, _ = rt.Runner.Output(context.Background(), proc.CmdSpec{Name: "umount", Args: []string{"-d", filepath.Join(tmpMnt, "boot")}})
		}
		if rootMounted {
			_, _ = rt.Runner.Output(context.Background(), proc.CmdSpec{Name: "umount", Args: []string{"-d", tmpMnt}})
		}
		loop.Detach(context.Background(), rt.Runner, 1, 2)
		_ = os.RemoveAll(tmpMnt)
	}()

	_ = image.SyncPartitionNode(loop.Partition(1))
	_ = image.SyncPartitionNode(loop.Partition(2))

	for _, partedArgs := range [][]string{
		{"-s", loop.Dev, "--", "mklabel", "gpt"},
		{"-s", loop.Dev, "--", "mkpart", "ESP", "fat32", "1MB", "512MB"},
		{"-s", loop.Dev, "--", "mkpart", "root", "ext2", "512MB", "100%"},
		{"-s", loop.Dev, "--", "set", "1", "esp", "on"},
	} {
		if err := rt.Runner.Run(ctx, proc.CmdSpec{Name: "parted", Args: partedArgs}); err != nil {
			return "", err
		}
	}
	if err := loop.WaitPartitions(ctx, rt.Runner, 1, 2); err != nil {
		return "", err
	}

	if err := rt.Runner.Run(ctx, proc.CmdSpec{Name: "mkfs.fat", Args: []string{"-F", "32", "-n", "boot", loop.Partition(1)}}); err != nil {
		return "", err
	}
	if err := rt.Runner.Run(ctx, proc.CmdSpec{Name: "mkfs.ext2", Args: []string{"-F", "-q", "-L", "nixos", loop.Partition(2)}}); err != nil {
		return "", err
	}

	if err := rt.Runner.Run(ctx, proc.CmdSpec{Name: "mount", Args: []string{"-t", "ext2", "-o", "sync,dirsync", loop.Partition(2), tmpMnt}}); err != nil {
		return "", err
	}
	rootMounted = true
	for _, sub := range []string{"boot", "tmp", filepath.Join("etc", "nixos")} {
		if err := os.MkdirAll(filepath.Join(tmpMnt, sub), 0o755); err != nil {
			return "", err
		}
	}
	_ = os.Chmod(filepath.Join(tmpMnt, "tmp"), 0o1777)
	if err := rt.Runner.Run(ctx, proc.CmdSpec{Name: "mount", Args: []string{"-o", "umask=077,sync,dirsync", loop.Partition(1), filepath.Join(tmpMnt, "boot")}}); err != nil {
		return "", err
	}
	bootMounted = true

	for _, name := range []string{"configuration.nix", "aster_configuration.nix"} {
		if err := rt.Runner.Run(ctx, proc.CmdSpec{
			Name: "cp",
			Args: []string{"-L", filepath.Join(installerDir, "etc_nixos", name), filepath.Join(tmpMnt, "etc", "nixos", name)},
		}); err != nil {
			return "", err
		}
	}
	for _, dirName := range []string{"modules", "overlays"} {
		if err := rt.Runner.Run(ctx, proc.CmdSpec{
			Name: "cp",
			Args: []string{"-rL", filepath.Join(installerDir, "etc_nixos", dirName), filepath.Join(tmpMnt, "etc", "nixos") + "/"},
		}); err != nil {
			return "", err
		}
	}

	fmt.Fprintf(rt.Stdout, "[create-image] installing NixOS closure into disk image...\n")
	installArgs := []string{"--root", tmpMnt, "--no-root-passwd", "--system", systemClosure}
	installArgs = append(installArgs, commonNixArgs...)
	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name:   nixosInstallBin,
		Args:   installArgs,
		Env:    []string{"PATH=" + pathEnv + ":/run/current-system/sw/bin"},
		Stdout: rt.Stdout,
		Stderr: rt.Stderr,
	}); err != nil {
		return "", err
	}
	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name: "nix-env",
		Args: []string{"--store", tmpMnt, "-p", filepath.Join(tmpMnt, "nix", "var", "nix", "profiles", "system"), "--delete-generations", "old"},
	}); err != nil {
		return "", err
	}
	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name: "nix-store",
		Args: []string{"--store", tmpMnt, "--gc"},
	}); err != nil {
		return "", err
	}

	_, _ = rt.Runner.Output(ctx, proc.CmdSpec{Name: "sync"})
	if err := rt.Runner.Run(ctx, proc.CmdSpec{Name: "umount", Args: []string{"-d", filepath.Join(tmpMnt, "boot")}}); err != nil {
		return "", err
	}
	bootMounted = false
	if err := rt.Runner.Run(ctx, proc.CmdSpec{Name: "umount", Args: []string{"-d", tmpMnt}}); err != nil {
		return "", err
	}
	rootMounted = false
	loop.Detach(ctx, rt.Runner, 1, 2)

	if err := os.Rename(imgTmp, imgPath); err != nil {
		return "", err
	}
	return nixKernelBin, nil
}

func ensureScratchDisk(ctx context.Context, r *proc.Runner, dst, mkfsBin string, mkfsArgs []string, force bool) {
	if !force && isRegularFile(dst) {
		return
	}
	if _, err := exec.LookPath(mkfsBin); err != nil {
		return
	}
	tmp := fmt.Sprintf("%s.tmp.%d", dst, os.Getpid())
	_ = os.Remove(tmp)
	defer os.Remove(tmp)
	if err := createSparseFile(tmp, scratchDiskSizeBytes); err != nil {
		return
	}
	args := append(append([]string{}, mkfsArgs...), tmp)
	if err := r.Run(ctx, proc.CmdSpec{Name: mkfsBin, Args: args}); err != nil {
		return
	}
	_ = image.CopySparse(ctx, r, tmp, dst, true)
}

func createSparseFile(path string, sizeBytes int64) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if err := f.Truncate(sizeBytes); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func readKVFile(path string) map[string]string {
	out := map[string]string{}
	raw, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if idx := strings.IndexByte(line, '='); idx > 0 {
			out[strings.TrimSpace(line[:idx])] = strings.TrimSpace(line[idx+1:])
		}
	}
	return out
}

func renderSyzkallerNixConfig(pubKey, rootPasswordHash string) string {
	return fmt.Sprintf(`{
  config,
  lib,
  pkgs,
  ...
}:
let
  syzkallerDropbear = pkgs.dropbear.override {
    sftpPath = "${pkgs.openssh}/libexec/sftp-server";
  };
  syzkallerStage1 = pkgs.writeTextFile {
    name = "stage-1-init";
    executable = true;
    text = ''
      #!/bin/sh
      export PATH=/bin

      NEW_ROOT=""
      NEW_INIT=""
      BREAK=""
      ARGS=""

      for arg in "$@"; do
        case "$arg" in
          root=*) NEW_ROOT=''${arg#root=} ;;
          init=*) NEW_INIT=''${arg#init=} ;;
          rd.break=*) BREAK=''${arg#rd.break=} ;;
          *) ARGS="$ARGS $arg" ;;
        esac
      done

      if [ "$BREAK" = "1" ]; then
        exec /bin/sh
      fi
      if [ -z "$NEW_ROOT" ] || [ -z "$NEW_INIT" ]; then
        echo "Error: 'root=' and 'init=' parameters are required."
        exit 1
      fi

      mkdir -p /dev
      mount -t devtmpfs devtmpfs /dev 2>/dev/null || true
      mkdir -p /dev/pts
      mount -t devpts devpts /dev/pts 2>/dev/null || true
      chmod 0666 /dev/pts/ptmx 2>/dev/null || true
      ln -sfn pts/ptmx /dev/ptmx 2>/dev/null || true
      mkdir -p /sysroot
      mount -t ext2 "$NEW_ROOT" /sysroot
      mount -t proc none /sysroot/proc
      mount --move /dev /sysroot/dev
      if [ ! -c /sysroot/dev/console ]; then
        mknod /sysroot/dev/console c 4 64 2>/dev/null || true
      fi

      exec switch_root /sysroot "$NEW_INIT" $ARGS
    '';
  };
  syzkallerInitrd = pkgs.runCommand "syzkaller-initrd" {
    nativeBuildInputs = [ pkgs.cpio pkgs.gzip ];
  } ''
    root=$(mktemp -d)
    mkdir -p "$root/bin" "$root/dev" "$root/proc" "$root/sys" "$root/sysroot"
    cp ${pkgs.pkgsStatic.busybox}/bin/busybox "$root/bin/busybox"
    chmod 0755 "$root/bin/busybox"
    for cmd in sh ash mkdir mount umount chmod ln mknod switch_root cat ls echo sleep; do
      ln -s busybox "$root/bin/$cmd"
    done
    cp ${syzkallerStage1} "$root/init"
    chmod 0755 "$root/init"
    mkdir -p "$out"
    (
      cd "$root"
      find . -mindepth 1 -printf '%%P\0' | LC_ALL=C sort -z | cpio --null -o -H newc --reproducible 2>/dev/null \
        || find . -mindepth 1 -printf '%%P\0' | LC_ALL=C sort -z | cpio --null -o -H newc
    ) | gzip -9 > "$out/initrd"
  '';
  syzkallerStage2 = pkgs.writeShellScript "syzkaller-stage2" ''
    export HOME=/root
    export PATH=${lib.makeBinPath [
      pkgs.coreutils
      pkgs.findutils
      pkgs.openssh
      syzkallerDropbear
      pkgs.util-linux
    ]}:/run/current-system/sw/bin:$PATH

    mount -n -o remount,rw none / 2>/dev/null || true
    mkdir -p /proc /sys /dev/pts /dev/shm /run /tmp /root/.ssh /etc/dropbear
    chmod 1777 /tmp
    [ -e /proc/mounts ] || mount -t proc proc /proc 2>/dev/null || true
    [ -e /sys/class ] || mount -t sysfs sysfs /sys 2>/dev/null || true
    [ -e /dev/pts/ptmx ] || mount -t devpts devpts /dev/pts 2>/dev/null || true
    mount -t tmpfs -o nosuid,nodev,strictatime,mode=1777 tmpfs /dev/shm 2>/dev/null || mount -t tmpfs tmpfs /dev/shm 2>/dev/null || true
    chmod 1777 /dev/shm 2>/dev/null || true
    mount -t tmpfs -o nosuid,nodev,mode=755 tmpfs /run 2>/dev/null || mount -t tmpfs tmpfs /run 2>/dev/null || true
    mkdir -p /run/keys /run/wrappers/bin
    mount -t ramfs -o nosuid,nodev,mode=750 ramfs /run/keys 2>/dev/null || mount -t ramfs ramfs /run/keys 2>/dev/null || true
    mkdir -p /sys/fs/cgroup 2>/dev/null && mount -t cgroup2 none /sys/fs/cgroup 2>/dev/null || true
    mkdir -p /sys/kernel/config 2>/dev/null && mount -t configfs none /sys/kernel/config 2>/dev/null || true

    mkdir -p /run/syz-overlay /mnt/overlay
    mount -t tmpfs -o mode=0755 tmpfs /run/syz-overlay 2>/dev/null || true
    mkdir -p /run/syz-overlay/lower/dir /run/syz-overlay/upper /run/syz-overlay/work
    echo seed > /run/syz-overlay/lower/seed.txt 2>/dev/null || true
    echo lower > /run/syz-overlay/lower/dir/nested.txt 2>/dev/null || true
    chmod -R 0777 /run/syz-overlay/lower /run/syz-overlay/upper 2>/dev/null || true
    mount -t overlay overlay -o lowerdir=/run/syz-overlay/lower,upperdir=/run/syz-overlay/upper,workdir=/run/syz-overlay/work /mnt/overlay 2>/dev/null || true
    chmod 1777 /mnt/overlay 2>/dev/null || true

    for dir in /dev/dri /dev/input; do
      [ -d "$dir" ] && chmod 0755 "$dir" 2>/dev/null || true
    done
    for dev in /dev/loop* /dev/dri/* /dev/fb0 /dev/input/* /dev/hwrng /dev/hvc0; do
      [ -e "$dev" ] && chmod 0666 "$dev" 2>/dev/null || true
    done

    systemConfig=$(readlink -f /nix/var/nix/profiles/system 2>/dev/null || echo /nix/var/nix/profiles/system)
    ln -sfn "$systemConfig" /run/current-system
    ln -sfn "$systemConfig" /run/booted-system
    ln -sfn sh /bin/bash
    echo asterinas-syzkaller > /proc/sys/kernel/hostname 2>/dev/null || true
    if [ -e /dev/kcov ]; then
      mkdir -p /sys/kernel/debug 2>/dev/null && ln -s /dev/kcov /sys/kernel/debug/kcov 2>/dev/null || true
    fi

    chmod 700 /root/.ssh
    cat > /root/.ssh/authorized_keys <<'AUTHORIZED_KEYS'
%s
AUTHORIZED_KEYS
    chmod 600 /root/.ssh/authorized_keys

    if [ ! -f /etc/dropbear/dropbear_ed25519_host_key ]; then
      dropbearkey -t ed25519 -f /etc/dropbear/dropbear_ed25519_host_key >/dev/null
      chmod 600 /etc/dropbear/dropbear_ed25519_host_key
    fi

    trap "" HUP INT QUIT TERM USR1 USR2 PIPE ALRM TSTP TTIN TTOU
    while :; do
      (
        trap - HUP INT QUIT TERM USR1 USR2 PIPE ALRM TSTP TTIN TTOU
        exec ${syzkallerDropbear}/bin/dropbear -F -E -p 10.0.2.15:22 -r /etc/dropbear/dropbear_ed25519_host_key -s -g
      ) || true
      sleep 1
    done
  '';
in
{
  imports = [ ./aster_configuration.nix ];
  nixpkgs.overlays = lib.mkForce [ (import ./overlays/systemd/default.nix) ];
  boot.loader.timeout = lib.mkForce 0;
  aster_nixos.disable-systemd = "true";
  aster_nixos.stage-2-hook = "exec ${syzkallerStage2}";
  system.activationScripts.syzkallerDropbearHostKey = lib.stringAfter [ "etc" ] ''
    ${pkgs.coreutils}/bin/mkdir -p /etc/dropbear
    if [ ! -f /etc/dropbear/dropbear_ed25519_host_key ]; then
      ${syzkallerDropbear}/bin/dropbearkey -t ed25519 -f /etc/dropbear/dropbear_ed25519_host_key >/dev/null
      ${pkgs.coreutils}/bin/chmod 600 /etc/dropbear/dropbear_ed25519_host_key
    fi
  '';
  system.systemBuilderCommands = lib.mkAfter ''
    ln -sfn ${syzkallerInitrd}/initrd $out/initrd
    if [ -e $out/stage-2-init ]; then
      rm -f $out/stage-2-init
      ln -s ${syzkallerStage2} $out/stage-2-init
    else
      rm -f $out/init
      ln -s ${syzkallerStage2} $out/init
    fi
  '';
  networking.hostName = "asterinas-syzkaller";
  networking.resolvconf.enable = false;
  environment.etc."resolv.conf".text = ''
    nameserver 8.8.8.8
  '';
  services.openssh.enable = true;
  services.openssh.settings = {
    PermitRootLogin = "prohibit-password";
    PasswordAuthentication = false;
    KbdInteractiveAuthentication = false;
  };
  users.users.root.openssh.authorizedKeys.keys = [ "%s" ];
  users.users.root.hashedPassword = lib.mkForce "%s";
  environment.systemPackages = with pkgs; [
    coreutils findutils gdb iproute2 iputils openssh procps strace util-linux
  ];
  system.nixos.distroName = "Asterinas NixOS syzkaller";
  system.stateVersion = "26.05";
}
`, pubKey, pubKey, rootPasswordHash)
}
