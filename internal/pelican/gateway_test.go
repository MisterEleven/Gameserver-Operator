package pelican

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/timofeddern/gameserver/api/v1alpha1"
)

const (
	testNamespace = "pilot"
	testTemplate  = "minecraft-java"
	pilotID       = "aabbccdd-1234-1234-1234-aabbccddeeff"
	nodeToken     = "test-token-only-0123456789-0123456789"
)

func TestGateway(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	server := &api.GameServer{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: "demo", UID: "pilot-uid", Generation: 2}}
	server.Status.Phase = api.PhaseReady
	server.Status.ObservedGeneration = 1
	other := server.DeepCopy()
	other.Namespace = "unrelated"
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(server, other).Build()
	h, err := NewGateway(kube, testNamespace, nodeToken, map[string]Binding{pilotID: {Name: server.Name, UID: server.UID}})
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, token, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s = %d, want %d (%s)", method, path, w.Code, want, w.Body.String())
		}
		return w
	}
	path := "/api/servers/" + pilotID
	request(http.MethodGet, "/healthz", "", "", 204)
	request(http.MethodGet, "/api/system", "", "", 401)
	request(http.MethodGet, "/api/system", "wrong", "", 403)
	request(http.MethodGet, "/api/system", nodeToken, "", 200)
	request(http.MethodPost, "/api/servers", nodeToken, `{}`, 501)
	if w := request(http.MethodGet, path, nodeToken, "", 200); !strings.Contains(w.Body.String(), `"state":"starting"`) {
		t.Fatalf("stale readiness reported: %s", w.Body.String())
	}
	request(http.MethodPost, path+"/power", nodeToken, `{"action":"stop"}{}`, 400)
	request(http.MethodPost, path+"/power", nodeToken, `{"action":"kill"}`, 501)
	request(http.MethodDelete, path, nodeToken, "", 501)
	request(http.MethodPost, path+"/power", nodeToken, `{"action":"stop"}`, 202)
	request(http.MethodPost, path+"/power", nodeToken, `{"action":"stop"}`, 202)
	live := &api.GameServer{}
	if err := kube.Get(t.Context(), client.ObjectKeyFromObject(server), live); err != nil || !live.Spec.Suspend {
		t.Fatalf("bound server was not suspended: %v", err)
	}
	if err := kube.Get(t.Context(), client.ObjectKeyFromObject(other), live); err != nil || live.Spec.Suspend {
		t.Fatalf("unrelated server changed: %v", err)
	}
	request(http.MethodPost, path+"/power", nodeToken, `{"action":"start"}`, 202)

	if err := kube.Delete(t.Context(), server); err != nil {
		t.Fatal(err)
	}
	replacement := server.DeepCopy()
	replacement.UID = types.UID("replacement")
	replacement.ResourceVersion = ""
	if err := kube.Create(t.Context(), replacement); err != nil {
		t.Fatal(err)
	}
	request(http.MethodPost, path+"/power", nodeToken, `{"action":"stop"}`, 404)
	if w := request(http.MethodGet, "/api/servers", nodeToken, "", 200); strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("replacement appeared in list: %s", w.Body.String())
	}
}
