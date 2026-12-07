package main

// The exposure checks (nagus-7i2): what a row or item may show an agent.
//
// Rule (operator, 2026-11-14, nagus-voe): glovebox vets ALL unstructured
// seller text before an agent can act on it. Two things are therefore checked
// again at the point of exposure, on every row-returning surface (search_items,
// get_item, new_deals, list_watches, /search, /item, /watches):
//
//   - the LINK: an item's source_url must pass its source's URL policy
//     (urlPolicyForSource). Ingest already enforces it; checking again here
//     covers items stored before the policy existed. A failing link is served
//     empty and counted (nagus_url_dropped_total{stage="serve"}).
//   - the TEXT: an item whose source is not vetted by glovebox now has its
//     free text withheld: title, canonical id, tokens, and every attribute
//     that is not a constrained value. The row says why (text_withheld):
//     "ungated_source" for an OFFER-ONLY source or one no longer configured,
//     "no_glovebox_gate" for a source whose sanitizer is the in-process
//     Passthrough because no glovebox is configured (owner decision
//     nagus-rgf, 2026-12-07). NAGUS_DEV_SERVE_UNGATED_TEXT=1 serves
//     Passthrough text, for local development only, with a startup WARNING.
//     Items of glovebox-gated sources are served exactly as before.

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/leftathome/nagus/internal/connector/vinoshipper"
	"github.com/leftathome/nagus/internal/pipeline"
	"github.com/leftathome/nagus/internal/promo"
	"github.com/leftathome/nagus/internal/sanitize"
)

// textWithheldUngated is the fixed text_withheld value of a row whose source
// never crossed the glovebox gate.
const textWithheldUngated = "ungated_source"

// textWithheldNoGate is the text_withheld value of a row whose source crossed
// only the in-process Passthrough: no glovebox is configured (nagus-rgf).
const textWithheldNoGate = "no_glovebox_gate"

// devServeUngatedTextEnv opts a deployment WITHOUT glovebox into serving its
// unvetted listing text. Local development only: never set it on a nagus an
// agent can reach.
const devServeUngatedTextEnv = "NAGUS_DEV_SERVE_UNGATED_TEXT"

// Hosts of the platforms whose links nagus builds or receives from an API.
var (
	ebayLinkHosts        = []string{"www.ebay.com", "ebay.com"}
	zillowLinkHosts      = []string{"www.zillow.com", "zillow.com"}
	ttbLinkHosts         = []string{"ttbonline.gov"}
	vinoshipperLinkHosts = []string{sanitize.HostOf(vinoshipper.DefaultBaseURL)}
)

// anyHostSource reports a source whose links may point at any retailer: a
// deal someone submitted by email names its own shop (the deal parser has
// already held the link to deal.URLPattern), and a plain IMAP parser source
// has no single host. Only the structural rules apply to them.
func anyHostSource(s SourceConfig) bool {
	return s.Type == "imap" && !isPromoSource(s)
}

// urlPolicyForSource is the host allowlist of one source's links: its
// configured store host, or the platform's hosts, or a promo profile's
// product hosts. A source whose host cannot be determined (a fixture without
// baseUrl) gets the structural rules only.
func urlPolicyForSource(s SourceConfig) sanitize.URLPolicy {
	switch {
	case s.Type == "ebay":
		// EBAY_US (buildConnectorForSource): links are on www.ebay.com.
		return sanitize.URLPolicy{Hosts: ebayLinkHosts}
	case s.Type == "zillapi":
		return sanitize.URLPolicy{Hosts: zillowLinkHosts}
	case s.Type == "ttbcola":
		return sanitize.URLPolicy{Hosts: ttbLinkHosts}
	case s.Type == "vinoshipper":
		return sanitize.URLPolicy{Hosts: vinoshipperLinkHosts}
	case isPromoSource(s):
		if p, err := promo.Lookup(strings.TrimSpace(s.PromoProfile)); err == nil {
			return sanitize.URLPolicy{Hosts: p.ProductHosts}
		}
		return sanitize.URLPolicy{}
	case anyHostSource(s):
		return sanitize.URLPolicy{}
	default:
		// shopify, commerce7, orderport, dynamics365: the store's own host.
		if h := sanitize.HostOf(s.BaseURL); h != "" {
			return sanitize.URLPolicy{Hosts: []string{h}}
		}
		return sanitize.URLPolicy{}
	}
}

// exposure is what the read path knows about each configured source.
type exposure struct {
	// withheld is, per configured source, why its text is withheld ("" =
	// served).
	withheld map[string]string
	policies map[string]*sanitize.URLPolicy
}

// serveURLDrops counts links the read path withheld, by reason, process-wide.
var serveURLDrops sync.Map // reason -> *atomic.Int64

func countServeURLDrop(reason string) {
	c, _ := serveURLDrops.LoadOrStore(reason, &atomic.Int64{})
	c.(*atomic.Int64).Add(1)
}

// exposureFor derives the source table from the ingesters: a source is known
// only if an ingester pulls it; its text is served only if that ingester
// crosses a real gate before storing an item (pipeline.Ingester.VetsText), or
// crosses the Passthrough and the dev opt-in is set.
func (s *server) exposureFor() exposure {
	e := exposure{withheld: make(map[string]string, len(s.ingesters)), policies: make(map[string]*sanitize.URLPolicy, len(s.ingesters))}
	for _, ing := range s.ingesters {
		id := ing.SourceID()
		switch {
		case ing.VetsText(), ing.GatesText() && s.serveUngatedText:
			e.withheld[id] = ""
		case ing.GatesText():
			e.withheld[id] = textWithheldNoGate
		default:
			e.withheld[id] = textWithheldUngated
		}
		e.policies[id] = ing.URLPolicy
	}
	return e
}

// link returns the item's link if its source's policy accepts it. A source
// that is not configured has no policy to check against: its link is
// withheld. A configured source without a policy (library use) is checked
// structurally.
func (e exposure) link(sourceID, raw string) string {
	if raw == "" {
		return ""
	}
	pol, known := e.policies[sourceID]
	if !known {
		countServeURLDrop("unknown_source")
		return ""
	}
	if pol == nil {
		pol = &sanitize.URLPolicy{}
	}
	u, reason := pol.Check(raw)
	if reason != "" {
		countServeURLDrop(reason)
	}
	return u
}

// why returns why the item's free text must not be served, "" when it may.
func (e exposure) why(sourceID string) string {
	w, known := e.withheld[sourceID]
	if !known {
		return textWithheldUngated
	}
	return w
}

// constrainedAttrKeys are the attributes that hold a constrained value -- a
// number, a date, a flag, or a word from a fixed vocabulary -- and so cannot
// carry instructions even when the listing behind them was never vetted.
var constrainedAttrKeys = []string{
	"capacity_tb", "vintage", "nv", "colour", "bottle_ml", "wine_score", "wine_score_count",
	"discount_pct", "list_price_cents", "acreage", "approval_date", "published_at",
	"ship_legal_to", "link_name_verified",
}

func constrainedAttrs(attrs map[string]string) map[string]string {
	var out map[string]string
	for _, k := range constrainedAttrKeys {
		if v, ok := attrs[k]; ok {
			if out == nil {
				out = map[string]string{}
			}
			out[k] = v
		}
	}
	return out
}

// exposeRows applies the link and text checks to rows built from items
// (parallel slices).
func (s *server) exposeRows(rows []searchRow, items []pipeline.Scored) {
	e := s.exposureFor()
	for i := range rows {
		it := items[i].Item
		rows[i].SourceURL = e.link(it.SourceID, rows[i].SourceURL)
		if why := e.why(it.SourceID); why != "" {
			rows[i].Title = ""
			rows[i].Details = constrainedAttrs(rows[i].Details)
			rows[i].TextWithheld = why
		}
	}
}

// exposeItem applies the same checks to get_item's and /item's item.
func (s *server) exposeItem(v *itemView) {
	e := s.exposureFor()
	v.SourceURL = e.link(v.SourceID, v.SourceURL)
	if why := e.why(v.SourceID); why != "" {
		v.Title, v.CanonicalID, v.Tokens = "", "", nil
		v.Attributes = constrainedAttrs(v.Attributes)
		v.TextWithheld = why
	}
}

// writeURLDropMetrics renders nagus_url_dropped_total: links dropped at ingest
// (per source) and withheld at serve time, by reason. Every series that has
// counted something is written; a family with nothing dropped writes only
// its HELP and TYPE lines.
func writeURLDropMetrics(w io.Writer, ingesters []*pipeline.Ingester) {
	fmt.Fprintf(w, "# HELP nagus_url_dropped_total Listing links dropped because they failed the source's URL policy (stage=ingest: not stored; stage=serve: withheld from a row).\n")
	fmt.Fprintf(w, "# TYPE nagus_url_dropped_total counter\n")
	for _, ing := range ingesters {
		drops := ing.URLDrops()
		reasons := make([]string, 0, len(drops))
		for r := range drops {
			reasons = append(reasons, r)
		}
		sort.Strings(reasons)
		for _, r := range reasons {
			fmt.Fprintf(w, "nagus_url_dropped_total{stage=\"ingest\",source=%q,reason=%q} %d\n", ing.SourceID(), r, drops[r])
		}
	}
	var reasons []string
	serveURLDrops.Range(func(k, _ any) bool {
		reasons = append(reasons, k.(string))
		return true
	})
	sort.Strings(reasons)
	for _, r := range reasons {
		c, _ := serveURLDrops.Load(r)
		fmt.Fprintf(w, "nagus_url_dropped_total{stage=\"serve\",reason=%q} %d\n", r, c.(*atomic.Int64).Load())
	}
}

// devServeUngatedText reads the dev opt-in and, when it is set, says loudly
// what it does.
func devServeUngatedText(logf func(string, ...any)) bool {
	if !envBool(devServeUngatedTextEnv) {
		return false
	}
	if logf != nil {
		logf("WARNING: %s is set: listing text that NO glovebox gate vetted (the in-process Passthrough) is SERVED on /mcp, /search, /item and /watches. Local development only; never on a nagus an agent can reach.", devServeUngatedTextEnv)
	}
	return true
}

// devServeUngatedText reads the dev opt-in and, when it is set, says loudly
// what it does.
func devServeUngatedText(logf func(string, ...any)) bool {
	if !envBool(devServeUngatedTextEnv) {
		return false
	}
	if logf != nil {
		logf("WARNING: %s is set: listing text that NO glovebox gate vetted (the in-process Passthrough) is SERVED on /mcp, /search, /item and /watches. Local development only; never on a nagus an agent can reach.", devServeUngatedTextEnv)
	}
	return true
}
