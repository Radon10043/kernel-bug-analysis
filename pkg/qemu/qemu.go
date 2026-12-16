package qemu

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Radon10043/kia/pkg/proc"
	"github.com/Radon10043/kia/pkg/workspace"
)

var ansiCSIRe = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)

// FreePort allocates an unused ephemeral TCP port on 127.0.0.1.
func FreePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("allocate free TCP port: %w", err)
	}
	defer ln.Close()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return 0, fmt.Errorf("unexpected listener address type %T", ln.Addr())
	}
	return addr.Port, nil
}

// KVMAvailable reports whether /dev/kvm is readable/writable and qemuArch
// matches the running host architecture.
func KVMAvailable(qemuArch string) bool {
	if qemuArch != "" && qemuArch != workspace.HostQEMUArch() {
		return false
	}
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

// Spec describes a complete QEMU invocation.
type Spec struct {
	Binary    string
	Args      []string
	LogFile   string
	AppendLog bool
	Timeout   time.Duration
}

// CmdSpec converts a QEMU Spec into a proc.CmdSpec.
func (s *Spec) CmdSpec() proc.CmdSpec {
	return proc.CmdSpec{
		Name:      s.Binary,
		Args:      s.Args,
		LogFile:   s.LogFile,
		AppendLog: s.AppendLog,
		Timeout:   s.Timeout,
	}
}

// ConsoleSession drives an interactive serial console (such as QEMU started
// with -nographic -serial stdio) with background draining, ANSI stripping,
// regex Expect, rate-limited UART writes, and split-sentinel RunShell.
type ConsoleSession struct {
	stdin      io.Writer
	logW       io.Writer
	chunkBytes int
	chunkDelay time.Duration

	mu     sync.Mutex
	cond   *sync.Cond
	buf    string
	closed bool
	readCh chan struct{}
}

// NewConsoleSession starts a background reader draining stdout so QEMU never
// blocks on a full serial pipe.
func NewConsoleSession(stdin io.Writer, stdout io.Reader, logW io.Writer) *ConsoleSession {
	cs := &ConsoleSession{
		stdin:      stdin,
		logW:       logW,
		chunkBytes: 32,
		chunkDelay: 20 * time.Millisecond,
		readCh:     make(chan struct{}),
	}
	cs.cond = sync.NewCond(&cs.mu)
	go cs.reader(stdout)
	return cs
}

func (c *ConsoleSession) reader(r io.Reader) {
	defer close(c.readCh)
	tmp := make([]byte, 4096)
	for {
		n, err := r.Read(tmp)
		if n > 0 {
			chunk := tmp[:n]
			if c.logW != nil {
				_, _ = c.logW.Write(chunk)
			}
			c.mu.Lock()
			c.buf = ansiCSIRe.ReplaceAllString(c.buf+string(chunk), "")
			c.cond.Broadcast()
			c.mu.Unlock()
		}
		if err != nil {
			c.mu.Lock()
			c.closed = true
			c.cond.Broadcast()
			c.mu.Unlock()
			return
		}
	}
}

// Expect waits until pattern matches the accumulated serial buffer, consumes
// up through the end of the match, and returns the matched text.
func (c *ConsoleSession) Expect(ctx context.Context, pattern string, timeout time.Duration) (string, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", fmt.Errorf("invalid expect pattern %q: %w", pattern, err)
	}

	waitCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	stopWake := make(chan struct{})
	go func() {
		select {
		case <-waitCtx.Done():
			c.mu.Lock()
			c.cond.Broadcast()
			c.mu.Unlock()
		case <-stopWake:
		}
	}()
	defer close(stopWake)

	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		if loc := re.FindStringIndex(c.buf); loc != nil {
			matched := c.buf[loc[0]:loc[1]]
			c.buf = c.buf[loc[1]:]
			return matched, nil
		}
		if c.closed {
			return "", fmt.Errorf("serial console closed while expecting %q", pattern)
		}
		if err := waitCtx.Err(); err != nil {
			return "", fmt.Errorf("timed out expecting %q: %w", pattern, err)
		}
		c.cond.Wait()
	}
}

// Send writes data to the serial console in small throttled chunks so emulated
// UARTs without hardware flow control do not drop characters.
func (c *ConsoleSession) Send(ctx context.Context, data string) error {
	raw := []byte(data)
	step := c.chunkBytes
	if step <= 0 {
		step = len(raw)
	}
	for i := 0; i < len(raw); i += step {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := i + step
		if end > len(raw) {
			end = len(raw)
		}
		if _, err := c.stdin.Write(raw[i:end]); err != nil {
			return err
		}
		if end < len(raw) && c.chunkDelay > 0 {
			timer := time.NewTimer(c.chunkDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	return nil
}

// SendLine writes line followed by a newline.
func (c *ConsoleSession) SendLine(ctx context.Context, line string) error {
	return c.Send(ctx, line+"\n")
}

// RunShell executes a shell command on an already logged-in serial shell and
// waits for a split sentinel (`echo "__KIA_""RC=$?"`) so command echo cannot
// prematurely satisfy the match.
func (c *ConsoleSession) RunShell(ctx context.Context, cmd string, timeout time.Duration) error {
	wrapped := fmt.Sprintf("%s; echo \"__KIA_\"\"RC=$?\"", strings.TrimRight(cmd, "\r\n"))
	if err := c.SendLine(ctx, wrapped); err != nil {
		return err
	}
	matched, err := c.Expect(ctx, `__KIA_RC=(\d+)`, timeout)
	if err != nil {
		return fmt.Errorf("serial shell command failed (%s): %w", cmd, err)
	}
	if matched != "__KIA_RC=0" {
		return fmt.Errorf("serial shell command exited non-zero (%s): %s", matched, cmd)
	}
	return nil
}
