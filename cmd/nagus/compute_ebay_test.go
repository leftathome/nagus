package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/leftathome/nagus/internal/pipeline"
	"github.com/leftathome/nagus/internal/store"
	valcompute "github.com/leftathome/nagus/internal/valuation/compute"
)

// fakeEbay stands in for api.ebay.com: token, taxonomy and search. It records
// every search query string and counts every call.
type fakeEbay struct {
	*httptest.Server
	mu       sync.Mutex
	searches []string
	calls    int
}

func newFakeEbay(t *testing.T) *fakeEbay {
	t.Helper()
	f := &fakeEbay{}
	mux := http.NewServeMux()
	count := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			f.calls++
			f.mu.Unlock()
			h(w, r)
		}
	}
	mux.HandleFunc("/oauth", count(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"access_token":"tok","expires_in":7200,"token_type":"Bearer"}`)
	}))
	mux.HandleFunc("/commerce/taxonomy/v1/category_tree/0/get_category_suggestions", count(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.URL.Query().Get("q"), "Mini PCs") {
			fmt.Fprint(w, `{"categorySuggestions":[{"category":{"categoryId":"179","categoryName":"Mini PCs"}}]}`)
			return
		}
		fmt.Fprint(w, `{"categorySuggestions":[]}`)
	}))
	mux.HandleFunc("/buy/browse/v1/item_summary/search", count(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.searches = append(f.searches, r.URL.RawQuery)
		f.mu.Unlock()
		fmt.Fprint(w, `{"total":1,"itemSummaries":[{"itemId":"v1|1|0","title":"Lenovo ThinkCentre M920q Tiny i5-8500T 16GB 256GB NVMe","conditionId":"2500","itemWebUrl":"https://www.ebay.com/itm/1","price":{"value":"60.00","currency":"USD"}}]}`)
	}))
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

func (f *fakeEbay) opts(budgets *ebayBudgets) categoryOpts {
	return categoryOpts{
		ebayClientID: "cid", ebaySecret: "sec", ebayBudgets: budgets,
		ebayBaseURL: f.URL, ebayOAuthURL: f.URL + "/oauth", http: f.Client(), computeTally: &valcompute.Tally{},
	}
}

func ebayComputeSource(name string, cats ...string) SourceConfig {
	return SourceConfig{Name: name, Category: "compute", Type: "ebay", Query: "m920q", EbayCategories: cats}
}

func TestEbayComputeSourceSearchCarriesResolvedIDAndFilter(t *testing.T) {
	f := newFakeEbay(t)
	ing, err := buildIngester(ebayComputeSource("e1", "Mini PCs"), CategoryConfig{}, store.NewMemoryStore(), f.opts(&ebayBudgets{}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ing.Ingest(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.searches) != 1 {
		t.Fatalf("%d searches", len(f.searches))
	}
	for _, w := range []string{"category_ids=179", "q=m920q", "FIXED_PRICE", "conditionIds"} {
		if !strings.Contains(f.searches[0], w) {
			t.Errorf("search %q lacks %s", f.searches[0], w)
		}
	}
	if strings.Contains(f.searches[0], "7000") {
		t.Errorf("search asks for the parts condition: %s", f.searches[0])
	}
}

func TestEbayComputeUnknownCategoryFailsStartup(t *testing.T) {
	f := newFakeEbay(t)
	_, err := buildIngester(ebayComputeSource("e1", "Mini PCs", "No Such Category"), CategoryConfig{}, store.NewMemoryStore(), f.opts(&ebayBudgets{}))
	if err == nil || !strings.Contains(err.Error(), "No Such Category") {
		t.Fatalf("err = %v, want a startup error naming the category", err)
	}
	if len(f.searches) != 0 {
		t.Fatal("searched despite the unresolved category")
	}
}

func TestHddEbayRequestIsUnchanged(t *testing.T) {
	f := newFakeEbay(t)
	s := SourceConfig{Name: "hdd1", Category: "hdd", Type: "ebay"}
	ing, err := buildIngester(s, CategoryConfig{}, store.NewMemoryStore(), f.opts(&ebayBudgets{}))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = ing.Ingest(context.Background())
	if len(f.searches) != 1 || f.searches[0] != "limit=50&q=internal+hard+drive" {
		t.Fatalf("hdd request = %v, want exactly q and limit", f.searches)
	}
}

func TestEbaySourcesOnOneKeysetShareOneBudget(t *testing.T) {
	f := newFakeEbay(t)
	t.Setenv("NAGUS_EBAY_DAILY_BUDGET", "5")
	budgets := &ebayBudgets{}
	st := store.NewMemoryStore()
	// Each build spends token + taxonomy (2 calls, token not shared across
	// connectors): two builds = 4 of 5.
	var ings []*pipeline.Ingester
	for _, n := range []string{"a", "b"} {
		ing, err := buildIngester(ebayComputeSource(n, "Mini PCs"), CategoryConfig{}, st, f.opts(budgets))
		if err != nil {
			t.Fatal(err)
		}
		ings = append(ings, ing)
	}
	// a: token reused (cached), search = call 5 -> succeeds; b: needs a search,
	// the keyset is spent -> no call reaches eBay.
	if _, err := ings[0].Ingest(context.Background()); err != nil {
		t.Fatalf("a: %v", err)
	}
	if _, err := ings[1].Ingest(context.Background()); err == nil {
		t.Fatal("b ingested past the keyset's combined budget")
	}
	if f.calls != 5 || len(f.searches) != 1 {
		t.Fatalf("eBay saw %d calls and %d searches, want 5 and 1", f.calls, len(f.searches))
	}
	// A different keyset has its own budget.
	if budgets.forKey("other", 5) == budgets.forKey("cid", 5) {
		t.Fatal("two keysets share a budget")
	}
}

// Outermost path: a run config with two Shopify stores (5 comparables of one key
// between them) and an eBay compute source on the same key. The eBay listing is scored; it
// does not feed the reference, so each store listing, which needs 5 OTHER
// non-eBay comparables, still has only 4.
func TestEbayComputeItemsAreScoredButNotTheReference(t *testing.T) {
	dir := t.TempDir()
	var prods []string
	for i, price := range []int{110, 120, 130, 140, 150} {
		prods = append(prods, fmt.Sprintf(`{"id":%d,"title":"Lenovo ThinkCentre M920q Tiny i5-8500T 16GB 256GB NVMe","handle":"p-%d","body_html":"","vendor":"S","product_type":"Mini PC","tags":["Refurbished"],"published_at":"2026-12-01T00:00:00-05:00","variants":[{"id":%d,"title":"Default Title","price":"%d.00","compare_at_price":null,"sku":"S%d","available":true}]}`, i+1, i+1, i+100, price, i))
	}
	// Both stores' median is 130.
	shop, shop2 := filepath.Join(dir, "shop.json"), filepath.Join(dir, "shop2.json")
	for path, p := range map[string][]string{shop: {prods[0], prods[2], prods[4]}, shop2: {prods[1], prods[3]}} {
		if err := os.WriteFile(path, []byte(`{"products":[`+strings.Join(p, ",")+`]}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ebayFx := filepath.Join(dir, "ebay.json")
	if err := os.WriteFile(ebayFx, []byte(`{"total":1,"itemSummaries":[{"itemId":"v1|1|0","title":"Lenovo ThinkCentre M920q Tiny i5-8500T 16GB 256GB NVMe","conditionId":"2500","itemWebUrl":"https://www.ebay.com/itm/1","price":{"value":"60.00","currency":"USD"}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := `{"sources":[
	 {"name":"store","category":"compute","type":"shopify","baseUrl":"https://s.example.test","fixture":` + quote(shop) + `,"intervalMinutes":60},
	 {"name":"store2","category":"compute","type":"shopify","baseUrl":"https://s2.example.test","fixture":` + quote(shop2) + `,"intervalMinutes":60},
	 {"name":"m920q","category":"compute","type":"ebay","query":"m920q","ebayCategories":["Mini PCs"],"fixture":` + quote(ebayFx) + `,"intervalMinutes":30}],
	 "categories":{"compute":{}}}`
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	rc, err := LoadRunConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadRunConfig: %v", err)
	}
	st := store.NewMemoryStore()
	o := categoryOpts{computeTally: &valcompute.Tally{}}
	var ings []*pipeline.Ingester
	for _, s := range rc.Sources {
		ing, err := buildIngester(s, rc.Categories["compute"], st, o)
		if err != nil {
			t.Fatalf("buildIngester %s: %v", s.Name, err)
		}
		if _, err := ing.Ingest(context.Background()); err != nil {
			t.Fatal(err)
		}
		ings = append(ings, ing)
	}
	surf, err := buildSurface("compute", rc.Categories["compute"], st, o)
	if err != nil {
		t.Fatal(err)
	}
	srv := &server{
		ingesters: ings, surfaces: map[string]*pipeline.Surface{"compute": surf}, store: st,
		defaultCategory: "compute", serveUngatedText: true, computeTally: o.computeTally,
	}
	rec := do(t, srv, http.MethodGet, "/search?category=compute")
	var out struct {
		Items []searchRow `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Items) != 6 {
		t.Fatalf("%d items, want 6: %s", len(out.Items), rec.Body.String())
	}
	var scoredEbay, unrankedStore int
	for _, r := range out.Items {
		if r.PriceCents == 6000 {
			if r.Verdict != "great" {
				t.Errorf("ebay row verdict = %q, want great (60 vs a 130 reference)", r.Verdict)
			}
			scoredEbay++
		} else if r.Verdict == "unknown-no-reference" {
			unrankedStore++
		}
	}
	if scoredEbay != 1 || unrankedStore != 5 {
		t.Fatalf("scored ebay=%d unranked store=%d, want 1 and 5 (an eBay row fed the reference)", scoredEbay, unrankedStore)
	}
}
