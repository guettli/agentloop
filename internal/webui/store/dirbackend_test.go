package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// The directory backend: the pre-config-DB layout of the Web UI store, one
// JSON file per record under <dir>/<kind>/<key>.json. Production keeps the
// store in the config DB (agentloop#1516 C3); this lives on only so the
// package tests can run every Store operation against plain files, and so
// MigrateDir tests can build an old-layout directory.

// New returns a Store on the directory layout rooted at dir.
func New(dir string, opts ...Option) *Store {
	return NewWithBackend(dirBackend{dir: dir}, opts...)
}

// Dir returns the root of a directory-backed store.
func (s *Store) Dir() string { return s.b.(dirBackend).dir }

// dirBackend is the original file layout: <dir>/<kind>/<key>.json, written
// atomically (temp file + rename) with mode 0600.
type dirBackend struct{ dir string }

func (d dirBackend) path(kind, key string) (string, error) {
	// Keys reach this from request input (session and challenge cookies are
	// hashed first, but usernames and ids are not everywhere): never let one
	// name a file outside its kind directory.
	if key == "" || key == "." || key == ".." || strings.ContainsAny(key, `/\`) || strings.Contains(key, "..") {
		return "", fmt.Errorf("store: invalid record key %q", key)
	}
	return filepath.Join(d.dir, kind, key+".json"), nil
}

func (d dirBackend) Get(kind, key string) ([]byte, bool, error) {
	path, err := d.path(kind, key)
	if err != nil {
		return nil, false, err
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return b, true, nil
}

func (d dirBackend) Put(kind, key string, data []byte) error {
	path, err := d.path(kind, key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (d dirBackend) Delete(kind, key string) (bool, error) {
	path, err := d.path(kind, key)
	if err != nil {
		return false, err
	}
	err = os.Remove(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (d dirBackend) List(kind string) ([]Object, error) {
	return listDir(filepath.Join(d.dir, kind))
}

func (d dirBackend) Ping() error {
	_, err := os.Stat(d.dir)
	return err
}
