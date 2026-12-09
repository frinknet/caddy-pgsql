package cache

import (
	"testing"
)

func TestKeyArgsDifferentiateTypes(t *testing.T) {
	// int64(42) and int(42) should produce different keys
	k1 := Key(0, "SELECT 1", []any{int64(42)})
	k2 := Key(0, "SELECT 1", []any{42})
	if k1 == k2 {
		t.Fatal("int64 and int should produce different keys")
	}
}

func TestKeyBoolDifferentiates(t *testing.T) {
	k1 := Key(0, "SELECT 1", []any{true})
	k2 := Key(0, "SELECT 1", []any{false})
	if k1 == k2 {
		t.Fatal("true and false should produce different keys")
	}
}

func TestKeyMultipleArgsOrderMatters(t *testing.T) {
	k1 := Key(0, "SELECT 1", []any{int64(1), int64(2)})
	k2 := Key(0, "SELECT 1", []any{int64(2), int64(1)})
	if k1 == k2 {
		t.Fatal("arg order should matter")
	}
}

func TestKeyLargeGen(t *testing.T) {
	k1 := Key(uint64(1<<63), "SELECT 1", nil)
	k2 := Key(uint64(0), "SELECT 1", nil)
	if k1 == k2 {
		t.Fatal("large gens should produce different keys")
	}
}

func BenchmarkKey(b *testing.B) {
	args := []any{int64(42), "bar", int64(7), "baz"}
	sql := "SELECT * FROM foo WHERE a = $1 AND b = $2 AND c = $3 AND d = $4"
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = Key(1, sql, args)
	}
}
