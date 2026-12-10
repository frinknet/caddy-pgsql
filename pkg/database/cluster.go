package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/frinknet/caddy-pgsql/pkg/cache"
	"golang.org/x/sync/singleflight"

	"github.com/jackc/pgx/v5"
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

	gens sync.Map
	anon atomic.Uint64

	cache  *cache.ShardedLRU
	flight singleflight.Group

	stmtMu sync.Mutex
	stmts  sync.Map

	closed atomic.Bool

	// Listener for NOTIFY-based cache invalidation from external writers.
	dsn           string
	notifyChannel string
	notifyCancel  context.CancelFunc
	notifyDone    chan struct{}
	// tables maps a table name to its schema, so the NOTIFY listener can
	// bump the correct schema's generation counter from a Hasura-compatible
	// event payload (table name in the JSON).
	tables sync.Map
}

// NewCluster creates a new Cluster with the given profile.
func NewCluster(profile Profile) *Cluster {
	notifyChannel := profile.NotifyChannel
	if notifyChannel == "" {
		notifyChannel = DefaultNotifyChannel
	}
	return &Cluster{
		profile:       profile,
		writable:      map[string]bool{},
		gens:          sync.Map{},
		notifyChannel: notifyChannel,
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

	// Store the DSN so the NOTIFY listener can open a dedicated connection.
	c.dsn = dsn

	// Set pool sizes. Defaults: open = min(NumCPU, 8)*2 + 1, idle = open/2,
	// lifetime = 30m so stale connections get recycled.
	maxOpen := c.profile.PoolMaxOpen
	if maxOpen <= 0 {
		n := runtime.NumCPU()
		if n > 8 {
			n = 8
		}
		maxOpen = n*2 + 1
	}
	maxIdle := c.profile.PoolMaxIdle
	if maxIdle <= 0 {
		maxIdle = maxOpen / 2
		if maxIdle < 1 {
			maxIdle = 1
		}
	}
	maxLifetime := c.profile.PoolMaxLifetime
	if maxLifetime <= 0 {
		maxLifetime = 30 * time.Minute
	}
	c.anchor.SetMaxOpenConns(maxOpen)
	c.anchor.SetMaxIdleConns(maxIdle)
	c.anchor.SetConnMaxLifetime(maxLifetime)
	c.anchor.SetConnMaxIdleTime(connMaxIdleTime)

	// When synchronous_commit is off, commits don't wait for WAL flush,
	// dramatically improving write throughput at the cost of losing up to
	// wal_writer_delay of data on crash.
	if !c.profile.SyncCommit {
		if _, err := anchor.ExecContext(ctx, "SET synchronous_commit = off"); err != nil {
			anchor.Close()
			return fmt.Errorf("pgsql: set synchronous_commit: %w", err)
		}
	}

	// Always record the NOTIFY channel so WriteStmt can emit NOTIFY on writes
	// (invalidating other instances/listeners).
	c.notifyChannel = c.profile.NotifyChannel
	if c.notifyChannel == "" {
		c.notifyChannel = DefaultNotifyChannel
	}

	// Start the NOTIFY listener so external writers can invalidate cached
	// reads via LISTEN/NOTIFY. Listening is on by default whenever the cluster
	// is open — invalidation is available even when this cluster's own read
	// cache is disabled (e.g. caddy-graphql manages its own caching but still
	// needs invalidation signals). External writers emit NOTIFY on the channel
	// (payload = schema name, or empty for the cluster-wide counter), which
	// bumps the generation counter and changes cache keys immediately — no
	// waiting for TTL expiry.
	nctx, cancel := context.WithCancel(context.Background())
	c.notifyCancel = cancel
	c.notifyDone = make(chan struct{})
	go c.listenForNotifications(nctx)

	// Create the sharded LRU cache when the profile opts in. Sharding removes
	// the single-mutex contention on concurrent cache reads (Gets) and writes
	// (Puts).
	if c.profile.CacheTTL > 0 && c.profile.CacheMax > 0 {
		c.cache = cache.NewSharded(c.profile.CacheMax)
	}

	// AutoNotify creates PostgreSQL triggers on every base table that emit
	// NOTIFY on INSERT/UPDATE/DELETE, so external writers invalidate cached
	// reads without manually emitting NOTIFY. Opt-in: creating triggers is DDL
	// and should be deliberate. Triggers are idempotent (CREATE OR REPLACE
	// FUNCTION, DROP TRIGGER IF EXISTS), so config reloads are safe.
	if c.profile.AutoNotify {
		tableSchemas, err := IntrospectTableSchemas(ctx, anchor)
		if err != nil {
			anchor.Close()
			return fmt.Errorf("pgsql: introspect tables for auto-notify: %w", err)
		}
		for _, ts := range tableSchemas {
			c.tables.Store(ts.Table, ts.Schema)
		}
		ddl := notifyTriggerSQL(c.notifyChannel, tableSchemas)
		if _, err := anchor.ExecContext(ctx, ddl); err != nil {
			anchor.Close()
			return fmt.Errorf("pgsql: create notify triggers: %w", err)
		}
	}

	return nil
}

// QueryDirect runs the SQL statement directly on the pool without caching.
func (c *Cluster) QueryDirect(ctx context.Context, sqlText string, args []any) ([]map[string]any, error) {
	ctx, cancel := c.profile.deadline(ctx)
	defer cancel()

	stmt, err := c.prepareStmt(ctx, sqlText)
	if err != nil {
		return nil, fmt.Errorf("pgsql: prepare: %w", err)
	}

	rows, err := stmt.QueryContext(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("pgsql: query: %w", err)
	}
	defer rows.Close()

	return ScanRows(rows)
}

// QueryCached runs the SQL statement with optional caching. Schemas are the
// schema names referenced by the statement; when empty the cluster-wide anon
// generation counter is used. A successful write bumps the relevant generation
// counter, which changes the cache key and invalidates stale entries.
func (c *Cluster) QueryCached(ctx context.Context, schemas []string, sqlText string, args []any) ([]map[string]any, error) {
	// No cache configured: fall through to direct query.
	if c.cache == nil {
		return c.QueryDirect(ctx, sqlText, args)
	}

	ctx, cancel := c.profile.deadline(ctx)
	defer cancel()

	gen := c.foldGens(schemas)
	key := cache.Key(gen, sqlText, args)
	keyStr := strconv.FormatUint(key, 10)

	// Fast path: cache hit.
	if v, ok := c.cache.Get(key); ok {
		rows, _ := v.([]map[string]any)
		return rows, nil
	}

	// Deduplicate concurrent identical reads via singleflight.
	res, err, _ := c.flight.Do(keyStr, func() (any, error) {
		// Re-check inside the singleflight: another caller may have populated
		// the cache while we were waiting for the lock.
		if v, ok := c.cache.Get(key); ok {
			rows, _ := v.([]map[string]any)
			return rows, nil
		}
		rows, err := c.QueryDirect(ctx, sqlText, args)
		if err != nil {
			return nil, err
		}
		// Only cache small result sets to avoid unbounded memory growth.
		if c.profile.CacheTTL > 0 && len(rows) <= 100 {
			c.cache.Put(key, rows, c.profile.CacheTTL)
		}
		return rows, nil
	})
	if err != nil {
		return nil, err
	}
	rows, _ := res.([]map[string]any)
	return rows, nil
}

// prepareStmt returns a cached *sql.Stmt for sqlText, preparing it on first
// use. database/sql handles re-preparation on connection recycling, so a
// cached statement is safe for the life of the cluster.
func (c *Cluster) prepareStmt(ctx context.Context, sqlText string) (*sql.Stmt, error) {
	// Hot path: cached statements are looked up lock-free.
	if stmt, ok := c.stmts.Load(sqlText); ok {
		return stmt.(*sql.Stmt), nil
	}

	// Miss: prepare under a narrow lock so only one goroutine prepares a
	// given statement; a concurrent preparer may have won the race.
	c.stmtMu.Lock()
	defer c.stmtMu.Unlock()
	if stmt, ok := c.stmts.Load(sqlText); ok {
		return stmt.(*sql.Stmt), nil
	}
	stmt, err := c.anchor.PrepareContext(ctx, sqlText)
	if err != nil {
		return nil, err
	}
	c.stmts.Store(sqlText, stmt)
	return stmt, nil
}

// QueryStream opens rows with the deadline; the caller owns Close and the returned cancel.
func (c *Cluster) QueryStream(ctx context.Context, sqlText string, args []any) (*sql.Rows, context.CancelFunc, error) {
	ctx, cancel := c.profile.deadline(ctx)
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
	ctx, cancel := c.profile.deadline(ctx)
	defer cancel()

	// Execute the statement
	if returnsRows {
		stmt, err := c.prepareStmt(ctx, sqlText)
		if err != nil {
			return nil, fmt.Errorf("pgsql: prepare: %w", err)
		}
		rows, err := stmt.QueryContext(ctx, args...)
		if err != nil {
			return nil, fmt.Errorf("pgsql: write query: %w", err)
		}
		defer rows.Close()
		rowsData, err := ScanRows(rows)
		if err != nil {
			return nil, fmt.Errorf("pgsql: write query scan: %w", err)
		}
		// Bump generation counter and notify listeners (other instances,
		// external consumers) that this schema changed.
		c.bumpGen(schema)
		c.notifyWrite(schema, ctx)
		return &BatchResult{Affected: int64(len(rowsData)), HasRows: true, Rows: rowsData}, nil
	}

	stmt, err := c.prepareStmt(ctx, sqlText)
	if err != nil {
		return nil, fmt.Errorf("pgsql: prepare: %w", err)
	}
	res, err := stmt.ExecContext(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("pgsql: write exec: %w", err)
	}
	affected, _ := res.RowsAffected()

	// Bump generation counter
	c.bumpGen(schema)
	c.notifyWrite(schema, ctx)

	return &BatchResult{Affected: affected, HasRows: false}, nil
}

// notifyWrite emits a NOTIFY on the invalidation channel so other instances
// and listeners bump their generation counters and invalidate cached reads.
func (c *Cluster) notifyWrite(schema string, ctx context.Context) {
	if c.notifyChannel == "" {
		return
	}
	// Best-effort: a failed NOTIFY shouldn't fail the write. The TTL still
	// bounds staleness, and the listener reconnects on its own. Empty payload
	// bumps the cluster-wide counter on other instances — safe, just less
	// precise than a schema-specific bump.
	_, _ = c.anchor.ExecContext(ctx, "NOTIFY "+c.notifyChannel+", ''")
}

// GenFor returns the generation counter of a schema, creating one on demand.
func (c *Cluster) GenFor(schema string) *atomic.Uint64 {
	g, _ := c.gens.LoadOrStore(schema, new(atomic.Uint64))
	return g.(*atomic.Uint64)
}

// NotifyChannel returns the LISTEN/NOTIFY channel name used for cache
// invalidation.
func (c *Cluster) NotifyChannel() string {
	return c.notifyChannel
}

// Gen returns the cluster-wide anon generation counter.
func (c *Cluster) Gen() uint64 {
	return c.anon.Load()
}

// foldGens folds the generations of every named schema into one hash for cache keys.
// With no schemas named the cluster-wide anon counter alone is the key, which
// avoids a per-call hash allocation on the bind-less read path.
func (c *Cluster) foldGens(schemas []string) uint64 {
	if len(schemas) == 0 {
		return c.anon.Load()
	}
	h := xxhash.New()
	for _, s := range schemas {
		g := c.GenFor(s)
		h.Write([]byte(s))
		h.Write([]byte{0})
		b := strconv.AppendUint(nil, g.Load(), 10)
		h.Write(b)
		h.Write([]byte{0})
	}
	return h.Sum64()
}

// bumpGen atomically bumps the generation counter of the named schema, or anon if schema is empty.
// The increment itself is lock-free; only the counter lookup uses the sharded map.
func (c *Cluster) bumpGen(schema string) {
	if schema == "" {
		c.anon.Add(1)
		return
	}
	g, _ := c.gens.LoadOrStore(schema, new(atomic.Uint64))
	g.(*atomic.Uint64).Add(1)
}

// listenForNotifications listens for NOTIFY messages on the invalidation
// channel and bumps the relevant generation counter. External writers emit
// NOTIFY with a Hasura-compatible JSON payload ({"table": "...", "op": "...",
// "data": ..., "old": ...}); the listener parses the table name, looks up its
// schema, and bumps that schema's generation counter. A payload that isn't
// valid JSON (e.g. a manual NOTIFY with empty payload) bumps the cluster-wide
// anon counter. Reconnects with backoff if the listener connection drops.
func (c *Cluster) listenForNotifications(ctx context.Context) {
	defer close(c.notifyDone)
	const backoff = 2 * time.Second

	for {
		if c.closed.Load() {
			return
		}

		conn, err := pgx.Connect(ctx, c.dsn)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			continue
		}

		if _, err := conn.Exec(ctx, "LISTEN "+c.notifyChannel); err != nil {
			conn.Close(ctx)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			continue
		}

		for {
			select {
			case <-ctx.Done():
				conn.Close(ctx)
				return
			default:
			}

			n, err := conn.WaitForNotification(ctx)
			if err != nil {
				conn.Close(ctx)
				break // reconnect
			}
			if n != nil {
				c.handleNotify(n.Payload)
			}
		}
	}
}

// handleNotify parses a NOTIFY payload and bumps the relevant generation
// counter. A Hasura-compatible JSON payload names the table; the listener
// always bumps the cluster-wide anon counter (invalidating schema-less reads)
// and, when the table maps to a known schema, bumps that schema's counter too
// (invalidating schema-specific reads). Any other payload (empty string,
// manual NOTIFY, invalid JSON) bumps only the cluster-wide anon counter.
func (c *Cluster) handleNotify(payload string) {
	event, err := ParseNotifyEvent(payload)
	if err != nil || event.Table == "" {
		// Not a Hasura event (e.g. manual NOTIFY ''): bump anon only.
		c.bumpGen("")
		return
	}
	// Always bump anon so schema-less reads (keyed on anon) are invalidated.
	c.bumpGen("")
	// If we know the table's schema, bump that schema too for schema-specific reads.
	if schema, ok := c.tables.Load(event.Table); ok {
		c.bumpGen(schema.(string))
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
		// Stop the NOTIFY listener goroutine.
		if c.notifyCancel != nil {
			c.notifyCancel()
			<-c.notifyDone
		}
		c.stmts.Range(func(_, value any) bool {
			value.(*sql.Stmt).Close()
			return true
		})
		c.stmts = sync.Map{}
		if c.anchor != nil {
			return c.anchor.Close()
		}
		return nil
	}
	return nil
}
