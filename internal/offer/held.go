package offer

import (
	"context"
	"time"
)

// Held is what nagus keeps of a listing after its offer is purged, so that the
// listing can still be checked when it ends (nagus-z6y, nagus-dhh): its key and
// how it started, and the codes and capacity its text stated. No text, no
// link, no seller (though an item number is enough to find the listing while
// it exists).
//
// Table held_listings, one row per (source_id, source_key). Written only by
// ApplyRetention, for a source whose Retention.HoldFor is set, in the same
// transaction as the purge and before it. Forgotten HeldEndedGrace after a
// stated end, or HoldFor after the listing was last newly seen.
type Held struct {
	SourceID, SourceKey string
	// StartPriceCents is the first price nagus recorded, not necessarily the
	// price the listing opened at. Set once and never updated.
	StartPriceCents int64
	Currency        string
	Condition       string
	FirstSeen       time.Time
	LastSeen        time.Time
	EndsAt          time.Time // zero: the source stated no end
	// ProductID is the last product quark resolved the listing to; empty if it
	// never did. A listing that later loses its match keeps it: without it the
	// sale could not be attributed, and the text to match again is gone.
	ProductID string
	// Keys are the listing's potential match keys (part-number codes and
	// capacity), so it can be matched after its title is purged. Replaced
	// only by keys that are vetted or replace unvetted ones (MatchKeys.Replaces).
	Keys   MatchKeys
	HeldAt time.Time // when the hold was made or last renewed
}

// HeldEndedGrace is how long a listing is held after its stated end: long
// enough to check its final state, then it is forgotten.
const HeldEndedGrace = 24 * time.Hour

// MaxHold is the longest HoldFor. Opening a store forgets rows held longer, so
// those of a source that no longer runs go too.
const MaxHold = 90 * 24 * time.Hour

// HeldStore reads held listings. Every adapter of Store implements it.
type HeldStore interface {
	// HeldListings returns a source's held listings ("" = every source), by
	// source id and key.
	HeldListings(ctx context.Context, sourceID string) ([]Held, error)
}

// HeldEndCutoff is the stated end before which a listing is no longer held.
func (r Retention) HeldEndCutoff(now time.Time) time.Time { return now.Add(-HeldEndedGrace) }

// Holds reports whether this policy holds listings.
func (r Retention) Holds() bool { return r.Policy == Purge && r.HoldFor > 0 }
