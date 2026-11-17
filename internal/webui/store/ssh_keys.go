package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// MaxSSHKeys caps how many public keys one user can store. The keys of a
// workspace's owner travel in the SandboxClaim's env (agentloop#1516 B2), so
// the list has to stay small.
const MaxSSHKeys = 20

// SSHKey is one public key a user uploaded for logging in to their IDE
// workspaces.
type SSHKey struct {
	// ID is the fingerprint's hash in URL-safe base64, for API paths.
	ID string `json:"id"`
	// Fingerprint is the SHA256 fingerprint (ssh-keygen -l); it identifies the
	// key in the API.
	Fingerprint string `json:"fingerprint"`
	// AuthorizedKey is the key as one authorized_keys line, without options:
	// "<type> <base64> [comment]".
	AuthorizedKey string    `json:"authorizedKey"`
	Comment       string    `json:"comment,omitempty"`
	AddedAt       time.Time `json:"addedAt"`
}

// ErrInvalidSSHKey is returned for text that is not one plain public key.
var ErrInvalidSSHKey = errors.New("not an OpenSSH public key")

// ErrSSHKeyExists is returned when the user already stored the key.
var ErrSSHKeyExists = errors.New("this key is already stored")

// ErrTooManySSHKeys is returned when the user already stores MaxSSHKeys keys.
var ErrTooManySSHKeys = fmt.Errorf("at most %d SSH keys per user", MaxSSHKeys)

// ParseSSHKey parses one public key in authorized_keys format. Options
// (command=, from=, ...) are rejected: the key goes into a workspace's
// authorized_keys as is, and a user must not set sshd options there.
func ParseSSHKey(text string, now time.Time) (*SSHKey, error) {
	text = strings.TrimSpace(text)
	if text == "" || strings.ContainsAny(text, "\r\n") {
		return nil, fmt.Errorf("%w: give exactly one key line", ErrInvalidSSHKey)
	}
	pub, comment, options, rest, err := ssh.ParseAuthorizedKey([]byte(text))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidSSHKey, err)
	}
	if len(options) > 0 || len(rest) > 0 {
		return nil, fmt.Errorf("%w: options such as command= are not allowed", ErrInvalidSSHKey)
	}
	// Only printable ASCII in the comment: it ends up in a workspace's
	// authorized_keys and in the Web UI.
	comment = strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e {
			return -1
		}
		return r
	}, comment)
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
	if comment != "" {
		line += " " + comment
	}
	fp := ssh.FingerprintSHA256(pub)
	return &SSHKey{
		ID:            strings.NewReplacer("+", "-", "/", "_").Replace(strings.TrimPrefix(fp, "SHA256:")),
		Fingerprint:   fp,
		AuthorizedKey: line,
		Comment:       comment,
		AddedAt:       now.UTC(),
	}, nil
}

type sshKeyFile struct {
	Keys []SSHKey `json:"keys"`
}

func (s *Store) sshKeysPath(username string) string {
	return filepath.Join(s.dir, "ssh-keys", username+".json")
}

// ListSSHKeys returns username's keys, oldest first.
func (s *Store) ListSSHKeys(username string) ([]SSHKey, error) {
	if err := ValidateUsername(username); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var f sshKeyFile
	if _, err := readJSON(s.sshKeysPath(username), &f); err != nil {
		return nil, err
	}
	return f.Keys, nil
}

// AddSSHKey stores key for username.
func (s *Store) AddSSHKey(username string, key SSHKey) error {
	if err := ValidateUsername(username); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path := s.sshKeysPath(username)
	var f sshKeyFile
	if _, err := readJSON(path, &f); err != nil {
		return err
	}
	for _, k := range f.Keys {
		if k.Fingerprint == key.Fingerprint {
			return ErrSSHKeyExists
		}
	}
	if len(f.Keys) >= MaxSSHKeys {
		return ErrTooManySSHKeys
	}
	f.Keys = append(f.Keys, key)
	return writeJSON(path, &f)
}

// DeleteSSHKey removes username's key with id and reports whether there was
// one.
func (s *Store) DeleteSSHKey(username, id string) (bool, error) {
	if err := ValidateUsername(username); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path := s.sshKeysPath(username)
	var f sshKeyFile
	if _, err := readJSON(path, &f); err != nil {
		return false, err
	}
	kept := f.Keys[:0]
	for _, k := range f.Keys {
		if k.ID != id {
			kept = append(kept, k)
		}
	}
	if len(kept) == len(f.Keys) {
		return false, nil
	}
	f.Keys = kept
	return true, writeJSON(path, &f)
}
