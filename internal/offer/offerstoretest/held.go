package offerstoretest

import (
	"context"
	"testing"
	"time"

	"github.com/leftathome/nagus/internal/offer"
)

const holdFor = 90 * 24 * time.Hour

func runHeld(t *testing.T, newStore NewStore) {
	t.Run("HeldBeforePurge", func(t *testing.T) { heldBeforePurge(t, newStore(t)) })
	t.Run("HeldStartPriceIsFirst", func(t *testing.T) { heldStartPrice(t, newStore(t)) })
	t.Run("HeldForgotten", func(t *testing.T) { heldForgotten(t, newStore(t)) })
	t.Run("HeldRenewed", func(t *testing.T) { heldRenewed(t, newStore(t)) })
	t.Run("HeldProduct", func(t *testing.T) { heldProduct(t, newStore(t)) })
	t.Run("HeldUnknownPriceFilledLater", func(t *testing.T) { heldUnknownPrice(t, newStore(t)) })
	t.Run("HeldPriceAndCurrencyTogether", func(t *testing.T) { heldCurrency(t, newStore(t)) })
	t.Run("HeldEndChanges", func(t *testing.T) { heldEndChanges(t, newStore(t)) })
	t.Run("HeldOnlyWhenAsked", func(t *testing.T) { heldOnlyWhenAsked(t, newStore(t)) })
	t.Run("HeldMatchKeys", func(t *testing.T) { heldMatchKeys(t, newStore(t)) })
}

// A held listing keeps the codes and capacity its text stated, so it can be
// matched after the title is purged. Vetted keys beat unvetted ones; a poll
// whose text states nothing erases nothing.
func heldMatchKeys(t *testing.T, s offer.Store) {
	at := T0
	poll := func(title string, h offer.ProductHint) offer.MatchKeys {
		t.Helper()
		at = at.Add(time.Hour)
		o := Offer("ebay:ebay", "k", 100, at)
		o.Title, o.ProductHint = title, h
		put(t, s, o)
		retain(t, s, hold6h(), at)
		return heldRows(t, s)["k"].Keys
	}
	want := func(step string, got offer.MatchKeys, code, tb string, vetted bool) {
		t.Helper()
		if len(got.Codes) != 1 || got.Codes[0] != code || got.CapacityTB != tb || got.Vetted != vetted {
			t.Errorf("%s: keys = %+v, want [%s] %q vetted=%v", step, got, code, tb, vetted)
		}
	}
	want("title", poll("Seagate ST16000NM001G 16TB", offer.ProductHint{}), "ST16000NM001G", "16", false)
	want("title changed", poll("Seagate ST18000NM000J 18TB", offer.ProductHint{}), "ST18000NM000J", "18", false)
	vetted := offer.ProductHint{Text: "Seagate ST18000NM000J 18TB", Vetted: true}
	want("vetted hint", poll("Seagate ST18000NM000J 18TB", vetted), "ST18000NM000J", "18", true)
	want("unvetted after vetted", poll("Seagate ST20000NM007D 20TB", offer.ProductHint{}), "ST18000NM000J", "18", true)
	want("nothing stated", poll("A drive", offer.ProductHint{}), "ST18000NM000J", "18", true)
	if n := retain(t, s, hold6h(), at.Add(7*time.Hour)); n != 1 {
		t.Fatalf("purged %d, want 1", n)
	}
	want("after the purge", heldRows(t, s)["k"].Keys, "ST18000NM000J", "18", true)
}

func retain(t *testing.T, s offer.Store, r offer.Retention, now time.Time) int {
	t.Helper()
	n, err := s.ApplyRetention(context.Background(), "ebay:ebay", r, now)
	if err != nil {
		t.Fatalf("ApplyRetention: %v", err)
	}
	return n
}

func heldRows(t *testing.T, s offer.Store) map[string]offer.Held {
	t.Helper()
	hs, ok := s.(offer.HeldStore)
	if !ok {
		t.Fatal("store does not implement offer.HeldStore")
	}
	rows, err := hs.HeldListings(context.Background(), "ebay:ebay")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]offer.Held{}
	for _, h := range rows {
		out[h.SourceKey] = h
	}
	return out
}

func hold6h() offer.Retention {
	return offer.Retention{Policy: offer.Purge, Window: 6 * time.Hour, HoldFor: holdFor}
}

func heldBeforePurge(t *testing.T, s offer.Store) {
	old := Offer("ebay:ebay", "old", 100, T0)
	old.Condition = "Used"
	put(t, s, old)
	put(t, s, Offer("ebay:ebay", "live", 200, T2))
	put(t, s, Offer("shopify:x", "other", 300, T0))
	if n := retain(t, s, hold6h(), T2); n != 1 {
		t.Fatalf("purged %d, want 1", n)
	}
	rows := heldRows(t, s)
	want := offer.Held{SourceID: "ebay:ebay", SourceKey: "old", StartPriceCents: 100, Currency: old.Currency, Condition: "Used", FirstSeen: T0, LastSeen: T0, HeldAt: T2}
	h := rows["old"]
	if h.SourceID != want.SourceID || h.StartPriceCents != want.StartPriceCents || h.Currency != want.Currency || h.Condition != want.Condition ||
		!h.FirstSeen.Equal(want.FirstSeen) || !h.LastSeen.Equal(want.LastSeen) || !h.EndsAt.IsZero() || !h.HeldAt.Equal(want.HeldAt) {
		t.Errorf("held = %+v, want %+v", h, want)
	}
	if _, ok := rows["live"]; !ok || len(rows) != 2 {
		t.Errorf("held %d rows (%v), want old and live", len(rows), rows)
	}
	all, err := s.(offer.HeldStore).HeldListings(context.Background(), "")
	if err != nil || len(all) != 2 {
		t.Errorf("all held = %d err=%v, want 2: another source must not be held", len(all), err)
	}
}

func heldStartPrice(t *testing.T, s offer.Store) {
	put(t, s, Offer("ebay:ebay", "k", 1000, T0))
	put(t, s, Offer("ebay:ebay", "k", 700, T1))
	retain(t, s, hold6h(), T1)
	// The history behind the start price is gone now; a later pass must not
	// replace it with the current price.
	put(t, s, Offer("ebay:ebay", "k", 500, T2))
	retain(t, s, hold6h(), T2.Add(48*time.Hour))
	if h := heldRows(t, s)["k"]; h.StartPriceCents != 1000 {
		t.Errorf("start price = %d, want the first recorded, 1000", h.StartPriceCents)
	}
}

func heldForgotten(t *testing.T, s offer.Store) {
	end := T0.Add(time.Hour)
	auction := Offer("ebay:ebay", "auction", 100, T0)
	auction.EndsAt = end
	put(t, s, auction)
	gone := Offer("ebay:ebay", "longgone", 100, T0)
	gone.EndsAt = T0.Add(-48 * time.Hour)
	put(t, s, gone)
	put(t, s, Offer("ebay:ebay", "fixed", 100, T0))

	retain(t, s, hold6h(), T0)
	if rows := heldRows(t, s); len(rows) != 2 {
		t.Fatalf("held %v, want auction and fixed: one that ended days ago is not held", rows)
	} else if !rows["auction"].EndsAt.Equal(end) {
		t.Errorf("auction ends_at = %v, want %v", rows["auction"].EndsAt, end)
	}
	retain(t, s, hold6h(), end.Add(offer.HeldEndedGrace))
	if _, ok := heldRows(t, s)["auction"]; !ok {
		t.Error("auction forgotten before its grace ended")
	}
	retain(t, s, hold6h(), end.Add(offer.HeldEndedGrace+time.Second))
	if rows := heldRows(t, s); len(rows) != 1 {
		t.Errorf("held %v, want only fixed", rows)
	}
	retain(t, s, hold6h(), T0.Add(holdFor))
	if len(heldRows(t, s)) != 1 {
		t.Error("fixed-price listing forgotten early")
	}
	retain(t, s, hold6h(), T0.Add(holdFor+time.Second))
	if len(heldRows(t, s)) != 0 {
		t.Error("fixed-price listing kept past HoldFor")
	}
}

func heldRenewed(t *testing.T, s offer.Store) {
	put(t, s, Offer("ebay:ebay", "k", 100, T0))
	retain(t, s, hold6h(), T0)
	retain(t, s, hold6h(), T0.Add(time.Hour)) // not seen again: no renewal
	if h := heldRows(t, s)["k"]; !h.HeldAt.Equal(T0) {
		t.Errorf("held_at = %v, want %v", h.HeldAt, T0)
	}
	again := T0.Add(2 * time.Hour)
	put(t, s, Offer("ebay:ebay", "k", 100, again))
	retain(t, s, hold6h(), again)
	if h := heldRows(t, s)["k"]; !h.HeldAt.Equal(again) || !h.LastSeen.Equal(again) || !h.FirstSeen.Equal(T0) {
		t.Errorf("held = %+v, want renewed at %v, first seen %v", h, again, T0)
	}
}

func heldOnlyWhenAsked(t *testing.T, s offer.Store) {
	put(t, s, Offer("ebay:ebay", "k", 100, T0))
	retain(t, s, offer.Retention{Policy: offer.RetainFull, HistoryWindow: time.Hour, HoldFor: holdFor}, T2)
	retain(t, s, offer.Retention{Policy: offer.Purge, Window: 6 * time.Hour}, T2)
	if rows := heldRows(t, s); len(rows) != 0 {
		t.Errorf("held %v, want nothing", rows)
	}
}

// The product is what attributes a sale. It is taken when the listing is held,
// filled in when quark answers later, updated when it changes, and kept when
// the match is lost or the offer purged.
func heldProduct(t *testing.T, s offer.Store) {
	ctx := context.Background()
	o := Offer("ebay:ebay", "k", 100, T0)
	o.ProductHint = offer.ProductHint{Text: "ST16000NM001G", Vetted: true}
	put(t, s, o)
	id := offer.DeterministicID("ebay:ebay", "k")
	resolve := func(state offer.ResolutionState, product string) {
		t.Helper()
		ok, err := s.RecordResolution(ctx, id, o.ProductHint.Fingerprint(), offer.Resolution{State: state, ProductID: product, At: T0})
		if err != nil || !ok {
			t.Fatalf("RecordResolution: ok=%v err=%v", ok, err)
		}
	}
	check := func(step, want string) {
		t.Helper()
		retain(t, s, hold6h(), T0)
		if got := heldRows(t, s)["k"].ProductID; got != want {
			t.Errorf("%s: product = %q, want %q", step, got, want)
		}
	}
	check("unresolved", "")
	resolve(offer.ResolutionResolved, "p1")
	check("resolved after it was held", "p1")
	resolve(offer.ResolutionResolved, "p2")
	check("resolved to another product", "p2")
	resolve(offer.ResolutionRefused, "")
	check("match lost", "p2")
	if n := retain(t, s, hold6h(), T0.Add(7*time.Hour)); n != 1 {
		t.Fatalf("purged %d, want 1", n)
	}
	if got := heldRows(t, s)["k"].ProductID; got != "p2" {
		t.Errorf("after the purge: product = %q, want p2", got)
	}
}

// Price 0 is unknown: the first RECORDED price is the first known one.
func heldUnknownPrice(t *testing.T, s offer.Store) {
	o := Offer("ebay:ebay", "k", 0, T0)
	o.Currency = ""
	put(t, s, o)
	retain(t, s, hold6h(), T0)
	put(t, s, Offer("ebay:ebay", "k", 900, T0.Add(time.Hour)))
	retain(t, s, hold6h(), T0.Add(time.Hour))
	if h := heldRows(t, s)["k"]; h.StartPriceCents != 900 || h.Currency != "USD" {
		t.Errorf("held %d %q, want 900 USD", h.StartPriceCents, h.Currency)
	}
}

// The start price carries the currency it was observed in.
func heldCurrency(t *testing.T, s offer.Store) {
	put(t, s, Offer("ebay:ebay", "k", 1000, T0))
	next := Offer("ebay:ebay", "k", 800, T0.Add(time.Hour))
	next.Currency = "CAD"
	put(t, s, next)
	retain(t, s, hold6h(), T0.Add(time.Hour))
	if h := heldRows(t, s)["k"]; h.StartPriceCents != 1000 || h.Currency != "USD" {
		t.Errorf("held %d %q, want 1000 USD", h.StartPriceCents, h.Currency)
	}
}

// A poll that omits the end does not erase a known one; a moved end is taken;
// an end newly stated as long past forgets the listing.
func heldEndChanges(t *testing.T, s offer.Store) {
	at, step := T0, time.Hour
	poll := func(end time.Time) {
		t.Helper()
		at = at.Add(step)
		o := Offer("ebay:ebay", "k", 100, at)
		o.EndsAt = end
		put(t, s, o)
		retain(t, s, hold6h(), at)
	}
	end := T0.Add(100 * time.Hour)
	poll(end)
	poll(time.Time{})
	if h := heldRows(t, s)["k"]; !h.EndsAt.Equal(end) {
		t.Errorf("end = %v after a poll without one, want %v kept", h.EndsAt, end)
	}
	poll(end.Add(time.Hour))
	if h := heldRows(t, s)["k"]; !h.EndsAt.Equal(end.Add(time.Hour)) {
		t.Errorf("end = %v, want the moved one", h.EndsAt)
	}
	poll(T0.Add(-48 * time.Hour))
	if rows := heldRows(t, s); len(rows) != 0 {
		t.Errorf("held %v, want it forgotten: it ended two days ago", rows)
	}
}
