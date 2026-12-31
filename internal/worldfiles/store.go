// Package worldfiles implements bounded file access inside a single game world.
package worldfiles

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

const MaxFileBytes int64 = 8 << 20
const maxEntries = 2048
const tempPrefix = ".pelican-write-"

// Store owns a directory handle, never an ambient filesystem path.
type Store struct {
	root   *os.Root
	writes sync.Mutex
}

func Open(dir string) (*Store, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &Store{root: root}, nil
}
func (s *Store) Close() error { return s.root.Close() }

func validPath(raw string) (string, error) {
	if len(raw) > 1024 || !utf8.ValidString(raw) || strings.Contains(raw, "\\") || strings.ContainsFunc(raw, unicode.IsControl) {
		return "", fs.ErrInvalid
	}
	raw = strings.TrimPrefix(raw, "/")
	if raw == "" || raw == "." {
		return ".", nil
	}
	for part := range strings.SplitSeq(raw, "/") {
		if part == ".." || part == "." || part == "" || strings.HasPrefix(part, tempPrefix) {
			return "", fs.ErrInvalid
		}
	}
	if !fs.ValidPath(raw) {
		return "", fs.ErrInvalid
	}
	return raw, nil
}

func (s *Store) Stat(raw string) (fs.FileInfo, error) {
	name, err := validPath(raw)
	if err != nil {
		return nil, err
	}
	info, err := s.root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return nil, fs.ErrPermission
	}
	return info, nil
}

func (s *Store) List(raw string) ([]fs.FileInfo, error) {
	name, err := validPath(raw)
	if err != nil {
		return nil, err
	}
	info, err := s.Stat(raw)
	if err != nil || !info.IsDir() {
		return nil, fs.ErrInvalid
	}
	file, err := s.root.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	entries, err := file.Readdir(maxEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(entries) > maxEntries {
		return nil, errors.New("directory listing exceeds limit")
	}
	out := entries[:0]
	for _, entry := range entries {
		if _, err := validPath(entry.Name()); err == nil && (entry.IsDir() || entry.Mode().IsRegular()) {
			out = append(out, entry)
		}
	}
	return out, nil
}

func (s *Store) OpenFile(raw string) (*os.File, error) {
	name, err := validPath(raw)
	if err != nil || name == "." {
		return nil, fs.ErrInvalid
	}
	info, err := s.Stat(raw)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fs.ErrPermission
	}
	file, err := s.root.Open(name)
	if err != nil {
		return nil, err
	}
	actual, err := file.Stat()
	if err != nil || !actual.Mode().IsRegular() || !os.SameFile(info, actual) {
		_ = file.Close()
		return nil, fs.ErrPermission
	}
	return file, nil
}

// Write stages a bounded replacement in the same directory before renaming it.
// Existing special files, directories and final-component symlinks are not writable.
func (s *Store) Write(raw string, body io.Reader) error {
	name, err := validPath(raw)
	if err != nil || name == "." {
		return fs.ErrInvalid
	}
	s.writes.Lock()
	defer s.writes.Unlock()
	mode := fs.FileMode(0640)
	if current, err := s.root.Lstat(name); err == nil {
		if !current.Mode().IsRegular() {
			return fs.ErrPermission
		}
		mode = current.Mode().Perm() & 0660
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	nonce := make([]byte, 16)
	rand.Read(nonce)
	temp := path.Join(path.Dir(name), tempPrefix+hex.EncodeToString(nonce))
	file, err := s.root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	defer func() { _ = s.root.Remove(temp) }()
	n, copyErr := io.Copy(file, io.LimitReader(body, MaxFileBytes+1))
	if copyErr == nil && n <= MaxFileBytes {
		copyErr = file.Sync()
	}
	closeErr := file.Close()
	if n > MaxFileBytes {
		return errors.New("file exceeds write limit")
	}
	if err = errors.Join(copyErr, closeErr); err != nil {
		return err
	}
	return s.root.Rename(temp, name)
}

func (s *Store) Mkdir(raw string) error {
	name, err := validPath(raw)
	if err != nil || name == "." {
		return fs.ErrInvalid
	}
	return s.root.Mkdir(name, 0750)
}
