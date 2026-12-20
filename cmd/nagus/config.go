package main

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/leftathome/nagus/internal/connector/rpilocator"
	valcompute "github.com/leftathome/nagus/internal/valuation/compute"
)

// SourceConfig is one ingest source. type selects the connector builder;
// category binds it to a category's extractor (slice 1); secretRef names a
// per-source secret the chart injects as env. Connector-specific fields are
// grouped by type.
type SourceConfig struct {
	Name            string `json:"name"`
	Category        string `json:"category"`
	Type            string `json:"type"` // see buildConnectorForSource (category.go): ebay, zillapi, shopify, vinoshipper, commerce7, orderport, dynamics365, imap, ttbcola, rpilocator
	IntervalMinutes int    `json:"intervalMinutes"`
	// SecretRef is parsed but not yet consumed: secrets currently flow via
	// global env/ExternalSecret. Reserved for per-source secret wiring in a
	// later slice.
	SecretRef string `json:"secretRef,omitempty"`

	// ebay
	Query string `json:"query,omitempty"`
	Limit int    `json:"limit,omitempty"`
	// EbayCategories are eBay category NAMES (compute sources only), resolved
	// to ids with the Taxonomy API at startup; an unresolvable name fails it.
	EbayCategories []string `json:"ebayCategories,omitempty"`

	// zillapi (land). The acreage/price WINDOW is not repeated here: it is taken
	// from the source's CategoryConfig so the filter pushed upstream cannot drift
	// from the local hard-filter. Only the geography and the cost caps are
	// per-source.
	//
	// BBox is REQUIRED for a live zillapi source: upstream anchors a search on a
	// bounding box and rejects a free-text location alone with 400
	// invalid_filters. Get one from a zillow.com map URL's mapBounds.
	BBox *BBoxConfig `json:"bbox,omitempty"`
	// MaxItems caps results per poll. Every returned row costs one credit, so this
	// is a spend cap, not a page size. Clamped to the connector's sync ceiling.
	MaxItems int `json:"maxItems,omitempty"`
	// DaysOnZillow restricts a poll to recently-listed lots (1|7|14|30|90|6m|...),
	// which is what keeps a daily poll from re-billing the standing inventory.
	DaysOnZillow string `json:"daysOnZillow,omitempty"`

	// shopify (per-store). One generic connector, N store configs.
	//
	// BaseURL is the storefront root, e.g. "https://serverpartdeals.com".
	// ProductTypePrefixes is the allow-filter that stops a mixed catalog (HDDs AND
	// SSDs) pulling the whole store downstream -- pass EVERY spelling a store uses
	// for one category, since real catalogs are inconsistent ("Hard Drives" and
	// "HDDs" both occur at serverpartdeals).
	BaseURL             string   `json:"baseUrl,omitempty"`
	ProductTypePrefixes []string `json:"productTypePrefixes,omitempty"`
	IncludeUnavailable  bool     `json:"includeUnavailable,omitempty"`
	// Product-identity extraction, DECLARED per store because guessing mints
	// false identities: one store's `vendor` is the real manufacturer, another's
	// is its own house label on generic hardware. See shopify.Config.
	BrandTag    string   `json:"brandTag,omitempty"`
	SKUIsMPN    bool     `json:"skuIsMpn,omitempty"`
	SKUSuffixes []string `json:"skuSuffixes,omitempty"`
	MaxPages    int      `json:"maxPages,omitempty"`
	// Collection walks one storefront collection instead of the whole
	// catalogue, so a huge mixed store is covered completely in a few pages
	// (nagus-bu2). See shopify.Config.Collection.
	Collection string `json:"collection,omitempty"`
	// Collections walks several collections in one fetch, deduped by
	// product id; complete only when every walk is. See
	// shopify.Config.Collections.
	Collections []string `json:"collections,omitempty"`

	// DefaultCondition (compute) is the condition of a listing that states
	// none: new | open-box | refurb | used | parts. Declare it for a store
	// that only sells one (a manufacturer's own store sells new). Unset: a
	// listing that states no condition has none; nothing is inferred.
	DefaultCondition string `json:"defaultCondition,omitempty"`

	// wine (per-source). WineChannel declares HOW the source ships
	// ("producer" | "retailer") and Origin WHERE it ships from, as an ISO
	// 3166 jurisdiction: "US-WA", "CA-BC", "FR". Both are REQUIRED on a wine
	// source -- the internal/shipping constraint layer derives which
	// destinations the source may legally reach from this declaration, and
	// legality is a conscious per-source declaration, never a default.
	// Declare a subdivision wherever the law turns on one (US states,
	// Canadian provinces); a bare country is right elsewhere, and is treated
	// as unable to prove in-subdivision standing.
	WineChannel string `json:"wineChannel,omitempty"`
	Origin      string `json:"origin,omitempty"`
	// WineShipsTo is the OPERATOR's declaration, from the seller's own
	// shipping policy, of where this seller ships: subdivision codes
	// ("US-WA") or a bare country ("US" = every US subdivision). It
	// OVERRIDES the default legal model (channel + origin) for this seller
	// only. Optional: absent or null is no declaration; present but empty
	// ([]) refuses startup.
	WineShipsTo *[]string `json:"wineShipsTo,omitempty"`
	// WineProducer names the producer when every listing on the source is
	// one producer's (a winery's own store). Producer-storefront titles never
	// name the producer, and LWIN resolution needs it (nagus-86s). Optional:
	// without it a producer-channel source falls back to the store's product
	// vendor, which some stores fill usefully ("Harbinger Winery") and some do
	// not ("RMW").
	WineProducer string `json:"wineProducer,omitempty"`

	// vinoshipper: the producer's Vinoshipper account id (nagus fingerprint).
	VinoshipperAccount int `json:"vinoshipperAccount,omitempty"`
	// commerce7: the store's Commerce7 tenant slug (nagus fingerprint);
	// baseUrl is the storefront root used for product links.
	Commerce7Tenant string `json:"commerce7Tenant,omitempty"`
	// commerce7ProductPath is the product link under baseUrl, with {slug}
	// for the product's slug; default "/product/{slug}". Squarespace
	// storefronts route "/product#/{slug}" (nagus-ebw).
	Commerce7ProductPath string `json:"commerce7ProductPath,omitempty"`
	// orderport: baseUrl is the <store>.orderport.net root; catalogPath
	// overrides /wines/All-Wines.
	// dynamics365: baseUrl is the site root; catalogPath (required) is the
	// category page, e.g. /chateau-ste-michelle/shop/all-wines/5637155140.c.
	CatalogPath string `json:"catalogPath,omitempty"`
	// ProducerFromBody reads each listing's producer from a structured
	// description ("Producer: X Region: Y"), for stores that publish it
	// there. A retailer sells many producers, so wineProducer cannot serve.
	ProducerFromBody bool `json:"producerFromBody,omitempty"`
	// ttbcola (category release): brand names as registered with TTB
	// ("QUILCEDA CREEK"; "%" is a wildcard) and the approval window searched
	// each poll (default 45 days).
	ColaBrands       []string `json:"colaBrands,omitempty"`
	ColaLookbackDays int      `json:"colaLookbackDays,omitempty"`
	// imap: one sender on the shared deals mailbox (credentials from env
	// NAGUS_IMAP_HOST/PORT/USERNAME/PASSWORD/TLS). imapFrom is the sender's
	// address, matched exactly and DKIM-verified; imapParser names the
	// parser written from a real captured email of that sender.
	// imapForwarders are household addresses whose DKIM-verified hand
	// forwards of this sender's mail count as the sender's (nagus-zsi).
	IMAPFrom         string   `json:"imapFrom,omitempty"`
	IMAPParser       string   `json:"imapParser,omitempty"`
	IMAPDKIMDomain   string   `json:"imapDkimDomain,omitempty"`
	IMAPMailbox      string   `json:"imapMailbox,omitempty"`
	IMAPLookbackDays int      `json:"imapLookbackDays,omitempty"`
	IMAPForwarders   []string `json:"imapForwarders,omitempty"`
	// Deal submission (imapParser "deal-jsonl-v1", nagus-4uu): the household's
	// humans and agents email nagus.deal/v1 JSONL to the deals mailbox.
	// imapSenders is the sender ALLOWLIST (each DKIM-verified for its own
	// domain) and replaces imapFrom; imapSenderAliases maps an address to the
	// principal name recorded on its offers (submitted_by) and used by the
	// deal_submission_status tool; dealSubmitTo is the address the
	// deal_submission_spec tool advertises (default: NAGUS_IMAP_USERNAME).
	// Configure one deal source per enabled category, with the same
	// allowlist. Real addresses live in gitops only, never in this repo.
	//
	// imapTrustAuthResults (non-deal imap sources only) turns on trusting the
	// topmost Authentication-Results header of a trusted MX. OFF by default:
	// ForwardEmail writes no A-R header, so the topmost one would be the
	// sender's own forgery (rv35 C1). Deal sources refuse it.
	IMAPTrustAuthResults bool `json:"imapTrustAuthResults,omitempty"`

	// imapTrustARCSealers / imapTrustARCAuthservIDs turn on ARC trust for
	// this source (OFF by default; both required together): when direct
	// DKIM of a message fails, its TOP ARC set is accepted if sealed by one
	// of the sealer domains (seal verified from DNS), its
	// ARC-Authentication-Results' authserv-id is one of the listed ones, and
	// it records dkim=pass for a domain aligned with the sender's. For the
	// deals mailbox: ForwardEmail's MX verifies DKIM and seals the verdict,
	// then its storage alters bodies so direct DKIM of the stored copy
	// fails. e.g. ["forwardemail.net"] and ["mx1.forwardemail.net",
	// "mx2.forwardemail.net"]. Allowed on promo and deal-jsonl sources only
	// (deal sources must all agree); a promo source still refuses
	// imapTrustAuthResults. With ARC trust, imapTrustARCRecipients is
	// REQUIRED: the addresses this mailbox's mail is addressed To (an
	// ARC-accepted message must have exactly one To naming one of them, so a
	// seal replayed from another subscriber's mailbox is refused), and
	// imapTrustARCMaxAgeMinutes bounds how long before receipt the seal was
	// made (default 60).
	IMAPTrustARCSealers       []string `json:"imapTrustARCSealers,omitempty"`
	IMAPTrustARCAuthservIDs   []string `json:"imapTrustARCAuthservIDs,omitempty"`
	IMAPTrustARCRecipients    []string `json:"imapTrustARCRecipients,omitempty"`
	IMAPTrustARCMaxAgeMinutes int      `json:"imapTrustARCMaxAgeMinutes,omitempty"`

	IMAPSenders       []string          `json:"imapSenders,omitempty"`
	IMAPSenderAliases map[string]string `json:"imapSenderAliases,omitempty"`
	DealSubmitTo      string            `json:"dealSubmitTo,omitempty"`
	// Retailer promo mail read by a vision model (imapParser
	// "promo-vision-v1", nagus-3ua; docs/design/2026-10-16-promo-vision.md):
	// promoProfile names a built-in retailer profile (newegg, winecom,
	// totalwine); imapSenders lists the retailer's newsletter addresses, each
	// on one of the profile's sender domains. One source per retailer. The
	// vision endpoint comes from NAGUS_VISION_*; without it the source reads
	// nothing. promoMaxImages lowers the profile's per-message image cap;
	// promoCallsPerPoll this source's per-poll vision call allowance
	// (default NAGUS_VISION_MAX_CALLS_PER_POLL).
	PromoProfile      string `json:"promoProfile,omitempty"`
	PromoMaxImages    int    `json:"promoMaxImages,omitempty"`
	PromoCallsPerPoll int    `json:"promoCallsPerPoll,omitempty"`
	// QuarkTextHints sends a listing's title to quark as hint text when the
	// source states no product identifiers (quark QUARK-02). For marketplaces
	// whose part numbers live only in the title (eBay). Title attached only
	// after the glovebox gate passed it.
	QuarkTextHints bool `json:"quarkTextHints,omitempty"`
	// LWINStamp opts this wine source in to wine identity: its offers carry
	// the declared producer and sanitized title to quark as a name hint, and
	// quark's LWIN resolver answers with a product id for auto-band matches
	// only (quark QUARK-04; the resolver ran here, stamping CanonicalID, until
	// then). The global lwin.stamp switch alone is not enough: a newly added
	// source would otherwise be identified before anyone had looked at its
	// matches (nagus-a8t -- Turley stamped 47 ids on arrival, one of them
	// wrong). quark's adjudication queue and quark_name_matches_total are
	// where a source's matches are now reviewed.
	LWINStamp bool `json:"lwinStamp,omitempty"`

	// offline/testing
	Fixture string `json:"fixture,omitempty"`
}

// BBoxConfig is a bounding box in decimal degrees, as read off a zillow.com map
// URL's searchQueryState mapBounds.
type BBoxConfig struct {
	West  float64 `json:"west"`
	South float64 `json:"south"`
	East  float64 `json:"east"`
	North float64 `json:"north"`
}

// CategoryConfig is the surface/scoring config for one category.
type CategoryConfig struct {
	MinCapacityTB   float64 `json:"minCapacityTB,omitempty"`
	MinAcreageAcres float64 `json:"minAcreageAcres,omitempty"`
	MaxAcreageAcres float64 `json:"maxAcreageAcres,omitempty"`
	BudgetCents     int64   `json:"budgetCents,omitempty"`

	// wine. MinWineScore hard-filters on the aggregated normalized critic
	// score; MinWineScoreCount is the valuation's minimum independent-critic
	// count before flagging value (0 = the default minimum-3 rule);
	// WineShipTo, when set to an ISO 3166 jurisdiction ("US-WA", "FR",
	// "CA-BC"), drops offers whose source cannot legally ship wine to a
	// consumer THERE. The destination is CONFIG, not a hardcoded home
	// market -- set it to a gift recipient's jurisdiction to shop for them.
	// Empty = no legality filter.
	//
	// WineFXRates converts listing currencies into the hedonic model's
	// currency (USD by default), e.g. {"EUR": 1.08, "CAD": 0.74}. A listing
	// in an unrated foreign currency is reported unplaceable rather than
	// mispriced, so international sources need this set to be scored.
	MinWineScore      float64            `json:"minWineScore,omitempty"`
	MinWineScoreCount int                `json:"minWineScoreCount,omitempty"`
	WineShipTo        string             `json:"wineShipTo,omitempty"`
	WineFXRates       map[string]float64 `json:"wineFxRates,omitempty"`
	// release: how many days after approval a label counts as new (verdict
	// new-label; default 30), after which it is a quiet old-label candidate.
	ReleaseFreshDays int `json:"releaseFreshDays,omitempty"`

	// compute: the reference/score priors (design section 3). All optional;
	// each key set here overrides that one default of
	// valuation/compute.DefaultConfig. They are unmeasured starting values.
	ConditionFactors    map[string]float64 `json:"conditionFactors,omitempty"`
	RAMCentsPerGB       map[string]int64   `json:"ramCentsPerGB,omitempty"`
	StorageCentsPerGB   map[string]int64   `json:"storageCentsPerGB,omitempty"`
	MinReferenceSamples int                `json:"minReferenceSamples,omitempty"`
}

// computeScore is the compute reference config of cc, defaults filled.
func (cc CategoryConfig) computeScore() valcompute.Config {
	return valcompute.Config{
		ConditionFactors: cc.ConditionFactors, RAMCentsPerGB: cc.RAMCentsPerGB,
		StorageCentsPerGB: cc.StorageCentsPerGB, MinSamples: cc.MinReferenceSamples,
	}.WithDefaults()
}

// RunConfig is the whole deployment declaration: what to ingest and what to
// surface. DefaultCategory (optional) pins the read default when more than one
// category is configured.
type RunConfig struct {
	Sources         []SourceConfig            `json:"sources"`
	Categories      map[string]CategoryConfig `json:"categories"`
	DefaultCategory string                    `json:"defaultCategory,omitempty"`
	// IMAPJanitor is the shared deals mailbox's janitor (nagus-c0s): mark
	// processed mail read, delete old mail. Off unless enabled.
	IMAPJanitor *IMAPJanitorConfig `json:"imapJanitor,omitempty"`
}

// LoadRunConfig reads and validates config.json.
func LoadRunConfig(path string) (RunConfig, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return RunConfig{}, fmt.Errorf("read config %q: %w", path, err)
	}
	var c RunConfig
	if err := json.Unmarshal(b, &c); err != nil {
		return RunConfig{}, fmt.Errorf("parse config %q: %w", path, err)
	}
	if len(c.Categories) == 0 {
		return RunConfig{}, fmt.Errorf("config %q: at least one category is required", path)
	}
	if cc, ok := c.Categories["compute"]; ok {
		if err := cc.computeScore().Validate(); err != nil {
			return RunConfig{}, fmt.Errorf("config %q: categories.compute: %w", path, err)
		}
	}
	seen := map[string]bool{}
	for i, s := range c.Sources {
		if s.Name == "" {
			return RunConfig{}, fmt.Errorf("source #%d: name is required", i)
		}
		if seen[s.Name] {
			return RunConfig{}, fmt.Errorf("source %q: duplicate name", s.Name)
		}
		seen[s.Name] = true
		if s.Type == "rpilocator" {
			// Terms of use: at most 1 request per minute, offer-only (nagus-xlpp).
			if time.Duration(s.IntervalMinutes)*time.Minute < rpilocator.MinInterval {
				return RunConfig{}, fmt.Errorf("source %q: rpilocator intervalMinutes must be at least 1 (its terms allow one request per minute)", s.Name)
			}
			if s.Category != "" {
				return RunConfig{}, fmt.Errorf("source %q: rpilocator is offer-only; remove category", s.Name)
			}
		}
		// An EMPTY category means an OFFER-ONLY source (gate-at-eval,
		// nagus-7yq): it feeds the offer store and nothing evaluates it. This is
		// how a source can be collected speculatively -- accumulating history for
		// goods we may want to evaluate later -- without inventing a category
		// bundle for it first, and without paying any extraction cost meanwhile.
		//
		// Offer-only sources require the offer layer to be ON; otherwise the
		// source would fetch and silently discard everything, which is worse than
		// refusing to start.
		if s.Category == "" {
			continue
		}
		if !supportedCategory(s.Category) {
			return RunConfig{}, fmt.Errorf("source %q: unsupported category %q", s.Name, s.Category)
		}
		if _, ok := c.Categories[s.Category]; !ok {
			return RunConfig{}, fmt.Errorf("source %q: references category %q not in categories{}", s.Name, s.Category)
		}
	}
	if c.DefaultCategory != "" {
		if _, ok := c.Categories[c.DefaultCategory]; !ok {
			return RunConfig{}, fmt.Errorf("defaultCategory %q not in categories{}", c.DefaultCategory)
		}
	}
	return c, nil
}
