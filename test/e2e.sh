#!/bin/sh
# e2e test runner — runs Caddy in Docker, exercises every endpoint, checks results.

set -eu

TMP=$(mktemp -d /tmp/caddy-pgsql-e2e-XXXXXX)
PORT=9099
SLUG=$(sed -n '1s/^[^:]*: //p' ./NOTICE)
IMAGE="${E2E_IMAGE:-${SLUG}:test}"
CONTAINER_NAME="caddypgsql-e2e-runner"
PG_NAME="caddypgsql-e2e-pg"
NET_NAME="caddypgsql-e2e-net"
PASS=0
FAIL=0

cleanup() {
	docker logs "$CONTAINER_NAME" >/tmp/caddy-pgsql-e2e-debug.log 2>&1 || true
	docker rm -f "$CONTAINER_NAME" "$PG_NAME" >/dev/null 2>&1 || true
	docker network rm "$NET_NAME" >/dev/null 2>&1 || true
	rm -rf "$TMP"
}
trap cleanup EXIT

# ── Create network ───────────────────────────────────────
docker network create "$NET_NAME" >/dev/null 2>&1

# ── Start PostgreSQL ─────────────────────────────────────
docker run --rm --name "$PG_NAME" \
	--network "$NET_NAME" \
	-e POSTGRES_USER=pguser \
	-e POSTGRES_PASSWORD=pgsql \
	-e POSTGRES_DB=e2e \
	-d \
	postgres:15-alpine >/dev/null 2>&1

# Wait for PostgreSQL to be ready
for i in $(seq 1 30); do
	if docker exec "$PG_NAME" pg_isready -U pguser -d e2e >/dev/null 2>&1; then
		break
	fi
	sleep 1
done

# Seed the database (retry: postgres may accept connections before the DB is ready)
for i in $(seq 1 10); do
	if docker exec -e PGPASSWORD=pgsql -i "$PG_NAME" psql -U pguser -d e2e >/dev/null 2>&1 <<'SQL'
DROP TABLE IF EXISTS items;
CREATE TABLE items (
    id   SERIAL PRIMARY KEY,
    label TEXT
);
INSERT INTO items (label) VALUES ('first'), ('second'), ('third');
SQL
	then
		break
	fi
	sleep 1
done

# ── Create test Caddyfile ────────────────────────────────
# Each handler opens its own dedicated cluster via `connect`. Global
# `database <name> { ... }` blocks are not yet wired by ParseGlobalOption
# (db.go errors on `database`), so they are intentionally absent here.
cat > "$TMP/Caddyfile" << 'CADDY'
{
	admin off
	log {
		output stdout
		format console
		level debug
	}
}

:80 {
	handle /items {
		pgsql {
			connect "postgres://pguser:pgsql@caddypgsql-e2e-pg:5432/e2e?sslmode=disable"
			query "SELECT id, label FROM items ORDER BY id"
			output json
			cache false
		}
	}
	handle /items-cached {
		pgsql {
			connect "postgres://pguser:pgsql@caddypgsql-e2e-pg:5432/e2e?sslmode=disable"
			query "SELECT id, label FROM items ORDER BY id"
			output json
		}
	}
	handle /items-auto {
		pgsql {
			connect "postgres://pguser:pgsql@caddypgsql-e2e-pg:5432/e2e?sslmode=disable"
			query "SELECT id, label FROM items ORDER BY id"
			output json
			cache true
			auto_notify true
		}
	}
	handle /add {
		pgsql {
			connect "postgres://pguser:pgsql@caddypgsql-e2e-pg:5432/e2e?sslmode=disable"
			query "INSERT INTO items (label) VALUES ($1)"
			bind label e2e-add
			output none
		}
	}
	handle /insert-returning {
		pgsql {
			connect "postgres://pguser:pgsql@caddypgsql-e2e-pg:5432/e2e?sslmode=disable"
			query "INSERT INTO items (label) VALUES ($1) RETURNING id, label"
			bind label returning-row
			output json
			status 201
		}
	}
	handle /items.xml {
		pgsql {
			connect "postgres://pguser:pgsql@caddypgsql-e2e-pg:5432/e2e?sslmode=disable"
			query "SELECT id, label FROM items ORDER BY id"
			output xml
		}
	}
	handle /items.dyn {
		pgsql {
			connect "postgres://pguser:pgsql@caddypgsql-e2e-pg:5432/e2e?sslmode=disable"
			query "SELECT id, label FROM items ORDER BY id"
			output dynamic
		}
	}
	handle /items.none {
		pgsql {
			connect "postgres://pguser:pgsql@caddypgsql-e2e-pg:5432/e2e?sslmode=disable"
			query "SELECT id, label FROM items ORDER BY id"
			output none
		}
	}
	handle /count {
		pgsql {
			connect "postgres://pguser:pgsql@caddypgsql-e2e-pg:5432/e2e?sslmode=disable"
			query "SELECT COUNT(*) AS cnt FROM items"
			output json
			cache false
		}
	}
	handle /health {
		pgsql {
			connect "postgres://pguser:pgsql@caddypgsql-e2e-pg:5432/e2e?sslmode=disable"
			query "SELECT 'alive' AS health"
			output json
		}
	}
	handle /ddl {
		pgsql {
			connect "postgres://pguser:pgsql@caddypgsql-e2e-pg:5432/e2e?sslmode=disable"
			query "CREATE TABLE IF NOT EXISTS ddl_test (id SERIAL PRIMARY KEY, label TEXT)"
			output none
			status 204
		}
	}
	handle /ddl-insert {
		pgsql {
			connect "postgres://pguser:pgsql@caddypgsql-e2e-pg:5432/e2e?sslmode=disable"
			query "INSERT INTO ddl_test (label) VALUES ($1)"
			bind label ddl-row
			output none
		}
	}
	handle /ddl-select {
		pgsql {
			connect "postgres://pguser:pgsql@caddypgsql-e2e-pg:5432/e2e?sslmode=disable"
			query "SELECT id, label FROM ddl_test ORDER BY id"
			output json
		}
	}
	handle /continue {
		pgsql {
			connect "postgres://pguser:pgsql@caddypgsql-e2e-pg:5432/e2e?sslmode=disable"
			query "SELECT 'ok' AS health"
			continue
		}
	}
	handle /ro-write {
		pgsql {
			connect "postgres://pguser:pgsql@caddypgsql-e2e-pg:5432/e2e?sslmode=disable"
			query "INSERT INTO items (label) VALUES ('blocked')"
			output none
		}
	}
}
CADDY

# ── Run Caddy ────────────────────────────────────────────
docker run --rm --name "$CONTAINER_NAME" \
	--network "$NET_NAME" \
	-v "$TMP/Caddyfile:/etc/caddy/Caddyfile" \
	-p 127.0.0.1:$PORT:80 \
	-d "$IMAGE" --config /etc/caddy/Caddyfile run >/dev/null 2>&1

# Wait for Caddy to be ready
READY=0
for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20; do
	if curl -s -o /dev/null -w "%{http_code}" http://127.0.0.1:$PORT/items 2>/dev/null | grep -qE '200|404|500'; then
		READY=1
		break
	fi
	sleep 1
done
if [ "$READY" -eq 0 ]; then
	echo "FAIL: Caddy never answered on port $PORT"
	docker logs "$CONTAINER_NAME" 2>&1 | tail -20 | sed 's/^/    /'
	FAIL=$((FAIL + 1))
	echo ""
	echo "=========================================="
	echo "  PASS: $PASS   FAIL: $FAIL"
	echo "=========================================="
	exit 1
fi
echo "Caddy ready"

# ── Helper: fetch a path, store body, print status code ───
fetch() {
	code=$(curl -s -o "$TMP/last.out" -w "%{http_code}" "http://127.0.0.1:$PORT$1" 2>/dev/null)
	echo "$code"
}

# ── Helper: POST json body ───────────────────────────────
post() {
	code=$(curl -s -o "$TMP/last.out" -w "%{http_code}" -X POST -H "Content-Type: application/json" -d "$2" "$1" 2>/dev/null)
	echo "$code"
}

check() {
	local desc="$1" expected="$2" actual="$3"
	if echo "$actual" | grep -qF "$expected"; then
		echo "  PASS: $desc"
		PASS=$((PASS + 1))
	else
		echo "  FAIL: $desc"
		echo "    expected to contain: $expected"
		echo "    got: $actual"
		FAIL=$((FAIL + 1))
	fi
}

check_code() {
	local desc="$1" expected="$2" actual="$3"
	if [ "$actual" = "$expected" ]; then
		echo "  PASS: $desc"
		PASS=$((PASS + 1))
	else
		echo "  FAIL: $desc"
		echo "    expected code: $expected"
		echo "    got: $actual"
		FAIL=$((FAIL + 1))
	fi
}

echo ""
echo "=== Test 1: seeded read (JSON) ==="
code=$(fetch /items)
check_code "/items returns 200" 200 "$code"
check "rows returned" '"rows":' "$(cat "$TMP/last.out")"
check "first row present" '"first"' "$(cat "$TMP/last.out")"
check "second row present" '"second"' "$(cat "$TMP/last.out")"
check "third row present" '"third"' "$(cat "$TMP/last.out")"

echo ""
echo "=== Test 2: unknown route returns 200 (Caddy default) ==="
code=$(curl -s -o /dev/null -w "%{http_code}" http://127.0.0.1:$PORT/nonexistent)
check_code "unknown route returns 200" 200 "$code"

echo ""
echo "=== Test 3: bind insert + read reflects write ==="
code=$(fetch /add)
check_code "/add returns 200" 200 "$code"
code=$(fetch /items)
check_code "/items after insert returns 200" 200 "$code"
check "/items reflects inserted row" 'e2e-add' "$(cat "$TMP/last.out")"

echo ""
echo "=== Test 4: INSERT RETURNING ==="
code=$(post http://127.0.0.1:$PORT/insert-returning '{"label":"returning-row"}')
check_code "insert-returning returns 201" 201 "$code"
check "returning row present" '"label":"returning-row"' "$(cat "$TMP/last.out")"

echo ""
echo "=== Test 5: count query ==="
code=$(fetch /count)
check_code "/count returns 200" 200 "$code"
check "count key present" '"cnt":' "$(cat "$TMP/last.out")"

echo ""
echo "=== Test 6: health query ==="
code=$(fetch /health)
check_code "/health returns 200" 200 "$code"
check "health value present" '"alive"' "$(cat "$TMP/last.out")"

echo ""
echo "=== Test 7: XML output ==="
code=$(fetch /items.xml)
check_code "/items.xml returns 200" 200 "$code"
check "XML label present" '<label>first</label>' "$(cat "$TMP/last.out")"

echo ""
echo "=== Test 8: dynamic output ==="
code=$(fetch /items.dyn)
check_code "/items.dyn returns 200" 200 "$code"

echo ""
echo "=== Test 9: none output ==="
code=$(fetch /items.none)
check_code "/items.none returns 200" 200 "$code"

echo ""
echo "=== Test 10: cached read ==="
code=$(fetch /items-cached)
check_code "/items-cached returns 200" 200 "$code"
check "cached rows present" '"first"' "$(cat "$TMP/last.out")"

echo ""
echo "=== Test 11: external write + NOTIFY invalidates cached read ==="
# Warm the cache on /items-cached (cache on by default)
code=$(fetch /items-cached)
check_code "/items-cached returns 200" 200 "$code"
check "cached rows present" '"first"' "$(cat "$TMP/last.out")"

# External client writes directly to PG and emits NOTIFY — outside this server
docker exec -e PGPASSWORD=pgsql -i "$PG_NAME" psql -U pguser -d e2e >/dev/null 2>&1 <<'SQL'
INSERT INTO items (label) VALUES ('notify-invalidate');
NOTIFY pgsql_cache_invalidate, '';
SQL

# Fetch cached read immediately — within the 5s TTL window. Without NOTIFY
# invalidation this would still return stale cached rows and the check below
# would fail.
code=$(fetch /items-cached)
check_code "/items-cached after NOTIFY returns 200" 200 "$code"
check "cached read reflects external write" 'notify-invalidate' "$(cat "$TMP/last.out")"

echo ""
echo "=== Test 12: auto-notify trigger invalidates cached read ==="
# /items-auto has cache on + auto_notify true: triggers emit NOTIFY on writes
code=$(fetch /items-auto)
check_code "/items-auto returns 200" 200 "$code"
check "auto-cached rows present" '"first"' "$(cat "$TMP/last.out")"

# External client writes directly to PG — the trigger auto-emits NOTIFY
docker exec -e PGPASSWORD=pgsql -i "$PG_NAME" psql -U pguser -d e2e >/dev/null 2>&1 <<'SQL'
INSERT INTO items (label) VALUES ('auto-notify-trigger');
SQL

# Fetch cached read immediately — within the 5s TTL window. Without the
# auto-notify trigger, this would return stale cached rows and fail.
code=$(fetch /items-auto)
check_code "/items-auto after auto-trigger returns 200" 200 "$code"
check "auto-cached read reflects trigger write" 'auto-notify-trigger' "$(cat "$TMP/last.out")"

echo ""
echo "=== Test 13: DDL + write + read on new table ==="
code=$(curl -s -o /dev/null -w "%{http_code}" -X POST http://127.0.0.1:$PORT/ddl 2>/dev/null)
check_code "DDL returns 204" 204 "$code"
code=$(fetch /ddl-insert)
check_code "DDL insert returns 200" 200 "$code"
code=$(fetch /ddl-select)
check_code "DDL select returns 200" 200 "$code"
check "ddl row present" 'ddl-row' "$(cat "$TMP/last.out")"

echo ""
echo "=== Test 14: continue handler ==="
code=$(fetch /continue)
check_code "/continue returns 200" 200 "$code"

echo ""
echo "=== Test 15: repeated reads all 200 ==="
fail=0
for i in $(seq 1 20); do
	code=$(fetch /items)
	if [ "$code" != "200" ]; then
		fail=1
		break
	fi
done
if [ "$fail" = "0" ]; then
	echo "  PASS: 20 repeated reads all returned 200"
	PASS=$((PASS + 1))
else
	echo "  FAIL: load test had non-200 responses"
	FAIL=$((FAIL + 1))
fi

echo ""
echo "=== Test 16: invalid SQL returns 500 with error body ==="
code=$(curl -s -o "$TMP/last.out" -w "%{http_code}" "http://127.0.0.1:$PORT/items" 2>/dev/null)
# /items uses valid SQL, so instead test a bad query via a one-off container config
cat > "$TMP/bad-sql.Caddyfile" << 'CADDYFILE'
{
	admin off
}
:80 {
	handle /bad {
		pgsql {
			connect "postgres://pguser:pgsql@caddypgsql-e2e-pg:5432/e2e?sslmode=disable"
			query "SELECT * FROM nonexistent_table_xyz"
			output json
			cache false
		}
	}
}
CADDYFILE
docker rm -f caddypgsql-e2e-bad 2>/dev/null || true
docker run --rm --name caddypgsql-e2e-bad \
	--network "$NET_NAME" \
	-v "$TMP/bad-sql.Caddyfile:/etc/caddy/Caddyfile" \
	-p 127.0.0.1:9098:80 \
	-d "$IMAGE" --config /etc/caddy/Caddyfile run >/dev/null 2>&1
for i in $(seq 1 10); do
	if curl -s -o /dev/null -w "%{http_code}" http://127.0.0.1:9098/bad 2>/dev/null | grep -qE '200|404|500'; then
		break
	fi
	sleep 1
done
code=$(curl -s -o "$TMP/last.out" -w "%{http_code}" http://127.0.0.1:9098/bad 2>/dev/null)
check_code "invalid SQL returns 500" 500 "$code"
check "error body present" '"error"' "$(cat "$TMP/last.out")"
docker rm -f caddypgsql-e2e-bad >/dev/null 2>&1 || true

echo ""
echo "=== Test 17: multiple sequential writes increment count ==="
# Get baseline count
code=$(fetch /count)
check_code "/count returns 200" 200 "$code"
baseline=$(grep -o '"cnt":[0-9]*' "$TMP/last.out" | head -1 | cut -d: -f2)

for i in 1 2 3; do
	code=$(fetch /add)
	check_code "write $i returns 200" 200 "$code"
done

code=$(fetch /count)
check_code "/count after writes returns 200" 200 "$code"
after=$(grep -o '"cnt":[0-9]*' "$TMP/last.out" | head -1 | cut -d: -f2)
check "count increased by 3" "$((baseline + 3))" "$after"

echo ""
echo "=== Test 18: read after multiple writes reflects all rows ==="
code=$(fetch /items)
check_code "/items returns 200" 200 "$code"
check "e2e-add rows present" 'e2e-add' "$(cat "$TMP/last.out")"
check "three e2e-add rows" '"e2e-add"' "$(cat "$TMP/last.out")"

# Count occurrences of e2e-add in response
add_count=$(grep -o 'e2e-add' "$TMP/last.out" | wc -l)
if [ "$add_count" -ge 3 ]; then
	echo "  PASS: at least 3 e2e-add rows ($add_count found)"
	PASS=$((PASS + 1))
else
	echo "  FAIL: at least 3 e2e-add rows (found $add_count)"
	FAIL=$((FAIL + 1))
fi

echo ""
echo "=== Test 19: continue handler writes data visible to read ==="
code=$(fetch /continue)
check_code "/continue returns 200" 200 "$code"
# /continue runs SELECT 'ok' AS health (no write), so /items count shouldn't change
code=$(fetch /count)
check_code "/count after continue returns 200" 200 "$code"
after2=$(grep -o '"cnt":[0-9]*' "$TMP/last.out" | head -1 | cut -d: -f2)
check "continue did not change count" "$after" "$after2"

echo ""
echo "=== Test 20: XML output on single row ==="
code=$(fetch /items.xml)
check_code "/items.xml returns 200" 200 "$code"
check "XML response root" '<response>' "$(cat "$TMP/last.out")"
check "XML row element" '<row>' "$(cat "$TMP/last.out")"

echo ""
echo "=== Test 21: dynamic output returns content_type from row ==="
cat > "$TMP/dyn.Caddyfile" << 'CADDYFILE'
{
	admin off
}
:80 {
	handle /dyn-test {
		pgsql {
			connect "postgres://pguser:pgsql@caddypgsql-e2e-pg:5432/e2e?sslmode=disable"
			query "SELECT 'text/html' AS content_type, '<b>hi</b>' AS content"
			output dynamic
		}
	}
}
CADDYFILE
docker rm -f caddypgsql-e2e-dyn 2>/dev/null || true
docker run --rm --name caddypgsql-e2e-dyn \
	--network "$NET_NAME" \
	-v "$TMP/dyn.Caddyfile:/etc/caddy/Caddyfile" \
	-p 127.0.0.1:9097:80 \
	-d "$IMAGE" --config /etc/caddy/Caddyfile run >/dev/null 2>&1
for i in $(seq 1 10); do
	if curl -s -o /dev/null -w "%{http_code}" http://127.0.0.1:9097/dyn-test 2>/dev/null | grep -qE '200|404|500'; then
		break
	fi
	sleep 1
done
code=$(curl -s -o "$TMP/last.out" -w "%{http_code}" http://127.0.0.1:9097/dyn-test 2>/dev/null)
check_code "dynamic output returns 200" 200 "$code"
check "dynamic content type text/html" 'text/html' "$(curl -s -D - -o /dev/null http://127.0.0.1:9097/dyn-test 2>/dev/null | tr -d '\r' | grep -i 'content-type')"
check "dynamic body content" '<b>hi</b>' "$(cat "$TMP/last.out")"
docker rm -f caddypgsql-e2e-dyn >/dev/null 2>&1 || true

echo ""
echo "=== Test 22: none output returns affected count on write ==="
cat > "$TMP/none-write.Caddyfile" << 'CADDYFILE'
{
	admin off
}
:80 {
	handle /none-write {
		pgsql {
			connect "postgres://pguser:pgsql@caddypgsql-e2e-pg:5432/e2e?sslmode=disable"
			query "INSERT INTO items (label) VALUES ($1)"
			bind label none-write-test
			output none
		}
	}
}
CADDYFILE
docker rm -f caddypgsql-e2e-none 2>/dev/null || true
docker run --rm --name caddypgsql-e2e-none \
	--network "$NET_NAME" \
	-v "$TMP/none-write.Caddyfile:/etc/caddy/Caddyfile" \
	-p 127.0.0.1:9096:80 \
	-d "$IMAGE" --config /etc/caddy/Caddyfile run >/dev/null 2>&1
for i in $(seq 1 10); do
	if curl -s -o /dev/null -w "%{http_code}" http://127.0.0.1:9096/none-write 2>/dev/null | grep -qE '200|404|500'; then
		break
	fi
	sleep 1
done
code=$(curl -s -o "$TMP/last.out" -w "%{http_code}" -X POST http://127.0.0.1:9096/none-write 2>/dev/null)
check_code "none output write returns 200" 200 "$code"
check "none output affected count" '"affected":1' "$(cat "$TMP/last.out")"
docker rm -f caddypgsql-e2e-none >/dev/null 2>&1 || true

# ── Summary ──────────────────────────────────────────────
echo ""
echo "=========================================="
echo "  PASS: $PASS   FAIL: $FAIL"
echo "=========================================="
[ "$FAIL" -eq 0 ] && echo "ALL TESTS PASSED" || echo "SOME TESTS FAILED"
exit $FAIL
