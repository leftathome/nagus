// Package sqliteoffer is the SQLite-backed offer.Store adapter.
//
// It is correct when it passes internal/offer/offerstoretest, the same contract
// MemoryStore passes -- that suite is the specification, this file is one
// implementation of it. The driver is modernc.org/sqlite (pure Go, CGO-free) so
// the binary still drops into distroless/static.
//
// # What persistence has to preserve
//
// The lifecycle folding in Put is the reason this layer exists, so it is done in
// a TRANSACTION against the stored row rather than as a blind upsert: FirstSeen
// must survive re-observation, LastSeen must only advance, MinPriceSeen must keep
// the lowest price ever seen (which is what still shows an ended discount), and a
// re-observed offer must revive from expired. A plain INSERT OR REPLACE would
// silently destroy all four.
package sqliteoffer

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/leftathome/nagus/internal/offer"
	"github.com/leftathome/nagus/internal/sourceterms"
)

// Store is a SQLite-backed offer.Store.
type Store struct {
	db *sql.DB
}

var _ offer.Store = (*Store)(nil)

const schema = `
CREATE TABLE IF NOT EXISTS offers (
	id               TEXT PRIMARY KEY,
	source_id        TEXT NOT NULL,
	source_key       TEXT NOT NULL,
	source_url       TEXT NOT NULL DEFAULT '',
	title            TEXT NOT NULL DEFAULT '',
	body             TEXT NOT NULL DEFAULT '',
	price_cents      INTEGER NOT NULL DEFAULT 0,
	currency         TEXT NOT NULL DEFAULT '',
	condition        TEXT NOT NULL DEFAULT '',
	seller           TEXT NOT NULL DEFAULT '',
	aspects_json     TEXT NOT NULL DEFAULT '{}',
	-- retired 2026-09-13: was the output of ComputeProvisionalKey, superseded by
-- the quark product_id. Kept, unwritten, so a fresh schema matches a migrated one;
-- existing rows keep their old values and nothing reads them.
	provisional_key  TEXT NOT NULL DEFAULT '',
	hint_brand       TEXT NOT NULL DEFAULT '',
	hint_mpn         TEXT NOT NULL DEFAULT '',
	hint_gtin        TEXT NOT NULL DEFAULT '',
	hint_model       TEXT NOT NULL DEFAULT '',
	hint_text        TEXT NOT NULL DEFAULT '',
	first_seen_ns    INTEGER NOT NULL DEFAULT 0,
	last_seen_ns     INTEGER NOT NULL DEFAULT 0,
	min_price_cents  INTEGER NOT NULL DEFAULT 0,
	status           TEXT NOT NULL DEFAULT 'active',
	outcome          TEXT NOT NULL DEFAULT '',
	expired_at_ns    INTEGER NOT NULL DEFAULT 0,
	resolution_state      TEXT NOT NULL DEFAULT 'unattempted',
	product_id            TEXT NOT NULL DEFAULT '',
	resolution_generation INTEGER NOT NULL DEFAULT 0,
	resolved_at_ns        INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_offers_source ON offers(source_id);
CREATE INDEX IF NOT EXISTS idx_offers_status ON offers(status);
CREATE INDEX IF NOT EXISTS idx_offers_last_seen ON offers(last_seen_ns);
-- The provisional-key dedup index is gone with the key; product_id (below)
-- is the dedup path now.
DROP INDEX IF EXISTS idx_offers_provisional_key;

-- Price history (nagus-0ta): append-only, one row per price CHANGE (plus the
-- first known price), written in Put's transaction. The primary key is the
-- read path (one offer's points in time order) and the conflict target: two
-- points of one offer at one instant are one point. No foreign key: SQLite
-- enforces none without PRAGMA foreign_keys, so ApplyRetention deletes an
-- offer's rows explicitly, in the same transaction as the offer.
CREATE TABLE IF NOT EXISTS offer_price_history (
	offer_id       TEXT NOT NULL,
	observed_at_ns INTEGER NOT NULL,
	price_cents    INTEGER NOT NULL,
	currency       TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (offer_id, observed_at_ns)
) WITHOUT ROWID;
`

// resolutionColumns are the quark-resolution columns, added after the table
// first shipped. SQLite has no ADD COLUMN IF NOT EXISTS, so existing databases
// get them via migrateResolution; new databases get them from schema above.
var resolutionColumns = []struct{ name, ddl string }{
	{"resolution_state", `TEXT NOT NULL DEFAULT 'unattempted'`},
	{"product_id", `TEXT NOT NULL DEFAULT ''`},
	{"resolution_generation", `INTEGER NOT NULL DEFAULT 0`},
	{"resolved_at_ns", `INTEGER NOT NULL DEFAULT 0`},
	// QUARK-02 text hints: '' keeps every existing fingerprint unchanged.
	{"hint_text", `TEXT NOT NULL DEFAULT ''`},
	// QUARK-04 wine vintage mode from quark's resolution specs; '' = quark
	// said nothing, which is true of every existing row.
	{"vintage_mode", `TEXT NOT NULL DEFAULT ''`},
	// Offer timing (nagus-417): price change, previous price, source-stated
	// end. A constant default keeps ADD COLUMN metadata-only.
	{"price_changed_at_ns", `INTEGER NOT NULL DEFAULT 0`},
	{"previous_price_cents", `INTEGER NOT NULL DEFAULT 0`},
	{"ends_at_ns", `INTEGER NOT NULL DEFAULT 0`},
	// nagus-voe: 0 (unvetted) is exactly true of every existing row.
	{"hint_vetted", `INTEGER NOT NULL DEFAULT 0`},
}

// resolutionIndexes run AFTER migrateResolution, because on an existing
// database the columns they index do not exist until it has run.
const resolutionIndexes = `
CREATE INDEX IF NOT EXISTS idx_offers_resolution_state ON offers(resolution_state);
CREATE INDEX IF NOT EXISTS idx_offers_product_id ON offers(product_id);
`

// migrateResolution adds any missing resolution column. Additive only: every
// existing offer defaults to unattempted, which is exactly true -- quark has
// never been asked about it.
func migrateResolution(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(offers)`)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		have[name] = true
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, c := range resolutionColumns {
		if have[c.name] {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE offers ADD COLUMN ` + c.name + ` ` + c.ddl); err != nil {
			return fmt.Errorf("add column %s: %w", c.name, err)
		}
	}
	_, err = db.Exec(resolutionIndexes)
	return err
}

// New opens (or creates) an offer database at dsn and applies the schema.
func New(dsn string) (*Store, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("sqliteoffer: open %s: %w", dsn, err)
	}
	// SQLite is a single writer, and nagus runs ONE INGEST GOROUTINE PER SOURCE
	// all writing this one database. Capping the pool at a single connection
	// serialises them; without it, two sources ingesting concurrently produce
	// "database is locked (SQLITE_BUSY)" and silently drop offers. It also makes
	// the pragmas below actually stick, since database/sql applies an Exec to
	// whichever pooled connection it lands on -- with a pool of one there is no
	// other connection to miss them. (Matches internal/store/sqlitestore.)
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000;`); err != nil {
		db.Close()
		return nil, fmt.Errorf("sqliteoffer: pragma: %w", err)
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("sqliteoffer: schema: %w", err)
	}
	if err := migrateResolution(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("sqliteoffer: migrate resolution columns: %w", err)
	}
	if _, err := db.Exec(mailSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("sqliteoffer: mail state schema: %w", err)
	}
	if _, err := db.Exec(heldSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("sqliteoffer: held listings schema: %w", err)
	}
	if err := migrateHeld(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("sqliteoffer: migrate held listings: %w", err)
	}
	if _, err := db.Exec(`DELETE FROM held_listings WHERE held_at_ns < ? OR (ends_at_ns > 0 AND ends_at_ns < ?)`,
		time.Now().Add(-offer.MaxHold).UnixNano(), time.Now().Add(-offer.HeldEndedGrace).UnixNano()); err != nil {
		db.Close()
		return nil, fmt.Errorf("sqliteoffer: forget held listings: %w", err)
	}
	if err := migrateMailState(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("sqliteoffer: migrate mail state: %w", err)
	}
	return &Store{db: db}, nil
}

// Close releases the database handle.
func (s *Store) Close() error { return s.db.Close() }

// Put inserts or updates an offer, folding lifecycle against the stored row.
//
// The read-modify-write runs inside a transaction because the fold depends on
// the previous row: two concurrent ingests of the same source would otherwise be
// able to interleave and lose a FirstSeen or a MinPriceSeen.
func (s *Store) Put(ctx context.Context, o offer.Offer) error {
	if err := o.Validate(); err != nil {
		return err
	}
	if o.ID == "" {
		o.ID = offer.DeterministicID(o.SourceID, o.SourceKey)
	}
	if o.Status == "" {
		o.Status = offer.StatusActive
	}
	if o.FirstSeen.IsZero() {
		o.FirstSeen = o.LastSeen
	}
	if o.MinPriceSeen == 0 || (o.PriceCents > 0 && o.PriceCents < o.MinPriceSeen) {
		o.MinPriceSeen = o.PriceCents
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqliteoffer: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Price-change fields are derived, never the caller's (offer.Store.Put).
	// A first insert stamps FirstSeen.
	o.PriceChangedAt, o.PreviousPriceCents = o.FirstSeen, 0
	incomingPrice, observedAt := o.PriceCents, o.LastSeen
	prior := offer.PriorPrice{}
	var prevFirst, prevLast, prevMin, prevPrice, prevChanged, prevPrevious int64
	var prevCurrency string
	err = tx.QueryRowContext(ctx,
		`SELECT first_seen_ns, last_seen_ns, min_price_cents, price_cents, price_changed_at_ns, previous_price_cents, currency FROM offers WHERE id = ?`, o.ID,
	).Scan(&prevFirst, &prevLast, &prevMin, &prevPrice, &prevChanged, &prevPrevious, &prevCurrency)
	switch err {
	case nil:
		// Price change: a different non-zero price stamps the observation
		// time (never earlier than the stored stamp, a pre-column 0 meaning
		// first_seen) and keeps the stored price as the previous one.
		changed := prevChanged
		if changed == 0 {
			changed = prevFirst
		}
		prior = offer.PriorPrice{Exists: true, PriceCents: prevPrice, Currency: prevCurrency, ChangedAt: timeOrZero(changed)}
		if offer.HistoryNeedsProbe(prior, incomingPrice) {
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM offer_price_history WHERE offer_id = ? LIMIT 1)`, o.ID).Scan(&n); err != nil {
				return fmt.Errorf("sqliteoffer: probe history: %w", err)
			}
			prior.HasHistory = n > 0
		}
		o.PreviousPriceCents = prevPrevious
		if o.PriceCents == 0 {
			// An unknown-price poll keeps the last known price.
			o.PriceCents = prevPrice
		} else if prevPrice > 0 && o.PriceCents != prevPrice {
			o.PreviousPriceCents = prevPrice
			if obs := o.LastSeen.UnixNano(); obs > changed {
				changed = obs
			}
		}
		o.PriceChangedAt = timeOrZero(changed)
		// FirstSeen never moves forward on re-observation.
		if prevFirst != 0 && (o.FirstSeen.IsZero() || prevFirst < o.FirstSeen.UnixNano()) {
			o.FirstSeen = time.Unix(0, prevFirst).UTC()
		}
		// LastSeen only advances, so a late/out-of-order write cannot make a
		// live offer look stale and get expired by the next housekeeping pass.
		if prevLast > o.LastSeen.UnixNano() {
			o.LastSeen = time.Unix(0, prevLast).UTC()
		}
		// Lowest EVER, ignoring 0 which means unknown rather than free.
		if prevMin > 0 && (o.MinPriceSeen == 0 || prevMin < o.MinPriceSeen) {
			o.MinPriceSeen = prevMin
		}
	case sql.ErrNoRows:
		// new offer
	default:
		return fmt.Errorf("sqliteoffer: read previous: %w", err)
	}

	if o.Status == offer.StatusActive {
		o.ExpiredAt = time.Time{}
	}
	aspects, err := json.Marshal(nonNilMap(o.Aspects))
	if err != nil {
		return fmt.Errorf("sqliteoffer: encode aspects: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO offers (
  id, source_id, source_key, source_url, title, body,
  price_cents, currency, condition, seller, aspects_json,
  hint_brand, hint_mpn, hint_gtin, hint_model, hint_text,
  first_seen_ns, last_seen_ns, min_price_cents, status, outcome, expired_at_ns,
  price_changed_at_ns, previous_price_cents, ends_at_ns, hint_vetted
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(id) DO UPDATE SET
  -- Resolution survives a re-ingest of the SAME hint and resets on a changed
  -- one. SET expressions see the row as it was BEFORE this update, so these
  -- CASEs compare the stored hint with the incoming one even though the hint
  -- columns are themselves being overwritten below. New rows take the column
  -- defaults (unattempted); Put never writes a caller-supplied resolution.
  resolution_state = CASE WHEN `+sameHint+` THEN offers.resolution_state ELSE 'unattempted' END,
  product_id = CASE WHEN `+sameHint+` THEN offers.product_id ELSE '' END,
  resolution_generation = CASE WHEN `+sameHint+` THEN offers.resolution_generation ELSE 0 END,
  resolved_at_ns = CASE WHEN `+sameHint+` THEN offers.resolved_at_ns ELSE 0 END,
  vintage_mode = CASE WHEN `+sameHint+` THEN offers.vintage_mode ELSE '' END,
  source_url=excluded.source_url, title=excluded.title, body=excluded.body,
  price_cents=excluded.price_cents, currency=excluded.currency,
  condition=excluded.condition, seller=excluded.seller,
  aspects_json=excluded.aspects_json,
  hint_brand=excluded.hint_brand, hint_mpn=excluded.hint_mpn,
  hint_gtin=excluded.hint_gtin, hint_model=excluded.hint_model,
  hint_text=excluded.hint_text,
  first_seen_ns=excluded.first_seen_ns, last_seen_ns=excluded.last_seen_ns,
  min_price_cents=excluded.min_price_cents, status=excluded.status,
  outcome=excluded.outcome, expired_at_ns=excluded.expired_at_ns,
  price_changed_at_ns=excluded.price_changed_at_ns,
  previous_price_cents=excluded.previous_price_cents,
  ends_at_ns=excluded.ends_at_ns, hint_vetted=excluded.hint_vetted`,
		o.ID, o.SourceID, o.SourceKey, o.SourceURL, o.Title, o.Body,
		o.PriceCents, o.Currency, o.Condition, o.Seller, string(aspects),
		o.ProductHint.Brand, o.ProductHint.MPN, o.ProductHint.GTIN, o.ProductHint.Model, o.ProductHint.Text,
		o.FirstSeen.UnixNano(), o.LastSeen.UnixNano(), o.MinPriceSeen,
		string(o.Status), string(o.Outcome), nsOrZero(o.ExpiredAt),
		nsOrZero(o.PriceChangedAt), o.PreviousPriceCents, nsOrZero(o.EndsAt), o.ProductHint.Vetted,
	)
	if err != nil {
		return fmt.Errorf("sqliteoffer: upsert: %w", err)
	}
	if sourceterms.Transient(o.SourceID, o.SourceURL) {
		// No price history for a transient source (nagus-03bk): nothing over
		// time is kept, and what was stored before is dropped.
		if _, err := tx.ExecContext(ctx, `UPDATE offers SET first_seen_ns = 0, min_price_cents = 0, price_changed_at_ns = 0, previous_price_cents = 0 WHERE id = ?`, o.ID); err != nil {
			return fmt.Errorf("sqliteoffer: transient: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM offer_price_history WHERE offer_id = ?`, o.ID); err != nil {
			return fmt.Errorf("sqliteoffer: transient history: %w", err)
		}
		return tx.Commit()
	}
	anchor, row := offer.HistoryRows(prior, incomingPrice, o.Currency, observedAt, o.PriceChangedAt)
	if anchor != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO offer_price_history (offer_id, observed_at_ns, price_cents, currency)
VALUES (?,?,?,?) ON CONFLICT(offer_id, observed_at_ns) DO NOTHING`,
			o.ID, anchor.ObservedAt.UnixNano(), anchor.PriceCents, anchor.Currency); err != nil {
			return fmt.Errorf("sqliteoffer: history anchor: %w", err)
		}
	}
	if row != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO offer_price_history (offer_id, observed_at_ns, price_cents, currency)
VALUES (?,?,?,?) ON CONFLICT(offer_id, observed_at_ns) DO UPDATE SET price_cents = excluded.price_cents, currency = excluded.currency`,
			o.ID, row.ObservedAt.UnixNano(), row.PriceCents, row.Currency); err != nil {
			return fmt.Errorf("sqliteoffer: history: %w", err)
		}
	}
	return tx.Commit()
}

// Get returns one offer by id.
func (s *Store) Get(ctx context.Context, id string) (offer.Offer, bool, error) {
	rows, err := s.db.QueryContext(ctx, selectCols+` FROM offers WHERE id = ?`, id)
	if err != nil {
		return offer.Offer{}, false, fmt.Errorf("sqliteoffer: get: %w", err)
	}
	defer rows.Close()
	out, err := scanOffers(rows)
	if err != nil {
		return offer.Offer{}, false, err
	}
	if len(out) == 0 {
		return offer.Offer{}, false, nil
	}
	return out[0], true, nil
}

// Query returns offers matching q, most-recently-seen first. Expired offers are
// EXCLUDED unless q.IncludeExpired is set -- the safety default.
func (s *Store) Query(ctx context.Context, q offer.Query) ([]offer.Offer, error) {
	var where []string
	var args []any
	if !q.IncludeExpired {
		where = append(where, `status = ?`)
		args = append(args, string(offer.StatusActive))
	}
	if q.SourceID != "" {
		where = append(where, `source_id = ?`)
		args = append(args, q.SourceID)
	}
	if q.ProductID != "" {
		where = append(where, `product_id = ?`)
		args = append(args, q.ProductID)
	}
	if q.Seller != "" {
		where = append(where, `seller = ?`)
		args = append(args, q.Seller)
	}
	if !q.Since.IsZero() {
		where = append(where, `last_seen_ns >= ?`)
		args = append(args, q.Since.UnixNano())
	}
	sqlStr := selectCols + ` FROM offers`
	if len(where) > 0 {
		sqlStr += ` WHERE ` + strings.Join(where, ` AND `)
	}
	sqlStr += ` ORDER BY last_seen_ns DESC, id ASC`
	if q.Limit > 0 {
		sqlStr += fmt.Sprintf(` LIMIT %d`, q.Limit)
	}
	rows, err := s.db.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, fmt.Errorf("sqliteoffer: query: %w", err)
	}
	defer rows.Close()
	return scanOffers(rows)
}

// MarkExpired transitions a source's unseen offers to expired. It RETAINS them:
// an expired offer is still evidence about what a vendor charged and when.
func (s *Store) MarkExpired(ctx context.Context, sourceID string, notSeenSince time.Time, now time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx, `
UPDATE offers SET status = ?, expired_at_ns = ?
WHERE status = ? AND last_seen_ns < ? AND (? = '' OR source_id = ?)`,
		string(offer.StatusExpired), now.UnixNano(),
		string(offer.StatusActive), notSeenSince.UnixNano(), sourceID, sourceID)
	if err != nil {
		return 0, fmt.Errorf("sqliteoffer: mark expired: %w", err)
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// ApplyRetention enforces a source's retention policy. It is the only operation
// here that deletes.
func (s *Store) ApplyRetention(ctx context.Context, sourceID string, r offer.Retention, now time.Time) (int, error) {
	if err := r.Validate(); err != nil {
		return 0, err
	}
	hcut, purgeHistory := r.HistoryCutoff(now)
	if r.Policy == offer.RetainFull && !purgeHistory {
		return 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("sqliteoffer: retention begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if r.Holds() {
		if err := hold(ctx, tx, sourceID, r, now); err != nil {
			return 0, err
		}
	}
	if purgeHistory {
		// RetainFull keeps each offer's carry-in point (its newest row at or
		// before the cutoff): a row goes only when a NEWER row at or before
		// the cutoff supersedes it. Purge (eBay) keeps nothing older.
		carry := 0
		if r.KeepsCarryIn() {
			carry = 1
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM offer_price_history WHERE observed_at_ns < ?
AND offer_id IN (SELECT id FROM offers WHERE ? = '' OR source_id = ?)
AND (? = 0 OR EXISTS (SELECT 1 FROM offer_price_history h2
  WHERE h2.offer_id = offer_price_history.offer_id
    AND h2.observed_at_ns > offer_price_history.observed_at_ns AND h2.observed_at_ns <= ?))`,
			hcut.UnixNano(), sourceID, sourceID, carry, hcut.UnixNano()); err != nil {
			return 0, fmt.Errorf("sqliteoffer: purge price history: %w", err)
		}
	}
	n := int64(0)
	if r.Policy != offer.RetainFull {
		cutoff := now.Add(-r.Window).UnixNano()
		// A purged offer's history goes with it, whatever its observed_at.
		if _, err := tx.ExecContext(ctx, `DELETE FROM offer_price_history
WHERE offer_id IN (SELECT id FROM offers WHERE last_seen_ns < ? AND (? = '' OR source_id = ?))`,
			cutoff, sourceID, sourceID); err != nil {
			return 0, fmt.Errorf("sqliteoffer: purge offer history: %w", err)
		}
		res, err := tx.ExecContext(ctx,
			`DELETE FROM offers WHERE last_seen_ns < ? AND (? = '' OR source_id = ?)`,
			cutoff, sourceID, sourceID)
		if err != nil {
			return 0, fmt.Errorf("sqliteoffer: apply retention: %w", err)
		}
		if n, err = res.RowsAffected(); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("sqliteoffer: retention commit: %w", err)
	}
	return int(n), nil
}

// PriceHistory returns the retained history of each offer among ids, oldest
// first, at most perOffer of the newest rows observed at or after since.
// Chunked like Summaries.
func (s *Store) PriceHistory(ctx context.Context, ids []string, since time.Time, perOffer int) (map[string][]offer.PricePoint, error) {
	out := make(map[string][]offer.PricePoint, len(ids))
	for start := 0; start < len(ids); start += summariesChunk {
		chunk := ids[start:min(start+summariesChunk, len(ids))]
		args := make([]any, 0, len(chunk)+2)
		for _, id := range chunk {
			args = append(args, id)
		}
		args = append(args, nsOrZero(since), perOffer)
		rows, err := s.db.QueryContext(ctx, `SELECT offer_id, observed_at_ns, price_cents, currency FROM (
  SELECT offer_id, observed_at_ns, price_cents, currency,
         ROW_NUMBER() OVER (PARTITION BY offer_id ORDER BY observed_at_ns DESC) AS rn
  FROM offer_price_history
  WHERE offer_id IN (?`+strings.Repeat(",?", len(chunk)-1)+`) AND observed_at_ns >= ?
) WHERE ? <= 0 OR rn <= ?
ORDER BY offer_id, observed_at_ns`, append(args, perOffer)...)
		if err != nil {
			return nil, fmt.Errorf("sqliteoffer: price history: %w", err)
		}
		for rows.Next() {
			var id string
			var p offer.PricePoint
			var at int64
			if err := rows.Scan(&id, &at, &p.PriceCents, &p.Currency); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("sqliteoffer: price history scan: %w", err)
			}
			p.ObservedAt = timeOrZero(at)
			out[id] = append(out[id], p)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, fmt.Errorf("sqliteoffer: price history rows: %w", err)
		}
	}
	return out, nil
}

// sameHint is true when the stored hint equals the incoming one, column by
// column. Used inside the upsert's CASE expressions.
const sameHint = `(offers.hint_brand = excluded.hint_brand AND offers.hint_mpn = excluded.hint_mpn AND offers.hint_gtin = excluded.hint_gtin AND offers.hint_model = excluded.hint_model AND offers.hint_text = excluded.hint_text)`

// emptyHint is offer.ProductHint.Empty in SQL.
const emptyHint = `(hint_brand = '' AND hint_mpn = '' AND hint_gtin = '' AND hint_model = '' AND hint_text = '')`

// storedFingerprint computes offer.ProductHint.Fingerprint in SQL.
const storedFingerprint = `(hint_brand || '|' || hint_mpn || '|' || hint_gtin || '|' || hint_model || CASE WHEN hint_text <> '' THEN '|' || hint_text ELSE '' END)`

// PendingResolution returns never-asked offers first, then refusals recorded
// under a generation below retryBelowGeneration, each in id order.
func (s *Store) PendingResolution(ctx context.Context, limit int, retryBelowGeneration int64) ([]offer.Offer, error) {
	sqlStr := selectCols + ` FROM offers
WHERE (resolution_state IN ('unattempted', '')
   OR (resolution_state = 'refused' AND ? > 0 AND resolution_generation < ?))
  -- nagus-voe: a hint glovebox has not passed never reaches quark.
  AND (hint_vetted = 1 OR ` + emptyHint + `)
ORDER BY CASE WHEN resolution_state = 'refused' THEN 1 ELSE 0 END, id`
	if limit > 0 {
		sqlStr += fmt.Sprintf(` LIMIT %d`, limit)
	}
	rows, err := s.db.QueryContext(ctx, sqlStr, retryBelowGeneration, retryBelowGeneration)
	if err != nil {
		return nil, fmt.Errorf("sqliteoffer: pending resolution: %w", err)
	}
	defer rows.Close()
	return scanOffers(rows)
}

// RecordResolution stamps r only while the offer still carries the hint with
// this fingerprint; the WHERE clause is the race guard.
func (s *Store) RecordResolution(ctx context.Context, offerID, hintFingerprint string, r offer.Resolution) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
UPDATE offers SET resolution_state = ?, product_id = ?, resolution_generation = ?, resolved_at_ns = ?, vintage_mode = ?
WHERE id = ? AND `+storedFingerprint+` = ?`,
		string(r.State), r.ProductID, r.Generation, nsOrZero(r.At), r.VintageMode, offerID, hintFingerprint)
	if err != nil {
		return false, fmt.Errorf("sqliteoffer: record resolution: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// --- scanning -----------------------------------------------------------------

const selectCols = `SELECT
  id, source_id, source_key, source_url, title, body,
  price_cents, currency, condition, seller, aspects_json,
  hint_brand, hint_mpn, hint_gtin, hint_model, hint_text,
  first_seen_ns, last_seen_ns, min_price_cents, status, outcome, expired_at_ns,
  resolution_state, product_id, resolution_generation, resolved_at_ns, vintage_mode,
  price_changed_at_ns, previous_price_cents, ends_at_ns, hint_vetted`

func scanOffers(rows *sql.Rows) ([]offer.Offer, error) {
	var out []offer.Offer
	for rows.Next() {
		var o offer.Offer
		var aspects string
		var firstNS, lastNS, expiredNS, resolvedNS, changedNS, endsNS int64
		var status, outcome, resState string
		if err := rows.Scan(
			&o.ID, &o.SourceID, &o.SourceKey, &o.SourceURL, &o.Title, &o.Body,
			&o.PriceCents, &o.Currency, &o.Condition, &o.Seller, &aspects,
			&o.ProductHint.Brand, &o.ProductHint.MPN, &o.ProductHint.GTIN, &o.ProductHint.Model, &o.ProductHint.Text,
			&firstNS, &lastNS, &o.MinPriceSeen, &status, &outcome, &expiredNS,
			&resState, &o.Resolution.ProductID, &o.Resolution.Generation, &resolvedNS, &o.Resolution.VintageMode,
			&changedNS, &o.PreviousPriceCents, &endsNS, &o.ProductHint.Vetted,
		); err != nil {
			return nil, fmt.Errorf("sqliteoffer: scan: %w", err)
		}
		if aspects != "" {
			if err := json.Unmarshal([]byte(aspects), &o.Aspects); err != nil {
				return nil, fmt.Errorf("sqliteoffer: decode aspects: %w", err)
			}
		}
		o.FirstSeen = timeOrZero(firstNS)
		o.LastSeen = timeOrZero(lastNS)
		o.ExpiredAt = timeOrZero(expiredNS)
		o.PriceChangedAt = changedAtOrFirstSeen(changedNS, firstNS)
		o.EndsAt = timeOrZero(endsNS)
		o.Status = offer.Status(status)
		o.Outcome = offer.Outcome(outcome)
		o.Resolution.State = offer.ResolutionState(resState)
		if o.Resolution.State == "" {
			o.Resolution.State = offer.ResolutionUnattempted
		}
		o.Resolution.At = timeOrZero(resolvedNS)
		out = append(out, o)
	}
	return out, rows.Err()
}

// summariesChunk bounds the ids bound into one IN (...) list: SQLite builds
// before 3.32 cap a statement at 999 parameters. The single-connection pool
// serialises the chunks, which is fine for a read of a few thousand ids.
const summariesChunk = 500

// Summaries returns the summaries of the stored offers among ids, expired ones
// included.
func (s *Store) Summaries(ctx context.Context, ids []string) (map[string]offer.Summary, error) {
	out := make(map[string]offer.Summary, len(ids))
	for start := 0; start < len(ids); start += summariesChunk {
		chunk := ids[start:min(start+summariesChunk, len(ids))]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := s.db.QueryContext(ctx, `SELECT
  id, source_id, status, price_cents, min_price_cents, previous_price_cents,
  first_seen_ns, last_seen_ns, price_changed_at_ns, expired_at_ns, ends_at_ns,
  resolution_state, product_id, resolution_generation, resolved_at_ns, vintage_mode
FROM offers WHERE id IN (?`+strings.Repeat(",?", len(chunk)-1)+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("sqliteoffer: summaries: %w", err)
		}
		for rows.Next() {
			var sm offer.Summary
			var status, resState string
			var firstNS, lastNS, changedNS, expiredNS, endsNS, resolvedNS int64
			if err := rows.Scan(&sm.ID, &sm.SourceID, &status, &sm.PriceCents, &sm.MinPriceSeen, &sm.PreviousPriceCents,
				&firstNS, &lastNS, &changedNS, &expiredNS, &endsNS,
				&resState, &sm.Resolution.ProductID, &sm.Resolution.Generation, &resolvedNS, &sm.Resolution.VintageMode,
			); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("sqliteoffer: summaries scan: %w", err)
			}
			sm.Status = offer.Status(status)
			sm.FirstSeen, sm.LastSeen = timeOrZero(firstNS), timeOrZero(lastNS)
			sm.PriceChangedAt = changedAtOrFirstSeen(changedNS, firstNS)
			sm.ExpiredAt, sm.EndsAt = timeOrZero(expiredNS), timeOrZero(endsNS)
			sm.Resolution.State = offer.ResolutionState(resState)
			if sm.Resolution.State == "" {
				sm.Resolution.State = offer.ResolutionUnattempted
			}
			sm.Resolution.At = timeOrZero(resolvedNS)
			out[sm.ID] = sm.Scrubbed()
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, fmt.Errorf("sqliteoffer: summaries rows: %w", err)
		}
	}
	return out, nil
}

// BackfillPriceChangedAt gives every offer stored before price_changed_at_ns
// existed its first_seen, in primary-key batches (see offer.Backfiller and
// pgoffer's), returning how many rows it changed.
func (s *Store) BackfillPriceChangedAt(ctx context.Context, batch int) (int, error) {
	if batch <= 0 {
		batch = offer.DefaultBackfillBatch
	}
	total, last := 0, ""
	for {
		var upper string
		err := s.db.QueryRowContext(ctx,
			`SELECT id FROM offers WHERE id > ? ORDER BY id LIMIT 1 OFFSET ?`, last, batch-1).Scan(&upper)
		done := err == sql.ErrNoRows
		if err != nil && !done {
			return total, fmt.Errorf("sqliteoffer: backfill bound: %w", err)
		}
		q := `UPDATE offers SET price_changed_at_ns = first_seen_ns WHERE id > ? AND price_changed_at_ns = 0 AND first_seen_ns <> 0`
		args := []any{last}
		if !done {
			q += ` AND id <= ?`
			args = append(args, upper)
		}
		res, err := s.db.ExecContext(ctx, q, args...)
		if err != nil {
			return total, fmt.Errorf("sqliteoffer: backfill: %w", err)
		}
		n, _ := res.RowsAffected()
		total += int(n)
		if done {
			return total, nil
		}
		last = upper
	}
}

// changedAtOrFirstSeen reads a stored price_changed_at, where 0 (a row older
// than the column, not yet backfilled) means first_seen.
func changedAtOrFirstSeen(changedNS, firstNS int64) time.Time {
	if changedNS == 0 {
		return timeOrZero(firstNS)
	}
	return timeOrZero(changedNS)
}

func timeOrZero(ns int64) time.Time {
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns).UTC()
}

func nsOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func nonNilMap(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}
