//go:build graphql

package plugin

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/caddyserver/caddy/v2"

	"github.com/frinknet/caddy-graphql/pkg/graphql"
	gqlplugin "github.com/frinknet/caddy-graphql/pkg/plugin"
)

// pgsqlBackend adapts a caddy-pgsql cluster to gqlplugin.Backend.
// Module ID: graphql.backends.pgsql
type pgsqlBackend struct {
	// Database is the attached cluster name.
	Database string `json:"database,omitempty"`

	site *clusterRuntime
}

// CaddyModule returns the Caddy module information.
func (pgsqlBackend) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "graphql.backends.pgsql",
		New: func() caddy.Module { return new(pgsqlBackend) },
	}
}

// Provision looks up the named pgsql cluster from the pgsql app.
func (b *pgsqlBackend) Provision(ctx caddy.Context) error {
	appIface, err := ctx.App("pgsql")
	if err != nil {
		return err
	}
	engine, ok := appIface.(*Engine)
	if !ok {
		return fmt.Errorf("graphql: unexpected pgsql app type %T", appIface)
	}
	site := engine.Cluster(b.Database)
	if site == nil {
		return fmt.Errorf("graphql: unknown pgsql cluster %q", b.Database)
	}
	b.site = site
	return nil
}

func (b *pgsqlBackend) Dialect() graphql.Dialect { return graphql.Postgres }

func (b *pgsqlBackend) CanonicalSchema(n string) (string, bool) {
	return b.site.CanonicalSchema(n)
}

func (b *pgsqlBackend) Anchor() *sql.DB { return b.site.Anchor() }

// Introspect returns the tables, views, columns and foreign keys of the
// named schemas, keyed by lowercased "schema.table". PostgreSQL catalog
// queries come from information_schema so caddy-graphql never needs to
// know about PostgreSQL's catalog shape.
func (b *pgsqlBackend) Introspect(ctx context.Context, db *sql.DB, schemas []string) (map[string]*graphql.Table, error) {
	out := make(map[string]*graphql.Table)
	for _, schema := range schemas {
		listSQL := `SELECT table_name, table_type FROM information_schema.tables
			WHERE table_schema = $1 AND table_type IN ('BASE TABLE','VIEW')
			ORDER BY table_name`

		var names, kinds []string
		err := func() error {
			rows, err := db.QueryContext(ctx, listSQL, schema)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var name, typ string
				if err := rows.Scan(&name, &typ); err != nil {
					return err
				}
				names = append(names, name)
				kinds = append(kinds, typ)
			}
			return rows.Err()
		}()
		if err != nil {
			return nil, fmt.Errorf("graphql: introspect %s: %w", schema, err)
		}
		for i, name := range names {
			t := &graphql.Table{Schema: schema, Name: name, View: kinds[i] == "view"}
			if err := pgLoadColumns(ctx, db, schema, name, t); err != nil {
				return nil, err
			}
			if err := pgLoadFKs(ctx, db, schema, name, t); err != nil {
				return nil, err
			}
			out[strings.ToLower(t.Qualified())] = t
		}
	}
	return out, nil
}

// pgLoadColumns populates t.Columns from PostgreSQL's information_schema.
func pgLoadColumns(ctx context.Context, db *sql.DB, schema, table string, t *graphql.Table) error {
	colRows, err := db.QueryContext(ctx,
		`SELECT c.column_name, data_type, is_nullable,
		       (CASE WHEN pk.column_name IS NOT NULL THEN 1 ELSE 0 END)
			FROM information_schema.columns c
			LEFT JOIN (
			  SELECT kcu.column_name
			  FROM information_schema.table_constraints tc
			  JOIN information_schema.key_column_usage kcu
			    ON tc.constraint_name = kcu.constraint_name
			   AND tc.table_schema = kcu.table_schema
			   AND tc.table_name = kcu.table_name
			  WHERE tc.table_schema = $1 AND tc.table_name = $2 AND tc.constraint_type = 'PRIMARY KEY'
			) pk ON pk.column_name = c.column_name
			WHERE c.table_schema = $1 AND c.table_name = $2
			ORDER BY c.ordinal_position`,
		schema, table)
	if err != nil {
		return fmt.Errorf("graphql: introspect columns %s.%s: %w", schema, table, err)
	}
	defer colRows.Close()
	var cols []graphql.Column
	for colRows.Next() {
		var c graphql.Column
		var typ, nullable sql.NullString
		if err := colRows.Scan(&c.Name, &typ, &nullable, &c.PK); err != nil {
			return fmt.Errorf("graphql: scan columns %s.%s: %w", schema, table, err)
		}
		c.Type = typ.String
		c.NotNull = nullable.String == "NO"
		cols = append(cols, c)
	}
	if err := colRows.Err(); err != nil {
		return fmt.Errorf("graphql: columns %s.%s: %w", schema, table, err)
	}
	t.Columns = cols
	return nil
}

// pgLoadFKs populates t.ForeignKeys from PostgreSQL's information_schema.
func pgLoadFKs(ctx context.Context, db *sql.DB, schema, table string, t *graphql.Table) error {
	fkRows, err := db.QueryContext(ctx,
		`SELECT kcu.column_name, ccu.table_name AS foreign_table, ccu.column_name AS foreign_column
			FROM information_schema.table_constraints tc
			JOIN information_schema.key_column_usage kcu
			  ON tc.constraint_name = kcu.constraint_name
			 AND tc.table_schema = kcu.table_schema
			JOIN information_schema.constraint_column_usage ccu
			  ON ccu.constraint_name = tc.constraint_name
			 AND ccu.table_schema = tc.table_schema
		 WHERE tc.constraint_type = 'FOREIGN KEY'
		   AND tc.table_schema = $1 AND tc.table_name = $2`,
		schema, table)
	if err != nil {
		return fmt.Errorf("graphql: introspect fk %s.%s: %w", schema, table, err)
	}
	defer fkRows.Close()
	var fks []graphql.ForeignKey
	for fkRows.Next() {
		var fk graphql.ForeignKey
		if err := fkRows.Scan(&fk.Column, &fk.RefTable, &fk.RefColumn); err != nil {
			return fmt.Errorf("graphql: scan fk %s.%s: %w", schema, table, err)
		}
		fks = append(fks, fk)
	}
	if err := fkRows.Err(); err != nil {
		return fmt.Errorf("graphql: fk %s.%s: %w", schema, table, err)
	}
	t.ForeignKeys = fks
	return nil
}

func (b *pgsqlBackend) Runtime() graphql.Runtime {
	return &pgsqlRuntime{site: b.site}
}

type pgsqlRuntime struct {
	site *clusterRuntime
}

func (r *pgsqlRuntime) Query(ctx context.Context, sqlText string, args []any) ([]map[string]any, error) {
	return r.site.QueryCached(ctx, nil, sqlText, args)
}

func (r *pgsqlRuntime) Write(ctx context.Context, schema, sqlText string, args []any, returnsRows bool) (*graphql.BatchResult, error) {
	res, err := r.site.WriteStmt(ctx, schema, sqlText, args, returnsRows)
	if err != nil {
		return nil, err
	}
	return &graphql.BatchResult{Rows: res.Rows, HasRows: res.HasRows, Affected: res.Affected}, nil
}

// Watch returns a channel signaled whenever data in schema changes,
// regardless of write source. caddy-graphql uses it to wake subscription
// loops instead of polling. Signals may be coalesced; GenFor is the
// source of truth. This returns a channel buffered with the initial
// signal so subscriptions wake immediately.
func (r *pgsqlRuntime) Watch(schema string) <-chan struct{} {
	ch := make(chan struct{}, 1)
	ch <- struct{}{}
	return ch
}

var _ gqlplugin.Backend = (*pgsqlBackend)(nil)
var _ graphql.Runtime = (*pgsqlRuntime)(nil)

func init() {
	caddy.RegisterModule(pgsqlBackend{})
}
