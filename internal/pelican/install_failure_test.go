package pelican

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/timofeddern/gameserver/api/v1alpha1"
)

func TestInstallTimeoutRetainsSlot(t *testing.T) {
	var callbacks atomic.Int32
	panel := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Successful *bool
			Reinstall  bool
		}
		if r.Method != http.MethodPost || r.URL.Path != "/api/remote/servers/"+pilotID+"/install" || json.NewDecoder(r.Body).Decode(&body) != nil || body.Successful == nil || *body.Successful || body.Reinstall {
			w.WriteHeader(400)
			return
		}
		if callbacks.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(204)
	}))
	defer panel.Close()
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	server := &api.GameServer{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: provisionName, CreationTimestamp: metav1.NewTime(time.Now().Add(-installDeadline - time.Minute)), Annotations: map[string]string{panelUUID: pilotID, panelNode: "timeoutNode"}}, Spec: api.GameServerSpec{TemplateRef: api.TemplateRef{Name: testTemplate}}}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(server).Build()
	_, p, err := NewProvisioningGateway(kube, testNamespace, nodeToken, PilotOptions{PanelURL: panel.URL, NodeID: "timeoutNode", EggUUID: pilotID, Template: testTemplate, StorageClass: testStorage, AllocationIP: testIP, NodePort: 32565})
	if err != nil {
		t.Fatal(err)
	}
	p.http = panel.Client()
	if err = p.report(t.Context()); err == nil {
		t.Fatal("expected the first callback to fail")
	}
	get := func() *api.GameServer {
		t.Helper()
		live := new(api.GameServer)
		if err := kube.Get(t.Context(), client.ObjectKeyFromObject(server), live); err != nil {
			t.Fatal(err)
		}
		return live
	}
	if got := get(); !got.Spec.Suspend || got.Annotations[installFailed] != annotationTrue || got.Annotations[installReported] == annotationTrue {
		t.Fatal("failure was not retained for retry")
	}
	g := gateway{client: kube, namespace: testNamespace, provision: p}
	if err = g.requestPower(t.Context(), pilotID, actionStart); err != errPowerUnsupported {
		t.Fatalf("failed slot accepted start: %v", err)
	}
	if err = p.report(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = p.report(t.Context()); err != nil || callbacks.Load() != 2 || get().Annotations[installReported] != annotationTrue {
		t.Fatalf("incorrect callback convergence: %v", err)
	}
}
