package shopify

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/leftathome/nagus/internal/listing"
)

// products.json is a REAL serverpartdeals.com page captured 2026-07-30 (5 real
// products spanning refurbished/new/unavailable/SSD/odd-prefix cases) plus ONE
// clearly-marked synthetic multi-variant product, because every product on the
// real page happened to carry a single variant.
const fixture = "testdata/products.json"

var fixedNow = time.Unix(1_750_000_000, 0).UTC()

func newTestConnector(t *testing.T, c Config) *Connector {
	t.Helper()
	if c.Name == "" {
		c.Name = "serverpartdeals"
	}
	if c.FixturePath == "" && c.BaseURL == "" {
		c.FixturePath = fixture
	}
	if c.Now == nil {
		c.Now = func() time.Time { return fixedNow }
	}
	return NewConnector(c)
}

func mustFetch(t *testing.T, c Config) []listing.Raw {
	t.Helper()
	raws, err := newTestConnector(t, c).Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	return raws
}

func TestSourceIDIsPerStore(t *testing.T) {
	if got, want := newTestConnector(t, Config{Name: "serverpartdeals"}).SourceID(), "shopify:serverpartdeals"; got != want {
		t.Fatalf("SourceID() = %q, want %q", got, want)
	}
	// Per-store identity is what gives isolated freshness/purge, so two stores
	// must never collide.
	a := newTestConnector(t, Config{Name: "storea"}).SourceID()
	b := newTestConnector(t, Config{Name: "storeb"}).SourceID()
	if a == b {
		t.Fatalf("two stores share a SourceID: %q", a)
	}
}

// Capacity is NOT in these product titles -- it lives in the capacity: tag and
// the product_type breadcrumb. Without a typed aspect every item would be
// dropped by the hdd capacity hard-filter, so this is the load-bearing mapping.
func TestCapacityTravelsAsTypedAspect(t *testing.T) {
	raws := mustFetch(t, Config{})
	if len(raws) == 0 {
		t.Fatal("fixture produced no rows")
	}
	for _, r := range raws {
		if strings.Contains(r.Title, "SYNTHETIC") {
			continue
		}
		// Proves the premise: the title alone would not yield a capacity.
		if strings.Contains(r.Title, "TB") {
			continue // a title that happens to carry one is fine, just not relied on
		}
		if r.Aspects["capacity_tb"] == "" {
			t.Errorf("no capacity_tb aspect for %q (title carries none either -- item would be filtered out)", r.Title)
		}
	}
}

func TestCapacityParsedFromTagAndBreadcrumb(t *testing.T) {
	cases := []struct {
		name string
		p    product
		want string
		ok   bool
	}{
		{"structured tag wins", product{Tags: []string{"brand:WD", "capacity:24TB"}, ProductType: "Hard Drives > 18TB > 3.5"}, "24", true},
		{"breadcrumb fallback", product{ProductType: "Hard Drives > 22TB > 3.5 > SAS > 7.2K RPM"}, "22", true},
		{"odd HDDs prefix", product{ProductType: "HDDs > 18TB > 3.5 > SATA > 7.2K RPM"}, "18", true},
		{"GB normalizes to TB", product{Tags: []string{"capacity:960GB"}}, "0.96", true},
		{"fractional TB", product{ProductType: "Solid State Drives > 3.84TB > 2.5 > SAS"}, "3.84", true},
		{"none", product{ProductType: "Accessories > Cables"}, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := capacityTB(tc.p)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("capacityTB = (%q,%v), want (%q,%v)", got, ok, tc.want, tc.ok)
			}
		})
	}
}

// Condition is encoded in the tags, and new/refurbished are separate PRODUCTS.
func TestConditionFromTags(t *testing.T) {
	cases := []struct {
		tags []string
		want string
	}{
		{[]string{"000CardTitle:Refurbished Ultrastar DC HC580 24TB"}, "Refurbished"},
		{[]string{"000CardTitle:New Ultrastar DC HC580 24TB"}, "New"},
		{[]string{"brand:WD", "capacity:24TB"}, ""},
		{[]string{"condition:recertified"}, "Refurbished"},
	}
	for _, tc := range cases {
		if got := conditionFromTags(tc.tags); got != tc.want {
			t.Errorf("conditionFromTags(%v) = %q, want %q", tc.tags, got, tc.want)
		}
	}
}

// One Raw per VARIANT: each variant is separately priced and stocked.
func TestOneRawPerVariant(t *testing.T) {
	raws := mustFetch(t, Config{})
	var synth []listing.Raw
	for _, r := range raws {
		if strings.Contains(r.Title, "SYNTHETIC") {
			synth = append(synth, r)
		}
	}
	if len(synth) != 2 {
		t.Fatalf("multi-variant product produced %d rows, want 2 (one per variant)", len(synth))
	}
	if synth[0].SourceKey == synth[1].SourceKey {
		t.Fatalf("variants share SourceKey %q", synth[0].SourceKey)
	}
	if synth[0].PriceCents == synth[1].PriceCents {
		t.Errorf("variants should carry their own prices, both = %d", synth[0].PriceCents)
	}
	for _, r := range synth {
		if !strings.Contains(r.SourceKey, ":") {
			t.Errorf("SourceKey %q should be <productID>:<variantID>", r.SourceKey)
		}
	}
}

// Out-of-stock drives are not actionable deals; surfacing them is noise.
func TestUnavailableVariantsSkippedByDefault(t *testing.T) {
	def := mustFetch(t, Config{})
	all := mustFetch(t, Config{IncludeUnavailable: true})
	if len(all) <= len(def) {
		t.Fatalf("IncludeUnavailable did not widen the result set (%d vs %d); fixture may lack an unavailable row", len(all), len(def))
	}
}

// A mixed catalog (HDDs AND SSDs) must be filterable, and the filter has to cope
// with the inconsistent prefixes real catalogs use for one category.
func TestProductTypeAllowFilter(t *testing.T) {
	all := mustFetch(t, Config{})
	hdd := mustFetch(t, Config{ProductTypePrefixes: []string{"Hard Drives", "HDDs"}})
	if len(hdd) >= len(all) {
		t.Fatalf("allow-filter kept %d of %d rows, expected it to exclude the SSD", len(hdd), len(all))
	}
	if len(hdd) == 0 {
		t.Fatal("allow-filter excluded everything")
	}
	for _, r := range hdd {
		pt := strings.ToLower(r.Aspects["product_type"])
		if !strings.HasPrefix(pt, "hard drives") && !strings.HasPrefix(pt, "hdds") {
			t.Errorf("row %q slipped through with product_type %q", r.SourceKey, r.Aspects["product_type"])
		}
	}
	// Both spellings must be represented, else the test is not proving the point.
	var sawHardDrives, sawHDDs bool
	for _, r := range hdd {
		pt := strings.ToLower(r.Aspects["product_type"])
		sawHardDrives = sawHardDrives || strings.HasPrefix(pt, "hard drives")
		sawHDDs = sawHDDs || strings.HasPrefix(pt, "hdds")
	}
	if !sawHardDrives || !sawHDDs {
		t.Errorf("fixture should exercise BOTH prefixes; hard drives=%v hdds=%v", sawHardDrives, sawHDDs)
	}
}

func TestMappingBasics(t *testing.T) {
	raws := mustFetch(t, Config{BaseURL: "https://serverpartdeals.com", FixturePath: fixture})
	r := raws[0]
	if r.SourceID != "shopify:serverpartdeals" {
		t.Errorf("SourceID = %q", r.SourceID)
	}
	if !strings.HasPrefix(r.SourceURL, "https://serverpartdeals.com/products/") {
		t.Errorf("SourceURL = %q, want the storefront product permalink", r.SourceURL)
	}
	if r.Currency != "USD" {
		t.Errorf("Currency = %q", r.Currency)
	}
	if r.PriceCents <= 0 {
		t.Errorf("PriceCents = %d, want a real price", r.PriceCents)
	}
	if !r.SeenAt.Equal(fixedNow) {
		t.Errorf("SeenAt = %v, want %v", r.SeenAt, fixedNow)
	}
	if strings.Contains(r.Body, "<") {
		t.Errorf("Body still contains markup: %.80q", r.Body)
	}
}

func TestPriceCents(t *testing.T) {
	for in, want := range map[string]int64{"799.00": 79900, "269.00": 26900, "0.00": 0, "": 0, "junk": 0, "1234.56": 123456} {
		if got := priceCents(in); got != want {
			t.Errorf("priceCents(%q) = %d, want %d", in, got, want)
		}
	}
}

// A live storefront emitted a CP1252 byte (0x94, an inch mark) inside body_html,
// making the page invalid UTF-8. It must decode rather than fail the whole poll.
func TestDecodesInvalidUTF8Payload(t *testing.T) {
	bad := []byte(`{"products":[{"id":1,"title":"Drive","handle":"d","body_html":"3.5` + "\x94" + `","product_type":"Hard Drives > 8TB > 3.5","variants":[{"id":2,"price":"10.00","available":true}]}]}`)
	prods, err := decodeProducts(bad)
	if err != nil {
		t.Fatalf("decodeProducts on invalid UTF-8: %v", err)
	}
	if len(prods) != 1 {
		t.Fatalf("got %d products, want 1", len(prods))
	}
}

// --- network behavior ---------------------------------------------------------

func TestPaginationStopsOnShortPage(t *testing.T) {
	var pages int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pages++
		// One product => shorter than Limit => pagination must stop after page 1.
		_, _ = w.Write([]byte(`{"products":[{"id":1,"title":"D","handle":"d","product_type":"Hard Drives > 8TB > 3.5","variants":[{"id":2,"price":"10.00","available":true}]}]}`))
	}))
	defer srv.Close()
	c := NewConnector(Config{Name: "s", BaseURL: srv.URL, Limit: 250, Now: func() time.Time { return fixedNow }})
	raws, err := c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if pages != 1 {
		t.Errorf("requested %d pages, want 1 (short page ends pagination)", pages)
	}
	if len(raws) != 1 {
		t.Errorf("got %d raws, want 1", len(raws))
	}
}

func TestRateLimitIsIdentifiable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("local_rate_limited"))
	}))
	defer srv.Close()
	// MaxRetries -1 disables retrying so this exercises the error path directly;
	// with the default the test would really sleep out the retry budget.
	c := NewConnector(Config{Name: "s", BaseURL: srv.URL, MaxRetries: -1})
	_, err := c.Fetch(context.Background())
	if err == nil {
		t.Fatal("want an error on 429")
	}
	if !errorsIs(err, ErrRateLimited) {
		t.Errorf("err = %v, want ErrRateLimited", err)
	}
}

func TestNon200IsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("<!DOCTYPE html><html>nope</html>"))
	}))
	defer srv.Close()
	c := NewConnector(Config{Name: "s", BaseURL: srv.URL})
	if _, err := c.Fetch(context.Background()); err == nil {
		t.Fatal("want an error on 404")
	}
}

func TestUserAgentIsSent(t *testing.T) {
	var ua string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ua = r.Header.Get("User-Agent")
		_, _ = w.Write([]byte(`{"products":[]}`))
	}))
	defer srv.Close()
	if _, err := NewConnector(Config{Name: "s", BaseURL: srv.URL}).Fetch(context.Background()); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if !strings.Contains(ua, "Agent/nagus") || !strings.Contains(ua, "nagus/") {
		t.Errorf("User-Agent = %q, want Agent/nagus and a nagus/ identifier", ua)
	}
}

func errorsIs(err, target error) bool {
	for err != nil {
		if err == target {
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// A multi-capacity product sells several capacities under one listing, with the
// capacity on the VARIANT. Each Raw must report its own variant's capacity, not
// the product-level one, or a 16TB variant would be scored as the product's 12TB.
func TestMultiVariantCapacityIsPerVariant(t *testing.T) {
	raws := mustFetch(t, Config{})
	got := map[string]string{}
	for _, r := range raws {
		if strings.Contains(r.Title, "SYNTHETIC") {
			got[r.SourceKey] = r.Aspects["capacity_tb"]
		}
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 synthetic variant rows, got %d", len(got))
	}
	var caps []string
	for _, v := range got {
		caps = append(caps, v)
	}
	if caps[0] == caps[1] {
		t.Fatalf("both variants report capacity %q; each must report its own (12 and 16)", caps[0])
	}
	for _, want := range []string{"12", "16"} {
		found := false
		for _, v := range got {
			if v == want {
				found = true
			}
		}
		if !found {
			t.Errorf("no variant reported capacity %q; got %v", want, got)
		}
	}
}

// products_waterpanther.json is a REAL waterpanther.com page captured 2026-07-30.
// It is a SECOND store with a materially different catalog shape, kept because a
// connector claiming to be generic should be proven against more than one store:
// product_type is EMPTY on every product and the tag convention is different
// ("2-Storage Capacity^24TB", not "capacity:24TB"), so neither structured
// capacity path fires. The capacity is in the TITLE instead, which is precisely
// the case the extractor's title fallback exists for.
const waterPantherFixture = "testdata/products_waterpanther.json"

func TestSecondStoreWithDifferentShape(t *testing.T) {
	raws := mustFetch(t, Config{Name: "waterpanther", FixturePath: waterPantherFixture})
	if len(raws) == 0 {
		t.Fatal("waterpanther fixture produced no rows")
	}
	for _, r := range raws {
		if r.SourceID != "shopify:waterpanther" {
			t.Errorf("SourceID = %q", r.SourceID)
		}
		if r.PriceCents <= 0 {
			t.Errorf("row %q has no price", r.SourceKey)
		}
		// This store's structured fields carry no capacity, so the connector
		// legitimately emits no aspect. The title must carry it instead, or the
		// item would be dropped at the hdd hard-filter.
		if r.Aspects["capacity_tb"] == "" && !strings.Contains(strings.ToUpper(r.Title), "TB") {
			t.Errorf("row %q has neither a capacity aspect nor a capacity in its title: %q", r.SourceKey, r.Title)
		}
	}
}

// An allow-filter tuned for one store must not silently empty another. Water
// Panther has an EMPTY product_type on every product, so the serverpartdeals
// filter would drop its entire catalog -- a config trap worth pinning.
func TestAllowFilterEmptiesAStoreWithNoProductType(t *testing.T) {
	unfiltered := mustFetch(t, Config{Name: "wp", FixturePath: waterPantherFixture})
	filtered := mustFetch(t, Config{
		Name: "wp", FixturePath: waterPantherFixture,
		ProductTypePrefixes: []string{"Hard Drives", "HDDs"},
	})
	if len(unfiltered) == 0 {
		t.Fatal("precondition: unfiltered should yield rows")
	}
	if len(filtered) != 0 {
		t.Fatalf("filtered yielded %d rows; expected 0 -- this store has no product_type, so a prefix filter must be left OFF for it", len(filtered))
	}
}

// --- product identity / dedup hints -------------------------------------------

// serverpartdeals states a real manufacturer and its SKU embeds the MPN, so
// hints are emitted and the provisional key can group offers.
func TestHintsEmittedWhenTheStoreStatesThem(t *testing.T) {
	raws := mustFetch(t, Config{
		Name: "serverpartdeals", FixturePath: fixture,
		BrandTag: "brand:", SKUIsMPN: true, SKUSuffixes: []string{"_SR", "_MR", "_NB"},
	})
	var withBrand, withMPN int
	for _, r := range raws {
		if r.Aspects["brand"] != "" {
			withBrand++
		}
		if r.Aspects["mpn"] != "" {
			withMPN++
		}
	}
	if withBrand == 0 || withMPN == 0 {
		t.Fatalf("hints not emitted: brand=%d mpn=%d of %d rows", withBrand, withMPN, len(raws))
	}
}

// THE DEDUP CASE: serverpartdeals lists the SAME physical drive three times,
// once per condition, with SKUs differing only by suffix (_SR/_MR/_NB). Stripping
// the suffix must make all three share one MPN -- one product, three offers.
func TestConditionVariantsShareOneMPN(t *testing.T) {
	c := NewConnector(Config{
		Name: "spd", SKUIsMPN: true, SKUSuffixes: []string{"_SR", "_MR", "_NB"},
	})
	got := map[string]bool{}
	const title = "WD Ultrastar DC HC550 WUH722424AL5201 24TB SAS 12Gb/s 3.5in HDD"
	for _, sku := range []string{"WUH722424AL5201-0F62801_SR", "WUH722424AL5201-0F62801_MR", "WUH722424AL5201-0F62801_NB"} {
		got[c.mpnOf(title, variant{SKU: sku})] = true
	}
	if len(got) != 1 {
		t.Fatalf("condition variants produced %d distinct MPNs, want 1: %v", len(got), got)
	}
	for k := range got {
		if k != "WUH722424AL5201" {
			t.Errorf("MPN = %q, want the manufacturer part number without the seller's segments", k)
		}
	}
}

// The SKU is not the MPN even when it starts with one (QUARK-02 measurement):
// seller segments after the part number fragmented one drive into many quark
// products. Cases taken from the live store's SKU shapes.
func TestMPNIsTheManufacturerPartNumberNotTheSKU(t *testing.T) {
	c := NewConnector(Config{Name: "spd", SKUIsMPN: true, SKUSuffixes: []string{"_SR", "_MR", "_NB"}})
	for _, tc := range []struct{ title, sku, want string }{
		// the title states it: the title token wins
		{"HGST Ultrastar 7K6000 HUS726040AL4215 4TB SAS 3.5in", "HUS726040AL4215-DELL_DELLG13", "HUS726040AL4215"},
		// numbered seller variants of one Dell part collapse
		{"Dell G14 00JHTD 4TB 7.2K SAS 12Gb/s 3.5in Refurbished HDD", "00JHTD_DELLG14_SR_12", "00JHTD"},
		{"Dell G14 00JHTD 4TB 7.2K SAS 12Gb/s 3.5in Refurbished HDD", "00JHTD_DELLG14_SR_1", "00JHTD"},
		// a hyphenated manufacturer number stays whole when the title states it
		{"WD Red Plus WD60EFRX-68MYMN1 6TB 5400RPM SATA", "WD60EFRX-68MYMN1_SR", "WD60EFRX-68MYMN1"},
		// Dell names its own number; the SKU leads with the maker's
		{"Dell G14 06WR5M 960GB SATA 6Gb/s 2.5in Refurbished SSD", "KHK6XLSE960G-DELL_DELLG14_SR", "KHK6XLSE960G"},
		// nothing part-number-shaped: no key rather than a wrong one
		{"Western Digital Ultrastar Data 102-Bay 4U JBOD", "H4102-J_SR", ""},
		{"Some Drive", "DELL_SPECIAL", ""},
	} {
		if got := c.mpnOf(tc.title, variant{SKU: tc.sku}); got != tc.want {
			t.Errorf("mpnOf(%q, %q) = %q, want %q", tc.title, tc.sku, got, tc.want)
		}
	}
	if got := NewConnector(Config{Name: "x"}).mpnOf("Seagate ST8000NM023B 8TB", variant{SKU: "ST8000NM023B"}); got != "" {
		t.Errorf("a store not declared SKUIsMPN must emit no MPN, got %q", got)
	}
}

// A store with no manufacturer data must emit NOTHING rather than pass off its
// own house label as a brand. waterpanther's vendor is "Water Panther" -- the
// STORE -- on generic OEM-tray drives; grouping by that would invent a product.
func TestNoHintsWhenTheStoreHasNoProductIdentity(t *testing.T) {
	raws := mustFetch(t, Config{Name: "waterpanther", FixturePath: waterPantherFixture})
	if len(raws) == 0 {
		t.Fatal("fixture produced no rows")
	}
	for _, r := range raws {
		if b := r.Aspects["brand"]; b != "" {
			t.Errorf("emitted brand %q for a store that states no manufacturer -- a reseller label must not become a product identity", b)
		}
		if m := r.Aspects["mpn"]; m != "" {
			t.Errorf("emitted mpn %q from an internal SKU", m)
		}
	}
}

// Unconfigured stores stay silent even when a vendor field exists.
func TestVendorIsNeverUsedAsBrand(t *testing.T) {
	c := NewConnector(Config{Name: "x"}) // no BrandTag configured
	p := product{Vendor: "Water Panther", Tags: []string{"brand:Western Digital"}}
	if got := c.brandOf(p); got != "" {
		t.Fatalf("brandOf = %q with no BrandTag configured, want empty", got)
	}
	c2 := NewConnector(Config{Name: "x", BrandTag: "brand:"})
	if got := c2.brandOf(p); got != "Western Digital" {
		t.Fatalf("brandOf = %q, want the tag value not the vendor", got)
	}
}

// --- truncation must never be silent ------------------------------------------

// A bounded fetch that says nothing is the worst kind of bug: partial coverage
// looks exactly like full coverage in the output. Exhausting MaxPages while the
// last page is still FULL means there is more inventory behind the cap.
func TestTruncationAtThePageCapIsReported(t *testing.T) {
	full := `{"products":[` + strings.Repeat(`{"id":1,"title":"D","handle":"d","product_type":"Hard Drives > 8TB > 3.5","variants":[{"id":2,"price":"10.00","available":true}]},`, 2)
	full = strings.TrimSuffix(full, ",") + `]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(full)) // always a FULL page -> never ends naturally
	}))
	defer srv.Close()

	var logged []string
	c := NewConnector(Config{
		Name: "s", BaseURL: srv.URL, Limit: 2, MaxPages: 3, PageDelay: -1,
		Now:  func() time.Time { return fixedNow },
		Logf: func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) },
	})
	if _, err := c.Fetch(context.Background()); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(logged) == 0 {
		t.Fatal("hit the page cap with a full final page and reported NOTHING -- silent truncation")
	}
	if !strings.Contains(logged[0], "TRUNCATED") {
		t.Errorf("log = %q, want it to say the fetch was truncated", logged[0])
	}
}

// A catalogue that ends naturally must NOT warn, or the warning becomes noise
// and stops being read.
func TestNoTruncationWarningWhenTheCatalogueEnds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// One product with Limit 2 = a short page = the end.
		_, _ = w.Write([]byte(`{"products":[{"id":1,"title":"D","handle":"d","product_type":"Hard Drives > 8TB > 3.5","variants":[{"id":2,"price":"10.00","available":true}]}]}`))
	}))
	defer srv.Close()
	var logged []string
	c := NewConnector(Config{
		Name: "s", BaseURL: srv.URL, Limit: 2, MaxPages: 3, PageDelay: -1,
		Now:  func() time.Time { return fixedNow },
		Logf: func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) },
	})
	if _, err := c.Fetch(context.Background()); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(logged) != 0 {
		t.Fatalf("warned on a complete fetch: %v", logged)
	}
}

// --- 429 retry, and the completeness contract ---------------------------------

// A rate-limited page is retried, waiting as long as the SERVER asked. This is
// obeying a rate limiter, not defeating one.
func TestRateLimitedPageIsRetriedHonouringRetryAfter(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		if hits == 1 {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("local_rate_limited"))
			return
		}
		_, _ = w.Write([]byte(`{"products":[{"id":1,"title":"D","handle":"d","product_type":"Hard Drives > 8TB > 3.5","variants":[{"id":2,"price":"10.00","available":true}]}]}`))
	}))
	defer srv.Close()

	var waited []time.Duration
	c := NewConnector(Config{
		Name: "s", BaseURL: srv.URL, Limit: 250, Now: func() time.Time { return fixedNow },
		Sleep: func(_ context.Context, d time.Duration) error { waited = append(waited, d); return nil },
	})
	raws, err := c.Fetch(context.Background())
	if err != nil {
		t.Fatalf("a retryable 429 must not fail the fetch: %v", err)
	}
	if len(raws) != 1 {
		t.Fatalf("got %d raws, want 1 after the retry succeeded", len(raws))
	}
	if len(waited) != 1 || waited[0] != 7*time.Second {
		t.Fatalf("waited %v, want exactly the server's Retry-After of 7s", waited)
	}
}

// A wait is capped so a mistaken or hostile header cannot wedge the source's
// ingest goroutine.
func TestRetryAfterIsCapped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "99999")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	var waited []time.Duration
	c := NewConnector(Config{
		Name: "s", BaseURL: srv.URL, MaxRetries: 1, Now: func() time.Time { return fixedNow },
		Sleep: func(_ context.Context, d time.Duration) error { waited = append(waited, d); return nil },
	})
	_, _ = c.Fetch(context.Background())
	if len(waited) != 1 || waited[0] != MaxRetryWait {
		t.Fatalf("waited %v, want it capped at %v", waited, MaxRetryWait)
	}
}

// Retries are bounded: a permanently rate-limited store fails rather than
// looping forever.
func TestRetriesAreBounded(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	c := NewConnector(Config{
		Name: "s", BaseURL: srv.URL, MaxRetries: 2, Now: func() time.Time { return fixedNow },
		Sleep: func(context.Context, time.Duration) error { return nil },
	})
	if _, err := c.Fetch(context.Background()); !errorsIs(err, ErrRateLimited) {
		t.Fatalf("err = %v, want ErrRateLimited after exhausting retries", err)
	}
	if hits != 3 { // initial + 2 retries
		t.Fatalf("made %d attempts, want 3 (initial + MaxRetries)", hits)
	}
}

// Non-rate-limit errors are NOT retried -- retrying a 404 just delays the same
// answer.
func TestNonRateLimitErrorsAreNotRetried(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	c := NewConnector(Config{
		Name: "s", BaseURL: srv.URL, Now: func() time.Time { return fixedNow },
		Sleep: func(context.Context, time.Duration) error { t.Fatal("must not sleep on a 404"); return nil },
	})
	if _, err := c.Fetch(context.Background()); err == nil {
		t.Fatal("want an error")
	}
	if hits != 1 {
		t.Fatalf("made %d attempts on a 404, want 1", hits)
	}
}

// THE COMPLETENESS CONTRACT: callers must not draw absence conclusions from a
// partial fetch, so the connector has to report which kind it was.
func TestFetchCompleteReportsTruncation(t *testing.T) {
	full := `{"products":[{"id":1,"title":"D","handle":"d","product_type":"Hard Drives > 8TB > 3.5","variants":[{"id":2,"price":"10.00","available":true}]},{"id":3,"title":"E","handle":"e","product_type":"Hard Drives > 8TB > 3.5","variants":[{"id":4,"price":"11.00","available":true}]}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(full)) // always full -> never ends
	}))
	defer srv.Close()
	c := NewConnector(Config{Name: "s", BaseURL: srv.URL, Limit: 2, MaxPages: 2, PageDelay: -1, Now: func() time.Time { return fixedNow }})
	if _, err := c.Fetch(context.Background()); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if c.FetchComplete() {
		t.Fatal("a fetch stopped by the page cap must report INCOMPLETE")
	}
	// And a catalogue that ends reports complete.
	c2 := NewConnector(Config{Name: "s", BaseURL: srv.URL, Limit: 5, MaxPages: 2, Now: func() time.Time { return fixedNow }})
	if _, err := c2.Fetch(context.Background()); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if !c2.FetchComplete() {
		t.Fatal("a short final page means the catalogue ended: must report COMPLETE")
	}
}

// The store's own list price travels as compare_at_cents only when the variant
// is on sale (compare_at above price). Stores send a string, a number or null;
// none of them may fail the page.
func TestCompareAtPriceOnlyWhenOnSale(t *testing.T) {
	body := `{"products":[
	 {"id":1,"title":"Summer Whites Trio","handle":"a","variants":[{"id":11,"price":"178.50","compare_at_price":"210.00","available":true}]},
	 {"id":2,"title":"Moscato","handle":"b","variants":[{"id":21,"price":"25.00","compare_at_price":null,"available":true}]},
	 {"id":3,"title":"Numeric","handle":"c","variants":[{"id":31,"price":"10.00","compare_at_price":12.5,"available":true}]},
	 {"id":4,"title":"Not a sale","handle":"d","variants":[{"id":41,"price":"30.00","compare_at_price":"20.00","available":true}]}
	]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p := r.URL.Query().Get("page"); p != "" && p != "1" {
			_, _ = w.Write([]byte(`{"products":[]}`))
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	raws, err := NewConnector(Config{Name: "s", BaseURL: srv.URL, MaxRetries: -1}).Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	got := map[string]string{}
	for _, r := range raws {
		got[r.Title] = r.Aspects["compare_at_cents"]
	}
	want := map[string]string{"Summer Whites Trio": "21000", "Moscato": "", "Numeric": "1250", "Not a sale": ""}
	for title, w := range want {
		if got[title] != w {
			t.Errorf("%s: compare_at_cents = %q, want %q", title, got[title], w)
		}
	}
}

// published_at travels as a UTC date: a recent one is a new-release signal.
func TestPublishedAtIsADateAspect(t *testing.T) {
	raws := mustFetch(t, Config{BaseURL: "https://serverpartdeals.com", FixturePath: fixture})
	var found bool
	for _, r := range raws {
		if strings.HasPrefix(r.Title, "Western Digital Ultrastar DC HC580 WUH722422AL5204") {
			found = true
			// 2026-07-07T16:44:10-04:00 is 20:44 UTC the same day.
			if r.Aspects["published_at"] != "2026-07-07" {
				t.Fatalf("published_at %q, want 2026-07-07", r.Aspects["published_at"])
			}
		}
	}
	if !found {
		t.Fatal("fixture product missing")
	}
}
