package pelican

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	typedcore "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/timofeddern/gameserver/api/v1alpha1"
)

func TestPodLogsOwnerChain(t *testing.T) {
	var requests atomic.Int32
	httpAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/api/v1/namespaces/pilot/pods/game-pod/log" || q.Get("container") != gameContainer || q.Get("tailLines") != "50" || q.Get("limitBytes") != "16384" || q.Has("follow") || !q.Has("timestamps") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests.Add(1)
		_, _ = w.Write([]byte("ready\nstill going\n"))
	}))
	defer httpAPI.Close()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{api.AddToScheme, appsv1.AddToScheme, corev1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	game := &api.GameServer{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: "game-server", UID: "game-id"}}
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: game.Name, UID: "deployment-id", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(game, api.GroupVersion.WithKind("GameServer"))}}}
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: "game-replicaset", UID: "replicaset-id", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(dep, appsv1.SchemeGroupVersion.WithKind("Deployment"))}}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: "game-pod", UID: "pod-id", Labels: map[string]string{"app.kubernetes.io/name": "gameserver", "app.kubernetes.io/instance": game.Name}, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rs, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	pods, err := typedcore.NewForConfig(&rest.Config{Host: httpAPI.URL})
	if err != nil {
		t.Fatal(err)
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dep, rs, pod).Build()
	reader := PodLogs{Client: kube, Pods: pods}
	snapshot, err := reader.Recent(t.Context(), game)
	if err != nil || len(snapshot.Lines) != 2 || snapshot.Lines[0] != "ready" || snapshot.PodUID != "pod-id" || requests.Load() != 1 {
		t.Fatalf("log snapshot = %v, %v", snapshot, err)
	}
	copyGame := game.DeepCopy()
	copyGame.UID = "other-game"
	if _, err = reader.Recent(t.Context(), copyGame); err == nil || requests.Load() != 1 {
		t.Fatal("read logs for mismatched GameServer binding")
	}
	rs.OwnerReferences[0].UID = "other-deployment"
	if err = kube.Update(t.Context(), rs); err != nil {
		t.Fatal(err)
	}
	if _, err = reader.Recent(t.Context(), game); err == nil || requests.Load() != 1 {
		t.Fatal("read logs for mismatched ReplicaSet binding")
	}
}

func TestRollingLogDelta(t *testing.T) {
	first := LogSnapshot{PodUID: "old", Lines: []string{"1 first", "2 repeated"}}
	rolling := LogSnapshot{PodUID: "old", Lines: []string{"2 repeated", "3 repeated"}}
	if got := logDelta(first, rolling); !slices.Equal(got, []string{"3 repeated"}) {
		t.Fatalf("rolling delta: %v", got)
	}
	if got := logDelta(rolling, rolling); len(got) != 0 {
		t.Fatalf("replayed an unchanged snapshot: %v", got)
	}
	restarted := rolling
	restarted.PodUID = "new"
	if got := logDelta(rolling, restarted); !slices.Equal(got, restarted.Lines) {
		t.Fatalf("new pod output was suppressed: %v", got)
	}
}
