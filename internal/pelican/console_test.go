package pelican

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/timofeddern/gameserver/api/v1alpha1"
)

type testCommands struct{}

func (testCommands) Run(_ context.Context, _ *api.GameServer, command string) (string, error) {
	return "executed " + command, nil
}

const testIP = "10.0.0.3"
const testStorage = "test-storage"

func TestBrowserStatusStream(t *testing.T) {
	const origin = "https://panel.example.test"
	const audience = "https://node.example.test:443"
	const node = "pilotNode"
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	server := &api.GameServer{ObjectMeta: metav1.ObjectMeta{Name: provisionName, Namespace: testNamespace, Generation: 1, Annotations: map[string]string{panelUUID: pilotID, panelNode: node}}, Spec: api.GameServerSpec{TemplateRef: api.TemplateRef{Name: testTemplate}}, Status: api.GameServerStatus{Phase: api.PhaseReady, ObservedGeneration: 1}}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(server).Build()
	handler, _, err := NewProvisioningGateway(kube, testNamespace, nodeToken, PilotOptions{PanelURL: origin, NodeID: node, EggUUID: pilotID, Template: testTemplate, StorageClass: testStorage, AllocationIP: testIP, NodePort: 32565, BrowserAudience: audience, Commands: testCommands{}})
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(handler)
	defer s.Close()
	endpoint := "ws" + strings.TrimPrefix(s.URL, "http") + "/api/servers/" + pilotID + "/ws"
	dial := func(origin string) (*websocket.Conn, *http.Response, error) {
		return websocket.DefaultDialer.Dial(endpoint, http.Header{"Origin": []string{origin}})
	}
	if conn, res, err := dial("https://other.example.test"); err == nil || res == nil || res.StatusCode != http.StatusForbidden {
		if conn != nil {
			_ = conn.Close()
		}
		t.Fatal("unexpected origin accepted")
	} else {
		_ = res.Body.Close()
	}
	now := time.Now()
	valid := consoleClaims{RegisteredClaims: jwt.RegisteredClaims{Issuer: origin, Audience: jwt.ClaimStrings{audience}, IssuedAt: jwt.NewNumericDate(now), NotBefore: jwt.NewNumericDate(now.Add(-time.Minute)), ExpiresAt: jwt.NewNumericDate(now.Add(time.Minute))}, Server: pilotID, User: "aabbccdd-1234-1234-1234-abcdefabcdef", Scope: "websocket", Permissions: []string{"websocket.connect"}}
	for _, tc := range []struct {
		name    string
		edit    func(*consoleClaims)
		allowed bool
	}{
		{"valid", func(*consoleClaims) {}, true},
		{"Panel owner wildcard", func(c *consoleClaims) { c.Permissions = []string{"*"} }, true},
		{"wrong audience", func(c *consoleClaims) { c.Audience = jwt.ClaimStrings{"wrong"} }, false},
		{"wrong server", func(c *consoleClaims) { c.Server = c.User }, false},
		{"expired", func(c *consoleClaims) { c.ExpiresAt = jwt.NewNumericDate(now.Add(-time.Second)) }, false},
		{"no permission", func(c *consoleClaims) { c.Permissions = nil }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims := valid
			tc.edit(&claims)
			token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(nodeToken))
			if err != nil {
				t.Fatal(err)
			}
			conn, _, err := dial(origin)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			if err = conn.SetReadDeadline(time.Now().Add(4 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if err = conn.WriteJSON(consoleMessage{Event: "auth", Args: []string{token}}); err != nil {
				t.Fatal(err)
			}
			var msg consoleMessage
			err = conn.ReadJSON(&msg)
			if !tc.allowed {
				if err == nil {
					t.Fatalf("unauthorized session received %s", msg.Event)
				}
				return
			}
			if err != nil || msg.Event != "auth success" {
				t.Fatalf("auth handshake: %v, %+v", err, msg)
			}
			if err = conn.ReadJSON(&msg); err != nil || msg.Event != "status" || len(msg.Args) != 1 || msg.Args[0] != stateRunning {
				t.Fatalf("status stream: %v, %+v", err, msg)
			}
			if err = conn.WriteJSON(consoleMessage{Event: "set state", Args: []string{actionStop}}); err != nil {
				t.Fatal(err)
			}
			if err = conn.ReadJSON(&msg); err != nil || msg.Event != eventError {
				t.Fatalf("write must be rejected: %v, %+v", err, msg)
			}
			assertConsoleCommand(t, conn, claims)
		})
	}
}

func assertConsoleCommand(t *testing.T, conn *websocket.Conn, claims consoleClaims) {
	t.Helper()
	var msg consoleMessage
	if err := conn.WriteJSON(consoleMessage{Event: eventCommand, Args: []string{"list"}}); err != nil {
		t.Fatal(err)
	}
	if err := conn.ReadJSON(&msg); err != nil {
		t.Fatal(err)
	}
	if hasWord(claims.Permissions, "*") {
		if msg.Event != "console output" || len(msg.Args) != 1 || msg.Args[0] != "executed list" {
			t.Fatalf("owner command: %+v", msg)
		}
		if err := conn.WriteJSON(consoleMessage{Event: eventCommand, Args: []string{"op player"}}); err != nil {
			t.Fatal(err)
		}
		if err := conn.ReadJSON(&msg); err != nil || msg.Event != eventError {
			t.Fatalf("unsupported command not rejected: %v %+v", err, msg)
		}
	} else if msg.Event != eventError {
		t.Fatalf("command without permission: %+v", msg)
	}

}
