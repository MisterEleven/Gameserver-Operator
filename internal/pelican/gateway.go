// Package pelican implements a limited Wings-compatible pilot gateway.
package pelican

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"runtime"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/timofeddern/gameserver/api/v1alpha1"
)

var canonicalUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// Binding identifies an explicitly enrolled GameServer. The UID prevents a
// replacement object with the same name from inheriting the binding.
type Binding struct {
	Name string    `json:"name"`
	UID  types.UID `json:"uid"`
}

type gateway struct {
	client    client.Client
	namespace string
	bindings  map[string]Binding
	ids       []string
	provision *Provisioner
}

var errUnbound = errors.New("server not bound to this node")

// NewGateway exposes a pilot subset; unknown operations are never reported as successful.
func NewGateway(kube client.Client, namespace, token string, bindings map[string]Binding) (http.Handler, error) {
	return newGateway(kube, namespace, token, bindings, nil)
}

func newGateway(kube client.Client, namespace, token string, bindings map[string]Binding, provision *Provisioner) (http.Handler, error) {
	if kube == nil || len(validation.IsDNS1123Label(namespace)) != 0 || len(token) < 32 || strings.ContainsAny(token, " \r\n\t") {
		return nil, errors.New("gateway requires a client, valid namespace, and node token of at least 32 characters")
	}
	g := gateway{client: kube, namespace: namespace, bindings: make(map[string]Binding, len(bindings)), provision: provision}
	used := make(map[string]bool, len(bindings))
	for id, b := range bindings {
		if !canonicalUUID.MatchString(id) || len(validation.IsDNS1123Subdomain(b.Name)) != 0 || b.UID == "" || used[b.Name] {
			return nil, fmt.Errorf("invalid or duplicate GameServer binding for %q", id)
		}
		used[b.Name] = true
		g.bindings[id] = b
		g.ids = append(g.ids, id)
	}
	slices.Sort(g.ids)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/system", g.system)
	mux.HandleFunc("GET /api/servers", g.list)
	if provision != nil {
		mux.HandleFunc("POST /api/servers", g.create)
	}
	mux.HandleFunc("GET /api/servers/{id}", g.get)
	mux.HandleFunc("POST /api/servers/{id}/power", g.power)
	mux.HandleFunc("/api/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotImplemented, "Operation not supported by the pilot gateway.")
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if provision != nil {
			w.Header().Set("User-Agent", "Pelican Wings/v1.0.0 (id:"+provision.nodeID+")")
		}
		auth := r.Header.Values("Authorization")
		if len(auth) != 1 || !strings.HasPrefix(auth[0], "Bearer ") {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, http.StatusUnauthorized, "Node authentication required.")
			return
		}
		if subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(auth[0], "Bearer ")), []byte(token)) != 1 {
			writeError(w, http.StatusForbidden, "Node authentication failed.")
			return
		}
		mux.ServeHTTP(w, r)
	}), nil
}

func (*gateway) system(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("v") != "" && r.URL.Query().Get("v") != "1" {
		writeError(w, http.StatusNotImplemented, "Extended node diagnostics are not available.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"architecture": runtime.GOARCH, "cpu_count": runtime.NumCPU(),
		"kernel_version": "unknown", "os": runtime.GOOS, "version": "1.0.0",
	})
}

func (g *gateway) server(r *http.Request, id string) (*api.GameServer, error) {
	binding, ok := g.bindings[id]
	if !ok {
		if g.provision != nil && canonicalUUID.MatchString(id) {
			return g.provision.lookup(r.Context(), id)
		}
		return nil, errUnbound
	}
	server := new(api.GameServer)
	if err := g.client.Get(r.Context(), client.ObjectKey{Namespace: g.namespace, Name: binding.Name}, server); err != nil {
		return nil, err
	}
	if server.UID != binding.UID || !server.DeletionTimestamp.IsZero() {
		return nil, errUnbound
	}
	return server, nil
}

type serverState struct {
	State         string         `json:"state"`
	Configuration map[string]any `json:"configuration"`
}

func state(id string, server *api.GameServer) serverState {
	current := "starting"
	if server.Spec.Suspend {
		// The controller's Stopped phase means scale-down was requested, not that the pod exited.
		current = "stopping"
	} else if server.Generation == server.Status.ObservedGeneration && server.Status.Phase == api.PhaseReady {
		current = "running"
	}
	return serverState{State: current, Configuration: map[string]any{"uuid": id}}
}

func (g *gateway) list(w http.ResponseWriter, r *http.Request) {
	states := make([]serverState, 0, len(g.ids)+1)
	if g.provision != nil {
		server, err := g.provision.lookup(r.Context(), "")
		if err == nil {
			states = append(states, state(server.Annotations[panelUUID], server))
		} else if !apierrors.IsNotFound(err) && !errors.Is(err, errUnbound) {
			writeBackendError(w, err)
			return
		}
	}
	for _, id := range g.ids {
		server, err := g.server(r, id)
		if errors.Is(err, errUnbound) || apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			writeBackendError(w, err)
			return
		}
		states = append(states, state(id, server))
	}
	writeJSON(w, http.StatusOK, states)
}

func (g *gateway) get(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	server, err := g.server(r, id)
	if err != nil {
		writeBackendError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, state(id, server))
}

func (g *gateway) power(w http.ResponseWriter, r *http.Request) {
	var body struct{ Action string }
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil || decoder.Decode(new(any)) != io.EOF {
		writeError(w, http.StatusBadRequest, "Invalid power request.")
		return
	}
	if body.Action != "start" && body.Action != "stop" {
		writeError(w, http.StatusNotImplemented, "Only start and stop are supported.")
		return
	}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		server, err := g.server(r, r.PathValue("id"))
		if err != nil {
			return err
		}
		suspend := body.Action == "stop"
		if server.Spec.Suspend == suspend {
			return nil
		}
		before := server.DeepCopy()
		server.Spec.Suspend = suspend
		return g.client.Patch(r.Context(), server, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	})
	if err != nil {
		writeBackendError(w, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func writeBackendError(w http.ResponseWriter, err error) {
	if errors.Is(err, errUnbound) || apierrors.IsNotFound(err) {
		writeError(w, http.StatusNotFound, "Server not found.")
		return
	}
	writeError(w, http.StatusServiceUnavailable, "GameServer API unavailable.")
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
