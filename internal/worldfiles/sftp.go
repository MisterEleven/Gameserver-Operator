package worldfiles

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

type readonlySFTP struct{ store *Store }

func (h readonlySFTP) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	return h.store.OpenFile(r.Filepath)
}
func (h readonlySFTP) Filewrite(_ *sftp.Request) (io.WriterAt, error) { return nil, fs.ErrPermission }
func (h readonlySFTP) Filecmd(_ *sftp.Request) error                  { return fs.ErrPermission }
func (h readonlySFTP) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	switch r.Method {
	case "List":
		items, err := h.store.List(r.Filepath)
		return fileList(items), err
	case "Stat", "Lstat":
		info, err := h.store.Stat(r.Filepath)
		if err != nil {
			return nil, err
		}
		return fileList{info}, nil
	default:
		return nil, fs.ErrPermission
	}
}

type fileList []os.FileInfo

func (list fileList) ListAt(out []os.FileInfo, offset int64) (int, error) {
	if offset < 0 {
		return 0, fs.ErrInvalid
	}
	if offset >= int64(len(list)) {
		return 0, io.EOF
	}
	n := copy(out, list[offset:])
	if n < len(out) {
		return n, io.EOF
	}
	return n, nil
}

// SFTP serves one world with a configured SSH host key and one authorized
// public key. It allows only the SFTP subsystem, not SSH shell or forwarding.
type SFTP struct {
	Store         *Store
	Username      string
	HostKey       ssh.Signer
	AuthorizedKey ssh.PublicKey
}

// Serve runs a bounded private listener until ctx is canceled.
func (s SFTP) Serve(ctx context.Context, listener net.Listener) error {
	if listener == nil || s.Store == nil || s.Username == "" || s.HostKey == nil || s.AuthorizedKey == nil {
		return errors.New("SFTP requires a world, username and SSH keys")
	}
	defer func() { _ = listener.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	config := &ssh.ServerConfig{MaxAuthTries: 3, PublicKeyCallback: func(md ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if md.User() != s.Username || !sameKey(s.AuthorizedKey, key) {
			return nil, fs.ErrPermission
		}
		return &ssh.Permissions{}, nil
	}}
	config.AddHostKey(s.HostKey)
	slots := make(chan struct{}, 8)
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		select {
		case slots <- struct{}{}:
			go func() { defer func() { <-slots }(); s.serveConnection(ctx, conn, config) }()
		default:
			_ = conn.Close()
		}
	}
}

func sameKey(expected, got ssh.PublicKey) bool {
	return expected.Type() == got.Type() && string(expected.Marshal()) == string(got.Marshal())
}

func (s SFTP) serveConnection(ctx context.Context, raw net.Conn, config *ssh.ServerConfig) {
	defer func() { _ = raw.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stop()
	if raw.SetDeadline(time.Now().Add(5*time.Second)) != nil {
		return
	}
	conn, channels, requests, err := ssh.NewServerConn(raw, config)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	if raw.SetDeadline(time.Now().Add(10*time.Minute)) != nil {
		return
	}
	go ssh.DiscardRequests(requests)
	for pending := range channels {
		if pending.ChannelType() != "session" {
			_ = pending.Reject(ssh.UnknownChannelType, "Only SFTP sessions are enabled")
			continue
		}
		channel, reqs, err := pending.Accept()
		if err != nil {
			return
		}
		s.serveSession(channel, reqs)
		return
	}
}

func (s SFTP) serveSession(channel ssh.Channel, requests <-chan *ssh.Request) {
	defer func() { _ = channel.Close() }()
	for req := range requests {
		var payload struct{ Subsystem string }
		if req.Type != "subsystem" || ssh.Unmarshal(req.Payload, &payload) != nil || payload.Subsystem != "sftp" {
			_ = req.Reply(false, nil)
			continue
		}
		if req.Reply(true, nil) != nil {
			return
		}
		handler := readonlySFTP{store: s.Store}
		server := sftp.NewRequestServer(channel, sftp.Handlers{FileGet: handler, FilePut: handler, FileCmd: handler, FileList: handler})
		defer func() { _ = server.Close() }()
		go ssh.DiscardRequests(requests)
		_ = server.Serve()
		return
	}
}
