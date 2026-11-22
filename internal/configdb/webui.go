package configdb

import (
	"database/sql"
	"errors"
	"fmt"
)

// WebUIObject is one row of webui_object: a Web UI store record (see
// schema_v15.sql). The Web UI store owns the meaning of kind, key and data.
type WebUIObject struct {
	Key  string
	Data []byte
}

// WebUIGet returns the record (kind, key), or ok=false when there is none.
func (s *Store) WebUIGet(kind, key string) ([]byte, bool, error) {
	var data []byte
	err := s.read.QueryRow(`SELECT data FROM webui_object WHERE kind = ? AND key = ?`, kind, key).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("configdb: get webui %s/%s: %w", kind, key, err)
	}
	return data, true, nil
}

// WebUIPut creates or replaces the record (kind, key).
func (s *Store) WebUIPut(kind, key string, data []byte) error {
	if _, err := s.write.Exec(
		`INSERT INTO webui_object (kind, key, data) VALUES (?, ?, ?)
		 ON CONFLICT (kind, key) DO UPDATE SET data = excluded.data`,
		kind, key, data); err != nil {
		return fmt.Errorf("configdb: put webui %s/%s: %w", kind, key, err)
	}
	return nil
}

// WebUIDelete removes the record (kind, key) and reports whether it existed.
func (s *Store) WebUIDelete(kind, key string) (bool, error) {
	res, err := s.write.Exec(`DELETE FROM webui_object WHERE kind = ? AND key = ?`, kind, key)
	if err != nil {
		return false, fmt.Errorf("configdb: delete webui %s/%s: %w", kind, key, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("configdb: delete webui %s/%s: %w", kind, key, err)
	}
	return n > 0, nil
}

// WebUIList returns every record of kind, sorted by key.
func (s *Store) WebUIList(kind string) ([]WebUIObject, error) {
	rows, err := s.read.Query(`SELECT key, data FROM webui_object WHERE kind = ? ORDER BY key`, kind)
	if err != nil {
		return nil, fmt.Errorf("configdb: list webui %s: %w", kind, err)
	}
	defer func() { _ = rows.Close() }()
	var out []WebUIObject
	for rows.Next() {
		var o WebUIObject
		if err := rows.Scan(&o.Key, &o.Data); err != nil {
			return nil, fmt.Errorf("configdb: list webui %s: %w", kind, err)
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("configdb: list webui %s: %w", kind, err)
	}
	return out, nil
}
