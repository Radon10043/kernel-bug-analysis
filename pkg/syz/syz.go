package syz

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"github.com/Radon10043/kia/pkg/image"
	"github.com/Radon10043/kia/pkg/proc"
)

// HostTool identifies a syzkaller host binary under <syzkaller>/bin/.
type HostTool struct {
	Binary     string
	MakeTarget string
}

var (
	ToolSymbolize = HostTool{Binary: "syz-symbolize", MakeTarget: "symbolize"}
	ToolProg2C    = HostTool{Binary: "syz-prog2c", MakeTarget: "prog2c"}
	ToolCrush     = HostTool{Binary: "syz-crush", MakeTarget: "crush"}
)

var ansiCSIRe = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)

// CleanLog strips carriage returns and ANSI CSI escape sequences from raw
// kernel serial or syzkaller log bytes.
func CleanLog(raw []byte) []byte {
	noCR := bytes.ReplaceAll(raw, []byte("\r"), nil)
	return ansiCSIRe.ReplaceAll(noCR, nil)
}

// StripCR removes carriage return bytes.
func StripCR(raw []byte) []byte {
	return bytes.ReplaceAll(raw, []byte("\r"), nil)
}

// EnsureHostTool returns the executable path to <syzDir>/bin/<tool.Binary>,
// lazily building it via `make -C <syzDir> generate <tool.MakeTarget>` when
// missing.
func EnsureHostTool(ctx context.Context, r *proc.Runner, syzDir string, tool HostTool, jobs int) (string, error) {
	if jobs <= 0 {
		jobs = 8
	}
	binPath := filepath.Join(syzDir, "bin", tool.Binary)
	if isExecutable(binPath) {
		return binPath, nil
	}
	if err := checkSyzCheckout(syzDir); err != nil {
		return "", err
	}

	fmt.Fprintf(r.Stderr, "[kia] %s missing; lazily building in %s...\n", tool.Binary, syzDir)
	err := r.Run(ctx, proc.CmdSpec{
		Name: "make",
		Args: []string{"-C", syzDir, "generate", tool.MakeTarget, fmt.Sprintf("-j%d", jobs)},
	})
	if err != nil {
		return "", fmt.Errorf("lazy-build %s: %w", tool.Binary, err)
	}
	if !r.DryRun && !isExecutable(binPath) {
		return "", fmt.Errorf("lazy-build finished but %q is still missing or not executable", binPath)
	}
	return binPath, nil
}

// TargetBuildFunc lazily builds target-side syz-execprog and syz-executor for
// a given OS and syzkaller arch inside syzDir.
type TargetBuildFunc func(ctx context.Context, r *proc.Runner, syzDir, syzArch string, jobs int) error

// EnsureTargetBinaries returns paths to <syzDir>/bin/<os>_<arch>/{syz-execprog,
// syz-executor}, invoking buildFn lazily when either binary is absent.
func EnsureTargetBinaries(
	ctx context.Context,
	r *proc.Runner,
	syzDir, targetOS, syzArch string,
	jobs int,
	buildFn TargetBuildFunc,
) (execprogPath, executorPath string, err error) {
	if jobs <= 0 {
		jobs = 8
	}
	targetDir := filepath.Join(syzDir, "bin", fmt.Sprintf("%s_%s", targetOS, syzArch))
	execprogPath = filepath.Join(targetDir, "syz-execprog")
	executorPath = filepath.Join(targetDir, "syz-executor")

	if isExecutable(execprogPath) && isExecutable(executorPath) {
		return execprogPath, executorPath, nil
	}
	if err := checkSyzCheckout(syzDir); err != nil {
		return "", "", err
	}
	if buildFn == nil {
		return "", "", proc.UsageError("missing %s_%s syzkaller binaries under %q and no lazy-builder is registered", targetOS, syzArch, targetDir)
	}

	fmt.Fprintf(r.Stderr, "[kia] %s_%s syzkaller binaries missing; lazily building in %s...\n", targetOS, syzArch, syzDir)
	if err := buildFn(ctx, r, syzDir, syzArch, jobs); err != nil {
		return "", "", fmt.Errorf("lazy-build %s_%s syzkaller binaries: %w", targetOS, syzArch, err)
	}
	if r.DryRun {
		return execprogPath, executorPath, nil
	}

	for _, p := range []string{execprogPath, executorPath} {
		if !isExecutable(p) {
			return "", "", fmt.Errorf("lazy-build finished but %q is missing or not executable", p)
		}
		ok, elfErr := image.IsELF(p)
		if elfErr != nil || !ok {
			return "", "", fmt.Errorf("built binary %q is not a valid ELF file", p)
		}
	}
	return execprogPath, executorPath, nil
}

// EnsureTargetExecprog returns the path to <syzDir>/bin/<os>_<arch>/syz-execprog
// for HostFuzzer targets (such as Fuchsia) where syz-execprog runs on the host
// and syz-executor is built inside the target OS tree rather than syzkaller.
func EnsureTargetExecprog(
	ctx context.Context,
	r *proc.Runner,
	syzDir, targetOS, syzArch string,
	jobs int,
	buildFn TargetBuildFunc,
) (string, error) {
	if jobs <= 0 {
		jobs = 8
	}
	targetDir := filepath.Join(syzDir, "bin", fmt.Sprintf("%s_%s", targetOS, syzArch))
	execprogPath := filepath.Join(targetDir, "syz-execprog")

	if isExecutable(execprogPath) {
		return execprogPath, nil
	}
	if err := checkSyzCheckout(syzDir); err != nil {
		return "", err
	}
	if buildFn == nil {
		return "", proc.UsageError("missing %s_%s syz-execprog under %q and no lazy-builder is registered", targetOS, syzArch, targetDir)
	}

	fmt.Fprintf(r.Stderr, "[kia] %s_%s syz-execprog missing; lazily building in %s...\n", targetOS, syzArch, syzDir)
	if err := buildFn(ctx, r, syzDir, syzArch, jobs); err != nil {
		return "", fmt.Errorf("lazy-build %s_%s syz-execprog: %w", targetOS, syzArch, err)
	}
	if r.DryRun {
		return execprogPath, nil
	}

	if !isExecutable(execprogPath) {
		return "", fmt.Errorf("lazy-build finished but %q is missing or not executable", execprogPath)
	}
	ok, elfErr := image.IsELF(execprogPath)
	if elfErr != nil || !ok {
		return "", fmt.Errorf("built binary %q is not a valid ELF file", execprogPath)
	}
	return execprogPath, nil
}

func checkSyzCheckout(syzDir string) error {
	mk := filepath.Join(syzDir, "Makefile")
	st, err := os.Stat(mk)
	if err != nil || st.IsDir() {
		return proc.UsageError("syzkaller checkout not found at %q (missing Makefile); clone syzkaller there or pass -syzkaller", syzDir)
	}
	return nil
}

func isExecutable(path string) bool {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return false
	}
	return st.Mode().Perm()&0o111 != 0
}
