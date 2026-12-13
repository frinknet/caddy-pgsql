//go:build graphql

package plugin

import (
	"database/sql"
	"testing"
	"time"

	"github.com/frinknet/caddy-graphql/pkg/graphql"
	gqlplugin "github.com/frinknet/caddy-graphql/pkg/plugin"

	dbpkg "github.com/frinknet/caddy-pgsql/pkg/database"
)

func TestPgsqlBackendCaddyModule(t *testing.T) {
	m := pgsqlBackend{}.CaddyModule()
	if m.ID != "graphql.backends.pgsql" {
		t.Fatalf("module ID = %q, want graphql.backends.pgsql", m.ID)
	}
	if m.New == nil {
		t.Error("module New constructor is nil")
	}
}

func TestPgsqlBackendDialect(t *testing.T) {
	b := &pgsqlBackend{site: &clusterRuntime{name: "main"}}
	if b.Dialect() != graphql.Postgres {
		t.Errorf("Dialect() = %v, want graphql.Postgres", b.Dialect())
	}
}

func TestPgsqlBackendCanonicalSchema(t *testing.T) {
	site := &clusterRuntime{
		name:    "main",
		schemas: map[string]string{"public": "public", "app_data": "app_data"},
	}
	b := &pgsqlBackend{Database: "main", site: site}

	// Any non-empty schema name is accepted as-is (PostgreSQL clusters can
	// access every schema in the connected database).
	if name, ok := b.CanonicalSchema("public"); !ok || name != "public" {
		t.Errorf("CanonicalSchema(public) = %q, %v, want %q, true", name, ok, "public")
	}

	// Case is preserved; the name is returned as-is.
	if name, ok := b.CanonicalSchema("PUBLIC"); !ok || name != "PUBLIC" {
		t.Errorf("CanonicalSchema(PUBLIC) = %q, %v, want %q, true", name, ok, "PUBLIC")
	}

	// Unknown schemas are still accepted (they exist in the connected DB).
	if name, ok := b.CanonicalSchema("nope"); !ok || name != "nope" {
		t.Errorf("CanonicalSchema(nope) = %q, %v, want %q, true", name, ok, "nope")
	}

	// Empty name is not valid.
	if name, ok := b.CanonicalSchema(""); ok || name != "" {
		t.Errorf("CanonicalSchema(\"\") = %q, %v, want %q, false", name, ok, "")
	}
}

func TestPgsqlBackendAnchor(t *testing.T) {
	site := &clusterRuntime{
		name:    "main",
		cluster: dbpkg.NewCluster(dbpkg.Profile{}),
	}
	b := &pgsqlBackend{site: site}

	if b.Anchor() != nil {
		t.Errorf("Anchor() = %v, want nil (no anchor opened)", b.Anchor())
	}

	var _ *sql.DB = b.Anchor()
}

func TestPgsqlBackendRuntime(t *testing.T) {
	site := &clusterRuntime{
		name:    "main",
		cluster: dbpkg.NewCluster(dbpkg.Profile{}),
	}
	b := &pgsqlBackend{site: site}

	rt := b.Runtime()
	if rt == nil {
		t.Fatal("Runtime() returned nil")
	}

	// Watch returns a signaled channel immediately for initial subscription.
	watch := rt.Watch("public")
	select {
	case <-watch:
		// expected
	case <-time.After(50 * time.Millisecond):
		t.Fatal("Watch(public) did not signal within 50ms")
	}
}

var _ gqlplugin.Backend = (*pgsqlBackend)(nil)
var _ graphql.Runtime = (*pgsqlRuntime)(nil)
