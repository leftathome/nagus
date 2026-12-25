package compute

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/leftathome/nagus/internal/item"
	"github.com/leftathome/nagus/internal/store"
)

// The nagus-wvcd fixes, from Source over a memory store.

var testNow = time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)

func indexOf(t *testing.T, items []item.Item) *Index {
	t.Helper()
	st := store.NewMemoryStore()
	for _, it := range items {
		it.SeenAt = testNow
		if err := st.Put(context.Background(), it); err != nil {
			t.Fatal(err)
		}
	}
	ix, err := (&Source{Store: st, Now: func() time.Time { return testNow }}).Index(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return ix
}

func variants(n int, s spec) []item.Item {
	var out []item.Item
	for i := 0; i < n; i++ {
		out = append(out, mk(s))
	}
	return out
}

func TestIdenticalVariantsAreOneComparable(t *testing.T) {
	s := spec{src: "shopify:a", class: "sff", key: "K", cond: "used", price: 12000, ram: "0", sto: "0"}
	items := variants(265, s)
	ix := indexOf(t, items)
	if _, n, _ := ix.reference("K", variantGroup{}); n != 1 || ix.collapsed != 264 {
		t.Fatalf("265 variants = %d comparables, %d collapsed", n, ix.collapsed)
	}
	if r := ix.Assess(items[0]); r.Samples != 0 {
		t.Fatalf("a sibling is its own reference: %+v", r)
	}
	// Another source, condition or price is a different comparable.
	other, cond, price := s, s, s
	other.src, cond.cond, price.price = "shopify:b", "new", 13000
	ix = indexOf(t, append(items, mk(other), mk(cond), mk(price)))
	if _, n, _ := ix.reference("K", variantGroup{}); n != 4 {
		t.Fatalf("comparables = %d, want 4", n)
	}
}

func TestSingleSourceGivesNoVerdict(t *testing.T) {
	var items []item.Item
	for i := 0; i < 8; i++ {
		items = append(items, mk(spec{src: "shopify:a", class: "sff", key: "K", cond: "used", price: int64(10000 + i), ram: "0", sto: "0"}))
	}
	// eBay and transient sources are not a second source.
	for _, src := range []string{"ebay:compute", "shopify:serverpartdeals-servers"} {
		items = append(items, mk(spec{src: src, class: "sff", key: "K", cond: "used", price: 11000, ram: "0", sto: "0"}))
	}
	ix := indexOf(t, items)
	for _, it := range []item.Item{items[0], items[8], items[9]} {
		r := ix.Assess(it)
		// items[0] has 7 other comparables of its own source; the unreferenced
		// eBay and transient listings see 8 of one source.
		if r.Outcome != OutcomeBelowMinSources || r.Ratio != 0 || r.Signal().HasReference || r.Signal().Reason != "below_min_sources" {
			t.Errorf("%s: %+v", it.SourceID, r)
		}
	}
}

func TestSourcesWeighEqually(t *testing.T) {
	var items []item.Item
	for i := 0; i < 9; i++ { // a long ladder: median 10004
		items = append(items, mk(spec{src: "shopify:a", class: "sff", key: "K", cond: "used", price: int64(10000 + i), ram: "0", sto: "0"}))
	}
	items = append(items, mk(spec{src: "shopify:b", class: "sff", key: "K", cond: "used", price: 20000, ram: "0", sto: "0"}))
	ref, _, sources := indexOf(t, items).reference("K", variantGroup{})
	if sources != 2 || ref != 15002 {
		t.Fatalf("reference = %v over %d sources, want 15002 over 2", ref, sources)
	}
}

// The GMKtec K12 rows of prod 2026-12-23: a $359.99 barebones and a $919.99
// 32GB/1TB unit, four colour/plug variants of each. The second store is
// synthetic: prod has none, so there the K12 gets no verdict.
func TestVerdictDoesNotDependOnVariantCount(t *testing.T) {
	k12 := func(copies int, second bool) []Result {
		var items, ladder []item.Item
		for _, s := range []spec{
			{price: 35999, ram: "0", sto: "0"},
			{price: 91999, ram: "32", sto: "1000", kind: "ssd"},
		} {
			s.src, s.class, s.key, s.cond = "shopify:gmktec", "sff", "K12", "new"
			v := variants(copies, s)
			items, ladder = append(items, v...), append(ladder, v[0])
		}
		if second {
			for _, p := range []int64{50000, 52000, 54000, 56000} {
				items = append(items, mk(spec{src: "shopify:other", class: "sff", key: "K12", cond: "new", price: p, ram: "0", sto: "0"}))
			}
		}
		ix := indexOf(t, items)
		var out []Result
		for _, it := range ladder {
			out = append(out, ix.Assess(it))
		}
		return out
	}
	one, four := k12(1, true), k12(4, true)
	if fmt.Sprint(one) != fmt.Sprint(four) || one[0].Outcome != OutcomeScored || one[1].Outcome != OutcomeScored {
		t.Fatalf("variant count changed the result:\n%+v\n%+v", one, four)
	}
	for _, r := range k12(4, false) {
		if r.Outcome != OutcomeBelowMinSources {
			t.Fatalf("one store's ladder: %+v", r)
		}
	}
}
