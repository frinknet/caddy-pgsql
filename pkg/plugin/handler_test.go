package plugin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"
	"go.uber.org/zap"

	dbpkg "github.com/frinknet/caddy-pgsql/pkg/database"
)

func TestResolveArgs(t *testing.T) {
	m := &PGSQL{Binds: []Bind{
		{Name: "id", Value: "{http.request.uri.path}"},
		{Name: "label", Value: "static"},
	}}
	repl := caddy.NewReplacer()
	repl.Set("http.request.uri.path", "/items")

	args, err := m.resolveArgs(repl)
	if err != nil {
		t.Fatalf("resolveArgs: %v", err)
	}
	if len(args) != 2 {
		t.Fatalf("expected 2 args, got %d", len(args))
	}
	if args[0] != "/items" {
		t.Errorf("arg[0] = %q, want /items", args[0])
	}
	if args[1] != "static" {
		t.Errorf("arg[1] = %q, want static", args[1])
	}
}

func TestResolveArgsEmptyBinds(t *testing.T) {
	m := &PGSQL{Binds: []Bind{}}
	repl := caddy.NewReplacer()
	args, err := m.resolveArgs(repl)
	if err != nil {
		t.Fatalf("resolveArgs: %v", err)
	}
	if args == nil || len(args) != 0 {
		t.Fatalf("expected empty args, got %v", args)
	}
}

func TestCheckPlan(t *testing.T) {
	read := dbpkg.Plan{ReturnsRows: true, Cacheable: true}
	write := dbpkg.Plan{IsWrite: true}

	if err := checkPlan(read, "json"); err != nil {
		t.Errorf("read/json: %v", err)
	}
	if err := checkPlan(read, "xml"); err != nil {
		t.Errorf("read/xml: %v", err)
	}
	if err := checkPlan(read, "none"); err != nil {
		t.Errorf("read/none: %v", err)
	}
	if err := checkPlan(write, "json"); err != nil {
		t.Errorf("write/json: %v", err)
	}
	if err := checkPlan(write, "none"); err != nil {
		t.Errorf("write/none: %v", err)
	}
	if err := checkPlan(write, "template"); err == nil {
		t.Error("write/template should be incompatible")
	}
}

func TestResolveUseCache(t *testing.T) {
	readCacheable := dbpkg.Plan{ReturnsRows: true, Cacheable: true}
	readUncacheable := dbpkg.Plan{ReturnsRows: true, Cacheable: false}
	write := dbpkg.Plan{IsWrite: true}

	if !resolveUseCache(readCacheable, "json", nil) {
		t.Error("cacheable read should use cache by default")
	}
	if resolveUseCache(readUncacheable, "json", nil) {
		t.Error("uncacheable read should not use cache by default")
	}
	if resolveUseCache(write, "json", nil) {
		t.Error("write should not use cache by default")
	}
	// explicit override
	off := false
	if resolveUseCache(readCacheable, "json", &off) {
		t.Error("explicit cache=false should disable cache")
	}
	on := true
	if !resolveUseCache(readUncacheable, "json", &on) {
		t.Error("explicit cache=true should enable cache even for uncacheable plan")
	}
}

func TestFormatOutputJSON(t *testing.T) {
	m := &PGSQL{Output: "json"}
	w := httptest.NewRecorder()
	result := &dbpkg.BatchResult{HasRows: true, Rows: []map[string]any{
		{"id": int64(1), "label": "first"},
	}}
	if err := m.formatOutput(w, result); err != nil {
		t.Fatalf("formatOutput: %v", err)
	}
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	rows, ok := body["rows"].([]any)
	if !ok || len(rows) != 1 {
		t.Fatalf("expected 1 row, got %v", rows)
	}
}

func TestFormatOutputJSONNoRows(t *testing.T) {
	m := &PGSQL{Output: "json"}
	w := httptest.NewRecorder()
	result := &dbpkg.BatchResult{HasRows: false, Affected: 3}
	if err := m.formatOutput(w, result); err != nil {
		t.Fatalf("formatOutput: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body["affected"] != float64(3) {
		t.Errorf("affected = %v, want 3", body["affected"])
	}
}

func TestFormatOutputJSONEmptyRows(t *testing.T) {
	m := &PGSQL{Output: "json"}
	w := httptest.NewRecorder()
	result := &dbpkg.BatchResult{HasRows: true, Rows: nil}
	if err := m.formatOutput(w, result); err != nil {
		t.Fatalf("formatOutput: %v", err)
	}
	if !strings.Contains(w.Body.String(), `"rows":[]`) {
		t.Errorf("body = %s, want empty rows array, not null", w.Body.String())
	}
}

func TestFormatOutputXML(t *testing.T) {
	m := &PGSQL{Output: "xml"}
	w := httptest.NewRecorder()
	result := &dbpkg.BatchResult{HasRows: true, Rows: []map[string]any{
		{"id": int64(1), "label": "first"},
	}}
	if err := m.formatOutput(w, result); err != nil {
		t.Fatalf("formatOutput: %v", err)
	}
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}
	if !strings.Contains(w.Body.String(), "<label>first</label>") {
		t.Errorf("body missing label: %s", w.Body.String())
	}
	if w.Header().Get("Content-Type") != "application/xml" {
		t.Errorf("content-type = %q, want application/xml", w.Header().Get("Content-Type"))
	}
}

func TestFormatOutputNone(t *testing.T) {
	m := &PGSQL{Output: "none"}
	w := httptest.NewRecorder()
	result := &dbpkg.BatchResult{HasRows: false, Affected: 0}
	if err := m.formatOutput(w, result); err != nil {
		t.Fatalf("formatOutput: %v", err)
	}
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}
}

func TestFormatOutputDynamic(t *testing.T) {
	m := &PGSQL{Output: "dynamic"}
	w := httptest.NewRecorder()
	result := &dbpkg.BatchResult{HasRows: true, Rows: []map[string]any{
		{"content": "<b>hi</b>", "content_type": "text/html"},
	}}
	if err := m.formatOutput(w, result); err != nil {
		t.Fatalf("formatOutput: %v", err)
	}
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}
	if w.Header().Get("Content-Type") != "text/html" {
		t.Errorf("content-type = %q, want text/html", w.Header().Get("Content-Type"))
	}
	if w.Body.String() != "<b>hi</b>" {
		t.Errorf("body = %q, want <b>hi</b>", w.Body.String())
	}
}

func TestReadOnlyWriteStmtRejected(t *testing.T) {
	c := dbpkg.NewCluster(dbpkg.Profile{ReadOnly: true, CacheTTL: time.Minute, CacheMax: 100, Timeout: time.Second})
	ctx := caddy.Context{}

	_, err := c.WriteStmt(ctx, "public", "INSERT INTO foo (a) VALUES (1)", nil, false)
	if err == nil {
		t.Fatal("readonly cluster should reject writes")
	}
	if !strings.Contains(err.Error(), "readonly") {
		t.Errorf("error = %q, want readonly mentioned", err)
	}
}

func TestClusterRuntimeGenFor(t *testing.T) {
	c := dbpkg.NewCluster(dbpkg.Profile{CacheTTL: time.Minute, CacheMax: 100, Timeout: time.Second})
	r := &clusterRuntime{cluster: c}

	g1 := r.GenFor("public")
	g2 := r.GenFor("public")
	if g1 != g2 {
		t.Fatal("GenFor should return the same value for the same schema")
	}

	g3 := r.GenFor("app")
	if g3 != 0 {
		t.Fatal("new generation counter should start at 0")
	}
}

func TestClusterRuntimeNotifyChannel(t *testing.T) {
	c := dbpkg.NewCluster(dbpkg.Profile{CacheTTL: time.Minute, CacheMax: 100, Timeout: time.Second})
	r := &clusterRuntime{cluster: c}

	if r.NotifyChannel() != dbpkg.DefaultNotifyChannel {
		t.Errorf("NotifyChannel = %q, want %q", r.NotifyChannel(), dbpkg.DefaultNotifyChannel)
	}

	c2 := dbpkg.NewCluster(dbpkg.Profile{
		CacheTTL:      time.Minute,
		CacheMax:      100,
		Timeout:       time.Second,
		NotifyChannel: "custom_channel",
	})
	r2 := &clusterRuntime{cluster: c2}
	if r2.NotifyChannel() != "custom_channel" {
		t.Errorf("NotifyChannel = %q, want %q", r2.NotifyChannel(), "custom_channel")
	}
}

func TestParseBindsNil(t *testing.T) {
	m := &PGSQL{Binds: nil}
	if err := m.parseBinds(); err != nil {
		t.Fatalf("parseBinds: %v", err)
	}
	if m.Binds == nil {
		t.Error("parseBinds should initialize Binds to non-nil")
	}
}

// BenchmarkResolveArgs measures per-request bind resolution: placeholder
// expansion against a request replacer for each declared bind.
func BenchmarkResolveArgs(b *testing.B) {
	m := &PGSQL{Binds: []Bind{
		{Name: "id", Value: "{http.request.uri.path}"},
		{Name: "label", Value: "static"},
		{Name: "method", Value: "{http.request.method}"},
	}}
	if err := m.parseBinds(); err != nil {
		b.Fatal(err)
	}
	repl := caddy.NewReplacer()
	repl.Set("http.request.uri.path", "/items/42")
	repl.Set("http.request.method", "GET")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := m.resolveArgs(repl); err != nil {
			b.Fatal(err)
		}
	}
}

func TestCompileBindSegments(t *testing.T) {
	cases := []struct {
		in   string
		want []bindSegment
	}{
		{"static", []bindSegment{{lit: "static"}}},
		{"{http.request.uri.path}", []bindSegment{{key: "http.request.uri.path"}}},
		{"pre-{http.request.uri.path}-post", []bindSegment{{lit: "pre-"}, {key: "http.request.uri.path"}, {lit: "-post"}}},
		{`\{literal\}`, []bindSegment{{lit: "{literal}"}}},
		{"a{b}c", []bindSegment{{lit: "a"}, {key: "b"}, {lit: "c"}}},
		{"unclosed {", []bindSegment{{lit: "unclosed {"}}},
	}
	for _, tc := range cases {
		got := compileBindValue(tc.in)
		if len(got) != len(tc.want) {
			t.Errorf("compileBindValue(%q): %d segments, want %d", tc.in, len(got), len(tc.want))
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("compileBindValue(%q)[%d] = %+v, want %+v", tc.in, i, got[i], tc.want[i])
			}
		}
	}
}

func TestResolveArgsBodyPlaceholder(t *testing.T) {
	// http.request.body arrives on the context replacer as bytes; resolving it
	// must yield the body text, never a formatted io.ReadCloser.
	repl := caddy.NewReplacer()
	repl.Set("http.request.body", []byte("crimson"))
	m := &PGSQL{Binds: []Bind{{Name: "body", Value: "{http.request.body}"}}}
	if err := m.parseBinds(); err != nil {
		t.Fatalf("parseBinds: %v", err)
	}
	got, err := m.resolveArgs(repl)
	if err != nil {
		t.Fatalf("resolveArgs: %v", err)
	}
	if got[0] != "crimson" {
		t.Errorf("body arg = %q, want %q", got[0], "crimson")
	}
}

func TestResolveArgsMatchesReplaceAll(t *testing.T) {
	m := &PGSQL{Binds: []Bind{
		{Name: "id", Value: "{http.request.uri.path}"},
		{Name: "label", Value: "static"},
		{Name: "mixed", Value: "pre-{http.request.method}-post"},
	}}
	if err := m.parseBinds(); err != nil {
		t.Fatalf("parseBinds: %v", err)
	}
	repl := caddy.NewReplacer()
	repl.Set("http.request.uri.path", "/items/42")
	repl.Set("http.request.method", "GET")

	got, err := m.resolveArgs(repl)
	if err != nil {
		t.Fatalf("resolveArgs: %v", err)
	}
	want := []any{"/items/42", "static", "pre-GET-post"}
	if len(got) != len(want) {
		t.Fatalf("got %d args, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("arg %d = %q, want %q", i, got[i], want[i])
		}
	}

	// Unknown placeholder resolves to empty, matching ReplaceAll semantics.
	m2 := &PGSQL{Binds: []Bind{{Name: "x", Value: "{http.request.undefined}"}}}
	if err := m2.parseBinds(); err != nil {
		t.Fatalf("parseBinds: %v", err)
	}
	got2, _ := m2.resolveArgs(repl)
	if got2[0] != "" {
		t.Errorf("unknown placeholder = %q, want empty", got2[0])
	}
}

func BenchmarkEncodeJSON(b *testing.B) {
	m := &PGSQL{Output: "json"}
	rows := make([]map[string]any, 0, 10)
	for i := 0; i < 10; i++ {
		rows = append(rows, map[string]any{"id": int64(i), "label": "label-" + strconv.Itoa(i)})
	}
	result := &dbpkg.BatchResult{HasRows: true, Rows: rows}
	w := httptest.NewRecorder()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w.Body.Reset()
		if err := m.formatOutput(w, result); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFormatOutputNone(b *testing.B) {
	m := &PGSQL{Output: "none"}
	rows := make([]map[string]any, 0, 10)
	for i := 0; i < 10; i++ {
		rows = append(rows, map[string]any{"id": int64(i), "label": "label-" + strconv.Itoa(i)})
	}
	result := &dbpkg.BatchResult{HasRows: true, Rows: rows}
	w := httptest.NewRecorder()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w.Body.Reset()
		if err := m.formatOutput(w, result); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFormatOutputDynamic(b *testing.B) {
	m := &PGSQL{Output: "dynamic"}
	// No "content" column: falls through to the JSON affected-count path.
	result := &dbpkg.BatchResult{HasRows: true, Rows: []map[string]any{
		{"id": int64(1)},
	}}
	w := httptest.NewRecorder()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w.Body.Reset()
		if err := m.formatOutput(w, result); err != nil {
			b.Fatal(err)
		}
	}
}

var _ = zap.NewExample
