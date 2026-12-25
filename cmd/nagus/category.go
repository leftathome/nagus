package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/leftathome/nagus/internal/category"
	"github.com/leftathome/nagus/internal/connector/commerce7"
	"github.com/leftathome/nagus/internal/connector/dynamics365"
	"github.com/leftathome/nagus/internal/connector/ebay"
	"github.com/leftathome/nagus/internal/connector/imapmail"
	"github.com/leftathome/nagus/internal/connector/orderport"
	"github.com/leftathome/nagus/internal/connector/rpilocator"
	"github.com/leftathome/nagus/internal/connector/shopify"
	"github.com/leftathome/nagus/internal/connector/ttbcola"
	"github.com/leftathome/nagus/internal/connector/vinoshipper"
	"github.com/leftathome/nagus/internal/connector/zillapi"
	"github.com/leftathome/nagus/internal/deal"
	"github.com/leftathome/nagus/internal/enrich/parcel"
	"github.com/leftathome/nagus/internal/listing"
	"github.com/leftathome/nagus/internal/offer"
	"github.com/leftathome/nagus/internal/pipeline"
	"github.com/leftathome/nagus/internal/shipping"
	"github.com/leftathome/nagus/internal/sourceterms"
	"github.com/leftathome/nagus/internal/store"
	valcompute "github.com/leftathome/nagus/internal/valuation/compute"
)

// supportedCategory reports whether a category bundle is wired into the CLI.
func supportedCategory(cat string) bool {
	return cat == "hdd" || cat == "land" || cat == "wine" || cat == "release" || cat == "compute"
}

// categoryOpts is the per-category runtime config. hdd fields come from the
// -offline flag; land scoring/enrichment config comes from env (NAGUS_LAND_*,
// NAGUS_RENTCAST_KEY); ebayClientID/ebaySecret come from env
// (NAGUS_EBAY_CLIENT_ID/NAGUS_EBAY_CLIENT_SECRET) -- this is how the Helm
// chart configures it.
type categoryOpts struct {
	logf func(string, ...any)
	http *http.Client

	// computeTally receives compute's outcome counts for /metrics; nil = none.
	computeTally *valcompute.Tally

	hddOffline     bool
	hddMinCapacity float64

	landBudgetCents int64
	landMinAcreage  float64
	landMaxAcreage  float64
	rentcastKey     string
	zillapiKey      string

	// wine scoring/legality config (NAGUS_WINE_*). wineShipTo is the
	// destination JURISDICTION offers must legally ship to -- "US-WA", "FR",
	// "CA-BC" -- (empty = no legality filter); wineShipRules optionally names
	// a JSON rules-override file merged over shipping.DefaultRules.
	wineBudgetCents   int64
	wineMinScore      float64
	wineMinScoreCount int
	wineShipTo        string
	wineShipRules     string
	// lwinStamp is the global switch (NAGUS_LWIN_STAMP) that, with a
	// source's own lwinStamp, sends that wine source's offers to quark as
	// producer + title name hints. The LWIN dictionary itself moved to quark
	// (quark QUARK-04); nagus no longer downloads or loads it.
	lwinStamp bool
	// offers is the optional offer layer; nil disables it.
	offers offer.Store
	// priceHistoryWindow is how long a retain-full source's offer price
	// history is kept (NAGUS_PRICE_HISTORY_RETENTION; nagus-0ta). 0 keeps it
	// as long as the offer. eBay's follows its 6h content window regardless.
	priceHistoryWindow time.Duration
	// deals is the state every deal-submission source shares (nagus-4uu);
	// nil when none is configured (a lone deal source then gets its own).
	deals *deal.Hub
	// promo is the state every promo-vision-v1 source shares (nagus-3ua);
	// nil outside serve (a lone promo source then gets its own).
	promo *promoRuntime
	// imapConns collects the imap connectors built, by source id, for the
	// mailbox janitor (nagus-c0s); nil outside serve.
	imapConns *map[string]imapConn
	// sanitizer is the trust boundary every ingested listing crosses; nil is
	// the in-process Passthrough. Set from NAGUS_GLOVEBOX_SANITIZE_URL and
	// NAGUS_GLOVEBOX_TOKEN by sanitizerFromEnv (nagus-9ib).
	sanitizer listing.Sanitizer

	ebayClientID string
	ebaySecret   string
	// ebayBudgets holds one call budget per eBay keyset (client id), shared by
	// every source on it. Nil: each connector keeps a private budget.
	ebayBudgets *ebayBudgets
	// ebayBaseURL/ebayOAuthURL point the connector elsewhere; tests only.
	ebayBaseURL, ebayOAuthURL string
}

// ebayBudgets maps a keyset to its one shared call budget: eBay's limit is the
// keyset's, so N sources on one keyset must not each believe they own it.
type ebayBudgets struct {
	mu sync.Mutex
	m  map[string]*ebay.Budget
}

func (b *ebayBudgets) forKey(clientID string, daily int) *ebay.Budget {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.m == nil {
		b.m = map[string]*ebay.Budget{}
	}
	if x, ok := b.m[clientID]; ok {
		return x
	}
	x := ebay.NewBudget(daily, nil)
	b.m[clientID] = x
	return x
}

// computeEbayFilter asks eBay for fixed-price listings in the non-parts
// conditions (new, open box, the refurbished grades, used); without it
// auctions and "for parts" (7000) use up the rows of the one unpaginated call.
const computeEbayFilter = "buyingOptions:{FIXED_PRICE},conditionIds:{1000|1500|2000|2010|2020|2030|2500|3000}"

// landOptsFromEnv fills the land scoring/enrichment config from env.
func categoryOptsFromEnv(hddOffline bool, client *http.Client, logf func(string, ...any)) categoryOpts {
	return categoryOpts{
		logf:            logf,
		http:            client,
		hddOffline:      hddOffline,
		landBudgetCents: envInt64("NAGUS_LAND_BUDGET_CENTS", 0),
		landMinAcreage:  envFloat("NAGUS_LAND_MIN_ACREAGE", category.DefaultMinAcreageAcres),
		landMaxAcreage:  envFloat("NAGUS_LAND_MAX_ACREAGE", 0),
		rentcastKey:     envOr("NAGUS_RENTCAST_KEY", ""),
		zillapiKey:      envOr("NAGUS_ZILLAPI_KEY", ""),
		ebayClientID:    envOr("NAGUS_EBAY_CLIENT_ID", ""),
		ebaySecret:      envOr("NAGUS_EBAY_CLIENT_SECRET", ""),
		ebayBudgets:     &ebayBudgets{},

		wineBudgetCents:   envInt64("NAGUS_WINE_BUDGET_CENTS", 0),
		wineMinScore:      envFloat("NAGUS_WINE_MIN_SCORE", 0),
		wineMinScoreCount: int(envInt64("NAGUS_WINE_MIN_SCORE_COUNT", 0)),
		wineShipTo:        envOr("NAGUS_WINE_SHIP_TO", ""),
		wineShipRules:     envOr("NAGUS_WINE_SHIP_RULES", ""),
		lwinStamp:         lwinStampFromEnv(logf),

		priceHistoryWindow: priceHistoryWindowOrDefault(),
	}
}

// envPriceHistoryRetention names how long a retain-full source's offer price
// history is kept, as a Go duration (8760h = 365 days). Unset or empty: the
// default, offer.DefaultPriceHistoryWindow. "0" keeps it as long as the offer.
const envPriceHistoryRetention = "NAGUS_PRICE_HISTORY_RETENTION"

// priceHistoryWindowFromEnv reads NAGUS_PRICE_HISTORY_RETENTION. A value that
// does not parse, or is negative, is an error: runServe refuses to start on it
// rather than silently keeping history for some other length of time.
func priceHistoryWindowFromEnv() (time.Duration, error) {
	v := strings.TrimSpace(os.Getenv(envPriceHistoryRetention))
	if v == "" {
		return offer.DefaultPriceHistoryWindow, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("%s=%q: want a non-negative Go duration such as 8760h (0 keeps price history as long as the offer)", envPriceHistoryRetention, v)
	}
	return d, nil
}

// priceHistoryWindowOrDefault is priceHistoryWindowFromEnv for the paths
// that already validated it (runServe) or never purge (one-shot commands).
func priceHistoryWindowOrDefault() time.Duration {
	d, err := priceHistoryWindowFromEnv()
	if err != nil {
		return offer.DefaultPriceHistoryWindow
	}
	return d
}

// lwinStampFromEnv reads NAGUS_LWIN_STAMP, and says so -- once, at startup --
// when a deployment still sets the variables of the resolver that moved to
// quark: they no longer do anything, and a silent no-op would leave an
// operator believing nagus still resolves wine identity itself.
func lwinStampFromEnv(logf func(string, ...any)) bool {
	for _, gone := range []string{"NAGUS_LWIN_URL", "NAGUS_LWIN_CSV", "NAGUS_LWIN_CACHE", "NAGUS_LWIN_MAX_AGE"} {
		if envOr(gone, "") != "" && logf != nil {
			logf("lwin: %s is set but ignored: the LWIN dictionary and resolver moved to quark (QUARK-04); set it on quark as QUARK_LWIN_URL", gone)
		}
	}
	return envBool("NAGUS_LWIN_STAMP")
}

// orDefault returns def when s is empty, else s.
func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// orInt returns def when n is zero, else n.
func orInt(n, def int) int {
	if n == 0 {
		return def
	}
	return n
}

// categoryConfigFromOpts builds a CategoryConfig from the env-derived
// categoryOpts. It is the single place that maps env config onto the category
// window, used both by the legacy single-source path (which has no config.json to
// read a CategoryConfig from) and by resolveRunConfig when it synthesizes one.
func categoryConfigFromOpts(cat string, o categoryOpts) CategoryConfig {
	cc := CategoryConfig{}
	switch cat {
	case "hdd":
		cc.MinCapacityTB = o.hddMinCapacity
	case "land":
		cc.MinAcreageAcres = o.landMinAcreage
		cc.MaxAcreageAcres = o.landMaxAcreage
		cc.BudgetCents = o.landBudgetCents
	case "compute":
		// No env: compute config is config.json only (budgetCents).
	case "wine":
		cc.BudgetCents = o.wineBudgetCents
		cc.MinWineScore = o.wineMinScore
		cc.MinWineScoreCount = o.wineMinScoreCount
		cc.WineShipTo = o.wineShipTo
	}
	return cc
}

// wineDepsFrom assembles the wine bundle deps from category config + env
// opts. The shipping rules override is loaded per call,
// which only happens at startup (one surface + one ingester per wine
// source); a missing or malformed file, or an invalid destination state, is
// a loud startup error -- a silently-empty legality filter would fail closed
// into an inexplicably dark surface.
func wineDepsFrom(cc CategoryConfig, st store.Store, o categoryOpts) (category.WineDeps, error) {
	deps := category.WineDeps{
		Store: st,
		Logf:  o.logf,
		Rates: cc.WineFXRates,
		Score: category.WineScoreConfig{
			BudgetCents:   cc.BudgetCents,
			MinScore:      cc.MinWineScore,
			MinScoreCount: cc.MinWineScoreCount,
			ShipTo:        cc.WineShipTo,
		},
	}
	if o.wineShipRules != "" {
		f, err := os.Open(o.wineShipRules)
		if err != nil {
			return category.WineDeps{}, fmt.Errorf("wine: opening shipping rules override: %w", err)
		}
		defer f.Close()
		override, err := shipping.LoadRules(f)
		if err != nil {
			return category.WineDeps{}, fmt.Errorf("wine: loading shipping rules %q: %w", o.wineShipRules, err)
		}
		rules := shipping.DefaultRules().Override(override)
		deps.Ship = &rules
	}
	// Validate the destination against the table that will actually be used:
	// an unmodeled or malformed jurisdiction would fail closed on every item,
	// darkening the surface for a reason no log line would explain.
	if cc.WineShipTo != "" {
		rules := shipping.DefaultRules()
		if deps.Ship != nil {
			rules = *deps.Ship
		}
		if _, ok := shipping.NormJurisdiction(cc.WineShipTo); !ok {
			return category.WineDeps{}, fmt.Errorf("wine: wineShipTo %q is not an ISO 3166 jurisdiction code (want e.g. US-WA, CA-BC, FR)", cc.WineShipTo)
		}
		if !rules.Modeled(cc.WineShipTo) {
			return category.WineDeps{}, fmt.Errorf("wine: wineShipTo %q has no shipping policy in the rules table, so nothing could ever surface for it; add one via a rules override file (NAGUS_WINE_SHIP_RULES)", cc.WineShipTo)
		}
	}
	deps.LWINStamp = o.lwinStamp
	return deps, nil
}

// buildConnectorForSource builds the collection connector for one source by type.
// cc is the CategoryConfig of the source's category: a connector that can push a
// filter upstream (zillapi) derives its window from the SAME config the local
// hard-filter uses, so the two cannot drift apart.
func buildConnectorForSource(s SourceConfig, cc CategoryConfig, o categoryOpts) (listing.Connector, error) {
	switch s.Type {
	case "ebay":
		return buildEbaySource(s, o)
	case "zillapi":
		return buildZillapiConnector(s, cc, o)
	case "shopify":
		return buildShopifyConnector(s, o)
	case "vinoshipper":
		if s.VinoshipperAccount <= 0 && s.Fixture == "" {
			return nil, fmt.Errorf("source %q: vinoshipper needs vinoshipperAccount (see nagus fingerprint)", s.Name)
		}
		return vinoshipper.NewConnector(vinoshipper.Config{Name: s.Name, Account: s.VinoshipperAccount, FixturePath: s.Fixture, Logf: o.logf}), nil
	case "rpilocator":
		return rpilocator.NewConnector(rpilocator.Config{Name: s.Name, FixturePath: s.Fixture, Logf: o.logf}), nil
	case "commerce7":
		if s.Commerce7Tenant == "" && s.Fixture == "" {
			return nil, fmt.Errorf("source %q: commerce7 needs commerce7Tenant (see nagus fingerprint)", s.Name)
		}
		if err := commerce7.ValidProductPath(s.Commerce7ProductPath); err != nil {
			return nil, fmt.Errorf("source %q: %w", s.Name, err)
		}
		return commerce7.NewConnector(commerce7.Config{
			Name: s.Name, Tenant: s.Commerce7Tenant, StoreURL: s.BaseURL, ProductPath: s.Commerce7ProductPath,
			MaxPages: s.MaxPages, FixturePath: s.Fixture, Logf: o.logf,
		}), nil
	case "orderport":
		if s.BaseURL == "" && s.Fixture == "" {
			return nil, fmt.Errorf("source %q: orderport needs baseUrl (the <store>.orderport.net root)", s.Name)
		}
		return orderport.NewConnector(orderport.Config{
			Name: s.Name, StoreURL: s.BaseURL, CatalogPath: s.CatalogPath,
			FixturePath: s.Fixture, Logf: o.logf,
		}), nil
	case "dynamics365":
		if (s.BaseURL == "" || s.CatalogPath == "") && s.Fixture == "" {
			return nil, fmt.Errorf("source %q: dynamics365 needs baseUrl and catalogPath (the category page, a /<id>.c path)", s.Name)
		}
		return dynamics365.NewConnector(dynamics365.Config{
			Name: s.Name, StoreURL: s.BaseURL, CatalogPath: s.CatalogPath,
			FixturePath: s.Fixture, Logf: o.logf,
		}), nil
	case "imap":
		if isDealSource(s) {
			return buildDealConnector(s, o)
		}
		if isPromoSource(s) {
			return buildPromoConnector(s, o)
		}
		if arcTrustDeclared(s) {
			return nil, fmt.Errorf("source %q: ARC trust (imapTrustARC*) is only for promo-vision-v1 and deal-jsonl-v1 sources", s.Name)
		}
		p, err := imapmail.Lookup(s.IMAPParser)
		if err != nil {
			return nil, fmt.Errorf("source %q: %w", s.Name, err)
		}
		conn, err := imapmail.NewConnector(imapmail.Config{
			Name: s.Name, From: s.IMAPFrom, DKIMDomain: s.IMAPDKIMDomain, Mailbox: s.IMAPMailbox,
			LookbackDays: s.IMAPLookbackDays, Forwarders: s.IMAPForwarders, Parser: p, Logf: o.logf,
			TrustAuthResults: s.IMAPTrustAuthResults, Passes: authPassesOf(o.offers),
			Host: envOr("NAGUS_IMAP_HOST", ""), Port: envOr("NAGUS_IMAP_PORT", ""), TLS: envOr("NAGUS_IMAP_TLS", ""),
			Username: envOr("NAGUS_IMAP_USERNAME", ""), Password: envOr("NAGUS_IMAP_PASSWORD", ""),
		})
		if err != nil {
			return nil, err
		}
		o.registerIMAP(conn)
		return conn, nil
	case "ttbcola":
		if len(s.ColaBrands) == 0 && s.Fixture == "" {
			return nil, fmt.Errorf("source %q: ttbcola needs colaBrands (brand names as registered with TTB)", s.Name)
		}
		return ttbcola.NewConnector(ttbcola.Config{
			Name: s.Name, Brands: s.ColaBrands, LookbackDays: s.ColaLookbackDays,
			FixturePath: s.Fixture, Logf: o.logf,
		}), nil
	default:
		return nil, fmt.Errorf("source %q: unsupported type %q", s.Name, s.Type)
	}
}

// buildZillapiConnector builds the land connector. The acreage floor and price
// ceiling come from cc (the category's own window) and are pushed UPSTREAM, which
// is a cost control and not just a filter: Zillapi bills one credit per result
// returned, so narrowing before the response is what keeps the bill down. See
// docs/design/2026-07-29-zillapi-land-connector.md.
func buildZillapiConnector(s SourceConfig, cc CategoryConfig, o categoryOpts) (listing.Connector, error) {
	cfg := zillapi.Config{
		Name:         s.Name,
		APIKey:       o.zillapiKey,
		MinLotAcres:  cc.MinAcreageAcres,
		MaxPriceUSD:  int(cc.BudgetCents / 100),
		DaysOnZillow: s.DaysOnZillow,
		MaxItems:     s.MaxItems,
		HTTPClient:   o.http,
		FixturePath:  s.Fixture,
	}
	if s.BBox != nil {
		cfg.BBox = zillapi.BBox{West: s.BBox.West, South: s.BBox.South, East: s.BBox.East, North: s.BBox.North}
	}
	if s.Fixture == "" {
		// Live mode preconditions, checked here so a misconfigured source fails at
		// startup with a clear message instead of burning a call on a 400.
		if s.BBox == nil {
			return nil, fmt.Errorf("source %q: zillapi needs a bbox (upstream rejects a search with no bounding box) or a fixture", s.Name)
		}
		if o.zillapiKey == "" {
			return nil, fmt.Errorf("source %q: zillapi needs NAGUS_ZILLAPI_KEY set", s.Name)
		}
	}
	return zillapi.NewConnector(cfg), nil
}

// buildShopifyConnector builds one store's connector. There are no credentials:
// products.json is a public, unauthenticated storefront feed. Storefronts DO rate
// limit (serverpartdeals returns 429 "local_rate_limited" readily), so pair this
// with a polite interval -- hourly at most per store.
func buildShopifyConnector(s SourceConfig, o categoryOpts) (listing.Connector, error) {
	if s.Fixture == "" && s.BaseURL == "" {
		return nil, fmt.Errorf("source %q: shopify needs baseUrl (the storefront root) or a fixture", s.Name)
	}
	for _, h := range append([]string{s.Collection}, s.Collections...) {
		if h != "" && !shopify.ValidCollectionHandle(h) {
			return nil, fmt.Errorf("source %q: collection %q is not a Shopify handle (lowercase letters, digits, hyphens)", s.Name, h)
		}
	}
	return shopify.NewConnector(shopify.Config{
		Name:                s.Name,
		BaseURL:             s.BaseURL,
		ProductTypePrefixes: s.ProductTypePrefixes,
		IncludeUnavailable:  s.IncludeUnavailable,
		BrandTag:            s.BrandTag,
		SKUIsMPN:            s.SKUIsMPN,
		SKUSuffixes:         s.SKUSuffixes,
		MaxPages:            s.MaxPages,
		Collection:          s.Collection,
		Collections:         s.Collections,
		// Only the wine extractor reads tags (store-declared non-wine,
		// nagus-tmr). Other categories' listings do not carry them: they
		// would reach the fail-closed glovebox gate and every stored offer
		// (serverpartdeals' drive tags run 277-366 characters).
		EmitTags:    s.Category == "wine",
		FixturePath: s.Fixture,
		Logf:        o.logf,
	}), nil
}

// ebayHoldFor bounds how long an eBay listing with no stated end is held after
// its offer is purged (offer.Held; operator decision 2026-11-30).
const ebayHoldFor = offer.MaxHold

// retentionForSource is the per-SOURCE retention policy table. Retention is a
// property of the source's terms, not of the category evaluating it (spec locked
// decision #3), so it is decided here from the source's TYPE rather than inside a
// category bundle.
//
//   - ebay: License 8.1(b) forbids retaining eBay Content past its short public
//     life, so items are purged at 6h and offers use `purge` on the same window.
//     The spec's intended end state is `summarize-decay`, but that requires a
//     compliance judgement about the summary schema and stays OFF until validated.
//   - transient sources (sourceterms: serverpartdeals, ToS s.13): deleted,
//     offers and items alike, once unseen for the expiry grace period, i.e.
//     when the offer is withdrawn or expires (nagus-03bk). Like eBay's purge it
//     also runs after a failed or partial fetch: a cache does not outlive an
//     outage.
//   - everything else: no obligation to forget, so items are not purged and
//     offers are retained in full. Purging them would also have been actively
//     harmful -- a storefront that rate-limits us for a few hours would lose its
//     whole corpus for no reason.
//
// Offers are expired (not deleted) after a grace period of several poll
// intervals, so one failed poll never marks a live catalogue dead.
func retentionForSource(s SourceConfig) (staleAfter time.Duration, ret offer.Retention, expireAfter time.Duration) {
	interval := time.Duration(s.IntervalMinutes) * time.Minute
	if interval <= 0 {
		interval = time.Hour
	}
	// Three missed polls before an offer is considered gone.
	expireAfter = 3 * interval
	if sourceterms.Transient("shopify:"+strings.TrimSpace(s.Name), s.BaseURL) {
		return expireAfter, offer.Retention{Policy: offer.Purge, Window: expireAfter}, expireAfter
	}
	if isMailDealSource(s) {
		// A submitted deal (or a retailer promo product, nagus-3ua) surfaces
		// while its email is inside the lookback window: once no poll
		// refreshes the item it goes (nagus-4uu).
		return max(expireAfter, 24*time.Hour), offer.Retention{Policy: offer.RetainFull}, expireAfter
	}
	switch s.Type {
	case "ebay":
		return category.EbayContentMaxAge,
			offer.Retention{Policy: offer.Purge, Window: category.EbayContentMaxAge, HoldFor: ebayHoldFor},
			expireAfter
	default:
		return 0, offer.Retention{Policy: offer.RetainFull}, expireAfter
	}
}

// buildIngester builds the ingest unit for one source (connector by type,
// bundle by category) and sets the source's URL policy on it (nagus-7i2), on
// evaluating and offer-only ingesters alike.
func buildIngester(s SourceConfig, cc CategoryConfig, st store.Store, o categoryOpts) (*pipeline.Ingester, error) {
	ing, err := buildSourceIngester(s, cc, st, o)
	if err != nil {
		return nil, err
	}
	pol := urlPolicyForSource(s)
	if len(pol.Hosts) == 0 && !anyHostSource(s) && o.logf != nil {
		o.logf("source %q: no host to pin its links to (no baseUrl?); links are checked structurally only", s.Name)
	}
	ing.URLPolicy = &pol
	return ing, nil
}

// buildSourceIngester is buildIngester without the URL policy.
func buildSourceIngester(s SourceConfig, cc CategoryConfig, st store.Store, o categoryOpts) (*pipeline.Ingester, error) {
	if s.DefaultCondition != "" && s.Category != "compute" {
		return nil, fmt.Errorf("source %q: defaultCondition applies to compute sources only", s.Name)
	}
	conn, err := buildConnectorForSource(s, cc, o)
	if err != nil {
		return nil, err
	}
	// A transient source is recognised by id on the read path, where rows
	// carry no link: refuse a name that would hide it (sourceterms).
	if sourceterms.Transient("", s.BaseURL) && !sourceterms.Transient(conn.SourceID(), "") {
		return nil, fmt.Errorf("source %q: %s allows only temporary caching; it must be type shopify with a name starting %q", s.Name, s.BaseURL, "serverpartdeals")
	}
	if s.WineShipsTo != nil && s.Category != "wine" {
		return nil, fmt.Errorf("source %q: wineShipsTo applies to wine sources only", s.Name)
	}
	staleAfter, offerRetention, expireAfter := retentionForSource(s)
	if offerRetention.Policy == offer.RetainFull {
		// Price history of a source we may keep in full is still bounded
		// (nagus-0ta). A purge source's history follows its offer window.
		offerRetention.HistoryWindow = o.priceHistoryWindow
	}

	// OFFER-ONLY source: no category, therefore no evaluation machinery. It
	// records offers and stops (gate-at-eval, nagus-7yq). Refuse to build one
	// when the offer layer is off, because it would fetch on an interval and
	// throw everything away -- a silent no-op is worse than a startup error.
	if s.Category == "" {
		if o.offers == nil {
			return nil, fmt.Errorf("source %q: offer-only sources (no category) need the offer layer enabled", s.Name)
		}
		return &pipeline.Ingester{
			Connector:        conn,
			Offers:           o.offers,
			OfferRetention:   offerRetention,
			OfferExpireAfter: expireAfter,
			Logf:             o.logf,
		}, nil
	}

	switch s.Category {
	case "hdd":
		ing := category.NewHDDIngester(conn, category.HDDDeps{
			Store: st, HTTPClient: o.http, Logf: o.logf, Sanitizer: o.sanitizer,
			StaleAfter: staleAfter, Offers: o.offers,
			OfferRetention: offerRetention, OfferExpireAfter: expireAfter,
		})
		ing.TextHints = s.QuarkTextHints
		withDealLedger(ing, conn)
		if isPromoSource(s) {
			ing.MailStateWindow = promoStateWindow(s)
		}
		return ing, nil
	case "land":
		ing := category.NewLandIngester(conn, category.LandDeps{
			Store: st, Logf: o.logf, Sanitizer: o.sanitizer,
			StaleAfter: staleAfter, Offers: o.offers,
			OfferRetention: offerRetention, OfferExpireAfter: expireAfter,
		})
		ing.TextHints = s.QuarkTextHints
		return ing, nil
	case "wine":
		deps, err := wineDepsFrom(cc, st, o)
		if err != nil {
			return nil, fmt.Errorf("source %q: %w", s.Name, err)
		}
		deps.StaleAfter = staleAfter
		deps.Sanitizer = o.sanitizer
		deps.Offers = o.offers
		deps.OfferRetention = offerRetention
		deps.OfferExpireAfter = expireAfter
		src, err := shipping.NewSource(s.WineChannel, s.Origin)
		if err != nil {
			return nil, fmt.Errorf("source %q: %w (declare wineChannel and origin on the source; shipping legality is a conscious per-source declaration)", s.Name, err)
		}
		deps.Producer = s.WineProducer
		deps.ProducerFromBody = s.ProducerFromBody
		if s.WineShipsTo != nil {
			if len(*s.WineShipsTo) == 0 {
				return nil, fmt.Errorf("source %q: wineShipsTo is empty; omit it to use the default legal model", s.Name)
			}
			deps.ShipsTo = *s.WineShipsTo
		}
		// Name hints to quark need BOTH the global switch and this source's
		// opt-in: the same pair that used to gate LWIN stamping, so the same
		// sources are identified.
		//
		// A deal-submission source is opted in by its type: the sender named
		// the producer on purpose (the deal's brand), which is the review the
		// per-source switch exists for. The global switch still applies.
		//
		// A promo source is opted in the same way: its producer is the brand
		// both vision reads agreed on, and it reaches quark only after the
		// gate passed the listing.
		deps.LWINStamp = deps.LWINStamp && (s.LWINStamp || isMailDealSource(s))
		ing, err := category.NewWineIngester(conn, src, deps)
		if err != nil {
			return nil, fmt.Errorf("source %q: %w", s.Name, err)
		}
		withDealLedger(ing, conn)
		if isPromoSource(s) {
			ing.MailStateWindow = promoStateWindow(s)
		}
		return ing, nil
	case "compute":
		ing, err := category.NewComputeIngester(conn, category.ComputeDeps{
			Store: st, Logf: o.logf, Sanitizer: o.sanitizer, DefaultCondition: s.DefaultCondition,
			BudgetCents: cc.BudgetCents, StaleAfter: staleAfter, Offers: o.offers,
			OfferRetention: offerRetention, OfferExpireAfter: expireAfter,
		})
		if err != nil {
			return nil, fmt.Errorf("source %q: %w", s.Name, err)
		}
		return ing, nil
	case "release":
		// A release signal is not an offer: no offer layer, no retention purge.
		return category.NewReleaseIngester(conn, category.ReleaseDeps{Store: st, Logf: o.logf, Sanitizer: o.sanitizer}), nil
	default:
		return nil, fmt.Errorf("source %q: unsupported category %q", s.Name, s.Category)
	}
}

// withDealLedger settles a deal source's submitted lines after each ingest
// pass (the deal_submission_status ledger). A no-op for other sources.
func withDealLedger(ing *pipeline.Ingester, conn listing.Connector) {
	if hub := dealHubOf(conn); hub != nil {
		ing.AfterIngest = hub.Ledger.AfterIngest(ing.SourceID())
	}
	// A promo source counts its gate and category drops (nagus-3ua).
	if m := promoMetricsOf(conn); m != nil {
		src := ing.SourceID()
		ing.AfterIngest = func(_ context.Context, res pipeline.IngestResult) { m.ObserveIngest(src, res) }
	}
}

// buildSurface builds the surface unit for one category from its config.
func buildSurface(cat string, cc CategoryConfig, st store.Store, o categoryOpts) (*pipeline.Surface, error) {
	switch cat {
	case "hdd":
		deps := category.HDDDeps{Store: st, HTTPClient: o.http, MinCapacityTB: cc.MinCapacityTB, Logf: o.logf}
		if o.hddOffline {
			deps.Reference = demoReference
		}
		return category.NewHDDSurface(deps), nil
	case "land":
		deps := category.LandDeps{
			Store: st, HTTPClient: o.http, Logf: o.logf,
			Score: category.LandScoreConfig{BudgetCents: cc.BudgetCents, MinAcreageAcres: cc.MinAcreageAcres, MaxAcreageAcres: cc.MaxAcreageAcres},
		}
		if o.rentcastKey != "" {
			deps.Parcel = parcel.NewRentcastProvider(o.http, o.rentcastKey)
		}
		return category.NewLandSurface(deps), nil
	case "wine":
		deps, err := wineDepsFrom(cc, st, o)
		if err != nil {
			return nil, err
		}
		return category.NewWineSurface(deps), nil
	case "compute":
		return category.NewComputeSurface(category.ComputeDeps{
			Store: st, BudgetCents: cc.BudgetCents, Logf: o.logf, Score: cc.computeScore(), Tally: o.computeTally,
		}), nil
	case "release":
		return category.NewReleaseSurface(category.ReleaseDeps{Store: st, FreshDays: cc.ReleaseFreshDays, Logf: o.logf}), nil
	default:
		return nil, fmt.Errorf("unsupported category %q", cat)
	}
}

// buildEbaySource builds an eBay source's connector. A hdd source keeps its
// default query and its unchanged request. A compute source must state its own
// query and eBay category names (no default: it would search all of eBay), asks
// for fixed-price non-parts listings, and resolves the names to ids now, so an
// unknown name fails startup.
func buildEbaySource(s SourceConfig, o categoryOpts) (listing.Connector, error) {
	compute := s.Category == "compute"
	if !compute && len(s.EbayCategories) > 0 {
		return nil, fmt.Errorf("source %q: ebayCategories applies to compute sources only", s.Name)
	}
	base := ebay.Config{BaseURL: o.ebayBaseURL, OAuthURL: o.ebayOAuthURL, HTTPClient: o.http}
	query := orDefault(s.Query, "internal hard drive")
	if compute {
		if strings.TrimSpace(s.Query) == "" {
			return nil, fmt.Errorf("source %q: an eBay compute source needs a query (one product family, e.g. \"thinkcentre tiny m920q\")", s.Name)
		}
		if len(s.EbayCategories) == 0 {
			return nil, fmt.Errorf("source %q: an eBay compute source needs ebayCategories (eBay category names)", s.Name)
		}
		base.Filter = computeEbayFilter
	}
	if s.Fixture == "" && o.ebayBudgets != nil && o.ebayClientID != "" {
		base.Budget = o.ebayBudgets.forKey(o.ebayClientID, int(envInt64("NAGUS_EBAY_DAILY_BUDGET", 0)))
	}
	conn, err := buildEbayConnectorWith(base, s.Name, s.Fixture, o.ebayClientID, o.ebaySecret, query, "EBAY_US", orInt(s.Limit, 50))
	if err != nil {
		return nil, fmt.Errorf("source %q: %w", s.Name, err)
	}
	if compute && s.Fixture == "" {
		ec := conn.(*ebay.Connector)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cats, err := ec.ResolveCategories(ctx, s.EbayCategories)
		if err != nil {
			return nil, fmt.Errorf("source %q: %w", s.Name, err)
		}
		ids := make([]string, len(cats))
		for i, c := range cats {
			ids[i] = c.ID
			if o.logf != nil {
				o.logf("source %q: eBay category %q resolved to id %s", s.Name, c.Name, c.ID)
			}
		}
		ec.SetCategoryIDs(ids)
	}
	return conn, nil
}
