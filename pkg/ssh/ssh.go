package ssh

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/sync/errgroup"
)

// Config holds connection parameters for a VM SSH target.
type Config struct {
	Host              string
	Port              int
	User              string
	KeyPath           string
	ConnectTimeout    time.Duration
	KeepAliveInterval time.Duration
	KeepAliveCountMax int
}

func (c Config) normalized() Config {
	if c.Host == "" {
		c.Host = "127.0.0.1"
	}
	if c.User == "" {
		c.User = "root"
	}
	if c.ConnectTimeout <= 0 {
		c.ConnectTimeout = 10 * time.Second
	}
	if c.KeepAliveInterval <= 0 {
		c.KeepAliveInterval = 5 * time.Second
	}
	if c.KeepAliveCountMax <= 0 {
		c.KeepAliveCountMax = 3
	}
	return c
}

func (c Config) addr() string {
	return net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
}

// Client wraps a pure-Go golang.org/x/crypto/ssh connection with keepalive,
// context cancellation, and exec-stream file/tar transfers (compatible with
// both OpenSSH and Dropbear without relying on sftp-server or scp -O).
type Client struct {
	cfg      Config
	conn     *gossh.Client
	stopKA   context.CancelFunc
	kaClosed chan struct{}
}

// Dial connects to the target VM over SSH using key authentication.
func Dial(ctx context.Context, cfg Config) (*Client, error) {
	cfg = cfg.normalized()
	signer, err := loadPrivateKey(cfg.KeyPath)
	if err != nil {
		return nil, err
	}

	sshCfg := &gossh.ClientConfig{
		User:            cfg.User,
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(signer)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         cfg.ConnectTimeout,
	}

	dialer := net.Dialer{Timeout: cfg.ConnectTimeout}
	rawConn, err := dialer.DialContext(ctx, "tcp", cfg.addr())
	if err != nil {
		return nil, fmt.Errorf("ssh dial %s: %w", cfg.addr(), err)
	}

	// Ensure handshake respects ctx cancellation and ConnectTimeout.
	if deadline, ok := ctx.Deadline(); ok {
		_ = rawConn.SetDeadline(deadline)
	} else {
		_ = rawConn.SetDeadline(time.Now().Add(cfg.ConnectTimeout))
	}

	c, chans, reqs, err := gossh.NewClientConn(rawConn, cfg.addr(), sshCfg)
	if err != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("ssh handshake %s: %w", cfg.addr(), err)
	}
	_ = rawConn.SetDeadline(time.Time{})

	client := gossh.NewClient(c, chans, reqs)
	kaCtx, stopKA := context.WithCancel(context.Background())
	cl := &Client{
		cfg:      cfg,
		conn:     client,
		stopKA:   stopKA,
		kaClosed: make(chan struct{}),
	}
	go cl.keepAliveLoop(kaCtx)
	return cl, nil
}

func (c *Client) keepAliveLoop(ctx context.Context) {
	defer close(c.kaClosed)
	ticker := time.NewTicker(c.cfg.KeepAliveInterval)
	defer ticker.Stop()

	missed := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, _, err := c.conn.SendRequest("keepalive@openssh.com", true, nil)
			if err != nil {
				missed++
				if missed >= c.cfg.KeepAliveCountMax {
					_ = c.conn.Close()
					return
				}
			} else {
				missed = 0
			}
		}
	}
}

// Close terminates the keepalive goroutine and underlying SSH connection.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	if c.stopKA != nil {
		c.stopKA()
	}
	var err error
	if c.conn != nil {
		err = c.conn.Close()
	}
	if c.kaClosed != nil {
		<-c.kaClosed
	}
	return err
}

// WaitReady polls SSH connectivity until a remote `true` succeeds, the timeout
// expires, ctx is cancelled, or vmDone signals that QEMU exited prematurely.
func WaitReady(ctx context.Context, cfg Config, vmDone <-chan error, timeout time.Duration) (*Client, error) {
	cfg = cfg.normalized()
	waitCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	for {
		select {
		case err, ok := <-vmDone:
			if !ok || err == nil {
				return nil, fmt.Errorf("VM exited before SSH became ready on %s", cfg.addr())
			}
			return nil, fmt.Errorf("VM exited before SSH became ready on %s: %w", cfg.addr(), err)
		case <-waitCtx.Done():
			return nil, fmt.Errorf("timed out waiting for SSH on %s: %w", cfg.addr(), waitCtx.Err())
		default:
		}

		attemptCtx, attemptCancel := context.WithTimeout(waitCtx, cfg.ConnectTimeout)
		cl, err := Dial(attemptCtx, cfg)
		if err == nil {
			if runErr := cl.Run(attemptCtx, "true", io.Discard, io.Discard); runErr == nil {
				attemptCancel()
				return cl, nil
			}
			_ = cl.Close()
		}
		attemptCancel()

		timer := time.NewTimer(2 * time.Second)
		select {
		case err, ok := <-vmDone:
			timer.Stop()
			if !ok || err == nil {
				return nil, fmt.Errorf("VM exited while waiting for SSH on %s", cfg.addr())
			}
			return nil, fmt.Errorf("VM exited while waiting for SSH on %s: %w", cfg.addr(), err)
		case <-waitCtx.Done():
			timer.Stop()
			return nil, fmt.Errorf("timed out waiting for SSH on %s: %w", cfg.addr(), waitCtx.Err())
		case <-timer.C:
		}
	}
}

// Run executes cmd on the remote host, streaming stdout and stderr.
func (c *Client) Run(ctx context.Context, cmd string, stdout, stderr io.Writer) error {
	return c.RunWithStdin(ctx, cmd, nil, stdout, stderr)
}

// RunWithStdin executes cmd on the remote host with optional stdin streaming.
func (c *Client) RunWithStdin(ctx context.Context, cmd string, stdin io.Reader, stdout, stderr io.Writer) error {
	sess, err := c.conn.NewSession()
	if err != nil {
		return fmt.Errorf("new ssh session: %w", err)
	}
	defer sess.Close()

	sess.Stdin = stdin
	if stdout == nil {
		stdout = os.Stdout
	}
	if stderr == nil {
		stderr = os.Stderr
	}
	sess.Stdout = stdout
	sess.Stderr = stderr

	done := make(chan error, 1)
	go func() {
		done <- sess.Run(cmd)
	}()

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		_ = sess.Signal(gossh.SIGKILL)
		_ = sess.Close()
		<-done
		return ctx.Err()
	}
}

// UploadFile streams localPath into remotePath using `cat > <remotePath>` over
// an SSH exec channel, avoiding scp/sftp compatibility issues across OpenSSH
// and Dropbear. If mode != 0, sets remote file permissions via chmod.
func (c *Client) UploadFile(ctx context.Context, localPath, remotePath string, mode os.FileMode) error {
	f, err := os.Open(localPath)
	if err != nil {
		return fmt.Errorf("open local file %q: %w", localPath, err)
	}
	defer f.Close()

	cmd := fmt.Sprintf("cat > %s", shellQuote(remotePath))
	if mode != 0 {
		cmd = fmt.Sprintf("cat > %s && chmod %04o %s", shellQuote(remotePath), mode.Perm(), shellQuote(remotePath))
	}
	var errBuf strings.Builder
	if err := c.RunWithStdin(ctx, cmd, f, io.Discard, &errBuf); err != nil {
		msg := strings.TrimSpace(errBuf.String())
		if msg != "" {
			return fmt.Errorf("upload %q -> %q: %w (%s)", localPath, remotePath, err, msg)
		}
		return fmt.Errorf("upload %q -> %q: %w", localPath, remotePath, err)
	}
	return nil
}

// DownloadFile streams remotePath into localPath via `cat <remotePath>`.
func (c *Client) DownloadFile(ctx context.Context, remotePath, localPath string) error {
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		return fmt.Errorf("create local dir: %w", err)
	}
	tmpPath := localPath + ".tmp"
	out, err := os.Create(tmpPath)
	if err != nil {
		return fmt.Errorf("create local file %q: %w", tmpPath, err)
	}

	var errBuf strings.Builder
	runErr := c.Run(ctx, fmt.Sprintf("cat %s", shellQuote(remotePath)), out, &errBuf)
	closeErr := out.Close()
	if runErr != nil {
		_ = os.Remove(tmpPath)
		msg := strings.TrimSpace(errBuf.String())
		if msg != "" {
			return fmt.Errorf("download %q -> %q: %w (%s)", remotePath, localPath, runErr, msg)
		}
		return fmt.Errorf("download %q -> %q: %w", remotePath, localPath, runErr)
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		return closeErr
	}
	return os.Rename(tmpPath, localPath)
}

// UploadTarDir archives localDir as USTAR tar and extracts it into remoteDir
// over an SSH exec stream (compatible with Linux and BSD tar).
func (c *Client) UploadTarDir(ctx context.Context, localDir, remoteDir string) error {
	pr, pw := io.Pipe()
	g, gctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		defer pw.Close()
		return writeUSTARTar(gctx, localDir, pw)
	})
	g.Go(func() error {
		remoteCmd := fmt.Sprintf("mkdir -p %s && tar -C %s -xf -", shellQuote(remoteDir), shellQuote(remoteDir))
		var errBuf strings.Builder
		err := c.RunWithStdin(gctx, remoteCmd, pr, io.Discard, &errBuf)
		_ = pr.Close()
		if err != nil {
			msg := strings.TrimSpace(errBuf.String())
			if msg != "" {
				return fmt.Errorf("remote tar extract into %q: %w (%s)", remoteDir, err, msg)
			}
			return fmt.Errorf("remote tar extract into %q: %w", remoteDir, err)
		}
		return nil
	})
	return g.Wait()
}

func writeUSTARTar(ctx context.Context, srcDir string, w io.Writer) error {
	tw := tar.NewWriter(w)
	err := filepath.Walk(srcDir, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil || rel == "." {
			return err
		}
		var link string
		if info.Mode()&os.ModeSymlink != 0 {
			link, err = os.Readlink(path)
			if err != nil {
				return err
			}
		}
		hdr, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		hdr.Format = tar.FormatUSTAR
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(tw, f)
			closeErr := f.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
		}
		return nil
	})
	closeErr := tw.Close()
	if err != nil {
		return err
	}
	return closeErr
}

func loadPrivateKey(path string) (gossh.Signer, error) {
	if path == "" {
		return nil, errors.New("SSH private key path is empty")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read SSH key %q: %w", path, err)
	}
	signer, err := gossh.ParsePrivateKey(raw)
	if err != nil {
		return nil, fmt.Errorf("parse SSH key %q: %w", path, err)
	}
	return signer, nil
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
