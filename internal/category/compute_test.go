package category

import (
	"context"
	"testing"

	"github.com/leftathome/nagus/internal/listing"
	"github.com/leftathome/nagus/internal/offer"
	"github.com/leftathome/nagus/internal/store"
)

type fakeConn struct{ raws []listing.Raw }

func (fakeConn) SourceID() string                                { return "shop" }
func (f *fakeConn) Fetch(context.Context) ([]listing.Raw, error) { return f.raws, nil }

// A listing that loses its price must stop surfacing at the old one: the
// extractor's no_price skip deletes the stored copy.
func TestComputeIngesterRemovesAListingThatLosesItsPrice(t *testing.T) {
	st := store.NewMemoryStore()
	conn := &fakeConn{raws: []listing.Raw{{SourceID: "shop", SourceKey: "1", Title: "Raspberry Pi 5 8GB", PriceCents: 8000, Currency: "USD"}}}
	ing, err := NewComputeIngester(conn, ComputeDeps{Store: st})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if res, err := ing.Ingest(ctx); err != nil || res.Stored != 1 {
		t.Fatalf("priced ingest: %+v %v", res, err)
	}
	id := offer.DeterministicID("shop", "1")
	if _, ok, _ := st.Get(ctx, id); !ok {
		t.Fatal("priced listing not stored")
	}
	conn.raws[0].PriceCents = 0
	res, err := ing.Ingest(ctx)
	if err != nil || res.Stored != 0 || len(res.Skips) != 1 {
		t.Fatalf("unpriced re-ingest: %+v %v", res, err)
	}
	if _, ok, _ := st.Get(ctx, id); ok {
		t.Fatal("the stale priced copy is still stored")
	}
	surf := NewComputeSurface(ComputeDeps{Store: st})
	got, err := surf.Surface(ctx, store.Query{Category: "compute"})
	if err != nil || len(got.Items) != 0 {
		t.Fatalf("surface after price loss: %d items, %v", len(got.Items), err)
	}
}

func TestComputeIngesterRefusesAnUnknownDefaultCondition(t *testing.T) {
	if _, err := NewComputeIngester(&fakeConn{}, ComputeDeps{Store: store.NewMemoryStore(), DefaultCondition: "mint"}); err == nil {
		t.Fatal("want an error")
	}
}
