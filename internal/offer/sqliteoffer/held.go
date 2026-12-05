package sqliteoffer

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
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
	if err := holdKeys(ctx, tx, sourceID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM held_listings WHERE (? = '' OR source_id = ?)
AND (held_at_ns < ? OR (ends_at_ns > 0 AND ends_at_ns < ?))`, sourceID, sourceID, now.Add(-r.HoldFor).UnixNano(), ended); err != nil {
		return fmt.Errorf("sqliteoffer: forget held listings: %w", err)
	}
	return nil
}

// heldKeyColumns are the match-key columns (offer.MatchKeys), added after
// held_listings first shipped. SQLite has no ADD COLUMN IF NOT EXISTS, so
// migrateHeld adds those missing; empty / 0 is exactly true of an older row.
var heldKeyColumns = []struct{ name, ddl string }{
	{"match_codes", `TEXT NOT NULL DEFAULT ''`},
	{"capacity_tb", `TEXT NOT NULL DEFAULT ''`},
	{"match_vetted", `INTEGER NOT NULL DEFAULT 0`},
}

func migrateHeld(db *sql.DB) error {
	rows, err := db.Query(`SELECT name FROM pragma_table_info('held_listings')`)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		have[name] = true
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, c := range heldKeyColumns {
		if !have[c.name] {
			if _, err := db.Exec(`ALTER TABLE held_listings ADD COLUMN ` + c.name + ` ` + c.ddl); err != nil {
				return fmt.Errorf("add column %s: %w", c.name, err)
			}
		}
	}
	return nil
}

// holdKeys reads each held offer's match keys from its current text and stores
// those that replace the held ones (offer.MatchKeys.Replaces).
func holdKeys(ctx context.Context, tx *sql.Tx, sourceID string) error {
	rows, err := tx.QueryContext(ctx, `SELECT source_id, source_key, title, hint_brand, hint_mpn, hint_gtin, hint_model, hint_text, hint_vetted
FROM offers WHERE ? = '' OR source_id = ?`, sourceID, sourceID)
	if err != nil {
		return fmt.Errorf("sqliteoffer: hold keys: %w", err)
	}
	type keyed struct {
		sid, skey string
		k         offer.MatchKeys
	}
	var found []keyed
	for rows.Next() {
		var sid, skey, title string
		var h offer.ProductHint
		if err := rows.Scan(&sid, &skey, &title, &h.Brand, &h.MPN, &h.GTIN, &h.Model, &h.Text, &h.Vetted); err != nil {
			_ = rows.Close()
			return fmt.Errorf("sqliteoffer: hold keys scan: %w", err)
		}
		if k := offer.KeysFor(title, h); !k.Empty() {
			found = append(found, keyed{sid, skey, k})
		}
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("sqliteoffer: hold keys: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("sqliteoffer: hold keys: %w", err)
	}
	for _, f := range found {
		if _, err := tx.ExecContext(ctx, `UPDATE held_listings SET match_codes = ?, capacity_tb = ?, match_vetted = ?
WHERE source_id = ? AND source_key = ? AND (? OR match_vetted = 0)`,
			strings.Join(f.k.Codes, " "), f.k.CapacityTB, f.k.Vetted, f.sid, f.skey, f.k.Vetted); err != nil {
			return fmt.Errorf("sqliteoffer: hold keys: %w", err)
		}
	}
	return nil
}

// HeldListings implements offer.HeldStore.
func (s *Store) HeldListings(ctx context.Context, sourceID string) ([]offer.Held, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT source_id, source_key, start_price_cents, currency, condition, first_seen_ns, last_seen_ns, ends_at_ns, held_at_ns, product_id, match_codes, capacity_tb, match_vetted
FROM held_listings WHERE ? = '' OR source_id = ? ORDER BY source_id, source_key`, sourceID, sourceID)
	if err != nil {
		return nil, fmt.Errorf("sqliteoffer: held listings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []offer.Held
	for rows.Next() {
		var h offer.Held
		var first, last, ends, held int64
		var codes string
		if err := rows.Scan(&h.SourceID, &h.SourceKey, &h.StartPriceCents, &h.Currency, &h.Condition, &first, &last, &ends, &held, &h.ProductID,
			&codes, &h.Keys.CapacityTB, &h.Keys.Vetted); err != nil {
			return nil, fmt.Errorf("sqliteoffer: held listings scan: %w", err)
		}
		h.Keys.Codes = strings.Fields(codes)
		h.FirstSeen, h.LastSeen, h.EndsAt, h.HeldAt = timeOrZero(first), timeOrZero(last), timeOrZero(ends), timeOrZero(held)
		out = append(out, h)
	}
	return out, rows.Err()
}
