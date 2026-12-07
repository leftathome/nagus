package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/leftathome/nagus/internal/category"
	"github.com/leftathome/nagus/internal/connector/ebay"
	"github.com/leftathome/nagus/internal/listing"
	"github.com/leftathome/nagus/internal/pipeline"
	"github.com/leftathome/nagus/internal/store"
	"github.com/leftathome/nagus/internal/watch"
)

func newTestServer(t *testing.T) *server {
	t.Helper()
	st := store.NewMemoryStore()
	conn := ebay.NewConnector(ebay.Config{FixturePath: "../../internal/connector/ebay/testdata/browse_search.json"})
	ref := category.StaticReference{CentsPerTB: map[string]int64{"new": 1900, "refurb": 1400, "used": 1150}}
	deps := category.HDDDeps{Store: st, Reference: ref}
	// A Surface only reads; seed the store via an Ingester (same conn instance so
	// its budget stats back the /metrics assertions).
	ing := category.NewHDDIngester(conn, deps)
	if _, err := ing.Ingest(context.Background()); err != nil {
		t.Fatalf("seed ingest: %v", err)
	}
	return &server{
		ingesters:       []*pipeline.Ingester{ing},
		surfaces:        map[string]*pipeline.Surface{"hdd": category.NewHDDSurface(deps)},
		store:           st,
		defaultCategory: "hdd",
		// The fixture runs without glovebox (Passthrough), as local
		// development does: tests of everything but the exposure rule opt in
		// to its text (nagus-rgf; exposure_test.go tests the rule itself).
		serveUngatedText: true,
	}
}

func TestServeMetrics(t *testing.T) {
	srv := newTestServer(t)
	rec := do(t, srv, http.MethodGet, "/metrics")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	// Fixture-mode ingest makes no API calls, so the whole budget is unspent.
	for _, want := range []string{
		`nagus_ebay_api_calls_budget{source="ebay"} 5000`,
		`nagus_ebay_api_calls_used{source="ebay"} 0`,
		`nagus_ebay_api_calls_remaining{source="ebay"} 5000`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("/metrics body missing %q; got:\n%s", want, body)
		}
	}
}

func TestHandleSearchAbsentCategoryMultiRequires400(t *testing.T) {
	srv := &server{surfaces: map[string]*pipeline.Surface{"hdd": {}, "land": {}}, store: store.NewMemoryStore()}
	req := httptest.NewRequest(http.MethodGet, "/search", nil)
	rec := httptest.NewRecorder()
	srv.handleSearch(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("code=%d want 400 (ambiguous category)", rec.Code)
	}
}

func TestHandleSearchUnknownCategory400(t *testing.T) {
	srv := &server{surfaces: map[string]*pipeline.Surface{"hdd": {}}, store: store.NewMemoryStore()}
	req := httptest.NewRequest(http.MethodGet, "/search?category=ghost", nil)
	rec := httptest.NewRecorder()
	srv.handleSearch(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("code=%d want 400 (unknown category)", rec.Code)
	}
}

func do(t *testing.T, srv *server, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.routes().ServeHTTP(rec, httptest.NewRequest(method, target, nil))
	return rec
}

func TestServeHealthz(t *testing.T) {
	rec := do(t, newTestServer(t), http.MethodGet, "/healthz")
	if rec.Code != http.StatusOK || rec.Body.String() != "ok" {
		t.Fatalf("/healthz = %d %q", rec.Code, rec.Body.String())
	}
}

func TestServeSearchRanked(t *testing.T) {
	rec := do(t, newTestServer(t), http.MethodGet, "/search")
	if rec.Code != http.StatusOK {
		t.Fatalf("/search status = %d", rec.Code)
	}
	var body struct {
		Matched  int         `json:"matched"`
		Filtered int         `json:"filtered"`
		Items    []searchRow `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Matched != 3 || body.Filtered != 3 || len(body.Items) != 3 {
		t.Fatalf("matched=%d filtered=%d items=%d, want 3/3/3", body.Matched, body.Filtered, len(body.Items))
	}
	if body.Items[0].Verdict != "great" || body.Items[0].Condition != "used" {
		t.Fatalf("top item = {verdict=%s cond=%s}, want great/used", body.Items[0].Verdict, body.Items[0].Condition)
	}
	// Read-only surface: the untrusted title is returned as a data string.
	if body.Items[0].Title == "" {
		t.Fatal("expected the title carried as data")
	}
}

func TestServeSearchLimit(t *testing.T) {
	rec := do(t, newTestServer(t), http.MethodGet, "/search?limit=1")
	var body struct {
		Items []searchRow `json:"items"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if len(body.Items) != 1 {
		t.Fatalf("limit=1 returned %d items", len(body.Items))
	}
}

func TestServeGetItem(t *testing.T) {
	srv := newTestServer(t)
	// First find a real id via /search.
	rec := do(t, srv, http.MethodGet, "/search?limit=1")
	var body struct {
		Items []searchRow `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || len(body.Items) != 1 {
		t.Fatalf("search seed failed: %v items=%d", err, len(body.Items))
	}
	id := body.Items[0].ID

	got := do(t, srv, http.MethodGet, "/item?id="+id)
	if got.Code != http.StatusOK {
		t.Fatalf("/item?id=%s status = %d", id, got.Code)
	}
	var it map[string]any
	if err := json.Unmarshal(got.Body.Bytes(), &it); err != nil {
		t.Fatalf("decode item: %v", err)
	}
	if it["id"] != id {
		t.Fatalf("get_item returned id %v, want %s", it["id"], id)
	}
}

func TestServeGetItemNotFoundAndBadRequest(t *testing.T) {
	srv := newTestServer(t)
	if rec := do(t, srv, http.MethodGet, "/item?id=does-not-exist"); rec.Code != http.StatusNotFound {
		t.Fatalf("missing id status = %d, want 404", rec.Code)
	}
	if rec := do(t, srv, http.MethodGet, "/item"); rec.Code != http.StatusBadRequest {
		t.Fatalf("no id status = %d, want 400", rec.Code)
	}
}

func TestServeWatches(t *testing.T) {
	srv := newTestServer(t)
	srv.watches = watch.Config{Watches: []watch.Watch{
		{Name: "big-hdd", Category: "hdd", StrongVerdicts: []string{"great"}, Audience: "steve"},
	}}
	rec := do(t, srv, http.MethodGet, "/watches")
	if rec.Code != http.StatusOK {
		t.Fatalf("/watches status = %d", rec.Code)
	}
	var body struct {
		Watches []struct {
			Name           string      `json:"name"`
			Audience       string      `json:"audience"`
			CandidateCount int         `json:"candidate_count"`
			StrongCount    int         `json:"strong_count"`
			Candidates     []searchRow `json:"candidates"`
			Strong         []searchRow `json:"strong"`
		} `json:"watches"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Watches) != 1 {
		t.Fatalf("want 1 watch, got %d", len(body.Watches))
	}
	w0 := body.Watches[0]
	// Fixture: 3 hdd items survive the capacity floor; only the used drive is
	// "great", so it is the single strong match (ping); all 3 are candidates.
	if w0.Name != "big-hdd" || w0.Audience != "steve" {
		t.Fatalf("watch meta = {%s,%s}, want {big-hdd,steve}", w0.Name, w0.Audience)
	}
	if w0.CandidateCount != 3 || len(w0.Candidates) != 3 {
		t.Fatalf("candidate_count=%d len=%d, want 3", w0.CandidateCount, len(w0.Candidates))
	}
	if w0.StrongCount != 1 || len(w0.Strong) != 1 || w0.Strong[0].Verdict != "great" {
		t.Fatalf("strong = %d %v, want 1 great", w0.StrongCount, w0.Strong)
	}
}

func TestServeWatchesReadOnly(t *testing.T) {
	if rec := do(t, newTestServer(t), http.MethodPost, "/watches"); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /watches = %d, want 405", rec.Code)
	}
}

// fakeErrConnector is a listing.Connector whose Fetch always fails, used to
// prove ingest failure isolation: one source erroring must not affect another.
type fakeErrConnector struct{ id string }

func (f fakeErrConnector) SourceID() string { return f.id }
func (f fakeErrConnector) Fetch(context.Context) ([]listing.Raw, error) {
	return nil, errors.New("fake connector: fetch failed")
}

func TestIngestOnceSourceIsolatesFailures(t *testing.T) {
	st := store.NewMemoryStore()
	ref := category.StaticReference{CentsPerTB: map[string]int64{"new": 1900, "refurb": 1400, "used": 1150}}
	deps := category.HDDDeps{Store: st, Reference: ref}

	goodConn := ebay.NewConnector(ebay.Config{FixturePath: "../../internal/connector/ebay/testdata/browse_search.json"})
	good := category.NewHDDIngester(goodConn, deps)
	bad := category.NewHDDIngester(fakeErrConnector{id: "bad-source"}, deps)

	ctx := context.Background()
	ingestOnceSource(ctx, good)
	ingestOnceSource(ctx, bad) // must not panic or prevent the good source's items

	items, err := st.Search(ctx, store.Query{Category: "hdd"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(items) == 0 {
		t.Fatal("good source did not store despite bad source failing")
	}
}

func TestServeReadOnlyRejectsWrites(t *testing.T) {
	srv := newTestServer(t)
	// The surface is eyes-not-hands: non-GET is refused.
	if rec := do(t, srv, http.MethodPost, "/search"); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /search status = %d, want 405", rec.Code)
	}
	if rec := do(t, srv, http.MethodDelete, "/item?id=x"); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE /item status = %d, want 405", rec.Code)
	}
}
