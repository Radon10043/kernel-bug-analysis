package qemu

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestFreePort(t *testing.T) {
	p, err := FreePort()
	require.NoError(t, err)
	require.Greater(t, p, 0)
	require.LessOrEqual(t, p, 65535)
}

func TestConsoleSessionExpectAndRunShell(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	defer inR.Close()
	defer inW.Close()
	defer outR.Close()
	defer outW.Close()

	var logBuf bytes.Buffer
	cs := NewConsoleSession(inW, outR, &logBuf)
	cs.chunkDelay = time.Millisecond

	// Simulate an interactive serial shell echoing commands and answering with ANSI escapes.
	go func() {
		_, _ = io.WriteString(outW, "\x1b[32mboot>\x1b[0m ready\n")
		buf := make([]byte, 1024)
		var acc strings.Builder
		for {
			n, err := inR.Read(buf)
			if n > 0 {
				acc.Write(buf[:n])
				if strings.Contains(acc.String(), "\n") {
					line := acc.String()
					acc.Reset()
					// Echo raw command line (contains split sentinel, must NOT match).
					_, _ = io.WriteString(outW, line)
					if strings.Contains(line, "ok-cmd") {
						_, _ = io.WriteString(outW, "__KIA_RC=0\n")
					} else {
						_, _ = io.WriteString(outW, "__KIA_RC=7\n")
					}
				}
			}
			if err != nil {
				return
			}
		}
	}()

	ctx := context.Background()
	m, err := cs.Expect(ctx, `boot> ready`, 2*time.Second)
	require.NoError(t, err)
	require.Equal(t, "boot> ready", m)

	require.NoError(t, cs.RunShell(ctx, "ok-cmd", 2*time.Second))
	err = cs.RunShell(ctx, "fail-cmd", 2*time.Second)
	require.Error(t, err)
	require.Contains(t, err.Error(), "__KIA_RC=7")
	require.Contains(t, logBuf.String(), "boot>")
}

func TestConsoleSessionTimeout(t *testing.T) {
	outR, outW := io.Pipe()
	defer outR.Close()
	defer outW.Close()

	cs := NewConsoleSession(io.Discard, outR, nil)
	_, err := cs.Expect(context.Background(), `never-appears`, 100*time.Millisecond)
	require.Error(t, err)
	require.Contains(t, err.Error(), "timed out")
}
