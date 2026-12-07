package sanitize

import (
	"net"
	"net/url"
	"strings"
)

// URL vetting (nagus-7i2). A listing's link is seller-controlled text too, but
// the glovebox gate classifies only the title, body and aspect values
// (untrustedText). Rather than send links through an LLM classifier, nagus
// checks them STRUCTURALLY: a link is kept only when it is a plain https URL on
// a host the source is known to serve. Everything else is dropped -- the
// listing keeps its other fields, it simply has no link -- and the drop is
// counted, so a source whose links all start failing is visible rather than
// silently link-less.
//
// The check cannot judge the PATH: a seller-chosen product slug on the
// seller's own host is still seller text. It bounds what a link can be (where
// it points, which bytes it holds), not what its words say.

// MaxURLLen bounds a stored or served link. Real product links in the corpus
// are under 500 characters (2026-12-06: longest 471).
const MaxURLLen = 2048

// URL drop reasons, as counted and logged. Fixed strings: the rejected link
// itself is never logged (it is untrusted text).
const (
	URLTooLong     = "too_long"
	URLBadBytes    = "bad_bytes" // whitespace, control or non-ASCII bytes
	URLUnparseable = "unparseable"
	URLNotHTTPS    = "not_https"
	URLUserinfo    = "userinfo"
	URLPort        = "port" // any port but 443
	URLBadHost     = "bad_host"
	URLForeignHost = "foreign_host"
)

// URLPolicy is what one source's links must look like.
type URLPolicy struct {
	// Hosts are the hosts this source's links may point at, compared
	// case-insensitively. Empty means any public DNS host: the source states
	// links to arbitrary retailers (a deal someone submitted by email), so
	// only the structural rules apply.
	Hosts []string
}

// Check returns the link unchanged and "" when it is acceptable, or "" and the
// drop reason when it is not. An empty link is not a drop: ("", "").
func (p URLPolicy) Check(raw string) (string, string) {
	if raw == "" {
		return "", ""
	}
	if len(raw) > MaxURLLen {
		return "", URLTooLong
	}
	for i := 0; i < len(raw); i++ {
		if c := raw[i]; c <= 0x20 || c >= 0x7f {
			return "", URLBadBytes
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", URLUnparseable
	}
	if u.Scheme != "https" || u.Opaque != "" {
		return "", URLNotHTTPS
	}
	if u.User != nil {
		return "", URLUserinfo
	}
	if port := u.Port(); port != "" && port != "443" {
		return "", URLPort
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if !dnsHost(host) {
		return "", URLBadHost
	}
	if len(p.Hosts) == 0 {
		return raw, ""
	}
	for _, h := range p.Hosts {
		if strings.EqualFold(strings.TrimSuffix(h, "."), host) {
			return raw, ""
		}
	}
	return "", URLForeignHost
}

// dnsHost reports whether h is a lower-case DNS name with at least two labels
// and an alphabetic top-level label: no IP literal, no bare "localhost", no
// empty or over-long label.
func dnsHost(h string) bool {
	if h == "" || len(h) > 253 || net.ParseIP(h) != nil {
		return false
	}
	labels := strings.Split(h, ".")
	if len(labels) < 2 {
		return false
	}
	for _, l := range labels {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return false
		}
		for i := 0; i < len(l); i++ {
			c := l[i]
			if !hostLabelByte(c) {
				return false
			}
		}
	}
	tld := labels[len(labels)-1]
	return tld[0] >= 'a' && tld[0] <= 'z'
}

// HostOf returns the lower-case host of a configured base URL, or "" when it
// has none (an unset or unparseable base URL).
func HostOf(base string) string {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
}

// hostLabelByte reports whether c may appear in a lowercased DNS label.
func hostLabelByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-'
}
