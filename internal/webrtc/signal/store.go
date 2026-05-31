package signal

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

// FileStore is a ClaimStore backed by a single JSON file mapping id -> token
// hash. Writes rewrite the whole file under a mutex; the claim set is tiny so
// this stays simple and correct rather than clever.
type FileStore struct {
	path string
	mu   sync.Mutex
}

// NewFileStore returns a FileStore persisting to path. The file is created
// lazily on the first Save.
func NewFileStore(path string) *FileStore { return &FileStore{path: path} }

// Load reads the persisted claims. A missing file is not an error (no claims
// yet).
func (s *FileStore) Load() (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("signal: load claims: %w", err)
	}
	m := map[string]string{}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("signal: parse claims %q: %w", s.path, err)
	}
	return m, nil
}

// Save records id -> tokenHash, merging with the existing file.
func (s *FileStore) Save(id, tokenHash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := map[string]string{}
	b, err := os.ReadFile(s.path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("signal: read claims: %w", err)
	}
	if err == nil {
		if err := json.Unmarshal(b, &m); err != nil {
			return fmt.Errorf("signal: parse claims %q: %w", s.path, err)
		}
	}
	m[id] = tokenHash
	out, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if dir := filepath.Dir(s.path); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("signal: mkdir for claims: %w", err)
		}
	}
	if err := os.WriteFile(s.path, out, 0o600); err != nil {
		return fmt.Errorf("signal: write claims: %w", err)
	}
	return nil
}
