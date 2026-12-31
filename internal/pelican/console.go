package pelican

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"
)

const (
	eventCommand = "send command"
	eventError   = "daemon error"
)

// consoleStatus serves browser status and optionally scoped Minecraft commands.
type consoleStatus struct {
	gateway          *gateway
	origin, audience string
	slots            chan struct{}
}

type consoleClaims struct {
	jwt.RegisteredClaims
	Server      string   `json:"server_uuid"`
	User        string   `json:"user_uuid"`
	Scope       string   `json:"scope"`
	Permissions []string `json:"permissions"`
}

type consoleMessage struct {
	Event string   `json:"event"`
	Args  []string `json:"args"`
}

func newConsoleStatus(g *gateway, audience string) (*consoleStatus, error) {
	u, err := url.Parse(audience)
	if err != nil || u.Scheme != httpsScheme || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("browser status requires the exact HTTPS node address as its audience")
	}
	return &consoleStatus{gateway: g, origin: strings.TrimSuffix(g.provision.opts.PanelURL, "/"), audience: audience, slots: make(chan struct{}, 32)}, nil
}

func (c *consoleStatus) authenticate(raw, id string) (*consoleClaims, error) {
	claims := new(consoleClaims)
	_, err := jwt.ParseWithClaims(raw, claims, func(*jwt.Token) (any, error) { return []byte(c.gateway.provision.token), nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), jwt.WithIssuer(c.origin), jwt.WithAudience(c.audience), jwt.WithExpirationRequired(), jwt.WithIssuedAt())
	if err != nil || claims.Server != id || !canonicalUUID.MatchString(claims.User) || claims.IssuedAt == nil || claims.NotBefore == nil || claims.ExpiresAt.Sub(claims.IssuedAt.Time) > 11*time.Minute || !hasWord(strings.Fields(claims.Scope), "websocket") || (!hasWord(claims.Permissions, "websocket.connect") && !hasWord(claims.Permissions, "*")) {
		return nil, errors.New("invalid browser session credentials")
	}
	return claims, nil
}

func hasWord(items []string, word string) bool {
	return slices.Contains(items, word)
}

func (c *consoleStatus) serve(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if r.Header.Get("Origin") != c.origin || !canonicalUUID.MatchString(id) {
		writeError(w, http.StatusForbidden, "Browser session not allowed.")
		return
	}
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	default:
		writeError(w, http.StatusServiceUnavailable, "Browser session limit reached.")
		return
	}
	upgrader := websocket.Upgrader{HandshakeTimeout: 3 * time.Second, CheckOrigin: func(req *http.Request) bool { return req.Header.Get("Origin") == c.origin }}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	conn.SetReadLimit(8192)
	if err = conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return
	}
	var auth consoleMessage
	if conn.ReadJSON(&auth) != nil || auth.Event != "auth" || len(auth.Args) != 1 {
		return
	}
	claims, err := c.authenticate(auth.Args[0], id)
	if err != nil {
		return
	}
	initial, err := c.readState(r, id)
	if err != nil {
		return
	}
	if err = conn.SetReadDeadline(claims.ExpiresAt.Time); err != nil {
		return
	}
	ctx, cancel := context.WithDeadline(r.Context(), claims.ExpiresAt.Time)
	defer cancel()
	if !sendConsole(conn, "auth success") || !sendConsole(conn, "status", initial) {
		return
	}
	c.stream(ctx, conn, r, id, initial, claims)
}

func (c *consoleStatus) stream(ctx context.Context, conn *websocket.Conn, r *http.Request, id, initial string, claims *consoleClaims) {
	inbound := make(chan consoleMessage, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			var msg consoleMessage
			if conn.ReadJSON(&msg) != nil {
				return
			}
			select {
			case inbound <- msg:
			case <-ctx.Done():
				return
			}
		}
	}()
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	last := initial
	var logs *LogSnapshot
	var metrics GameMetrics
	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case msg := <-inbound:
			if msg.Event == eventPower && c.gateway.provision.opts.ObservedPower {
				if !c.sendPower(ctx, conn, id, claims, msg.Args) {
					return
				}
			} else if msg.Event == eventCommand && c.gateway.provision.opts.Commands != nil {
				if !c.sendGameCommand(ctx, conn, r, id, claims, msg.Args) {
					return
				}
			} else if msg.Event == "send logs" && c.gateway.provision.opts.Logs != nil {
				if logs == nil {
					logs = new(LogSnapshot)
					if !c.sendRecent(ctx, conn, r, id, logs, true) {
						return
					}
				}
			} else if !handleMessage(conn, msg.Event) {
				return
			}
		case <-ticker.C:
			current, err := c.readState(r, id)
			if err != nil {
				return
			}
			if current != last {
				if !sendConsole(conn, "status", current) {
					return
				}
				last = current
			}
			if current == stateRunning {
				if logs != nil && !c.sendRecent(ctx, conn, r, id, logs, false) {
					return
				}
				if !c.sendMetrics(ctx, conn, r, id, &metrics) {
					return
				}
			}
		}
	}
}

func (c *consoleStatus) sendPower(session context.Context, conn *websocket.Conn, id string, claims *consoleClaims, args []string) bool {
	if session.Err() != nil {
		return false
	}
	if len(args) != 1 {
		return sendConsole(conn, eventError, "Invalid power action.")
	}
	permission := map[string]string{actionStart: "control.start", actionStop: "control.stop", actionRestart: "control.restart"}[args[0]]
	if permission == "" || (!hasWord(claims.Permissions, permission) && !hasWord(claims.Permissions, "*")) {
		return sendConsole(conn, eventError, "Power action not authorized or supported.")
	}
	ctx, cancel := context.WithTimeout(session, 3*time.Second)
	defer cancel()
	if err := c.gateway.requestPower(ctx, id, args[0]); err != nil {
		return sendConsole(conn, eventError, "Could not request power action.")
	}
	return true
}

func (c *consoleStatus) sendMetrics(session context.Context, conn *websocket.Conn, r *http.Request, id string, previous *GameMetrics) bool {
	reader := c.gateway.provision.opts.Metrics
	if reader == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(session, 2*time.Second)
	defer cancel()
	server, err := c.gateway.server(r.WithContext(ctx), id)
	if err != nil {
		return session.Err() == nil
	}
	sample, err := reader.Sample(ctx, server)
	if session.Err() != nil {
		return false
	}
	if err != nil || !sample.newerThan(*previous) {
		return true
	}
	frame, err := json.Marshal(sample)
	if err != nil {
		return true
	}
	*previous = sample
	return sendConsole(conn, "stats", string(frame))
}

func (c *consoleStatus) sendGameCommand(session context.Context, conn *websocket.Conn, r *http.Request, id string, claims *consoleClaims, args []string) bool {
	if session.Err() != nil {
		return false
	}
	if len(args) != 1 || (!hasWord(claims.Permissions, "control.console") && !hasWord(claims.Permissions, "*")) {
		return sendConsole(conn, eventError, "Console command not authorized.")
	}
	if !allowedMinecraftCommand(args[0]) {
		return sendConsole(conn, eventError, "Only list and say are enabled on the Minecraft pilot.")
	}
	ctx, cancel := context.WithTimeout(session, 3*time.Second)
	defer cancel()
	server, err := c.gateway.server(r.WithContext(ctx), id)
	if err != nil {
		return false
	}
	result, err := c.gateway.provision.opts.Commands.Run(ctx, server, args[0])
	if session.Err() != nil {
		return false
	}
	if err != nil || len(result) > 8192 {
		return sendConsole(conn, eventError, "Minecraft command failed or its result was unavailable.")
	}
	if result == "" {
		return true
	}
	return sendConsole(conn, "console output", result)
}

func handleMessage(conn *websocket.Conn, event string) bool {
	switch event {
	case "send logs", eventCommand, eventPower:
		return sendConsole(conn, eventError, "This node provides read-only status; this action is not implemented.")
	default:
		return true
	}
}

func (c *consoleStatus) sendRecent(session context.Context, conn *websocket.Conn, r *http.Request, id string, previous *LogSnapshot, initial bool) bool {
	ctx, cancel := context.WithTimeout(session, 3*time.Second)
	defer cancel()
	server, err := c.gateway.server(r.WithContext(ctx), id)
	if err != nil {
		return false
	}
	snapshot, err := c.gateway.provision.opts.Logs.Recent(ctx, server)
	if session.Err() != nil {
		return false
	}
	if err != nil {
		return !initial || sendConsole(conn, eventError, "Recent game logs are unavailable.")
	}
	lines := logDelta(*previous, snapshot)
	*previous = snapshot
	for _, line := range lines {
		if session.Err() != nil || !sendConsole(conn, "console output", line) {
			return false
		}
	}
	return true
}

func (c *consoleStatus) readState(r *http.Request, id string) (string, error) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	server, err := c.gateway.server(r.WithContext(ctx), id)
	if err != nil {
		return "", err
	}
	return c.gateway.observedState(ctx, id, server).State, nil
}

func sendConsole(conn *websocket.Conn, event string, args ...string) bool {
	return conn.SetWriteDeadline(time.Now().Add(3*time.Second)) == nil && conn.WriteJSON(consoleMessage{Event: event, Args: args}) == nil
}
