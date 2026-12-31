// pelican-world-files serves one already-mounted game world. No Kubernetes credentials are needed.
package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/timofeddern/gameserver/internal/worldfiles"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	store, err := worldfiles.Open(os.Getenv("PELICAN_WORLD_ROOT"))
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	result := make(chan error, 2)
	var web *http.Server
	var sshListener net.Listener
	if addr := os.Getenv("PELICAN_FILE_HTTP_ADDR"); addr != "" {
		web, err = newHTTP(store, addr)
		if err != nil {
			return err
		}
	}
	var transfer worldfiles.SFTP
	if addr := os.Getenv("PELICAN_FILE_SFTP_ADDR"); addr != "" {
		transfer, err = newSFTP(store)
		if err != nil {
			return err
		}
		sshListener, err = net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		defer func() { _ = sshListener.Close() }()
	}
	if web == nil && sshListener == nil {
		return errors.New("no file service listener configured")
	}
	if web != nil {
		go func() {
			result <- web.ListenAndServeTLS(os.Getenv("PELICAN_FILE_TLS_CERT"), os.Getenv("PELICAN_FILE_TLS_KEY"))
		}()
	}
	if sshListener != nil {
		go func() { result <- transfer.Serve(ctx, sshListener) }()
	}
	select {
	case err = <-result:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
	}
	if web != nil {
		shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return web.Shutdown(shutdown)
	}
	return nil
}

func newHTTP(store *worldfiles.Store, addr string) (*http.Server, error) {
	if os.Getenv("PELICAN_FILE_TLS_CERT") == "" || os.Getenv("PELICAN_FILE_TLS_KEY") == "" {
		return nil, errors.New("file HTTP requires a TLS certificate and key")
	}
	token, err := os.ReadFile(os.Getenv("PELICAN_FILE_TOKEN_FILE"))
	if err != nil {
		return nil, err
	}
	handler, err := store.Handler(string(token))
	if err != nil {
		return nil, err
	}
	return &http.Server{
		Addr: addr, Handler: handler, ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout: 15 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: 30 * time.Second,
	}, nil
}

func newSFTP(store *worldfiles.Store) (worldfiles.SFTP, error) {
	host, err := os.ReadFile(os.Getenv("PELICAN_FILE_SSH_HOST_KEY"))
	if err != nil {
		return worldfiles.SFTP{}, err
	}
	signer, err := ssh.ParsePrivateKey(host)
	if err != nil {
		return worldfiles.SFTP{}, err
	}
	authorized, err := os.ReadFile(os.Getenv("PELICAN_FILE_SFTP_AUTHORIZED_KEY"))
	if err != nil {
		return worldfiles.SFTP{}, err
	}
	key, _, options, rest, err := ssh.ParseAuthorizedKey(authorized)
	if err != nil || len(options) != 0 || len(rest) != 0 || os.Getenv("PELICAN_FILE_SFTP_USER") == "" {
		return worldfiles.SFTP{}, errors.New("SFTP requires a username and exactly one plain authorized key")
	}
	return worldfiles.SFTP{
		Store: store, Username: os.Getenv("PELICAN_FILE_SFTP_USER"), HostKey: signer, AuthorizedKey: key,
	}, nil
}
