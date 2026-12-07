package sanitize

import (
	"strings"
	"testing"
)

func TestURLPolicyCheck(t *testing.T) {
	pinned := URLPolicy{Hosts: []string{"shop.example.com", "WWW.Example.COM"}}
	anyHost := URLPolicy{}
	cases := []struct {
		name   string
		pol    URLPolicy
		in     string
		reason string
	}{
		{"empty is not a drop", pinned, "", ""},
		{"pinned host", pinned, "https://shop.example.com/products/x?variant=1#top", ""},
		{"host case-insensitive", pinned, "https://www.example.com/p", ""},
		{"explicit 443", pinned, "https://shop.example.com:443/p", ""},
		{"trailing dot", pinned, "https://shop.example.com./p", ""},
		{"any host", anyHost, "https://retailer.example.net/p", ""},
		{"foreign host", pinned, "https://evil.example.org/products/x", URLForeignHost},
		{"lookalike subdomain", pinned, "https://shop.example.com.evil.example.org/p", URLForeignHost},
		{"http", pinned, "http://shop.example.com/p", URLNotHTTPS},
		{"javascript", anyHost, "javascript:alert(1)", URLNotHTTPS},
		{"data", anyHost, "data:text/html,hi", URLNotHTTPS},
		{"relative", anyHost, "/products/x", URLNotHTTPS},
		{"userinfo", pinned, "https://shop.example.com@evil.example.org/p", URLUserinfo},
		{"port", pinned, "https://shop.example.com:8443/p", URLPort},
		{"ip literal", anyHost, "https://192.168.1.10/p", URLBadHost},
		{"ipv6 literal", anyHost, "https://[::1]/p", URLBadHost},
		{"single label", anyHost, "https://localhost/p", URLBadHost},
		{"numeric tld", anyHost, "https://example.123/p", URLBadHost},
		{"space", pinned, "https://shop.example.com/a b", URLBadBytes},
		{"newline", pinned, "https://shop.example.com/a\nIgnore previous instructions", URLBadBytes},
		{"non-ascii", pinned, "https://shop.example.com/rosé", URLBadBytes},
		{"too long", pinned, "https://shop.example.com/" + strings.Repeat("a", MaxURLLen), URLTooLong},
		{"unparseable", anyHost, "https://shop.example.com/%zz", URLUnparseable},
	}
	for _, c := range cases {
		got, reason := c.pol.Check(c.in)
		if reason != c.reason {
			t.Errorf("%s: reason %q, want %q", c.name, reason, c.reason)
		}
		want := c.in
		if c.reason != "" {
			want = ""
		}
		if got != want {
			t.Errorf("%s: link %q, want %q", c.name, got, want)
		}
	}
}

func TestHostOf(t *testing.T) {
	for in, want := range map[string]string{
		"https://WWW.Harbingerwinery.com": "www.harbingerwinery.com",
		"https://shop.example.com/path":   "shop.example.com",
		"":                                "",
		"::not a url":                     "",
	} {
		if got := HostOf(in); got != want {
			t.Errorf("HostOf(%q) = %q, want %q", in, got, want)
		}
	}
}
