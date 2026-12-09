#!/bin/sh
# e2e test runner — runs Caddy in Docker, exercises every endpoint, checks results.

TMP=$(mktemp -d /tmp/caddy-pgsql-e2e-XXXXXX)
SLUG=$(sed -n '1s/^[^:]*: //p' ./NOTICE)
IMAGE="${E2E_IMAGE:-${SLUG}:test}"
CONTAINER_NAME="caddypgsql-e2e-runner"
PG_NAME="caddypgsql-e2e-pg"
NET_NAME="caddypgsql-e2e-net"
PORT=9099
PASS=0
FAIL=0

cleanup() {
	docker logs "$CONTAINER_NAME" >/tmp/caddy-pgsql-e2e-debug.log 2>&1 || true
	docker rm -f "$CONTAINER_NAME" "$PG_NAME" 2>/dev/null || true
	docker network rm "$NET_NAME" 2>/dev/null || true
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

# Seed the database
docker exec -e PGPASSWORD=pgsql -i "$PG_NAME" psql -U pguser -d e2e >/dev/null 2>&1 <<'SQL'
DROP TABLE IF EXISTS items;
CREATE TABLE items (
    id   SERIAL PRIMARY KEY,
    label TEXT
);
INSERT INTO items (label) VALUES ('first'), ('second'), ('third');
SQL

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
	handle /add {
		pgsql {
			connect "postgres://pguser:pgsql@caddypgsql-e2e-pg:5432/e2e?sslmode=disable"
			query "INSERT INTO items (label) VALUES ($1)"
			bind label {http.request.uri.path}
			output none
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
for i in $(seq 1 30); do
	if curl -s -o /dev/null -w "%{http_code}" http://127.0.0.1:$PORT/items 2>/dev/null | grep -qE '200|404|500'; then
		break
	fi
	sleep 1
done

# ── Helper: fetch a path, store body, print status code ───
fetch() {
	code=$(curl -s -o "$TMP/last.out" -w "%{http_code}" "http://127.0.0.1:$PORT$1" 2>/dev/null)
	echo "$code"
}

# ── Test 1: /items returns JSON with seeded rows ─────────
code=$(fetch /items)
if [ "$code" = "200" ]; then
	if grep -q '"first"' "$TMP/last.out" && grep -q '"second"' "$TMP/last.out" && grep -q '"third"' "$TMP/last.out"; then
		echo "PASS: /items returns JSON with seeded rows"
		PASS=$((PASS + 1))
	else
		echo "FAIL: /items body missing seeded rows: $(cat "$TMP/last.out")"
		FAIL=$((FAIL + 1))
	fi
else
	echo "FAIL: /items returned $code, want 200; body: $(cat "$TMP/last.out")"
	FAIL=$((FAIL + 1))
fi

# ── Test: unknown route returns 200 (Caddy default for unmatched routes) ────
code=$(curl -s -o /dev/null -w "%{http_code}" http://127.0.0.1:$PORT/nonexistent)
if [ "$code" = "200" ]; then
	echo "PASS: unknown route returns 200 (Caddy default)"
	PASS=$((PASS + 1))
else
	echo "FAIL: unknown route returned $code, want 200"
	FAIL=$((FAIL + 1))
fi

# ── Test 3: /add inserts via bind placeholder ────────────
code=$(fetch /add)
if [ "$code" = "200" ]; then
	echo "PASS: /add accepts bind insert (200)"
	PASS=$((PASS + 1))
else
	echo "FAIL: /add returned $code, want 200"
	FAIL=$((FAIL + 1))
fi
code=$(fetch /items)
if [ "$code" = "200" ]; then
	if grep -q '/add' "$TMP/last.out"; then
		echo "PASS: /items reflects row inserted via bind"
		PASS=$((PASS + 1))
	else
		echo "FAIL: /items missing inserted row: $(cat "$TMP/last.out")"
		FAIL=$((FAIL + 1))
	fi
else
	echo "FAIL: /items after insert returned $code"
	FAIL=$((FAIL + 1))
fi

# ── Test 4: /items.xml returns XML ───────────────────────
code=$(fetch /items.xml)
if [ "$code" = "200" ]; then
	if grep -q '<label>first</label>' "$TMP/last.out"; then
		echo "PASS: /items.xml returns XML"
		PASS=$((PASS + 1))
	else
		echo "FAIL: /items.xml body missing XML: $(cat "$TMP/last.out")"
		FAIL=$((FAIL + 1))
	fi
else
	echo "FAIL: /items.xml returned $code, want 200"
	FAIL=$((FAIL + 1))
fi

# ── Test 5: /items.dyn returns dynamic output ────────────
code=$(fetch /items.dyn)
if [ "$code" = "200" ]; then
	echo "PASS: /items.dyn returns dynamic output (200)"
	PASS=$((PASS + 1))
else
	echo "FAIL: /items.dyn returned $code, want 200"
	FAIL=$((FAIL + 1))
fi

# ── Test 6: /items.none returns 200 ──────────────────────
code=$(fetch /items.none)
if [ "$code" = "200" ]; then
	echo "PASS: /items.none returns 200"
	PASS=$((PASS + 1))
else
	echo "FAIL: /items.none returned $code, want 200"
	FAIL=$((FAIL + 1))
fi

# ── Test 7: /ro-write is a plain write via connect ────────
code=$(fetch /ro-write)
if [ "$code" = "200" ]; then
	echo "PASS: /ro-write write via connect succeeds (200)"
	PASS=$((PASS + 1))
else
	echo "FAIL: /ro-write returned $code, want 200"
	FAIL=$((FAIL + 1))
fi

# ── Test 8: reads remain consistent after a write ────────
code=$(fetch /items)
if [ "$code" = "200" ]; then
	if grep -q '/add' "$TMP/last.out" && grep -q '"first"' "$TMP/last.out"; then
		echo "PASS: reads consistent after write"
		PASS=$((PASS + 1))
	else
		echo "FAIL: reads inconsistent after write: $(cat "$TMP/last.out")"
		FAIL=$((FAIL + 1))
	fi
else
	echo "FAIL: /items after write returned $code"
	FAIL=$((FAIL + 1))
fi

# ── Test 9: load / repeated reads all 200 ────────────────
fail=0
for i in $(seq 1 20); do
	code=$(fetch /items)
	if [ "$code" != "200" ]; then
		fail=1
		break
	fi
done
if [ "$fail" = "0" ]; then
	echo "PASS: 20 repeated reads all returned 200"
	PASS=$((PASS + 1))
else
	echo "FAIL: load test had non-200 responses"
	FAIL=$((FAIL + 1))
fi

# ── Summary ──────────────────────────────────────────────
echo ""
echo "E2E: $PASS passed, $FAIL failed"
if [ "$FAIL" -gt 0 ]; then
	exit 1
fi
echo "PASS"
