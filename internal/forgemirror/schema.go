package forgemirror

import (
	"database/sql"
	"embed"
	"fmt"
	"sort"
	"strings"
)

// schemaFS holds the numbered migration files. Each file is named
// schema_vN.sql and contains the DDL that moves the database from version N-1
// to version N. They are applied in ascending order inside a single
// transaction at Open time.
//
//go:embed schema_v1.sql schema_v2.sql schema_v3.sql schema_v4.sql schema_v5.sql schema_v6.sql schema_v7.sql schema_v8.sql
var schemaFS embed.FS

// currentSchemaVersion is the schema version this binary expects. A database
// file whose meta_schema.version is higher than this is a fatal error: the
// binary is older than the file and must not run migrations it does not
// understand (no downgrades).
const currentSchemaVersion = 8

// migrate brings db up to currentSchemaVersion. It reads the stored version
// from meta_schema (treating a missing table as version 0), then applies every
// schema_vN.sql with N greater than the stored version, in order, inside one
// transaction. A stored version newer than currentSchemaVersion is fatal.
func migrate(db *sql.DB) error {
	have, err := storedVersion(db)
	if err != nil {
		return err
	}
	if have > currentSchemaVersion {
		return fmt.Errorf("forgemirror: db schema version %d is newer than this binary supports (%d); roll forward, not back", have, currentSchemaVersion)
	}
	if have == currentSchemaVersion {
		return nil
	}

	steps, err := migrationSteps()
	if err != nil {
		return err
	}

	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("forgemirror: begin migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, step := range steps {
		if step.version <= have {
			continue
		}
		if _, err := tx.Exec(step.sql); err != nil {
			return fmt.Errorf("forgemirror: apply schema v%d: %w", step.version, err)
		}
	}
	if _, err := tx.Exec(`DELETE FROM meta_schema`); err != nil {
		return fmt.Errorf("forgemirror: reset meta_schema: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO meta_schema (version) VALUES (?)`, currentSchemaVersion); err != nil {
		return fmt.Errorf("forgemirror: record schema version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("forgemirror: commit migration: %w", err)
	}
	return nil
}

// storedVersion reads meta_schema.version. A missing meta_schema table means
// the database has never been migrated and is treated as version 0.
func storedVersion(db *sql.DB) (int, error) {
	var name string
	err := db.QueryRow(
		`SELECT name FROM sqlite_master WHERE type='table' AND name='meta_schema'`,
	).Scan(&name)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("forgemirror: probe meta_schema: %w", err)
	}
	var v int
	err = db.QueryRow(`SELECT version FROM meta_schema LIMIT 1`).Scan(&v)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("forgemirror: read schema version: %w", err)
	}
	return v, nil
}

type migrationStep struct {
	version int
	sql     string
}

// migrationSteps reads every embedded schema_vN.sql and returns them sorted by
// N ascending.
func migrationSteps() ([]migrationStep, error) {
	entries, err := schemaFS.ReadDir(".")
	if err != nil {
		return nil, fmt.Errorf("forgemirror: read embedded schema: %w", err)
	}
	var steps []migrationStep
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "schema_v") || !strings.HasSuffix(name, ".sql") {
			continue
		}
		var v int
		if _, err := fmt.Sscanf(name, "schema_v%d.sql", &v); err != nil {
			return nil, fmt.Errorf("forgemirror: malformed schema filename %q: %w", name, err)
		}
		b, err := schemaFS.ReadFile(name)
		if err != nil {
			return nil, fmt.Errorf("forgemirror: read %s: %w", name, err)
		}
		steps = append(steps, migrationStep{version: v, sql: string(b)})
	}
	sort.Slice(steps, func(i, j int) bool { return steps[i].version < steps[j].version })
	return steps, nil
}
