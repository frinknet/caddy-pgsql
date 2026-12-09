package database

import (
	"context"
	"errors"
	"io"
	"strconv"
	"testing"
	"time"
)

func TestProfileDeadline(t *testing.T) {
	ctx := context.Background()

	// Zero timeout returns same context
	ctx2, cancel := Profile{Timeout: 0}.deadline(ctx)
	if ctx2 != ctx {
		t.Fatal("zero timeout should return same context")
	}
	cancel()

	// Positive timeout returns child context
	ctx3, cancel := Profile{Timeout: 5 * time.Second}.deadline(ctx)
	if ctx3 == ctx {
		t.Fatal("positive timeout should return child context")
	}
	cancel()
}

func TestScanRowsWithMock(t *testing.T) {
	rows := &mockRows{
		cols: []string{"id", "name"},
		data: [][]any{
			{int64(1), "alice"},
			{int64(2), "bob"},
		},
	}

	out, err := ScanRows(rows)
	if err != nil {
		t.Fatalf("ScanRows: %v", err)
	}

	if len(out) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(out))
	}
	if out[0]["id"] != int64(1) {
		t.Errorf("row 0 id = %v, want 1", out[0]["id"])
	}
	if out[0]["name"] != "alice" {
		t.Errorf("row 0 name = %v, want alice", out[0]["name"])
	}
	if out[1]["id"] != int64(2) {
		t.Errorf("row 1 id = %v, want 2", out[1]["id"])
	}
	if out[1]["name"] != "bob" {
		t.Errorf("row 1 name = %v, want bob", out[1]["name"])
	}
}

type mockRows struct {
	cols []string
	data [][]any
	idx  int
}

func (m *mockRows) Columns() ([]string, error) { return m.cols, nil }
func (m *mockRows) Next() bool {
	m.idx++
	return m.idx <= len(m.data)
}
func (m *mockRows) Scan(dest ...any) error {
	if m.idx-1 >= len(m.data) {
		return io.EOF
	}
	for i, d := range m.data[m.idx-1] {
		*dest[i].(*any) = d
	}
	return nil
}
func (m *mockRows) Close() error { return nil }
func (m *mockRows) Err() error   { return nil }

func TestOpenDBInvalidDSN(t *testing.T) {
	_, err := OpenDB(context.Background(), OpenConfig{DSN: "not-a-valid-dsn://invalid"})
	if err == nil {
		t.Fatal("expected error for invalid DSN")
	}
}

func TestProfileReadOnly(t *testing.T) {
	p := Profile{ReadOnly: true}
	if !p.ReadOnly {
		t.Fatal("ReadOnly should be true")
	}
	p.ReadOnly = false
	if p.ReadOnly {
		t.Fatal("ReadOnly should be false")
	}
}

func TestConnMaxIdleTime(t *testing.T) {
	if connMaxIdleTime != 60*time.Second {
		t.Errorf("connMaxIdleTime = %v, want 60s", connMaxIdleTime)
	}
}

// BenchmarkScanRows measures the cost of scanning a result set into
// []map[string]any, the shape every read path returns.
func BenchmarkScanRows(b *testing.B) {
	cols := []string{"id", "label"}
	data := make([][]any, 50)
	for i := range data {
		data[i] = []any{int64(i), "label-" + strconv.Itoa(i)}
	}
	rows := &mockRows{cols: cols, data: data}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows.idx = 0
		out, err := ScanRows(rows)
		if err != nil {
			b.Fatal(err)
		}
		if len(out) != len(data) {
			b.Fatalf("expected %d rows, got %d", len(data), len(out))
		}
	}
}

// BenchmarkScanRowsBytes measures scanning with []byte columns, which drivers
// may return as aliases of a reused read buffer.
func BenchmarkScanRowsBytes(b *testing.B) {
	cols := []string{"id", "blob"}
	data := make([][]any, 50)
	for i := range data {
		data[i] = []any{int64(i), []byte("label-" + strconv.Itoa(i))}
	}
	rows := &mockRows{cols: cols, data: data}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows.idx = 0
		out, err := ScanRows(rows)
		if err != nil {
			b.Fatal(err)
		}
		if len(out) != len(data) {
			b.Fatalf("expected %d rows, got %d", len(data), len(out))
		}
	}
}

// TestScanRowsCopiesBytes ensures []byte values are not aliased across rows.
// database/sql drivers may hand back a []byte that references a reused read
// buffer, so each row must own a copy; without the copy, mutating one row's
// bytes corrupts another row's.
func TestScanRowsCopiesBytes(t *testing.T) {
	shared := []byte("shared-value")
	rows := &mockRows{
		cols: []string{"b"},
		data: [][]any{
			{shared},
			{shared},
			{shared},
		},
	}
	out, err := ScanRows(rows)
	if err != nil {
		t.Fatalf("ScanRows: %v", err)
	}
	if len(out) != 3 {
		t.Fatalf("expected 3 rows, got %d", len(out))
	}
	for i := range out {
		if string(out[i]["b"].([]byte)) != "shared-value" {
			t.Errorf("row %d bytes = %q, want shared-value", i, out[i]["b"])
		}
	}
	// Mutating one row must not leak into another.
	b0, _ := out[0]["b"].([]byte)
	for i := range b0 {
		b0[i] = 'X'
	}
	if string(out[1]["b"].([]byte)) == string(b0) {
		t.Fatal("row 1 bytes alias row 0's buffer: []byte values are not copied")
	}
}

// Ensure errors package is used (for future error handling)
var _ = errors.New
