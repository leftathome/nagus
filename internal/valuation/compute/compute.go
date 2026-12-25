// Package compute is the reference and score for the compute category
// (docs/design/2026-12-15-compute-category.md section 3).
//
// The reference price of a model key is the median of the per-source medians of
// the equivalent prices of the OTHER stored, comparable, NON-EBAY listings with
// that key. Identical spec+price variants of one source (colour, plug) are one
// comparable, a listing's own variants are never its reference, and a verdict
// needs comparables from at least MinReferenceSources sources (nagus-wvcd). An eBay
// listing is scored against it but never feeds it (eBay API License s.9.5,
// owner decision 2026-12-18, nagus-onw). The exclusion is structural: Build
// drops eBay and transient-source items (sourceterms.ReferenceExclusion), and
// there is no option that turns it off.
package compute

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/leftathome/nagus/internal/item"
	"github.com/leftathome/nagus/internal/score"
	"github.com/leftathome/nagus/internal/sourceterms"
	"github.com/leftathome/nagus/internal/store"
	"github.com/leftathome/nagus/internal/valuation/hdd"
)

// Outcomes: why a stored item did or did not get a verdict. Every item the
// surface considers lands in exactly one.
const (
	OutcomeScored          = "scored"
	OutcomeNoModelKey      = "no_model_key"
	OutcomeBelowMinSamples = "below_min_samples"
	// OutcomeBelowMinSources: the comparables come from fewer than
	// MinReferenceSources sources. Checked before the sample count.
	OutcomeBelowMinSources   = "below_min_sources"
	OutcomeAuction           = "auction"
	OutcomeBundle            = "bundle"
	OutcomeNonUSD            = "non_usd"
	OutcomeSpecUnknown       = "spec_unknown"
	OutcomeFilteredCondition = "filtered_condition"
	// OutcomeFilteredPrice is the hard filter's price predicates (unpriced,
	// over budget). The design's list had no name for them.
	OutcomeFilteredPrice      = "filtered_price"
	OutcomeCreditExceedsPrice = "credit_exceeds_price"
	// OutcomeValuationError: the reference could not be read; the item still surfaces.
	OutcomeValuationError      = "valuation_error"
	verdictGreatMax            = 0.80 // the hdd cuts
	verdictGoodMax             = 0.95
	verdictMarketMax           = 1.10
	DefaultMinReferenceSamples = 5
	// MinReferenceSources is fixed: one store's variant ladder is not a market.
	// shortcut: sources are told apart by source id, so one store configured as
	// two sources counts twice; compare hosts if a config ever does that.
	MinReferenceSources = 2
	DefaultCacheTTL     = 5 * time.Minute
	// DefaultMaxAge is the Shopify window: the 30-day SeenAt bound of
	// hdd.StoreSource.
	DefaultMaxAge = hdd.DefaultRefMaxAge
)

// Outcomes lists every outcome, for the metric and the sum test.
var Outcomes = []string{
	OutcomeScored, OutcomeNoModelKey, OutcomeBelowMinSamples, OutcomeBelowMinSources, OutcomeAuction, OutcomeBundle,
	OutcomeNonUSD, OutcomeSpecUnknown, OutcomeFilteredCondition, OutcomeFilteredPrice, OutcomeCreditExceedsPrice, OutcomeValuationError,
}

// Config holds the tunable priors. They are unmeasured starting values, set in
// config.json (categories.compute) and revised once a month of data exists.
type Config struct {
	// ConditionFactors maps condition -> price factor relative to used.
	// A condition with no factor is not comparable and not scored.
	ConditionFactors map[string]float64
	// RAMCentsPerGB is the RAM credit by class ("sff", "server").
	RAMCentsPerGB map[string]int64
	// StorageCentsPerGB is the storage credit by kind ("ssd", "hdd").
	StorageCentsPerGB map[string]int64
	// MinSamples is the fewest other non-eBay comparables for a verdict.
	MinSamples int
}

// DefaultConfig returns the design's starting values.
func DefaultConfig() Config {
	return Config{
		ConditionFactors:  map[string]float64{"new": 1.35, "open-box": 1.20, "refurb": 1.10, "used": 1.00},
		RAMCentsPerGB:     map[string]int64{"sff": 200, "server": 100},
		StorageCentsPerGB: map[string]int64{"ssd": 6, "hdd": 1},
		MinSamples:        DefaultMinReferenceSamples,
	}
}

// WithDefaults fills every unset part of c from DefaultConfig, key by key, so
// a config that overrides one factor keeps the rest.
func (c Config) WithDefaults() Config {
	d := DefaultConfig()
	for k, v := range c.ConditionFactors {
		d.ConditionFactors[k] = v
	}
	for k, v := range c.RAMCentsPerGB {
		d.RAMCentsPerGB[k] = v
	}
	for k, v := range c.StorageCentsPerGB {
		d.StorageCentsPerGB[k] = v
	}
	if c.MinSamples != 0 {
		d.MinSamples = c.MinSamples
	}
	return d
}

// Validate rejects values that would make a verdict meaningless. A minimum of
// 1 would let a listing be its own reference class (the hdd self-comparison
// trap), so it is refused.
func (c Config) Validate() error {
	for k, v := range c.ConditionFactors {
		switch k {
		case "new", "open-box", "refurb", "used":
		default:
			return fmt.Errorf("conditionFactors: unknown condition %q", k)
		}
		if v <= 0 {
			return fmt.Errorf("conditionFactors[%s] = %v: must be > 0", k, v)
		}
	}
	for k, v := range c.RAMCentsPerGB {
		if k != "sff" && k != "server" {
			return fmt.Errorf("ramCentsPerGB: unknown class %q (sff, server)", k)
		}
		if v < 0 {
			return fmt.Errorf("ramCentsPerGB[%s] = %d: must be >= 0", k, v)
		}
	}
	for k, v := range c.StorageCentsPerGB {
		if k != "ssd" && k != "hdd" {
			return fmt.Errorf("storageCentsPerGB: unknown kind %q (ssd, hdd)", k)
		}
		if v < 0 {
			return fmt.Errorf("storageCentsPerGB[%s] = %d: must be >= 0", k, v)
		}
	}
	if c.MinSamples < 0 || c.MinSamples == 1 {
		return fmt.Errorf("minReferenceSamples = %d: must be 0 (default %d) or >= 2", c.MinSamples, DefaultMinReferenceSamples)
	}
	return nil
}

// Result is the assessment of one item.
type Result struct {
	Outcome string
	Verdict string // a score verdict; unknown-no-reference unless Outcome == scored
	Ratio   float64
	// Samples is the number of other non-eBay comparables with the item's key,
	// identical variants counted once.
	Samples int
}

// Signal maps a Result onto the spine's DealSignal.
func (r Result) Signal() score.DealSignal {
	if r.Outcome != OutcomeScored {
		return score.DealSignal{Verdict: score.VerdictUnknownNoReference, Reason: r.Outcome}
	}
	return score.DealSignal{Verdict: r.Verdict, Ratio: r.Ratio, HasReference: true}
}

// Index is the reference snapshot: equivalent prices of the comparable
// non-eBay listings, by model key. It is built at read time, never persisted.
type Index struct {
	cfg   Config
	byKey map[string][]comparable
	// collapsed counts the items dropped as identical variants of a comparable.
	collapsed int
	// excluded counts the items the source terms kept out, by reason.
	excluded map[string]int
}

type comparable struct {
	group variantGroup
	equiv float64 // cents, used-condition price of the bare key
}

// variantGroup identifies listings of one source that differ in nothing that
// prices them (colour and plug variants).
type variantGroup struct {
	source, key, ram, storage, kind, condition string
	price                                      int64
}

func groupOf(it item.Item) variantGroup {
	at := it.Attributes
	return variantGroup{it.SourceID, at["model_key"], at["ram_gb"], at["storage_gb"], at["storage_kind"], it.Condition, it.PriceCents}
}

// Build indexes items. An eBay or transient-source item is never indexed,
// whatever else it is.
func Build(cfg Config, items []item.Item) *Index {
	cfg = cfg.WithDefaults()
	ix := &Index{cfg: cfg, byKey: map[string][]comparable{}, excluded: map[string]int{}}
	seen := map[variantGroup]bool{}
	for _, it := range items {
		if why := sourceterms.ReferenceExclusion(it.SourceID, it.SourceURL); why != "" {
			ix.excluded[why]++
			continue
		}
		if outcome, equiv := ix.equiv(it); outcome == "" {
			g := groupOf(it)
			if seen[g] {
				ix.collapsed++
				continue
			}
			seen[g] = true
			ix.byKey[g.key] = append(ix.byKey[g.key], comparable{g, equiv})
		}
	}
	return ix
}

// equiv returns the used-condition, bare-key price of it, or the outcome that
// makes it neither comparable nor scorable. Its checks are the design's
// comparability rules, shared by the reference and the score so a listing
// that fails them is neither.
func (ix *Index) equiv(it item.Item) (string, float64) {
	at := it.Attributes
	switch {
	case at["model_key"] == "":
		return OutcomeNoModelKey, 0
	case at["listing_format"] != "fixed":
		return OutcomeAuction, 0
	case at["bundle"] == "true":
		return OutcomeBundle, 0
	case it.Currency != "USD":
		return OutcomeNonUSD, 0
	case it.PriceCents <= 0:
		return OutcomeFilteredPrice, 0
	}
	factor, ok := ix.cfg.ConditionFactors[it.Condition]
	if !ok {
		return OutcomeFilteredCondition, 0
	}
	credit, ok := ix.credit(it)
	if !ok {
		return OutcomeSpecUnknown, 0
	}
	e := float64(it.PriceCents)/factor - credit
	if e <= 0 {
		return OutcomeCreditExceedsPrice, 0
	}
	return "", e
}

// credit is the value of the swappable RAM and storage, in cents. ok=false:
// the spec of an sff or server is not fully known. Mac and SBC specs are in
// the key, so their credit is 0.
func (ix *Index) credit(it item.Item) (float64, bool) {
	class := it.Attributes["compute_class"]
	if class != "sff" && class != "server" {
		return 0, true
	}
	ram, ok1 := intAttr(it, "ram_gb")
	sto, ok2 := intAttr(it, "storage_gb")
	if !ok1 || !ok2 {
		return 0, false
	}
	c := float64(ram) * float64(ix.cfg.RAMCentsPerGB[class])
	if sto > 0 {
		kind := it.Attributes["storage_kind"]
		if kind != "ssd" && kind != "hdd" {
			return 0, false
		}
		c += float64(sto) * float64(ix.cfg.StorageCentsPerGB[kind])
	}
	return c, true
}

func intAttr(it item.Item, name string) (int, bool) {
	n, err := strconv.Atoi(it.Attributes[name])
	return n, err == nil && n >= 0
}

// reference is the median of the per-source median equivalent prices for key,
// leaving out the excluded variant group, with the comparable and source counts.
func (ix *Index) reference(key string, exclude variantGroup) (ref float64, n, sources int) {
	bySource := map[string][]float64{}
	for _, c := range ix.byKey[key] {
		if c.group != exclude {
			bySource[c.group.source] = append(bySource[c.group.source], c.equiv)
			n++
		}
	}
	var medians []float64
	for _, v := range bySource {
		medians = append(medians, median(v))
	}
	return median(medians), n, len(bySource)
}

// Assess scores one item against the index.
func (ix *Index) Assess(it item.Item) Result {
	outcome, _ := ix.equiv(it)
	if outcome != "" {
		return Result{Outcome: outcome, Verdict: score.VerdictUnknownNoReference}
	}
	ref, n, sources := ix.reference(it.Attributes["model_key"], groupOf(it))
	if sources < MinReferenceSources {
		return Result{Outcome: OutcomeBelowMinSources, Verdict: score.VerdictUnknownNoReference, Samples: n}
	}
	if n < ix.cfg.MinSamples {
		return Result{Outcome: OutcomeBelowMinSamples, Verdict: score.VerdictUnknownNoReference, Samples: n}
	}
	credit, _ := ix.credit(it)
	expected := (ref + credit) * ix.cfg.ConditionFactors[it.Condition]
	ratio := float64(it.PriceCents) / expected
	v := score.VerdictPoor
	switch {
	case ratio <= verdictGreatMax:
		v = score.VerdictGreat
	case ratio <= verdictGoodMax:
		v = score.VerdictGood
	case ratio <= verdictMarketMax:
		v = score.VerdictMarket
	}
	return Result{Outcome: OutcomeScored, Verdict: v, Ratio: ratio, Samples: n}
}

func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	sort.Float64s(v)
	m := len(v) / 2
	if len(v)%2 == 1 {
		return v[m]
	}
	return (v[m-1] + v[m]) / 2
}

// Source builds the Index from the item store, cached for TTL: the surface
// reads on every request.
type Source struct {
	Store    store.Store
	Config   Config
	MaxAge   time.Duration // 0 = DefaultMaxAge
	CacheTTL time.Duration // 0 = DefaultCacheTTL
	Now      func() time.Time

	mu       sync.Mutex
	ix       *Index
	cachedAt time.Time
}

func (s *Source) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Index returns the cached snapshot, rebuilding it when the TTL lapses.
func (s *Source) Index(ctx context.Context) (*Index, error) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	ttl, maxAge := s.CacheTTL, s.MaxAge
	if ttl == 0 {
		ttl = DefaultCacheTTL
	}
	if maxAge == 0 {
		maxAge = DefaultMaxAge
	}
	if s.ix != nil && now.Sub(s.cachedAt) < ttl {
		return s.ix, nil
	}
	items, err := s.Store.Search(ctx, store.Query{Category: "compute", Since: now.Add(-maxAge)})
	if err != nil {
		return nil, err
	}
	s.ix, s.cachedAt = Build(s.Config, items), now
	n := 0
	for _, c := range s.ix.byKey {
		n += len(c)
	}
	log.Printf("compute reference: %d items, sample=%d across %d model keys; %d identical variants collapsed; excluded from reference: ebay=%d transient=%d",
		len(items), n, len(s.ix.byKey), s.ix.collapsed, s.ix.excluded[sourceterms.ExcludedEbay], s.ix.excluded[sourceterms.ExcludedTransient])
	return s.ix, nil
}
