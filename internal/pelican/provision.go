package pelican

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"time"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/timofeddern/gameserver/api/v1alpha1"
)

const (
	panelUUID       = "gameserver.feddern.dev/pelican-uuid"
	panelNode       = "gameserver.feddern.dev/pelican-node"
	installReported = "gameserver.feddern.dev/pelican-install-reported"
	installFailed   = "gameserver.feddern.dev/pelican-install-failed"
	installDeadline = 15 * time.Minute
	provisionName   = "pelican-provisioned"
)

var validNodeID = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)

// PilotOptions restricts provisioning to a single Egg and one preassigned private allocation.
type PilotOptions struct {
	PanelURL, NodeID, EggUUID, Template, StorageClass, AllocationIP string
	NodePort                                                        int32
	// AdditionalNodePorts are explicitly reserved for this adapter on AllocationIP.
	AdditionalNodePorts []int32
	// BrowserAudience enables read-only WebSocket status at the Panel's HTTPS node address.
	BrowserAudience string
	ObservedPower   bool
	Commands        CommandRunner         `json:"-"`
	Logs            LogReader             `json:"-"`
	Metrics         MetricsReader         `json:"-"`
	FileTargets     map[string]FileTarget `json:"-"`
}

func slotName(port int32) string { return fmt.Sprintf("pelican-port-%d", port) }

// Provisioner handles the fixed Minecraft pilot slot and its install callback.
type Provisioner struct {
	kube                     client.Client
	namespace, nodeID, token string
	opts                     PilotOptions
	panel                    *url.URL
	http                     *http.Client
	slots                    map[int32]string
	slotNames                []string
	createGate               chan struct{} // provisioning deployment uses a single replica with Recreate
}

// NewProvisioningGateway creates a gateway and a worker for reporting readiness to Pelican.
func NewProvisioningGateway(kube client.Client, namespace, token string, opts PilotOptions) (http.Handler, *Provisioner, error) {
	panel, err := url.Parse(opts.PanelURL)
	ip, ipErr := netip.ParseAddr(opts.AllocationIP)
	if err != nil || panel.Scheme != httpsScheme || panel.Hostname() == "" || panel.User != nil || (panel.Path != "" && panel.Path != "/") || panel.RawQuery != "" || panel.Fragment != "" ||
		!validNodeID.MatchString(opts.NodeID) || !canonicalUUID.MatchString(opts.EggUUID) || len(validation.IsDNS1123Subdomain(opts.Template)) != 0 || len(validation.IsDNS1123Subdomain(opts.StorageClass)) != 0 ||
		ipErr != nil || !ip.Is4() || !ip.IsPrivate() || opts.NodePort < 30000 || opts.NodePort > 32767 {
		return nil, nil, errors.New("invalid provisioning configuration: require HTTPS Panel, node ID, Egg UUID, template, storage class and private NodePort allocation")
	}
	p := &Provisioner{kube: kube, namespace: namespace, nodeID: opts.NodeID, token: token, opts: opts, panel: panel, http: &http.Client{Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	p.createGate = make(chan struct{}, 1)
	p.slots = map[int32]string{opts.NodePort: provisionName}
	if len(opts.AdditionalNodePorts) > 15 {
		return nil, nil, errors.New("at most 16 allocation slots are supported")
	}
	for _, port := range opts.AdditionalNodePorts {
		if port < 30000 || port > 32767 || p.slots[port] != "" {
			return nil, nil, errors.New("invalid or duplicate additional NodePort")
		}
		p.slots[port] = slotName(port)
	}
	for _, name := range p.slots {
		p.slotNames = append(p.slotNames, name)
	}
	slices.Sort(p.slotNames)
	h, err := newGateway(kube, namespace, token, nil, p)
	return h, p, err
}

func (p *Provisioner) lookupSlot(ctx context.Context, name, id string) (*api.GameServer, error) {
	server := new(api.GameServer)
	if err := p.kube.Get(ctx, client.ObjectKey{Namespace: p.namespace, Name: name}, server); err != nil {
		return nil, err
	}
	annotations := server.Annotations
	if !canonicalUUID.MatchString(annotations[panelUUID]) || annotations[panelNode] != p.nodeID || (id != "" && annotations[panelUUID] != id) || !server.DeletionTimestamp.IsZero() || server.Spec.TemplateRef.Name != p.opts.Template {
		return nil, errUnbound
	}
	return server, nil
}

func (p *Provisioner) servers(ctx context.Context) ([]*api.GameServer, error) {
	servers := make([]*api.GameServer, 0, len(p.slotNames))
	seen := make(map[string]bool, len(p.slotNames))
	for _, name := range p.slotNames {
		server, err := p.lookupSlot(ctx, name, "")
		switch {
		case err == nil:
			id := server.Annotations[panelUUID]
			if seen[id] {
				return nil, errors.New("duplicate Panel binding in configured slots")
			}
			seen[id] = true
			servers = append(servers, server)
		case apierrors.IsNotFound(err), errors.Is(err, errUnbound):
		default:
			return nil, err
		}
	}
	return servers, nil
}

func (p *Provisioner) lookup(ctx context.Context, id string) (*api.GameServer, error) {
	servers, err := p.servers(ctx)
	if err != nil {
		return nil, err
	}
	for _, server := range servers {
		if server.Annotations[panelUUID] == id {
			return server, nil
		}
	}
	return nil, errUnbound
}

func (g *gateway) create(w http.ResponseWriter, r *http.Request) {
	var body struct {
		UUID  string `json:"uuid"`
		Start bool   `json:"start_on_completion"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&body) != nil || decoder.Decode(new(any)) != io.EOF || !canonicalUUID.MatchString(body.UUID) {
		writeError(w, http.StatusUnprocessableEntity, "Invalid provisioning request.")
		return
	}
	p := g.provision
	select {
	case p.createGate <- struct{}{}:
		defer func() { <-p.createGate }()
	case <-r.Context().Done():
		writeError(w, http.StatusServiceUnavailable, "Provisioning request expired.")
		return
	}
	if _, err := p.lookup(r.Context(), body.UUID); err == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	} else if !errors.Is(err, errUnbound) {
		writeBackendError(w, err)
		return
	}
	if len(p.slots) == 1 {
		if err := p.kube.Get(r.Context(), client.ObjectKey{Namespace: p.namespace, Name: provisionName}, new(api.GameServer)); !apierrors.IsNotFound(err) {
			if err == nil {
				writeError(w, http.StatusConflict, "The pilot slot is already occupied.")
			} else {
				writeBackendError(w, err)
			}
			return
		}
	}
	settings, err := p.settings(r.Context(), body.UUID)
	if err != nil {
		writeError(w, http.StatusBadGateway, "Could not verify the server with Pelican Panel.")
		return
	}
	port := settings.Allocations.Default.Port
	name := p.slots[port]
	if !body.Start || settings.UUID != body.UUID || settings.Egg.ID != p.opts.EggUUID || settings.Suspended || len(settings.Mounts) != 0 || settings.Allocations.Default.IP != p.opts.AllocationIP || name == "" || len(settings.Allocations.Mappings) != 1 || len(settings.Allocations.Mappings[p.opts.AllocationIP]) != 1 || settings.Allocations.Mappings[p.opts.AllocationIP][0] != port {
		writeError(w, http.StatusUnprocessableEntity, "Use the pilot Egg, one reserved allocation and Start on completion, without mounts.")
		return
	}
	server := &api.GameServer{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: p.namespace, Annotations: map[string]string{panelUUID: body.UUID, panelNode: p.nodeID}}, Spec: api.GameServerSpec{
		TemplateRef:    api.TemplateRef{Name: p.opts.Template},
		Config:         map[string]string{"type": "VANILLA", "version": "1.21.1", "memory": "1G", "view-distance": "4", "simulation-distance": "4", "motd": "Pelican provisioned pilot"},
		Storage:        api.StorageOverride{ClassName: p.opts.StorageClass, Size: "5Gi"},
		Resources:      core.ResourceRequirements{Requests: core.ResourceList{core.ResourceCPU: resource.MustParse("250m"), core.ResourceMemory: resource.MustParse("1536Mi")}, Limits: core.ResourceList{core.ResourceCPU: resource.MustParse("2"), core.ResourceMemory: resource.MustParse("2Gi")}},
		ExposeOverride: []api.ExposureOverride{{PortName: gameContainer, ExposeAs: "NodePort", NodePort: port}},
		EnvOverride:    []core.EnvVar{{Name: "ENABLE_RCON", Value: "false"}},
	}}
	if err := p.kube.Create(r.Context(), server); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			writeBackendError(w, err)
			return
		}
		if _, err = p.lookup(r.Context(), body.UUID); err != nil {
			writeError(w, http.StatusConflict, "The pilot slot is already occupied.")
			return
		}
	}
	w.WriteHeader(http.StatusAccepted)
}

type panelSettings struct {
	UUID        string
	Suspended   bool
	Mounts      []json.RawMessage
	Egg         struct{ ID string }
	Allocations struct {
		Default struct {
			IP   string
			Port int32
		}
		Mappings map[string][]int32
	}
}

func (p *Provisioner) settings(ctx context.Context, id string) (panelSettings, error) {
	var body struct{ Settings panelSettings }
	err := p.remote(ctx, http.MethodGet, id, "", nil, &body)
	return body.Settings, err
}

func (p *Provisioner) remote(ctx context.Context, method, id, suffix string, body []byte, result any) error {
	target := p.panel.JoinPath("api/remote/servers", id, suffix)
	req, err := http.NewRequestWithContext(ctx, method, target.String(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+p.nodeID+"."+p.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Pelican Wings/v1.0.0 (id:"+p.nodeID+")")
	res, err := p.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if (result != nil && res.StatusCode != http.StatusOK) || (result == nil && res.StatusCode != http.StatusNoContent) {
		return fmt.Errorf("remote panel returned HTTP %d", res.StatusCode)
	}
	if result != nil {
		return json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(result)
	}
	return nil
}

// Run reports installation using the Kubernetes object as durable pending state.
// If a callback succeeds but recording delivery fails, a retry can resend it.
func (p *Provisioner) Run(ctx context.Context) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		if p.opts.ObservedPower {
			if err := p.advanceRestarts(ctx); err != nil && ctx.Err() == nil {
				log.Printf("Pelican restart not advanced: %v", err)
			}
		}
		if err := p.report(ctx); err != nil && ctx.Err() == nil {
			log.Printf("Pelican install status not delivered: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (p *Provisioner) report(ctx context.Context) error {
	servers, err := p.servers(ctx)
	if err != nil {
		return err
	}
	var deliveryErrors []error
	for _, server := range servers {
		if err := p.reportServer(ctx, server); err != nil {
			deliveryErrors = append(deliveryErrors, fmt.Errorf("report %s: %w", server.Name, err))
		}
	}
	return errors.Join(deliveryErrors...)
}

func (p *Provisioner) reportServer(ctx context.Context, server *api.GameServer) error {
	if server.Annotations[installReported] == annotationTrue {
		return nil
	}
	success := server.Annotations[installFailed] != annotationTrue && server.Generation == server.Status.ObservedGeneration && server.Status.Phase == api.PhaseReady
	if !success && server.Annotations[installFailed] != annotationTrue {
		if server.CreationTimestamp.IsZero() || time.Since(server.CreationTimestamp.Time) < installDeadline {
			return nil
		}
		before := server.DeepCopy()
		server.Annotations[installFailed] = annotationTrue
		// Hold the failed slot and its data for diagnosis; never recycle it automatically.
		server.Spec.Suspend = true
		if err := p.kube.Patch(ctx, server, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
	}
	payload := fmt.Appendf(nil, `{"successful":%t,"reinstall":false}`, success)
	if err := p.remote(ctx, http.MethodPost, server.Annotations[panelUUID], "install", payload, nil); err != nil {
		return err
	}
	before := server.DeepCopy()
	server.Annotations[installReported] = annotationTrue
	return p.kube.Patch(ctx, server, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}
