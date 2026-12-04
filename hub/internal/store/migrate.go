package store

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

type migration struct {
	version int
	sql     string
}

// migrations returns the embedded migrations, numbered 1, 2, 3, … by file name.
func migrations() ([]migration, error) {
	entries, err := fs.ReadDir(migrationFiles, "migrations")
	if err != nil {
		return nil, err
	}
	var ms []migration
	for i, e := range entries {
		var v int
		if _, err := fmt.Sscanf(e.Name(), "%04d_", &v); err != nil || v != i+1 {
			return nil, fmt.Errorf("migration %s is out of sequence", e.Name())
		}
		b, err := migrationFiles.ReadFile("migrations/" + e.Name())
		if err != nil {
			return nil, err
		}
		ms = append(ms, migration{version: v, sql: string(b)})
	}
	return ms, nil
}

// migrate brings db to the last migration. backup runs before an existing
// schema changes.
func migrate(ctx context.Context, db *sql.DB, ms []migration, backup func(context.Context, int) error) error {
	cur, err := userVersion(ctx, db)
	if err != nil {
		return err
	}
	switch latest := len(ms); {
	case cur > latest:
		return fmt.Errorf("database schema v%d is newer than this hub (v%d)", cur, latest)
	case cur == latest:
		return nil
	case cur > 0:
		if err := backup(ctx, cur); err != nil {
			return fmt.Errorf("backup before migrating: %w", err)
		}
	}
	for _, m := range ms[cur:] {
		if err := apply(ctx, db, m); err != nil {
			return fmt.Errorf("migration %d: %w", m.version, err)
		}
	}
	return nil
}

func apply(ctx context.Context, db *sql.DB, m migration) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Read again under the write lock, in case another hub process migrated first.
	v, err := userVersion(ctx, tx)
	if err != nil {
		return err
	}
	if v >= m.version {
		return nil
	}
	if v != m.version-1 {
		return fmt.Errorf("schema is at v%d", v)
	}
	if _, err := tx.ExecContext(ctx, m.sql); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", m.version)); err != nil {
		return err
	}
	return tx.Commit()
}
