-- Purge ALL rows of ONE source from nagus (no time cutoff).
--
-- One transaction, child-first:
--   offer_price_history (no FK; deleted explicitly, as nagus ApplyRetention does)
--   items
--   offers
-- Aborts, deleting nothing, unless the counts it is about to delete equal the
-- counts you pass in from a fresh read-only count taken just before.
--
-- Usage (source, all three counts and finish are REQUIRED):
--   psql "$DSN" -v ON_ERROR_STOP=1 -v source=dynamics365:chateau-ste-michelle \
--     -v exp_offers=149 -v exp_history=25 -v exp_items=149 \
--     -v finish=ROLLBACK -f purge-source.sql      # dry run
--   ... -v finish=COMMIT ...                      # real run
--
-- Remove the source from the nagus config and let the pod roll BEFORE running
-- this, or the next poll re-creates the rows. Fully-deleted offers lose their
-- quark product_id linkage with the row.
\set ON_ERROR_STOP on
\if :{?finish}
\else
  \echo 'finish=ROLLBACK or COMMIT is required'
  SELECT 1/0;
\endif
\if :{?source}
\else
  \echo 'source is required'
  SELECT 1/0;
\endif
\if :{?exp_offers}
\else
  \echo 'exp_offers, exp_history, exp_items are required'
  SELECT 1/0;
\endif
\if :{?exp_history}
\else
  \echo 'exp_offers, exp_history, exp_items are required'
  SELECT 1/0;
\endif
\if :{?exp_items}
\else
  \echo 'exp_offers, exp_history, exp_items are required'
  SELECT 1/0;
\endif

SELECT :'finish' IN ('ROLLBACK', 'COMMIT') AS finish_ok \gset
\if :finish_ok
\else
  \echo 'finish must be exactly ROLLBACK or COMMIT'
  SELECT 1/0;
\endif

BEGIN;
SET LOCAL lock_timeout = '10s';
SET LOCAL statement_timeout = '120s';
-- Serialise against nagus writers for the few seconds this takes; readers continue.
LOCK TABLE offers, offer_price_history, items IN SHARE ROW EXCLUSIVE MODE;

SELECT set_config('purge.source',      :'source',      true),
       set_config('purge.exp_offers',  :'exp_offers',  true),
       set_config('purge.exp_history', :'exp_history', true),
       set_config('purge.exp_items',   :'exp_items',   true) \gset

-- Abort unless the totals match the fresh read-only count exactly.
DO $$
DECLARE
  src text := current_setting('purge.source');
  n_off bigint; n_his bigint; n_itm bigint;
BEGIN
  SELECT count(*) INTO n_off FROM offers WHERE source_id = src;
  SELECT count(*) INTO n_his FROM offer_price_history h
   JOIN offers o ON o.id = h.offer_id WHERE o.source_id = src;
  SELECT count(*) INTO n_itm FROM items WHERE source_id = src;
  RAISE NOTICE 'source % : offers %, offer_price_history %, items %', src, n_off, n_his, n_itm;
  IF n_off <> current_setting('purge.exp_offers')::bigint
     OR n_his <> current_setting('purge.exp_history')::bigint
     OR n_itm <> current_setting('purge.exp_items')::bigint THEN
    RAISE EXCEPTION 'count mismatch: offers % (exp %), history % (exp %), items % (exp %); nothing deleted',
      n_off, current_setting('purge.exp_offers'), n_his, current_setting('purge.exp_history'),
      n_itm, current_setting('purge.exp_items');
  END IF;
END $$;

-- Child first. History must go before offers: the join needs the offer rows.
WITH d AS (
  DELETE FROM offer_price_history h USING offers o
  WHERE h.offer_id = o.id AND o.source_id = current_setting('purge.source')
  RETURNING 1)
SELECT 'deleted offer_price_history' AS what, count(*) FROM d;

WITH d AS (
  DELETE FROM items WHERE source_id = current_setting('purge.source') RETURNING 1)
SELECT 'deleted items' AS what, count(*) FROM d;

WITH d AS (
  DELETE FROM offers WHERE source_id = current_setting('purge.source') RETURNING 1)
SELECT 'deleted offers' AS what, count(*) FROM d;

\echo '--- remaining for this source (before finish; expect none) ---'
SELECT 'offers' AS tbl, count(*) FROM offers WHERE source_id = current_setting('purge.source')
UNION ALL
SELECT 'items', count(*) FROM items WHERE source_id = current_setting('purge.source');

:finish;
