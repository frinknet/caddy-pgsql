# caddy-pgsql

`caddy-pgsql` is a Caddy v2 plugin that exposes a PostgreSQL database over an
HTTP request handler. It is a backend for `caddy-graphql` and shares that
consumer's `Site`/`Runtime`/`Dialect` contract.

## Modules

| Module ID | Type | Purpose |
|---|---|---|
| `pgsql` | App | Owns connection pools per declared database cluster. |
| `http.handlers.pgsql` | HTTP handler | Runs one SQL statement per request against a named cluster. |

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

## Building

    ./build.sh

produces `<slug>:test` which `./test/e2e.sh` runs against.

## Testing

    sh test/unit.sh        # gofmt, go vet, go test in builder container
    ./test/e2e.sh          # end-to-end against the built image
    ./test/load.sh         # bounded load test against the built image

## License

See `NOTICE` and `LICENSE`.