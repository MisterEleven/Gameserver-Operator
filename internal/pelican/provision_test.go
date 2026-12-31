package pelican

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	api "github.com/timofeddern/gameserver/api/v1alpha1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestProvisioning(t *testing.T) {
	const egg = "00000000-1111-2222-3333-444444444444"
	var callbacks atomic.Int32
	panel := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer pilotNode."+nodeToken {
			w.WriteHeader(403)
			return
		}
		if r.URL.Path == "/api/remote/servers/"+pilotID+"/install" && r.Method == http.MethodPost {
			if callbacks.Add(1) == 1 {
				w.WriteHeader(503)
				return
			}
			w.WriteHeader(204)
			return
		}
		if r.URL.Path != "/api/remote/servers/"+pilotID || r.Method != http.MethodGet {
			w.WriteHeader(404)
			return
		}
		_, _ = fmt.Fprintf(w, `{"settings":{"uuid":%q,"egg":{"id":%q},"allocations":{"default":{"ip":"10.0.0.3","port":32565},"mappings":{"10.0.0.3":[32565]}},"container":{"image":"ignored"}}}`, pilotID, egg)
	}))
	defer panel.Close()
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&api.GameServer{}).Build()
	h, p, err := NewProvisioningGateway(kube, "pilot", nodeToken, PilotOptions{PanelURL: panel.URL, NodeID: "pilotNode", EggUUID: egg, Template: "minecraft-java", StorageClass: "test-storage", AllocationIP: "10.0.0.3", NodePort: 32565})
	if err != nil {
		t.Fatal(err)
	}
	original := p.http
	tlsClient := *panel.Client()
	tlsClient.CheckRedirect = original.CheckRedirect
	p.http = &tlsClient
	post := func(body string, want int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/servers", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+nodeToken)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want || w.Header().Get("User-Agent") != "Pelican Wings/v1.0.0 (id:pilotNode)" {
			t.Fatalf("create returned %d: %s", w.Code, w.Body.String())
		}
	}
	post(fmt.Sprintf(`{"uuid":%q,"start_on_completion":false}`, pilotID), 422)
	post(fmt.Sprintf(`{"uuid":%q,"start_on_completion":true}`, pilotID), 202)
	post(fmt.Sprintf(`{"uuid":%q,"start_on_completion":true}`, pilotID), 202)
	post(`{"uuid":"aabbccdd-1234-1234-1234-abcdefabcdef","start_on_completion":true}`, 409)
	obj := new(api.GameServer)
	key := client.ObjectKey{Namespace: "pilot", Name: provisionName}
	if err = kube.Get(t.Context(), key, obj); err != nil {
		t.Fatal(err)
	}
	if obj.Spec.TemplateRef.Name != "minecraft-java" || obj.Spec.Config["version"] != "1.21.1" || obj.Annotations[panelUUID] != pilotID {
		t.Fatalf("wrong pilot resource: %+v", obj.Spec)
	}
	if err = p.report(t.Context()); err != nil || callbacks.Load() != 0 {
		t.Fatalf("callback before ready: %v", err)
	}
	obj.Status.Phase = api.PhaseReady
	obj.Status.ObservedGeneration = obj.Generation
	if err = kube.Status().Update(t.Context(), obj); err != nil {
		t.Fatal(err)
	}
	if err = p.report(t.Context()); err == nil {
		t.Fatal("expected failed callback")
	}
	if err = p.report(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = p.report(t.Context()); err != nil || callbacks.Load() != 2 {
		t.Fatalf("unexpected callback retry: %v, %d", err, callbacks.Load())
	}
}
