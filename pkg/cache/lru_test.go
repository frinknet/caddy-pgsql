package cache

import (
	"sync"
	"testing"
	"time"
)

func TestKeyDeterministic(t *testing.T) {
	k1 := Key(1, "SELECT * FROM foo", []any{int64(42), "bar"})
	k2 := Key(1, "SELECT * FROM foo", []any{int64(42), "bar"})
	if k1 != k2 {
		t.Fatalf("Key not deterministic: %d vs %d", k1, k2)
	}
}

func TestKeyDifferentGen(t *testing.T) {
	k1 := Key(1, "SELECT 1", nil)
	k2 := Key(2, "SELECT 1", nil)
	if k1 == k2 {
		t.Fatal("Key should differ for different generations")
	}
}

func TestKeyDifferentSQL(t *testing.T) {
	k1 := Key(1, "SELECT 1", nil)
	k2 := Key(1, "SELECT 2", nil)
	if k1 == k2 {
		t.Fatal("Key should differ for different SQL")
	}
}

func TestKeyDifferentArgs(t *testing.T) {
	k1 := Key(1, "SELECT 1", []any{int64(42)})
	k2 := Key(1, "SELECT 1", []any{int64(43)})
	if k1 == k2 {
		t.Fatal("Key should differ for different args")
	}
}

func TestKeyStringArgs(t *testing.T) {
	k1 := Key(1, "SELECT 1", []any{"hello"})
	k2 := Key(1, "SELECT 1", []any{"world"})
	if k1 == k2 {
		t.Fatal("Key should differ for different string args")
	}
}

func TestKeyNilArgs(t *testing.T) {
	k1 := Key(1, "SELECT 1", []any{nil})
	k2 := Key(1, "SELECT 1", []any{int64(42)})
	if k1 == k2 {
		t.Fatal("Key should differ for nil vs int args")
	}
}

func TestLRUBasic(t *testing.T) {
	c := New(3)

	// Put entries
	c.Put(1, "one", time.Hour)
	c.Put(2, "two", time.Hour)
	c.Put(3, "three", time.Hour)

	// Get them back - this updates LRU order
	v, ok := c.Get(1)
	if !ok || v != "one" {
		t.Fatalf("Get(1) = %v, %v, want one, true", v, ok)
	}
	v, ok = c.Get(2)
	if !ok || v != "two" {
		t.Fatalf("Get(2) = %v, %v, want two, true", v, ok)
	}
	v, ok = c.Get(3)
	if !ok || v != "three" {
		t.Fatalf("Get(3) = %v, %v, want three, true", v, ok)
	}

	// After accessing all three, entry 1 is LRU (accessed first)
	// Adding a 4th should evict entry 1
	c.Put(4, "four", time.Hour)
	_, ok = c.Get(1)
	if ok {
		t.Fatal("entry 1 should have been evicted (LRU)")
	}
	// Entries 2, 3, 4 should still be present
	_, ok = c.Get(2)
	if !ok {
		t.Fatal("entry 2 should still be present")
	}
	_, ok = c.Get(3)
	if !ok {
		t.Fatal("entry 3 should still be present")
	}
	_, ok = c.Get(4)
	if !ok {
		t.Fatal("entry 4 should be present")
	}
}

func TestLRUGetMiss(t *testing.T) {
	c := New(10)
	v, ok := c.Get(999)
	if ok {
		t.Fatalf("Get(999) should miss, got %v", v)
	}
}

func TestLRUPutOverwrite(t *testing.T) {
	c := New(10)
	c.Put(1, "one", time.Hour)
	c.Put(1, "ONE", time.Hour)
	v, ok := c.Get(1)
	if !ok || v != "ONE" {
		t.Fatalf("Get(1) after overwrite = %v, %v, want ONE, true", v, ok)
	}
}

func TestLRUExpiration(t *testing.T) {
	c := New(10)
	c.Put(1, "one", 10*time.Millisecond)
	v, ok := c.Get(1)
	if !ok || v != "one" {
		t.Fatalf("Get(1) before expiry = %v, %v, want one, true", v, ok)
	}
	time.Sleep(20 * time.Millisecond)
	_, ok = c.Get(1)
	if ok {
		t.Fatal("entry should be expired after TTL")
	}
}

func TestLRUScopeLimit(t *testing.T) {
	c := New(100)
	c.SetScopeLimit("app", 2)

	c.PutScoped(1, "app", "one", time.Hour)
	c.PutScoped(2, "app", "two", time.Hour)
	c.PutScoped(3, "app", "three", time.Hour) // should evict entry 1

	_, ok := c.Get(1)
	if ok {
		t.Fatal("entry 1 should be evicted by scope limit")
	}
	_, ok = c.Get(2)
	if !ok {
		t.Fatal("entry 2 should still be present")
	}
	_, ok = c.Get(3)
	if !ok {
		t.Fatal("entry 3 should still be present")
	}
}

func TestLRUUpdateScope(t *testing.T) {
	c := New(100)

	// Put entry with no scope
	c.Put(1, "one", time.Hour)
	// Update with scope "app"
	c.PutScoped(1, "app", "ONE", time.Hour)

	v, ok := c.Get(1)
	if !ok || v != "ONE" {
		t.Fatalf("Get(1) after scope update = %v, %v, want ONE, true", v, ok)
	}
}

func TestNewZeroMax(t *testing.T) {
	c := New(0)
	if c.max != 1000 {
		t.Fatalf("New(0) max = %d, want 1000", c.max)
	}
}

func BenchmarkLRUGet(b *testing.B) {
	c := New(1000)
	for i := 0; i < 1000; i++ {
		c.Put(uint64(i), i, time.Hour)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = c.Get(uint64(i % 1000))
	}
}

func BenchmarkLRUPut(b *testing.B) {
	c := New(1000)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.Put(uint64(i), i, time.Hour)
	}
}

func TestLRUConcurrent(t *testing.T) {
	c := New(100)
	var wg sync.WaitGroup

	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c.Put(uint64(i), i, time.Hour)
		}(i)
	}
	wg.Wait()

	for i := 0; i < 50; i++ {
		v, ok := c.Get(uint64(i))
		if !ok {
			t.Fatalf("Get(%d) should succeed", i)
		}
		if v != i {
			t.Fatalf("Get(%d) = %v, want %d", i, v, i)
		}
	}
}

func BenchmarkShardedLRUGet(b *testing.B) {
	c := NewSharded(1000)
	for i := 0; i < 1000; i++ {
		c.Put(uint64(i), i, time.Hour)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = c.Get(uint64(i % 1000))
	}
}

func BenchmarkShardedLRUPut(b *testing.B) {
	c := NewSharded(1000)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.Put(uint64(i), i, time.Hour)
	}
}

func BenchmarkShardedLRUConcurrent(b *testing.B) {
	c := NewSharded(1000)
	for i := 0; i < 1000; i++ {
		c.Put(uint64(i), i, time.Hour)
	}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			_, _ = c.Get(uint64(i % 1000))
			i++
		}
	})
}

func BenchmarkCacheKey(b *testing.B) {
	args := []any{int64(1), "two", int64(3), nil}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		Key(uint64(i), "SELECT * FROM items WHERE a = $1 AND b = $2 AND c = $3 AND d IS $4", args)
	}
}
