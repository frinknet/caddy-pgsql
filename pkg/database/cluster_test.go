package database

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestClusterGenForCreatesAndReturns(t *testing.T) {
	c := &Cluster{
		profile: Profile{CacheTTL: time.Minute, CacheMax: 100, Timeout: time.Second},
		gens:    sync.Map{},
	}

	g1 := c.GenFor("public")
	g2 := c.GenFor("public")
	if g1 != g2 {
		t.Fatal("GenFor should return the same counter for the same schema")
	}

	g3 := c.GenFor("app")
	if g3 == g1 {
		t.Fatal("GenFor should return different counters for different schemas")
	}
	if g3.Load() != 0 {
		t.Fatal("new generation counter should start at 0")
	}
}

func TestClusterGen(t *testing.T) {
	c := &Cluster{
		profile: Profile{CacheTTL: time.Minute, CacheMax: 100, Timeout: time.Second},
	}

	before := c.Gen()
	c.anon.Add(1)
	after := c.Gen()
	if after <= before {
		t.Fatal("Gen should be monotonic")
	}
}

func TestClusterBumpGen(t *testing.T) {
	c := &Cluster{
		profile: Profile{CacheTTL: time.Minute, CacheMax: 100, Timeout: time.Second},
		gens:    sync.Map{},
	}

	// Bump schema "public" twice (creates counter on demand)
	c.bumpGen("public")
	c.bumpGen("public")
	g, _ := c.gens.Load("public")
	if g.(*atomic.Uint64).Load() != 2 {
		t.Fatalf("public gen = %d, want 2", g.(*atomic.Uint64).Load())
	}

	// Bump anon once
	c.bumpGen("")
	if c.anon.Load() != 1 {
		t.Fatalf("anon gen = %d, want 1", c.anon.Load())
	}

	// Bump schema "app" once
	c.bumpGen("app")
	g, _ = c.gens.Load("app")
	if g.(*atomic.Uint64).Load() != 1 {
		t.Fatalf("app gen = %d, want 1", g.(*atomic.Uint64).Load())
	}
}

func TestClusterFoldGens(t *testing.T) {
	c := &Cluster{
		profile: Profile{CacheTTL: time.Minute, CacheMax: 100, Timeout: time.Second},
		gens:    sync.Map{},
	}

	// Empty schemas uses anon directly (no hash)
	if key0 := c.foldGens(nil); key0 != c.anon.Load() {
		t.Fatalf("foldGens(nil) = %d, want anon %d", key0, c.anon.Load())
	}
	c.anon.Add(1)
	if key1 := c.foldGens(nil); key1 != c.anon.Load() {
		t.Fatalf("foldGens(nil) = %d, want anon %d", key1, c.anon.Load())
	}

	// Schema-specific gens
	c.bumpGen("public")
	key2 := c.foldGens([]string{"public"})
	c.bumpGen("public")
	key3 := c.foldGens([]string{"public"})
	if key3 == key2 {
		t.Fatal("foldGens should change when schema gen changes")
	}

	// Same schemas, same hash
	key4 := c.foldGens([]string{"public"})
	if key4 != key3 {
		t.Fatal("foldGens should be deterministic for same input")
	}

	// Different schemas, different hash
	key5 := c.foldGens([]string{"app"})
	if key5 == key3 {
		t.Fatal("foldGens should differ for different schemas")
	}
}

func TestClusterClose(t *testing.T) {
	c := &Cluster{
		profile: Profile{CacheTTL: time.Minute, CacheMax: 100, Timeout: time.Second},
	}
	// Close on cluster without anchor should not panic
	if err := c.Close(); err != nil {
		t.Fatalf("Close on nil anchor: %v", err)
	}
	// Close again should be idempotent
	if err := c.Close(); err != nil {
		t.Fatal("Close should be idempotent")
	}
}

func TestClusterWritable(t *testing.T) {
	c := &Cluster{
		profile:  Profile{CacheTTL: time.Minute, CacheMax: 100, Timeout: time.Second},
		writable: map[string]bool{"public": true, "app": false},
	}

	w := c.Writable()
	if !w["public"] {
		t.Fatal("public should be writable")
	}
	if w["app"] {
		t.Fatal("app should not be writable")
	}
	if len(w) != 2 {
		t.Fatalf("expected 2 writable entries, got %d", len(w))
	}

	// Mutation of returned map shouldn't affect original
	delete(w, "public")
	if !c.writable["public"] {
		t.Fatal("original map should not be affected by returned map mutation")
	}
}

func TestClusterConcurrentGen(t *testing.T) {
	c := &Cluster{
		profile: Profile{CacheTTL: time.Minute, CacheMax: 100, Timeout: time.Second},
		gens:    sync.Map{},
	}

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			g := c.GenFor("public")
			g.Add(1)
		}()
	}
	wg.Wait()

	g, _ := c.gens.Load("public")
	if g.(*atomic.Uint64).Load() != 100 {
		t.Fatalf("gen counter = %d, want 100", g.(*atomic.Uint64).Load())
	}
}

func TestNewCluster(t *testing.T) {
	profile := Profile{
		CacheTTL: time.Minute,
		CacheMax: 100,
		Timeout:  time.Second,
		ReadOnly: false,
	}
	c := NewCluster(profile)
	if c == nil {
		t.Fatal("NewCluster returned nil")
	}
	if c.profile != profile {
		t.Fatal("NewCluster did not set profile correctly")
	}
	if c.writable == nil {
		t.Fatal("NewCluster did not initialize writable map")
	}
	if c.anon.Load() != 0 {
		t.Fatal("NewCluster should start anon at 0")
	}
}

// Ensure sync package is used
var _ = sync.WaitGroup{}

func TestClusterBumpGenIsolation(t *testing.T) {
	c := &Cluster{
		profile: Profile{CacheTTL: time.Minute, CacheMax: 100, Timeout: time.Second},
		gens:    sync.Map{},
	}

	// Bump "public" twice
	c.bumpGen("public")
	c.bumpGen("public")
	gp, _ := c.gens.Load("public")
	if gp.(*atomic.Uint64).Load() != 2 {
		t.Fatalf("public gen = %d, want 2", gp.(*atomic.Uint64).Load())
	}

	// "app" should still be at 0
	ga, _ := c.gens.Load("app")
	if ga != nil {
		t.Fatal("app gen should not exist until bumped")
	}

	// Anon should still be at 0
	if c.anon.Load() != 0 {
		t.Fatal("anon gen should stay at 0 when bumping named schemas")
	}

	// Bump anon once
	c.bumpGen("")
	if c.anon.Load() != 1 {
		t.Fatalf("anon gen = %d, want 1", c.anon.Load())
	}

	// "public" should still be at 2
	gp, _ = c.gens.Load("public")
	if gp.(*atomic.Uint64).Load() != 2 {
		t.Fatalf("public gen = %d, want 2 after anon bump", gp.(*atomic.Uint64).Load())
	}
}

func TestNotifyTriggerSQL(t *testing.T) {
	ddl := notifyTriggerSQL("pgsql_cache_invalidate", []TableSchema{
		{Table: "items", Schema: "public"},
		{Table: "users", Schema: "public"},
	})

	// Should create the trigger function (Hasura-compatible, shared across tables)
	if !strings.Contains(ddl, "CREATE OR REPLACE FUNCTION pgsql_cache_notify()") {
		t.Error("DDL should create the trigger function")
	}
	// Should emit NOTIFY with JSON event payload (Hasura-compatible)
	if !strings.Contains(ddl, "PERFORM pg_notify('pgsql_cache_invalidate', event::text)") {
		t.Error("DDL should call pg_notify with event::text payload")
	}
	// Payload should include table, op, data, old
	if !strings.Contains(ddl, "'table', TG_TABLE_NAME") {
		t.Error("DDL payload should include table name")
	}
	if !strings.Contains(ddl, "'op', TG_OP") {
		t.Error("DDL payload should include op")
	}
	if !strings.Contains(ddl, "'data', data") {
		t.Error("DDL payload should include data")
	}
	if !strings.Contains(ddl, "'old', old_data") {
		t.Error("DDL payload should include old data")
	}
	// Should create triggers for each table
	if !strings.Contains(ddl, "CREATE TRIGGER pgsql_cache_notify_items") {
		t.Error("DDL should create trigger for items table")
	}
	if !strings.Contains(ddl, "CREATE TRIGGER pgsql_cache_notify_users") {
		t.Error("DDL should create trigger for users table")
	}
	// Should be FOR EACH STATEMENT (not per row)
	if !strings.Contains(ddl, "FOR EACH STATEMENT") {
		t.Error("DDL should use FOR EACH STATEMENT")
	}
	// Should be idempotent: DROP TRIGGER IF EXISTS
	if !strings.Contains(ddl, "DROP TRIGGER IF EXISTS pgsql_cache_notify_items") {
		t.Error("DDL should drop existing trigger before creating")
	}
	// All three DML ops must fire the trigger, with TG_OP branches for each.
	if !strings.Contains(ddl, "AFTER INSERT OR UPDATE OR DELETE") {
		t.Error("DDL should fire on INSERT, UPDATE and DELETE")
	}
	for _, op := range []string{"IF TG_OP = 'DELETE'", "ELSIF TG_OP = 'UPDATE'"} {
		if !strings.Contains(ddl, op) {
			t.Errorf("DDL missing %q branch", op)
		}
	}
}

func TestNotifyTriggerSQLQuotesIdentifiers(t *testing.T) {
	// Schema/table names with special characters should be quoted
	ddl := notifyTriggerSQL("ch", []TableSchema{{Table: "my-table", Schema: "my-schema"}})
	if !strings.Contains(ddl, `"my-schema"`) {
		t.Error("schema with hyphen should be quoted")
	}
	if !strings.Contains(ddl, `"my-table"`) {
		t.Error("table with hyphen should be quoted")
	}
	// Channel with single quote should be escaped in string literal
	ddl2 := notifyTriggerSQL("ch'annel", []TableSchema{{Table: "t", Schema: "public"}})
	if !strings.Contains(ddl2, "pg_notify('ch''annel'") {
		t.Error("channel with single quote should be escaped")
	}
}

func TestParseNotifyEvent(t *testing.T) {
	// Valid Hasura event
	e, err := ParseNotifyEvent(`{"table":"items","op":"INSERT","data":{"id":1},"old":null}`)
	if err != nil {
		t.Fatalf("ParseNotifyEvent: %v", err)
	}
	if e.Table != "items" || e.Op != "INSERT" {
		t.Fatalf("event = %+v, want table=items op=INSERT", e)
	}

	// Invalid JSON
	if _, err := ParseNotifyEvent("not json"); err == nil {
		t.Error("ParseNotifyEvent should fail on invalid JSON")
	}

	// Empty string
	if _, err := ParseNotifyEvent(""); err == nil {
		t.Error("ParseNotifyEvent should fail on empty string")
	}
}

func TestClusterHandleNotify(t *testing.T) {
	c := &Cluster{
		profile: Profile{CacheTTL: time.Minute, CacheMax: 100, Timeout: time.Second},
		gens:    sync.Map{},
		anon:    atomic.Uint64{},
	}
	c.tables.Store("items", "public")
	c.tables.Store("users", "app")

	// Valid Hasura event for "items" table in "public" schema
	// bumps both anon (schema-less reads) and public (schema-specific reads)
	c.handleNotify(`{"table":"items","op":"INSERT","data":{"id":1},"old":null}`)
	gp, _ := c.gens.Load("public")
	if gp.(*atomic.Uint64).Load() != 1 {
		t.Fatalf("public gen = %d, want 1 after items insert", gp.(*atomic.Uint64).Load())
	}
	if c.anon.Load() != 1 {
		t.Fatalf("anon gen = %d, want 1 after schema-specific notify", c.anon.Load())
	}

	// Valid Hasura event for "users" table in "app" schema
	c.handleNotify(`{"table":"users","op":"DELETE","data":null,"old":{"id":2}}`)
	ga, _ := c.gens.Load("app")
	if ga.(*atomic.Uint64).Load() != 1 {
		t.Fatalf("app gen = %d, want 1 after users delete", ga.(*atomic.Uint64).Load())
	}
	if gp.(*atomic.Uint64).Load() != 1 {
		t.Fatalf("public gen = %d, want 1 after app schema change", gp.(*atomic.Uint64).Load())
	}
	if c.anon.Load() != 2 {
		t.Fatalf("anon gen = %d, want 2 after two schema-specific notifies", c.anon.Load())
	}

	// Empty payload (manual NOTIFY) bumps anon only
	c.handleNotify("")
	if c.anon.Load() != 3 {
		t.Fatalf("anon gen = %d, want 3 after empty notify", c.anon.Load())
	}

	// Invalid JSON bumps anon only
	c.handleNotify("not json")
	if c.anon.Load() != 4 {
		t.Fatalf("anon gen = %d, want 4 after invalid json notify", c.anon.Load())
	}

	// Unknown table bumps anon only
	c.handleNotify(`{"table":"unknown","op":"INSERT","data":{},"old":null}`)
	if c.anon.Load() != 5 {
		t.Fatalf("anon gen = %d, want 5 after unknown table notify", c.anon.Load())
	}

	// Valid JSON with no table (e.g. `{}`) takes the anon-only branch.
	c.handleNotify(`{}`)
	if c.anon.Load() != 6 {
		t.Fatalf("anon gen = %d, want 6 after empty-object notify", c.anon.Load())
	}
}

func TestClusterHandleNotifyNoTablesMap(t *testing.T) {
	// Without AutoNotify the tables map is empty (it is only populated when
	// triggers are created at open). A Hasura event then bumps anon only and
	// must not create schema counters: schema-keyed readers are unaffected,
	// which is the documented fallback for external events.
	c := &Cluster{
		profile: Profile{CacheTTL: time.Minute, CacheMax: 100, Timeout: time.Second},
		gens:    sync.Map{},
		anon:    atomic.Uint64{},
	}
	c.handleNotify(`{"table":"items","op":"UPDATE","data":{"id":1},"old":{"id":1}}`)
	if c.anon.Load() != 1 {
		t.Fatalf("anon gen = %d, want 1", c.anon.Load())
	}
	if _, ok := c.gens.Load("public"); ok {
		t.Error("schema counter created without a tables entry")
	}
}
