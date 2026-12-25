package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/leftathome/nagus/internal/connector/ebay"
	"github.com/leftathome/nagus/internal/connector/shopify"
	"github.com/leftathome/nagus/internal/item"
	"github.com/leftathome/nagus/internal/offer"
	"github.com/leftathome/nagus/internal/pipeline"
	"github.com/leftathome/nagus/internal/sourceterms"
	"github.com/leftathome/nagus/internal/store"
)

// The first pass after deploy (nagus-03bk): a transient source's withdrawn
// offer and item are deleted with counts logged, and its live rows carry no
// history.
func TestTransientSourceRetentionAndRows(t *testing.T) {
	ctx := context.Background()
	st, offers := store.NewMemoryStore(), offer.NewMemoryStore()
	var logs []string
	o := categoryOpts{offers: offers, logf: func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }}

	s, cc := exampleSource(t, "serverpartdeals-servers", "compute_spd_servers_products.json")
	ing, err := buildIngester(s, cc, st, o)
	if err != nil {
		t.Fatal(err)
	}
	src, old := ing.SourceID(), time.Now().Add(-30*24*time.Hour)
	gone := offer.Offer{SourceID: src, SourceKey: "gone", PriceCents: 100, LastSeen: old, Status: offer.StatusExpired}
	if err := offers.Put(ctx, gone); err != nil {
		t.Fatal(err)
	}
	goneID := offer.DeterministicID(src, "gone")
	if err := st.Put(ctx, item.Item{ID: goneID, SourceID: src, SourceKey: "gone", SourceURL: s.BaseURL, Title: "gone", Category: "compute", Class: item.ClassDurable, SeenAt: old}); err != nil {
		t.Fatal(err)
	}
	if _, err := ing.Ingest(ctx); err != nil {
		t.Fatal(err)
	}

	if _, ok, _ := offers.Get(ctx, goneID); ok {
		t.Error("withdrawn offer was kept")
	}
	if _, ok, _ := st.Get(ctx, goneID); ok {
		t.Error("withdrawn item was kept")
	}
	all := strings.Join(logs, "\n")
	for _, want := range []string{"purged 1 " + src + " offers", "purged 1 stale " + src + " items"} {
		if !strings.Contains(all, want) {
			t.Errorf("log lacks %q:\n%s", want, all)
		}
	}

	live, err := offers.Query(ctx, offer.Query{SourceID: src})
	if err != nil || len(live) == 0 {
		t.Fatalf("live = %d, %v", len(live), err)
	}
	srv := &server{offers: offers, sourcePolicies: buildSourcePolicies([]SourceConfig{s}, []*pipeline.Ingester{ing})}
	row := srv.withOffers(ctx, []searchRow{{ID: live[0].ID}}, nil)[0].OfferTiming
	if row == nil || row.LastSeenAt == "" || row.OfferStatus != "active" || row.ExpiresAt == "" {
		t.Fatalf("row = %+v, want last_seen, status and expiry", row)
	}
	if row.FirstSeenAt != "" || row.PriceChangedAt != "" || row.LowestPriceCents != 0 || row.AtLowestPrice != nil || row.PreviousPriceCents != 0 {
		t.Fatalf("row serves history: %+v", row)
	}
	sums, err := offers.Summaries(ctx, []string{live[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	sm := sums[live[0].ID]
	if why := newReasons(&sm, old, true); why != nil {
		t.Fatalf("new_deals reasons = %v, want none", why)
	}
	pts := []offer.PricePoint{{ObservedAt: time.Now(), PriceCents: 1}}
	if got := srv.servableHistory(src, pts, time.Now()); len(got) != 0 {
		t.Fatalf("servableHistory = %v, want none", got)
	}
}

// legacyHistory reports history stored before the rule, which no Put can
// create for a transient source any more.
type legacyHistory struct{ *offer.MemoryStore }

func (l legacyHistory) PriceHistory(_ context.Context, ids []string, _ time.Time, _ int) (map[string][]offer.PricePoint, error) {
	out := map[string][]offer.PricePoint{}
	for _, id := range ids {
		out[id] = []offer.PricePoint{{}, {}}
	}
	return out, nil
}

func TestTransientCleanupIsLoggedWithCounts(t *testing.T) {
	offers := legacyHistory{offer.NewMemoryStore()}
	var logs []string
	s, cc := exampleSource(t, "serverpartdeals-servers", "compute_spd_servers_products.json")
	ing, err := buildIngester(s, cc, store.NewMemoryStore(), categoryOpts{
		offers: offers,
		logf:   func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) },
	})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := ing.Ingest(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	// The first pass had nothing stored yet; the second sees the four offers.
	if all := strings.Join(logs, "\n"); !strings.Contains(all, "4 stored offers, 0 with price-history fields and 8 price points to drop") {
		t.Fatalf("no cleanup count:\n%s", all)
	}
}

// Both prod sources get the purge policy, and a name or type that would hide
// the store from the read path is refused at startup.
func TestTransientSourceConfig(t *testing.T) {
	for _, s := range []SourceConfig{
		{Name: "serverpartdeals", Type: "shopify", Category: "hdd", BaseURL: "https://serverpartdeals.com", IntervalMinutes: 60},
		{Name: "serverpartdeals-servers", Type: "shopify", Category: "compute", BaseURL: "https://serverpartdeals.com", IntervalMinutes: 180},
	} {
		stale, ret, expire := retentionForSource(s)
		if ret.Policy != offer.Purge || ret.Window != expire || stale != expire || ret.Holds() {
			t.Errorf("%s: stale=%v ret=%+v expire=%v", s.Name, stale, ret, expire)
		}
		if _, err := buildIngester(s, CategoryConfig{}, store.NewMemoryStore(), categoryOpts{}); err != nil {
			t.Errorf("%s: %v", s.Name, err)
		}
		s.Name = "spd"
		if _, err := buildIngester(s, CategoryConfig{}, store.NewMemoryStore(), categoryOpts{}); err == nil {
			t.Errorf("renamed source on %s was accepted", s.BaseURL)
		}
	}
}

// The rule spells source ids as literals; pin them to the connectors'.
func TestSourceTermsMatchConnectorIDs(t *testing.T) {
	for id, want := range map[string]string{
		ebay.SourceID:                         sourceterms.ExcludedEbay,
		shopify.SourceID + ":serverpartdeals": sourceterms.ExcludedTransient,
	} {
		if got := sourceterms.ReferenceExclusion(id, ""); got != want {
			t.Errorf("ReferenceExclusion(%q) = %q, want %q", id, got, want)
		}
	}
}
