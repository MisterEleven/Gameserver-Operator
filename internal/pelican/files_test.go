package pelican

import (
	"net/http"
	"net/http/httptest"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/timofeddern/gameserver/api/v1alpha1"
)

const testFileNode = "fileNode"

func TestFileRelayUsesOnlyBoundWorld(t *testing.T) {
	const worldUID = "test-world"
	const worldToken = "world-test-token-01234567890123456789"
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/list" || r.URL.Query().Get("directory") != "/" || r.Header.Get("Authorization") != "Bearer "+worldToken {
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer upstream.Close()
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	server := &api.GameServer{ObjectMeta: metav1.ObjectMeta{Name: provisionName, Namespace: testNamespace, UID: worldUID, Annotations: map[string]string{panelUUID: pilotID, panelNode: testFileNode}}, Spec: api.GameServerSpec{TemplateRef: api.TemplateRef{Name: testTemplate}}}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(server).Build()
	p := &Provisioner{kube: kube, namespace: testNamespace, nodeID: testFileNode, opts: PilotOptions{Template: testTemplate}, slotNames: []string{provisionName}}
	g := gateway{client: kube, namespace: testNamespace, provision: p}
	relay, err := newFileRelay(map[string]FileTarget{pilotID: {URL: upstream.URL, Token: worldToken, ServerUID: worldUID}, "00000000-1111-2222-3333-444444444444": {URL: upstream.URL, Token: worldToken, ServerUID: worldUID}})
	if err != nil {
		t.Fatal(err)
	}
	relay.client = upstream.Client()
	h := g.fileHandler(relay, "/list")
	for _, tc := range []struct {
		id   string
		want int
	}{{pilotID, 200}, {"00000000-1111-2222-3333-444444444444", 404}, {"unconfigured", 501}} {
		r := httptest.NewRequest(http.MethodGet, "/ignored?directory=%2F", nil)
		r.SetPathValue("id", tc.id)
		r.Header.Set("Authorization", "Bearer "+nodeToken)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Fatalf("relay %s: got %d want %d", tc.id, w.Code, tc.want)
		}
	}
}
