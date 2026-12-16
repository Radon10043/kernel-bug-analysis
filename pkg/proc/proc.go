package proc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	ExitOK      = 0
	ExitFailure = 1
	ExitUsage   = 2
	ExitTimeout = 124
)

// ExitError wraps an error with an explicit process exit status.
type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("exit status %d", e.Code)
	}
	return e.Err.Error()
}

func (e *ExitError) Unwrap() error { return e.Err }

// UsageError creates an error mapped to exit code 2 (invalid flags or missing prerequisites).
func UsageError(format string, args ...any) error {
	return &ExitError{Code: ExitUsage, Err: fmt.Errorf(format, args...)}
}

// TimeoutError creates an error mapped to exit code 124.
func TimeoutError(err error) error {
	if err == nil {
		err = context.DeadlineExceeded
	}
	return &ExitError{Code: ExitTimeout, Err: err}
}

// ExitCode extracts the process exit status for an error.
func ExitCode(err error) int {
	if err == nil {
		return ExitOK
	}
	var ee *ExitError
	if errors.As(err, &ee) {
		return ee.Code
	}
	var execErr *exec.ExitError
	if errors.As(err, &execErr) {
		if code := execErr.ExitCode(); code > 0 {
			return code
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ExitTimeout
	}
	return ExitFailure
}

// Runner executes external commands with process-group isolation, bounded
// cancellation, optional log teeing, and dry-run / verbose tracing.
type Runner struct {
	DryRun  bool
	Verbose bool
	Stdout  io.Writer
	Stderr  io.Writer
}

// NewRunner creates a Runner writing to os.Stdout and os.Stderr by default.
func NewRunner(dryRun, verbose bool) *Runner {
	return &Runner{
		DryRun:  dryRun,
		Verbose: verbose,
		Stdout:  os.Stdout,
		Stderr:  os.Stderr,
	}
}

func (r *Runner) stdout() io.Writer {
	if r != nil && r.Stdout != nil {
		return r.Stdout
	}
	return os.Stdout
}

func (r *Runner) stderr() io.Writer {
	if r != nil && r.Stderr != nil {
		return r.Stderr
	}
	return os.Stderr
}

// CmdSpec describes a single external process invocation.
type CmdSpec struct {
	Name        string
	Args        []string
	Dir         string
	Env         []string // extra KEY=VALUE pairs layered on top of os.Environ()
	Stdin       io.Reader
	Stdout      io.Writer // nil defaults to runner Stdout
	Stderr      io.Writer // nil defaults to runner Stderr
	LogFile     string    // optional path receiving a copy of stdout + stderr
	AppendLog   bool
	Timeout     time.Duration
	GracePeriod time.Duration // defaults to 5s before SIGKILL
}

// Process represents a running background process group started by Runner.Start.
type Process struct {
	cmd         *exec.Cmd
	pgid        int
	grace       time.Duration
	logFile     *os.File
	done        chan struct{}
	waitErr     error
	stopOnce    sync.Once
	cancelWatch context.CancelFunc
}

// Done returns a channel closed once the root process has exited.
func (p *Process) Done() <-chan struct{} {
	return p.done
}

// Err blocks until the process exits and returns its wait error.
func (p *Process) Err() error {
	<-p.done
	return p.waitErr
}

// PID returns the root child process ID.
func (p *Process) PID() int {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

// Stop sends SIGTERM to the entire process group, waits up to grace, and
// escalates to SIGKILL if needed so no child processes (such as QEMU) leak.
func (p *Process) Stop(grace time.Duration) error {
	if p == nil {
		return nil
	}
	if grace <= 0 {
		grace = p.grace
	}
	if grace <= 0 {
		grace = 5 * time.Second
	}
	p.stopOnce.Do(func() {
		if p.cancelWatch != nil {
			p.cancelWatch()
		}
		terminateGroup(p.pgid, p.done, grace)
	})
	return p.Err()
}

// Run executes spec synchronously with process-group cleanup on context
// cancellation or Timeout expiry.
func (r *Runner) Run(ctx context.Context, spec CmdSpec) error {
	if r != nil && r.DryRun {
		r.printCommand("[dry-run]", spec)
		return nil
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if spec.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, spec.Timeout)
		defer cancel()
	}

	p, err := r.Start(runCtx, spec)
	if err != nil {
		return err
	}
	err = p.Err()
	if spec.Timeout > 0 && errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		p.ensureGroupDead()
		return TimeoutError(fmt.Errorf("command timed out after %s: %s", spec.Timeout, spec.Name))
	}
	if ctx.Err() != nil {
		p.ensureGroupDead()
	}
	return err
}

func (p *Process) ensureGroupDead() {
	if p == nil || p.pgid <= 0 {
		return
	}
	p.stopOnce.Do(func() {
		if p.cancelWatch != nil {
			p.cancelWatch()
		}
		terminateGroup(p.pgid, p.done, p.grace)
	})
}

// Output runs a command and captures its stdout as bytes (stderr still goes to
// spec.Stderr or runner Stderr). In DryRun mode, prints the command and returns
// empty output.
func (r *Runner) Output(ctx context.Context, spec CmdSpec) ([]byte, error) {
	if r != nil && r.DryRun {
		r.printCommand("[dry-run]", spec)
		return nil, nil
	}
	var buf bytes.Buffer
	spec.Stdout = &buf
	err := r.Run(ctx, spec)
	return buf.Bytes(), err
}

// Start spawns spec asynchronously inside its own process group.
func (r *Runner) Start(ctx context.Context, spec CmdSpec) (*Process, error) {
	if r != nil && r.Verbose {
		r.printCommand("[exec]", spec)
	}

	var logFile *os.File
	if spec.LogFile != "" {
		if err := os.MkdirAll(filepath.Dir(spec.LogFile), 0o755); err != nil {
			return nil, fmt.Errorf("create log dir for %q: %w", spec.LogFile, err)
		}
		flags := os.O_CREATE | os.O_WRONLY
		if spec.AppendLog {
			flags |= os.O_APPEND
		} else {
			flags |= os.O_TRUNC
		}
		f, err := os.OpenFile(spec.LogFile, flags, 0o644)
		if err != nil {
			return nil, fmt.Errorf("open log file %q: %w", spec.LogFile, err)
		}
		logFile = f
	}

	outW := spec.Stdout
	if outW == nil {
		outW = r.stdout()
	}
	errW := spec.Stderr
	if errW == nil {
		errW = r.stderr()
	}
	if logFile != nil {
		sw := &syncWriter{w: logFile}
		if sameComparableWriter(outW, errW) {
			shared := &syncWriter{w: io.MultiWriter(outW, sw)}
			outW = shared
			errW = shared
		} else {
			outW = io.MultiWriter(outW, sw)
			errW = io.MultiWriter(errW, sw)
		}
	}

	cmd := exec.Command(spec.Name, spec.Args...)
	cmd.Dir = spec.Dir
	if len(spec.Env) > 0 {
		cmd.Env = append(os.Environ(), spec.Env...)
	}
	cmd.Stdin = spec.Stdin
	cmd.Stdout = outW
	cmd.Stderr = errW
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		if logFile != nil {
			_ = logFile.Close()
		}
		return nil, err
	}

	grace := spec.GracePeriod
	if grace <= 0 {
		grace = 5 * time.Second
	}

	pgid := cmd.Process.Pid
	watchCtx, cancelWatch := context.WithCancel(ctx)
	done := make(chan struct{})

	p := &Process{
		cmd:         cmd,
		pgid:        pgid,
		grace:       grace,
		logFile:     logFile,
		done:        done,
		cancelWatch: cancelWatch,
	}

	go func() {
		p.waitErr = cmd.Wait()
		cancelWatch()
		if logFile != nil {
			_ = logFile.Close()
		}
		close(done)
	}()

	go func() {
		<-watchCtx.Done()
		if ctx.Err() != nil {
			p.ensureGroupDead()
		}
	}()

	return p, nil
}

func terminateGroup(pgid int, done <-chan struct{}, grace time.Duration) {
	if pgid <= 0 {
		return
	}
	_ = unix.Kill(-pgid, unix.SIGTERM)
	deadline := time.Now().Add(grace)

	// Wait for the root child process to exit first.
	timer := time.NewTimer(grace)
	select {
	case <-done:
		timer.Stop()
	case <-timer.C:
		_ = unix.Kill(-pgid, unix.SIGKILL)
		<-done
	}

	// Ensure no live (non-zombie) process remains in the process group (e.g. a
	// child that survived after its parent shell exited on SIGTERM). Checking
	// /proc avoids waiting the full grace period in containers where PID 1 does
	// not reap orphaned zombies.
	for unix.Kill(-pgid, 0) == nil && groupHasLiveProcess(pgid) {
		if time.Now().After(deadline) {
			_ = unix.Kill(-pgid, unix.SIGKILL)
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// groupHasLiveProcess reports whether any non-zombie process belongs to pgid.
// If /proc is unavailable, it conservatively assumes the process group is live.
func groupHasLiveProcess(pgid int) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return true
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if len(name) == 0 || name[0] < '0' || name[0] > '9' {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", name, "stat"))
		if err != nil {
			continue
		}
		state, pgrp, ok := parseProcStat(string(data))
		if ok && pgrp == pgid && state != 'Z' && state != 'X' {
			return true
		}
	}
	return false
}

// parseProcStat parses the state and process group ID from /proc/<pid>/stat.
// Format: "<pid> (<comm>) <state> <ppid> <pgrp> ..."; comm may contain spaces or ')'.
func parseProcStat(stat string) (state byte, pgrp int, ok bool) {
	rparen := strings.LastIndexByte(stat, ')')
	if rparen < 0 || rparen+2 >= len(stat) {
		return 0, 0, false
	}
	fields := strings.Fields(stat[rparen+2:])
	if len(fields) < 3 || len(fields[0]) == 0 {
		return 0, 0, false
	}
	state = fields[0][0]
	var parsed int
	if _, err := fmt.Sscanf(fields[2], "%d", &parsed); err != nil {
		return 0, 0, false
	}
	return state, parsed, true
}

func (r *Runner) printCommand(prefix string, spec CmdSpec) {
	var b strings.Builder
	b.WriteString(prefix)
	if spec.Dir != "" {
		fmt.Fprintf(&b, " (cd %s)", shellQuote(spec.Dir))
	}
	for _, kv := range spec.Env {
		b.WriteByte(' ')
		b.WriteString(kv)
	}
	b.WriteByte(' ')
	b.WriteString(FormatCommand(spec.Name, spec.Args))
	if spec.LogFile != "" {
		op := ">"
		if spec.AppendLog {
			op = ">>"
		}
		fmt.Fprintf(&b, " %s %s", op, shellQuote(spec.LogFile))
	}
	b.WriteByte('\n')
	w := r.stderr()
	if r != nil && r.DryRun {
		w = r.stdout()
	}
	_, _ = io.WriteString(w, b.String())
}

// FormatCommand renders a command and arguments in copy-pasteable shell form.
func FormatCommand(name string, args []string) string {
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, shellQuote(name))
	for _, a := range args {
		parts = append(parts, shellQuote(a))
	}
	return strings.Join(parts, " ")
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			strings.ContainsRune("._/-:=@,+", r)) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func sameComparableWriter(a, b io.Writer) bool {
	if a == nil || b == nil {
		return a == b
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb || !ta.Comparable() {
		return false
	}
	return a == b
}
