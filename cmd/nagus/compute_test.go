package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/leftathome/nagus/internal/pipeline"
	"github.com/leftathome/nagus/internal/store"
	valcompute "github.com/leftathome/nagus/internal/valuation/compute"
)

// computeRun loads a run config with one compute source on the fixture store,
// ingests it into a memory store and returns the ingest result and a server
// over the configured surface -- the path a deployment takes, with only the
// network (the Shopify fetch) replaced by a fixture file.
func computeRun(t *testing.T, categoryJSON string) (pipeline.IngestResult, *server) {
	t.Helper()
	fixture, err := filepath.Abs("testdata/compute_products.json")
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	body := `{"sources":[{"name":"minipc-store","category":"compute","type":"shopify","baseUrl":"https://minipc.example.test",
	  "fixture":` + quote(fixture) + `,"defaultCondition":"new","intervalMinutes":60}],
	  "categories":{"compute":` + categoryJSON + `}}`
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	rc, err := LoadRunConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadRunConfig: %v", err)
	}
	st := store.NewMemoryStore()
	o := categoryOpts{computeTally: &valcompute.Tally{}}
	ing, err := buildIngester(rc.Sources[0], rc.Categories["compute"], st, o)
	if err != nil {
		t.Fatalf("buildIngester: %v", err)
	}
	res, err := ing.Ingest(context.Background())
	if err != nil {
		t.Fatalf("Ingest: %v", err)
	}
	surf, err := buildSurface("compute", rc.Categories["compute"], st, o)
	if err != nil {
		t.Fatalf("buildSurface: %v", err)
	}
	return res, &server{
		ingesters: []*pipeline.Ingester{ing}, surfaces: map[string]*pipeline.Surface{"compute": surf},
		store: st, defaultCategory: "compute", serveUngatedText: true, computeTally: o.computeTally,
	}
}

func quote(s string) string { b, _ := json.Marshal(s); return string(b) }

func TestComputeEndToEndFixtureSourceToSearch(t *testing.T) {
	res, srv := computeRun(t, `{}`)

	if res.Fetched != 7 || res.Stored != 4 || len(res.Skips) != 3 {
		t.Fatalf("fetched=%d stored=%d skips=%d, want 7/4/3: %+v", res.Fetched, res.Stored, len(res.Skips), res.Skips)
	}
	if got := skipReasons(res.Skips); got != " reasons=accessory:1,laptop:1,lot:1" {
		t.Fatalf("skip reasons = %q", got)
	}

	rec := do(t, srv, http.MethodGet, "/search?category=compute")
	if rec.Code != http.StatusOK {
		t.Fatalf("/search = %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Items []searchRow `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Items) != 4 {
		t.Fatalf("search returned %d items, want 4: %s", len(out.Items), rec.Body.String())
	}
	byKey := map[string]searchRow{}
	for _, r := range out.Items {
		// Unscored in slice 1: every row is a candidate with no verdict.
		if r.Verdict != "unknown-no-reference" {
			t.Errorf("%s verdict = %q, want unknown-no-reference", r.Title, r.Verdict)
		}
		byKey[r.Details["model_key"]+"|"+r.Details["ram_gb"]+"|"+r.Details["storage_gb"]] = r
	}
	sff := byKey["Beelink SER5 Ryzen 5 5600U|16|500"]
	if sff.Condition != "new" || sff.Details["discount_pct"] != "18" || sff.Details["compute_class"] != "sff" ||
		sff.Details["storage_kind"] != "ssd" || sff.Details["listing_format"] != "fixed" {
		t.Errorf("beelink 16/500 row = %+v", sff)
	}
	if r := byKey["Beelink SER5 Ryzen 5 5600U|32|1000"]; r.PriceCents != 44900 || r.Details["discount_pct"] != "" {
		t.Errorf("beelink 32/1000 row = %+v", r)
	}
	// The listing states Refurbished, which beats the source's default of new.
	if r := byKey["M920q i5-8500T|16|256"]; r.Condition != "refurb" || r.Details["nvme_slots"] != "" {
		t.Errorf("m920q row = %+v", r)
	}
	if r := byKey["Raspberry Pi 5 8GB|8|0"]; r.Condition != "new" || r.Details["compute_class"] != "sbc" || r.Details["nvme_slots"] != "0" {
		t.Errorf("pi5 row = %+v", r)
	}
}

func TestComputeBudgetFilter(t *testing.T) {
	_, srv := computeRun(t, `{"budgetCents":20000}`)
	rec := do(t, srv, http.MethodGet, "/search?category=compute")
	var out struct {
		Items []searchRow `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Items) != 2 {
		t.Fatalf("under $200: %d items, want the M920q and the Pi: %s", len(out.Items), rec.Body.String())
	}
}

func TestComputeSourceConfigErrors(t *testing.T) {
	st := store.NewMemoryStore()
	fixture := "testdata/compute_products.json"
	base := SourceConfig{Name: "s", Category: "compute", Type: "shopify", Fixture: fixture, BaseURL: "https://x.test"}
	for _, c := range []struct {
		name, want string
		mut        func(*SourceConfig)
	}{
		{"unknown defaultCondition", `"mint" is not one of`, func(s *SourceConfig) { s.DefaultCondition = "mint" }},
		{"ebay without a query", "needs a query", func(s *SourceConfig) { s.Type = "ebay"; s.EbayCategories = []string{"Mini PCs"} }},
		{"ebay without categories", "needs ebayCategories", func(s *SourceConfig) { s.Type = "ebay"; s.Query = "m920q" }},
		{"categories on a hdd source", "compute sources only", func(s *SourceConfig) { s.Category, s.Type, s.EbayCategories = "hdd", "ebay", []string{"x"} }},
		{"default on a non-compute source", "compute sources only", func(s *SourceConfig) { s.Category, s.DefaultCondition = "hdd", "new" }},
	} {
		s := base
		c.mut(&s)
		if _, err := buildIngester(s, CategoryConfig{}, st, categoryOpts{}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want it to contain %q", c.name, err, c.want)
		}
	}
}

// Compute attributes are closed enums, numbers or table names, so they are the
// part of a row an ungated source may still serve.
func TestComputeAttributesAreExposureConstrained(t *testing.T) {
	attrs := map[string]string{"compute_class": "sff", "model_key": "M920q i5-8500T", "ram_gb": "16", "bundle": "true", "title": "x"}
	got := constrainedAttrs(attrs)
	if len(got) != 4 || got["title"] != "" || got["model_key"] == "" {
		t.Fatalf("constrainedAttrs = %v", got)
	}
	if d := rowDetails(attrs); d["compute_class"] != "sff" || d["ram_gb"] != "16" {
		t.Fatalf("rowDetails = %v", d)
	}
}

// The surface pass behind /search feeds nagus_compute_items on /metrics, and
// every unscored row says why in its rationale (the fixture is one store, so no
// key has the two sources a verdict needs).
func TestComputeOutcomeMetricAfterSearch(t *testing.T) {
	_, srv := computeRun(t, `{}`)
	if body := do(t, srv, http.MethodGet, "/metrics").Body.String(); strings.Contains(body, "nagus_compute_items") {
		t.Fatal("gauge exported before any pass")
	}
	do(t, srv, http.MethodGet, "/search?category=compute")
	body := do(t, srv, http.MethodGet, "/metrics").Body.String()
	for _, w := range []string{
		`nagus_compute_items{class="sff",outcome="below_min_sources"} 3`,
		`nagus_compute_items{class="sbc",outcome="below_min_sources"} 1`,
		`nagus_compute_items{class="sff",outcome="scored"} 0`,
	} {
		if !strings.Contains(body, w) {
			t.Errorf("/metrics lacks %s", w)
		}
	}
	// Every considered item is counted under exactly one outcome.
	sum := 0
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "nagus_compute_items{") {
			n, err := strconv.Atoi(line[strings.LastIndex(line, " ")+1:])
			if err != nil {
				t.Fatal(err)
			}
			sum += n
		}
	}
	if sum != 4 {
		t.Errorf("outcomes sum to %d, want the 4 stored items", sum)
	}
}

func TestComputeScoreConfigLoads(t *testing.T) {
	load := func(cat string) error {
		p := filepath.Join(t.TempDir(), "c.json")
		body := `{"sources":[],"categories":{"compute":` + cat + `}}`
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadRunConfig(p)
		return err
	}
	if err := load(`{"conditionFactors":{"new":1.5},"ramCentsPerGB":{"sff":250},"storageCentsPerGB":{"hdd":2},"minReferenceSamples":7}`); err != nil {
		t.Fatalf("valid score config: %v", err)
	}
	for _, bad := range []string{`{"conditionFactors":{"mint":1}}`, `{"conditionFactors":{"new":0}}`, `{"minReferenceSamples":1}`, `{"ramCentsPerGB":{"mac":1}}`} {
		if err := load(bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	cc := CategoryConfig{ConditionFactors: map[string]float64{"new": 1.5}, MinReferenceSamples: 7}
	got := cc.computeScore()
	if got.ConditionFactors["new"] != 1.5 || got.ConditionFactors["used"] != 1 || got.MinSamples != 7 || got.RAMCentsPerGB["sff"] != 200 {
		t.Errorf("computeScore = %+v: want the override with the other defaults kept", got)
	}
}
