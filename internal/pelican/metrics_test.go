package pelican

import (
	"testing"
	"time"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"
	metricsapi "k8s.io/metrics/pkg/apis/metrics/v1beta1"
	mfake "k8s.io/metrics/pkg/client/clientset/versioned/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/timofeddern/gameserver/api/v1alpha1"
)

func TestPodMetrics(t *testing.T) {
	now := time.Now()
	start := metav1.NewTime(now.Add(-time.Minute))
	stamp := metav1.NewTime(now.Add(-time.Second))
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{api.AddToScheme, apps.AddToScheme, core.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	server := &api.GameServer{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: "metrics-game", UID: "game", Generation: 1}, Status: api.GameServerStatus{Phase: api.PhaseReady, ObservedGeneration: 1}}
	dep := &apps.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: server.Namespace, Name: server.Name, UID: "metrics-deployment", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(server, api.GroupVersion.WithKind("GameServer"))}}}
	rs := &apps.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Namespace: server.Namespace, Name: "game-rs", UID: "metrics-rs", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(dep, apps.SchemeGroupVersion.WithKind("Deployment"))}}}
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: server.Namespace, Name: "metrics-pod", UID: "metrics-pod-id", Labels: map[string]string{gameAppLabel: gameAppName, gameInstanceLabel: server.Name}, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rs, apps.SchemeGroupVersion.WithKind("ReplicaSet"))}}, Status: core.PodStatus{Phase: core.PodRunning, StartTime: &start}}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dep, rs, pod).Build()
	sample := &metricsapi.PodMetrics{ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace, Name: pod.Name}, Timestamp: stamp, Window: metav1.Duration{Duration: time.Second}, Containers: []metricsapi.ContainerMetrics{{Name: "sidecar", Usage: core.ResourceList{core.ResourceCPU: resource.MustParse("2")}}, {Name: gameContainer, Usage: core.ResourceList{core.ResourceCPU: resource.MustParse("125m"), core.ResourceMemory: resource.MustParse("32Mi")}}}}
	reader := func(sample *metricsapi.PodMetrics) PodMetrics {
		client := mfake.NewSimpleClientset()
		client.PrependReactor("get", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
			get, ok := action.(clienttesting.GetAction)
			if !ok || get.GetName() != sample.Name || get.GetNamespace() != sample.Namespace {
				return false, nil, nil
			}
			return true, sample, nil
		})
		return PodMetrics{Client: kube, Metrics: client.MetricsV1beta1()}
	}
	got, err := reader(sample).Sample(t.Context(), server)
	if err != nil || got.CPU != 12.5 || got.Memory != 32*1024*1024 || got.State != stateRunning {
		t.Fatalf("unexpected game sample: %+v %v", got, err)
	}
	if got.newerThan(got) || !got.newerThan(GameMetrics{}) {
		t.Fatal("invalid sample deduplication")
	}
	stale := sample.DeepCopy()
	stale.Timestamp = metav1.NewTime(now.Add(-2 * time.Minute))
	if _, err = reader(stale).Sample(t.Context(), server); err == nil {
		t.Fatal("stale sample accepted")
	}
	wrong := sample.DeepCopy()
	wrong.UID = "old-pod"
	if _, err = reader(wrong).Sample(t.Context(), server); err == nil {
		t.Fatal("wrong pod sample accepted")
	}
	missing := sample.DeepCopy()
	missing.Containers = missing.Containers[:1]
	if _, err = reader(missing).Sample(t.Context(), server); err == nil {
		t.Fatal("sidecar metrics used as game metrics")
	}
}
