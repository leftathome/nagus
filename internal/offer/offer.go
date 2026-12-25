// Package offer is the offer layer that sits IN FRONT of the typed item store.
//
// An offer is a specific listing at a specific source selling some good. Many
// offers refer to one product (N:1) -- eBay, serverpartdeals and waterpanther
// each have their own offer for the same drive. Product identity belongs to the
// manufacturer, not the seller, so it is NOT resolved here: quark resolves it
// asynchronously and the answer lands in Offer.Resolution (package enrich).
//
// # Why this layer exists
//
// Today a listing is extracted into a typed, category-specific item at ingest
// and only that is stored, so a source producing goods we do not currently
// evaluate is simply dropped -- and starting to evaluate them later means a cold
// start with no history. Offers accumulate cheaply regardless of whether any
// category currently evaluates them.
//
// # Offers at rest are UNTRUSTED
//
// Title and Body hold source free text. This package stores and returns those
// bytes; it never interprets them, and nothing downstream may treat them as
// instructions. The glovebox crossing and category extraction fire at the point
// of USE, not here (gate-at-evaluation).
//
// # Expiry is not deletion, and expired is not purchasable
//
// These are deliberately separate axes, because conflating them loses real
// signal or produces dangerous recommendations:
//
//   - LIFECYCLE: an offer that stops appearing at its source becomes Expired. It
//     is still valuable evidence -- "vendor X offered this product at a good
//     price last week as a daily deal" says something about vendor X's future
//     pricing, and about what this product's price floor really is. So expiry
//     RETAINS the row.
//   - RETENTION: whether an offer's row may be kept at all, and for how long, is
//     a per-source policy (see Retention) driven by that source's terms. It is
//     the only thing that deletes.
//
// The safety-critical consequence: **an expired offer must never reach a
// purchase recommendation.** It can be evaluated for deal quality and it can
// inform a judgement about a vendor, but it cannot be something we point a human
// at to buy -- the listing is gone. That is enforced structurally rather than by
// convention: Query returns only purchasable offers unless IncludeExpired is set,
// so surfacing history is always a deliberate act.
package offer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/leftathome/nagus/internal/sourceterms"
)

// Status is where an offer sits in its lifecycle.
type Status string

const (
	// StatusActive means the offer was present at its source as of the last
	// poll: it is purchasable.
	StatusActive Status = "active"
	// StatusExpired means the offer no longer appears at its source. It is
	// retained as historical signal and MUST NOT be recommended for purchase.
	StatusExpired Status = "expired"
)

// Purchasable reports whether this offer may be put in front of a human as
// something to buy. Only active offers qualify: an expired offer's listing is
// gone, so recommending it wastes the reader's time at best and misleads at
// worst. Historical analysis should read Status directly rather than call this.
func (o Offer) Purchasable() bool { return o.Status == StatusActive }

// Outcome records how an offer ENDED, which is a different question from
// whether it is currently purchasable.
//
// This distinction carries real evidential weight. Anyone can list anything at
// any price, so the mere existence of an offer at price X is weak evidence that
// X is a real market price -- especially on an open marketplace. An offer that
// was made AND FULFILLED is much stronger evidence. Downstream weighting is not
// this package's job, but the model must carry the distinction or downstream
// cannot weigh it, and "we saw a listing" would silently masquerade as "we saw a
// sale".
type Outcome string

const (
	// OutcomeUnknown is the default: we never observed how the offer ended.
	// Treat it as WEAK evidence of price -- it may simply never have sold.
	OutcomeUnknown Outcome = ""
	// OutcomeSold means the offer was observed fulfilled. Strong evidence.
	OutcomeSold Outcome = "sold"
	// OutcomeUnsold means the offer was observed ending without a sale, which is
	// itself informative: the asking price did not clear.
	OutcomeUnsold Outcome = "unsold"
)

// ProductHint carries the raw product identifiers a source exposes, verbatim.
// These are UNTRUSTED source strings; they are matching material, not truth.
// quark will own authoritative product identity later.
type ProductHint struct {
	Brand string
	MPN   string
	GTIN  string
	Model string
	// Text is the listing title, set ONLY for a source that opted in
	// (quarkTextHints), ONLY when every field above is empty, and ONLY after
	// the listing passed the glovebox gate. quark looks it up against keys it
	// already holds (QUARK-02); it never mints from text.
	Text string
	// Vetted reports that the fields above come from a listing glovebox
	// PASSED (nagus-voe). Only a vetted hint is sent to quark: hints stored
	// before v0.17.2 are unvetted until their listing next passes the gate.
	// Not part of the fingerprint or of Empty: vetting the same strings
	// keeps their resolution.
	Vetted bool
}

// Fingerprint identifies the exact hint an offer carried when it was resolved.
//
// It is the RAW values, deliberately not normalized: any change to what the
// source says about the product -- including a change normalization would
// erase -- is a reason to ask quark again, because quark's gates, not nagus,
// decide what counts as the same identifier. The separator cannot occur in a
// single field's meaning, and the empty hint has a stable fingerprint of its
// own ("|||"), because "the source says nothing" is also a hint.
//
// Text is appended only when present, so every hint without text keeps the
// fingerprint it always had -- adding the field re-resolves nothing.
func (h ProductHint) Fingerprint() string {
	fp := h.Brand + "|" + h.MPN + "|" + h.GTIN + "|" + h.Model
	if h.Text != "" {
		fp += "|" + h.Text
	}
	return fp
}

// Empty reports whether the hint states nothing at all.
func (h ProductHint) Empty() bool {
	return h.Brand == "" && h.MPN == "" && h.GTIN == "" && h.Model == "" && h.Text == ""
}

// ResolutionState is where an offer stands with quark, the service that owns
// product identity (spec: quark design section 5, "Coupling (D4)").
type ResolutionState string

const (
	// ResolutionUnattempted: quark has not been asked about this offer's
	// current hint. Distinct from Refused on purpose -- "not yet asked" and
	// "quark declined" are different facts, and only the second is worth
	// re-offering when quark's catalog generation advances.
	ResolutionUnattempted ResolutionState = "unattempted"
	// ResolutionResolved: quark returned a product id (route exact or minted).
	ResolutionResolved ResolutionState = "resolved"
	// ResolutionRefused: quark could not identify the product from this hint.
	ResolutionRefused ResolutionState = "refused"
	// ResolutionQuarantined: quark flagged the hint as bad-faith. Not retried
	// by generation advance; that is a review-queue decision on quark's side.
	ResolutionQuarantined ResolutionState = "quarantined"
	// ResolutionUnidentifiable: the offer's hint is entirely EMPTY, so there is
	// nothing for quark to identify and nagus never asks. Recorded locally
	// rather than sent, for two reasons: a guaranteed refusal is wasted work on
	// every generation advance, and -- because nagus relays every store as ONE
	// authenticated principal -- counting hint-less stores as refusals would
	// pin quark's refused-ratio alert above its threshold forever. The state is
	// never pending, and resets to Unattempted as soon as the source starts
	// stating a hint (Put resets resolution on any hint change).
	ResolutionUnidentifiable ResolutionState = "unidentifiable"
)

// Resolution is quark's answer for an offer's current hint.
type Resolution struct {
	State ResolutionState
	// ProductID is quark's product id; set only when State is Resolved.
	ProductID string
	// Generation is the catalog generation quark resolved under. A refusal
	// under generation N is worth re-offering once quark reports N+1.
	Generation int64
	// VintageMode is quark's catalog statement, for a resolved WINE product,
	// of whether its vintage is part of what the wine is: "vintage",
	// "non_vintage" or "unknown" ("" when quark said nothing, as for every
	// non-wine product). See ComparisonKey. Reset with the rest of the
	// resolution when the hint changes.
	VintageMode string
	// At is when the answer was recorded.
	At time.Time
}

// Offer is one listing at one source.
type Offer struct {
	// ID is deterministic from SourceID+SourceKey so re-ingesting the same
	// listing updates its lifecycle rather than creating a duplicate.
	ID string
	// SourceID is the connector identity, e.g. "shopify:serverpartdeals".
	SourceID string
	// SourceKey is the source-native id.
	SourceKey string
	// SourceURL is the canonical link back to the listing.
	SourceURL string

	// Title and Body are UNTRUSTED source free text stored verbatim.
	Title string
	Body  string

	// Trusted scalars, derived by the connector. As STORED, PriceCents is the
	// last KNOWN price: a poll that reports 0 (unknown) does not erase it
	// (see Store.Put). 0 means no poll has ever stated a price.
	PriceCents int64
	Currency   string
	Condition  string
	// Seller identifies the vendor where the source exposes one. This is what
	// makes "vendor X tends to discount product A" answerable later, so it is
	// retained on expired offers too.
	Seller string

	// Aspects are source structured attributes: keys trusted, VALUES UNTRUSTED.
	Aspects map[string]string

	// ProductHint is what the source says the product is. nagus does not group
	// on it; quark resolves it to Resolution.ProductID, which is the grouping
	// key. (ComputeProvisionalKey, the local stand-in, was deleted once quark
	// ids were verified populating in production -- spec D4 rejects a
	// permanent local fallback.)
	ProductHint ProductHint

	// Resolution is quark's answer for ProductHint. It is READ-ONLY to Put:
	// adapters ignore any value supplied there, preserve the stored one while
	// the hint is unchanged, and reset it to Unattempted when the hint changes.
	// Only RecordResolution writes it.
	Resolution Resolution

	// --- lifecycle ---------------------------------------------------------
	// FirstSeen is when this offer was first observed.
	FirstSeen time.Time
	// LastSeen is the most recent observation. Expiry is derived from this.
	LastSeen time.Time
	// MinPriceSeen is the lowest price ever observed for this offer, which is
	// what makes discount detection possible after the discount has ended.
	MinPriceSeen int64
	// Status is the lifecycle state. See Purchasable.
	Status Status
	// Outcome records how the offer ended, when observed. See Outcome: an
	// unfulfilled listing is much weaker price evidence than a completed sale.
	Outcome Outcome
	// ExpiredAt is when the offer was marked expired; zero while active.
	ExpiredAt time.Time
	// PriceChangedAt is when PriceCents last changed to a different non-zero
	// value; FirstSeen until it does. DERIVED by Put (see Store.Put): adapters
	// ignore any value supplied there.
	PriceChangedAt time.Time
	// PreviousPriceCents is the price before the change at PriceChangedAt; 0
	// when the price never changed or the earlier price was unknown. Derived
	// by Put alongside PriceChangedAt. It is what tells a price DROP from a
	// rise without keeping a price series.
	PreviousPriceCents int64
	// EndsAt is when the SOURCE states the listing ends (an eBay auction's end
	// time; a deal submission's email window). Zero when the source states
	// none, which is the usual case. Put overwrites it with what the source
	// states now, so a listing that stops stating an end loses it.
	EndsAt time.Time
}

// Backfiller is implemented by persistent adapters whose tables predate the
// price_changed_at column (nagus-417). BackfillPriceChangedAt stamps every such
// row with its first_seen -- what a first insert writes -- and reports how
// many it changed; it is idempotent and safe to run while ingest writes.
//
// It is deliberately NOT part of opening the store. Reads never depend on it
// (a stored 0 reads as FirstSeen), and on a large table the one-statement
// form is slow: measured on Postgres 16, 1,000,000 offers took 39.5 s and
// doubled the heap until vacuum, longer than the pod's liveness budget. So
// cmd/nagus runs it in the background after startup, in primary-key batches
// of short transactions.
type Backfiller interface {
	BackfillPriceChangedAt(ctx context.Context, batch int) (int, error)
}

// DefaultBackfillBatch is the rows per backfill transaction.
const DefaultBackfillBatch = 5000

// Summary is the lifecycle and identity of one offer without its free text:
// what a read path needs to hide expired listings and to time a row. It is
// what Store.Summaries returns, so a surface can fetch thousands of them in
// one query without moving titles, bodies and aspects.
type Summary struct {
	ID                 string
	SourceID           string
	Status             Status
	PriceCents         int64
	MinPriceSeen       int64
	PreviousPriceCents int64
	FirstSeen          time.Time
	LastSeen           time.Time
	PriceChangedAt     time.Time
	ExpiredAt          time.Time
	EndsAt             time.Time
	Resolution         Resolution
}

// Summarize projects an offer onto its Summary.
func (o Offer) Summarize() Summary {
	pc := o.PriceChangedAt
	if pc.IsZero() {
		pc = o.FirstSeen
	}
	return Summary{
		ID: o.ID, SourceID: o.SourceID, Status: o.Status,
		PriceCents: o.PriceCents, MinPriceSeen: o.MinPriceSeen, PreviousPriceCents: o.PreviousPriceCents,
		FirstSeen: o.FirstSeen, LastSeen: o.LastSeen, PriceChangedAt: pc,
		ExpiredAt: o.ExpiredAt, EndsAt: o.EndsAt, Resolution: o.Resolution,
	}.Scrubbed()
}

// Scrubbed drops every over-time field of a transient source's summary
// (sourceterms, nagus-03bk). Put never stores them; this also hides rows stored
// before that rule until their next poll or purge. Every adapter's read of a
// Summary goes through it.
func (s Summary) Scrubbed() Summary {
	if sourceterms.Transient(s.SourceID, "") {
		s.FirstSeen, s.PriceChangedAt = time.Time{}, time.Time{}
		s.MinPriceSeen, s.PreviousPriceCents = 0, 0
	}
	return s
}

// PriceDropped reports whether the last price change was a DROP: both prices
// known and the current one lower.
func (s Summary) PriceDropped() bool {
	return s.PreviousPriceCents > 0 && s.PriceCents > 0 && s.PriceCents < s.PreviousPriceCents
}

// Errors returned by this package.
var (
	ErrNoSourceID  = errors.New("offer: SourceID is required")
	ErrNoSourceKey = errors.New("offer: SourceKey is required")
	ErrNegPrice    = errors.New("offer: PriceCents must not be negative")
)

// Validate reports whether the offer can be persisted. Price 0 is legal and
// means "unknown/unpriced", matching the item contract; negative is not.
func (o Offer) Validate() error {
	if strings.TrimSpace(o.SourceID) == "" {
		return ErrNoSourceID
	}
	if strings.TrimSpace(o.SourceKey) == "" {
		return ErrNoSourceKey
	}
	if o.PriceCents < 0 {
		return fmt.Errorf("%w: %d", ErrNegPrice, o.PriceCents)
	}
	return nil
}

// DeterministicID derives a stable offer id from source identity, so the same
// listing seen again updates in place.
func DeterministicID(sourceID, sourceKey string) string {
	sum := sha256.Sum256([]byte(sourceID + "\x00" + sourceKey))
	return hex.EncodeToString(sum[:])[:16]
}

// --- retention ----------------------------------------------------------------

// RetentionPolicy is how long a SOURCE's offers may be kept. Retention is a
// property of the source (its terms), not of the category evaluating it.
type RetentionPolicy string

const (
	// RetainFull keeps offers and their lifecycle indefinitely.
	RetainFull RetentionPolicy = "retain-full"
	// Purge hard-deletes offers past the window. The conservative fallback.
	Purge RetentionPolicy = "purge"
	// SummarizeDecay drops live listing detail at the window but keeps a coarse
	// historical data point ("this product WAS offered here for X on <date>"),
	// with resolution coarsening as it recedes.
	//
	// NOT YET IMPLEMENTED as a transformation -- see Retention.Validate. The
	// architecture carries the policy per source because whether a given source
	// MAY use it is a compliance judgement, not an architectural one.
	//
	// Two constraints the eventual summary schema must satisfy, both per-source:
	// it may need to record only that AN OFFER WAS MADE ON THE PLATFORM without
	// tying a seller to it (Retention.RetainSeller), and the summary should
	// carry Outcome, because "was listed at X" and "sold at X" are very
	// different evidence and a summary that conflates them is worse than no
	// summary.
	SummarizeDecay RetentionPolicy = "summarize-decay"
)

// Retention is one source's retention configuration.
type Retention struct {
	Policy RetentionPolicy
	// Window is how long offers are kept before Policy applies. Ignored by
	// RetainFull.
	Window time.Duration

	// RetainSeller permits keeping the Seller identity in whatever survives the
	// window. It defaults to FALSE, which is the safe reading: some sources'
	// terms allow recording that an offer was made on the platform but NOT
	// tying seller information to a particular offer.
	//
	// This is why it lives on the SOURCE's policy rather than being a global
	// choice -- it is a per-source terms question. It has no effect until
	// SummarizeDecay is implemented (Purge deletes the row entirely and
	// RetainFull is only for sources whose terms permit full retention), but it
	// is declared here so that the summary schema cannot be written without
	// confronting it.
	RetainSeller bool

	// HistoryWindow is how long a RetainFull source's PRICE HISTORY rows
	// (offer_price_history) are kept, by observed_at; 0 keeps them as long as
	// the offer. It is ignored by Purge, whose history always follows the
	// offer Window: a source whose terms bound content age bound its history
	// too (see HistoryCutoff). Negative is invalid.
	HistoryWindow time.Duration

	// HoldFor, on a Purge source, makes the purge keep a Held row per listing
	// (key, starting price, condition, dates) for up to this long. 0 holds
	// nothing. Negative is invalid.
	HoldFor time.Duration
}

// ErrUnsupportedPolicy is returned for a policy this build cannot honour.
var ErrUnsupportedPolicy = errors.New("offer: unsupported retention policy")

// Validate rejects a retention config this build cannot honour.
//
// SummarizeDecay is deliberately rejected rather than silently downgraded to
// Purge or RetainFull: either silent choice would be wrong in a way nobody
// would notice -- one destroys signal the operator asked to keep, the other
// keeps data the source's terms may forbid.
func (r Retention) Validate() error {
	if r.HistoryWindow < 0 {
		return fmt.Errorf("offer: price history window must not be negative")
	}
	if r.HoldFor < 0 || r.HoldFor > MaxHold || (r.Holds() && r.HoldFor <= r.Window) {
		return fmt.Errorf("offer: hold time %v must be 0, or longer than the purge window and at most %v", r.HoldFor, MaxHold)
	}
	switch r.Policy {
	case RetainFull:
		return nil
	case Purge:
		if r.Window <= 0 {
			return fmt.Errorf("offer: purge retention needs a positive window")
		}
		return nil
	case SummarizeDecay:
		return fmt.Errorf("%w: %q is carried in config but not yet implemented; a source may only use it once its summary schema is validated against that source's terms", ErrUnsupportedPolicy, r.Policy)
	default:
		return fmt.Errorf("%w: %q", ErrUnsupportedPolicy, r.Policy)
	}
}

// --- store --------------------------------------------------------------------

// Query selects offers.
//
// The zero value returns only PURCHASABLE offers. Including expired ones is
// opt-in precisely because the dangerous mistake -- putting a dead listing in
// front of someone as a thing to buy -- is the one a default should not make.
type Query struct {
	// SourceID limits to one source; "" = any.
	SourceID string
	// ProductID limits to offers quark resolved to this product; "" = any.
	ProductID string
	// Seller limits to one vendor; "" = any.
	Seller string
	// Since limits to offers last seen at or after this time; zero = no bound.
	Since time.Time
	// IncludeExpired additionally returns offers that are NO LONGER
	// PURCHASABLE. Set it for price history, vendor behaviour, or deal-quality
	// analysis -- never for anything that recommends a purchase.
	IncludeExpired bool
	// Limit caps rows; 0 = no limit.
	Limit int
}

// Store persists offers. Implementations MUST be safe for concurrent use.
//
// MemoryStore is the reference contract: a new adapter should pass the same
// tests, exactly as the item store's adapters do.
type Store interface {
	// Put inserts or updates an offer by ID, folding lifecycle: FirstSeen is
	// preserved from any existing row, LastSeen advances, MinPriceSeen tracks
	// the lowest price ever seen, and re-appearance revives an expired offer.
	//
	// Put also derives PriceChangedAt and PreviousPriceCents (any value the
	// caller supplies is ignored), identically in every adapter:
	//   - first insert: PriceChangedAt = FirstSeen, PreviousPriceCents = 0
	//   - incoming price 0 (unknown): PriceCents keeps the LAST KNOWN price
	//     (an unknown-price poll never erases it), both fields unchanged
	//   - incoming price equal to the stored one: both unchanged
	//   - stored price 0 (never known) and incoming non-zero: the first known
	//     price, not a change; both unchanged
	//   - both known and different: PriceChangedAt = the incoming LastSeen,
	//     never earlier than the stored value; PreviousPriceCents = the stored
	//     price
	// A stored PriceChangedAt of zero (a row older than the column, not yet
	// backfilled) reads as FirstSeen. EndsAt is taken from the caller as is.
	//
	// In the SAME transaction Put appends the offer's price history
	// (nagus-0ta): the rows HistoryRows decides -- a first sighting with a
	// known price, the first known price after unknown ones, and every change
	// under the rule above (plus, once, an anchor for the price a change
	// leaves when the offer has no history yet). Never a row per poll.
	Put(ctx context.Context, o Offer) error
	// PriceHistory returns the retained price history of each offer among
	// ids, keyed by offer id, each OLDEST FIRST: rows observed at or after
	// since (zero = all), and at most perOffer of the NEWEST such rows per
	// offer (perOffer <= 0 = no cap). Offers with no rows are absent. Batched
	// like Summaries: one query on Postgres, one per 500 ids on SQLite.
	PriceHistory(ctx context.Context, ids []string, since time.Time, perOffer int) (map[string][]PricePoint, error)
	// Get returns one offer by id.
	Get(ctx context.Context, id string) (Offer, bool, error)
	// Summaries returns the Summary of every offer among ids that exists,
	// keyed by id, EXPIRED ONES INCLUDED (the caller is deciding what to hide).
	// It is batched, never one query per id: one query on Postgres (WHERE
	// id = ANY), and one query per 500 ids on SQLite (its parameter limit),
	// so a read path can check a whole candidate set at once. Unknown ids
	// are simply absent.
	Summaries(ctx context.Context, ids []string) (map[string]Summary, error)
	// Query returns offers matching q.
	Query(ctx context.Context, q Query) ([]Offer, error)
	// MarkExpired transitions every offer of a source not seen since the cutoff
	// to StatusExpired, returning how many changed. This is HOUSEKEEPING, not
	// deletion: expired offers are retained as signal. It must run regardless of
	// whether any category currently evaluates the source.
	MarkExpired(ctx context.Context, sourceID string, notSeenSince time.Time, now time.Time) (int, error)
	// ApplyRetention enforces a source's retention policy, returning how many
	// offers it removed. This is the ONLY operation that deletes. It also
	// deletes the source's price history older than Retention.HistoryCutoff,
	// in the same transaction as the offers: every history row of a purged
	// offer is older than its last_seen and so goes with it, and no history
	// row ever outlives its offer.
	ApplyRetention(ctx context.Context, sourceID string, r Retention, now time.Time) (int, error)
	// PendingResolution returns up to limit offers that need a quark call:
	// every Unattempted offer, then Refused offers recorded under a catalog
	// generation BELOW retryBelowGeneration (retryBelowGeneration <= 0 disables
	// retries). Resolved and Quarantined offers are never returned. Expired
	// offers are included: identity matters for price history too.
	PendingResolution(ctx context.Context, limit int, retryBelowGeneration int64) ([]Offer, error)
	// RecordResolution stamps quark's answer on an offer, but ONLY if the
	// offer still carries the hint with this fingerprint. It reports whether
	// the stamp applied: false means the offer is gone or its hint changed
	// while quark was answering, so the answer is about a hint nagus no longer
	// holds and must be discarded, not written.
	RecordResolution(ctx context.Context, offerID, hintFingerprint string, r Resolution) (bool, error)
}
