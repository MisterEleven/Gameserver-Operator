package worldfiles

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

const fixtureContent = "motd=pilot"

const fixtureFile = "server.properties"

func TestWorldHTTP(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err = os.Symlink(t.TempDir(), filepath.Join(dir, "outside")); err != nil {
		t.Fatal(err)
	}
	token := strings.Repeat("x", 32)
	h, err := s.Handler(token)
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, target, data string, auth bool, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, target, strings.NewReader(data))
		if auth {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: %d, want %d", method, target, w.Code, want)
		}
		return w
	}
	request(http.MethodGet, "/list", "", false, 401)
	request(http.MethodPost, "/write?file="+fixtureFile, fixtureContent, true, 204)
	if w := request(http.MethodGet, "/contents?file="+fixtureFile, "", true, 200); w.Body.String() != fixtureContent {
		t.Fatal("unexpected file data")
	}
	request(http.MethodPost, "/create-directory", `{"name":"config","path":"/"}`, true, 204)
	request(http.MethodGet, "/list?directory=/config", "", true, 200)
	request(http.MethodPost, "/write?file=../different-world.txt", "no", true, 400)
	request(http.MethodPost, "/write?file=outside/different-world.txt", "no", true, 400)
	request(http.MethodGet, "/contents?file=outside", "", true, 400)
	request(http.MethodPost, "/write?file="+fixtureFile, strings.Repeat("a", int(MaxFileBytes)+1), true, 413)
	if w := request(http.MethodGet, "/contents?file="+fixtureFile, "", true, 200); w.Body.String() != fixtureContent {
		t.Fatal("oversize update changed the file")
	}
	request(http.MethodPost, "/delete", `{}`, true, 501)
}

func testSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func TestReadOnlySFTP(t *testing.T) {
	world, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = world.Close() }()
	if err = world.Write(fixtureFile, strings.NewReader(fixtureContent)); err != nil {
		t.Fatal(err)
	}
	host, authorized := testSigner(t), testSigner(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- SFTP{Store: world, Username: "pilot", HostKey: host, AuthorizedKey: authorized.PublicKey()}.Serve(ctx, listener)
	}()
	config := &ssh.ClientConfig{User: "pilot", HostKeyCallback: ssh.FixedHostKey(host.PublicKey()), Auth: []ssh.AuthMethod{ssh.PublicKeys(authorized)}, Timeout: 3 * time.Second}
	wrong := *config
	wrong.Auth = []ssh.AuthMethod{ssh.PublicKeys(testSigner(t))}
	if conn, err := ssh.Dial("tcp", listener.Addr().String(), &wrong); err == nil {
		_ = conn.Close()
		t.Fatal("unconfigured key authenticated")
	}
	conn, err := ssh.Dial("tcp", listener.Addr().String(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	client, err := sftp.NewClient(conn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	files, err := client.ReadDir("/")
	if err != nil || len(files) != 1 || files[0].Name() != fixtureFile {
		t.Fatalf("unexpected listing %v: %v", files, err)
	}
	file, err := client.Open("/" + fixtureFile)
	if err != nil {
		t.Fatal(err)
	}
	content, err := io.ReadAll(file)
	_ = file.Close()
	if err != nil || string(content) != fixtureContent {
		t.Fatalf("unexpected download: %v", err)
	}
	if err = client.Remove("/" + fixtureFile); err == nil {
		t.Fatal("SFTP allowed removal")
	}
	if upload, err := client.Create("/upload.txt"); err == nil {
		_ = upload.Close()
		t.Fatal("SFTP allowed upload")
	}
	cancel()
	if err = <-done; err != nil {
		t.Fatal(err)
	}
}
