package worldfiles

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"
)

type entry struct {
	Name      string    `json:"name"`
	Modified  time.Time `json:"modified"`
	Created   time.Time `json:"created"`
	Mode      string    `json:"mode"`
	ModeBits  string    `json:"mode_bits"`
	Size      int64     `json:"size"`
	Directory bool      `json:"directory"`
	File      bool      `json:"file"`
	Symlink   bool      `json:"symlink"`
	MIME      string    `json:"mime"`
}

// Handler provides a small Wings-compatible, bearer-authenticated file API.
func (s *Store) Handler(token string) (http.Handler, error) {
	if len(token) < 32 || strings.ContainsAny(token, " \r\n\t") {
		return nil, errors.New("a per-world bearer token of at least 32 characters is required")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /list", s.listHTTP)
	mux.HandleFunc("GET /contents", s.readHTTP)
	mux.HandleFunc("POST /write", s.writeHTTP)
	mux.HandleFunc("POST /create-directory", s.mkdirHTTP)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		respondError(w, http.StatusNotImplemented, "File operation not supported.")
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		auth := r.Header.Values("Authorization")
		if len(auth) != 1 || subtle.ConstantTimeCompare([]byte(auth[0]), []byte("Bearer "+token)) != 1 {
			respondError(w, http.StatusUnauthorized, "File authentication required.")
			return
		}
		mux.ServeHTTP(w, r)
	}), nil
}

func (s *Store) listHTTP(w http.ResponseWriter, r *http.Request) {
	files, err := s.List(r.URL.Query().Get("directory"))
	if err != nil {
		fileError(w, err)
		return
	}
	entries := make([]entry, 0, len(files))
	for _, file := range files {
		media := mime.TypeByExtension(path.Ext(file.Name()))
		if media == "" {
			media = "application/octet-stream"
		}
		if file.IsDir() {
			media = "inode/directory"
		}
		entries = append(entries, entry{Name: file.Name(), Modified: file.ModTime(), Created: file.ModTime(), Mode: file.Mode().String(), ModeBits: strconv.FormatUint(uint64(file.Mode().Perm()), 8), Size: file.Size(), Directory: file.IsDir(), File: file.Mode().IsRegular(), MIME: media})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(entries)
}

func (s *Store) readHTTP(w http.ResponseWriter, r *http.Request) {
	f, err := s.OpenFile(r.URL.Query().Get("file"))
	if err != nil {
		fileError(w, err)
		return
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, MaxFileBytes+1))
	if err != nil {
		fileError(w, err)
		return
	}
	if int64(len(data)) > MaxFileBytes {
		respondError(w, http.StatusRequestEntityTooLarge, "File exceeds read limit.")
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write(data)
}

func (s *Store) writeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength > MaxFileBytes {
		respondError(w, http.StatusRequestEntityTooLarge, "File exceeds write limit.")
		return
	}
	if err := s.Write(r.URL.Query().Get("file"), http.MaxBytesReader(w, r.Body, MaxFileBytes)); err != nil {
		fileError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Store) mkdirHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct{ Name, Path string }
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&body) != nil || decoder.Decode(new(any)) != io.EOF {
		fileError(w, fs.ErrInvalid)
		return
	}
	base, err := validPath(body.Path)
	if err != nil || body.Name == "" || body.Name == "." || body.Name == ".." || strings.Contains(body.Name, "/") {
		fileError(w, fs.ErrInvalid)
		return
	}
	if err = s.Mkdir(path.Join(base, body.Name)); err != nil {
		fileError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func fileError(w http.ResponseWriter, err error) {
	var sizeErr *http.MaxBytesError
	switch {
	case errors.As(err, &sizeErr):
		respondError(w, http.StatusRequestEntityTooLarge, "File exceeds write limit.")
	case errors.Is(err, fs.ErrNotExist):
		respondError(w, http.StatusNotFound, "File not found.")
	case errors.Is(err, fs.ErrExist):
		respondError(w, http.StatusConflict, "Path already exists.")
	default:
		respondError(w, http.StatusBadRequest, "File operation could not be completed.")
	}
}
func respondError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}
