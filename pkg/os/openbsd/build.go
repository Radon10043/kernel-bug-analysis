package openbsd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/Radon10043/kia/pkg/image"
	"github.com/Radon10043/kia/pkg/platform"
	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/qemu"
	kiassh "github.com/Radon10043/kia/pkg/ssh"
	"github.com/spf13/cobra"
)

// BuildOpts holds all flags for `kia build openbsd`.
type BuildOpts struct {
	SourceDir string
	Config    string
	KernConf  string
	Arch      string
	ObjDir    string
	Image     string
	Key       string
	Jobs      int
	Mem       string
	SSHPort   int
	LogFile   string
	Clean     bool
	Ephemeral bool
	KVM       bool
	NoKVM     bool
}

type syncManifest struct {
	BaseSig    [3]any              `json:"base_sig"`
	RemoteSrc  string              `json:"remote_src"`
	TargetArch string              `json:"target_arch"`
	KernConf   string              `json:"kernconf"`
	ConfigSHA  string              `json:"config_sha"`
	Files      map[string][3]int64 `json:"files"`
}

func (t *Platform) newBuildCommand(rt *platform.Runtime) *cobra.Command {
	o := &BuildOpts{}
	defaultJobs := runtime.NumCPU()
	if defaultJobs < 1 {
		defaultJobs = 2
	}
	cmd := &cobra.Command{
		Use:   "openbsd [flags]",
		Short: "Build OpenBSD bsd and bsd.gdb (natively on OpenBSD or via cached build VM on Linux)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return t.runBuild(cmd.Context(), rt, o)
		},
	}

	fs := cmd.Flags()
	fs.SetNormalizeFunc(platform.NormalizeAliases(map[string]string{
		"source": "sourcedir",
		"port":   "ssh-port",
	}))
	fs.StringVar(&o.SourceDir, "sourcedir", "", "OpenBSD source tree containing sys/ (alias: -source)")
	fs.StringVar(&o.Config, "config", "", "OpenBSD kernel config file (default: config/openbsd/openbsd.config)")
	fs.StringVar(&o.KernConf, "kernconf", "SYZKALLER", "kernel config name under sys/arch/<arch>/conf")
	fs.StringVar(&o.Arch, "arch", "amd64", "OpenBSD target architecture (amd64)")
	fs.StringVar(&o.ObjDir, "objdir", "", "output directory for bsd and bsd.gdb (default: <sourcedir>/obj)")
	fs.StringVar(&o.Image, "image", "", "OpenBSD QCOW2 image used for Linux-host VM builds")
	fs.StringVar(&o.Key, "key", "", "SSH private key for the OpenBSD build VM image")
	fs.IntVar(&o.Jobs, "jobs", defaultJobs, "parallel build jobs")
	fs.StringVar(&o.Mem, "mem", "4G", "build VM memory (Linux host only)")
	fs.IntVar(&o.SSHPort, "ssh-port", 0, "build VM host SSH port, 0 picks a free port (alias: -port)")
	fs.StringVar(&o.LogFile, "log", "", "build VM serial console log file")
	fs.BoolVar(&o.Clean, "clean", false, "wipe cached build VM / compile dir before building")
	fs.BoolVar(&o.Ephemeral, "ephemeral", false, "boot build VM with -snapshot without persisting object cache")
	fs.BoolVar(&o.KVM, "kvm", false, "force KVM acceleration for build VM")
	fs.BoolVar(&o.NoKVM, "no-kvm", false, "force TCG software emulation for build VM")
	return cmd
}

// ChooseRemoteSrc decides the in-VM OpenBSD build source path and optional
// -ffile-prefix-map flag when the host source path begins with a reserved
// OpenBSD root directory prefix.
func ChooseRemoteSrc(hostSrc string) (remoteSrc, prefixMapFlag string) {
	reserved := []string{"/bin/", "/sbin/", "/usr/", "/etc/", "/var/", "/dev/", "/stand/"}
	norm := strings.TrimRight(hostSrc, "/") + "/"
	for _, p := range reserved {
		if strings.HasPrefix(norm, p) {
			return "/root/openbsd-src", fmt.Sprintf("-ffile-prefix-map=/root/openbsd-src=%s", hostSrc)
		}
	}
	return hostSrc, ""
}

func (t *Platform) runBuild(ctx context.Context, rt *platform.Runtime, o *BuildOpts) error {
	if o.KVM && o.NoKVM {
		return proc.UsageError("-kvm and -no-kvm cannot both be specified")
	}
	if o.Jobs <= 0 {
		return proc.UsageError("-jobs must be positive (got %d)", o.Jobs)
	}
	arch, err := normalizeOpenBSDArch(o.Arch)
	if err != nil {
		return err
	}

	paths := t.DefaultPaths(rt.Workspace)
	srcDir := o.SourceDir
	if srcDir == "" {
		srcDir = paths.KernelDir
	}
	if !isDir(filepath.Join(srcDir, "sys")) {
		return proc.UsageError("OpenBSD source directory %q does not contain sys/", srcDir)
	}
	srcAbs, err := realPathAbs(srcDir)
	if err != nil {
		return err
	}

	cfgPath := o.Config
	if cfgPath == "" {
		cfgPath = paths.ConfigFile
	}
	if !isRegularFile(cfgPath) {
		return proc.UsageError("OpenBSD kernel config %q does not exist", cfgPath)
	}
	cfgAbs, err := realPathAbs(cfgPath)
	if err != nil {
		return err
	}

	objDir := o.ObjDir
	if objDir == "" {
		objDir = filepath.Join(srcAbs, "obj")
	}
	objAbs, err := filepath.Abs(objDir)
	if err != nil {
		return err
	}

	kernConf := o.KernConf
	if kernConf == "" {
		kernConf = "SYZKALLER"
	}

	if runtime.GOOS == "openbsd" {
		return t.buildNativeOpenBSD(ctx, rt, srcAbs, cfgAbs, objAbs, arch, kernConf, o.Jobs, o.Clean)
	}
	if runtime.GOOS != "linux" {
		return proc.UsageError("unsupported host OS %q for OpenBSD build (expected linux or openbsd)", runtime.GOOS)
	}
	return t.buildViaLinuxVM(ctx, rt, o, srcAbs, cfgAbs, objAbs, arch, kernConf, paths)
}

func (t *Platform) buildNativeOpenBSD(ctx context.Context, rt *platform.Runtime, srcAbs, cfgAbs, objAbs, arch, kernConf string, jobs int, clean bool) error {
	confDir := filepath.Join(srcAbs, "sys", "arch", arch, "conf")
	confDst := filepath.Join(confDir, kernConf)
	compileDir := filepath.Join(srcAbs, "sys", "arch", arch, "compile", kernConf)

	if rt.DryRun {
		fmt.Fprintf(rt.Stdout, "[dry-run] cp %s %s\n", cfgAbs, confDst)
		if clean {
			fmt.Fprintf(rt.Stdout, "[dry-run] rm -rf %s\n", compileDir)
		}
		fmt.Fprintf(rt.Stdout, "[dry-run] (cd %s && config %s && cd %s && make depend && make -j%d)\n",
			confDir, kernConf, compileDir, jobs)
		fmt.Fprintf(rt.Stdout, "[dry-run] cp %s/{bsd,bsd.gdb} %s/\n", compileDir, objAbs)
		return nil
	}

	if err := os.MkdirAll(objAbs, 0o755); err != nil {
		return err
	}
	if cfgAbs != confDst {
		data, err := os.ReadFile(cfgAbs)
		if err != nil {
			return err
		}
		if err := os.WriteFile(confDst, data, 0o644); err != nil {
			return err
		}
	}
	if clean && isDir(compileDir) {
		_ = os.RemoveAll(compileDir)
	}

	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name:   "config",
		Args:   []string{kernConf},
		Dir:    confDir,
		Stdout: rt.Stdout,
		Stderr: rt.Stderr,
	}); err != nil {
		return err
	}
	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name:   "make",
		Args:   []string{"depend"},
		Dir:    compileDir,
		Stdout: rt.Stdout,
		Stderr: rt.Stderr,
	}); err != nil {
		return err
	}
	if err := rt.Runner.Run(ctx, proc.CmdSpec{
		Name:   "make",
		Args:   []string{fmt.Sprintf("-j%d", jobs)},
		Dir:    compileDir,
		Stdout: rt.Stdout,
		Stderr: rt.Stderr,
	}); err != nil {
		return err
	}

	var bsdBin, bsdGDB string
	for _, dir := range []string{filepath.Join(compileDir, "obj"), compileDir} {
		if bsdBin == "" && isRegularFile(filepath.Join(dir, "bsd")) {
			bsdBin = filepath.Join(dir, "bsd")
		}
		if bsdGDB == "" && isRegularFile(filepath.Join(dir, "bsd.gdb")) {
			bsdGDB = filepath.Join(dir, "bsd.gdb")
		}
	}
	if bsdBin == "" {
		return fmt.Errorf("built kernel 'bsd' not found under %s", compileDir)
	}
	if err := copyFile(bsdBin, filepath.Join(objAbs, "bsd")); err != nil {
		return err
	}
	if bsdGDB != "" {
		if err := copyFile(bsdGDB, filepath.Join(objAbs, "bsd.gdb")); err != nil {
			return err
		}
	}
	fmt.Fprintf(rt.Stdout, "[build-openbsd] kernel artifacts ready in %s\n", objAbs)
	return nil
}

func (t *Platform) buildViaLinuxVM(ctx context.Context, rt *platform.Runtime, o *BuildOpts, srcAbs, cfgAbs, objAbs, arch, kernConf string, paths platform.Paths) error {
	imgPath := o.Image
	if imgPath == "" {
		imgPath = DefaultDevImage(rt.Workspace)
	}
	if !isRegularFile(imgPath) {
		return proc.UsageError("OpenBSD build VM image %q does not exist (pass -image or create one with 'kia create-image openbsd')", imgPath)
	}
	imgAbs, err := realPathAbs(imgPath)
	if err != nil {
		return err
	}

	keyPath := o.Key
	if keyPath == "" {
		keyPath = paths.SSHKey
	}
	if !isRegularFile(keyPath) {
		return proc.UsageError("OpenBSD SSH key %q does not exist", keyPath)
	}
	keyAbs, err := realPathAbs(keyPath)
	if err != nil {
		return err
	}

	remoteSrc, prefixMapFlag := ChooseRemoteSrc(srcAbs)
	overlayPath := filepath.Join(objAbs, ".build-vm.qcow2")
	dirtyPath := filepath.Join(objAbs, ".build-vm.dirty")
	manifestPath := filepath.Join(objAbs, ".sync-manifest.json")
	buildLog := o.LogFile
	if buildLog == "" {
		buildLog = filepath.Join(objAbs, "build-vm.console.log")
	}

	enableKVM := qemu.KVMAvailable("x86_64")
	if o.KVM {
		enableKVM = true
	} else if o.NoKVM {
		enableKVM = false
	}

	sshPort := o.SSHPort
	if sshPort == 0 {
		if rt.DryRun {
			sshPort = 56736
		} else {
			sshPort, err = qemu.FreePort()
			if err != nil {
				return err
			}
		}
	}

	smp := o.Jobs
	if ncpu := runtime.NumCPU(); ncpu > 0 && smp > ncpu {
		smp = ncpu
	}
	if smp < 1 {
		smp = 1
	}

	vmImage := imgAbs
	if !o.Ephemeral {
		vmImage = overlayPath
	}
	vmArgs := BuildHelperVMArgs(vmImage, o.Mem, smp, sshPort, buildLog, enableKVM, o.Ephemeral, true)

	if rt.DryRun {
		if !o.Ephemeral {
			fmt.Fprintf(rt.Stdout, "[dry-run] build cache overlay: %s (base: %s)\n", overlayPath, imgAbs)
		}
		fmt.Fprintf(rt.Stdout, "[dry-run] %s\n", proc.FormatCommand("qemu-system-x86_64", vmArgs))
		fmt.Fprintf(rt.Stdout, "[dry-run] sync %s/sys -> %s/sys (prefix-map=%q)\n", srcAbs, remoteSrc, prefixMapFlag)
		fmt.Fprintf(rt.Stdout, "[dry-run] compile kernconf=%s arch=%s jobs=%d -> %s/{bsd,bsd.gdb}\n",
			kernConf, arch, o.Jobs, objAbs)
		return nil
	}

	if _, err := exec.LookPath("qemu-system-x86_64"); err != nil {
		return proc.UsageError("qemu-system-x86_64 not found in PATH")
	}
	if err := os.MkdirAll(objAbs, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(buildLog), 0o755); err != nil {
		return err
	}

	currentTree, err := scanSysTree(srcAbs, arch, kernConf)
	if err != nil {
		return fmt.Errorf("scan OpenBSD sys tree: %w", err)
	}
	cfgBytes, err := os.ReadFile(cfgAbs)
	if err != nil {
		return err
	}
	cfgSum := sha256.Sum256(cfgBytes)
	cfgSHA := hex.EncodeToString(cfgSum[:])

	baseSt, err := os.Stat(imgAbs)
	if err != nil {
		return err
	}
	baseSig := [3]any{imgAbs, float64(baseSt.Size()), float64(baseSt.ModTime().UnixNano())}

	var prevManifest *syncManifest
	if !o.Ephemeral {
		if o.Clean || isRegularFile(dirtyPath) {
			if isRegularFile(dirtyPath) {
				fmt.Fprintf(rt.Stdout, "[build-openbsd] previous build VM did not shut down cleanly; recreating build cache overlay\n")
			}
			_ = os.Remove(overlayPath)
			_ = os.Remove(dirtyPath)
			_ = os.Remove(manifestPath)
		}
		if isRegularFile(overlayPath) && isRegularFile(manifestPath) {
			if raw, readErr := os.ReadFile(manifestPath); readErr == nil {
				var parsed syncManifest
				if json.Unmarshal(raw, &parsed) == nil &&
					baseSigEqual(parsed.BaseSig, baseSig) &&
					parsed.RemoteSrc == remoteSrc &&
					parsed.TargetArch == arch {
					prevManifest = &parsed
				} else {
					fmt.Fprintf(rt.Stdout, "[build-openbsd] base image or build target changed; recreating build cache overlay\n")
					_ = os.Remove(overlayPath)
					_ = os.Remove(manifestPath)
				}
			}
		} else if isRegularFile(overlayPath) {
			_ = os.Remove(overlayPath)
		}

		if !isRegularFile(overlayPath) {
			if err := image.CreateQCOW2Overlay(ctx, rt.Runner, imgAbs, overlayPath, true); err != nil {
				return err
			}
			prevManifest = nil
		}
		if err := os.WriteFile(dirtyPath, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o644); err != nil {
			return err
		}
	}

	fmt.Fprintf(rt.Stdout, "[build-openbsd] booting build VM %s (ssh port %d, log %s)\n", vmImage, sshPort, buildLog)
	vmProc, err := rt.Runner.Start(ctx, proc.CmdSpec{
		Name: "qemu-system-x86_64",
		Args: vmArgs,
	})
	if err != nil {
		return fmt.Errorf("start OpenBSD build VM: %w", err)
	}
	vmDone := make(chan error, 1)
	go func() {
		vmDone <- vmProc.Err()
		close(vmDone)
	}()

	cleanExit := false
	defer func() {
		if !cleanExit {
			fmt.Fprintf(rt.Stderr, "[build-openbsd] build failed; console output saved at %s\n", buildLog)
		}
		_ = vmProc.Stop(5 * time.Second)
	}()

	client, err := kiassh.WaitReady(ctx, kiassh.Config{
		Host:           "127.0.0.1",
		Port:           sshPort,
		User:           "root",
		KeyPath:        keyAbs,
		ConnectTimeout: 10 * time.Second,
	}, vmDone, 5*time.Minute)
	if err != nil {
		return err
	}
	defer client.Close()

	compileRel := fmt.Sprintf("sys/arch/%s/compile/%s", arch, kernConf)
	confRel := fmt.Sprintf("sys/arch/%s/conf/%s", arch, kernConf)
	needReconfig := true

	if prevManifest == nil {
		fmt.Fprintf(rt.Stdout, "[build-openbsd] uploading full sys/ tree into %s/sys...\n", remoteSrc)
		excludes := []string{
			"--exclude=sys/arch/" + arch + "/compile/" + kernConf,
			"--exclude=*/obj",
			"--exclude=*/CVS",
		}
		remoteUnpack := fmt.Sprintf(
			"rm -rf %s /usr/obj%s && mkdir -p %s && tar -C %s -xf -",
			shellQuoteArg(remoteSrc), shellQuoteArg(remoteSrc), shellQuoteArg(remoteSrc), shellQuoteArg(remoteSrc),
		)
		if err := streamTarUpload(ctx, client, srcAbs, excludes, []string{"sys"}, remoteUnpack, rt); err != nil {
			return fmt.Errorf("upload sys/ tree: %w", err)
		}
	} else {
		var changed, removed []string
		for p, meta := range currentTree {
			if prev, ok := prevManifest.Files[p]; !ok || prev != meta {
				changed = append(changed, p)
			}
		}
		for p := range prevManifest.Files {
			if _, ok := currentTree[p]; !ok {
				removed = append(removed, p)
			}
		}
		sort.Strings(changed)
		sort.Strings(removed)
		fmt.Fprintf(rt.Stdout, "[build-openbsd] incremental sync: %d changed/new file(s), %d removed file(s)\n", len(changed), len(removed))

		if len(removed) > 0 {
			if err := chunkedRemoteRemove(ctx, client, remoteSrc, removed, rt); err != nil {
				return fmt.Errorf("remove deleted files: %w", err)
			}
		}
		if len(changed) > 0 {
			listFile, err := os.CreateTemp("", "kia-openbsd-sync-*.list")
			if err != nil {
				return err
			}
			listPath := listFile.Name()
			for _, p := range changed {
				_, _ = fmt.Fprintln(listFile, p)
			}
			_ = listFile.Close()
			defer os.Remove(listPath)

			remoteUnpack := fmt.Sprintf("mkdir -p %s && tar -C %s -xf -", shellQuoteArg(remoteSrc), shellQuoteArg(remoteSrc))
			if err := streamTarUpload(ctx, client, srcAbs, []string{"-T", listPath}, nil, remoteUnpack, rt); err != nil {
				return fmt.Errorf("upload changed files: %w", err)
			}
		}

		configMetaChanged := false
		for _, p := range append(changed, removed...) {
			if strings.HasPrefix(p, "sys/conf/") || strings.HasPrefix(p, "sys/arch/"+arch+"/conf/") {
				configMetaChanged = true
				break
			}
		}
		needReconfig = prevManifest.ConfigSHA != cfgSHA || prevManifest.KernConf != kernConf || configMetaChanged
	}

	if needReconfig || prevManifest == nil {
		if err := client.RunWithStdin(ctx, "cat > "+shellQuoteArg(remoteSrc+"/"+confRel), bytes.NewReader(cfgBytes), rt.Stdout, rt.Stderr); err != nil {
			return fmt.Errorf("upload kernel config: %w", err)
		}
	}

	coptsArg := ""
	if prefixMapFlag != "" {
		coptsArg = "COPTS=" + shellQuoteArg(prefixMapFlag)
	}
	buildLines := []string{
		"export PATH=/sbin:/usr/sbin:/bin:/usr/bin:$PATH",
		". /root/.profile 2>/dev/null || true",
		"set -eux",
		fmt.Sprintf("cd %s/sys/arch/%s/conf", shellQuoteArg(remoteSrc), shellQuoteArg(arch)),
	}
	if prevManifest == nil {
		buildLines = append(buildLines,
			fmt.Sprintf("rm -rf ../compile/%s", shellQuoteArg(kernConf)),
			fmt.Sprintf("config %s", shellQuoteArg(kernConf)),
			fmt.Sprintf("cd ../compile/%s", shellQuoteArg(kernConf)),
			"make depend",
		)
	} else if needReconfig {
		buildLines = append(buildLines,
			fmt.Sprintf("config %s", shellQuoteArg(kernConf)),
			fmt.Sprintf("cd ../compile/%s", shellQuoteArg(kernConf)),
			"make depend",
		)
	} else {
		buildLines = append(buildLines,
			fmt.Sprintf("cd ../compile/%s", shellQuoteArg(kernConf)),
			fmt.Sprintf("if [ ! -f Makefile ] && [ ! -f obj/Makefile ]; then cd ../../conf && config %s && cd ../compile/%s && make depend; fi",
				shellQuoteArg(kernConf), shellQuoteArg(kernConf)),
		)
	}
	makeCmd := fmt.Sprintf("make -j%d", o.Jobs)
	if coptsArg != "" {
		makeCmd += " " + coptsArg
	}
	buildLines = append(buildLines, makeCmd)

	fmt.Fprintf(rt.Stdout, "[build-openbsd] compiling OpenBSD kernel (%s) with -j%d...\n", kernConf, o.Jobs)
	if err := client.RunWithStdin(ctx, "sh -s", strings.NewReader(strings.Join(buildLines, "\n")+"\n"), rt.Stdout, rt.Stderr); err != nil {
		return fmt.Errorf("remote OpenBSD kernel build failed: %w", err)
	}

	remoteCompile := remoteSrc + "/" + compileRel
	var probeOut bytes.Buffer
	probeCmd := fmt.Sprintf(
		"for d in %s/obj %s; do if [ -f \"$d/bsd\" ]; then echo \"$d\"; exit 0; fi; done; exit 1",
		shellQuoteArg(remoteCompile), shellQuoteArg(remoteCompile),
	)
	if err := client.Run(ctx, probeCmd, &probeOut, rt.Stderr); err != nil {
		return fmt.Errorf("locate built bsd inside VM: %w", err)
	}
	remoteOutDir := strings.TrimSpace(probeOut.String())

	for _, artifact := range []string{"bsd", "bsd.gdb"} {
		tmpDst := filepath.Join(objAbs, "."+artifact+".tmp")
		finalDst := filepath.Join(objAbs, artifact)
		fmt.Fprintf(rt.Stdout, "[build-openbsd] downloading %s/%s -> %s\n", remoteOutDir, artifact, finalDst)
		if err := downloadFileStream(ctx, client, remoteOutDir+"/"+artifact, tmpDst, rt.Stderr); err != nil {
			return fmt.Errorf("download %s: %w", artifact, err)
		}
		ok, elfErr := image.IsELF(tmpDst)
		if elfErr != nil || !ok {
			_ = os.Remove(tmpDst)
			return fmt.Errorf("downloaded %s is not a valid ELF binary", artifact)
		}
		if err := os.Rename(tmpDst, finalDst); err != nil {
			return err
		}
	}

	if !o.Ephemeral {
		fmt.Fprintf(rt.Stdout, "[build-openbsd] powering off build VM cleanly to persist object cache...\n")
		_ = client.Run(ctx, "export PATH=/sbin:/usr/sbin:/bin:/usr/bin:$PATH; sync && /sbin/shutdown -p now", rt.Stdout, rt.Stderr)
		_ = client.Close()

		timer := time.NewTimer(180 * time.Second)
		defer timer.Stop()
		select {
		case <-vmProc.Done():
			cleanExit = true
		case <-timer.C:
			return proc.TimeoutError(fmt.Errorf("OpenBSD build VM did not power off within 180s"))
		case <-ctx.Done():
			return ctx.Err()
		}

		manifestBytes, err := json.Marshal(&syncManifest{
			BaseSig:    baseSig,
			RemoteSrc:  remoteSrc,
			TargetArch: arch,
			KernConf:   kernConf,
			ConfigSHA:  cfgSHA,
			Files:      currentTree,
		})
		if err != nil {
			return err
		}
		if err := os.WriteFile(manifestPath, manifestBytes, 0o644); err != nil {
			return err
		}
		_ = os.Remove(dirtyPath)
	} else {
		cleanExit = true
	}

	fmt.Fprintf(rt.Stdout, "[build-openbsd] kernel artifacts ready: %s and %s\n",
		filepath.Join(objAbs, "bsd"), filepath.Join(objAbs, "bsd.gdb"))
	return nil
}

func scanSysTree(srcRoot, targetArch, kernConf string) (map[string][3]int64, error) {
	sysDir := filepath.Join(srcRoot, "sys")
	compilePrefix := filepath.ToSlash(filepath.Join("sys", "arch", targetArch, "compile")) + "/"
	confDir := filepath.ToSlash(filepath.Join("sys", "arch", targetArch, "conf"))
	entries := map[string][3]int64{}

	err := filepath.WalkDir(sysDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == "obj" || name == ".git" || name == "CVS" {
				return filepath.SkipDir
			}
			rel, err := filepath.Rel(srcRoot, path)
			if err == nil && strings.HasPrefix(filepath.ToSlash(rel)+"/", compilePrefix) {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(srcRoot, path)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if filepath.ToSlash(filepath.Dir(rel)) == confDir && d.Name() == kernConf {
			return nil
		}
		info, err := os.Lstat(path)
		if err != nil {
			return nil
		}
		entries[relSlash] = [3]int64{info.Size(), info.ModTime().UnixNano(), int64(info.Mode())}
		return nil
	})
	return entries, err
}

func baseSigEqual(a, b [3]any) bool {
	return fmt.Sprint(a[0]) == fmt.Sprint(b[0]) &&
		fmt.Sprint(a[1]) == fmt.Sprint(b[1]) &&
		fmt.Sprint(a[2]) == fmt.Sprint(b[2])
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
