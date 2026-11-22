package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Backend is where the Store keeps its records. Each record is one JSON
// document, addressed by a kind (the record type: users, sessions, tokens, …)
// and a key within that kind (a username, a session token, a token id). The
// Store does all encoding, validation and locking; a Backend only moves bytes.
//
// Two implementations exist: the historical directory layout (New, one file per
// record under <dir>/<kind>/<key>.json) and the config DB
// (configdb.Store.WebUIBackend), which the daemon uses so the Web UI state is
// replicated by Litestream together with the rest of the config (agentloop#1516
// C3: users, passkeys and tokens used to be JSON files nothing backed up).
type Backend interface {
	// Get returns the record, or ok=false when it does not exist.
	Get(kind, key string) (data []byte, ok bool, err error)
	// Put creates or replaces the record.
	Put(kind, key string, data []byte) error
	// Delete removes the record and reports whether it existed.
	Delete(kind, key string) (existed bool, err error)
	// List returns every record of kind, sorted by key.
	List(kind string) ([]Object, error)
	// Ping reports whether the backend is usable (the readiness probe).
	Ping() error
}

// Object is one record returned by Backend.List.
type Object struct {
	Key  string
	Data []byte
}

// Record kinds. The values are the historical sub-directory names, so the
// directory backend keeps its on-disk layout and MigrateDir can map a
// directory straight to a kind.
const (
	kindUsers     = "users"
	kindPending   = "pending"
	kindSessions  = "sessions"
	kindTransient = "transient"
	kindTokens    = "tokens"
	kindSSHKeys   = "ssh-keys"
	kindForge     = "forge"
)

// allKinds is every record kind, for MigrateDir.
var allKinds = []string{kindUsers, kindPending, kindSessions, kindTransient, kindTokens, kindSSHKeys, kindForge}

// dirBackend is the original file layout: <dir>/<kind>/<key>.json, written
// atomically (temp file + rename) with mode 0600.
type dirBackend struct{ dir string }

func (d dirBackend) path(kind, key string) string {
	return filepath.Join(d.dir, kind, key+".json")
}

func (d dirBackend) Get(kind, key string) ([]byte, bool, error) {
	b, err := os.ReadFile(d.path(kind, key))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return b, true, nil
}

func (d dirBackend) Put(kind, key string, data []byte) error {
	path := d.path(kind, key)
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
	err := os.Remove(d.path(kind, key))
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

// listDir reads every <key>.json in dir, sorted by key. A missing dir is an
// empty list. Unreadable files are skipped, like the original loops did.
func listDir(dir string) ([]Object, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Object
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		out = append(out, Object{Key: strings.TrimSuffix(e.Name(), ".json"), Data: b})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// getJSON decodes the record into v; ok=false when it does not exist.
func (s *Store) getJSON(kind, key string, v any) (bool, error) {
	b, ok, err := s.b.Get(kind, key)
	if err != nil || !ok {
		return ok, err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return false, fmt.Errorf("parse %s/%s: %w", kind, key, err)
	}
	return true, nil
}

// putJSON encodes v and stores it as the record.
func (s *Store) putJSON(kind, key string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return s.b.Put(kind, key, b)
}

// MigrateDir copies the records of a directory-layout store (the pre-config-DB
// <data>/webui) into b and then renames the directory to
// <dir>.migrated-<stamp>, which is kept as a backup and never read again. It is
// idempotent: a record already present in b is left alone, so a migration
// interrupted before the rename simply completes on the next start. A missing
// dir is a no-op. It returns how many records were copied.
func MigrateDir(dir string, b Backend, stamp string) (int, error) {
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	n := 0
	for _, kind := range allKinds {
		objs, err := listDir(filepath.Join(dir, kind))
		if err != nil {
			return n, fmt.Errorf("migrate %s: %w", kind, err)
		}
		for _, o := range objs {
			if !json.Valid(o.Data) {
				return n, fmt.Errorf("migrate %s/%s: not valid JSON", kind, o.Key)
			}
			if _, ok, err := b.Get(kind, o.Key); err != nil {
				return n, err
			} else if ok {
				continue
			}
			if err := b.Put(kind, o.Key, o.Data); err != nil {
				return n, fmt.Errorf("migrate %s/%s: %w", kind, o.Key, err)
			}
			n++
		}
	}
	if err := os.Rename(dir, dir+".migrated-"+stamp); err != nil {
		return n, fmt.Errorf("migrate: keep %s as backup: %w", dir, err)
	}
	return n, nil
}
