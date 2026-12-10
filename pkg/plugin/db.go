package plugin

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"go.uber.org/zap"

	dbpkg "github.com/frinknet/caddy-pgsql/pkg/database"
)

// Engine is the app: it owns clusters, declares databases, and serves
// queries/updates against them.
type Engine struct {
	engine   EngineConfig
	log      *zap.Logger
	clusters map[string]*clusterRuntime
	order    []*clusterRuntime
	fallback *clusterRuntime
	byName   map[string]bool
}

// EngineConfig holds the process-wide defaults.
type EngineConfig struct {
	CacheTTL time.Duration
	CacheMax int
	Timeout  time.Duration
}

// clusterRuntime is one cluster: it wraps a database.Cluster and provides
// the Caddy-facing interface.
type clusterRuntime struct {
	cluster  *dbpkg.Cluster
	name     string
	schemas  map[string]string // schema_name -> canonical_name
	writable map[string]bool
	closed   atomic.Bool
	mu       sync.Mutex
}

// CaddyModule implements caddy.Module.
func (Engine) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "pgsql",
		New: func() caddy.Module { return new(Engine) },
	}
}

// Provision runs on every config reload. Start/Stop are no-ops.
func (m *Engine) Provision(ctx caddy.Context) error {
	m.log = ctx.Logger(m)
	return nil
}

// Cluster returns a *clusterRuntime for the given name. Empty name
// means the default cluster.
func (m *Engine) Cluster(name string) *clusterRuntime {
	if name == "" || name == "default" {
		if len(m.clusters) == 1 {
			for _, r := range m.clusters {
				return r
			}
		}
		return nil
	}
	return m.clusters[name]
}

// Owner returns the cluster that owns a schema name.
func (m *Engine) Owner(name string) *clusterRuntime {
	for _, r := range m.clusters {
		if canonical, ok := r.CanonicalSchema(name); ok && canonical != "" {
			return r
		}
	}
	return nil
}

// Cleanup closes every pool.
func (m *Engine) Cleanup() error {
	var errs []error
	for _, r := range m.clusters {
		if err := r.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errs[0]
	}
	return nil
}

// Start and Stop are no-ops.
func (Engine) Start() error { return nil }
func (Engine) Stop() error  { return nil }

// OpenCluster opens a new cluster from a DSN and registers it in the engine.
func (m *Engine) OpenCluster(ctx context.Context, name, dsn string, readOnly bool, profile dbpkg.Profile) error {
	c := dbpkg.NewCluster(profile)
	if err := c.OpenAnchor(ctx, dsn); err != nil {
		return err
	}
	if readOnly {
		if _, err := c.Anchor().ExecContext(ctx, "SET default_transaction_read_only = on"); err != nil {
			return err
		}
	}

	runtime := &clusterRuntime{
		cluster:  c,
		name:     name,
		schemas:  map[string]string{},
		writable: map[string]bool{},
	}
	if !readOnly {
		runtime.writable[""] = true // default schema writable
	}

	if m.clusters == nil {
		m.clusters = map[string]*clusterRuntime{}
	}
	m.clusters[name] = runtime
	if m.fallback == nil {
		m.fallback = runtime
	}
	m.order = append(m.order, runtime)

	return nil
}

// CanonicalSchema resolves a schema name case-insensitively.
func (r *clusterRuntime) CanonicalSchema(name string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	lower := strings.ToLower(name)
	for _, s := range r.schemas {
		if strings.EqualFold(s, lower) {
			return s, true
		}
	}
	return "", false
}

// Cluster returns the underlying database.Cluster.
func (r *clusterRuntime) Cluster() interface{} {
	return r.cluster
}

// Tables returns the schema map.
func (r *clusterRuntime) Tables() map[string]string { return r.schemas }

// WriteStmt runs a write statement against the cluster.
func (r *clusterRuntime) WriteStmt(ctx context.Context, schema, sqlText string, args []any, returnsRows bool) (*dbpkg.BatchResult, error) {
	if r.closed.Load() {
		return nil, context.Canceled
	}
	return r.cluster.WriteStmt(ctx, schema, sqlText, args, returnsRows)
}

// GenFor returns the current generation counter for a schema. Consumers such
// as caddy-graphql use this to key cached query results — when the counter
// bumps (from a write through this server or a NOTIFY from an external
// writer), cached entries keyed by the old generation are stale.
func (r *clusterRuntime) GenFor(schema string) uint64 {
	return r.cluster.GenFor(schema).Load()
}

// NotifyChannel returns the LISTEN/NOTIFY channel name used for cache
// invalidation. Consumers can LISTEN on this channel to learn when writes
// occur and invalidate their caches immediately.
func (r *clusterRuntime) NotifyChannel() string {
	return r.cluster.NotifyChannel()
}

// QueryCached runs the SQL statement with optional caching.
func (r *clusterRuntime) QueryCached(ctx context.Context, schemas []string, sqlText string, args []any) ([]map[string]any, error) {
	if r.closed.Load() {
		return nil, context.Canceled
	}
	return r.cluster.QueryCached(ctx, schemas, sqlText, args)
}

// QueryDirect runs the SQL statement directly on the pool without caching.
func (r *clusterRuntime) QueryDirect(ctx context.Context, sqlText string, args []any) ([]map[string]any, error) {
	if r.closed.Load() {
		return nil, context.Canceled
	}
	return r.cluster.QueryDirect(ctx, sqlText, args)
}

// Close closes the cluster's pool.
func (r *clusterRuntime) Close() error {
	if r.closed.CompareAndSwap(false, true) {
		return r.cluster.Close()
	}
	return nil
}

// Dialect returns "postgres".
func (m *Engine) Dialect() interface{} { return "postgres" }

// Site returns a simple site value.
func (m *Engine) Site(clusterName string) interface{} {
	return map[string]interface{}{"cluster": clusterName}
}

// ParseGlobalOption parses a top-level pgsql block in the Caddyfile.
// It parses engine defaults: cache_ttl, cache_max, timeout.
func ParseGlobalOption(d *caddyfile.Dispenser, _ any) (any, error) {
	var (
		cacheTTL string
		cacheMax string
		timeout  string
	)
	for d.Next() {
		switch d.Val() {
		case "cache_ttl":
			if !d.NextArg() {
				return nil, d.ArgErr()
			}
			cacheTTL = d.Val()
		case "cache_max":
			if !d.NextArg() {
				return nil, d.ArgErr()
			}
			cacheMax = d.Val()
		case "timeout":
			if !d.NextArg() {
				return nil, d.ArgErr()
			}
			timeout = d.Val()
		default:
			return nil, d.Errf("unknown pgsql option %q", d.Val())
		}
	}
	engine := EngineConfig{}
	if cacheTTL != "" {
		dur, err := caddy.ParseDuration(cacheTTL)
		if err != nil {
			return nil, fmt.Errorf("pgsql: invalid cache_ttl %q: %w", cacheTTL, err)
		}
		engine.CacheTTL = dur
	}
	if cacheMax != "" {
		n, err := strconv.Atoi(cacheMax)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("pgsql: invalid cache_max %q", cacheMax)
		}
		engine.CacheMax = n
	}
	if timeout != "" {
		dur, err := caddy.ParseDuration(timeout)
		if err != nil {
			return nil, fmt.Errorf("pgsql: invalid timeout %q: %w", timeout, err)
		}
		engine.Timeout = dur
	}
	return engine, nil
}
