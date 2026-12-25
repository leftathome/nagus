package compute

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/leftathome/nagus/internal/item"
	"github.com/leftathome/nagus/internal/score"
)

// spec describes a listing; mk turns it into a stored item.
type spec struct {
	src, class, key, cond string
	price                 int64
	ram, sto              string // "" = absent
	kind                  string
	format, bundle, cur   string
}

var seq int

var twoSources = []string{"shopify:a", "shopify:b"}

func mk(s spec) item.Item {
	seq++
	at := map[string]string{"compute_class": s.class, "model_key": s.key, "listing_format": "fixed"}
	for k, v := range map[string]string{"ram_gb": s.ram, "storage_gb": s.sto, "storage_kind": s.kind, "bundle": s.bundle} {
		if v != "" {
			at[k] = v
		}
	}
	if s.format != "" {
		at["listing_format"] = s.format
	}
	cur := s.cur
	if cur == "" {
		cur = "USD"
	}
	return item.Item{
		ID: fmt.Sprintf("it%d", seq), Category: "compute", Class: item.ClassDurable, PriceCents: s.price,
		Currency: cur, Condition: s.cond, SourceID: s.src, SourceKey: fmt.Sprint(seq), Attributes: at,
	}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// five non-eBay used barebones of one key, equivalent prices 10..14 thousand,
// from two sources whose medians are both 12 thousand.
func barebones(key string) []item.Item {
	var out []item.Item
	for i, p := range []int64{10000, 11000, 12000, 13000, 14000} {
		out = append(out, mk(spec{src: twoSources[i%2], class: "sff", key: key, cond: "used", price: p, ram: "0", sto: "0"}))
	}
	return out
}

func TestWorkedRatiosPerClass(t *testing.T) {
	cases := []struct {
		name  string
		comps []item.Item
		l     spec
		want  float64 // ratio
		verd  string
	}{
		{ // sff: credit 16*200 + 256*6 = 4736 on each comparable; L adds 32*200 + 512*6 = 9472, refurb 1.10
			name: "sff",
			comps: func() []item.Item {
				var o []item.Item
				for i, p := range []int64{8000, 9000, 10000, 11000, 12000} { // + 4736 credit, used
					o = append(o, mk(spec{src: twoSources[i%2], class: "sff", key: "K1", cond: "used", price: p + 4736, ram: "16", sto: "256", kind: "ssd"}))
				}
				return o
			}(),
			l:    spec{src: "ebay:x", class: "sff", key: "K1", cond: "refurb", price: 15000, ram: "32", sto: "512", kind: "ssd"},
			want: 15000.0 / ((10000 + 9472) * 1.10), verd: "great",
		},
		{ // server: ram 100/GB, hdd 1/GB; credit 64*100 + 4000*1 = 10400 each; L new 1.35, 128GB, 8000GB hdd
			name: "server",
			comps: func() []item.Item {
				var o []item.Item
				for i, p := range []int64{20000, 22000, 24000, 26000, 28000} {
					o = append(o, mk(spec{src: twoSources[i%2], class: "server", key: "K2", cond: "used", price: p + 10400, ram: "64", sto: "4000", kind: "hdd"}))
				}
				return o
			}(),
			l:    spec{src: "shopify:b", class: "server", key: "K2", cond: "new", price: 60000, ram: "128", sto: "8000", kind: "hdd"},
			want: 60000.0 / ((24000 + 12800 + 8000) * 1.35), verd: "market",
		},
		{ // mac: spec is in the key, no credit; refurb 1.10 comparables, L used
			name: "mac",
			comps: func() []item.Item {
				var o []item.Item
				for i, p := range []int64{44000, 55000, 66000, 77000, 88000} { // equiv 40000..80000, both source medians 60000
					o = append(o, mk(spec{src: twoSources[i%2], class: "mac", key: "K3", cond: "refurb", price: p, ram: "16", sto: "512"}))
				}
				return o
			}(),
			l:    spec{src: "ebay", class: "mac", key: "K3", cond: "used", price: 56400, ram: "16", sto: "512"},
			want: 56400.0 / 60000, verd: "good",
		},
		{ // sbc: open-box 1.20
			name: "sbc",
			comps: func() []item.Item {
				var o []item.Item
				for i, p := range []int64{5800, 5900, 6000, 6100, 6200} {
					o = append(o, mk(spec{src: twoSources[i%2], class: "sbc", key: "K4", cond: "used", price: p, ram: "8", sto: "0"}))
				}
				return o
			}(),
			l:    spec{src: "shopify:d", class: "sbc", key: "K4", cond: "open-box", price: 7900, ram: "8", sto: "0"},
			want: 7900.0 / 7200, verd: "market",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			l := mk(c.l)
			ix := Build(Config{}, append(c.comps, l))
			r := ix.Assess(l)
			if r.Outcome != OutcomeScored || !near(r.Ratio, c.want) || r.Verdict != c.verd || r.Samples != 5 {
				t.Fatalf("got %+v, want ratio %v verdict %s over 5 samples", r, c.want, c.verd)
			}
			if sig := r.Signal(); !sig.HasReference || sig.Ratio != r.Ratio {
				t.Fatalf("signal = %+v", sig)
			}
		})
	}
}

func TestReferenceExcludesTheListingItself(t *testing.T) {
	comps := barebones("K") // equiv 10k..14k, median 12k
	l := mk(spec{src: "shopify:a", class: "sff", key: "K", cond: "used", price: 90000, ram: "0", sto: "0"})
	ix := Build(Config{}, append(comps, l))
	ref, n, _ := ix.reference("K", groupOf(l))
	if n != 5 || ref != 12000 {
		t.Fatalf("reference excluding L = %v over %d, want 12000 over 5", ref, n)
	}
	if _, n, _ := ix.reference("K", variantGroup{}); n != 6 {
		t.Fatalf("with L: %d samples, want 6", n)
	}
	// L is the 5th comparable of a four-comparable key: its own price must
	// not make it scoreable.
	ix = Build(Config{}, append(comps[:4:4], l))
	if r := ix.Assess(l); r.Outcome != OutcomeBelowMinSamples || r.Samples != 4 {
		t.Fatalf("self-reference: %+v", r)
	}
}

func TestEbayNeverFeedsTheReference(t *testing.T) {
	comps := barebones("K")
	before := Build(Config{}, comps)
	var withEbay []item.Item
	withEbay = append(withEbay, comps...)
	for _, src := range []string{"ebay", "ebay:compute", "ebay:other"} {
		for _, p := range []int64{1, 500, 999999} {
			withEbay = append(withEbay, mk(spec{src: src, class: "sff", key: "K", cond: "used", price: p, ram: "0", sto: "0"}))
		}
	}
	after := Build(Config{}, withEbay)
	r0, n0, _ := before.reference("K", variantGroup{})
	r1, n1, _ := after.reference("K", variantGroup{})
	if r0 != r1 || n0 != n1 || r0 != 12000 || n0 != 5 {
		t.Fatalf("reference moved: %v/%d -> %v/%d", r0, n0, r1, n1)
	}
	// ...yet an eBay listing is scored against it.
	e := mk(spec{src: "ebay:compute", class: "sff", key: "K", cond: "used", price: 9000, ram: "0", sto: "0"})
	r := after.Assess(e)
	if r.Outcome != OutcomeScored || !near(r.Ratio, 0.75) || r.Verdict != "great" {
		t.Fatalf("ebay item scored %+v, want 0.75 great", r)
	}
	// A key with 5 eBay and 4 non-eBay comparables has no verdict.
	four := Build(Config{}, append(append([]item.Item{}, comps[:4]...), withEbay[5:10]...))
	if r := four.Assess(e); r.Outcome != OutcomeBelowMinSamples || r.Samples != 4 || r.Verdict != score.VerdictUnknownNoReference {
		t.Fatalf("4 non-ebay + 5 ebay: %+v", r)
	}
	// ...and a non-eBay listing alike.
	n := mk(spec{src: "shopify:a", class: "sff", key: "K", cond: "used", price: 9000, ram: "0", sto: "0"})
	if r := four.Assess(n); r.Outcome != OutcomeBelowMinSamples {
		t.Fatalf("non-ebay listing on 4 non-ebay: %+v", r)
	}
}

func TestMinimumSampleBoundary(t *testing.T) {
	comps := barebones("K")
	l := mk(spec{src: "ebay", class: "sff", key: "K", cond: "used", price: 12000, ram: "0", sto: "0"})
	if r := Build(Config{}, comps[:4]).Assess(l); r.Outcome != OutcomeBelowMinSamples {
		t.Fatalf("4 comparables: %+v", r)
	}
	if r := Build(Config{}, comps).Assess(l); r.Outcome != OutcomeScored || !near(r.Ratio, 1) {
		t.Fatalf("5 comparables: %+v", r)
	}
	// The minimum is config, but 1 would be a self-reference.
	if r := Build(Config{MinSamples: 3}, comps[:3]).Assess(l); r.Outcome != OutcomeScored {
		t.Fatalf("min 3: %+v", r)
	}
	if err := (Config{MinSamples: 1}).Validate(); err == nil {
		t.Fatal("min 1 accepted")
	}
}

func TestNoClassFallback(t *testing.T) {
	var all []item.Item
	for i := 0; i < 10; i++ {
		all = append(all, mk(spec{src: "shopify:a", class: "sff", key: "OTHER", cond: "used", price: int64(10000 + i), ram: "0", sto: "0"}))
	}
	l := mk(spec{src: "ebay", class: "sff", key: "K", cond: "used", price: 12000, ram: "0", sto: "0"})
	if r := Build(Config{}, all).Assess(l); r.Outcome != OutcomeBelowMinSources || r.Samples != 0 {
		t.Fatalf("10 other sff, none with the key: %+v", r)
	}
}

func TestOutcomesForUnscoreableListings(t *testing.T) {
	comps := barebones("K")
	base := spec{src: "ebay", class: "sff", key: "K", cond: "used", price: 12000, ram: "0", sto: "0"}
	with := func(f func(*spec)) item.Item { s := base; f(&s); return mk(s) }
	cases := []struct {
		name string
		it   item.Item
		want string
	}{
		{"no key", with(func(s *spec) { s.key = "" }), OutcomeNoModelKey},
		{"auction", with(func(s *spec) { s.format = "auction" }), OutcomeAuction},
		{"bundle", with(func(s *spec) { s.bundle = "true" }), OutcomeBundle},
		{"non-usd", with(func(s *spec) { s.cur = "EUR" }), OutcomeNonUSD},
		{"ram unknown", with(func(s *spec) { s.ram = "" }), OutcomeSpecUnknown},
		{"storage unknown", with(func(s *spec) { s.sto = "" }), OutcomeSpecUnknown},
		{"storage kind mixed", with(func(s *spec) { s.sto = "500"; s.kind = "mixed" }), OutcomeSpecUnknown},
		{"storage kind absent", with(func(s *spec) { s.sto = "500" }), OutcomeSpecUnknown},
		{"parts", with(func(s *spec) { s.cond = "parts" }), OutcomeFilteredCondition},
		{"credit exceeds", with(func(s *spec) { s.price = 3000; s.ram = "16" }), OutcomeCreditExceedsPrice},
	}
	ix := Build(Config{}, comps)
	for _, c := range cases {
		if r := ix.Assess(c.it); r.Outcome != c.want || r.Verdict != score.VerdictUnknownNoReference {
			t.Errorf("%s: %+v, want %s", c.name, r, c.want)
		}
	}
}

// An auction, a bundle, a parts listing or an unknown spec is not a
// comparable, whatever its source: five of them do not make a reference.
func TestNonComparablesDoNotFeedTheReference(t *testing.T) {
	var all []item.Item
	for _, f := range []func(*spec){
		func(s *spec) { s.format = "auction" }, func(s *spec) { s.bundle = "true" },
		func(s *spec) { s.cond = "parts" }, func(s *spec) { s.ram = "" }, func(s *spec) { s.cur = "CAD" },
	} {
		s := spec{src: "shopify:a", class: "sff", key: "K", cond: "used", price: 12000, ram: "0", sto: "0"}
		f(&s)
		all = append(all, mk(s))
	}
	l := mk(spec{src: "ebay", class: "sff", key: "K", cond: "used", price: 12000, ram: "0", sto: "0"})
	if r := Build(Config{}, all).Assess(l); r.Samples != 0 {
		t.Fatalf("non-comparables counted: %+v", r)
	}
}

func TestConditionFactors(t *testing.T) {
	ix := Build(Config{}, barebones("K")) // reference 12000
	for cond, f := range map[string]float64{"used": 1, "refurb": 1.10, "open-box": 1.20, "new": 1.35} {
		l := mk(spec{src: "ebay", class: "sff", key: "K", cond: cond, price: 12000, ram: "0", sto: "0"})
		if r := ix.Assess(l); !near(r.Ratio, 1/f) {
			t.Errorf("%s: ratio %v, want %v", cond, r.Ratio, 1/f)
		}
	}
	// The factors are config.
	cfg := Config{ConditionFactors: map[string]float64{"new": 2}}
	l := mk(spec{src: "ebay", class: "sff", key: "K", cond: "new", price: 12000, ram: "0", sto: "0"})
	if r := Build(cfg, barebones("K")).Assess(l); !near(r.Ratio, 0.5) {
		t.Errorf("configured factor: %v", r.Ratio)
	}
	if err := (Config{ConditionFactors: map[string]float64{"mint": 1}}).Validate(); err == nil || !strings.Contains(err.Error(), "mint") {
		t.Errorf("unknown condition accepted: %v", err)
	}
}

func TestVerdictCuts(t *testing.T) {
	ix := Build(Config{}, barebones("K")) // reference 12000
	for price, want := range map[int64]string{9600: "great", 9601: "good", 11400: "good", 11401: "market", 13200: "market", 13201: "poor"} {
		l := mk(spec{src: "ebay", class: "sff", key: "K", cond: "used", price: price, ram: "0", sto: "0"})
		if r := ix.Assess(l); r.Verdict != want {
			t.Errorf("price %d: %s, want %s", price, r.Verdict, want)
		}
	}
}

func TestTallyMetric(t *testing.T) {
	var tl Tally
	var sb strings.Builder
	tl.WriteMetrics(&sb)
	if sb.Len() != 0 {
		t.Fatal("metric written before any pass")
	}
	tl.Set(map[[2]string]int{{"sff", OutcomeScored}: 3, {"unknown", OutcomeNoModelKey}: 1})
	tl.WriteMetrics(&sb)
	for _, w := range []string{`nagus_compute_items{class="sff",outcome="scored"} 3`, `nagus_compute_items{class="mac",outcome="auction"} 0`, `{class="unknown",outcome="no_model_key"} 1`} {
		if !strings.Contains(sb.String(), w) {
			t.Errorf("missing %q", w)
		}
	}
	if got := Summary(map[[2]string]int{{"sff", "scored"}: 2, {"mac", "scored"}: 1, {"sff", "bundle"}: 1}); got != "considered=4 bundle=1 scored=3" {
		t.Errorf("summary = %q", got)
	}
}
