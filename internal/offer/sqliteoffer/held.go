package sqliteoffer

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/leftathome/nagus/internal/offer"
)

var _ offer.HeldStore = (*Store)(nil)

const heldSchema = `
-- Listings held after their offer is purged (offer.Held, nagus-z6y).
CREATE TABLE IF NOT EXISTS held_listings (
	source_id         TEXT NOT NULL,
	source_key        TEXT NOT NULL,
	start_price_cents INTEGER NOT NULL,
	currency          TEXT NOT NULL,
	condition         TEXT NOT NULL,
	first_seen_ns     INTEGER NOT NULL,
	last_seen_ns      INTEGER NOT NULL,
	ends_at_ns        INTEGER NOT NULL,
	held_at_ns        INTEGER NOT NULL,
	product_id        TEXT NOT NULL,
	PRIMARY KEY (source_id, source_key)
);
`

// hold copies the source's listings into held_listings and forgets those whose
// time is up. It must run before anything is purged, in the same transaction.
func hold(ctx context.Context, tx *sql.Tx, sourceID string, r offer.Retention, now time.Time) error {
	ended := r.HeldEndCutoff(now).UnixNano()
	if _, err := tx.ExecContext(ctx, `INSERT INTO held_listings (source_id, source_key, start_price_cents, currency, condition, first_seen_ns, last_seen_ns, ends_at_ns, held_at_ns, product_id)
SELECT o.source_id, o.source_key,
  COALESCE(h.price_cents, o.price_cents), COALESCE(h.currency, o.currency), o.condition, o.first_seen_ns, o.last_seen_ns, o.ends_at_ns, ?, o.product_id
FROM offers o LEFT JOIN offer_price_history h ON h.offer_id = o.id
  AND h.observed_at_ns = (SELECT min(f.observed_at_ns) FROM offer_price_history f WHERE f.offer_id = o.id)
WHERE (? = '' OR o.source_id = ?)
ON CONFLICT (source_id, source_key) DO UPDATE SET
  held_at_ns = CASE WHEN excluded.last_seen_ns > held_listings.last_seen_ns THEN excluded.held_at_ns ELSE held_listings.held_at_ns END,
  last_seen_ns = MAX(held_listings.last_seen_ns, excluded.last_seen_ns),
  -- A poll that omits the end does not erase a known one.
  ends_at_ns = CASE WHEN excluded.ends_at_ns <> 0 THEN excluded.ends_at_ns ELSE held_listings.ends_at_ns END,
  -- 0 is unknown: the first KNOWN price, with its currency, replaces it.
  currency = CASE WHEN held_listings.start_price_cents = 0 THEN excluded.currency ELSE held_listings.currency END,
  start_price_cents = CASE WHEN held_listings.start_price_cents = 0 THEN excluded.start_price_cents ELSE held_listings.start_price_cents END,
  product_id = CASE WHEN excluded.product_id <> '' THEN excluded.product_id ELSE held_listings.product_id END`, now.UnixNano(), sourceID, sourceID); err != nil {
		return fmt.Errorf("sqliteoffer: hold listings: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM held_listings WHERE (? = '' OR source_id = ?)
AND (held_at_ns < ? OR (ends_at_ns > 0 AND ends_at_ns < ?))`, sourceID, sourceID, now.Add(-r.HoldFor).UnixNano(), ended); err != nil {
		return fmt.Errorf("sqliteoffer: forget held listings: %w", err)
	}
	return nil
}

// HeldListings implements offer.HeldStore.
func (s *Store) HeldListings(ctx context.Context, sourceID string) ([]offer.Held, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT source_id, source_key, start_price_cents, currency, condition, first_seen_ns, last_seen_ns, ends_at_ns, held_at_ns, product_id
FROM held_listings WHERE ? = '' OR source_id = ? ORDER BY source_id, source_key`, sourceID, sourceID)
	if err != nil {
		return nil, fmt.Errorf("sqliteoffer: held listings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []offer.Held
	for rows.Next() {
		var h offer.Held
		var first, last, ends, held int64
		if err := rows.Scan(&h.SourceID, &h.SourceKey, &h.StartPriceCents, &h.Currency, &h.Condition, &first, &last, &ends, &held, &h.ProductID); err != nil {
			return nil, fmt.Errorf("sqliteoffer: held listings scan: %w", err)
		}
		h.FirstSeen, h.LastSeen, h.EndsAt, h.HeldAt = timeOrZero(first), timeOrZero(last), timeOrZero(ends), timeOrZero(held)
		out = append(out, h)
	}
	return out, rows.Err()
}
