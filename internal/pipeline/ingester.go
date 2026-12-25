package pipeline

import (
	"context"
	"errors"
	"maps"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/leftathome/nagus/internal/listing"
	"github.com/leftathome/nagus/internal/offer"
	"github.com/leftathome/nagus/internal/sanitize"
	"github.com/leftathome/nagus/internal/sourceterms"
	"github.com/leftathome/nagus/internal/store"
)

// Ingester runs the front half of the spine for ONE source:
//
//	Connector -> Sanitizer -> Extractor -> Store  (+ freshness purge)
//
// One Ingester == one source. Multiple Ingesters share a Store; each purges only
// its own source's stale content (scoped by Connector.SourceID()). This is the
// unit cmd/nagus runs one-per-source on its own interval.
type Ingester struct {
	Connector listing.Connector
	Sanitizer listing.Sanitizer
	Extractor listing.Extractor
	Store     store.Store

	// Offers, when non-nil, additionally records every fetched listing in the
	// OFFER layer, BEFORE sanitize/extract and independent of whether this
	// category can evaluate it. That is the point of the layer: offers
	// accumulate cheaply so a category activated later is not cold-started, and
	// price history survives even for goods nothing currently scores.
	//
	// Writing offers is deliberately best-effort: an offer-store failure is
	// logged and recorded as a skip but does NOT stop the item path, because the
	// item path is what feeds the live surface. The offer layer is additive.
	Offers offer.Store
	// OfferRetention is this SOURCE's retention policy, applied after ingest.
	// Retention is a property of the source's terms, not of the category doing
	// the evaluating. The zero value disables offer housekeeping.
	OfferRetention offer.Retention
	// OfferExpireAfter, when > 0, marks this source's offers EXPIRED once they
	// have not been seen for that long. Expiry is not deletion: an expired offer
	// is retained as evidence (what a vendor charged, and when) but stops being
	// purchasable. Deletion is OfferRetention's job alone.
	OfferExpireAfter time.Duration
	// MailStateWindow, when > 0 and the offer store keeps mail-reader state
	// (offer.MailState, nagus-p7x), purges this source's processed-message
	// records, and the shared readings and daily usage, older than the
	// window in the same retention pass.
	MailStateWindow time.Duration

	// TextHints sends a listing's TITLE to quark as hint text when the source
	// states no product identifiers (quark QUARK-02: eBay titles carry part
	// numbers in the title only). The title is attached ONLY after the listing
	// passed the sanitize gate -- offers are otherwise recorded before it, and
	// quark consumes sanitized text (spec D7) -- and only when every structured
	// hint field is empty. Needs an evaluating ingester (a Sanitizer).
	TextHints bool

	// NameHintProducer, when set, makes this source send quark a NAME hint:
	// the listing's producer (the raw aspect with this key) as the hint brand
	// and its title as the hint text, REPLACING any structured hint fields.
	// It is how wine is identified since the LWIN resolver moved to quark
	// (quark QUARK-04): quark matches producer + title against the LWIN
	// catalog's names and returns a product id only for an auto-band match.
	// Structured fields are dropped rather than sent alongside because they
	// would take quark's key path instead (a wine GTIN would mint a product
	// beside the catalog's). As with TextHints, the title is attached only
	// after the listing passed the sanitize gate; a listing the gate drops
	// keeps its structured hint. Needs an evaluating ingester (a Sanitizer).
	NameHintProducer string

	// URLPolicy, when set, vets every listing's link BEFORE it is stored as
	// an offer or crosses the gate (nagus-7i2): a link that is not plain https
	// on one of the source's hosts is dropped (the listing is kept, without a
	// link) and counted in IngestResult.URLsDropped and URLDrops. nil keeps
	// links unchecked (tests and library use; cmd/nagus always sets one).
	URLPolicy *sanitize.URLPolicy

	// StaleAfter, when > 0, enables a post-ingest freshness purge of this
	// source's items older than the window (eBay License 8.1(b)). 0 disables it.
	StaleAfter time.Duration
	// Now returns the current time for the purge cutoff; nil defaults to time.Now.
	Now func() time.Time
	// Logf is an optional log sink; nil disables logging.
	Logf func(format string, args ...any)
	// AfterIngest, when set, is called with the result of every Ingest whose
	// Fetch succeeded, after offer housekeeping. The deal-submission ledger
	// uses it to settle each submitted line from the pass's skips.
	AfterIngest func(ctx context.Context, res IngestResult)

	// dropped is the previous pass's CONTENT drop verdict ("stage: reason")
	// per source key, so a listing dropped for the same reason on every pass
	// is logged once rather than once per pass (nagus-c6l: 21,752 identical
	// lines in a week). It is rebuilt each pass from that pass's drops, so it
	// holds only listings the source still shows and still drops; a listing
	// that recovers or disappears is logged again if it is dropped later.
	// After an incomplete fetch, listings the walk did not reach keep their
	// entry. Skips are still counted every pass -- only the log line is
	// deduplicated, and only for content verdicts (see contentVerdict). A gate
	// outage records nothing, so the first good pass after one logs each
	// content drop once more: a single burst, by design.
	droppedMu sync.Mutex
	dropped   map[string]string

	// urlDrops counts links URLPolicy dropped, by reason, over the process
	// lifetime (nagus_url_dropped_total).
	urlDropsMu sync.Mutex
	urlDrops   map[string]*atomic.Int64
}

// GatesText reports whether this source's listings cross its Sanitizer before
// any item is stored from them: an evaluating ingester (an Extractor and a
// Store) with a Sanitizer. An OFFER-ONLY source (nagus-7yq) does not: its
// seller text is never vetted, so nothing it says may reach an agent.
func (i *Ingester) GatesText() bool {
	return i.Extractor != nil && i.Store != nil && i.Sanitizer != nil
}

// VetsText reports whether this source's text is VETTED before an item is
// stored: GatesText with a real gate, not the in-process Passthrough (which
// scans nothing; it is what runs when no glovebox is configured, nagus-rgf).
func (i *Ingester) VetsText() bool {
	return i.GatesText() && !isPassthrough(i.Sanitizer)
}

// URLDrops returns the links URLPolicy dropped so far, by reason.
func (i *Ingester) URLDrops() map[string]int64 {
	i.urlDropsMu.Lock()
	defer i.urlDropsMu.Unlock()
	out := make(map[string]int64, len(i.urlDrops))
	for k, v := range i.urlDrops {
		out[k] = v.Load()
	}
	return out
}

func (i *Ingester) countURLDrop(reason string) {
	i.urlDropsMu.Lock()
	if i.urlDrops == nil {
		i.urlDrops = map[string]*atomic.Int64{}
	}
	c, ok := i.urlDrops[reason]
	if !ok {
		c = &atomic.Int64{}
		i.urlDrops[reason] = c
	}
	i.urlDropsMu.Unlock()
	c.Add(1)
}

// vetURL applies URLPolicy to one listing in place, counting a drop.
func (i *Ingester) vetURL(r *listing.Raw, res *IngestResult, why map[string]int) {
	if i.URLPolicy == nil {
		return
	}
	u, reason := i.URLPolicy.Check(r.SourceURL)
	if reason == "" {
		return
	}
	r.SourceURL = u
	res.URLsDropped++
	why[reason]++
	i.countURLDrop(reason)
}

// logURLDrops writes one line per pass that dropped links: the reasons and
// counts, never the links (untrusted text).
func (i *Ingester) logURLDrops(n int, why map[string]int) {
	if n == 0 {
		return
	}
	reasons := make([]string, 0, len(why))
	for k := range why {
		reasons = append(reasons, k)
	}
	sort.Strings(reasons)
	parts := make([]string, 0, len(reasons))
	for _, k := range reasons {
		parts = append(parts, k+"="+strconv.Itoa(why[k]))
	}
	i.logf("ingest: %s dropped %d listing link(s) that failed the URL policy (%s); the listings are kept without a link", i.Connector.SourceID(), n, strings.Join(parts, " "))
}

// contentVerdict reports whether a drop is a verdict on the listing itself,
// which repeats identically while the listing is unchanged, rather than an
// infrastructure failure. Every extract error is a content verdict; at the
// sanitize stage only a glovebox quarantine is. A fail-closed gate failure
// (glovebox unreachable, a rejected or missing token, an HTTP error, a
// misconfigured gate) is logged on EVERY pass: an outage must stay loud for as long as it lasts.
func contentVerdict(stage string, err error) bool {
	return stage == "extract" || errors.Is(err, sanitize.ErrQuarantined)
}

// logDrop logs a sanitize/extract drop unless it is a content verdict the
// previous pass already logged for the same listing, and records content
// verdicts in next.
func (i *Ingester) logDrop(prev, next map[string]string, stage, key string, err error) {
	if contentVerdict(stage, err) {
		verdict := stage + ": " + err.Error()
		next[key] = verdict
		if prev[key] == verdict {
			return
		}
	}
	i.logf("ingest: %s dropped %s: %v", stage, key, err)
}

func (i *Ingester) now() time.Time {
	if i.Now != nil {
		return i.Now()
	}
	return time.Now()
}

func (i *Ingester) logf(format string, args ...any) {
	if i.Logf != nil {
		i.Logf(format, args...)
	}
}

// SourceID is the identity of the source this Ingester pulls (its connector's).
func (i *Ingester) SourceID() string { return i.Connector.SourceID() }

// Ingest fetches, sanitizes, extracts, and stores one batch, then purges this
// source's stale items. A per-listing failure is recorded as a Skip and does not
// abort the batch; only a connector Fetch error aborts (a purge source still
// purges by age then).
func (i *Ingester) Ingest(ctx context.Context) (IngestResult, error) {
	i.logTransientHistory(ctx)
	raws, err := i.Connector.Fetch(ctx)
	if err != nil {
		// An outage does not extend a purge source's window: what it may no
		// longer keep still goes at its age limit (nagus-z6y).
		// (Not at shutdown: a cancelled context would only log failed deletes.)
		if i.OfferRetention.Policy == offer.Purge && ctx.Err() == nil {
			var res IngestResult
			i.purgeStaleItems(ctx, &res)
			i.applyOfferRetention(ctx, &res)
		}
		return IngestResult{}, err
	}
	res := IngestResult{Fetched: len(raws)}
	now := i.now()
	// OFFER-ONLY source (gate-at-eval, nagus-7yq). A source with no evaluation
	// machinery attached feeds the offer store and stops there: no glovebox
	// crossing, no extraction, no typed item. That is the point -- a category
	// nothing is currently asking about should cost ZERO evaluation while its
	// offers still accumulate, so activating it later does not start cold.
	//
	// It is expressed as "no Extractor" rather than a flag because that IS the
	// condition: without an extractor there is nothing to evaluate INTO.
	evaluates := i.Extractor != nil && i.Store != nil
	i.droppedMu.Lock()
	prevDropped := i.dropped
	i.droppedMu.Unlock()
	nextDropped := map[string]string{}
	seen := make(map[string]bool, len(raws))
	urlWhy := map[string]int{}
	defer func() { i.logURLDrops(res.URLsDropped, urlWhy) }()
	defer func() {
		// A truncated walk did not reach every listing: keep what the last
		// pass knew about the ones it missed, or they are logged again as
		// new on the next complete pass.
		if rc, ok := i.Connector.(interface{ FetchComplete() bool }); ok && !rc.FetchComplete() {
			for k, v := range prevDropped {
				if !seen[k] {
					nextDropped[k] = v
				}
			}
		}
		i.droppedMu.Lock()
		i.dropped = nextDropped
		i.droppedMu.Unlock()
	}()
	for _, r := range raws {
		seen[r.SourceKey] = true
		// The link is vetted before anything stores or gates the listing, so
		// a rejected link reaches neither the offer nor the item.
		i.vetURL(&r, &res, urlWhy)
		// The gate runs FIRST for every evaluating source: NO product hint --
		// structured (brand/mpn/gtin/model), name or text -- reaches quark
		// unless glovebox passed the listing (nagus-voe; rule: glovebox vets
		// all seller text before anything downstream, quark or an agent, can
		// act on it). The verdict is reused below: one gate call per listing
		// either way.
		var san listing.Sanitized
		var sanErr error
		gated := false
		if evaluates && i.Sanitizer != nil {
			san, sanErr = i.Sanitizer.Sanitize(ctx, r)
			gated = true
		}
		// Offer next, and unconditionally: the whole point is to accumulate
		// what a source is selling even when no category extracts it. A listing
		// that fails extraction below is still a real offer that existed.
		if i.Offers != nil {
			o := offerFromRaw(r, now)
			keep := true
			switch {
			case gated && sanErr == nil && i.NameHintProducer != "":
				// What the gate passed, not the raw listing: the hint is
				// built from the sanitized title and producer.
				o.ProductHint = offer.ProductHint{
					Brand: strings.TrimSpace(san.Aspects[i.NameHintProducer]),
					Text:  san.Title,
				}
			case gated && i.NameHintProducer != "":
				// The gate did not pass this listing -- refused, or glovebox
				// unreachable. The two are treated ALIKE on purpose: a
				// refusal keeps the old hint and product id just as an outage
				// does. A listing that changed into something glovebox refuses
				// keeps its last identity rather than losing it, and its item
				// is dropped at the gate below either way, so nothing refused
				// is surfaced. The listing's name hint is unknown for this
				// pass, so the offer keeps the hint (and with it the
				// resolution) it already has: replacing it would change the
				// fingerprint and throw away a resolved wine's product id
				// every time glovebox has an outage.
				o.ProductHint, keep = i.previousHint(ctx, o.ID, contentVerdict("sanitize", sanErr))
			case gated && sanErr != nil:
				// The gate did not pass this listing: its structured hint is
				// withheld from quark, exactly as a name hint is (the stored
				// hint, if any, is kept -- an outage must not unresolve it).
				o.ProductHint, keep = i.previousHint(ctx, o.ID, contentVerdict("sanitize", sanErr))
			case !gated:
				// No gate ran: an OFFER-ONLY source (nagus-7yq) or an
				// ingester without a Sanitizer. Its seller text never crossed
				// glovebox, so it carries no hint to quark at all.
				o.ProductHint = offer.ProductHint{}
			case gated && sanErr == nil && i.TextHints && o.ProductHint.Empty():
				o.ProductHint.Text = r.Title
			}
			// Only text glovebox just passed is vetted; a kept hint carries
			// its own flag (previousHint), and only a vetted hint is ever sent
			// to quark (offer.PendingResolution). The in-process Passthrough
			// (no glovebox configured) scans nothing, so it vets nothing.
			if gated && sanErr == nil {
				o.ProductHint.Vetted = !o.ProductHint.Empty() && !isPassthrough(i.Sanitizer)
			}
			if !keep {
				res.Skips = append(res.Skips, Skip{SourceKey: r.SourceKey, Stage: "offer", Reason: "could not read the stored hint to preserve it"})
			} else if err := i.Offers.Put(ctx, o); err != nil {
				res.Skips = append(res.Skips, Skip{SourceKey: r.SourceKey, Stage: "offer", Reason: err.Error(), Err: err})
				i.logf("ingest: offer store dropped %s: %v", r.SourceKey, err)
			} else {
				res.OffersRecorded++
			}
		}
		if !evaluates {
			// Offers were recorded above; there is deliberately nothing else to do.
			continue
		}
		if !gated {
			san, sanErr = i.Sanitizer.Sanitize(ctx, r)
		}
		if sanErr != nil {
			res.Skips = append(res.Skips, Skip{SourceKey: r.SourceKey, Stage: "sanitize", Reason: sanErr.Error(), Err: sanErr})
			i.logDrop(prevDropped, nextDropped, "sanitize", r.SourceKey, sanErr)
			continue
		}
		it, err := i.Extractor.Extract(ctx, san)
		if err != nil {
			res.Skips = append(res.Skips, Skip{SourceKey: r.SourceKey, Stage: "extract", Reason: err.Error(), Err: err})
			i.logDrop(prevDropped, nextDropped, "extract", r.SourceKey, err)
			if errors.Is(err, listing.ErrNotInCategory) && i.Store != nil {
				// An item stored before the category rule existed must not
				// outlive it: Shopify sources have no freshness purge.
				// This includes the wine extractor's culinary rejections
				// (wine.ErrCulinary): a future grocery category must route
				// those listings to itself BEFORE this purge drops them.
				if derr := i.Store.Delete(ctx, offer.DeterministicID(r.SourceID, r.SourceKey)); derr != nil {
					i.logf("ingest: removing out-of-category item %s: %v", r.SourceKey, derr)
				}
			}
			continue
		}
		if err := i.Store.Put(ctx, it); err != nil {
			res.Skips = append(res.Skips, Skip{SourceKey: r.SourceKey, Stage: "store", Reason: err.Error(), Err: err})
			i.logf("ingest: store dropped %s: %v", r.SourceKey, err)
			continue
		}
		res.Stored++
	}
	i.purgeStaleItems(ctx, &res)
	i.keepOffers(ctx, &res)
	if i.AfterIngest != nil {
		i.AfterIngest(ctx, res)
	}
	return res, nil
}

// logTransientHistory says how much stored price history a transient source
// (sourceterms) still has, before this pass drops it: Put clears each offer it
// sees again and retention deletes the rest (nagus-03bk). Nothing is logged
// once it is gone, so the line marks the one-time cleanup after deploy.
func (i *Ingester) logTransientHistory(ctx context.Context) {
	if i.Offers == nil || !sourceterms.Transient(i.Connector.SourceID(), "") {
		return
	}
	src := i.Connector.SourceID()
	stored, err := i.Offers.Query(ctx, offer.Query{SourceID: src, IncludeExpired: true})
	if err != nil {
		i.logf("ingest: %s transient cleanup: count failed: %v", src, err)
		return
	}
	ids := make([]string, 0, len(stored))
	rows := 0
	for _, o := range stored {
		ids = append(ids, o.ID)
		if !o.FirstSeen.IsZero() || o.MinPriceSeen > 0 {
			rows++
		}
	}
	hist, err := i.Offers.PriceHistory(ctx, ids, time.Time{}, 0)
	if err != nil {
		i.logf("ingest: %s transient cleanup: count failed: %v", src, err)
		return
	}
	points := 0
	for _, h := range hist {
		points += len(h)
	}
	if rows > 0 || points > 0 {
		i.logf("ingest: %s is transient-only: %d stored offers, %d with price-history fields and %d price points to drop", src, len(stored), rows, points)
	}
}

// keepOffers runs offer housekeeping: expire what the source stopped showing,
// then apply the source's retention policy. These are separate on purpose --
// expiry retains evidence, retention is the only thing that deletes.
func (i *Ingester) keepOffers(ctx context.Context, res *IngestResult) {
	if i.Offers == nil || i.Connector == nil {
		return
	}
	// Deferred so no early return below can skip it (nagus-z6y).
	defer i.applyOfferRetention(ctx, res)
	src := i.Connector.SourceID()
	now := i.now()

	// EXPIRY REQUIRES COMPLETE COVERAGE. Marking an offer expired asserts "the
	// source no longer lists this", and that conclusion is only sound if we
	// actually saw the whole catalogue. After a truncated or rate-limited walk
	// the unseen tail is indistinguishable from a withdrawn listing, so expiring
	// on a partial fetch would quietly mark live, purchasable offers as gone --
	// exactly the wrong direction, since a purchasable offer wrongly expired
	// disappears from every recommendation.
	//
	// A connector that cannot report completeness is treated as complete, which
	// preserves existing behaviour for sources that fetch in one shot.
	if rc, ok := i.Connector.(interface{ FetchComplete() bool }); ok && !rc.FetchComplete() {
		i.logf("ingest: %s fetch was incomplete; skipping offer expiry (cannot tell a withdrawn listing from one we did not reach)", src)
		return
	}

	if i.OfferExpireAfter > 0 {
		n, err := i.Offers.MarkExpired(ctx, src, now.Add(-i.OfferExpireAfter), now)
		if err != nil {
			i.logf("ingest: expire offers %s failed: %v", src, err)
		} else {
			res.OffersExpired = n
		}
	}
	// Mail state deliberately still waits for a complete fetch: its purge also
	// covers readings and daily usage shared across sources.
	if ms, ok := i.Offers.(offer.MailState); ok && i.MailStateWindow > 0 {
		if err := ms.PurgeMailState(ctx, src, now.Add(-i.MailStateWindow)); err != nil {
			i.logf("ingest: purge mail state %s failed: %v", src, err)
		}
	}
}

// applyOfferRetention applies the source's retention policy. It is about AGE,
// not absence, so unlike expiry it does not need a complete fetch.
func (i *Ingester) applyOfferRetention(ctx context.Context, res *IngestResult) {
	if i.Offers == nil || i.Connector == nil {
		return
	}
	src, now := i.Connector.SourceID(), i.now()
	if i.OfferRetention.Policy != "" {
		n, err := i.Offers.ApplyRetention(ctx, src, i.OfferRetention, now)
		if err != nil {
			// Includes the deliberate refusal of an unimplemented policy: a
			// misconfigured retention must be loud, never silently downgraded.
			i.logf("ingest: offer retention %s failed: %v", src, err)
		} else {
			res.OffersPurged = n
			if n > 0 {
				i.logf("ingest: purged %d %s offers past their retention window", n, src)
			}
		}
	}
}

// purgeStaleItems deletes this source's items older than StaleAfter.
func (i *Ingester) purgeStaleItems(ctx context.Context, res *IngestResult) {
	if i.StaleAfter > 0 && i.Connector != nil && i.Store != nil {
		cutoff := i.now().Add(-i.StaleAfter)
		purged, derr := i.Store.DeleteStale(ctx, i.Connector.SourceID(), cutoff)
		if derr != nil {
			i.logf("ingest: purge stale %s failed: %v", i.Connector.SourceID(), derr)
		} else {
			res.Purged = purged
			if purged > 0 {
				i.logf("ingest: purged %d stale %s items older than %s", purged, i.Connector.SourceID(), i.StaleAfter)
			}
		}
	}
}

// storedAspects is aspects without the raw seller values (every seller_* key) a
// connector hands the extractor, which turns them into coarse tiers on the
// item. They are never persisted (SECURITY.md): a fine-grained tuple of them is
// a quasi-identifier. By prefix, so a new one is dropped too. It copies: the
// extractor still reads the listing's own map.
func storedAspects(aspects map[string]string) map[string]string {
	out := maps.Clone(aspects)
	maps.DeleteFunc(out, func(k, _ string) bool { return strings.HasPrefix(k, "seller_") })
	return out
}

// offerFromRaw maps a fetched listing into the offer layer. Title/Body cross
// unchanged and UNINTERPRETED -- offers hold untrusted bytes at rest.
func offerFromRaw(r listing.Raw, now time.Time) offer.Offer {
	hint := offer.ProductHint{
		Brand: r.Aspects["brand"],
		MPN:   r.Aspects["mpn"],
		GTIN:  r.Aspects["gtin"],
		Model: r.Aspects["model"],
	}
	seen := r.SeenAt
	if seen.IsZero() {
		seen = now
	}
	return offer.Offer{
		ID:          offer.DeterministicID(r.SourceID, r.SourceKey),
		SourceID:    r.SourceID,
		SourceKey:   r.SourceKey,
		SourceURL:   r.SourceURL,
		Title:       r.Title,
		Body:        r.Body,
		PriceCents:  r.PriceCents,
		Currency:    r.Currency,
		Condition:   r.ConditionRaw,
		Seller:      r.Aspects["seller"],
		Aspects:     storedAspects(r.Aspects),
		ProductHint: hint,
		LastSeen:    seen,
		EndsAt:      r.EndsAt,
		Status:      offer.StatusActive,
	}
}

// isPassthrough reports the in-process Passthrough boundary, which copies a
// listing without scanning it.
func isPassthrough(s listing.Sanitizer) bool {
	switch s.(type) {
	case sanitize.Passthrough, *sanitize.Passthrough:
		return true
	}
	return false
}

// previousHint is the hint the stored offer carries, or the empty hint for an
// offer not stored yet. ok is false when the store could not be read: the
// caller then skips the offer for this pass rather than guess.
//
// refused is a CONTENT verdict (glovebox quarantined the listing): an
// unvetted stored hint -- one recorded before nagus-voe -- is then dropped.
// After an outage (unreachable, token, misconfiguration) the stored hint is
// kept with its flag: an unvetted one stays unvetted and is still never sent
// to quark, but the offer's resolution survives the outage.
func (i *Ingester) previousHint(ctx context.Context, id string, refused bool) (offer.ProductHint, bool) {
	prev, found, err := i.Offers.Get(ctx, id)
	if err != nil {
		i.logf("ingest: reading offer %s to preserve its hint: %v", id, err)
		return offer.ProductHint{}, false
	}
	if !found || (refused && !prev.ProductHint.Vetted) {
		// Nothing to keep, or a hint glovebox never passed for a listing it
		// has now refused. (Clearing it resets the offer's resolution.)
		return offer.ProductHint{}, true
	}
	return prev.ProductHint, true
}
