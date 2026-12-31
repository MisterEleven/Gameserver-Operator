package pelican

import (
	"bytes"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/timofeddern/gameserver/api/v1alpha1"
	"github.com/timofeddern/gameserver/internal/worldfiles"
)

func TestSignedBrowserTransfer(t *testing.T) {
	const origin = "https://panel.example.test"
	const audience = "https://node.example.test:443"
	const worldToken = "world-test-token-01234567890123456789"
	const uid = "transfer-world"
	const content = "browser upload marker"
	store, err := worldfiles.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	handler, err := store.Handler(worldToken)
	if err != nil {
		t.Fatal(err)
	}
	service := httptest.NewTLSServer(handler)
	defer service.Close()
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	gserver := &api.GameServer{ObjectMeta: metav1.ObjectMeta{Name: provisionName, Namespace: testNamespace, UID: uid, Annotations: map[string]string{panelUUID: pilotID, panelNode: testFileNode}}, Spec: api.GameServerSpec{TemplateRef: api.TemplateRef{Name: testTemplate}}}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(gserver).Build()
	p := &Provisioner{kube: kube, namespace: testNamespace, nodeID: testFileNode, token: nodeToken, opts: PilotOptions{Template: testTemplate}, slotNames: []string{provisionName}}
	relay, err := newFileRelay(map[string]FileTarget{pilotID: {URL: service.URL, Token: worldToken, ServerUID: uid}})
	if err != nil {
		t.Fatal(err)
	}
	relay.client = service.Client()
	tx := &fileTransfers{gateway: &gateway{provision: p, client: kube, namespace: testNamespace}, relay: relay, origin: origin, audience: audience}
	h := tx.routes()
	now := time.Now()
	token := func(scope, name, id string) string {
		t.Helper()
		claims := transferClaims{RegisteredClaims: jwt.RegisteredClaims{Issuer: origin, Audience: jwt.ClaimStrings{audience}, IssuedAt: jwt.NewNumericDate(now), NotBefore: jwt.NewNumericDate(now.Add(-time.Minute)), ExpiresAt: jwt.NewNumericDate(now.Add(15 * time.Minute))}, Server: pilotID, User: pilotID, Path: name, Scope: scope, Unique: id}
		raw, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(nodeToken))
		if err != nil {
			t.Fatal(err)
		}
		return url.QueryEscape(raw)
	}
	upload := func(token string, originHeader string, want int) {
		t.Helper()
		buf := new(bytes.Buffer)
		writer := multipart.NewWriter(buf)
		f, err := writer.CreateFormFile("files", "marker.txt")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
		if err = writer.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/upload/file?token="+token, buf)
		req.Header.Set("Origin", originHeader)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("upload %d want %d: %s", w.Code, want, w.Body.String())
		}
	}
	download := func(method, token string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "/download/file?token="+token, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("download %d want %d: %s", w.Code, want, w.Body.String())
		}
		return w
	}
	up := token("file-upload", "", "upload-test-1234567890")
	down := token("file-download", "/marker.txt", "download-test-1234567890")
	upload(down, origin, 403)
	upload(up, "https://other.example.test", 403)
	upload(up, origin, 204)
	upload(up, origin, 409)
	download(http.MethodHead, down, 200)
	w := download(http.MethodGet, down, 200)
	if w.Body.String() != content || w.Header().Get("Content-Type") != "application/octet-stream" || w.Header().Get("Content-Disposition") != `attachment; filename="marker.txt"` {
		t.Fatal("download bytes or disposition incorrect")
	}
	download(http.MethodGet, down, 409)
}

func TestDownloadDispositionPreservesFilename(t *testing.T) {
	for _, file := range []string{"/server.properties", "/folder/world backup.tar.gz", "/folder/Über 100%.zip", "/folder/100%' ready.json", "/folder/.env"} {
		t.Run(file, func(t *testing.T) {
			header, err := downloadDisposition(file)
			if err != nil {
				t.Fatal(err)
			}
			media, params, err := mime.ParseMediaType(header)
			if err != nil || media != "attachment" || params["filename"] != path.Base(file) {
				t.Fatalf("filename changed: %q (%v)", header, err)
			}
		})
	}
}
