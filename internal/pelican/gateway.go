// Package pelican implements a limited Wings-compatible pilot gateway.
package pelican

import (
	"context"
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
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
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

const (
	stateRunning = "running"
	actionStop   = "stop"
)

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

	var browserMux, transferMux *http.ServeMux
	if provision != nil && provision.opts.BrowserAudience != "" {
		browser, err := newConsoleStatus(&g, provision.opts.BrowserAudience)
		if err != nil {
			return nil, err
		}
		browserMux = http.NewServeMux()
		browserMux.HandleFunc("GET /api/servers/{id}/ws", browser.serve)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/system", g.system)
	mux.HandleFunc("GET /api/servers", g.list)
	if provision != nil {
		mux.HandleFunc("POST /api/servers", g.create)
		if len(provision.opts.FileTargets) != 0 {
			relay, err := newFileRelay(provision.opts.FileTargets)
			if err != nil {
				return nil, err
			}
			mux.HandleFunc("GET /api/servers/{id}/files/list-directory", g.fileHandler(relay, "/list"))
			mux.HandleFunc("GET /api/servers/{id}/files/contents", g.fileHandler(relay, "/contents"))
			mux.HandleFunc("POST /api/servers/{id}/files/write", g.fileHandler(relay, "/write"))
			mux.HandleFunc("POST /api/servers/{id}/files/create-directory", g.fileHandler(relay, "/create-directory"))
			if browserMux != nil {
				transferMux = (&fileTransfers{gateway: &g, relay: relay, origin: strings.TrimSuffix(provision.opts.PanelURL, "/"), audience: provision.opts.BrowserAudience}).routes()
			}
		}
	}
	mux.HandleFunc("GET /api/servers/{id}", g.get)
	mux.HandleFunc("POST /api/servers/{id}/power", g.power)
	mux.HandleFunc("/api/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotImplemented, "Operation not supported by the pilot gateway.")
	})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusNoContent)
			return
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
	})
	// Preserve the protocol headers on timeout responses.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if provision != nil {
			w.Header().Set("User-Agent", "Pelican Wings/v1.0.0 (id:"+provision.nodeID+")")
		}
		w.Header().Set("Cache-Control", "no-store")
		if browserMux != nil {
			if _, pattern := browserMux.Handler(r); pattern == "GET /api/servers/{id}/ws" {
				browserMux.ServeHTTP(w, r)
				return
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		if transferMux != nil {
			if _, pattern := transferMux.Handler(r); pattern != "" {
				transferMux.ServeHTTP(w, r.WithContext(ctx))
				return
			}
		}
		handler.ServeHTTP(w, r.WithContext(ctx))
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
	return g.lookup(r.Context(), id)
}

func (g *gateway) lookup(ctx context.Context, id string) (*api.GameServer, error) {
	binding, ok := g.bindings[id]
	if !ok {
		if g.provision != nil && canonicalUUID.MatchString(id) {
			return g.provision.lookup(ctx, id)
		}
		return nil, errUnbound
	}
	server := new(api.GameServer)
	if err := g.client.Get(ctx, client.ObjectKey{Namespace: g.namespace, Name: binding.Name}, server); err != nil {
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
	Utilization   *utilization   `json:"utilization,omitempty"`
}

type utilization struct {
	Uptime int64 `json:"uptime"`
}

func state(id string, server *api.GameServer) serverState {
	result := serverState{State: "starting", Configuration: map[string]any{"uuid": id}}
	if server.Spec.Suspend {
		// The controller's Stopped phase means scale-down was requested, not that the pod exited.
		result.State = "stopping"
	} else if server.Generation == server.Status.ObservedGeneration && server.Status.Phase == api.PhaseReady {
		result.State = stateRunning
		// Pelican's card caption formats uptime, not state. Report only elapsed
		// time since the operator observed readiness, not simulated metrics.
		ready := meta.FindStatusCondition(server.Status.Conditions, api.ConditionReady)
		if ready != nil && ready.Status == metav1.ConditionTrue && ready.ObservedGeneration == server.Generation && !ready.LastTransitionTime.IsZero() {
			if uptime := time.Since(ready.LastTransitionTime.Time).Milliseconds(); uptime > 0 {
				result.Utilization = &utilization{Uptime: uptime}
			}
		}
	}
	return result
}

func (g *gateway) list(w http.ResponseWriter, r *http.Request) {
	states := make([]serverState, 0, len(g.ids)+1)
	if g.provision != nil {
		servers, err := g.provision.servers(r.Context())
		if err != nil {
			writeBackendError(w, err)
			return
		}
		for _, server := range servers {
			states = append(states, g.observedState(r.Context(), server.Annotations[panelUUID], server))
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
		states = append(states, g.observedState(r.Context(), id, server))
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
	writeJSON(w, http.StatusOK, g.observedState(r.Context(), id, server))
}

func (g *gateway) power(w http.ResponseWriter, r *http.Request) {
	var body struct{ Action string }
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil || decoder.Decode(new(any)) != io.EOF {
		writeError(w, http.StatusBadRequest, "Invalid power request.")
		return
	}
	err := g.requestPower(r.Context(), r.PathValue("id"), body.Action)
	if errors.Is(err, errPowerTransition) {
		writeError(w, http.StatusConflict, "Wait for the server to finish stopping.")
		return
	}
	if errors.Is(err, errPowerUnsupported) {
		writeError(w, http.StatusNotImplemented, "Power action not supported on this node.")
		return
	}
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
