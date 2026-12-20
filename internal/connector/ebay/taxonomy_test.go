package ebay

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func taxonomyServer(t *testing.T, searchURLs *[]string, calls *int32) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth-token", tokenOKHandler(t, new(int32)))
	mux.HandleFunc("/commerce/taxonomy/v1/category_tree/0/get_category_suggestions", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(calls, 1)
		w.Header().Set("Content-Type", "application/json")
		switch strings.ToLower(r.URL.Query().Get("q")) {
		case "mini pcs":
			_, _ = w.Write([]byte(`{"categorySuggestions":[{"category":{"categoryId":"179","categoryName":"Mini PCs"}},{"category":{"categoryId":"9","categoryName":"Mini PCs Accessories"}}]}`))
		default:
			_, _ = w.Write([]byte(`{"categorySuggestions":[{"category":{"categoryId":"1","categoryName":"Something Else"}}]}`))
		}
	})
	mux.HandleFunc("/buy/browse/v1/item_summary/search", func(w http.ResponseWriter, r *http.Request) {
		*searchURLs = append(*searchURLs, r.URL.RawQuery)
		searchOKHandler(t, testdataBytes(t), DefaultMarketplaceID)(w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestResolveCategoriesAndSearchCarriesTheIDs(t *testing.T) {
	var urls []string
	var tax int32
	srv := taxonomyServer(t, &urls, &tax)
	c := NewConnector(Config{
		ClientID: "id", ClientSecret: "s", Query: "m920q", BaseURL: srv.URL,
		OAuthURL: srv.URL + "/oauth-token", HTTPClient: srv.Client(), Now: fixedNow,
	})
	got, err := c.ResolveCategories(context.Background(), []string{"mini pcs"})
	if err != nil || len(got) != 1 || got[0].ID != "179" {
		t.Fatalf("resolve = %+v, %v: want only the exact-name match 179", got, err)
	}
	c.SetCategoryIDs([]string{"179", "11211"})
	if _, err := c.Fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(urls) != 1 || !strings.Contains(urls[0], "category_ids=179%2C11211") {
		t.Fatalf("search query = %v, want category_ids=179,11211", urls)
	}
	// A connector with no ids sends no category_ids (hdd's request).
	c2 := NewConnector(Config{
		ClientID: "id", ClientSecret: "s", Query: "q", BaseURL: srv.URL,
		OAuthURL: srv.URL + "/oauth-token", HTTPClient: srv.Client(), Now: fixedNow,
	})
	if _, err := c2.Fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(urls[1], "category_ids") {
		t.Fatalf("no ids configured but request has %s", urls[1])
	}
}

func TestResolveCategoriesUnknownNameIsAnError(t *testing.T) {
	var urls []string
	var tax int32
	srv := taxonomyServer(t, &urls, &tax)
	c := NewConnector(Config{
		ClientID: "id", ClientSecret: "s", BaseURL: srv.URL,
		OAuthURL: srv.URL + "/oauth-token", HTTPClient: srv.Client(), Now: fixedNow,
	})
	if _, err := c.ResolveCategories(context.Background(), []string{"Mini PCs", "Nonexistent"}); err == nil || !strings.Contains(err.Error(), `"Nonexistent" matches no eBay category`) {
		t.Fatalf("err = %v", err)
	}
	c = NewConnector(Config{
		ClientID: "id", ClientSecret: "s", MarketplaceID: "EBAY_GB", BaseURL: srv.URL,
		OAuthURL: srv.URL + "/oauth-token", HTTPClient: srv.Client(), Now: fixedNow,
	})
	if _, err := c.ResolveCategories(context.Background(), []string{"Mini PCs"}); err == nil {
		t.Fatal("a non-US marketplace resolved against the US tree")
	}
}

// Two connectors on one Budget stop at the COMBINED limit, and the taxonomy
// calls count against it.
func TestSharedBudgetIsCombined(t *testing.T) {
	var urls []string
	var tax int32
	srv := taxonomyServer(t, &urls, &tax)
	b := NewBudget(4, fixedNow)
	mk := func() *Connector {
		return NewConnector(Config{
			ClientID: "id", ClientSecret: "s", Query: "q", BaseURL: srv.URL,
			OAuthURL: srv.URL + "/oauth-token", HTTPClient: srv.Client(), Now: fixedNow, Budget: b,
		})
	}
	a, c := mk(), mk()
	// a: token + taxonomy = 2; a search = 3; c token = 4; c search is refused.
	if _, err := a.ResolveCategories(context.Background(), []string{"Mini PCs"}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Fetch(context.Background()); !errors.Is(err, ErrBudgetExhausted) {
		t.Fatalf("second connector Fetch = %v, want ErrBudgetExhausted", err)
	}
	if s := a.BudgetStats(); s.Used != 4 || c.BudgetStats().Used != 4 {
		t.Fatalf("stats a=%+v c=%+v, want both Used 4", s, c.BudgetStats())
	}
	if len(urls) != 1 {
		t.Fatalf("%d searches reached eBay, want 1", len(urls))
	}
}
