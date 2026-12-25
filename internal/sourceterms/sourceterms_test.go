package sourceterms

import "testing"

func TestReferenceExclusion(t *testing.T) {
	for _, c := range []struct{ id, url, want string }{
		{"ebay", "", ExcludedEbay},
		{"ebay:drives", "https://www.ebay.com/itm/1", ExcludedEbay},
		{"shopify:serverpartdeals", "", ExcludedTransient},
		{"shopify:serverpartdeals-servers", "", ExcludedTransient},
		{"shopify:renamed", "https://serverpartdeals.com/products/x", ExcludedTransient},
		{"shopify:renamed", "https://www.ServerPartDeals.com./products/x", ExcludedTransient},
		{"", "serverpartdeals.com", ExcludedTransient},
		{"shopify:renamed", "", ""},
		{"shopify:waterpanther", "https://waterpanther.com/products/x", ""},
		{"shopify:x", "https://notserverpartdeals.com/x", ""},
		{"shopify:x", "https://serverpartdeals.com.evil.example/x", ""},
		{"ebayish", "", ""},
	} {
		if got := ReferenceExclusion(c.id, c.url); got != c.want {
			t.Errorf("ReferenceExclusion(%q, %q) = %q, want %q", c.id, c.url, got, c.want)
		}
	}
}
