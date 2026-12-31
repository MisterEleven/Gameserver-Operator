package pelican

import (
	"context"
	"errors"
	"fmt"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/timofeddern/gameserver/api/v1alpha1"
)

const (
	annotationTrue = "true"
	eventPower     = "set state"
	actionStart    = "start"
	actionRestart  = "restart"
	pendingRestart = "gameserver.feddern.dev/pelican-restart-pending"
	stateOffline   = "offline"
)

var (
	errPowerUnsupported = errors.New("power action not supported")
	errPowerTransition  = errors.New("game server is still stopping")
)

func (g *gateway) requestPower(ctx context.Context, id, action string) error {
	if action != actionStart && action != actionStop && (action != actionRestart || g.provision == nil || !g.provision.opts.ObservedPower) {
		return errPowerUnsupported
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		server, err := g.lookup(ctx, id)
		if err != nil {
			return err
		}
		if action != actionStop && server.Annotations[installFailed] == annotationTrue {
			return errPowerUnsupported
		}
		before := server.DeepCopy()
		pending := server.Annotations[pendingRestart] == annotationTrue
		switch action {
		case actionRestart:
			if pending {
				return nil
			}
			if server.Annotations == nil {
				server.Annotations = make(map[string]string)
			}
			server.Annotations[pendingRestart] = annotationTrue
			server.Spec.Suspend = true
		case actionStart:
			// Don't bypass the old pod termination barrier through a second power action.
			if !server.Spec.Suspend {
				return nil
			}
			if pending {
				return errPowerTransition
			}
			if g.provision != nil && g.provision.opts.ObservedPower {
				stopped, err := fullyStopped(ctx, g.client, server)
				if err != nil {
					return err
				}
				if !stopped {
					return errPowerTransition
				}
			}
			server.Spec.Suspend = false
		case actionStop:
			if !pending && server.Spec.Suspend {
				return nil
			}
			delete(server.Annotations, pendingRestart)
			server.Spec.Suspend = true
		}
		return g.client.Patch(ctx, server, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	})
}

// fullyStopped requires observed scale-to-zero and absence of pods (including
// terminating ones). Any matching foreign pod also blocks restart, fail closed.
func fullyStopped(ctx context.Context, kube client.Client, server *api.GameServer) (bool, error) {
	if !server.Spec.Suspend || server.Status.ObservedGeneration != server.Generation || server.Status.Phase != api.PhaseStopped {
		return false, nil
	}
	dep := new(apps.Deployment)
	if err := kube.Get(ctx, client.ObjectKeyFromObject(server), dep); err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	if dep.UID != "" && (!controlledBy(dep, server, "GameServer") || dep.Spec.Replicas == nil || *dep.Spec.Replicas != 0 || dep.Status.ObservedGeneration != dep.Generation || dep.Status.Replicas != 0) {
		return false, nil
	}
	pods := new(core.PodList)
	if err := kube.List(ctx, pods, client.InNamespace(server.Namespace), client.MatchingLabels{gameAppLabel: gameAppName, gameInstanceLabel: server.Name}, client.Limit(1)); err != nil {
		return false, err
	}
	return len(pods.Items) == 0 && pods.Continue == "", nil
}

func (p *Provisioner) advanceRestarts(ctx context.Context) error {
	servers, err := p.servers(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for _, server := range servers {
		if server.Annotations[pendingRestart] != annotationTrue {
			continue
		}
		if err := p.resumeAfterStop(ctx, server); err != nil && !apierrors.IsConflict(err) {
			failures = append(failures, fmt.Errorf("restart %s: %w", server.Name, err))
		}
	}
	return errors.Join(failures...)
}

func (p *Provisioner) resumeAfterStop(ctx context.Context, server *api.GameServer) error {
	stopped, err := fullyStopped(ctx, p.kube, server)
	if err != nil || !stopped {
		return err
	}
	before := server.DeepCopy()
	delete(server.Annotations, pendingRestart)
	server.Spec.Suspend = false
	return p.kube.Patch(ctx, server, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

func (g *gateway) observedState(ctx context.Context, id string, server *api.GameServer) serverState {
	result := state(id, server)
	if g.provision == nil || !g.provision.opts.ObservedPower || !server.Spec.Suspend {
		return result
	}
	if server.Annotations[pendingRestart] == annotationTrue {
		result.State = "restarting"
		return result
	}
	if stopped, err := fullyStopped(ctx, g.client, server); err == nil && stopped {
		result.State = stateOffline
	}
	return result
}
