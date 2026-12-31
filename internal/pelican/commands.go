package pelican

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gorcon/rcon"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/timofeddern/gameserver/api/v1alpha1"
)

// CommandRunner operates only on the GameServer already authorized by the browser token.
type CommandRunner interface {
	Run(context.Context, *api.GameServer, string) (string, error)
}

// MinecraftCommands is the limited, opt-in pilot command backend. Each enrolled
// slot has a separate password provisioned by the cluster administrator.
type MinecraftCommands struct {
	Client    client.Client
	Passwords map[string]string
}

func allowedMinecraftCommand(command string) bool {
	if len(command) > 200 || !utf8.ValidString(command) || strings.ContainsFunc(command, unicode.IsControl) {
		return false
	}
	return command == "list" || (strings.HasPrefix(command, "say ") && strings.TrimSpace(command[4:]) != "")
}

func (m MinecraftCommands) Run(ctx context.Context, server *api.GameServer, command string) (string, error) {
	if !allowedMinecraftCommand(command) {
		return "", errors.New("only list and say are supported by the Minecraft pilot")
	}
	password := m.Passwords[server.Name]
	if len(password) < 32 || server.Generation != server.Status.ObservedGeneration || server.Status.Phase != api.PhaseReady {
		return "", errors.New("game command target unavailable")
	}
	pod, err := ownedGamePod(ctx, m.Client, server)
	if err != nil {
		return "", err
	}
	ip, err := netip.ParseAddr(pod.Status.PodIP)
	if err != nil || pod.Spec.HostNetwork || !ip.IsGlobalUnicast() {
		return "", errors.New("invalid game pod address")
	}
	dialer := net.Dialer{Timeout: time.Second}
	connection, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), "25575"))
	if err != nil {
		return "", err
	}
	defer func() { _ = connection.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = connection.Close() })
	defer stop()
	remote, err := rcon.Open(connection, password, rcon.SetDeadline(2*time.Second))
	if err != nil {
		return "", err
	}
	return remote.Execute(command)
}
