# caddy-pgsql

`caddy-pgsql` is a Caddy v2 plugin that exposes a PostgreSQL database over an
HTTP request handler. It is a backend for `caddy-graphql` and shares that
consumer's `Site`/`Runtime`/`Dialect` contract.

## Offline tools

`go`, `npm`, and `apt` must **only** be run inside Docker. The host environment must not have these tools available or used directly.

## Modules

| Module ID | Type | Purpose |
|---|---|---|
| `pgsql` | App | Owns connection pools per declared database cluster. |
| `http.handlers.pgsql` | HTTP handler | Runs one SQL statement per request against a named cluster. |
| `graphql.backends.pgsql` | GraphQL backend | Adapts a pgsql cluster for `caddy-graphql` (module ID `graphql.backends.pgsql`). |

## Caddyfile

### Global block

```caddyfile
pgsql {
    cache_ttl 5s
    cache_max 1000
    timeout   30s
    database <name> { ... }
}
```

`cache_ttl`, `cache_max`, and `timeout` are engine defaults inherited by every
database that does not override them.

### Database declaration

```caddyfile
database <name> {
    connect "<dsn>"
    readonly
    cache_ttl  <duration>
    cache_max  <n>
    timeout    <duration>
}
```

- `<name>` is the cluster name, local to the Caddyfile. Must match
  `[A-Za-z_][A-Za-z0-9_]*`.
- `connect` takes the DSN as one argument. `{env.NAME}` is expanded at
  provision; a missing variable is a config error.
- `readonly` opens the pool with `default_transaction_read_only=on` and causes
  writes to be refused.
- `cache_ttl`, `cache_max`, `timeout` override the global defaults.

### Handler block

```caddyfile
pgsql {
   database <name>
   query    "<sql>"
   bind     <name> <value>
   output   json|template|dynamic|none
   status   <code>
   continue
   cache    <bool>
}
```

- `database` names the cluster; empty means the `default` cluster.
- `query` is one statement.
- `bind` may be repeated; the value is a Caddy placeholder resolved from the
  request.
- `output` selects the response shape (`json`, `xml`, `template`, `dynamic`,
  `none`). Default: `json`.
- `continue` tells the handler to run `next` after the statement.
- `cache` enables or disables the query cache for this handler. Default: on for
  cacheable reads (`SELECT`, `EXPLAIN`, `VALUES`, `SHOW`, write-less `WITH`),
  off for writes and non-cacheable plans. An explicit `cache true`/`cache false`
  overrides the plan-based default.

## Cache invalidation from external writers

Cached reads are invalidated in two ways:

1. **Writes through this server** — every successful `INSERT`/`UPDATE`/`DELETE`
   bumps the per-schema generation counter and emits a `NOTIFY` on the
   invalidation channel, so other instances and listeners invalidate their
   cached reads immediately.
2. **External writers via `NOTIFY`** — the cluster listens on the
   `pgsql_cache_invalidate` channel (configurable via `NotifyChannel` in the
   `Profile`). Any client can run
   `NOTIFY pgsql_cache_invalidate, ''` after committing a write;
   the listener bumps the cluster-wide counter and invalidates all cached
   reads instantly — no waiting for `CacheTTL` to expire. The listener also
   accepts Hasura-compatible JSON payloads (`{"table":"...","op":"...","data":...,"old":...}`)
   and bumps both `anon` and the affected schema's counter.

Listening starts automatically whenever the cluster is open. `NotifyChannel`
defaults to `pgsql_cache_invalidate` when empty. To opt out of invalidation
entirely, don't configure the cache (`CacheTTL` or `CacheMax` unset) or use
`cache false` on the handler so reads bypass the cache.

**Writer contract:** external clients that write to the database should emit
`NOTIFY` on this channel after committing. Without NOTIFY (or database
triggers), external writes are only invalidated when `CacheTTL` expires.

### For caddy-graphql consumers

`clusterRuntime` exposes two methods for cache-aware consumers:

- `GenFor(schema string) uint64` — current generation counter for a schema.
  Key cached query results by (sql, args, generation); when the counter bumps,
  cached entries are stale.
- `NotifyChannel() string` — the LISTEN/NOTIFY channel name. Listen on this
  channel to learn when writes occur and invalidate caches immediately.

### Auto-notify triggers (Hasura-compatible)

For complete invalidation without relying on external writers to emit
`NOTIFY`, enable `auto_notify` on a handler (or `AutoNotify: true` in the
`Profile`). On cluster open, the server introspects `information_schema` and
creates a PostgreSQL trigger function + statement-level triggers on every base
table. Any INSERT/UPDATE/DELETE — from this server or any external client —
fires the trigger, which emits `NOTIFY pgsql_cache_invalidate` with a
Hasura-compatible JSON payload:

```json
{"table":"items","op":"INSERT","data":{"id":1},"old":null}
```

The listener parses the payload, bumps the cluster-wide `anon` counter
(invalidating schema-less reads) and, when the table maps to a known schema,
bumps that schema's counter too (invalidating schema-specific reads).

Triggers are idempotent (`CREATE OR REPLACE FUNCTION`, `DROP TRIGGER IF
EXISTS`), so config reloads are safe. Opt-in: creating triggers is DDL and
should be deliberate.

Caddyfile example:

```caddyfile
pgsql {
    connect "postgres://..."
    query   "SELECT * FROM items"
    cache   true
    auto_notify true
}
```

**Hasura wire compatibility:** the NOTIFY payload shape matches Hasura's
event trigger format (`table`, `op`, `data`, `old`), so tools built for
Hasura's `skor` can consume our notifications directly.

## Reusable REST snippet

The image ships `www/rest.caddyfile` at `/etc/caddy/rest.caddyfile`, outside
the served root. Import it at the top level, declare the method matchers once
per site, then import it once per resource:

```caddyfile
import /etc/caddy/rest.caddyfile

:80 {
    @get    method GET
    @post   method POST
    @put    method PUT
    @patch  method PATCH
    @delete method DELETE

    import rest notes app.notes body
}
```

That one line is the whole CRUD surface for `app.notes`:

| Route              | Answers |
|---|---|
| `GET /api/notes`   | `{"rows": [...]}` newest first |
| `POST /api/notes`  | `201` with the created row; the raw request body is the `body` value |
| `GET /api/notes/1` | the row, or `{"rows": []}` when missing |
| `PUT /api/notes/1` | replaces the text column from the raw request body |
| `PATCH /api/notes/1` | updates the text column (empty body keeps the existing value) |
| `DELETE /api/notes/1` | `204` |
| any other method on those paths | `405` |

Arguments are `import rest <resource> <schema.table> <column>`; the column is
exposed as `body` in responses. The table needs `id` (path parameter) and the
named column, e.g. `CREATE TABLE app.notes (id SERIAL PRIMARY KEY, body TEXT
NOT NULL)`. The snippet's handlers name cluster `database main`; rename them
if your cluster is declared under another name.

The shipped `www/Caddyfile` wires exactly this up against `app.notes` plus a
`/api/health` count, taking its DSN from the `PGSQL_DSN` environment variable
(`connect "{env.PGSQL_DSN}"`). It refuses to boot without one.

## Placeholders

PostgreSQL uses `$1, $2, ...` positional parameters. Bind values are resolved
from the request via Caddy placeholders and passed positionally in declaration
order.

## Generation counters

Every successful write bumps a per-schema generation counter. Cached reads are
keyed by the generations of the schemas their SQL names, so a write to one
schema only evicts entries that read it. Queries naming no schema use a
cluster-wide counter.

## Connection pooling

Each cluster opens one connection pool to PostgreSQL. Defaults:

- `MaxOpenConns = min(NumCPU, 8) * 2 + 1`
- `MaxIdleConns = MaxOpenConns / 2` (at least 1)
- `ConnMaxLifetime = 30m`
- `ConnMaxIdleTime = 60s`

Idle connections are pruned after 60 seconds, and connections are recycled by
age after 30 minutes to avoid holding stale connections. Per-cluster overrides
for `pool_max_open`, `pool_max_idle`, and `pool_max_lifetime` can be set
programmatically via the `Profile` struct; Caddyfile support for these is
planned but not yet implemented.

By default `synchronous_commit = off` is set on each cluster, so commits do not
wait for WAL flush. This significantly improves write throughput at the cost of
losing up to `wal_writer_delay` of data on crash. Set `SyncCommit: true` in the
`Profile` to require fsync on every commit.

## GraphQL backend: `graphql.backends.pgsql`

`caddy-pgsql` registers a Caddy module in the `graphql.backends` namespace so
`caddy-graphql` can borrow its connection pool. Build Caddy with both plugins:

```sh
xcaddy build \
  --with github.com/frinknet/caddy-graphql \
  --with github.com/frinknet/caddy-pgsql
```

The backend module ID is `graphql.backends.pgsql`. It implements
`gqlplugin.Backend`: `Dialect()` returns `graphql.Postgres`,
`CanonicalSchema` resolves schema names against the cluster, `Anchor()` exposes
the borrowed `*sql.DB` for introspection, and `Runtime()` adapts the cluster's
`QueryCached`/`WriteStmt`/`GenFor` to `graphql.Runtime`.

Configure it in the Caddyfile graphql block:

```caddyfile
pgsql main {
   connect "host=localhost user=postgres dbname=notes sslmode=disable"
   readonly false
}

localhost:8080 {
   graphql {
      backends {
         pgsql {
            database main
         }
      }
      expose app.notes {
         reads  anonymous user
         writes user
      }
      role anonymous
   }
}
```

Without `graphql.backends.pgsql` registered, `caddy-graphql` cannot resolve a
`pgsql` backend and config load fails with "no backends configured".

## Building

    ./build.sh

produces `<slug>:test` which `./test/e2e.sh` runs against.

## Testing

    sh test/unit.sh        # gofmt, go vet, go test in builder container
    ./test/e2e.sh          # end-to-end against the built image
    ./test/load.sh         # bounded load test against the built image

## License

See `NOTICE` and `LICENSE`.