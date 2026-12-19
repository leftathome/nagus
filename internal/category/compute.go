package category

import (
	"time"

	extcompute "github.com/leftathome/nagus/internal/extract/compute"
	"github.com/leftathome/nagus/internal/listing"
	"github.com/leftathome/nagus/internal/offer"
	"github.com/leftathome/nagus/internal/pipeline"
	"github.com/leftathome/nagus/internal/score"
	"github.com/leftathome/nagus/internal/store"
)

// The compute category (servers, SFF PCs, SBCs, Mac mini / Mac Studio) is
// registered but UNSCORED in slice 1 (docs/design/2026-12-15-compute-category.md):
// every listing that passes the hard filter surfaces with verdict
// unknown-no-reference and tier unranked. The reference and score are slice 2.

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

// NewComputeSurface builds the read half. There is no Valuate: slice 1 scores
// nothing.
func NewComputeSurface(deps ComputeDeps) *pipeline.Surface {
	return &pipeline.Surface{Store: deps.Store, Filter: ComputeFilter(deps.BudgetCents), Logf: deps.Logf}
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
