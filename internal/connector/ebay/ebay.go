// Package ebay implements a nagus-direct listing.Connector over the eBay
// Browse API (item_summary/search), producing normalized-but-raw
// listing.Raw records for HDD/storage-adjacent queries. It is the
// common-denominator durables source: no scraping, no glovebox connector
// hop, just OAuth2 client-credentials + a REST search mapped straight into
// Raw.
//
// # Live-data caveat (researched 2026-07-01)
//
// eBay tightened its Developer Program / API ToS against AI-agent traffic in
// February 2026. Full production access to Browse search data is gated
// behind EPN (eBay Partner Network) partner approval plus an "Application
// Growth Check" -- a free/basic developer keyset may return throttled,
// limited, or empty itemSummaries until that approval lands. That approval
// is a separate, human-gated step outside this repo; this connector cannot
// and does not assert live completeness. It is proven here entirely offline:
// against an httptest.Server standing in for api.ebay.com, and via
// FixturePath, which reads a canned item_summary/search response from disk
// and never touches the network. Once/if an approved keyset exists, point
// Config.BaseURL/OAuthURL at the real eBay hosts (the defaults) and supply
// real credentials; no code change is required.
//
// A future option, if EPN approval proves too slow or too narrow, is a paid
// third-party scraping wrapper (e.g. Apify's eBay actors, Bright Data) sitting
// behind the same listing.Connector interface -- out of scope here.
//
// # Trust boundary
//
// Title, Body, and Aspects values on the emitted Raw are UNTRUSTED free text
// per internal/listing's contract; this connector does no sanitization, only
// field mapping. PriceCents, Currency, and the source condition code are
// structured scalars and pass through unchanged.
package ebay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/leftathome/nagus/internal/listing"
)

// SourceID is the stable connector identity stamped onto every Raw this
// package emits.
const SourceID = "ebay"

// Default production endpoints. Both are overridable on Config so tests (and
// any future paid-wrapper swap) can point elsewhere without touching code.
const (
	// DefaultBaseURL is the eBay API host; Browse search is served under
	// /buy/browse/v1/item_summary/search off this base.
	DefaultBaseURL = "https://api.ebay.com"
	// DefaultOAuthURL is eBay's OAuth2 client-credentials token endpoint.
	DefaultOAuthURL = "https://api.ebay.com/identity/v1/oauth2/token"
	// DefaultSandboxBaseURL / DefaultSandboxOAuthURL are the eBay Sandbox hosts.
	// The Sandbox is a separate test environment (License 8.4): exercising it does
	// NOT consume the production daily call budget and is not circumvention.
	DefaultSandboxBaseURL  = "https://api.sandbox.ebay.com"
	DefaultSandboxOAuthURL = "https://api.sandbox.ebay.com/identity/v1/oauth2/token"
	// DefaultMarketplaceID is used when Config.MarketplaceID is empty.
	DefaultMarketplaceID = "EBAY_US"
	// DefaultLimit is used when Config.Limit is <= 0.
	DefaultLimit = 50
	// oauthScope is the Browse API's read scope for client-credentials auth.
	oauthScope = "https://api.ebay.com/oauth/api_scope"
	// tokenSafetyMargin is subtracted from the token's reported lifetime so
	// Fetch refreshes slightly before the real expiry rather than racing it.
	tokenSafetyMargin = 60 * time.Second
)

// Config configures a Connector. ClientID and ClientSecret are credentials:
// the caller reads them from its own secret store (Vault, per repo policy)
// and passes them in at construction -- this package never reads env vars or
// files for them itself, and they must never be hardcoded or committed.
type Config struct {
	// Name is the operator-chosen unique source name in a multi-source
	// deployment. When set, SourceID() returns "ebay:<Name>" so several eBay
	// sources in one deployment have distinct identities (freshness purge is
	// scoped by SourceID, so a shared "ebay" would make them purge each other).
	// Empty -> the bare "ebay" identity (single-source / back-compat).
	Name string

	// ClientID and ClientSecret are the eBay application's OAuth2
	// client-credentials pair.
	ClientID     string
	ClientSecret string

	// MarketplaceID selects the eBay marketplace to search, e.g. "EBAY_US".
	// Defaults to DefaultMarketplaceID if empty.
	MarketplaceID string

	// Query is the Browse search term(s), e.g. "internal hard drive".
	Query string
	// Filter is an optional raw eBay Browse "filter" query parameter value
	// (e.g. "price:[50..300],conditionIds:{1000|2500}"), passed through
	// unmodified when non-empty.
	Filter string
	// CategoryIDs, when non-empty, narrows the search to these eBay leaf/branch
	// category ids (the Browse "category_ids" parameter). Empty leaves the
	// request unchanged (the hdd source's shape).
	CategoryIDs []string
	// Limit is the max number of results requested per Fetch. Defaults to
	// DefaultLimit when <= 0.
	Limit int

	// HTTPClient performs HTTP requests. Defaults to http.DefaultClient.
	HTTPClient *http.Client
	// BaseURL is the eBay API host for Browse search. Defaults to
	// DefaultBaseURL; override with an httptest.Server URL in tests.
	BaseURL string
	// OAuthURL is the OAuth2 client-credentials token endpoint. Defaults to
	// DefaultOAuthURL; override with an httptest.Server URL in tests.
	OAuthURL string
	// Now returns the current time; used for token-expiry bookkeeping and
	// stamped onto every emitted Raw.SeenAt. Defaults to time.Now.
	Now func() time.Time

	// DailyBudget caps the number of eBay API calls (OAuth + search) this
	// connector makes per UTC day. Defaults to DefaultDailyBudget. When the
	// budget (or an eBay-reported remaining count) is spent, Fetch returns
	// ErrBudgetExhausted and makes no further calls until the next window.
	DailyBudget int

	// Budget, when non-nil, is used instead of a private one built from
	// DailyBudget. eBay's call limit belongs to the KEYSET, not to a source, so
	// every source sharing a client id must share one Budget (see NewBudget).
	Budget *Budget

	// FixturePath, when non-empty, makes Fetch read a local JSON file (the
	// same item_summary/search response shape eBay returns) instead of
	// making any network call -- the offline proving path required while
	// live production access is gated (see package doc).
	FixturePath string

	// Sandbox routes calls to eBay's Sandbox environment when BaseURL/OAuthURL
	// are not explicitly set. Use with sandbox Application Keys to validate
	// against the real eBay APIs without spending the production call budget.
	Sandbox bool

	// SellerProfile, when non-nil, enables a per-seller second-call enrichment
	// (account age, recent-sales proxy) during network fetches. The seller
	// username is passed to it transiently and is never persisted. Nil disables
	// the feature (and its extra API calls); it is off by default because each
	// distinct seller costs one budgeted call.
	SellerProfile SellerProfileSource
}

// Connector implements listing.Connector over the eBay Browse API.
type Connector struct {
	cfg    Config
	budget *callBudget

	mu           sync.Mutex
	accessToken  string
	tokenExpiry  time.Time
	lastComplete bool
}

// FetchComplete reports whether the most recent Fetch retrieved every item
// the Browse API reported matching the query, rather than stopping short at
// Config.Limit with more results still behind it.
//
// It exists because CALLERS MUST NOT DRAW ABSENCE CONCLUSIONS FROM A PARTIAL
// FETCH. "This offer did not appear, so it is gone" is only sound if we
// actually looked at everything; unlike Shopify's connector, this one issues
// a single search call capped at Config.Limit rather than walking pages, so
// a query matching more items than Limit is inherently a partial fetch. After
// such a page this reports false, and acting on it (expiring offers that
// merely fell outside the page) would expire live, purchasable listings.
func (c *Connector) FetchComplete() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastComplete
}

// NewConnector builds a Connector from cfg, filling in defaults for any
// unset seam. It does not validate credentials -- an OAuth or search
// failure surfaces from Fetch.
func NewConnector(cfg Config) *Connector {
	if cfg.MarketplaceID == "" {
		cfg.MarketplaceID = DefaultMarketplaceID
	}
	if cfg.Limit <= 0 {
		cfg.Limit = DefaultLimit
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = http.DefaultClient
	}
	// An explicit URL always wins; otherwise pick the production or sandbox host.
	if cfg.BaseURL == "" {
		cfg.BaseURL = DefaultBaseURL
		if cfg.Sandbox {
			cfg.BaseURL = DefaultSandboxBaseURL
		}
	}
	if cfg.OAuthURL == "" {
		cfg.OAuthURL = DefaultOAuthURL
		if cfg.Sandbox {
			cfg.OAuthURL = DefaultSandboxOAuthURL
		}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	b := cfg.Budget
	if b == nil {
		b = newCallBudget(cfg.DailyBudget, cfg.Now)
	}
	return &Connector{cfg: cfg, budget: b}
}

// BudgetStats returns a snapshot of this connector's eBay API-call budget usage,
// for metrics.
func (c *Connector) BudgetStats() BudgetStats {
	return c.budget.stats()
}

// SourceID returns the connector identity stamped onto every Raw this Connector
// emits. With a configured Config.Name it is "ebay:<Name>" (unique per source in
// a multi-source deployment); without one it is the bare "ebay" constant.
func (c *Connector) SourceID() string {
	if c.cfg.Name != "" {
		return SourceID + ":" + c.cfg.Name
	}
	return SourceID
}

// Fetch returns the current Browse search results as listing.Raw. When
// Config.FixturePath is set, Fetch reads that file instead of calling the
// network at all (neither OAuth nor search); this is the offline proving
// path documented at package level.
func (c *Connector) Fetch(ctx context.Context) ([]listing.Raw, error) {
	var resp browseSearchResponse
	var browseToken string // reused as the profile-lookup auth (IAF token)
	if c.cfg.FixturePath != "" {
		data, err := os.ReadFile(c.cfg.FixturePath)
		if err != nil {
			return nil, fmt.Errorf("ebay: read fixture %s: %w", c.cfg.FixturePath, err)
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return nil, fmt.Errorf("ebay: decode fixture %s: %w", c.cfg.FixturePath, err)
		}
	} else {
		token, err := c.token(ctx)
		if err != nil {
			return nil, fmt.Errorf("ebay: get token: %w", err)
		}
		browseToken = token
		resp, err = c.search(ctx, token)
		if err != nil {
			return nil, fmt.Errorf("ebay: search: %w", err)
		}
	}

	// The Browse API's reported total is the ONLY signal that this single,
	// unpaginated call saw everything: total<=0 means eBay did not report a
	// bound (nothing to compare against, so treat it as complete -- this
	// matches the connector's prior behavior of trusting whatever came
	// back), otherwise complete only if the page returned at least that many
	// summaries.
	c.mu.Lock()
	c.lastComplete = resp.Total <= 0 || len(resp.ItemSummaries) >= resp.Total
	c.mu.Unlock()

	now := c.cfg.Now()
	// Second-call seller enrichment runs only on the network path (never in the
	// offline fixture path) and only when a source is configured. The cache is
	// per-fetch: it dedupes repeat sellers and is discarded when Fetch returns,
	// so no per-seller state accumulates across runs (snapshot-only).
	enrich := c.cfg.FixturePath == "" && c.cfg.SellerProfile != nil
	profileCache := map[string]sellerProfileResult{}
	raws := make([]listing.Raw, 0, len(resp.ItemSummaries))
	for _, is := range resp.ItemSummaries {
		r, ok := mapItemSummary(is, c.SourceID(), now)
		if !ok {
			// No itemId: cannot form provenance (SourceKey), so this item
			// cannot become a valid Raw. Skip rather than emit a broken record.
			continue
		}
		if enrich && is.Seller != nil && is.Seller.Username != "" {
			c.enrichSellerProfile(ctx, is.Seller.Username, browseToken, r.Aspects, profileCache)
		}
		raws = append(raws, r)
	}
	return raws, nil
}

// --- OAuth2 client-credentials -----------------------------------------------

type oauthTokenResponse struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int64  `json:"expires_in"`
	TokenType   string `json:"token_type"`
}

// token returns a cached access token if it is still valid, otherwise
// fetches a fresh one via the OAuth2 client-credentials grant and caches it
// until near its reported expiry (using Config.Now, so tests are
// deterministic).
func (c *Connector) token(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.cfg.Now()
	if c.accessToken != "" && now.Before(c.tokenExpiry) {
		return c.accessToken, nil
	}

	body := url.Values{
		"grant_type": {"client_credentials"},
		"scope":      {oauthScope},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.OAuthURL, strings.NewReader(body.Encode()))
	if err != nil {
		return "", fmt.Errorf("build token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	creds := base64.StdEncoding.EncodeToString([]byte(c.cfg.ClientID + ":" + c.cfg.ClientSecret))
	req.Header.Set("Authorization", "Basic "+creds)

	// Account for this call against the daily budget BEFORE making it; refuse
	// (rather than circumvent) once the budget or eBay-reported remaining is spent.
	if err := c.budget.reserve(); err != nil {
		return "", err
	}
	resp, err := c.cfg.HTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("token request: %w", err)
	}
	defer resp.Body.Close()
	c.budget.observeRateHeaders(resp.Header)

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read token response body: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("token endpoint returned status %d: %s", resp.StatusCode, truncate(data, 200))
	}

	var parsed oauthTokenResponse
	if err := json.Unmarshal(data, &parsed); err != nil {
		return "", fmt.Errorf("decode token response: %w", err)
	}
	if parsed.AccessToken == "" {
		return "", errors.New("token response had no access_token")
	}

	c.accessToken = parsed.AccessToken
	expiresIn := time.Duration(parsed.ExpiresIn) * time.Second
	c.tokenExpiry = now.Add(expiresIn - tokenSafetyMargin)
	return c.accessToken, nil
}

// --- Browse search ------------------------------------------------------------

type browseSearchResponse struct {
	Total         int           `json:"total"`
	ItemSummaries []itemSummary `json:"itemSummaries"`
}

type itemSummary struct {
	ItemID       string        `json:"itemId"`
	Title        string        `json:"title"`
	ItemWebURL   string        `json:"itemWebUrl"`
	Condition    string        `json:"condition"`
	ConditionID  string        `json:"conditionId"`
	Price        *itemPrice    `json:"price"`
	Seller       *itemSeller   `json:"seller"`
	ItemLocation *itemLocation `json:"itemLocation"`
	// BuyingOptions lists how the item can be bought: FIXED_PRICE, AUCTION,
	// BEST_OFFER, CLASSIFIED_AD. A search with no buyingOptions filter returns
	// only listings that include FIXED_PRICE.
	BuyingOptions []string `json:"buyingOptions"`
	// ItemEndDate (UTC, RFC 3339) is when an AUCTION ends -- or, for a
	// fixed-price listing, when it already ended. Both are returned by the
	// plain item_summary/search call; no fieldgroups value is needed.
	ItemEndDate string `json:"itemEndDate"`
}

type itemPrice struct {
	Value    string `json:"value"`
	Currency string `json:"currency"`
}

// itemSeller carries eBay's PUBLIC seller-quality signals. FeedbackPercentage
// and FeedbackScore are bucketed and persisted (coarse tiers). Username is
// decoded ONLY to serve as a transient argument to the optional second-call
// profile lookup (Config.SellerProfile); it is never emitted as an aspect and
// never persisted -- nagus stores no eBay user PII (see SECURITY.md).
type itemSeller struct {
	Username           string `json:"username"`
	FeedbackPercentage string `json:"feedbackPercentage"`
	FeedbackScore      *int   `json:"feedbackScore"` // pointer: distinguish absent from a real 0 (new seller)
}

type itemLocation struct {
	Country string `json:"country"`
}

// search calls GET {BaseURL}/buy/browse/v1/item_summary/search?q=...&limit=...[&filter=...]
// with the given bearer token, and decodes the response.
func (c *Connector) search(ctx context.Context, token string) (browseSearchResponse, error) {
	q := url.Values{}
	q.Set("q", c.cfg.Query)
	q.Set("limit", strconv.Itoa(c.cfg.Limit))
	if c.cfg.Filter != "" {
		q.Set("filter", c.cfg.Filter)
	}
	if len(c.cfg.CategoryIDs) > 0 {
		q.Set("category_ids", strings.Join(c.cfg.CategoryIDs, ","))
	}
	reqURL := strings.TrimRight(c.cfg.BaseURL, "/") + "/buy/browse/v1/item_summary/search?" + q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return browseSearchResponse{}, fmt.Errorf("build search request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-EBAY-C-MARKETPLACE-ID", c.cfg.MarketplaceID)
	req.Header.Set("Accept", "application/json")

	if err := c.budget.reserve(); err != nil {
		return browseSearchResponse{}, err
	}
	resp, err := c.cfg.HTTPClient.Do(req)
	if err != nil {
		return browseSearchResponse{}, fmt.Errorf("search request: %w", err)
	}
	defer resp.Body.Close()
	c.budget.observeRateHeaders(resp.Header)

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return browseSearchResponse{}, fmt.Errorf("read search response body: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return browseSearchResponse{}, fmt.Errorf("search endpoint returned status %d: %s", resp.StatusCode, truncate(data, 200))
	}

	var parsed browseSearchResponse
	if err := json.Unmarshal(data, &parsed); err != nil {
		return browseSearchResponse{}, fmt.Errorf("decode search response: %w", err)
	}
	return parsed, nil
}

// --- mapping --------------------------------------------------------------

// mapItemSummary converts one Browse itemSummary into a listing.Raw. It
// returns ok=false when the item has no itemId: without it there is no
// source-native key to stamp as provenance (Raw.SourceKey), so the item
// cannot become a valid Raw and must be skipped rather than emitted broken.
//
// Body is left empty: item_summary/search does not return a description:
// that requires a follow-up call to Browse's getItem detail endpoint
// (GET /buy/browse/v1/item/{itemId}), which is a future enrichment step, not
// part of this connector's single search call.
func mapItemSummary(is itemSummary, sourceID string, now time.Time) (listing.Raw, bool) {
	if strings.TrimSpace(is.ItemID) == "" {
		return listing.Raw{}, false
	}

	var priceCents int64
	var currency string
	if is.Price != nil {
		var err error
		priceCents, err = parsePriceToCents(is.Price.Value)
		if err != nil {
			// A malformed price string is untrusted-source noise, not a
			// reason to drop otherwise-usable provenance; leave PriceCents
			// at 0 ("unknown"), per Raw's documented convention.
			priceCents = 0
		}
		currency = is.Price.Currency
	}

	conditionRaw := is.ConditionID
	if conditionRaw == "" {
		conditionRaw = is.Condition
	}

	aspects := map[string]string{}
	if is.Condition != "" {
		aspects["condition"] = is.Condition
	}
	if is.ConditionID != "" {
		aspects["conditionId"] = is.ConditionID
	}
	// Surface eBay's PUBLIC seller-quality fields for downstream bucketing. We
	// deliberately do NOT surface the seller username: it is eBay user PII, and
	// nagus stores none (Marketplace Account Deletion opt-out, see SECURITY.md).
	// The extract stage maps these raw values to coarse, non-identifying tiers;
	// the raw values themselves are never persisted.
	if is.Seller != nil {
		if is.Seller.FeedbackPercentage != "" {
			aspects["seller_feedback_pct"] = is.Seller.FeedbackPercentage
		}
		if is.Seller.FeedbackScore != nil {
			aspects["seller_feedback_score"] = strconv.Itoa(*is.Seller.FeedbackScore)
		}
	}
	if is.ItemLocation != nil && is.ItemLocation.Country != "" {
		aspects["item_location_country"] = is.ItemLocation.Country
	}
	if len(is.BuyingOptions) > 0 {
		aspects["buying_options"] = strings.Join(is.BuyingOptions, ",")
	}

	return listing.Raw{
		SourceID:     sourceID,
		SourceKey:    is.ItemID,
		SourceURL:    is.ItemWebURL,
		Title:        is.Title,
		Body:         "",
		PriceCents:   priceCents,
		Currency:     currency,
		ConditionRaw: conditionRaw,
		Aspects:      aspects,
		SeenAt:       now,
		EndsAt:       auctionEnd(is),
	}, true
}

// auctionEnd is the end time eBay STATES for this listing, or zero. Only an
// auction has one: an active fixed-price listing has no committed end (a
// Good 'Til Cancelled listing renews monthly), so an itemEndDate on one is
// not treated as a fact and the listing keeps nagus's assumed expiry.
func auctionEnd(is itemSummary) time.Time {
	if is.ItemEndDate == "" || !slices.Contains(is.BuyingOptions, "AUCTION") {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, is.ItemEndDate)
	// Stores keep nanoseconds in an int64, which ends in 2262.
	if err != nil || t.Year() < 2000 || t.Year() > 2200 {
		return time.Time{}
	}
	return t.UTC()
}

// parsePriceToCents converts an eBay Browse price.value decimal string in
// major units (e.g. "129.99", "89.5", "10") into integer minor units
// (cents), without float rounding loss. It parses the integer dollar part
// and the fractional cents part separately: a missing fraction means 0
// cents, a single fractional digit is treated as a tenths-of-a-dollar value
// (right-padded with a zero, e.g. "89.5" -> 8950), and any fractional digits
// beyond two are truncated (currency has no smaller unit here).
func parsePriceToCents(value string) (int64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, errors.New("empty price value")
	}

	neg := false
	if strings.HasPrefix(value, "-") {
		neg = true
		value = value[1:]
	}

	whole, frac, hasFrac := strings.Cut(value, ".")
	if whole == "" {
		whole = "0"
	}
	dollars, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse dollars from %q: %w", value, err)
	}

	var cents int64
	if hasFrac {
		switch {
		case len(frac) == 0:
			cents = 0
		case len(frac) == 1:
			frac += "0"
			fallthrough
		default:
			c, err := strconv.ParseInt(frac[:2], 10, 64)
			if err != nil {
				return 0, fmt.Errorf("parse cents from %q: %w", value, err)
			}
			cents = c
		}
	}

	total := dollars*100 + cents
	if neg {
		total = -total
	}
	return total, nil
}

func truncate(b []byte, n int) string {
	s := string(b)
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
