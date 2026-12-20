package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/leftathome/nagus/internal/offer"
	"github.com/leftathome/nagus/internal/pipeline"
	"github.com/leftathome/nagus/internal/store"
)

// The compute fixtures here are SYNTHETIC (hand-made in the shape of
// compute_products.json): the live feeds answered 429 when slice 4 was built.
// Live contents are unverified; see nagus-63r3.

// exampleSource loads docs/examples/config.compute.json through the real
// loader and returns the named source with its fixture swapped in for the
// network.
func exampleSource(t *testing.T, name, fixture string) (SourceConfig, CategoryConfig) {
	t.Helper()
	rc, err := LoadRunConfig("../../docs/examples/config.compute.json")
	if err != nil {
		t.Fatalf("LoadRunConfig: %v", err)
	}
	for _, s := range rc.Sources {
		if s.Name == name {
			s.Fixture = filepath.Join("testdata", fixture)
			return s, rc.Categories[s.Category]
		}
	}
	t.Fatalf("no source %q in the example config", name)
	return SourceConfig{}, CategoryConfig{}
}

func TestComputeShopifyExampleSources(t *testing.T) {
	for _, c := range []struct {
		src, fixture, wantReasons string
		fetched, stored           int
	}{
		{"beelink", "compute_beelink_products.json", " reasons=accessory:1,lot:1", 5, 3},
		{"serverpartdeals-servers", "compute_spd_servers_products.json", " reasons=accessory:1,storage_appliance:1", 4, 2},
	} {
		s, cc := exampleSource(t, c.src, c.fixture)
		ing, err := buildIngester(s, cc, store.NewMemoryStore(), categoryOpts{})
		if err != nil {
			t.Fatalf("%s: buildIngester: %v", c.src, err)
		}
		res, err := ing.Ingest(context.Background())
		if err != nil {
			t.Fatalf("%s: Ingest: %v", c.src, err)
		}
		t.Logf("%s: fetched=%d stored=%d skips=%s", c.src, res.Fetched, res.Stored, skipReasons(res.Skips))
		if res.Fetched != c.fetched || res.Stored != c.stored || skipReasons(res.Skips) != c.wantReasons {
			t.Errorf("%s: fetched=%d stored=%d reasons=%q, want %d/%d/%q", c.src, res.Fetched, res.Stored, skipReasons(res.Skips), c.fetched, c.stored, c.wantReasons)
		}
	}
}

// A second source on serverpartdeals' host must not expire, purge or shadow the
// hdd source's offers: the source id is shopify:<name>, so each is its own.
func TestServerpartdealsComputeSourceLeavesHDDOffersAlone(t *testing.T) {
	st, offers := store.NewMemoryStore(), offer.NewMemoryStore()
	o := categoryOpts{offers: offers}
	t0 := time.Now()

	// The servers collection is served over HTTP (not a fixture): only a real
	// walk reports a complete fetch, and expiry requires one.
	servers, err := os.ReadFile("testdata/compute_spd_servers_products.json")
	if err != nil {
		t.Fatal(err)
	}
	body := servers
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		if r.URL.Query().Get("page") > "1" {
			_, _ = w.Write([]byte(`{"products":[]}`))
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	build := func(name, fixture string, at time.Time) *pipeline.Ingester {
		s, cc := exampleSource(t, name, fixture)
		if fixture == "" {
			s.Fixture, s.BaseURL = "", srv.URL
		}
		ing, err := buildIngester(s, cc, st, o)
		if err != nil {
			t.Fatal(err)
		}
		ing.Now = func() time.Time { return at }
		return ing
	}
	if _, err := build("serverpartdeals", "compute_spd_hdd_products.json", t0).Ingest(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := build("serverpartdeals-servers", "", t0).Ingest(context.Background()); err != nil {
		t.Fatal(err)
	}
	if path != "/collections/enterprise-data-center-server/products.json" {
		t.Fatalf("servers source requested %q, want its configured collection", path)
	}
	live := func(src string) int {
		l, err := offers.Query(context.Background(), offer.Query{SourceID: src})
		if err != nil {
			t.Fatal(err)
		}
		return len(l)
	}
	if h, c := live("shopify:serverpartdeals"), live("shopify:serverpartdeals-servers"); h != 2 || c != 4 {
		t.Fatalf("live offers hdd=%d compute=%d, want 2/4", h, c)
	}

	// A complete walk long after (30 days on the ingester's clock; the offers'
	// LastSeen comes from the connector's real clock, so all four are past the
	// expiry cutoff): the servers source's offers expire, the hdd source's do
	// not. An EMPTY collection would be treated as incomplete, so serve one
	// product to keep the walk complete.
	var doc struct {
		Products []json.RawMessage `json:"products"`
	}
	if err := json.Unmarshal(servers, &doc); err != nil {
		t.Fatal(err)
	}
	body, _ = json.Marshal(map[string]any{"products": doc.Products[:1]})
	res, err := build("serverpartdeals-servers", "", t0.Add(30*24*time.Hour)).Ingest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.OffersExpired != 4 {
		t.Fatalf("servers source expired %d offers, want its own 4", res.OffersExpired)
	}
	if h := live("shopify:serverpartdeals"); h != 2 {
		t.Fatalf("hdd source has %d live offers after the servers source expired, want 2", h)
	}
}
