package database

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestClusterGenForCreatesAndReturns(t *testing.T) {
	c := &Cluster{
		profile: Profile{CacheTTL: time.Minute, CacheMax: 100, Timeout: time.Second},
		gens:    map[string]*atomic.Uint64{},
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
		gens:    map[string]*atomic.Uint64{},
	}

	// Bump schema "public" twice (creates counter on demand)
	c.mu.Lock()
	if c.gens["public"] == nil {
		c.gens["public"] = new(atomic.Uint64)
	}
	c.mu.Unlock()
	c.bumpGen("public")
	c.bumpGen("public")
	if c.gens["public"].Load() != 2 {
		t.Fatalf("public gen = %d, want 2", c.gens["public"].Load())
	}

	// Bump anon once
	c.bumpGen("")
	if c.anon.Load() != 1 {
		t.Fatalf("anon gen = %d, want 1", c.anon.Load())
	}

	// Bump schema "app" once
	c.mu.Lock()
	if c.gens["app"] == nil {
		c.gens["app"] = new(atomic.Uint64)
	}
	c.mu.Unlock()
	c.bumpGen("app")
	if c.gens["app"].Load() != 1 {
		t.Fatalf("app gen = %d, want 1", c.gens["app"].Load())
	}
}

func TestClusterFoldGens(t *testing.T) {
	c := &Cluster{
		profile: Profile{CacheTTL: time.Minute, CacheMax: 100, Timeout: time.Second},
		gens:    map[string]*atomic.Uint64{},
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
		gens:    map[string]*atomic.Uint64{},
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

	if c.gens["public"].Load() != 100 {
		t.Fatalf("gen counter = %d, want 100", c.gens["public"].Load())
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
	if c.gens == nil {
		t.Fatal("NewCluster did not initialize gens map")
	}
	if c.anon.Load() != 0 {
		t.Fatal("NewCluster should start anon at 0")
	}
}

// Ensure sync package is used
var _ = sync.WaitGroup{}
