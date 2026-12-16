package ssh

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/pem"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

func startTestSSHServer(t *testing.T) (port int, keyPath string) {
	t.Helper()

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	sshPub, err := gossh.NewPublicKey(pub)
	require.NoError(t, err)

	privBlock, err := gossh.MarshalPrivateKey(priv, "")
	require.NoError(t, err)
	keyPath = filepath.Join(t.TempDir(), "id_ed25519")
	require.NoError(t, os.WriteFile(keyPath, pem.EncodeToMemory(privBlock), 0o600))

	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	hostSigner, err := gossh.NewSignerFromKey(hostPriv)
	require.NoError(t, err)

	serverCfg := &gossh.ServerConfig{
		PublicKeyCallback: func(_ gossh.ConnMetadata, key gossh.PublicKey) (*gossh.Permissions, error) {
			if bytes.Equal(key.Marshal(), sshPub.Marshal()) {
				return &gossh.Permissions{}, nil
			}
			return nil, io.EOF
		},
	}
	serverCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			raw, err := ln.Accept()
			if err != nil {
				return
			}
			go handleTestConn(raw, serverCfg)
		}
	}()

	return ln.Addr().(*net.TCPAddr).Port, keyPath
}

func handleTestConn(raw net.Conn, cfg *gossh.ServerConfig) {
	defer raw.Close()
	_, chans, reqs, err := gossh.NewServerConn(raw, cfg)
	if err != nil {
		return
	}
	go func() {
		for req := range reqs {
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
		}
	}()
	for newChan := range chans {
		if newChan.ChannelType() != "session" {
			_ = newChan.Reject(gossh.UnknownChannelType, "unsupported")
			continue
		}
		ch, requests, err := newChan.Accept()
		if err != nil {
			continue
		}
		go func(ch gossh.Channel, reqs <-chan *gossh.Request) {
			defer ch.Close()
			for req := range reqs {
				if req.Type != "exec" {
					if req.WantReply {
						_ = req.Reply(false, nil)
					}
					continue
				}
				if len(req.Payload) < 4 {
					_ = req.Reply(false, nil)
					return
				}
				cmdLen := binary.BigEndian.Uint32(req.Payload[:4])
				cmdStr := string(req.Payload[4 : 4+cmdLen])
				_ = req.Reply(true, nil)

				cmd := exec.Command("sh", "-c", cmdStr)
				cmd.Stdin = ch
				cmd.Stdout = ch
				cmd.Stderr = ch.Stderr()
				runErr := cmd.Run()
				exitStatus := uint32(0)
				if runErr != nil {
					if ee, ok := runErr.(*exec.ExitError); ok {
						exitStatus = uint32(ee.ExitCode())
					} else {
						exitStatus = 1
					}
				}
				var statusBuf [4]byte
				binary.BigEndian.PutUint32(statusBuf[:], exitStatus)
				_, _ = ch.SendRequest("exit-status", false, statusBuf[:])
				return
			}
		}(ch, requests)
	}
}

func TestSSHWaitReadyRunUploadDownload(t *testing.T) {
	port, keyPath := startTestSSHServer(t)
	tmp := t.TempDir()

	cfg := Config{
		Host:              "127.0.0.1",
		Port:              port,
		User:              "root",
		KeyPath:           keyPath,
		ConnectTimeout:    2 * time.Second,
		KeepAliveInterval: 500 * time.Millisecond,
	}

	ctx := context.Background()
	cl, err := WaitReady(ctx, cfg, nil, 5*time.Second)
	require.NoError(t, err)
	defer cl.Close()

	var out bytes.Buffer
	require.NoError(t, cl.Run(ctx, "echo hello-ssh", &out, io.Discard))
	require.Equal(t, "hello-ssh\n", out.String())

	src := filepath.Join(tmp, "upload.txt")
	dst := filepath.Join(tmp, "remote.txt")
	back := filepath.Join(tmp, "download.txt")
	require.NoError(t, os.WriteFile(src, []byte("payload-12345\n"), 0o644))

	require.NoError(t, cl.UploadFile(ctx, src, dst, 0o755))
	info, err := os.Stat(dst)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o755), info.Mode().Perm())

	require.NoError(t, cl.DownloadFile(ctx, dst, back))
	got, err := os.ReadFile(back)
	require.NoError(t, err)
	require.Equal(t, "payload-12345\n", string(got))
}

func TestSSHWaitReadyDetectsEarlyVMExit(t *testing.T) {
	vmDone := make(chan error, 1)
	vmDone <- io.ErrUnexpectedEOF

	_, err := WaitReady(context.Background(), Config{
		Host:    "127.0.0.1",
		Port:    1,
		KeyPath: "/nonexistent",
	}, vmDone, 5*time.Second)
	require.Error(t, err)
	require.Contains(t, err.Error(), "VM exited")
}
