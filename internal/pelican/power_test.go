package pelican

import (
	"testing"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/timofeddern/gameserver/api/v1alpha1"
)

func TestRestartWaitsForOwnedPodExit(t *testing.T) {
	ctx := t.Context()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{api.AddToScheme, apps.AddToScheme, core.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	const node = "testNode"
	server := &api.GameServer{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: provisionName, UID: "restart-game", Generation: 2, Annotations: map[string]string{panelUUID: pilotID, panelNode: node}}, Spec: api.GameServerSpec{TemplateRef: api.TemplateRef{Name: testTemplate}}, Status: api.GameServerStatus{Phase: api.PhaseStopped, ObservedGeneration: 2}}
	zero := int32(0)
	dep := &apps.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: server.Namespace, Name: server.Name, UID: "restart-deployment", Generation: 2, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(server, api.GroupVersion.WithKind("GameServer"))}}, Spec: apps.DeploymentSpec{Replicas: &zero}, Status: apps.DeploymentStatus{ObservedGeneration: 2}}
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: server.Namespace, Name: "old-game-pod", Labels: map[string]string{gameAppLabel: gameAppName, gameInstanceLabel: server.Name}}}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(server, dep, pod).Build()
	p := &Provisioner{kube: kube, namespace: server.Namespace, nodeID: node, opts: PilotOptions{Template: testTemplate, ObservedPower: true}, slotNames: []string{provisionName}}
	g := gateway{client: kube, namespace: server.Namespace, provision: p}
	requireState := func(wantSuspend bool, wantPending bool) {
		t.Helper()
		s := new(api.GameServer)
		if err := kube.Get(ctx, client.ObjectKeyFromObject(server), s); err != nil {
			t.Fatal(err)
		}
		if s.Spec.Suspend != wantSuspend || (s.Annotations[pendingRestart] == annotationTrue) != wantPending {
			t.Fatalf("unexpected restart state: suspend=%v pending=%q", s.Spec.Suspend, s.Annotations[pendingRestart])
		}
	}
	if err := g.requestPower(ctx, pilotID, actionRestart); err != nil {
		t.Fatal(err)
	}
	requireState(true, true)
	if err := p.advanceRestarts(ctx); err != nil {
		t.Fatal(err)
	}
	requireState(true, true)
	if err := g.requestPower(ctx, pilotID, actionStart); err != errPowerTransition {
		t.Fatal(err)
	}
	requireState(true, true)
	if err := kube.Delete(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if err := p.advanceRestarts(ctx); err != nil {
		t.Fatal(err)
	}
	requireState(false, false)
	if err := g.requestPower(ctx, pilotID, actionRestart); err != nil {
		t.Fatal(err)
	}
	if err := g.requestPower(ctx, pilotID, actionStop); err != nil {
		t.Fatal(err)
	}
	if err := p.advanceRestarts(ctx); err != nil {
		t.Fatal(err)
	}
	requireState(true, false)
	live, err := g.lookup(ctx, pilotID)
	if err != nil || g.observedState(ctx, pilotID, live).State != stateOffline {
		t.Fatalf("offline state not observed: %v", err)
	}
}
