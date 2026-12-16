package proc

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestRunnerLogTeeAndAppend(t *testing.T) {
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "sub", "out.log")
	var out bytes.Buffer
	r := &Runner{Stdout: &out, Stderr: &out}

	err := r.Run(context.Background(), CmdSpec{
		Name:    "sh",
		Args:    []string{"-c", "echo hello-stdout; echo hello-stderr >&2"},
		LogFile: logPath,
	})
	require.NoError(t, err)
	data, err := os.ReadFile(logPath)
	require.NoError(t, err)
	require.Contains(t, string(data), "hello-stdout")
	require.Contains(t, string(data), "hello-stderr")

	err = r.Run(context.Background(), CmdSpec{
		Name:      "sh",
		Args:      []string{"-c", "echo second-line"},
		LogFile:   logPath,
		AppendLog: true,
	})
	require.NoError(t, err)
	data, err = os.ReadFile(logPath)
	require.NoError(t, err)
	require.Contains(t, string(data), "hello-stdout")
	require.Contains(t, string(data), "second-line")
}

func TestRunnerTimeoutKillsGrandchildProcessGroup(t *testing.T) {
	tmp := t.TempDir()
	pidFile := filepath.Join(tmp, "grandchild.pid")
	var out bytes.Buffer
	r := &Runner{Stdout: &out, Stderr: &out}

	err := r.Run(context.Background(), CmdSpec{
		Name:        "sh",
		Args:        []string{"-c", "sleep 30 & echo $! > " + pidFile + "; wait"},
		Timeout:     300 * time.Millisecond,
		GracePeriod: 200 * time.Millisecond,
	})
	require.Error(t, err)
	require.Equal(t, ExitTimeout, ExitCode(err))

	rawPID, readErr := os.ReadFile(pidFile)
	require.NoError(t, readErr)
	pid, convErr := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	require.NoError(t, convErr)

	// Verify the grandchild sleep process is no longer live (either reaped or
	// exited as a zombie when container PID 1 does not reap orphans).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !isProcessLive(pid) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("grandchild process %d survived process-group cleanup", pid)
}

func isProcessLive(pid int) bool {
	if err := unix.Kill(pid, 0); err != nil {
		return false
	}
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return false
	}
	state, _, ok := parseProcStat(string(data))
	if !ok {
		return true
	}
	return state != 'Z' && state != 'X'
}

func TestRunnerDryRun(t *testing.T) {
	var out bytes.Buffer
	r := &Runner{DryRun: true, Stdout: &out, Stderr: &out}
	err := r.Run(context.Background(), CmdSpec{
		Name:    "false",
		Args:    []string{"--flag", "hello world"},
		Dir:     "/tmp",
		LogFile: "/tmp/test.log",
	})
	require.NoError(t, err)
	require.Contains(t, out.String(), "[dry-run]")
	require.Contains(t, out.String(), "false --flag 'hello world'")
	require.Contains(t, out.String(), "> /tmp/test.log")
}
