package shopify

import (
	"testing"

	"github.com/leftathome/nagus/internal/sanitize"
)

// nagus-0z07: handles with TM/R signs made the URL policy drop the link
// (bad_bytes). The handle is one percent-encoded path segment instead.
func TestProductURLEncodesHandleAsOneSegment(t *testing.T) {
	const base = "https://www.gmktec.com"
	pol := sanitize.URLPolicy{Hosts: []string{"www.gmktec.com"}}
	cases := []struct {
		name, handle, want string
		kept               bool
	}{
		{"plain", "evo-x2", base + "/products/evo-x2", true},
		{"tm", "amd-ryzen\u2122-ai-max-395-evo-x2-ai-mini-pc", base + "/products/amd-ryzen%E2%84%A2-ai-max-395-evo-x2-ai-mini-pc", true},
		{"registered", "gmktec-nucbox-g5-mini-pc-intel\u00ae-alder-lake-n97", base + "/products/gmktec-nucbox-g5-mini-pc-intel%C2%AE-alder-lake-n97", true},
		{"slash", "a/../../admin", base + "/products/a%2F..%2F..%2Fadmin", true},
		{"dotdot", "..", base + "/products/..", true},
		{"control", "a\x00b\nc", base + "/products/a%00b%0Ac", true},
		{"space", "a b", base + "/products/a%20b", true},
		{"empty", "", base, true},
	}
	c := NewConnector(Config{Name: "gmktec", BaseURL: base})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := c.productURL(tc.handle)
			if got != tc.want {
				t.Fatalf("productURL(%q) = %q, want %q", tc.handle, got, tc.want)
			}
			kept, reason := pol.Check(got)
			if (kept != "") != tc.kept {
				t.Fatalf("policy kept=%v reason=%q for %q", kept != "", reason, got)
			}
		})
	}
	// The policy itself is unchanged: raw non-ASCII is still rejected.
	if _, r := pol.Check(base + "/products/ryzen\u2122"); r != sanitize.URLBadBytes {
		t.Fatalf("raw non-ASCII reason = %q, want bad_bytes", r)
	}
}
