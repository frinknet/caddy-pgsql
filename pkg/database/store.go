package database

import (
	"context"
	"database/sql"
	"fmt"
	"runtime"
	"time"
)

type OpenConfig struct {
	DSN      string
	ReadOnly bool
}

var connMaxIdleTime = 60 * time.Second

func OpenDB(ctx context.Context, cfg OpenConfig) (*sql.DB, error) {
	db, err := sql.Open("pgx", cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("pgsql: open: %w", err)
	}

	n := runtime.NumCPU()
	if n > 8 {
		n = 8
	}
	n = n*2 + 1
	db.SetMaxOpenConns(n)
	db.SetMaxIdleConns(n)
	db.SetConnMaxLifetime(0)
	db.SetConnMaxIdleTime(connMaxIdleTime)

	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("pgsql: ping: %w", err)
	}
	return db, nil
}

type Profile struct {
	CacheTTL time.Duration
	CacheMax int
	Timeout  time.Duration
	ReadOnly bool
}

func (p Profile) deadline(ctx context.Context) (context.Context, context.CancelFunc) {
	if p.Timeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, p.Timeout)
}

type Table struct {
	Schema, Name string
	View         bool
	Columns      []string
	ForeignKeys  []string
}

type BatchResult struct {
	Affected int64
	HasRows  bool
	Rows     []map[string]any
}

type ScanRowsResult struct {
	Rows []map[string]any
	Err  error
}

// rowScanner is the minimal interface needed to scan rows.
type rowScanner interface {
	Columns() ([]string, error)
	Next() bool
	Scan(dest ...any) error
	Err() error
	Close() error
}

// ScanRows scans all rows from a rowScanner result.
func ScanRows(rows rowScanner) ([]map[string]any, error) {
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for rows.Next() {
		raw := make([]any, len(cols))
		dest := make([]any, len(cols))
		for i := range raw {
			dest[i] = &raw[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		row := map[string]any{}
		for i, c := range cols {
			row[c] = raw[i]
		}
		out = append(out, row)
	}
	return out, rows.Err()
}
