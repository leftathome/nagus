package pgoffer

import (
	"context"
	"testing"
	"time"

	"github.com/leftathome/nagus/internal/offer"
	"github.com/leftathome/nagus/internal/pgtest"
)

func heldFixture(t *testing.T) (context.Context, *Store, offer.Retention, time.Time) {
	t.Helper()
	dsn := pgtest.DSN(t, "pgoffer_held")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	s, err := New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if _, err := s.pool.Exec(ctx, `DELETE FROM offers; DELETE FROM offer_price_history; DELETE FROM held_listings`); err != nil {
		t.Fatal(err)
	}
	t0 := time.Unix(1_750_000_000, 0).UTC()
	if err := s.Put(ctx, offer.Offer{SourceID: "ebay:ebay", SourceKey: "k", PriceCents: 1000, Currency: "USD", LastSeen: t0}); err != nil {
		t.Fatal(err)
	}
	return ctx, s, offer.Retention{Policy: offer.Purge, Window: 6 * time.Hour, HoldFor: 90 * 24 * time.Hour}, t0.Add(24 * time.Hour)
}

// A quark answer committing while the purge waits must reach the held row: the
// offer it belongs to is about to be deleted. The purge locks its offers before
// it holds them.
func TestHoldSeesAResolutionThatCommittedWhileThePurgeWaited(t *testing.T) {
	ctx, s, r, now := heldFixture(t)
	res, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Rollback(context.Background()) }()
	if _, err := res.Exec(ctx, `UPDATE offers SET product_id = 'p1', resolution_state = 'resolved'`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := s.ApplyRetention(ctx, "ebay:ebay", r, now); done <- err }()
	for waiting := false; !waiting; time.Sleep(10 * time.Millisecond) {
		if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if err := res.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	held, err := s.HeldListings(ctx, "")
	if err != nil || len(held) != 1 || held[0].ProductID != "p1" {
		t.Fatalf("held = %+v err=%v, want product p1", held, err)
	}
}

// If holding fails, nothing is purged.
func TestFailedHoldPurgesNothing(t *testing.T) {
	ctx, s, r, now := heldFixture(t)
	if _, err := s.pool.Exec(ctx, `ALTER TABLE held_listings RENAME TO held_away`); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = s.pool.Exec(context.Background(), `ALTER TABLE held_away RENAME TO held_listings`) }()
	if n, err := s.ApplyRetention(ctx, "ebay:ebay", r, now); err == nil || n != 0 {
		t.Fatalf("ApplyRetention = %d, %v; want an error and nothing purged", n, err)
	}
	var offers, history int
	if err := s.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM offers), (SELECT count(*) FROM offer_price_history)`).Scan(&offers, &history); err != nil {
		t.Fatal(err)
	}
	if offers != 1 || history != 1 {
		t.Fatalf("offers=%d history=%d, want 1 and 1", offers, history)
	}
}

// What may outlive the purge is exactly these columns: no text, link or seller.
func TestHeldColumns(t *testing.T) {
	ctx, s, _, _ := heldFixture(t)
	var got string
	if err := s.pool.QueryRow(ctx, `SELECT string_agg(column_name, ' ' ORDER BY column_name) FROM information_schema.columns WHERE table_name = 'held_listings' AND table_schema = 'public'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := "capacity_tb condition currency ends_at_ns first_seen_ns held_at_ns last_seen_ns match_codes match_vetted product_id source_id source_key start_price_cents"; got != want {
		t.Errorf("columns = %q, want %q", got, want)
	}
}

// Opening the store forgets what no retention pass will (its source may be
// gone), and only that.
func TestOpenForgetsExpiredHolds(t *testing.T) {
	ctx, s, _, _ := heldFixture(t)
	now := time.Now()
	for key, at := range map[string][2]time.Time{
		"too-old":  {now.Add(-offer.MaxHold - time.Hour), {}},
		"ended":    {now, now.Add(-offer.HeldEndedGrace - time.Hour)},
		"kept":     {now.Add(-offer.MaxHold + time.Hour), {}},
		"in-grace": {now, now.Add(-offer.HeldEndedGrace + time.Hour)},
	} {
		if _, err := s.pool.Exec(ctx, `INSERT INTO held_listings VALUES ('gone:gone', $1, 1, 'USD', '', 1, 1, $2, $3, '')`, key, nsOrZero(at[1]), at[0].UnixNano()); err != nil {
			t.Fatal(err)
		}
	}
	again, err := New(ctx, s.pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	held, err := again.HeldListings(ctx, "gone:gone")
	if err != nil || len(held) != 2 || held[0].SourceKey != "in-grace" || held[1].SourceKey != "kept" {
		t.Fatalf("held = %+v err=%v, want in-grace and kept", held, err)
	}
}
