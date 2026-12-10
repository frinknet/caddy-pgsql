package database

import (
	"context"
	"database/sql"
	"fmt"
	"runtime"
	"sync"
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
	CacheTTL        time.Duration
	CacheMax        int
	Timeout         time.Duration
	ReadOnly        bool
	PoolMaxOpen     int
	PoolMaxIdle     int
	PoolMaxLifetime time.Duration
	SyncCommit      bool // when false, sets synchronous_commit = off for faster writes
	// NotifyChannel is the LISTEN/NOTIFY channel used for cache invalidation
	// from external writers. Defaults to DefaultNotifyChannel when empty.
	// Listening starts automatically whenever the cluster is open.
	NotifyChannel string
	// AutoNotify creates PostgreSQL triggers on every base table that emit
	// NOTIFY on INSERT/UPDATE/DELETE, so external writers invalidate cached
	// reads without manually emitting NOTIFY. Opt-in: creating triggers is
	// DDL and should be deliberate.
	AutoNotify bool
}

const DefaultNotifyChannel = "pgsql_cache_invalidate"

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

// scanBuf holds reusable scan buffers to reduce per-row allocations.
type scanBuf struct {
	raw  []any
	dest []any
}

var scanBufPool = sync.Pool{
	New: func() any {
		return &scanBuf{}
	},
}

// ScanRows scans all rows from a rowScanner result.
func ScanRows(rows rowScanner) ([]map[string]any, error) {
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	ncols := len(cols)

	buf := scanBufPool.Get().(*scanBuf)
	defer scanBufPool.Put(buf)

	// Grow buffers if needed
	if cap(buf.raw) < ncols {
		buf.raw = make([]any, ncols)
		buf.dest = make([]any, ncols)
	}
	raw := buf.raw[:ncols]
	dest := buf.dest[:ncols]
	for i := range raw {
		dest[i] = &raw[i]
	}

	var out []map[string]any
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		row := make(map[string]any, ncols)
		for i, c := range cols {
			// database/sql drivers may hand back a []byte that aliases a
			// reused read buffer; copy it so each row owns its value.
			if v, ok := raw[i].([]byte); ok {
				row[c] = append([]byte(nil), v...)
			} else {
				row[c] = raw[i]
			}
		}
		out = append(out, row)
	}
	return out, rows.Err()
}
