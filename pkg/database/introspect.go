package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// systemSchemas are PostgreSQL's built-in schemas; triggers are never created on them.
var systemSchemas = map[string]bool{
	"pg_catalog":         true,
	"information_schema": true,
}

// IntrospectTables returns all base tables grouped by schema, excluding system
// schemas. The table names within each schema are sorted.
func IntrospectTables(ctx context.Context, db *sql.DB) (map[string][]string, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT table_schema, table_name
		FROM information_schema.tables
		WHERE table_type = 'BASE TABLE'
		ORDER BY table_schema, table_name
	`)
	if err != nil {
		return nil, fmt.Errorf("pgsql: introspect tables: %w", err)
	}
	defer rows.Close()

	out := map[string][]string{}
	for rows.Next() {
		var schema, table string
		if err := rows.Scan(&schema, &table); err != nil {
			return nil, fmt.Errorf("pgsql: introspect scan: %w", err)
		}
		if systemSchemas[schema] {
			continue
		}
		out[schema] = append(out[schema], table)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("pgsql: introspect rows: %w", err)
	}
	// Sort schemas for deterministic trigger creation order.
	schemas := make([]string, 0, len(out))
	for s := range out {
		schemas = append(schemas, s)
	}
	sort.Strings(schemas)
	sorted := map[string][]string{}
	for _, s := range schemas {
		sorted[s] = out[s]
	}
	return sorted, nil
}

// TableSchema maps a table name to its owning schema.
type TableSchema struct {
	Table  string
	Schema string
}

// IntrospectTableSchemas returns every base table mapped to its schema,
// excluding system schemas.
func IntrospectTableSchemas(ctx context.Context, db *sql.DB) ([]TableSchema, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT table_schema, table_name
		FROM information_schema.tables
		WHERE table_type = 'BASE TABLE'
		ORDER BY table_schema, table_name
	`)
	if err != nil {
		return nil, fmt.Errorf("pgsql: introspect tables: %w", err)
	}
	defer rows.Close()

	var out []TableSchema
	for rows.Next() {
		var schema, table string
		if err := rows.Scan(&schema, &table); err != nil {
			return nil, fmt.Errorf("pgsql: introspect scan: %w", err)
		}
		if systemSchemas[schema] {
			continue
		}
		out = append(out, TableSchema{Table: table, Schema: schema})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("pgsql: introspect rows: %w", err)
	}
	return out, nil
}

// notifyEvent is the Hasura-compatible JSON payload emitted with every NOTIFY.
// It mirrors the event shape that Hasura's skor triggers produce so external
// tools built for Hasura's event triggers can consume our notifications.
type notifyEvent struct {
	Table string `json:"table"`
	Op    string `json:"op"`
	Data  any    `json:"data"`
	Old   any    `json:"old"`
}

// notifyTriggerSQL returns the DDL to create (or replace) the NOTIFY trigger
// function and per-table triggers for the given tables. Each trigger emits a
// Hasura-compatible JSON payload on INSERT/UPDATE/DELETE so external writers
// invalidate cached reads without manually emitting NOTIFY.
func notifyTriggerSQL(channel string, tables []TableSchema) string {
	var b strings.Builder
	fmt.Fprintf(&b, "CREATE OR REPLACE FUNCTION pgsql_cache_notify() RETURNS trigger AS $$\n")
	fmt.Fprintf(&b, "DECLARE\n")
	fmt.Fprintf(&b, "  data jsonb;\n")
	fmt.Fprintf(&b, "  old_data jsonb;\n")
	fmt.Fprintf(&b, "  event jsonb;\n")
	fmt.Fprintf(&b, "BEGIN\n")
	fmt.Fprintf(&b, "  IF TG_OP = 'DELETE' THEN\n")
	fmt.Fprintf(&b, "    data := to_jsonb(OLD);\n")
	fmt.Fprintf(&b, "    old_data := to_jsonb(OLD);\n")
	fmt.Fprintf(&b, "  ELSIF TG_OP = 'UPDATE' THEN\n")
	fmt.Fprintf(&b, "    data := to_jsonb(NEW);\n")
	fmt.Fprintf(&b, "    old_data := to_jsonb(OLD);\n")
	fmt.Fprintf(&b, "  ELSE\n")
	fmt.Fprintf(&b, "    data := to_jsonb(NEW);\n")
	fmt.Fprintf(&b, "    old_data := NULL;\n")
	fmt.Fprintf(&b, "  END IF;\n")
	fmt.Fprintf(&b, "  event := jsonb_build_object(\n")
	fmt.Fprintf(&b, "    'table', TG_TABLE_NAME,\n")
	fmt.Fprintf(&b, "    'op', TG_OP,\n")
	fmt.Fprintf(&b, "    'data', data,\n")
	fmt.Fprintf(&b, "    'old', old_data\n")
	fmt.Fprintf(&b, "  );\n")
	fmt.Fprintf(&b, "  PERFORM pg_notify(%s, event::text);\n", quoteStringLiteral(channel))
	fmt.Fprintf(&b, "  RETURN NULL;\n")
	fmt.Fprintf(&b, "END;\n")
	fmt.Fprintf(&b, "$$ LANGUAGE plpgsql;\n\n")
	for _, ts := range tables {
		fmt.Fprintf(&b, "DROP TRIGGER IF EXISTS pgsql_cache_notify_%s ON %s.%s;\n",
			ts.Table, quoteIdentifier(ts.Schema), quoteIdentifier(ts.Table))
		fmt.Fprintf(&b, "CREATE TRIGGER pgsql_cache_notify_%s\n", ts.Table)
		fmt.Fprintf(&b, "    AFTER INSERT OR UPDATE OR DELETE ON %s.%s\n",
			quoteIdentifier(ts.Schema), quoteIdentifier(ts.Table))
		fmt.Fprintf(&b, "    FOR EACH STATEMENT\n")
		fmt.Fprintf(&b, "    EXECUTE FUNCTION pgsql_cache_notify();\n\n")
	}
	return b.String()
}

// quoteIdentifier safely quotes a SQL identifier by doubling any double quotes.
func quoteIdentifier(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// quoteStringLiteral safely quotes a SQL string literal by escaping single quotes.
func quoteStringLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// ParseNotifyEvent parses a NOTIFY payload into a notifyEvent.
func ParseNotifyEvent(payload string) (notifyEvent, error) {
	var e notifyEvent
	if err := json.Unmarshal([]byte(payload), &e); err != nil {
		return e, err
	}
	return e, nil
}
