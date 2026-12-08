package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"

	_ "github.com/jackc/pgx/v5/stdlib"
)

// Cluster is the engine: one pool whose connections carry every declared
// database (schema). Reads run on the pool, so any query may join across
// schemas. Writes are routed to the schema's batcher and bump the generation
// counter.
type Cluster struct {
	anchor  *sql.DB
	profile Profile

	mu       sync.Mutex
	writable map[string]bool

	gens    map[string]*atomic.Uint64
	anon    atomic.Uint64

	closed atomic.Bool
}

// NewCluster creates a new Cluster with the given profile.
func NewCluster(profile Profile) *Cluster {
	return &Cluster{
		profile:  profile,
		writable: map[string]bool{},
		gens:     map[string]*atomic.Uint64{},
	}
}

// Open the anchor SQL connection and configure the pool.
func (c *Cluster) OpenAnchor(ctx context.Context, dsn string) error {
	anchor, err := sql.Open("pgx", dsn)
	if err != nil {
		return fmt.Errorf("pgsql: open: %w", err)
	}

	if err := anchor.PingContext(ctx); err != nil {
		anchor.Close()
		return fmt.Errorf("pgsql: ping: %w", err)
	}

	c.anchor = anchor

	// Set pool sizes
	n := runtime.NumCPU()
	if n > 8 {
		n = 8
	}
	n = n*2 + 1
	c.anchor.SetMaxOpenConns(n)
	c.anchor.SetMaxIdleConns(n)
	c.anchor.SetConnMaxLifetime(0)

	return nil
}

// QueryDirect runs the SQL statement directly on the pool without caching.
func (c *Cluster) QueryDirect(ctx context.Context, sqlText string, args []any) ([]map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, c.profile.Timeout)
	defer cancel()

	rows, err := c.anchor.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return nil, fmt.Errorf("pgsql: query: %w", err)
	}
	defer rows.Close()

	return ScanRows(rows)
}

// QueryCached runs the SQL statement with optional caching.
func (c *Cluster) QueryCached(ctx context.Context, sqlText string, args []any) ([]map[string]any, error) {
	// For now, QueryCached delegates to QueryDirect (caching can be added later)
	return c.QueryDirect(ctx, sqlText, args)
}

// QueryStream opens rows with the deadline; the caller owns Close and the returned cancel.
func (c *Cluster) QueryStream(ctx context.Context, sqlText string, args []any) (*sql.Rows, context.CancelFunc, error) {
	ctx, cancel := context.WithTimeout(ctx, c.profile.Timeout)
	rows, err := c.anchor.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return nil, cancel, fmt.Errorf("pgsql: querystream: %w", err)
	}
	return rows, cancel, nil
}

// WriteStmt runs a write statement against the pool and bumps the generation counter.
func (c *Cluster) WriteStmt(ctx context.Context, schema, sqlText string, args []any, returnsRows bool) (*BatchResult, error) {
	// Check readonly
	if c.profile.ReadOnly {
		return nil, errors.New("pgsql: cluster is readonly")
	}

	// Apply timeout
	ctx, cancel := context.WithTimeout(ctx, c.profile.Timeout)
	defer cancel()

	// Execute the statement
	if returnsRows {
		rows, err := c.anchor.QueryContext(ctx, sqlText, args...)
		if err != nil {
			return nil, fmt.Errorf("pgsql: write query: %w", err)
		}
		defer rows.Close()
		rowsData, err := ScanRows(rows)
		if err != nil {
			return nil, fmt.Errorf("pgsql: write query scan: %w", err)
		}
		return &BatchResult{Affected: 0, HasRows: true, Rows: rowsData}, nil
	}

	_, err := c.anchor.ExecContext(ctx, sqlText, args...)
	if err != nil {
		return nil, fmt.Errorf("pgsql: write exec: %w", err)
	}

	// Bump generation counter
	c.bumpGen(schema)

	return &BatchResult{Affected: 0, HasRows: false}, nil
}

// GenFor returns the generation counter of a schema, creating one on demand.
func (c *Cluster) GenFor(schema string) *atomic.Uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if g, ok := c.gens[schema]; ok {
		return g
	}
	g := new(atomic.Uint64)
	c.gens[schema] = g
	return g
}

// Gen returns the cluster-wide anon generation counter.
func (c *Cluster) Gen() uint64 {
	return c.anon.Load()
}

// foldGens folds the generations of every named schema into one hash for cache keys.
func (c *Cluster) foldGens(schemas []string) uint64 {
	h := uint64(fnvOffset64)
	for _, s := range schemas {
		g := c.GenFor(s)
		h ^= g.Load()
		h *= fnvPrime64
	}
	// If no schemas named, use anon
	if len(schemas) == 0 {
		h ^= c.anon.Load()
		h *= fnvPrime64
	}
	return h
}

// bumpGen atomically bumps the generation counter of the named schema, or anon if schema is empty.
func (c *Cluster) bumpGen(schema string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if schema == "" {
		c.anon.Add(1)
	} else if g, ok := c.gens[schema]; ok {
		g.Add(1)
	}
}

// Writable returns whether the cluster accepts writes.
func (c *Cluster) Writable() map[string]bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]bool{}
	for k, v := range c.writable {
		out[k] = v
	}
	return out
}

// Anchor returns the underlying *sql.DB for introspection.
func (c *Cluster) Anchor() *sql.DB {
	return c.anchor
}

// Close closes the anchor pool. closed is an atomic Bool so Close is idempotent.
func (c *Cluster) Close() error {
	if c.closed.CompareAndSwap(false, true) {
		if c.anchor != nil {
			return c.anchor.Close()
		}
		return nil
	}
	return nil
}

var (
	fnvOffset64 = uint64(14695981039346656037)
	fnvPrime64  = uint64(1099511628211)
)