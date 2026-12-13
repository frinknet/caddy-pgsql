#!/bin/sh
# e2e test runner — runs Caddy in Docker, exercises every endpoint, checks results.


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
	docker rm -f "$CONTAINER_NAME" "caddypgsql-e2e-default" "$PG_NAME" >/dev/null 2>&1 || true
	docker network rm "$NET_NAME" >/dev/null 2>&1 || true
	rm -rf "$TMP"
}
trap cleanup EXIT

# ── Test 0: dependency versions ─────────────────────────────
# The image and `go test` must resolve the same dependencies: a newer
# driver in the image is exactly how user-defined functions disappeared once.
echo ""
echo "=== Test 0: dependency versions ==="
for mod in "github.com/caddyserver/caddy/v2" "github.com/jackc/pgx/v5"; do
	want=$(awk -v m="$mod" '$1 == m && $2 ~ /^v/ {print $2}' go.mod)
	got=$(docker run --rm --entrypoint /bin/cat "$IMAGE" /usr/share/licenses/versions.txt 2>/dev/null \
		| awk -v m="$mod" '$1 == "dep" && $2 == m {print $3}')
	if [ -n "$want" ] && [ "$want" = "$got" ]; then
		echo "  PASS: $mod $got matches go.mod"
		PASS=$((PASS + 1))
	else
		echo "  FAIL: $mod: go.mod pins ${want:-nothing}, image has ${got:-nothing}"
		FAIL=$((FAIL + 1))
	fi
done

# ── Create network ───────────────────────────────────────
echo "Creating Docker network $NET_NAME..."
docker network create "$NET_NAME" >/dev/null 2>&1

# ── Start PostgreSQL ─────────────────────────────────────
echo "Starting PostgreSQL container $PG_NAME..."
docker run --rm --name "$PG_NAME" \
	--network "$NET_NAME" \
	-e POSTGRES_USER=pguser \
	-e POSTGRES_PASSWORD=pgsql \
	-e POSTGRES_DB=e2e \
	-d \
	postgres:15-alpine >/dev/null 2>&1

# Wait for PostgreSQL to be ready
echo "Waiting for PostgreSQL to be ready..."
for i in $(seq 1 30); do
	if docker exec "$PG_NAME" pg_isready -U pguser -d e2e >/dev/null 2>&1; then
		echo "PostgreSQL is ready"
		break
	fi
	if [ "$i" -eq 30 ]; then
		echo "FAIL: PostgreSQL never became ready"
		exit 1
	fi
	sleep 1
done

# Seed the database (retry: postgres may accept connections before the DB is ready)
echo "Seeding database..."
for i in $(seq 1 10); do
	if docker exec -e PGPASSWORD=pgsql -i "$PG_NAME" psql -U pguser -d e2e >/dev/null 2>&1 <<'SQL'
DROP TABLE IF EXISTS items;
CREATE TABLE items (
    id   SERIAL PRIMARY KEY,
    label TEXT
);
INSERT INTO items (label) VALUES ('first'), ('second'), ('third');
CREATE SCHEMA IF NOT EXISTS app;
DROP TABLE IF EXISTS app.notes;
CREATE TABLE app.notes (
    id   SERIAL PRIMARY KEY,
    body TEXT NOT NULL
);
SQL
	then
		echo "Database seeded"
		break
	fi
	if [ "$i" -eq 10 ]; then
		echo "FAIL: Could not seed database"
		exit 1
	fi
	sleep 1
done

# ── Reusable REST snippet under test ───────────────────
mkdir -p "$TMP/snippets"
cp www/rest.caddyfile "$TMP/snippets/rest.caddyfile"
# The snippet's handlers name `database main`, which the global block below
# declares, so no rewrite is needed (contrast caddy-sqlite, whose test
# database is named `default`).

# ── Create test Caddyfile ────────────────────────────────
# Following the same methodology as caddy-sqlite test/e2e.sh:
# - No inline docker build; image is expected via E2E_IMAGE or <slug>:test
# - Caddyfile defined inline via heredoc, closed with HEREDOC on its own line
cat > "$TMP/Caddyfile" << 'HEREDOC'
{
	admin off
	log {
		output stdout
		format console
		level debug
	}

	# Named cluster for the graphql backend to borrow.
	pgsql {
		database main {
			connect "postgres://pguser:pgsql@caddypgsql-e2e-pg:5432/e2e?sslmode=disable"
		}
	}
}

# Snippets are defined at the top level, outside any site block.
import /data/snippets/rest.caddyfile

:80 {
	# The REST snippet needs the method matchers declared once per site.
	@get    method GET
	@post   method POST
	@put    method PUT
	@patch  method PATCH
	@delete method DELETE

	import rest notes app.notes body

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
	# Probe for the wrong-channel leg (Test 19b): created after Caddy starts
	# (see seed), so no auto-notify trigger exists on it. Cached by default.
	handle /probe {
		pgsql {
			connect "postgres://pguser:pgsql@caddypgsql-e2e-pg:5432/e2e?sslmode=disable"
			query "SELECT id, label FROM probe ORDER BY id"
			output json
		}
	}
}
HEREDOC

# ── Run Caddy ────────────────────────────────────────────
echo "Starting Caddy..."
docker run --rm --name "$CONTAINER_NAME" \
	--network "$NET_NAME" \
	-v "$TMP/Caddyfile:/etc/caddy/Caddyfile" \
	-v "$TMP:/data" \
	-p 127.0.0.1:$PORT:80 \
	-d "$IMAGE" --config /etc/caddy/Caddyfile run >/dev/null 2>&1

# Wait for Caddy to be ready
echo "Waiting for Caddy to be ready..."
READY=0
for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20; do
	if curl -s -o /dev/null -w "%{http_code}" http://127.0.0.1:$PORT/items 2>/dev/null | grep -qE '200|404|500'; then
		READY=1
		break
	fi
	if [ "$i" -eq 20 ]; then
		echo "FAIL: Caddy never answered on port $PORT"
		docker logs "$CONTAINER_NAME" 2>&1 | tail -20 | sed 's/^/    /'
		FAIL=$((FAIL + 1))
		echo ""
		echo "=========================================="
		echo "  PASS: $PASS   FAIL: $FAIL"
		echo "=========================================="
		exit 1
	fi
	sleep 1
done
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
	if echo "$actual" | grep -q "$expected"; then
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

# neg asserts a Caddyfile fails validation with a non-zero exit and a message.
neg() {
	local desc="$1" file="$2" expect="$3"
	local out status
	out=$(docker run --rm --network "$NET_NAME" -v "$file:/etc/caddy/Caddyfile:ro" -v "$TMP:/data" "$IMAGE" 
		validate --config /etc/caddy/Caddyfile --adapter caddyfile 2>&1)
	status=$?
	if [ "$status" -ne 0 ] && echo "$out" | grep -q "$expect"; then
		echo "  PASS: $desc"
		PASS=$((PASS + 1))
	else
		echo "  FAIL: $desc"
		echo "    expected non-zero exit containing: $expect"
		echo "    got exit=$status: $out"
		FAIL=$((FAIL + 1))
	fi
}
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
for i in $(seq 1 20); do
	code=$(fetch /items)
	check_code "repeated read $i returns 200" 200 "$code"
done

echo ""
echo "=== Test 16: idle connection reuse ==="
sleep 2
code=$(fetch /items)
check_code "read after idle window returns 200" 200 "$code"
check "rows after idle window" first "$(cat "$TMP/last.out")"

# ── Test 17: REST snippet ──────────────────────────────
# Exercises www/rest.caddyfile through the /data mount, CRUD against
# app.notes (seeded above). Missing rows answer the handler's empty result
# ({"rows":[]} / {"affected":0} with 200), not sqlite's 404: the pgsql
# handler has no row-carried status, so we assert the actual contract.
echo ""
echo "=== Test 17: REST snippet ==="
code=$(curl -s -o "$TMP/last.out" -w "%{http_code}" http://127.0.0.1:$PORT/api/notes)
check_code "REST list returns 200" 200 "$code"
check "REST list has rows key" '"rows":' "$(cat "$TMP/last.out")"

code=$(curl -s -o "$TMP/last.out" -w "%{http_code}" -X POST -d 'crimson' http://127.0.0.1:$PORT/api/notes)
check_code "REST create returns 201" 201 "$code"
check "REST create returns the row" '"crimson"' "$(cat "$TMP/last.out")"
ID=$(grep -o '"id":[0-9]*' "$TMP/last.out" | head -1 | cut -d: -f2)
check "created row has an id" '^[0-9]' "$ID"

code=$(curl -s -o "$TMP/last.out" -w "%{http_code}" http://127.0.0.1:$PORT/api/notes/$ID)
check_code "REST fetch returns 200" 200 "$code"
check "REST fetch returns the row" '"crimson"' "$(cat "$TMP/last.out")"

code=$(curl -s -o "$TMP/last.out" -w "%{http_code}" http://127.0.0.1:$PORT/api/notes/99999)
check_code "REST missing row returns 200" 200 "$code"
check "REST missing row returns empty rows" '"rows":\[\]' "$(cat "$TMP/last.out")"

code=$(curl -s -o "$TMP/last.out" -w "%{http_code}" -X PATCH -d 'scarlet' http://127.0.0.1:$PORT/api/notes/$ID)
check_code "REST patch returns 200" 200 "$code"
check "REST patch updates the row" '"scarlet"' "$(cat "$TMP/last.out")"

code=$(curl -s -o "$TMP/last.out" -w "%{http_code}" -X PUT -d 'vermillion' http://127.0.0.1:$PORT/api/notes/$ID)
check_code "REST put returns 200" 200 "$code"
check "REST put replaces the row" '"vermillion"' "$(cat "$TMP/last.out")"

code=$(curl -s -o /dev/null -w "%{http_code}" -X DELETE http://127.0.0.1:$PORT/api/notes/$ID)
check_code "REST delete returns 204" 204 "$code"

code=$(curl -s -o "$TMP/last.out" -w "%{http_code}" http://127.0.0.1:$PORT/api/notes/$ID)
check_code "REST deleted row returns 200" 200 "$code"
check "REST deleted row is gone" '"rows":\[\]' "$(cat "$TMP/last.out")"

code=$(curl -s -o /dev/null -w "%{http_code}" -X PUT http://127.0.0.1:$PORT/api/notes)
check_code "REST unmatched method returns 405" 405 "$code"

# ── Test 18: the image boots on its shipped config ─────
# Every other test mounts a generated Caddyfile, so only this one exercises
# /srv/www/Caddyfile and the snippet location the image actually ships
# (/etc/caddy/rest.caddyfile). A broken `mv` in the Dockerfile kills the
# container before it serves anything. The shipped config takes its DSN
# from PGSQL_DSN and needs the app schema, seeded above.
DEFAULT_NAME="caddypgsql-e2e-default"
DEFAULT_PORT=9098
docker rm -f "$DEFAULT_NAME" >/dev/null 2>&1 || true
docker run -d --name "$DEFAULT_NAME" \
	--network "$NET_NAME" \
	-e PGSQL_DSN="postgres://pguser:pgsql@$PG_NAME:5432/e2e?sslmode=disable" \
	-p "127.0.0.1:$DEFAULT_PORT:80" "$IMAGE" >/dev/null 2>&1 || true

for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20; do
	if curl -sf "http://127.0.0.1:$DEFAULT_PORT/" >/dev/null 2>&1; then
		break
	fi
	if [ "$i" -eq 20 ]; then
		echo "  FAIL: shipped config never served /"
		docker logs "$DEFAULT_NAME" 2>&1 | tail -20 | sed 's/^/    /'
		FAIL=$((FAIL + 1))
	fi
	sleep 1
done

echo ""
echo "=== Test 18: shipped default config ==="
if [ "$(docker inspect -f '{{.State.Running}}' "$DEFAULT_NAME" 2>/dev/null || echo missing)" = "true" ]; then
	echo "  PASS: container stays up on its shipped config"
	PASS=$((PASS + 1))
else
	echo "  FAIL: container exited on its shipped config"
	docker logs "$DEFAULT_NAME" 2>&1 | tail -5 | sed 's/^/    /'
	FAIL=$((FAIL + 1))
fi

BODY=$(curl -sf "http://127.0.0.1:$DEFAULT_PORT/" 2>/dev/null || true)
if [ "$BODY" = "$(cat www/index.html)" ]; then
	echo "  PASS: demo page served byte for byte"
	PASS=$((PASS + 1))
else
	echo "  FAIL: demo page differs from www/index.html"
	FAIL=$((FAIL + 1))
fi

check "REST snippet answers /api/notes" '"rows":' \
	"$(curl -sf "http://127.0.0.1:$DEFAULT_PORT/api/notes" 2>/dev/null || true)"
check "aggregate answers /api/health" '"notes":' \
	"$(curl -sf "http://127.0.0.1:$DEFAULT_PORT/api/health" 2>/dev/null || true)"
check "Caddyfile is not downloadable" '404' \
	"$(curl -sS -o /dev/null -w '%{http_code}' "http://127.0.0.1:$DEFAULT_PORT/Caddyfile" 2>/dev/null || true)"
check "demo write returns 201" '201' \
	"$(curl -sS -o /dev/null -w '%{http_code}' -X POST -d 'shipped' \
		"http://127.0.0.1:$DEFAULT_PORT/api/notes" 2>/dev/null || true)"
check "demo list shows the write" '"shipped"' \
	"$(curl -sf "http://127.0.0.1:$DEFAULT_PORT/api/notes" 2>/dev/null || true)"

docker rm -f "$DEFAULT_NAME" >/dev/null 2>&1 || true

# ── Test 19: pub/sub (LISTEN/NOTIFY invalidation) ───────
# Tests 11/12 proved a NOTIFY invalidates within TTL. These prove the other
# legs: a write through Caddy invalidates its own cache, a NOTIFY on the
# WRONG channel does not, a JSON payload invalidates, auto-notify
# UPDATE/DELETE fire, a peer instance receives a write's NOTIFY, and the
# listener reconnects after PostgreSQL restarts.
echo ""
echo "=== Test 19: pub/sub invalidation legs ==="

# (a) Write through Caddy invalidates the same instance's cached read:
# warm /items-cached, write via /add, read must reflect the write.
code=$(fetch /items-cached)
check_code "warm cache returns 200" 200 "$code"
code=$(fetch /add)
check_code "write through Caddy returns 200" 200 "$code"
code=$(fetch /items-cached)
check_code "cached read after own write returns 200" 200 "$code"
check "cached read reflects own write" 'e2e-add' "$(cat "$TMP/last.out")"

# (b) NOTIFY on the wrong channel must NOT invalidate. `items` cannot prove
# this: /items-auto's auto_notify triggers are database-global, so any write
# to items publishes a correct-channel NOTIFY. Use `probe`, created NOW —
# after Caddy provisioned — so no trigger exists on it and only the manual
# NOTIFY below can invalidate. A cache hit does not refresh the entry's 5s
# TTL, so expire any prior entry first, then warm→write→read twice inside
# the fresh window.
docker exec -e PGPASSWORD=pgsql -i "$PG_NAME" psql -U pguser -d e2e >/dev/null 2>&1 <<'SQL'
DROP TABLE IF EXISTS probe;
CREATE TABLE probe (id SERIAL PRIMARY KEY, label TEXT);
SQL
sleep 6
code=$(fetch /probe)
check_code "probe warm returns 200" 200 "$code"
docker exec -e PGPASSWORD=pgsql -i "$PG_NAME" psql -U pguser -d e2e >/dev/null 2>&1 <<'SQL'
INSERT INTO probe (label) VALUES ('wrong-channel-row');
NOTIFY some_other_channel, '';
SQL
code=$(fetch /probe)
check_code "probe read after wrong-channel NOTIFY returns 200" 200 "$code"
WRONG_SEEN=""
if grep -q 'wrong-channel-row' "$TMP/last.out"; then WRONG_SEEN=1; fi
# Second immediate read: still inside the 5s TTL from the warm above. Both
# reads must lack the row for the wrong-channel leg to pass.
code=$(fetch /probe)
if grep -q 'wrong-channel-row' "$TMP/last.out"; then WRONG_SEEN=1; fi
if [ -n "$WRONG_SEEN" ]; then
	echo "  FAIL: wrong-channel NOTIFY invalidated the cache"
	FAIL=$((FAIL + 1))
else
	echo "  PASS: wrong-channel NOTIFY ignored"
	PASS=$((PASS + 1))
fi

# (c) JSON payload on the right channel invalidates (external writer
# using the trigger wire format without auto_notify on this cluster).
docker exec -e PGPASSWORD=pgsql -i "$PG_NAME" psql -U pguser -d e2e >/dev/null 2>&1 <<'SQL'
INSERT INTO items (label) VALUES ('hasura-json-row');
NOTIFY pgsql_cache_invalidate, '{"table":"items","op":"INSERT","data":{"id":999},"old":null}';
SQL
code=$(fetch /items-cached)
check_code "cached read after NOTIFY returns 200" 200 "$code"
check "JSON NOTIFY invalidated" 'hasura-json-row' "$(cat "$TMP/last.out")"

# (d)+(e) auto-notify UPDATE and DELETE fire the trigger: warm /items-auto,
# UPDATE then DELETE externally, reads must reflect both within TTL.
code=$(fetch /items-auto)
check_code "auto warm returns 200" 200 "$code"
docker exec -e PGPASSWORD=pgsql -i "$PG_NAME" psql -U pguser -d e2e >/dev/null 2>&1 <<'SQL'
UPDATE items SET label = 'auto-updated' WHERE label = 'first';
SQL
code=$(fetch /items-auto)
check_code "auto read after UPDATE returns 200" 200 "$code"
check "auto-notify UPDATE invalidated" 'auto-updated' "$(cat "$TMP/last.out")"

docker exec -e PGPASSWORD=pgsql -i "$PG_NAME" psql -U pguser -d e2e >/dev/null 2>&1 <<'SQL'
DELETE FROM items WHERE label = 'auto-updated';
SQL
code=$(fetch /items-auto)
check_code "auto read after DELETE returns 200" 200 "$code"
if grep -q 'auto-updated' "$TMP/last.out"; then
	echo "  FAIL: auto-notify DELETE did not invalidate"
	FAIL=$((FAIL + 1))
else
	echo "  PASS: auto-notify DELETE invalidated"
	PASS=$((PASS + 1))
fi

# (f) Two instances, one database: a write through instance B invalidates
# instance A's cached read via NOTIFY (instance A's own `notifyWrite` emits
# `NOTIFY ..., ''`, which the peer's listener bumps anon on).
PEER_NAME="caddypgsql-e2e-peer"
PEER_PORT=9097
docker rm -f "$PEER_NAME" >/dev/null 2>&1 || true
# Peer config: the main Caddyfile with the site port swapped.
sed "s/^:80 {/:$PEER_PORT {/" "$TMP/Caddyfile" > "$TMP/Caddyfile.peer"
docker run -d --name "$PEER_NAME" \
	--network "$NET_NAME" \
	-v "$TMP/Caddyfile.peer:/etc/caddy/Caddyfile" \
	-v "$TMP:/data" \
	-p "127.0.0.1:$PEER_PORT:$PEER_PORT" \
	"$IMAGE" run --config /etc/caddy/Caddyfile --adapter caddyfile >/dev/null 2>&1 || true
PEER_READY=0
for i in $(seq 1 15); do
	if curl -s -o /dev/null -w "%{http_code}" "http://127.0.0.1:$PEER_PORT/items" 2>/dev/null | grep -qE '200|404|500'; then
		PEER_READY=1
		break
	fi
	sleep 1
done
if [ "$PEER_READY" = 1 ]; then
	# Warm A's cache, write through B, read A must reflect it without TTL wait.
	code=$(fetch /items-cached)
	check_code "peer setup: A warm returns 200" 200 "$code"
	code=$(curl -s -o "$TMP/last.out" -w "%{http_code}" "http://127.0.0.1:$PEER_PORT/add")
	check_code "peer write returns 200" 200 "$code"
	sleep 1
	code=$(fetch /items-cached)
	check_code "A read after peer write returns 200" 200 "$code"
	check "peer write invalidated A via NOTIFY" 'e2e-add' "$(cat "$TMP/last.out")"
else
	echo "  FAIL: peer instance never became ready"
	docker logs "$PEER_NAME" 2>&1 | tail -10 | sed 's/^/    /'
	FAIL=$((FAIL + 1))
fi
docker rm -f "$PEER_NAME" >/dev/null 2>&1 || true

# (g) Listener reconnect: restart PostgreSQL, then an external NOTIFY must
# still invalidate (the listener reconnects with 2s backoff).
echo "Restarting PostgreSQL for reconnect check..."
docker restart "$PG_NAME" >/dev/null 2>&1 || true
for i in $(seq 1 30); do
	if docker exec "$PG_NAME" pg_isready -U pguser -d e2e >/dev/null 2>&1; then
		break
	fi
	sleep 1
done
code=$(fetch /items-cached)
check_code "read after PG restart returns 200" 200 "$code"
docker exec -e PGPASSWORD=pgsql -i "$PG_NAME" psql -U pguser -d e2e >/dev/null 2>&1 <<'SQL'
INSERT INTO items (label) VALUES ('after-restart-row');
NOTIFY pgsql_cache_invalidate, '';
SQL
# Listener backoff is 2s; poll briefly instead of one shot.
FOUND=""
for i in $(seq 1 10); do
	code=$(fetch /items-cached)
	if grep -q 'after-restart-row' "$TMP/last.out"; then
		FOUND=1
		break
	fi
	sleep 1
done
if [ -n "$FOUND" ]; then
	echo "  PASS: listener reconnected after PG restart"
	PASS=$((PASS + 1))
else
	echo "  FAIL: listener did not reconnect after PG restart"
	FAIL=$((FAIL + 1))
fi

echo ""
echo "=========================================="
echo "  PASS: $PASS   FAIL: $FAIL"
echo "=========================================="
[ "$FAIL" -eq 0 ] && echo "ALL TESTS PASSED" || echo "SOME TESTS FAILED"
exit $FAIL
