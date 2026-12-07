// Package pipeline wires the generic nagus spine (design section 4):
//
//	connector -> sanitize -> extract -> normalize -> STORE
//	                                   (then, at surface time)
//	STORE -> HARD-FILTER -> ENRICH -> SCORE -> SURFACE
//
// It is category-agnostic: every stage is an interface (listing.Connector,
// listing.Sanitizer, listing.Extractor, store.Store, score.Filter) plus a
// Valuate hook that a category bundle fills with its valuation adapter. The
// front half (Ingester) and back half (Surface) are separate units that share
// a Store; the HDD slice is one fill of them, and land and other categories
// reuse the same units.
//
// Ordering invariant (a first-class design constraint, not an optimization):
// the HARD-FILTER runs BEFORE ENRICH so paid/enrichment work touches only
// survivors of the cheap deterministic gate. Surface enforces this ordering.
package pipeline

import (
	"github.com/leftathome/nagus/internal/item"
	"github.com/leftathome/nagus/internal/offer"
	"github.com/leftathome/nagus/internal/score"
)

// Skip records one listing dropped during ingest, with the stage and reason, so
// an operator can see why a listing did not become a stored item.
type Skip struct {
	SourceKey string
	Stage     string // "sanitize" | "extract" | "store" | "offer"
	Reason    string
	// Err is the error behind Reason, for callers that classify a skip with
	// errors.Is (a glovebox quarantine versus an outage, say). nil for skips
	// with no underlying error.
	Err error
}

// IngestResult summarizes one Ingest run.
type IngestResult struct {
	Fetched int
	Stored  int
	Purged  int // items removed by the post-ingest freshness purge (StaleAfter)
	Skips   []Skip

	// Offer-layer counters. These describe the additive offer store and are
	// reported separately from the item counters above so that "we stored 79
	// items" and "we recorded 79 offers" can never be confused for each other.
	OffersRecorded int // listings written to the offer store this run
	OffersExpired  int // offers marked expired (RETAINED, not deleted)
	OffersPurged   int // offers DELETED by the source's retention policy

	// URLsDropped counts listings whose link failed the source's URL policy
	// this run (nagus-7i2); they were kept without a link.
	URLsDropped int
}

// Scored is one surfaced item with its deal signal and score.
type Scored struct {
	Item   item.Item
	Signal score.DealSignal
	Score  score.Score
	// Offer is the listing's offer summary (lifecycle and quark identity),
	// read in the surface's one batched offer lookup. nil when the surface
	// has no offer layer or the item has no offer row (the release category
	// never has one) -- consumers must treat nil as "unknown", not "zero".
	Offer *offer.Summary
}

// SurfaceResult summarizes one Surface run alongside the ranked hits.
type SurfaceResult struct {
	Matched  int // surfaceable items returned by the store query (expired ones excluded)
	Filtered int // survivors of the hard-filter (== len(Items) before the caller's limit)
	Items    []Scored
	// HiddenExpired counts store matches dropped because their offer is
	// EXPIRED, or its source-stated end has passed (nagus-417): a listing
	// gone from its source is never surfaced.
	HiddenExpired int
	// CapReached reports that the store read hit the candidate cap, so the
	// ranking may not cover the whole category.
	CapReached bool
}
