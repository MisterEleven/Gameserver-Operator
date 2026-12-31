package pelican

import (
	"context"
	"errors"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	metricsv1 "k8s.io/metrics/pkg/client/clientset/versioned/typed/metrics/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/timofeddern/gameserver/api/v1alpha1"
)

// MetricsReader provides samples for the explicitly bound game container.
type MetricsReader interface {
	Sample(context.Context, *api.GameServer) (GameMetrics, error)
}

// GameMetrics carries measured resource usage; omitted fields are unavailable.
type GameMetrics struct {
	CPU       float64 `json:"cpu_absolute"`
	Memory    int64   `json:"memory_bytes"`
	Uptime    *int64  `json:"uptime,omitempty"`
	State     string  `json:"state"`
	timestamp time.Time
	podUID    string
}

func (m GameMetrics) newerThan(previous GameMetrics) bool {
	return m.podUID != previous.podUID || m.timestamp.After(previous.timestamp)
}

// PodMetrics obtains container CPU and working-set memory from metrics.k8s.io.
type PodMetrics struct {
	Client  client.Client
	Metrics metricsv1.MetricsV1beta1Interface
}

func (m PodMetrics) Sample(ctx context.Context, server *api.GameServer) (GameMetrics, error) {
	currentState := state(server.Annotations[panelUUID], server)
	if m.Metrics == nil || currentState.State != stateRunning {
		return GameMetrics{}, errors.New("game metrics unavailable")
	}
	pod, err := ownedGamePod(ctx, m.Client, server)
	if err != nil {
		return GameMetrics{}, err
	}
	sample, err := m.Metrics.PodMetricses(server.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
	if err != nil {
		return GameMetrics{}, err
	}
	start := pod.Status.StartTime
	stamp := sample.Timestamp.Time
	age := time.Since(stamp)
	if sample.Name != pod.Name || sample.Namespace != pod.Namespace || (sample.UID != "" && sample.UID != pod.UID) || start == nil || stamp.Before(start.Time) || age < -5*time.Second || age > time.Minute || sample.Window.Duration <= 0 {
		return GameMetrics{}, errors.New("stale or mismatched game metrics")
	}
	actual := new(corev1.Pod)
	if err = m.Client.Get(ctx, client.ObjectKeyFromObject(pod), actual); err != nil {
		return GameMetrics{}, err
	}
	if actual.UID != pod.UID || !actual.DeletionTimestamp.IsZero() {
		return GameMetrics{}, errors.New("game pod changed during metrics read")
	}
	for _, container := range sample.Containers {
		if container.Name != gameContainer {
			continue
		}
		cpu, cpuOK := container.Usage[corev1.ResourceCPU]
		mem, memOK := container.Usage[corev1.ResourceMemory]
		if !cpuOK || !memOK || cpu.Sign() < 0 || mem.Sign() < 0 {
			break
		}
		// Wings-style 100% represents one CPU core, not 100% of the pod limit.
		result := GameMetrics{CPU: cpu.AsApproximateFloat64() * 100, Memory: mem.Value(), State: stateRunning, timestamp: stamp, podUID: string(pod.UID)}
		if currentState.Utilization != nil {
			result.Uptime = &currentState.Utilization.Uptime
		}
		return result, nil
	}
	return GameMetrics{}, errors.New("game container resource sample missing")
}
