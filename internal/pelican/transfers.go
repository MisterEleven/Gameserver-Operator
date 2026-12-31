package pelican

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v5"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const transferLimit = 8 << 20
const transferUses = "gameserver.feddern.dev/pelican-file-token-uses"

var errTransferUsed = errors.New("file transfer token already used or replay store full")

type transferClaims struct {
	jwt.RegisteredClaims
	Server string `json:"server_uuid"`
	User   string `json:"user_uuid"`
	Path   string `json:"file_path"`
	Scope  string `json:"scope"`
	Unique string `json:"unique_id"`
}

type fileTransfers struct {
	gateway          *gateway
	relay            *fileRelay
	origin, audience string
}

func (t *fileTransfers) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /upload/file", t.upload)
	mux.HandleFunc("OPTIONS /upload/file", t.upload)
	mux.HandleFunc("GET /download/file", t.download)
	return mux
}

func (t *fileTransfers) authorize(r *http.Request, scope string) (*transferClaims, FileTarget, error) {
	claims := new(transferClaims)
	token := r.URL.Query().Get("token")
	if len(token) > 8192 {
		return nil, FileTarget{}, errors.New("invalid file credentials")
	}
	_, err := jwt.ParseWithClaims(token, claims, func(*jwt.Token) (any, error) { return []byte(t.gateway.provision.token), nil }, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), jwt.WithIssuer(t.origin), jwt.WithAudience(t.audience), jwt.WithExpirationRequired(), jwt.WithIssuedAt())
	if err != nil || !canonicalUUID.MatchString(claims.Server) || !canonicalUUID.MatchString(claims.User) || claims.IssuedAt == nil || claims.NotBefore == nil || claims.ExpiresAt.Sub(claims.IssuedAt.Time) > 16*time.Minute || !hasWord(strings.Fields(claims.Scope), scope) || !validTransferID(claims.Unique) {
		return nil, FileTarget{}, errors.New("invalid file credentials")
	}
	target, ok := t.relay.targets[claims.Server]
	if !ok {
		return nil, FileTarget{}, errUnbound
	}
	server, err := t.gateway.server(r, claims.Server)
	if err != nil || string(server.UID) != target.ServerUID {
		return nil, FileTarget{}, errUnbound
	}
	return claims, target, nil
}

func validTransferID(s string) bool {
	if len(s) < 16 || len(s) > 96 {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_' {
			return false
		}
	}
	return true
}

func (t *fileTransfers) consume(r *http.Request, claims *transferClaims, target FileTarget) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		server, err := t.gateway.server(r, claims.Server)
		if err != nil {
			return err
		}
		if string(server.UID) != target.ServerUID {
			return errUnbound
		}
		uses := map[string]int64{}
		if raw := server.Annotations[transferUses]; raw != "" {
			if err = json.Unmarshal([]byte(raw), &uses); err != nil || uses == nil {
				return errors.New("file transfer replay store unavailable")
			}
		}
		now := time.Now().Unix()
		for key, expiry := range uses {
			if expiry <= now {
				delete(uses, key)
			}
		}
		if _, ok := uses[claims.Unique]; ok || len(uses) >= 256 || claims.ExpiresAt.Unix() <= now {
			return errTransferUsed
		}
		uses[claims.Unique] = claims.ExpiresAt.Unix()
		data, err := json.Marshal(uses)
		if err != nil {
			return err
		}
		before := server.DeepCopy()
		server.Annotations[transferUses] = string(data)
		return t.gateway.client.Patch(r.Context(), server, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	})
}

func (t *fileTransfers) upload(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") != t.origin {
		writeError(w, http.StatusForbidden, "Upload origin not allowed.")
		return
	}
	w.Header().Set("Access-Control-Allow-Origin", t.origin)
	w.Header().Add("Vary", "Origin")
	if r.Method == http.MethodOptions {
		w.Header().Set("Access-Control-Allow-Methods", "POST")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	claims, target, err := t.authorize(r, "file-upload")
	if err != nil {
		writeError(w, http.StatusForbidden, "Invalid upload authorization.")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, transferLimit+(64<<10))
	parts, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, "Invalid upload form.")
		return
	}
	part, err := parts.NextPart()
	if err != nil || part.FormName() != "files" || part.FileName() == "" {
		writeError(w, http.StatusBadRequest, "Expected one uploaded file.")
		return
	}
	name := part.FileName()
	body, err := io.ReadAll(io.LimitReader(part, transferLimit+1))
	if err != nil || len(body) > transferLimit {
		writeError(w, http.StatusRequestEntityTooLarge, "Upload exceeds file size limit.")
		return
	}
	if _, err = parts.NextPart(); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "Only one file per request is supported.")
		return
	}
	dir := strings.TrimSuffix(r.URL.Query().Get("directory"), "/")
	// Never normalize away unexpected path components; the confined runtime validates them.
	file := dir + "/" + name
	if err = t.consume(r, claims, target); err != nil {
		writeError(w, http.StatusConflict, "Upload authorization is no longer usable.")
		return
	}
	upstream := r.Clone(r.Context())
	upstream.URL = &url.URL{RawQuery: url.Values{"file": {file}}.Encode()}
	upstream.Body = io.NopCloser(bytes.NewReader(body))
	upstream.ContentLength = int64(len(body))
	t.relay.forward(w, upstream, target, "/write")
}

func (t *fileTransfers) download(w http.ResponseWriter, r *http.Request) {
	claims, target, err := t.authorize(r, "file-download")
	if err != nil || claims.Path == "" || path.Base(claims.Path) == "." || path.Base(claims.Path) == "/" {
		writeError(w, http.StatusForbidden, "Invalid download authorization.")
		return
	}
	disposition, err := downloadDisposition(claims.Path)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Invalid download filename.")
		return
	}
	if r.Method == http.MethodGet {
		if err = t.consume(r, claims, target); err != nil {
			writeError(w, http.StatusConflict, "Download authorization is no longer usable.")
			return
		}
	}
	upstream := r.Clone(r.Context())
	upstream.Method = http.MethodGet
	upstream.URL = &url.URL{RawQuery: url.Values{"file": {claims.Path}}.Encode()}
	upstream.ContentLength = 0
	t.relay.forwardFile(w, upstream, target, "/contents", disposition)
}

func downloadDisposition(file string) (string, error) {
	name := path.Base(file)
	if name == "" || name == "." || name == "/" || name == ".." || !utf8.ValidString(name) || strings.ContainsAny(name, "\\") || strings.ContainsFunc(name, unicode.IsControl) {
		return "", errors.New("invalid attachment name")
	}
	fallback := strings.Map(func(r rune) rune {
		if r > unicode.MaxASCII || r == '%' {
			return '_'
		}
		return r
	}, name)
	value := "attachment; filename=" + strconv.Quote(fallback)
	if fallback != name {
		// FormatMediaType applies RFC 8187 escaping for non-ASCII names. Also
		// escape literal percent signs so browsers don't interpret them twice.
		extended := mime.FormatMediaType("attachment", map[string]string{"filename": name})
		if _, encoded, ok := strings.Cut(extended, "; filename*="); ok {
			value += "; filename*=" + encoded
		} else {
			value += "; filename*=UTF-8''" + strings.ReplaceAll(url.PathEscape(name), "'", "%27")
		}
	}
	return value, nil
}
