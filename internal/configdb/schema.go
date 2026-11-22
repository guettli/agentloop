package configdb

import (
	"database/sql"
	"embed"
	"fmt"
	"sort"
	"strings"
)

// schemaFS holds the numbered migration files. Each file is named
// schema_vN.sql and contains the DDL that moves the database from version
// N-1 to version N. They are applied in ascending order inside a single
// transaction at Open time. This mirrors internal/forgemirror's migration
// layout so the two stores stay operationally identical.
//
//go:embed schema_v1.sql schema_v2.sql schema_v3.sql schema_v4.sql schema_v5.sql schema_v6.sql schema_v7.sql schema_v8.sql schema_v9.sql schema_v10.sql schema_v11.sql schema_v12.sql schema_v13.sql schema_v14.sql schema_v15.sql
var schemaFS embed.FS

// currentSchemaVersion is the schema version this binary expects. A database
// file whose recorded version is higher than this is a fatal error: the
// binary is older than the file and must not run migrations it does not
// understand (no downgrades).
const currentSchemaVersion = 15

// migrate brings db up to currentSchemaVersion. It reads the stored version
// from schema_migration (treating a missing table as version 0), then
// applies every schema_vN.sql with N greater than the stored version, in
// order, inside one transaction. A stored version newer than
// currentSchemaVersion is fatal. The transaction also refreshes PRAGMA
// user_version so `sqlite3 config.db 'PRAGMA user_version'` shows the same
// number without needing to SELECT from schema_migration.
func migrate(db *sql.DB) error {
	have, err := storedVersion(db)
	if err != nil {
		return err
	}
	if have > currentSchemaVersion {
		return fmt.Errorf("configdb: db schema version %d is newer than this binary supports (%d); roll forward, not back", have, currentSchemaVersion)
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
		return fmt.Errorf("configdb: begin migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, step := range steps {
		if step.version <= have {
			continue
		}
		if _, err := tx.Exec(step.sql); err != nil {
			return fmt.Errorf("configdb: apply schema v%d: %w", step.version, err)
		}
	}
	if _, err := tx.Exec(`DELETE FROM schema_migration`); err != nil {
		return fmt.Errorf("configdb: reset schema_migration: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO schema_migration (version) VALUES (?)`, currentSchemaVersion); err != nil {
		return fmt.Errorf("configdb: record schema version: %w", err)
	}
	// user_version is a PRAGMA (not a bound-parameter statement) so it must
	// be inlined; currentSchemaVersion is an untainted int constant so there
	// is no injection surface here.
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, currentSchemaVersion)); err != nil {
		return fmt.Errorf("configdb: set user_version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("configdb: commit migration: %w", err)
	}
	return nil
}

// storedVersion reads schema_migration.version. A missing schema_migration
// table means the database has never been migrated and is treated as
// version 0.
func storedVersion(db *sql.DB) (int, error) {
	var name string
	err := db.QueryRow(
		`SELECT name FROM sqlite_master WHERE type='table' AND name='schema_migration'`,
	).Scan(&name)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("configdb: probe schema_migration: %w", err)
	}
	var v int
	err = db.QueryRow(`SELECT version FROM schema_migration LIMIT 1`).Scan(&v)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("configdb: read schema version: %w", err)
	}
	return v, nil
}

type migrationStep struct {
	version int
	sql     string
}

// migrationSteps reads every embedded schema_vN.sql and returns them sorted
// by N ascending.
func migrationSteps() ([]migrationStep, error) {
	entries, err := schemaFS.ReadDir(".")
	if err != nil {
		return nil, fmt.Errorf("configdb: read embedded schema: %w", err)
	}
	var steps []migrationStep
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "schema_v") || !strings.HasSuffix(name, ".sql") {
			continue
		}
		var v int
		if _, err := fmt.Sscanf(name, "schema_v%d.sql", &v); err != nil {
			return nil, fmt.Errorf("configdb: malformed schema filename %q: %w", name, err)
		}
		b, err := schemaFS.ReadFile(name)
		if err != nil {
			return nil, fmt.Errorf("configdb: read %s: %w", name, err)
		}
		steps = append(steps, migrationStep{version: v, sql: string(b)})
	}
	sort.Slice(steps, func(i, j int) bool { return steps[i].version < steps[j].version })
	return steps, nil
}
