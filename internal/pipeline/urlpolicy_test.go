package pipeline

import (
	"context"
	"testing"
	"time"

	"github.com/leftathome/nagus/internal/listing"
	"github.com/leftathome/nagus/internal/offer"
	"github.com/leftathome/nagus/internal/sanitize"
	"github.com/leftathome/nagus/internal/store"
)

// nagus-7i2: a link that fails the source's URL policy reaches neither the
// offer nor the item; the listing is kept without it, and the drop is counted.
func TestIngestDropsLinksThatFailTheURLPolicy(t *testing.T) {
	now := time.Unix(1_750_000_000, 0).UTC()
	l := func(key, link string) listing.Raw {
		return listing.Raw{SourceID: "shopify:x", SourceKey: key, SourceURL: link, Title: "Drive " + key, PriceCents: 1000, Currency: "USD", SeenAt: now}
	}
	conn := idConnector{id: "shopify:x", raws: []listing.Raw{
		l("good", "https://shop.example.com/products/good"),
		l("foreign", "https://evil.example.org/products/foreign"),
		l("hostile", "javascript:alert(1)"),
		l("none", ""),
	}}
	for _, evaluating := range []bool{true, false} {
		items, offers := store.NewMemoryStore(), offer.NewMemoryStore()
		var logged []string
		ing := &Ingester{
			Connector: conn, Offers: offers, Now: func() time.Time { return now },
			URLPolicy: &sanitize.URLPolicy{Hosts: []string{"shop.example.com"}},
			Logf:      func(f string, a ...any) { logged = append(logged, f) },
		}
		if evaluating {
			ing.Sanitizer, ing.Extractor, ing.Store = sanitize.Passthrough{}, fakeExtractor{}, items
		}
		res, err := ing.Ingest(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if res.URLsDropped != 2 || res.OffersRecorded != 4 {
			t.Fatalf("evaluating=%v: URLsDropped=%d OffersRecorded=%d, want 2 and 4", evaluating, res.URLsDropped, res.OffersRecorded)
		}
		if d := ing.URLDrops(); d[sanitize.URLForeignHost] != 1 || d[sanitize.URLNotHTTPS] != 1 {
			t.Fatalf("URLDrops = %v", d)
		}
		if len(logged) == 0 {
			t.Fatal("a pass that dropped links must log it")
		}
		want := map[string]string{"good": "https://shop.example.com/products/good", "foreign": "", "hostile": "", "none": ""}
		for key, link := range want {
			o, ok, err := offers.Get(context.Background(), offer.DeterministicID("shopify:x", key))
			if err != nil || !ok {
				t.Fatalf("offer %s: %v %v", key, ok, err)
			}
			if o.SourceURL != link {
				t.Errorf("evaluating=%v: offer %s link %q, want %q", evaluating, key, o.SourceURL, link)
			}
			if !evaluating {
				continue
			}
			it, ok, err := items.Get(context.Background(), key)
			if err != nil || !ok {
				t.Fatalf("item %s: %v %v (the listing must be kept)", key, ok, err)
			}
			if it.SourceURL != link {
				t.Errorf("item %s link %q, want %q", key, it.SourceURL, link)
			}
		}
		if ing.GatesText() != evaluating {
			t.Errorf("GatesText() = %v for evaluating=%v", ing.GatesText(), evaluating)
		}
		if ing.VetsText() {
			t.Error("VetsText() with the Passthrough (or no sanitizer) must be false: it scans nothing")
		}
	}
}
