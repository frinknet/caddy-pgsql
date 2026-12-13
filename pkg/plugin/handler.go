package plugin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	dbpkg "github.com/frinknet/caddy-pgsql/pkg/database"
	"go.uber.org/zap"
)

// jsonBufPool recycles bytes.Buffers so the common JSON response path encodes
// into a reused buffer and writes once, instead of allocating a fresh buffer
// per response.
var jsonBufPool = sync.Pool{
	New: func() any {
		return new(bytes.Buffer)
	},
}

// encodeJSON writes v as JSON to w with a trailing newline, matching
// json.Encoder.Encode output exactly, while reusing a pooled buffer.
func encodeJSON(w http.ResponseWriter, v any) error {
	buf := jsonBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer jsonBufPool.Put(buf)
	if err := json.NewEncoder(buf).Encode(v); err != nil {
		return err
	}
	_, err := w.Write(buf.Bytes())
	return err
}

// PGSQL runs one SQL statement per request against a named cluster.
// With output set it answers; with `continue` it dispatches in the background
// and passes the request to the next handler.
type PGSQL struct {
	Query      string `json:"query,omitempty"`
	Output     string `json:"output,omitempty"`
	Status     int    `json:"status,omitempty"`
	Continue   bool   `json:"continue,omitempty"`
	Cluster    string `json:"cluster,omitempty"`
	Connect    string `json:"connect,omitempty"`
	Binds      []Bind `json:"binds,omitempty"`
	Cache      *bool  `json:"cache,omitempty"`
	AutoNotify bool   `json:"auto_notify,omitempty"`
	decl       bool

	// Pool sizing overrides for dedicated clusters opened via `connect`.
	PoolMaxOpen     int
	PoolMaxIdle     int
	PoolMaxLifetime time.Duration

	parsedSQL string
	outputSet bool
	plan      dbpkg.Plan
	schema    string
	useCache  bool
	engine    *Engine
	site      *clusterRuntime
	log       *zap.Logger

	// compiled holds each bind value pre-parsed into literal and placeholder
	// segments, so request-time resolution does not re-parse the placeholder
	// template on every request.
	compiled [][]bindSegment
}

// CaddyModule implements caddy.Module.
func (*PGSQL) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "http.handlers.pgsql",
		New: func() caddy.Module { return new(PGSQL) },
	}
}

// ParseHandler returns the handler if it has a query or a cluster declaration.
func ParseHandler(h httpcaddyfile.Helper) (caddyhttp.MiddlewareHandler, error) {
	m := new(PGSQL)
	if err := m.UnmarshalCaddyfile(h.Dispenser); err != nil {
		return nil, err
	}
	// A cluster declaration answers nothing; it exists only so the adapter
	// accepts the block in a site.
	if m.decl {
		return nil, nil
	}
	return m, nil
}

// ServeHTTP handles an HTTP request by running one SQL statement against the
// named cluster and returning the result.
func (m *PGSQL) ServeHTTP(w http.ResponseWriter, r *http.Request, next caddyhttp.Handler) error {
	// A cluster declaration answers nothing; it exists only so the adapter
	// accepts the block in a site.
	if m.decl {
		return next.ServeHTTP(w, r)
	}

	// Resolve bind arguments from the request replacer. The context replacer
	// carries every placeholder Caddy sets for this request, including
	// http.request.body (as bytes) and re.* regexp captures from matchers.
	// A hand-built replacer would miss both.
	var args []any
	if len(m.Binds) > 0 {
		repl, _ := r.Context().Value(caddy.ReplacerCtxKey).(*caddy.Replacer)
		if repl == nil {
			repl = caddy.NewReplacer()
			repl.Set("http.request.method", r.Method)
			repl.Set("http.request.uri", r.URL.String())
			repl.Set("http.request.uri.scheme", r.URL.Scheme)
			repl.Set("http.request.uri.path", r.URL.Path)
			repl.Set("http.request.uri.query", r.URL.RawQuery)
			repl.Set("http.request.header", r.Header.Values)
			if r.Body != nil {
				if b, rerr := io.ReadAll(io.LimitReader(r.Body, 1<<20)); rerr == nil {
					repl.Set("http.request.body", b)
				}
			}
		} else if _, ok := repl.Get("http.request.body"); !ok && r.Body != nil {
			if b, rerr := io.ReadAll(io.LimitReader(r.Body, 1<<20)); rerr == nil {
				repl.Set("http.request.body", b)
			}
		}
		var err error
		args, err = m.resolveArgs(repl)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = encodeJSON(w, map[string]any{"error": err.Error()})
			return nil
		}
	}

	// Get the cluster: a dedicated site cluster (from `connect`) takes
	// precedence, otherwise look up the named cluster on the engine app.
	var site *clusterRuntime
	if m.site != nil {
		site = m.site
	} else if m.engine != nil {
		site = m.engine.Cluster(m.Cluster)
	}
	if site == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = encodeJSON(w, map[string]any{"error": "unknown cluster"})
		return nil
	}

	// Execute the statement based on plan type
	var result *dbpkg.BatchResult
	var err error
	if m.plan.IsWrite {
		result, err = site.WriteStmt(r.Context(), m.schema, m.Query, args, m.plan.ReturnsRows)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_ = encodeJSON(w, map[string]any{"error": err.Error()})
			return nil
		}
	} else {
		// Read: use cached or direct query
		if m.useCache {
			rows, err := site.QueryCached(r.Context(), nil, m.Query, args)
			if err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_ = encodeJSON(w, map[string]any{"error": err.Error()})
				return nil
			}
			result = &dbpkg.BatchResult{HasRows: true, Rows: rows}
		} else {
			rows, err := site.QueryDirect(r.Context(), m.Query, args)
			if err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_ = encodeJSON(w, map[string]any{"error": err.Error()})
				return nil
			}
			result = &dbpkg.BatchResult{HasRows: true, Rows: rows}
		}
	}

	// If continue, run the statement for side effects but don't write a
	// response — pass to the next handler in the chain.
	if m.Continue {
		return next.ServeHTTP(w, r)
	}

	// Format the output
	if err := m.formatOutput(w, result); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = encodeJSON(w, map[string]any{"error": err.Error()})
		return nil
	}
	return nil
}

func (m *PGSQL) resolveArgs(repl *caddy.Replacer) ([]any, error) {
	if m.compiled == nil {
		m.compiled = make([][]bindSegment, 0, len(m.Binds))
		for _, b := range m.Binds {
			m.compiled = append(m.compiled, compileBindValue(b.Value))
		}
	}
	args := make([]any, 0, len(m.compiled))
	for _, segs := range m.compiled {
		switch len(segs) {
		case 1:
			if segs[0].key == "" {
				// Pure literal: no replacer lookup needed.
				args = append(args, segs[0].lit)
			} else if v, ok := repl.GetString(segs[0].key); ok {
				// Single placeholder: resolve directly, no builder.
				args = append(args, v)
			} else {
				args = append(args, "")
			}
			continue
		}
		var buf strings.Builder
		for _, seg := range segs {
			if seg.key == "" {
				buf.WriteString(seg.lit)
				continue
			}
			if v, ok := repl.GetString(seg.key); ok {
				buf.WriteString(v)
			}
		}
		args = append(args, buf.String())
	}
	return args, nil
}

// formatOutput formats the response based on the output format.
// m.Status overrides the HTTP status code when non-zero.
func (m *PGSQL) formatOutput(w http.ResponseWriter, result *dbpkg.BatchResult) error {
	status := http.StatusOK
	if m.Status > 0 {
		status = m.Status
	}
	switch m.Output {
	case "json":
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if result.HasRows {
			rows := result.Rows
			if rows == nil {
				rows = []map[string]any{}
			}
			return encodeJSON(w, map[string]any{"rows": rows})
		}
		return encodeJSON(w, map[string]any{"affected": result.Affected})

	case "xml":
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		if result.HasRows {
			writeXMLRows(w, status, result.Rows)
		} else {
			fmt.Fprintf(w, "<response status=\"ok\"><affected>%d</affected></response>", result.Affected)
		}
		return nil

	case "template":
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(status)
		w.Write([]byte("<p>Template output</p>"))
		return nil

	case "dynamic":
		if result.HasRows && len(result.Rows) > 0 {
			row := result.Rows[0]
			if content, ok := row["content"]; ok {
				contentType := "text/html"
				if ct, ok := row["content_type"]; ok {
					contentType = fmt.Sprintf("%v", ct)
				}
				w.Header().Set("Content-Type", contentType)
				w.WriteHeader(status)
				w.Write([]byte(fmt.Sprintf("%v", content)))
				return nil
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		return encodeJSON(w, map[string]any{"affected": result.Affected})

	case "none":
		w.WriteHeader(status)
		if result.HasRows {
			return encodeJSON(w, map[string]any{"rows": result.Rows})
		}
		return encodeJSON(w, map[string]any{"affected": result.Affected})

	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if result.HasRows {
			return encodeJSON(w, map[string]any{"rows": result.Rows})
		}
		return encodeJSON(w, map[string]any{"affected": result.Affected})
	}
}

// checkPlan validates that the statement plan is compatible with the output format.
func checkPlan(plan dbpkg.Plan, output string) error {
	if plan.IsWrite {
		switch output {
		case "json", "none":
			return nil
		default:
			return fmt.Errorf("pgsql: plan %+v incompatible with output %s", plan, output)
		}
	}
	// Reads support every output shape.
	switch output {
	case "json", "xml", "template", "dynamic", "none":
		return nil
	default:
		return fmt.Errorf("pgsql: plan %+v incompatible with output %s", plan, output)
	}
}

// resolveUseCache determines whether to use the query cache based on plan and output.
func resolveUseCache(plan dbpkg.Plan, output string, cache *bool) bool {
	if cache != nil {
		return *cache
	}
	if !plan.IsWrite && plan.Cacheable {
		return true
	}
	return false
}

var _ caddyhttp.MiddlewareHandler = (*PGSQL)(nil)

// writeXMLRows writes query results as XML.
func writeXMLRows(w http.ResponseWriter, status int, rows []map[string]any) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	if rows == nil || len(rows) == 0 {
		fmt.Fprintf(w, "<response></response>")
		return
	}
	fmt.Fprintf(w, "<response>")
	for _, row := range rows {
		fmt.Fprintf(w, "<row>")
		keys := make([]string, 0, len(row))
		for k := range row {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := fmt.Sprintf("%v", row[k])
			v = strings.ReplaceAll(v, "&", "&amp;")
			v = strings.ReplaceAll(v, "<", "&lt;")
			v = strings.ReplaceAll(v, ">", "&gt;")
			v = strings.ReplaceAll(v, "\"", "&quot;")
			fmt.Fprintf(w, "<%s>%s</%s>", k, v, k)
		}
		fmt.Fprintf(w, "</row>")
	}
	fmt.Fprintf(w, "</response>")
}

// UnmarshalCaddyfile parses the Caddyfile block for the pgsql handler.
func (m *PGSQL) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	d.Next()
	for n := d.Nesting(); d.NextBlock(n); {
		switch d.Val() {
		case "query":
			if !d.NextArg() {
				return d.ArgErr()
			}
			m.Query = d.Val()
		case "bind":
			if !d.NextArg() {
				return d.ArgErr()
			}
			name := d.Val()
			if !d.NextArg() {
				return d.ArgErr()
			}
			m.Binds = append(m.Binds, Bind{Name: name, Value: d.Val()})
		case "cache":
			if !d.NextArg() {
				return d.ArgErr()
			}
			v, err := strconv.ParseBool(d.Val())
			if err != nil {
				return d.Errf("cache: %v", err)
			}
			m.Cache = &v
		case "auto_notify":
			if !d.NextArg() {
				return d.ArgErr()
			}
			v, err := strconv.ParseBool(d.Val())
			if err != nil {
				return d.Errf("auto_notify: %v", err)
			}
			m.AutoNotify = v
		case "status":
			if !d.NextArg() {
				return d.ArgErr()
			}
			code, err := strconv.Atoi(d.Val())
			if err != nil || code < 100 || code > 599 {
				return d.Errf("status must be a valid HTTP status code")
			}
			m.Status = code
		case "output":
			if !d.NextArg() {
				return d.ArgErr()
			}
			switch d.Val() {
			case "json", "xml", "template", "dynamic", "none":
				m.Output = d.Val()
				m.outputSet = true
			default:
				return d.Errf("output must be json, xml, template, dynamic, or none")
			}
		case "continue":
			m.Continue = true
		case "connect":
			if !d.NextArg() {
				return d.ArgErr()
			}
			m.Connect = d.Val()
		case "pool_max_open":
			if !d.NextArg() {
				return d.ArgErr()
			}
			n, err := strconv.Atoi(d.Val())
			if err != nil || n < 1 {
				return d.Errf("pool_max_open must be a positive integer")
			}
			m.PoolMaxOpen = n
		case "pool_max_idle":
			if !d.NextArg() {
				return d.ArgErr()
			}
			n, err := strconv.Atoi(d.Val())
			if err != nil || n < 1 {
				return d.Errf("pool_max_idle must be a positive integer")
			}
			m.PoolMaxIdle = n
		case "pool_max_lifetime":
			if !d.NextArg() {
				return d.ArgErr()
			}
			dur, err := caddy.ParseDuration(d.Val())
			if err != nil {
				return d.Errf("invalid pool_max_lifetime %q: %w", d.Val(), err)
			}
			m.PoolMaxLifetime = dur
		case "database":
			// `database <name>` selects a cluster for this route.
			if !d.NextArg() {
				return d.ArgErr()
			}
			m.Cluster = d.Val()
		default:
			return d.Errf("pgsql: unknown option %q", d.Val())
		}
	}
	if m.Query == "" && !m.decl {
		return d.Err("pgsql: query is required")
	}
	if m.decl && m.Query != "" {
		return d.Err("pgsql: a cluster declaration cannot also run a query")
	}
	if m.Continue && m.outputSet {
		return d.Err("pgsql: continue cannot be combined with output")
	}
	if m.Continue && m.Status != 0 {
		return d.Err("pgsql: continue cannot be combined with status")
	}
	if m.Output == "" {
		m.Output = "json"
	}
	return nil
}

// Provision runs on every config reload.
func (m *PGSQL) Provision(ctx caddy.Context) error {
	m.log = ctx.Logger(m)
	if m.decl {
		return nil
	}
	// Resolve the owning pgsql app so `database <name>` lookups work. A handler
	// that sets `connect` opens its own dedicated cluster in m.site instead.
	if app, err := ctx.App("pgsql"); err == nil {
		if eng, ok := app.(*Engine); ok {
			m.engine = eng
		}
	}
	if err := m.parseBinds(); err != nil {
		return err
	}
	plan, err := dbpkg.Classify(m.Query)
	if err != nil {
		return err
	}
	m.plan = plan
	if err := checkPlan(plan, m.Output); err != nil {
		return err
	}
	m.useCache = resolveUseCache(plan, m.Output, m.Cache)

	// If connect is set, open a dedicated cluster for this handler
	if m.Connect != "" {
		profile := dbpkg.Profile{
			CacheTTL:        5 * time.Second,
			CacheMax:        100,
			Timeout:         30 * time.Second,
			AutoNotify:      m.AutoNotify,
			PoolMaxOpen:     m.PoolMaxOpen,
			PoolMaxIdle:     m.PoolMaxIdle,
			PoolMaxLifetime: m.PoolMaxLifetime,
		}
		cluster := dbpkg.NewCluster(profile)
		if err := cluster.OpenAnchor(ctx, m.Connect); err != nil {
			return fmt.Errorf("pgsql: open cluster %q: %w", m.Cluster, err)
		}
		m.site = &clusterRuntime{
			cluster:  cluster,
			name:     m.Cluster,
			schemas:  map[string]string{},
			writable: map[string]bool{"": true},
		}
	}
	return nil
}

// parseBinds validates and processes the bind directives, pre-compiling each
// value into literal/placeholder segments so ServeHTTP doesn't re-parse
// placeholder templates on every request.
func (m *PGSQL) parseBinds() error {
	if m.Binds == nil {
		m.Binds = []Bind{}
	}
	m.compiled = make([][]bindSegment, 0, len(m.Binds))
	for _, b := range m.Binds {
		m.compiled = append(m.compiled, compileBindValue(b.Value))
	}
	return nil
}

// bindSegment is one part of a compiled bind value: either a literal piece of
// text or a placeholder key resolved from the request replacer.
type bindSegment struct {
	lit string // literal text when key is empty
	key string // placeholder key (without braces) when non-empty
}

// compileBindValue splits a bind value into literal and placeholder segments,
// mirroring caddy.Replacer.ReplaceAll placeholder/escape rules.
func compileBindValue(v string) []bindSegment {
	var segs []bindSegment
	cur := strings.Builder{}
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		// Merge with a preceding literal so escaped braces stay in one segment.
		if n := len(segs) - 1; n >= 0 && segs[n].key == "" {
			segs[n].lit += cur.String()
		} else {
			segs = append(segs, bindSegment{lit: cur.String()})
		}
		cur.Reset()
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c == '\\' && i+1 < len(v) && (v[i+1] == '{' || v[i+1] == '}') {
			flush()
			cur.WriteByte(v[i+1])
			i++
			continue
		}
		if c == '{' {
			end := strings.IndexByte(v[i+1:], '}')
			if end < 0 {
				// Unclosed brace: treat the rest as literal text.
				cur.WriteString(v[i:])
				break
			}
			flush()
			segs = append(segs, bindSegment{key: v[i+1 : i+1+end]})
			i += end + 1
			continue
		}
		cur.WriteByte(c)
	}
	flush()
	if len(segs) == 0 {
		segs = append(segs, bindSegment{lit: v})
	}
	return segs
}

// Bind represents a named bind parameter from the request.
type Bind struct {
	Name  string
	Value string
}
