caddy-pgsql — Specification

A Caddy module that exposes a PostgreSQL database over an HTTP request handler. It is a backend for `caddy-graphql` and shares that consumer's `Site`/`Runtime`/`Dialect` contract, but this document describes `caddy-pgsql` on its own terms.

---

## 1. Overview

`caddy-pgsql` is a Caddy app (`pgsql`) plus a Caddy HTTP handler (`http.handlers.pgsql`). A PostgreSQL database is a server-side object, not a file: the module opens one connection pool per declared cluster and serves statements against whatever that database contains. It does not attach files, does not mount schemas per connection, and does not create namespaces.

The module:

1. Opens one connection pool per declared `database` from a single `connect` DSN.
2. Discovers, at provision, every schema in the database that the connected role can see, excluding PostgreSQL's system schemas.
3. Routes reads through the pool (cached or direct) and writes through the pool.
4. Maintains a per-schema generation counter bumped on every successful write, so `caddy-graphql` subscriptions detect change cheaply.
5. Exposes a `Site` to other Caddy modules.

The handler serves one SQL statement per request against a named cluster, binds parameters from the request, and renders the result as JSON or a templated body.

---

## 2. Packages and Files

| File | Responsibility |
|---|---|
| `pgsql.go` | Package entry; `init()` registering the app and handler. |
| `pkg/database/store.go` | `OpenDB`, `OpenConfig`, DSN construction, pool sizing. |
| `pkg/database/cluster.go` | `Cluster`, `OpenCluster`, generation counters, cache scoping, `QueryCached`, `QueryDirect`, `QueryStream`, `WriteStmt`. |
| `pkg/database/classify.go` | `Classify`, `Plan`, `WriteTarget`, `Schemas`, `NamedPlaceholders`. |
| `pkg/database/introspect.go` | `introspectInformationSchema`, `Introspect`, `Table`, `Column`, `ForeignKey`. |
| `pkg/database/migrate.go` | `Apply`, `schema_migrations` version table. |
| `pkg/plugin/db.go` | The `pgsql` Caddy app: Caddyfile parsing, `Engine`, `clusterRuntime`, provisioning, `Cluster(name)` lookup. |
| `pkg/plugin/handler.go` | The `http.handlers.pgsql` handler: query + bind + output. |
| `pkg/plugin/bind.go` | Placeholder translation from `:name` to `$n`. |
| `pkg/plugin/output.go` | JSON, template, and dynamic output modes. |
| `pkg/plugin/response.go` | Response shaping. |
| `pkg/plugin/template.go` | Template execution. |
| `pkg/plugin/dynamic.go` | Dynamic content-negotiation output. |
| `pkg/cache/key.go` | `Key(gen, sql, args)`. |
| `pkg/cache/lru.go` | `LRU`, `New`, `Get`, `Put`, `PutScoped`, `SetScopeLimit`. |

---

## 3. Caddy Surface

### 3.1 Modules

| Module ID | Type | Purpose |
|---|---|---|
| `pgsql` | App | Owns clusters; declares databases. |
| `http.handlers.pgsql` | HTTP handler | Runs one statement per request against a named cluster. |

### 3.2 Global block

```
pgsql {
    cache_ttl 5s
    cache_max 1000
    timeout   30s
    database <name> { ... }
}
```

`cache_ttl`, `cache_max`, and `timeout` are engine defaults inherited by every database that does not override them. `database` blocks declared inside the global block join the implicit `default` cluster.

### 3.3 Site-level block

```
pgsql {
    database <name> { ... }
}
```

A site-level `pgsql` block declares a database for that site. A database with the same name declared in two different sites joins the same cluster: one pool, one cache, one namespace. The first declaration fixes the profile; a database with the same name but a different DSN, or a schema name owned by two clusters, is a provisioning error.

### 3.4 Database declaration

```
database <name> {
    connect "<dsn>"
    readonly
    cache_ttl  <duration>
    cache_max  <n>
    timeout    <duration>
}
```

- `<name>` is the cluster name. It is local to the Caddyfile, not a PostgreSQL object, and must match `[A-Za-z_][A-Za-z0-9_]*`.
- `connect` takes the DSN as one argument. `{env.NAME}` is expanded at provision; a missing variable is a config error.
- `readonly` opens the pool with `default_transaction_read_only=on` and causes `Cluster.WriteStmt` to refuse every write.
- `cache_ttl`, `cache_max`, `timeout` override the global defaults.
- Every directive is a leaf. There are no nested blocks under `database`, and `connect` has no children.
- There is no `batch_size` and no `batch_timeout`. PostgreSQL has no equivalent of a WAL fsync per commit to amortize; a caller-side batcher would add latency without saving a round trip.

### 3.5 Handler block

```
pgsql {
    database <name>
    query    "<sql>"
    bind     <name> <value>
    output   json|template|dynamic|none
    status   <code>
    continue
}
```

- `database` names the cluster; empty means the `default` cluster.
- `query` is one statement.
- `bind` may be repeated; the value is a Caddy placeholder resolved from the request.
- `output` selects the response shape.
- `continue` tells the handler to run `next` after the statement.

---

## 4. Opening a Database (`store.go`)

### 4.1 `OpenDB`

```go
type OpenConfig struct {
    DSN      string
    ReadOnly bool
}
```

`OpenDB` parses the DSN, appends `default_transaction_read_only=on` when `ReadOnly`, opens the pool with `github.com/jackc/pgx/v5/stdlib`, sets `MaxOpenConns`, `MaxIdleConns`, `ConnMaxLifetime`, and pings. A ping failure is a provisioning error.

### 4.2 Pool sizing

`MaxOpenConns = MaxIdleConns = min(NumCPU, 8)*2 + 1`. `ConnMaxLifetime = 0`.

### 4.3 DSN

The DSN is passed through to `pgx`. `{env.NAME}` is expanded at provision. A DSN that does not parse, or whose host is unreachable at `Ping`, is a provisioning error.

---

## 5. The Cluster (`cluster.go`)

A `Cluster` owns:

- one anchor `*sql.DB` opened from the DSN,
- one `cache.LRU` (if the profile opts in),
- one `atomic.Uint64` generation counter per schema, created on demand,
- one cluster-wide `atomic.Uint64` counter (`anon`) for statements that name no schema.

There is no batcher. `WriteStmt` runs the statement on the pool and bumps the generation on success.

### 5.1 `OpenCluster`

```go
func OpenCluster(ctx, dsn string, readOnly bool, profile Profile) (*Cluster, error)
```

- Opens the anchor with `OpenDB`.
- Creates the LRU if `CacheTTL > 0` and `CacheMax > 0`.
- Starts a `LISTEN`/`NOTIFY` invalidation listener on the channel given by
  `NotifyChannel` (defaults to `pgsql_cache_invalidate`) whenever the cache is
  configured. The listener runs on a dedicated connection and bumps the
  relevant generation counter on every `NOTIFY`, so external writers can
  invalidate cached reads instantly.
- Does not pre-create generation counters; `genFor` creates them on demand, because the schema set is discovered at provision, not declared.

### 5.2 Profiles

`Profile{CacheTTL, CacheMax, ReadOnly, Timeout, NotifyChannel}`. A cluster has one profile; per-schema overrides do not exist. `NotifyChannel` is the `LISTEN`/`NOTIFY` channel for cache invalidation from external writers; defaults to `pgsql_cache_invalidate` when empty.

### 5.3 Generation counters

- `GenFor(schema)` returns the schema's counter, creating it on demand.
- `Gen()` returns the cluster-wide `anon`.
- Every successful write bumps the counter of the schema the write named (see §7), or `anon` for an unqualified write.
- `foldGens(schemas)` folds the generations of every named schema into one hash for cache keys. A statement naming no schema uses `anon`.

### 5.4 Reads

```go
func (c *Cluster) QueryCached(ctx, sqlText, args) ([]map[string]any, error)
func (c *Cluster) QueryDirect(ctx, sqlText, args) ([]map[string]any, error)
func (c *Cluster) QueryStream(ctx, sqlText, args) (*sql.Rows, context.CancelFunc, error)
```

- All three apply the profile's `Timeout` as a `context.WithTimeout`.
- `QueryCached`: if the cluster has no cache, falls back to `QueryDirect`. Otherwise computes `cache.Key(foldGens(schemas), sqlText, args)`, checks the LRU, and on miss uses a per-cluster `singleflight` so concurrent identical reads share one query. Caches results only if the row count is ≤ 100 and `CacheTTL > 0`.
- `QueryStream`: opens rows with the deadline; the caller owns `Close` and the returned `cancel`.

### 5.5 Writes

```go
func (c *Cluster) WriteStmt(ctx, schema, sqlText string, args []any, returnsRows bool) (*BatchResult, error)
```

- Applies the profile's deadline.
- If the cluster is `readonly`, returns `pgsql: cluster is readonly`.
- Runs `execDirect` on the anchor: `ExecContext` for non-returning statements, `QueryContext` + `ScanRows` for `returnsRows`.
- On success, bumps the schema's generation (or `anon` if `schema` is empty) and emits `NOTIFY` on the invalidation channel so other instances and listeners invalidate their caches.

### 5.6 Lifecycle

`Close()` closes the anchor, cancels the `NOTIFY` listener context and waits for the listener goroutine to exit. `closed` is a `atomic.Bool` so `Close` is idempotent. `Anchor()` returns the pool for introspection; the caller must not run request-path SQL on it.

### 5.7 External invalidation via LISTEN/NOTIFY

Whenever the cluster is open, it opens a dedicated connection and issues
`LISTEN <channel>` on `NotifyChannel` (default `DefaultNotifyChannel` =
`pgsql_cache_invalidate`). Any PostgreSQL client can invalidate cached reads
by emitting:

```sql
NOTIFY pgsql_cache_invalidate, '';
```

An empty payload bumps the cluster-wide `anon` counter and invalidates all
cached reads. The listener also accepts Hasura-compatible JSON payloads:

```json
{"table":"items","op":"INSERT","data":{"id":1},"old":null}
```

which bump `anon` and, when the table maps to a known schema, that schema's
counter too. Listening reconnects with backoff if the listener connection
drops. `Close()` cancels the listener context and waits for the goroutine to
exit.

Every successful write through this server's `WriteStmt` also bumps the
generation counter and emits `NOTIFY pgsql_cache_invalidate, ''` on the same
channel, so other instances and listeners invalidate their caches. The NOTIFY
is best-effort: a failed emit does not fail the write, and `CacheTTL` still
bounds staleness.

**Writer contract:** external clients that write to the database should emit
`NOTIFY pgsql_cache_invalidate, ''` after committing. Without NOTIFY (or
database triggers via `auto_notify`), external writes are only invalidated
when `CacheTTL` expires.

#### For caddy-graphql consumers

`clusterRuntime` exposes two methods for cache-aware consumers:

- `GenFor(schema string) uint64` — current generation counter for a schema.
  Key cached query results by (sql, args, generation); when the counter bumps,
  cached entries are stale.
- `NotifyChannel() string` — the LISTEN/NOTIFY channel name. Listen on this
  channel to learn when writes occur and invalidate caches immediately.

#### Auto-notify triggers

When `Profile.AutoNotify` is true, the cluster introspects `information_schema`
on open and creates a trigger function + statement-level AFTER INSERT/UPDATE/DELETE
triggers on every base table. Each trigger emits `NOTIFY <channel>` with a
Hasura-compatible JSON payload:

```json
{"table":"items","op":"INSERT","data":{"id":1},"old":null}
```

The listener parses the payload and:
1. Always bumps the cluster-wide `anon` counter (invalidating schema-less reads).
2. Maps the table name to its schema (from introspection) and bumps that
   schema's counter too (invalidating schema-specific reads).

Triggers are idempotent (`CREATE OR REPLACE FUNCTION`, `DROP TRIGGER IF EXISTS`),
so config reloads are safe. Opt-in: creating triggers is DDL and should be
deliberate. The handler-level `auto_notify` Caddyfile option sets
`Profile.AutoNotify`.

The NOTIFY payload shape matches Hasura's event trigger format
(`table`, `op`, `data`, `old`), so tools built for Hasura's `skor` can consume
our notifications directly.


---

## 6. `cache.LRU` (`pkg/cache`)

- `New(max)` creates an LRU bounded by entry count.
- `Key(gen, sql, args)` hashes the three into a `uint64`.
- `Get` returns a value if present and not expired.
- `Put(key, v, ttl)` inserts unscoped.
- `PutScoped(key, scope, v, ttl)` inserts and charges the entry against `scope`'s budget.
- `SetScopeLimit(scope, n)` caps one scope's share of the global max.
- A cached value's expiry is min(the TTL passed to `Put`/`PutScoped`, its scope's policy). Invalidation is by generation, not by deletion.

---

## 7. Statement Classification (`classify.go`)

```go
type Plan struct { IsWrite, ReturnsRows, Cacheable bool }
func Classify(sqlText string) (Plan, error)
func WriteTarget(sqlText string) (string, error)
func Schemas(sqlText string) []string
func NamedPlaceholders(sqlText string) []string
```

### 7.1 `Classify`

Strips comments, reads the first keyword, and returns:

| First keyword | Plan |
|---|---|
| `SELECT`, `VALUES`, `EXPLAIN` | `ReturnsRows: true, Cacheable: true`. |
| `INSERT`, `UPDATE`, `DELETE`, `MERGE` | write; `ReturnsRows` if `RETURNING` appears. |
| `CREATE`, `DROP`, `ALTER`, `TRUNCATE`, `VACUUM`, `ANALYZE`, `REINDEX`, `CLUSTER` | write. |
| `SET`, `RESET`, `BEGIN`, `COMMIT`, `ROLLBACK`, `SAVEPOINT` | write. |
| `WITH` | write if a write keyword appears after; otherwise readable and cacheable. |
| anything else | error. |

### 7.2 `WriteTarget`

Returns the schema a write names, empty if unqualified, and an error if it names more than one. It scans for the schema qualifier after `INSERT INTO`, `UPDATE`, `DELETE FROM`, `TRUNCATE`, `CREATE …`, `DROP …`, `ALTER TABLE`, `MERGE INTO`. Unqualified names return `""`.

### 7.3 `Schemas`

Returns the distinct `x.` prefixes in a statement, in first-appearance order, after comment- and literal-stripping. The scan cannot distinguish a schema from a table alias; callers intersect the result with the schema set discovered at provision.

### 7.4 `NamedPlaceholders`

Returns the distinct `:name` placeholders after stripping comments and string/identifier literals. Used at provision to validate the declared `bind` names against the query, and by the handler to rewrite each `:name` to `$n` before execution.

---

## 8. Introspection

`Introspect(ctx, db, schemas)` delegates to `introspectInformationSchema`, parameterised for PostgreSQL by:

- `ph = "$"` (`$1`, `$2`, …)
- `exclude = "pg_"` (system schemas)
- `schemaCol = "table_schema"`

Queries per schema:

1. **Tables and views** from `information_schema.tables` where `table_schema = $1` and `table_type IN ('BASE TABLE','VIEW')`, ordered by `table_name`.
2. **Columns** from `information_schema.columns` where `table_schema = $1` and `table_name = $2`, ordered by `ordinal_position`. `NotNull` is `is_nullable = 'NO'`.
3. **Primary key** via `table_constraints` ⨝ `key_column_usage` where `constraint_type = 'PRIMARY KEY'`, ordered by `ordinal_position`.
4. **Foreign keys** via `table_constraints` ⨝ `key_column_usage` ⨝ `constraint_column_usage` where `constraint_type = 'FOREIGN KEY'`.

### 8.1 Schema discovery

At provision, `OpenCluster` calls `discoverSchemas(ctx, db)`:

```sql
SELECT schema_name
FROM information_schema.schemata
WHERE schema_name NOT LIKE 'pg\_%'
  AND schema_name <> 'information_schema'
  AND schema_name <> 'pg_toast'
ORDER BY schema_name
```

The result is the schema list passed to `Introspect`. A schema the connected role cannot see is not exposed. A database with only system schemas and `public` yields `[public]`.

### 8.2 Result

`Introspect` returns `map[string]*Table` keyed by lowercased `schema.table`. `Table`:

```go
type Table struct {
    Schema, Name string
    View         bool
    Columns      []Column
    ForeignKeys  []ForeignKey
    Backend      Backend
    BackendKey   string
}
```

`Backend` and `BackendKey` are set by the consumer at provision, not by introspection.

### 8.3 Quoting

`QuoteIdent` doubles `"`. `QuoteLit` doubles `'`.

---

## 9. Migrations (`migrate.go`)

```go
func Apply(ctx, db *sql.DB, fsys fs.FS, dir string) error
```

`Apply` uses a `schema_migrations` table, created if absent:

```sql
CREATE TABLE IF NOT EXISTS schema_migrations (
    version BIGINT PRIMARY KEY,
    applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
)
```

It reads the highest applied version, lists `*.sql` files in `dir` whose name starts with an integer, sorts by that integer, and for each version greater than the current one: `BEGIN`, execute the file, `INSERT INTO schema_migrations (version) VALUES ($1)`, `COMMIT`. Any failure rolls back and returns a wrapped error naming the file. A migration file that is already applied is skipped.

A `database` block with a `migrate <dir>` directive runs `Apply` at provision, before introspection, on a temporary `*sql.DB` opened from the same DSN. The handle is closed after migration.

---

## 10. Caddy App (`pkg/plugin/db.go`)

### 10.1 Parsing

The `pgsql` global option and site-level directive both use `ParseGlobalOption`. Databases from both are collected, merged by name (a name declared twice within one cluster is an error), and grouped into clusters by the cluster name.

### 10.2 `Engine`

```go
type Engine struct {
    engine   EngineConfig
    log      *zap.Logger
    clusters map[string]*clusterRuntime
    order    []*clusterRuntime
    fallback *clusterRuntime
    byName   map[string]*clusterRuntime
}
```

- `Provision` merges pending declarations, opens each cluster with `openSite`, records the global-block cluster as `fallback`, and rejects a schema name owned by two clusters.
- `openSite` expands env vars in the DSN, runs migrations if declared, calls `OpenCluster`, calls `discoverSchemas`, calls `Introspect`, and records the tables.
- `Cleanup` closes every pool.
- `Cluster(name)` returns a `*clusterRuntime`. An empty name means the `default` cluster, or the site's only cluster if there is exactly one.
- `Owner(name)` returns the cluster that owns a schema name.
- `clusterRuntime.CanonicalSchema(name)` resolves a schema name case-insensitively against the discovered set.
- `clusterRuntime.Cluster()` returns the `*database.Cluster`.
- `clusterRuntime.Tables()` returns the introspected tables.

### 10.3 Caddy module lifecycle

`Provision` runs on every reload. `Start` and `Stop` are no-ops. `Cleanup` is called on teardown. A failed `Provision` calls `cleanup` before returning.

---

## 11. Backend Contract Surface

`caddy-pgsql` exposes, to other modules, one value per cluster. `Engine.Cluster(name)` returns it; a consumer wraps it in its own `Site`:

```go
type Site struct {
    Dialect         func() Dialect
    CanonicalSchema func(string) (string, bool)
    Anchor          func() *sql.DB
    Runtime         func() Runtime
    Tables          func() map[string]*Table
}
```

### 11.1 `Dialect`

| Method | Return |
|---|---|
| `Name()` | `"postgres"` |
| `QuoteIdent(s)` | `"` doubling |
| `QuoteLit(s)` | `'` doubling |
| `ILike()` | `ILIKE` |
| `Similar()` | `SIMILAR TO` |
| `Regex(ci=false)` | `~` |
| `Regex(ci=true)` | `~*` |
| `Placeholder(n)` | `$n` |
| `JSONObject(pairs)` | `jsonb_build_object(...)` |
| `JSONArray(expr)` | `jsonb_agg(expr)` |
| `DecodeJSON(v)` | `[]byte` or `string` → bytes; `ok=false` for NULL |
| `SupportsReturning()` | `true` |
| `ReturningClause()` | `RETURNING *` |
| `LastInsertIDExpr()` | `""` |
| `Introspect(ctx, db, schemas)` | `introspectInformationSchema` |

### 11.2 `Runtime`

| Method | Behaviour |
|---|---|
| `Query(ctx, sql, args)` | `Cluster.QueryDirect`. |
| `Write(ctx, schema, sql, args, returnsRows)` | `Cluster.WriteStmt`. |
| `GenFor(schema)` | per-schema counter. |

### 11.3 `Anchor`

`Cluster.Anchor()` returns the pool. The consumer passes it to `Dialect.Introspect`. The consumer must not run request-path SQL on it.

### 11.4 `CanonicalSchema`

Case-insensitive against the discovered schema set. No `temp` special case.

### 11.5 `BackendKey`

Not set by `caddy-pgsql`. The consumer sets it at provision.

### 11.6 Consumer notes

`caddy-graphql` addresses a `caddy-pgsql` cluster as `pgsql:<name>`, matching the one-liner form:

```
graphql {
    databases pgsql:main
    expose public.notes
}
```

A bare `database main` in a `graphql` block is resolved against the `sqlite` backend by default; a deployment that declares a pgsql cluster must name it with the `pgsql:` prefix (or use the `backend pgsql { database main }` block form) so the handler does not resolve the name against the wrong engine.

---

## 12. Known Gaps and Implementation Choices

- `Query` is `QueryDirect`. The `Runtime` interface does not use the cache; a consumer that wants caching calls `Cluster.QueryCached` directly.
- There is no batcher. `insert_many` issues one statement per object, each its own round trip. Atomicity is the caller's responsibility.
- No scratch schema. `pg_temp` is per-session and is not exposed.
- Schemas are discovered, not declared. A schema the connected role cannot see is not exposed. There is no Caddyfile knob to add or remove a schema.
- Read-only is total. A `readonly` cluster refuses every write at the module level and opens the pool with `default_transaction_read_only=on`.
- No HTTP UDFs. `http_get` and `http_post` are not registered.
- `Classify` for `WITH` is textual. A read-only CTE containing a write keyword is misclassified as a write.
- `WriteTarget` is a token scan. A schema name in a comment or string is not detected.
- `Schemas` cannot distinguish a schema from a table alias; the result is filtered against the discovered schema set.
- The driver is `github.com/jackc/pgx/v5/stdlib`.
- No maintenance knobs. `autovacuum` handles vacuum and analyze; backups are a DBA concern.
- No `search_path` knob. The module qualifies its own SQL; a handler's unqualified SQL runs against the pool's default `search_path`.
- `RETURNING` is native; `SupportsReturning() == true` and `ReturningClause() == "RETURNING *"`.
- Regex and `SIMILAR TO` are native: `Regex(ci=false) == "~"`, `Regex(ci=true) == "~*"`, `Similar() == "SIMILAR TO"`.
- `DecodeJSON` handles `[]byte` and `string`; `pgx` returns `jsonb` as `[]byte`.
