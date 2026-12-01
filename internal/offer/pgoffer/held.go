package pgoffer

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/leftathome/nagus/internal/offer"
)

var _ offer.HeldStore = (*Store)(nil)

const heldSchema = `
-- Listings held after their offer is purged (offer.Held, nagus-z6y).
CREATE TABLE IF NOT EXISTS held_listings (
	source_id         TEXT NOT NULL,
	source_key        TEXT NOT NULL,
	start_price_cents BIGINT NOT NULL,
	currency          TEXT NOT NULL,
	condition         TEXT NOT NULL,
	first_seen_ns     BIGINT NOT NULL,
	last_seen_ns      BIGINT NOT NULL,
	ends_at_ns        BIGINT NOT NULL,
	held_at_ns        BIGINT NOT NULL,
	product_id        TEXT NOT NULL,
	PRIMARY KEY (source_id, source_key)
);
`

// hold copies the source's listings into held_listings and forgets those whose
// time is up. It must run before the purge, in its transaction, AFTER the purge
// has locked the offers it will delete: a quark answer that commits while the
// purge waits for that lock is then read here.
func hold(ctx context.Context, tx pgx.Tx, sourceID string, r offer.Retention, now time.Time) error {
	ended := r.HeldEndCutoff(now).UnixNano()
	if _, err := tx.Exec(ctx, `INSERT INTO held_listings AS held (source_id, source_key, start_price_cents, currency, condition, first_seen_ns, last_seen_ns, ends_at_ns, held_at_ns, product_id)
SELECT o.source_id, o.source_key,
  COALESCE(h.price_cents, o.price_cents), COALESCE(h.currency, o.currency), o.condition, o.first_seen_ns, o.last_seen_ns, o.ends_at_ns, $2, o.product_id
FROM offers o LEFT JOIN offer_price_history h ON h.offer_id = o.id
  AND h.observed_at_ns = (SELECT min(f.observed_at_ns) FROM offer_price_history f WHERE f.offer_id = o.id)
WHERE ($1 = '' OR o.source_id = $1)
ON CONFLICT (source_id, source_key) DO UPDATE SET
  held_at_ns = CASE WHEN EXCLUDED.last_seen_ns > held.last_seen_ns THEN EXCLUDED.held_at_ns ELSE held.held_at_ns END,
  last_seen_ns = GREATEST(held.last_seen_ns, EXCLUDED.last_seen_ns),
  -- A poll that omits the end does not erase a known one.
  ends_at_ns = CASE WHEN EXCLUDED.ends_at_ns <> 0 THEN EXCLUDED.ends_at_ns ELSE held.ends_at_ns END,
  -- 0 is unknown: the first KNOWN price, with its currency, replaces it.
  currency = CASE WHEN held.start_price_cents = 0 THEN EXCLUDED.currency ELSE held.currency END,
  start_price_cents = CASE WHEN held.start_price_cents = 0 THEN EXCLUDED.start_price_cents ELSE held.start_price_cents END,
  product_id = CASE WHEN EXCLUDED.product_id <> '' THEN EXCLUDED.product_id ELSE held.product_id END`, sourceID, now.UnixNano()); err != nil {
		return fmt.Errorf("pgoffer: hold listings: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM held_listings WHERE ($1 = '' OR source_id = $1)
AND (held_at_ns < $2 OR (ends_at_ns > 0 AND ends_at_ns < $3))`, sourceID, now.Add(-r.HoldFor).UnixNano(), ended); err != nil {
		return fmt.Errorf("pgoffer: forget held listings: %w", err)
	}
	return nil
}

// HeldListings implements offer.HeldStore.
func (s *Store) HeldListings(ctx context.Context, sourceID string) ([]offer.Held, error) {
	rows, err := s.pool.Query(ctx, `SELECT source_id, source_key, start_price_cents, currency, condition, first_seen_ns, last_seen_ns, ends_at_ns, held_at_ns, product_id
FROM held_listings WHERE $1 = '' OR source_id = $1 ORDER BY source_id, source_key`, sourceID)
	if err != nil {
		return nil, fmt.Errorf("pgoffer: held listings: %w", err)
	}
	defer rows.Close()
	var out []offer.Held
	for rows.Next() {
		var h offer.Held
		var first, last, ends, held int64
		if err := rows.Scan(&h.SourceID, &h.SourceKey, &h.StartPriceCents, &h.Currency, &h.Condition, &first, &last, &ends, &held, &h.ProductID); err != nil {
			return nil, fmt.Errorf("pgoffer: held listings scan: %w", err)
		}
		h.FirstSeen, h.LastSeen, h.EndsAt, h.HeldAt = timeOrZero(first), timeOrZero(last), timeOrZero(ends), timeOrZero(held)
		out = append(out, h)
	}
	return out, rows.Err()
}
