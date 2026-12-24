package offerstoretest

import (
	"context"
	"testing"
	"time"

	"github.com/leftathome/nagus/internal/offer"
)

// Transient sources (sourceterms, nagus-03bk): no price history and nothing
// over time is kept or served.

func runTransient(t *testing.T, newStore NewStore) {
	t.Helper()
	t.Run("TransientKeepsNoHistory", func(t *testing.T) { transientKeepsNoHistory(t, newStore(t)) })
	t.Run("TransientClearsStoredHistory", func(t *testing.T) { transientClearsStoredHistory(t, newStore(t)) })
}

func assertForgotten(t *testing.T, s offer.Store, id string, price int64) {
	t.Helper()
	ctx := context.Background()
	got, ok, err := s.Get(ctx, id)
	if err != nil || !ok {
		t.Fatalf("Get = %v, %v", ok, err)
	}
	if got.PriceCents != price || got.LastSeen.IsZero() {
		t.Fatalf("current price/last_seen = %d/%v, want %d and set", got.PriceCents, got.LastSeen, price)
	}
	if !got.FirstSeen.IsZero() || !got.PriceChangedAt.IsZero() || got.MinPriceSeen != 0 || got.PreviousPriceCents != 0 {
		t.Fatalf("kept history: first=%v changed=%v min=%d previous=%d", got.FirstSeen, got.PriceChangedAt, got.MinPriceSeen, got.PreviousPriceCents)
	}
	sums, err := s.Summaries(ctx, []string{id})
	if err != nil {
		t.Fatal(err)
	}
	if sm := sums[id]; !sm.FirstSeen.IsZero() || !sm.PriceChangedAt.IsZero() || sm.MinPriceSeen != 0 || sm.PreviousPriceCents != 0 || sm.PriceDropped() {
		t.Fatalf("summary serves history: %+v", sm)
	}
	h, err := s.PriceHistory(ctx, []string{id}, time.Time{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(h[id]) != 0 {
		t.Fatalf("price history = %v, want none", h[id])
	}
}

func transientKeepsNoHistory(t *testing.T, s offer.Store) {
	o := Offer("shopify:serverpartdeals", "a", 1000, T0)
	put(t, s, o)
	o.PriceCents, o.LastSeen = 800, T1
	put(t, s, o)
	assertForgotten(t, s, offer.DeterministicID(o.SourceID, o.SourceKey), 800)
}

// Rows written before the rule (here: under an id the rule did not match) lose
// their history on the next Put, matched by the listing's host.
func transientClearsStoredHistory(t *testing.T, s offer.Store) {
	o := Offer("shopify:renamed", "a", 1000, T0)
	put(t, s, o)
	o.PriceCents, o.LastSeen = 800, T1
	put(t, s, o)
	id := offer.DeterministicID(o.SourceID, o.SourceKey)
	if h, err := s.PriceHistory(context.Background(), []string{id}, time.Time{}, 0); err != nil || len(h[id]) != 2 {
		t.Fatalf("setup: history = %v, %v; want 2 points", h[id], err)
	}
	o.SourceURL, o.LastSeen = "https://serverpartdeals.com/products/a", T2
	put(t, s, o)
	got, _, err := s.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if !got.FirstSeen.IsZero() || got.MinPriceSeen != 0 || got.PreviousPriceCents != 0 || !got.PriceChangedAt.IsZero() {
		t.Fatalf("kept history: %+v", got)
	}
	if h, err := s.PriceHistory(context.Background(), []string{id}, time.Time{}, 0); err != nil || len(h[id]) != 0 {
		t.Fatalf("history = %v, %v; want none", h[id], err)
	}
}
