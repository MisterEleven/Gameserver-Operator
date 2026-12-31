package pelican

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	api "github.com/timofeddern/gameserver/api/v1alpha1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestReservedSlots(t *testing.T) {
	const (
		egg       = "00000000-1111-2222-3333-444444444444"
		second    = "aabbccdd-1234-1234-1234-abcdefabcdef"
		duplicate = "aabbccdd-1234-1234-1234-112233445566"
		unknown   = "aabbccdd-1234-1234-1234-665544332211"
	)
	panel := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/remote/servers/")
		port := map[string]int{pilotID: 32565, second: 32566, duplicate: 32566, unknown: 32567}[id]
		_, _ = fmt.Fprintf(w, `{"settings":{"uuid":%q,"egg":{"id":%q},"allocations":{"default":{"ip":"10.0.0.3","port":%d},"mappings":{"10.0.0.3":[%d]}}}}`, id, egg, port, port)
	}))
	defer panel.Close()
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).Build()
	opts := PilotOptions{PanelURL: panel.URL, NodeID: "pilotNode", EggUUID: egg, Template: testTemplate, StorageClass: testStorage, AllocationIP: testIP, NodePort: 32565, AdditionalNodePorts: []int32{32566}}
	h, p, err := NewProvisioningGateway(kube, testNamespace, nodeToken, opts)
	if err != nil {
		t.Fatal(err)
	}
	p.http = panel.Client()
	post := func(id string, want int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/servers", strings.NewReader(fmt.Sprintf(`{"uuid":%q,"start_on_completion":true}`, id)))
		r.Header.Set("Authorization", "Bearer "+nodeToken)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s: got %d, want %d: %s", id, w.Code, want, w.Body.String())
		}
	}
	post(pilotID, 202)
	post(second, 202)
	post(duplicate, 409)
	post(unknown, 422)
	post(second, 202)
	_, restarted, err := NewProvisioningGateway(kube, testNamespace, nodeToken, opts)
	if err != nil {
		t.Fatal(err)
	}
	for id, name := range map[string]string{pilotID: provisionName, second: slotName(32566)} {
		item, err := restarted.lookup(t.Context(), id)
		if err != nil || item.Name != name {
			t.Fatalf("could not resolve %s after restart: %v", id, err)
		}
	}
	existing := new(api.GameServer)
	if err := kube.Get(t.Context(), client.ObjectKey{Namespace: testNamespace, Name: slotName(32566)}, existing); err != nil {
		t.Fatal(err)
	}
	if existing.Spec.ExposeOverride[0].NodePort != 32566 {
		t.Fatal("second server has wrong allocation")
	}
}
