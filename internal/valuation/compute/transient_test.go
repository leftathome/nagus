package compute

import (
	"testing"

	"github.com/leftathome/nagus/internal/item"
)

// Transient and eBay items never enter the compute reference (nagus-03bk).
func TestBuildExcludesTransientSources(t *testing.T) {
	mk := func(id, source, url string) item.Item {
		return item.Item{
			ID: id, SourceID: source, SourceURL: url, PriceCents: 10000, Currency: "USD", Condition: "used",
			Attributes: map[string]string{"model_key": "k", "listing_format": "fixed", "compute_class": "sbc"},
		}
	}
	ix := Build(DefaultConfig(), []item.Item{
		mk("ok", "shopify:beelink", "https://bee-link.com/x"),
		mk("id", "shopify:serverpartdeals-servers", ""),
		mk("host", "shopify:renamed", "https://serverpartdeals.com/products/x"),
		mk("ebay", "ebay", ""),
	})
	if _, n, _ := ix.reference("k", variantGroup{}); n != 1 {
		t.Fatalf("samples = %d, want only the beelink one", n)
	}
	if ix.excluded["transient"] != 2 || ix.excluded["ebay"] != 1 {
		t.Fatalf("excluded = %v", ix.excluded)
	}
}
