// Package sourceterms is the ONE place that says what a source's terms forbid.
// It is fixed in code, by source identity, with no configuration switch: one
// gitops line must not be able to undo a licence or terms-of-service ruling.
//
//   - eBay (API License s.9.5, nagus-onw): never feeds a price reference.
//   - serverpartdeals (ToS s.13, owner ruling 2026-12-24, nagus-03bk): only
//     temporary caching. TRANSIENT: its offers may be surfaced while live, but
//     never feed a reference, keep no price history, and are deleted when the
//     offer is withdrawn or expires.
//
// Every price reference (hdd, compute, a future parts reference) must ask
// ReferenceExclusion before it admits a sample.
package sourceterms

import (
	"net/url"
	"strings"
)

// Reasons ReferenceExclusion returns.
const (
	ExcludedEbay      = "ebay"
	ExcludedTransient = "transient"
)

// ReferenceExclusion says why a listing may not feed a price reference, or ""
// when it may. listingURL may be empty (a link the URL policy dropped).
func ReferenceExclusion(sourceID, listingURL string) string {
	switch {
	case sourceID == "ebay" || strings.HasPrefix(sourceID, "ebay:"):
		return ExcludedEbay
	case Transient(sourceID, listingURL):
		return ExcludedTransient
	}
	return ""
}

// Transient reports whether a source's terms allow only temporary caching. It
// matches the store HOST (of a listing link or a source's baseUrl) or the
// source id. Rows that carry no link (offer summaries) rely on the id alone, so
// cmd/nagus refuses to start a source on a transient host whose id does not
// match here: a renamed source cannot escape.
func Transient(sourceID, rawURL string) bool {
	// "shopify:serverpartdeals" and "shopify:serverpartdeals-servers".
	if strings.HasPrefix(strings.ToLower(sourceID), "shopify:serverpartdeals") {
		return true
	}
	if rawURL == "" {
		return false
	}
	if !strings.Contains(rawURL, "//") {
		rawURL = "//" + rawURL
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	h := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	return h == "serverpartdeals.com" || strings.HasSuffix(h, ".serverpartdeals.com")
}
