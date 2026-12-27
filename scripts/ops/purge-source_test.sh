#!/usr/bin/env bash
# Tests purge-source.sql on a throwaway Postgres container with synthetic data.
set -euo pipefail
cd "$(dirname "$0")"
ENGINE=${ENGINE:-podman}
C=$($ENGINE run -d --rm -e POSTGRES_PASSWORD=x docker.io/library/postgres:17-alpine)
trap '$ENGINE stop "$C" >/dev/null' EXIT
for _ in $(seq 60); do $ENGINE exec "$C" pg_isready -U postgres -h 127.0.0.1 >/dev/null 2>&1 && break; sleep 1; done
sleep 2
q() { $ENGINE exec -i "$C" psql -U postgres -qAt -v ON_ERROR_STOP=1 "$@"; }
run() { $ENGINE exec -i "$C" psql -U postgres -v ON_ERROR_STOP=1 -v source=dynamics365:csm "$@" <purge-source.sql; }
q <<'S'
CREATE TABLE offers(id bigserial primary key, source_id text, last_seen_ns bigint);
CREATE TABLE offer_price_history(offer_id bigint, observed_at_ns bigint);
CREATE TABLE items(id bigserial primary key, source_id text, seen_at timestamptz);
INSERT INTO offers(source_id,last_seen_ns) SELECT 'dynamics365:csm', 1 FROM generate_series(1,3);
INSERT INTO offers(source_id,last_seen_ns) SELECT 'dynamics365:csm-other', 1 FROM generate_series(1,2);
INSERT INTO offer_price_history SELECT id, 1 FROM offers, generate_series(1,2);
INSERT INTO items(source_id,seen_at) SELECT 'dynamics365:csm', now() FROM generate_series(1,3);
INSERT INTO items(source_id,seen_at) SELECT 'dynamics365:csm-other', now() FROM generate_series(1,2);
S
total() { q -c "SELECT (SELECT count(*) FROM offers)||','||(SELECT count(*) FROM offer_price_history)||','||(SELECT count(*) FROM items)"; }
fail() { echo "FAIL: $*"; exit 1; }
[ "$(total)" = 5,10,5 ] || fail seed
EXP="-v exp_offers=3 -v exp_history=6 -v exp_items=3"
run $EXP -v finish=ROLLBACK >/dev/null
[ "$(total)" = 5,10,5 ] || fail "dry run changed data"
if run -v exp_offers=3 -v exp_history=7 -v exp_items=3 -v finish=COMMIT >/dev/null 2>&1; then fail "count mismatch did not abort"; fi
[ "$(total)" = 5,10,5 ] || fail "mismatch changed data"
if run $EXP -v finish=commit >/dev/null 2>&1; then fail "bad finish accepted"; fi
if $ENGINE exec -i "$C" psql -U postgres -v ON_ERROR_STOP=1 $EXP -v finish=COMMIT <purge-source.sql >/dev/null 2>&1; then fail "missing source accepted"; fi
if run -v exp_offers=3 -v exp_items=3 -v finish=COMMIT >/dev/null 2>&1; then fail "missing exp_history accepted"; fi
[ "$(total)" = 5,10,5 ] || fail "refusals changed data"
run $EXP -v finish=COMMIT >/dev/null
[ "$(total)" = 2,4,2 ] || fail "commit result $(total)"
[ "$(q -c "SELECT count(*) FROM offers WHERE source_id='dynamics365:csm-other'")" = 2 ] || fail "other source touched"
echo PASS
