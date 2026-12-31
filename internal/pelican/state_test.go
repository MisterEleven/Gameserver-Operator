package pelican

import (
	"testing"
	"time"

	api "github.com/timofeddern/gameserver/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPanelUptimeUsesObservedReadiness(t *testing.T) {
	server := &api.GameServer{ObjectMeta: metav1.ObjectMeta{Generation: 4}, Status: api.GameServerStatus{Phase: api.PhaseReady, ObservedGeneration: 4}}
	server.Status.Conditions = []metav1.Condition{{Type: api.ConditionReady, Status: metav1.ConditionTrue, ObservedGeneration: 4, LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Minute))}}
	got := state(pilotID, server)
	if got.State != stateRunning || got.Utilization == nil || got.Utilization.Uptime < 60000 {
		t.Fatalf("expected running with observed uptime: %+v", got)
	}
	server.Status.Conditions[0].ObservedGeneration--
	if got := state(pilotID, server); got.Utilization != nil {
		t.Fatalf("stale ready condition reported uptime: %+v", got)
	}
	server.Spec.Suspend = true
	if got := state(pilotID, server); got.State != "stopping" || got.Utilization != nil {
		t.Fatalf("suspended server reported uptime: %+v", got)
	}
}
