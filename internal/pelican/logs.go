package pelican

import (
	"context"
	"errors"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	typedcore "k8s.io/client-go/kubernetes/typed/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/timofeddern/gameserver/api/v1alpha1"
)

const gameContainer = "game"
const gameAppLabel = "app.kubernetes.io/name"
const gameAppName = "gameserver"
const gameInstanceLabel = "app.kubernetes.io/instance"

// LogReader returns a bounded snapshot of a verified game container's logs.
type LogReader interface {
	Recent(context.Context, *api.GameServer) (LogSnapshot, error)
}

// LogSnapshot identifies the pod that produced a bounded snapshot.
type LogSnapshot struct {
	PodUID string
	Lines  []string
}

// PodLogs checks the complete GameServer -> Deployment -> ReplicaSet -> Pod ownership chain.
type PodLogs struct {
	Client client.Client
	Pods   typedcore.CoreV1Interface
}

// logDelta compares rolling snapshots. A changed pod starts a new sequence.
// Timestamped lines distinguish repeated messages in a rolling window.
func logDelta(previous, next LogSnapshot) []string {
	if previous.PodUID != next.PodUID {
		return next.Lines
	}
	for n := min(len(previous.Lines), len(next.Lines)); n > 0; n-- {
		if slices.Equal(previous.Lines[len(previous.Lines)-n:], next.Lines[:n]) {
			return next.Lines[n:]
		}
	}
	return next.Lines
}

func controlledBy(obj metav1.Object, parent metav1.Object, kind string) bool {
	ref := metav1.GetControllerOf(obj)
	return ref != nil && parent.GetUID() != "" && ref.UID == parent.GetUID() && ref.Name == parent.GetName() && ref.Kind == kind
}

func ownedGamePod(ctx context.Context, kube client.Client, server *api.GameServer) (*corev1.Pod, error) {
	if kube == nil || server.UID == "" || server.Spec.Suspend || !server.DeletionTimestamp.IsZero() {
		return nil, errors.New("game logs unavailable")
	}
	dep := new(appsv1.Deployment)
	if err := kube.Get(ctx, client.ObjectKeyFromObject(server), dep); err != nil {
		return nil, err
	}
	if !controlledBy(dep, server, "GameServer") || !dep.DeletionTimestamp.IsZero() {
		return nil, errors.New("game deployment binding is invalid")
	}
	pods := new(corev1.PodList)
	if err := kube.List(ctx, pods, client.InNamespace(server.Namespace), client.MatchingLabels{gameAppLabel: gameAppName, gameInstanceLabel: server.Name}, client.Limit(10)); err != nil {
		return nil, err
	}
	if pods.Continue != "" {
		return nil, errors.New("too many candidate game pods")
	}
	var selected *corev1.Pod
	for i := range pods.Items {
		pod := &pods.Items[i]
		ref := metav1.GetControllerOf(pod)
		if pod.UID == "" || pod.Status.Phase != corev1.PodRunning || !pod.DeletionTimestamp.IsZero() || ref == nil || ref.Kind != "ReplicaSet" {
			continue
		}
		rs := new(appsv1.ReplicaSet)
		if err := kube.Get(ctx, client.ObjectKey{Namespace: server.Namespace, Name: ref.Name}, rs); err != nil {
			return nil, err
		}
		if !controlledBy(pod, rs, "ReplicaSet") || !controlledBy(rs, dep, "Deployment") {
			continue
		}
		if selected != nil {
			return nil, errors.New("game pods are transitioning")
		}
		selected = pod
	}
	if selected == nil {
		return nil, errors.New("owned running game pod not found")
	}
	return selected, nil
}

func (l PodLogs) Recent(ctx context.Context, server *api.GameServer) (LogSnapshot, error) {
	if l.Pods == nil {
		return LogSnapshot{}, errors.New("game log client unavailable")
	}
	selected, err := ownedGamePod(ctx, l.Client, server)
	if err != nil {
		return LogSnapshot{}, err
	}
	lines, limit := int64(50), int64(16*1024)
	data, err := l.Pods.Pods(server.Namespace).GetLogs(selected.Name, &corev1.PodLogOptions{Container: gameContainer, TailLines: &lines, LimitBytes: &limit, Timestamps: true}).DoRaw(ctx)
	if err != nil {
		return LogSnapshot{}, err
	}
	if int64(len(data)) > limit {
		return LogSnapshot{}, errors.New("log response exceeded limit")
	}
	// The logs API is name-addressed: discard the result if the pod changed while reading.
	current := new(corev1.Pod)
	if err := l.Client.Get(ctx, client.ObjectKeyFromObject(selected), current); err != nil {
		return LogSnapshot{}, err
	}
	if current.UID != selected.UID || !current.DeletionTimestamp.IsZero() {
		return LogSnapshot{}, errors.New("game pod changed during log read")
	}
	text := strings.TrimRight(string(data), "\r\n")
	if text == "" {
		return LogSnapshot{PodUID: string(selected.UID)}, nil
	}
	return LogSnapshot{PodUID: string(selected.UID), Lines: strings.Split(text, "\n")}, nil
}
