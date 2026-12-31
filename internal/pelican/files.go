package pelican

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const httpsScheme = "https"

// FileTarget is an admin-configured, per-server world runtime, never supplied by a Panel request.
type FileTarget struct {
	URL       string
	Token     string
	ServerUID string
}

type fileRelay struct {
	targets map[string]FileTarget
	client  *http.Client
}

func newFileRelay(targets map[string]FileTarget) (*fileRelay, error) {
	result := &fileRelay{targets: make(map[string]FileTarget, len(targets)), client: &http.Client{Timeout: 6 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	for id, target := range targets {
		u, err := url.Parse(target.URL)
		if target.ServerUID == "" || !canonicalUUID.MatchString(id) || err != nil || u.Scheme != httpsScheme || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || len(target.Token) < 32 || strings.ContainsAny(target.Token, " \r\n\t") {
			return nil, errors.New("invalid world file target configuration")
		}
		target.URL = strings.TrimSuffix(target.URL, "/")
		result.targets[id] = target
	}
	return result, nil
}

func (g *gateway) fileHandler(relay *fileRelay, endpoint string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		target, ok := relay.targets[id]
		if !ok {
			writeError(w, http.StatusNotImplemented, "No file runtime is configured for this server.")
			return
		}
		server, err := g.server(r, id)
		if err != nil {
			writeBackendError(w, err)
			return
		}
		if string(server.UID) != target.ServerUID {
			writeBackendError(w, errUnbound)
			return
		}
		relay.forward(w, r, target, endpoint)
	}
}

func (relay *fileRelay) forward(w http.ResponseWriter, r *http.Request, target FileTarget, endpoint string) {
	relay.forwardFile(w, r, target, endpoint, "")
}

func (relay *fileRelay) forwardFile(w http.ResponseWriter, r *http.Request, target FileTarget, endpoint, disposition string) {
	const limit int64 = 8 << 20
	if r.ContentLength > limit || len(r.URL.RawQuery) > 4096 {
		writeError(w, http.StatusRequestEntityTooLarge, "File request exceeds limits.")
		return
	}
	address := target.URL + endpoint
	if r.URL.RawQuery != "" {
		address += "?" + r.URL.RawQuery
	}
	var body io.Reader
	if r.Method == http.MethodPost {
		body = http.MaxBytesReader(w, r.Body, limit)
	}
	request, err := http.NewRequestWithContext(r.Context(), r.Method, address, body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Invalid file request.")
		return
	}
	request.ContentLength = r.ContentLength
	request.Header.Set("Authorization", "Bearer "+target.Token)
	if media := r.Header.Get("Content-Type"); media != "" {
		request.Header.Set("Content-Type", media)
	}
	response, err := relay.client.Do(request)
	if err != nil {
		writeError(w, http.StatusBadGateway, "World file runtime unavailable.")
		return
	}
	defer func() { _ = response.Body.Close() }()
	switch response.StatusCode {
	case http.StatusOK, http.StatusNoContent, http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusRequestEntityTooLarge, http.StatusNotImplemented:
	default:
		writeError(w, http.StatusBadGateway, "Unexpected world file runtime response.")
		return
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		writeError(w, http.StatusBadGateway, "File response unavailable or oversized.")
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if disposition != "" && response.StatusCode == http.StatusOK {
		w.Header().Set("Content-Disposition", disposition)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	} else if media := response.Header.Get("Content-Type"); media != "" {
		w.Header().Set("Content-Type", media)
	}
	w.WriteHeader(response.StatusCode)
	_, _ = w.Write(data)
}
