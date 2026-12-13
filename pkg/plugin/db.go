package plugin

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
	"go.uber.org/zap"

	dbpkg "github.com/frinknet/caddy-pgsql/pkg/database"
)

// clusterDecl is one declared cluster: a name, its DSN, and its defaults.
type clusterDecl struct {
	name     string
	dsn      string
	readOnly bool
	profile  dbpkg.Profile
}

var (
	pendingMu       sync.Mutex
	pendingClusters []*clusterDecl
	pendingEngine   *EngineConfig
)

// recordCluster files a cluster declaration from the global pgsql block.
// Provision drains the list and opens each cluster.
func recordCluster(decl *clusterDecl) {
	pendingMu.Lock()
	pendingClusters = append(pendingClusters, decl)
	pendingMu.Unlock()
}

// takeClusters drains the recorded cluster declarations.
func takeClusters() []*clusterDecl {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	out := pendingClusters
	pendingClusters = nil
	return out
}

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

	pendingMu.Lock()
	engine := pendingEngine
	pendingEngine = nil
	clusters := pendingClusters
	pendingClusters = nil
	pendingMu.Unlock()

	if engine != nil {
		m.engine = *engine
	}

	for _, decl := range clusters {
		profile := decl.profile
		if profile.CacheTTL == 0 && m.engine.CacheTTL > 0 {
			profile.CacheTTL = m.engine.CacheTTL
		}
		if profile.CacheMax == 0 && m.engine.CacheMax > 0 {
			profile.CacheMax = m.engine.CacheMax
		}
		if profile.Timeout == 0 && m.engine.Timeout > 0 {
			profile.Timeout = m.engine.Timeout
		}
		dsn := decl.dsn
		if strings.HasPrefix(dsn, "{env.") && strings.HasSuffix(dsn, "}") {
			name := strings.TrimSuffix(strings.TrimPrefix(dsn, "{env."), "}")
			v, ok := os.LookupEnv(name)
			if !ok {
				return fmt.Errorf("pgsql: open cluster %q: environment variable %s is not set", decl.name, name)
			}
			dsn = v
		}
		if err := m.OpenCluster(ctx, decl.name, dsn, decl.readOnly, profile); err != nil {
			return fmt.Errorf("pgsql: open cluster %q: %w", decl.name, err)
		}
	}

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

// CanonicalSchema resolves a schema name case-insensitively. PostgreSQL
// clusters can access every schema in the connected database, so any
// non-empty name is accepted as-is.
func (r *clusterRuntime) CanonicalSchema(name string) (string, bool) {
	if name == "" {
		return "", false
	}
	return name, true
}

// Anchor returns the borrowed *sql.DB for introspection.
func (r *clusterRuntime) Anchor() *sql.DB {
	return r.cluster.Anchor()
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
// It parses engine defaults: cache_ttl, cache_max, timeout, and database
// declarations: database <name> { connect "<dsn>" [readonly] ... }.
func ParseGlobalOption(d *caddyfile.Dispenser, _ any) (any, error) {
	// Consume the "pgsql" option name itself.
	if !d.Next() {
		return nil, d.ArgErr()
	}
	engine := EngineConfig{}
	for d.Next() {
		switch d.Val() {
		case "{", "}":
			// Skip braces
		case "cache_ttl":
			if !d.NextArg() {
				return nil, d.ArgErr()
			}
			dur, err := caddy.ParseDuration(d.Val())
			if err != nil {
				return nil, fmt.Errorf("pgsql: invalid cache_ttl %q: %w", d.Val(), err)
			}
			engine.CacheTTL = dur
		case "cache_max":
			if !d.NextArg() {
				return nil, d.ArgErr()
			}
			n, err := strconv.Atoi(d.Val())
			if err != nil || n < 0 {
				return nil, fmt.Errorf("pgsql: invalid cache_max %q", d.Val())
			}
			engine.CacheMax = n
		case "timeout":
			if !d.NextArg() {
				return nil, d.ArgErr()
			}
			dur, err := caddy.ParseDuration(d.Val())
			if err != nil {
				return nil, fmt.Errorf("pgsql: invalid timeout %q: %w", d.Val(), err)
			}
			engine.Timeout = dur
		case "database":
			decl, err := parseClusterBody(d, &engine)
			if err != nil {
				return nil, err
			}
			recordCluster(decl)
		default:
			return nil, d.Errf("unknown pgsql option %q", d.Val())
		}
	}

	pendingMu.Lock()
	pendingEngine = &engine
	pendingMu.Unlock()

	return httpcaddyfile.App{
		Name:  "pgsql",
		Value: []byte("{}"),
	}, nil
}

// parseClusterBody parses a `database <name> { connect ... }` block.
// The dispenser is positioned at the `database` token.
func parseClusterBody(d *caddyfile.Dispenser, engine *EngineConfig) (*clusterDecl, error) {
	if !d.NextArg() {
		return nil, d.ArgErr()
	}
	name := d.Val()
	if name == "" {
		return nil, d.Errf("pgsql: database name must not be empty")
	}

	decl := &clusterDecl{
		name:    name,
		profile: engine.profileFor(nil),
	}

	// d is at "{". Consume it, then read options until "}".
	if !d.Next() || d.Val() != "{" {
		return nil, d.Errf("pgsql: database %q requires a { ... } block", name)
	}
	for d.Next() {
		if d.Val() == "}" {
			break
		}
		switch d.Val() {
		case "connect":
			if !d.NextArg() {
				return nil, d.ArgErr()
			}
			decl.dsn = d.Val()
		case "readonly":
			decl.readOnly = true
		case "cache_ttl":
			if !d.NextArg() {
				return nil, d.ArgErr()
			}
			dur, err := caddy.ParseDuration(d.Val())
			if err != nil {
				return nil, d.Errf("pgsql: invalid cache_ttl %q: %w", d.Val(), err)
			}
			decl.profile.CacheTTL = dur
		case "cache_max":
			if !d.NextArg() {
				return nil, d.ArgErr()
			}
			n, err := strconv.Atoi(d.Val())
			if err != nil || n < 0 {
				return nil, d.Errf("pgsql: invalid cache_max %q", d.Val())
			}
			decl.profile.CacheMax = n
		case "timeout":
			if !d.NextArg() {
				return nil, d.ArgErr()
			}
			dur, err := caddy.ParseDuration(d.Val())
			if err != nil {
				return nil, d.Errf("pgsql: invalid timeout %q: %w", d.Val(), err)
			}
			decl.profile.Timeout = dur
		default:
			return nil, d.Errf("pgsql: unknown database option %q", d.Val())
		}
	}
	if decl.dsn == "" {
		return nil, d.Errf("pgsql: database %q requires connect", name)
	}
	return decl, nil
}

// profileFor returns a Profile with the engine's defaults applied.
func (e EngineConfig) profileFor(_ *dbpkg.Profile) dbpkg.Profile {
	return dbpkg.Profile{
		CacheTTL: e.CacheTTL,
		CacheMax: e.CacheMax,
		Timeout:  e.Timeout,
	}
}
