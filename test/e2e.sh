#!/bin/sh
# e2e test runner — runs Caddy in Docker, exercises every endpoint, checks results.
set -eu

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
docker exec -i "$PG_NAME" psql -U pguser -d e2e >/dev/null 2>&1 <<'SQL'
CREATE TABLE IF NOT EXISTS items (
    id   SERIAL PRIMARY KEY,
    label TEXT
);
INSERT INTO items (label) VALUES ('first'), ('second'), ('third');
SQL

# ── Create test Caddyfile ────────────────────────────────
cat > "$TMP/Caddyfile" << CADDY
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
			database default {
				connect "postgres://pguser:pgsql@caddypgsql-e2e-pg:5432/e2e?sslmode=disable"
			}
			query "SELECT id, label FROM items ORDER BY id"
			output json
		}
	}
}
CADDY

# ── Run Caddy ────────────────────────────────────────────
docker run --rm --name "$CONTAINER_NAME" \
	--network "$NET_NAME" \
	-v "$TMP/Caddyfile:/etc/caddy/Caddyfile" \
	-p 127.0.0.1:$PORT:80 \
	-d "$IMAGE" >/dev/null 2>&1

# Wait for Caddy to be ready
for i in $(seq 1 30); do
	if curl -s -o /dev/null -w "%{http_code}" http://127.0.0.1:$PORT/items 2>/dev/null | grep -qE '200|404|500'; then
		break
	fi
	sleep 1
done

# ── Test: items endpoint returns JSON ────────────────────
code=$(curl -s -o "$TMP/items.out" -w "%{http_code}" http://127.0.0.1:$PORT/items)
if [ "$code" != "200" ]; then
	echo "FAIL: /items returned $code, want 200"
	cat "$TMP/items.out"
	FAIL=$((FAIL + 1))
else
	if grep -q '"first"' "$TMP/items.out" && grep -q '"second"' "$TMP/items.out"; then
		echo "PASS: /items returns JSON with items"
		PASS=$((PASS + 1))
	else
		echo "FAIL: /items body missing items: $(cat "$TMP/items.out")"
		FAIL=$((FAIL + 1))
	fi
fi

# ── Test: unknown route returns 404 ──────────────────────
code=$(curl -s -o /dev/null -w "%{http_code}" http://127.0.0.1:$PORT/nonexistent)
if [ "$code" = "404" ]; then
	echo "PASS: unknown route returns 404"
	PASS=$((PASS + 1))
else
	echo "FAIL: unknown route returned $code, want 404"
	FAIL=$((FAIL + 1))
fi

# ── Summary ──────────────────────────────────────────────
echo ""
echo "E2E: $PASS passed, $FAIL failed"
if [ "$FAIL" -gt 0 ]; then
	exit 1
fi
echo "PASS"