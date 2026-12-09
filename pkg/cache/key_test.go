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
