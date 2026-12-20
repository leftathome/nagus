package category

import (
	"context"
	"time"

	extcompute "github.com/leftathome/nagus/internal/extract/compute"
	"github.com/leftathome/nagus/internal/item"
	"github.com/leftathome/nagus/internal/listing"
	"github.com/leftathome/nagus/internal/offer"
	"github.com/leftathome/nagus/internal/pipeline"
	"github.com/leftathome/nagus/internal/score"
	"github.com/leftathome/nagus/internal/store"
	valcompute "github.com/leftathome/nagus/internal/valuation/compute"
)

// The compute category (servers, SFF PCs, SBCs, Mac mini / Mac Studio;
// docs/design/2026-12-15-compute-category.md). Listings are scored against a
// reference built from non-eBay comparables only (internal/valuation/compute).

// ComputeDeps are the injectable dependencies of the compute bundle.
type ComputeDeps struct {
	Store store.Store
	// Sanitizer is the trust boundary listings cross before extraction; nil
	// is the in-process Passthrough (see sanitizerOr).
	Sanitizer listing.Sanitizer
	// DefaultCondition is the condition of a listing that states none (a
	// manufacturer's own store sells new). Empty: no default. It must be one
	// of extract/compute.Conditions.
	DefaultCondition string
	// BudgetCents is the hard filter's price cap; 0 = none.
	BudgetCents int64

	// Score is the reference/score config (condition factors, credits, minimum
	// samples); unset parts take internal/valuation/compute.DefaultConfig.
	Score valcompute.Config
	// Tally, when set, receives the outcome counts of each whole-category
	// surface pass (nagus_compute_items).
	Tally *valcompute.Tally

	StaleAfter       time.Duration
	Offers           offer.Store
	OfferRetention   offer.Retention
	OfferExpireAfter time.Duration
	Logf             func(format string, args ...any)
}

// ComputeFilter is the compute hard filter: priced, a usable condition, and
// the optional budget. No RAM, storage or generation floor: score.Filter fails
// an item whose bounded attribute is missing, which would silently drop every
// listing whose RAM did not parse.
func ComputeFilter(budgetCents int64) score.Filter {
	return score.Filter{
		Category:          extcompute.Category,
		RequirePriced:     true,
		MaxPriceCents:     budgetCents,
		AllowedConditions: []string{"new", "open-box", "refurb", "used"},
	}
}

// NewComputeSurface builds the read half: hard filter, then the score against
// the non-eBay reference, and one outcome count per considered item.
func NewComputeSurface(deps ComputeDeps) *pipeline.Surface {
	src := &valcompute.Source{Store: deps.Store, Config: deps.Score}
	return &pipeline.Surface{
		Store:  deps.Store,
		Filter: ComputeFilter(deps.BudgetCents),
		Valuate: func(ctx context.Context, it item.Item) (score.DealSignal, error) {
			ix, err := src.Index(ctx)
			if err != nil {
				return score.DealSignal{}, err
			}
			return ix.Assess(it).Signal(), nil
		},
		AfterPass: func(q store.Query, considered []pipeline.Considered) {
			counts := map[[2]string]int{}
			for _, c := range considered {
				class := c.Item.Attributes["compute_class"]
				if class == "" {
					class = "unknown"
				}
				counts[[2]string{class, computeOutcome(c, deps.BudgetCents)}]++
			}
			if deps.Logf != nil {
				deps.Logf("compute: surface pass: %s", valcompute.Summary(counts))
			}
			// A narrowed query (text, price cap) sees part of the category;
			// only a whole-category pass is the gauge.
			if deps.Tally != nil && q.Text == "" && q.MaxPriceCents == 0 {
				deps.Tally.Set(counts)
			}
		},
		Logf: deps.Logf,
	}
}

// computeOutcome names what became of one considered item. Exactly one
// outcome per item, so the counts sum to the items considered.
func computeOutcome(c pipeline.Considered, budgetCents int64) string {
	if c.FilterReason != "" {
		// The filter's other predicates cannot fail a stored compute item:
		// price (unpriced, over budget) is checked first, condition last.
		if c.Item.PriceCents <= 0 || (budgetCents > 0 && c.Item.PriceCents > budgetCents) {
			return valcompute.OutcomeFilteredPrice
		}
		return valcompute.OutcomeFilteredCondition
	}
	if c.Signal.HasReference {
		return valcompute.OutcomeScored
	}
	if c.Signal.Reason == "" {
		return valcompute.OutcomeValuationError
	}
	return c.Signal.Reason
}

// NewComputeIngester builds the ingest half for one source connector. It
// fails on an invalid DefaultCondition, at startup rather than on a poll.
func NewComputeIngester(conn listing.Connector, deps ComputeDeps) (*pipeline.Ingester, error) {
	ext, err := extcompute.NewWithDefaultCondition(deps.DefaultCondition)
	if err != nil {
		return nil, err
	}
	return &pipeline.Ingester{
		Connector:        conn,
		Sanitizer:        sanitizerOr(deps.Sanitizer, extcompute.Category),
		Extractor:        ext,
		Store:            deps.Store,
		StaleAfter:       deps.StaleAfter,
		Offers:           deps.Offers,
		OfferRetention:   deps.OfferRetention,
		OfferExpireAfter: deps.OfferExpireAfter,
		Logf:             deps.Logf,
	}, nil
}
