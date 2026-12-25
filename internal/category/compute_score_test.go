package category

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/leftathome/nagus/internal/item"
	"github.com/leftathome/nagus/internal/pipeline"
	"github.com/leftathome/nagus/internal/store"
	valcompute "github.com/leftathome/nagus/internal/valuation/compute"
	"github.com/leftathome/nagus/internal/watch"
)

var scoreSeq int

func putCompute(t *testing.T, st store.Store, src, class, key, cond string, price int64, extra map[string]string) item.Item {
	t.Helper()
	scoreSeq++
	at := map[string]string{"compute_class": class, "listing_format": "fixed", "ram_gb": "0", "storage_gb": "0"}
	if key != "" {
		at["model_key"] = key
	}
	for k, v := range extra {
		at[k] = v
	}
	it := item.Item{
		ID: fmt.Sprintf("c%d", scoreSeq), Category: "compute", Class: item.ClassDurable, Title: "t", PriceCents: price,
		Currency: "USD", Condition: cond, SourceID: src, SourceKey: fmt.Sprint(scoreSeq), SeenAt: time.Now(), Attributes: at,
	}
	if err := st.Put(context.Background(), it); err != nil {
		t.Fatal(err)
	}
	return it
}

// Every stored item lands in exactly one outcome, the counts sum to the items
// considered, an unscored row says why, and a watch for great verdicts fires
// on the one great item (an eBay listing, scored against non-eBay data).
func TestComputeSurfaceOutcomesSumAndWatch(t *testing.T) {
	st := store.NewMemoryStore()
	for i, p := range []int64{10000, 11000, 12000, 13000, 14000} { // two stores, reference 12000
		putCompute(t, st, []string{"shopify:store", "shopify:other"}[i%2], "sff", "K", "used", p, nil)
	}
	great := putCompute(t, st, "ebay:compute", "sff", "K", "used", 9000, nil) // 0.75
	putCompute(t, st, "ebay:compute", "sff", "K", "used", 12000, nil)         // market
	putCompute(t, st, "ebay:compute", "sff", "K", "used", 20000, nil)         // poor
	putCompute(t, st, "ebay:compute", "sff", "", "used", 12000, nil)          // no_model_key
	putCompute(t, st, "ebay:compute", "sff", "LONELY", "used", 12000, nil)    // below_min_sources
	putCompute(t, st, "ebay:compute", "sff", "K", "used", 12000, map[string]string{"listing_format": "auction"})
	putCompute(t, st, "ebay:compute", "sff", "K", "used", 12000, map[string]string{"bundle": "true"})
	putCompute(t, st, "ebay:compute", "sff", "K", "used", 12000, map[string]string{"ram_gb": ""})
	putCompute(t, st, "ebay:compute", "sff", "K", "parts", 12000, nil)                                // filtered_condition
	putCompute(t, st, "ebay:compute", "sff", "K", "", 12000, nil)                                     // filtered_condition (none stated)
	putCompute(t, st, "ebay:compute", "mac", "M", "used", 0, nil)                                     // filtered_price
	putCompute(t, st, "ebay:compute", "", "M", "used", 12000, map[string]string{"compute_class": ""}) // unknown class

	tally := &valcompute.Tally{}
	var logs []string
	deps := ComputeDeps{Store: st, Tally: tally, Logf: func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }}
	surf := NewComputeSurface(deps)
	res, err := surf.Surface(context.Background(), store.Query{Category: "compute"})
	if err != nil {
		t.Fatal(err)
	}

	got := map[string]int{}
	total := 0
	for _, class := range valcompute.Classes {
		for _, o := range valcompute.Outcomes {
			n := tally.Get(class, o)
			got[o] += n
			total += n
		}
	}
	if total != res.Matched {
		t.Fatalf("outcomes sum to %d, matched %d", total, res.Matched)
	}
	// Only the three eBay listings are scored. Each of the 5 store listings
	// has just 4 OTHER comparables, so it is below the minimum itself.
	for o, n := range map[string]int{
		valcompute.OutcomeScored: 3, valcompute.OutcomeBelowMinSamples: 5, valcompute.OutcomeBelowMinSources: 2, valcompute.OutcomeNoModelKey: 1, valcompute.OutcomeAuction: 1,
		valcompute.OutcomeBundle: 1, valcompute.OutcomeSpecUnknown: 1, valcompute.OutcomeFilteredCondition: 2,
		valcompute.OutcomeFilteredPrice: 1,
	} {
		if got[o] != n {
			t.Errorf("%s = %d, want %d (all: %v)", o, got[o], n, got)
		}
	}
	if tally.Get("unknown", valcompute.OutcomeBelowMinSources) != 1 || tally.Get("mac", valcompute.OutcomeFilteredPrice) != 1 {
		t.Error("class label wrong")
	}
	if !strings.Contains(strings.Join(logs, "\n"), "compute: surface pass: considered=17 ") {
		t.Errorf("no per-pass log line: %q", logs)
	}

	for _, sc := range res.Items {
		if sc.Signal.Verdict == "unknown-no-reference" && (sc.Score.Tier != "unranked" || !strings.Contains(sc.Score.Rationale, "(")) {
			t.Errorf("unscored row %s: tier %q rationale %q: want unranked with the reason", sc.Item.ID, sc.Score.Tier, sc.Score.Rationale)
		}
	}

	rs := watch.EvaluateAll(context.Background(), map[string]*pipeline.Surface{"compute": surf},
		watch.Config{Watches: []watch.Watch{{Name: "w", Category: "compute", StrongVerdicts: []string{"great"}}}}, time.Now())
	if len(rs) != 1 || rs[0].Err != nil || len(rs[0].Strong) != 1 || rs[0].Strong[0].Item.ID != great.ID {
		t.Fatalf("watch: %+v", rs)
	}
}

// A narrowed query (text, price cap) sees part of the category and must not
// replace the whole-category gauge.
func TestComputeTallyIgnoresNarrowedQueries(t *testing.T) {
	st := store.NewMemoryStore()
	putCompute(t, st, "shopify:store", "sff", "K", "used", 10000, nil)
	tally := &valcompute.Tally{}
	surf := NewComputeSurface(ComputeDeps{Store: st, Tally: tally})
	if _, err := surf.Surface(context.Background(), store.Query{Category: "compute", MaxPriceCents: 5}); err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	tally.WriteMetrics(&sb)
	if sb.Len() != 0 {
		t.Fatal("a narrowed pass set the gauge")
	}
}
