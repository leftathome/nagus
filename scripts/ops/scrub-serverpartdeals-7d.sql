-- Scrub serverpartdeals data older than 7 days from nagus (owner-approved 7-day cap).
--
-- One transaction. Deletes ONLY rows of the two sources below, child-first:
--   offer_price_history (no FK; deleted explicitly, as nagus ApplyRetention does)
--   items
--   offers
-- Aborts, deleting nothing, unless the counts it is about to delete equal the
-- counts you pass in from a fresh read-only count taken just before.
--
-- Usage (all three counts and finish are REQUIRED):
--   psql "$DSN" -v ON_ERROR_STOP=1 \
--     -v exp_offers=570 -v exp_history=1818 -v exp_items=570 \
--     -v finish=ROLLBACK -f scrub-serverpartdeals-7d.sql      # dry run
--   ... -v finish=COMMIT ...                                  # real run
--
-- "Older than 7 days": offers by last_seen_ns, items by seen_at, history by
-- observed_at_ns, all against ONE cutoff taken at the start of the transaction.
-- History points older than the cutoff are removed for every offer of these
-- sources, including offers that are kept (the same rule the baseline counted).
-- Fully-deleted offers lose their quark product_id linkage with the row.
\set ON_ERROR_STOP on
\if :{?finish}
\else
  \echo 'finish=ROLLBACK or COMMIT is required'
  SELECT 1/0;
\endif
\if :{?exp_offers}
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

CREATE TEMP TABLE spd_scope ON COMMIT DROP AS
SELECT now() - interval '7 days' AS cutoff,
       (extract(epoch FROM now() - interval '7 days') * 1e9)::bigint AS cutoff_ns,
       ARRAY['shopify:serverpartdeals', 'shopify:serverpartdeals-servers'] AS sources;

SELECT set_config('spd.exp_offers',  :'exp_offers',  true),
       set_config('spd.exp_history', :'exp_history', true),
       set_config('spd.exp_items',   :'exp_items',   true) \gset

\echo '--- to be deleted (per source) ---'
SELECT 'offers' AS tbl, o.source_id, count(*) AS rows
FROM offers o, spd_scope s
WHERE o.source_id = ANY (s.sources) AND o.last_seen_ns < s.cutoff_ns
GROUP BY o.source_id
UNION ALL
SELECT 'offer_price_history', o.source_id, count(*)
FROM offer_price_history h JOIN offers o ON o.id = h.offer_id, spd_scope s
WHERE o.source_id = ANY (s.sources) AND h.observed_at_ns < s.cutoff_ns
GROUP BY o.source_id
UNION ALL
SELECT 'items', i.source_id, count(*)
FROM items i, spd_scope s
WHERE i.source_id = ANY (s.sources) AND i.seen_at < s.cutoff
GROUP BY i.source_id
ORDER BY 1, 2;

-- Abort unless the totals match the fresh read-only count exactly.
DO $$
DECLARE
  n_off  bigint; n_his bigint; n_itm bigint;
BEGIN
  SELECT count(*) INTO n_off FROM offers o, spd_scope s
   WHERE o.source_id = ANY (s.sources) AND o.last_seen_ns < s.cutoff_ns;
  SELECT count(*) INTO n_his FROM offer_price_history h
   JOIN offers o ON o.id = h.offer_id, spd_scope s
   WHERE o.source_id = ANY (s.sources) AND h.observed_at_ns < s.cutoff_ns;
  SELECT count(*) INTO n_itm FROM items i, spd_scope s
   WHERE i.source_id = ANY (s.sources) AND i.seen_at < s.cutoff;
  IF n_off <> current_setting('spd.exp_offers')::bigint
     OR n_his <> current_setting('spd.exp_history')::bigint
     OR n_itm <> current_setting('spd.exp_items')::bigint THEN
    RAISE EXCEPTION 'count mismatch: offers % (exp %), history % (exp %), items % (exp %); nothing deleted',
      n_off, current_setting('spd.exp_offers'), n_his, current_setting('spd.exp_history'),
      n_itm, current_setting('spd.exp_items');
  END IF;
END $$;

-- Child first. History must go before offers: the join needs the offer rows.
WITH d AS (
  DELETE FROM offer_price_history h USING offers o, spd_scope s
  WHERE h.offer_id = o.id AND o.source_id = ANY (s.sources) AND h.observed_at_ns < s.cutoff_ns
  RETURNING 1)
SELECT 'deleted offer_price_history' AS what, count(*) FROM d;

WITH d AS (
  DELETE FROM items i USING spd_scope s
  WHERE i.source_id = ANY (s.sources) AND i.seen_at < s.cutoff
  RETURNING 1)
SELECT 'deleted items' AS what, count(*) FROM d;

WITH d AS (
  DELETE FROM offers o USING spd_scope s
  WHERE o.source_id = ANY (s.sources) AND o.last_seen_ns < s.cutoff_ns
  RETURNING 1)
SELECT 'deleted offers' AS what, count(*) FROM d;

\echo '--- remaining for these sources (before finish) ---'
SELECT 'offers' AS tbl, source_id, count(*) FROM offers
 WHERE source_id IN ('shopify:serverpartdeals','shopify:serverpartdeals-servers') GROUP BY source_id
UNION ALL
SELECT 'items', source_id, count(*) FROM items
 WHERE source_id IN ('shopify:serverpartdeals','shopify:serverpartdeals-servers') GROUP BY source_id
ORDER BY 1, 2;

:finish;
