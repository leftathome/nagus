package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/leftathome/nagus/internal/category"
	"github.com/leftathome/nagus/internal/connector/ebay"
	"github.com/leftathome/nagus/internal/connector/imapmail"
	"github.com/leftathome/nagus/internal/deal"
	"github.com/leftathome/nagus/internal/enrich"
	"github.com/leftathome/nagus/internal/item"
	"github.com/leftathome/nagus/internal/listing"
	"github.com/leftathome/nagus/internal/offer"
	"github.com/leftathome/nagus/internal/pipeline"
	"github.com/leftathome/nagus/internal/promo"
	"github.com/leftathome/nagus/internal/store"
	valcompute "github.com/leftathome/nagus/internal/valuation/compute"
	"github.com/leftathome/nagus/internal/watch"
)

// server holds the wired pipeline behind the read-only HTTP surface. This is
// the deployable workload: one process that (optionally) ingests on an interval
// and serves search_items / get_item. It is READ-ONLY over the store -- it
// surfaces candidates, it never acts (eyes, not hands; design section 11).
type server struct {
	// enricher is the asynchronous quark resolution pass; nil when off.
	enricher *enrich.Enricher
	// sanitizer is the glovebox gate every listing crosses; nil = Passthrough.
	sanitizer       listing.Sanitizer
	ingesters       []*pipeline.Ingester
	surfaces        map[string]*pipeline.Surface
	store           store.Store
	defaultCategory string // "" when >1 category and no explicit default
	watches         watch.Config
	// offers is the offer layer, nil when off. Read to stamp quark's product
	// id and the offer timing onto rows (withOffers), and by get_item.
	offers offer.Store
	// sourcePolicies is each source's expiry rule, keyed by SourceID, for a
	// row's expires_at (timingFor). A source missing here states no assumed
	// expiry.
	sourcePolicies map[string]sourcePolicy
	// now is the clock new_deals validates since against; nil = time.Now.
	now func() time.Time
	// deals is the deal-submission hub (nagus-4uu); nil when no deal source
	// is configured. Read by the deal_submission_* MCP tools and /metrics.
	deals *deal.Hub
	// promo is the metrics of the promo-vision-v1 sources (nagus-3ua); nil
	// when none is configured.
	promo *promo.Metrics
	// janitor is the deals mailbox janitor (nagus-c0s); nil when off.
	janitor *imapmail.Janitor
	// computeTally is the compute outcome gauge of the latest surface pass; nil when off.
	computeTally *valcompute.Tally
	// serveUngatedText serves the text of sources that crossed only the
	// in-process Passthrough (NAGUS_DEV_SERVE_UNGATED_TEXT, local development
	// only; nagus-rgf). Off: such rows are served with text withheld.
	serveUngatedText bool
}

func (s *server) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// resolveCategory applies the absent-category rule: empty -> the single
// configured category if exactly one, else defaultCategory, else ("",false).
func (s *server) resolveCategory(req string) (string, bool) {
	if req != "" {
		_, ok := s.surfaces[req]
		return req, ok
	}
	if s.defaultCategory != "" {
		if _, ok := s.surfaces[s.defaultCategory]; ok {
			return s.defaultCategory, true
		}
	}
	if len(s.surfaces) == 1 {
		for k := range s.surfaces {
			return k, true
		}
	}
	return "", false
}

// categoryNames returns the configured category names, sorted (for error text).
func (s *server) categoryNames() []string {
	names := make([]string, 0, len(s.surfaces))
	for k := range s.surfaces {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

func (s *server) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ready"))
	})
	mux.HandleFunc("/search", s.handleSearch)
	mux.HandleFunc("/item", s.handleItem)
	mux.HandleFunc("/watches", s.handleWatches)
	// The nagus.deal/v1 JSON Schema, read-only (nagus-4uu).
	mux.HandleFunc(deal.SchemaPath, handleDealSchema)
	// Every method reaches the kit's server, which answers a non-POST with 405
	// and an Allow header (the streamable HTTP transport's "no SSE stream").
	mux.Handle("/mcp", s.mustMCPServer())
	mux.HandleFunc("/metrics", s.handleMetrics)
	return mux
}

// handleMetrics emits Prometheus-text metrics. Currently it reports the eBay API
// call budget (License 2.4: we track usage against the ~5k/day production cap and
// never circumvent it). When the source is not the eBay connector (e.g. a land
// source), there is no budget to report and the body is empty.
func (s *server) handleMetrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	// Collect the eBay ingesters first so each metric family's HELP/TYPE lines
	// are emitted at most once (Prometheus text format forbids repeating them
	// per label series), while the per-source sample lines still loop below.
	type ebaySource struct {
		src string
		st  ebay.BudgetStats
	}
	var ebaySources []ebaySource
	for _, ing := range s.ingesters {
		ec, ok := ing.Connector.(*ebay.Connector)
		if !ok {
			continue
		}
		ebaySources = append(ebaySources, ebaySource{src: ing.SourceID(), st: ec.BudgetStats()})
	}
	if s.enricher != nil {
		writeEnrichMetrics(w, s.enricher.Snapshot())
	}
	if s.sanitizer != nil {
		writeSanitizeMetrics(w, s.sanitizer)
	}
	if s.deals != nil {
		s.deals.Ledger.WriteMetrics(w)
	}
	if s.promo != nil {
		s.promo.WriteMetrics(w)
	}
	writeIMAPAuthMetrics(w, s.ingesters)
	writeURLDropMetrics(w, s.ingesters)
	writeJanitorMetrics(w, s.janitor)
	if s.computeTally != nil {
		s.computeTally.WriteMetrics(w)
	}
	if len(ebaySources) == 0 {
		return
	}
	fmt.Fprintf(w, "# HELP nagus_ebay_api_calls_budget Configured daily eBay API call budget.\n")
	fmt.Fprintf(w, "# TYPE nagus_ebay_api_calls_budget gauge\n")
	fmt.Fprintf(w, "# HELP nagus_ebay_api_calls_used eBay API calls used today.\n")
	fmt.Fprintf(w, "# TYPE nagus_ebay_api_calls_used gauge\n")
	fmt.Fprintf(w, "# HELP nagus_ebay_api_calls_remaining eBay API calls remaining today.\n")
	fmt.Fprintf(w, "# TYPE nagus_ebay_api_calls_remaining gauge\n")
	for _, es := range ebaySources {
		fmt.Fprintf(w, "nagus_ebay_api_calls_budget{source=%q} %d\n", es.src, es.st.Budget)
		fmt.Fprintf(w, "nagus_ebay_api_calls_used{source=%q} %d\n", es.src, es.st.Used)
		fmt.Fprintf(w, "nagus_ebay_api_calls_remaining{source=%q} %d\n", es.src, es.st.Remaining)
	}
}

// searchRow is the typed JSON shape returned by /search (search_items). It is
// deliberately typed fields plus one quoted free-text title (safe as data).
type searchRow struct {
	Rank       int     `json:"rank"`
	ID         string  `json:"id"`
	Verdict    string  `json:"verdict"`
	Score      float64 `json:"score"`
	Rationale  string  `json:"rationale"`
	PriceCents int64   `json:"price_cents"`
	Currency   string  `json:"currency"`
	CapacityTB string  `json:"capacity_tb"`
	// Category is the item's category, so a consumer can format per category.
	Category string `json:"category,omitempty"`
	// Details are category attributes a message or agent needs (vintage,
	// varietal, discount, acreage, ...): a fixed whitelist of short extracted
	// values (rowDetailKeys), never free text beyond what Title already is.
	Details map[string]string `json:"details,omitempty"`
	// ProductID is quark's product id for this listing's offer, when quark
	// resolved it. Two rows with one ProductID are the same PRODUCT -- for
	// wine, the same wine (an LWIN-7), NOT the same vintage. Compare offers
	// on ComparisonKey, never on ProductID.
	ProductID string `json:"product_id,omitempty"`
	// ComparisonKey is what two rows must share to be the same thing at
	// different sellers (offer.ComparisonKey): the product id, plus the
	// vintage for a wine whose year matters. Empty when the row must not be
	// compared with any other -- a vintage wine whose listing names no year.
	ComparisonKey string `json:"comparison_key,omitempty"`
	// VintageStatus is, for wine, "vintage", "non_vintage" or
	// "vintage_unknown" (see offer.ComparisonKey); empty otherwise.
	VintageStatus string `json:"vintage_status,omitempty"`
	Condition     string `json:"condition"`
	Title         string `json:"title"`
	SourceURL     string `json:"source_url"`
	// The offer fields (first_seen_at, last_seen_at, price_changed_at,
	// lowest_price_cents, offer_status, expires_at + expires_basis, ...),
	// absent when the row has no offer (timing.go).
	*OfferTiming
	// NewReason and NewReasons are set by new_deals only: why the row is new
	// since the caller's timestamp. NewReasons lists every reason in event
	// order ("first_seen", "price_drop"); NewReason is the latest of them.
	NewReason  string   `json:"new_reason,omitempty"`
	NewReasons []string `json:"new_reasons,omitempty"`
	// TextWithheld is set when the row's text was not vetted by glovebox:
	// "ungated_source" (an offer-only or no longer configured source,
	// nagus-7i2) or "no_glovebox_gate" (no glovebox configured, nagus-rgf).
	// Title is then empty and details keeps only constrained values. Absent
	// on every row of a glovebox-gated source.
	TextWithheld string `json:"text_withheld,omitempty"`
}

// itemView is get_item's and /item's answer: the stored item unchanged (its
// seen_at is the LAST poll, kept for compatibility) plus the offer fields.
type itemView struct {
	item.Item
	*OfferTiming
	// RecentPrices is the listing's newest recorded price points (nagus-0ta),
	// oldest first; absent when the offer layer is off or none are recorded.
	RecentPrices []recentPriceView `json:"recent_prices,omitempty"`
	// TextWithheld: see searchRow.TextWithheld. On an item, canonical_id and
	// tokens are withheld too, and attributes keeps only constrained values.
	TextWithheld string `json:"text_withheld,omitempty"`
}

// itemWithOffer reads one item and, with the offer layer on, its offer's
// fields. The offer read is NOT optional enrichment here: a get_item of an
// expired listing must say so, so a failed offer read fails the lookup.
func (s *server) itemWithOffer(ctx context.Context, id string) (itemView, bool, error) {
	it, ok, err := s.store.Get(ctx, id)
	if err != nil || !ok {
		return itemView{}, ok, err
	}
	v := itemView{Item: it}
	s.exposeItem(&v)
	if s.offers == nil {
		return v, true, nil
	}
	sums, err := s.offers.Summaries(ctx, []string{id})
	if err != nil {
		return itemView{}, false, err
	}
	if sm, ok := sums[id]; ok {
		v.OfferTiming = withLinkNote(s.timingFor(sm), it.Attributes["link_name_verified"])
		v.RecentPrices = s.recentPrices(ctx, sm)
	}
	return v, true, nil
}

func (s *server) handleSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	cat, ok := s.resolveCategory(r.URL.Query().Get("category"))
	if !ok {
		http.Error(w, "category required (configured: "+strings.Join(s.categoryNames(), ",")+")", http.StatusBadRequest)
		return
	}
	q := store.Query{Category: cat, Text: r.URL.Query().Get("text")}
	if l := r.URL.Query().Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 0 {
			http.Error(w, "invalid limit", http.StatusBadRequest)
			return
		}
		q.Limit = n
	}
	res, err := s.surfaces[cat].Surface(r.Context(), q)
	if err != nil {
		http.Error(w, "search failed", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{
		"matched":        res.Matched,
		"filtered":       res.Filtered,
		"hidden_expired": res.HiddenExpired,
		"items":          s.rowsFor(r.Context(), res.Items),
	})
}

func (s *server) handleItem(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := r.URL.Query().Get("id")
	if id == "" {
		http.Error(w, "missing id", http.StatusBadRequest)
		return
	}
	it, ok, err := s.itemWithOffer(r.Context(), id)
	if err != nil {
		http.Error(w, "lookup failed", http.StatusInternalServerError)
		return
	}
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	writeJSON(w, it)
}

// handleWatches evaluates the configured watches and returns, per watch, the
// ranked candidates (quiet inbox) and strong matches (ping) plus the opaque
// audience tag. Read-only: openclaw's delivery cron polls this and routes via
// the household/audience resolver -- nagus reports, it does not deliver.
func (s *server) handleWatches(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	results := watch.EvaluateAll(r.Context(), s.surfaces, s.watches, time.Now())
	type watchOut struct {
		Name     string `json:"name"`
		Audience string `json:"audience,omitempty"`
		// Error is set when THIS watch failed; the others are still answered.
		// Fixed text plus the watch's own name and category -- never a raw
		// store error, which can carry a query fragment.
		Error          string      `json:"error,omitempty"`
		CandidateCount int         `json:"candidate_count"`
		StrongCount    int         `json:"strong_count"`
		Candidates     []searchRow `json:"candidates"`
		Strong         []searchRow `json:"strong"`
	}
	out := make([]watchOut, 0, len(results))
	for _, res := range results {
		if res.Err != nil {
			fmt.Fprintf(os.Stderr, "  watches: %v\n", res.Err)
			out = append(out, watchOut{
				Name: res.Watch.Name, Audience: res.Watch.Audience,
				Error:      fmt.Sprintf("evaluation failed for watch %q (category %q)", res.Watch.Name, res.Watch.Category),
				Candidates: []searchRow{}, Strong: []searchRow{},
			})
			continue
		}
		out = append(out, watchOut{
			Name: res.Watch.Name, Audience: res.Watch.Audience,
			CandidateCount: len(res.Candidates), StrongCount: len(res.Strong),
			Candidates: s.rowsFor(r.Context(), res.Candidates),
			Strong:     s.rowsFor(r.Context(), res.Strong),
		})
	}
	writeJSON(w, map[string]any{"watches": out})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	cat := fs.String("category", envOr("NAGUS_CATEGORY", "hdd"), "category bundle to serve (v1: hdd)")
	configPath := fs.String("config", envOr("NAGUS_CONFIG", ""), "path to a multi-source run config (config.json); overrides the legacy single-source flags")
	sflags := registerStoreFlags(fs)
	listen := fs.String("listen", envOr("NAGUS_LISTEN", ":8080"), "HTTP listen address")
	interval := fs.Duration("ingest-interval", envDuration("NAGUS_INGEST_INTERVAL", 0), "in-process ingest interval (0 disables scheduled ingest)")
	minCap := fs.Float64("min-capacity", envFloat("NAGUS_MIN_CAPACITY", category.DefaultMinCapacityTB), "hard-filter capacity floor in TB")
	offline := fs.Bool("offline", envBool("NAGUS_OFFLINE"), "score against the built-in demo reference instead of stored offers")
	offersDB := fs.String("offers-db", "", "path to the offer-layer sqlite database; empty disables the offer layer")
	fixture := fs.String("ebay-fixture", envOr("NAGUS_EBAY_FIXTURE", ""), "eBay fixture path for offline ingest (skips the network)")
	clientID := fs.String("client-id", envOr("NAGUS_EBAY_CLIENT_ID", ""), "eBay OAuth client id (live ingest)")
	clientSecret := fs.String("client-secret", envOr("NAGUS_EBAY_CLIENT_SECRET", ""), "eBay OAuth client secret (live ingest)")
	query := fs.String("query", envOr("NAGUS_EBAY_QUERY", "internal hard drive"), "eBay search query (live ingest)")
	watchesPath := fs.String("watches", envOr("NAGUS_WATCHES", ""), "path to a JSON watches config (enables /watches for the delivery cron)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	var watches watch.Config
	if *watchesPath != "" {
		loaded, lerr := watch.LoadConfig(*watchesPath)
		if lerr != nil {
			return lerr
		}
		watches = loaded
	}

	st, closeSt, err := sflags.open(context.Background())
	if err != nil {
		return err
	}
	defer closeSt()

	logf := func(f string, a ...any) { fmt.Fprintf(os.Stderr, "  "+f+"\n", a...) }
	// Fail on a bad price-history window before anything starts (nagus-0ta):
	// a typo must not silently keep history for some other length of time.
	if _, err := priceHistoryWindowFromEnv(); err != nil {
		return err
	}
	opts := categoryOptsFromEnv(*offline, http.DefaultClient, logf)
	san, err := sanitizerFromEnv(nil, logf)
	if err != nil {
		return err
	}
	opts.sanitizer = san

	// Offer layer (nagus-q6u). OPT-IN and on the SAME BACKEND as the item store,
	// so the two are peer stores. On postgres it is a table set in the same
	// database; on sqlite it is a separate file (see openOffers for why the
	// shapes differ). NAGUS_OFFERS enables it; NAGUS_OFFERS_DB supplies the
	// sqlite path and is ignored on postgres.
	offersOn := envBool("NAGUS_OFFERS") || *offersDB != "" || envOr("NAGUS_OFFERS_DB", "") != ""
	offerStore, closeOffers, oerr := sflags.openOffers(context.Background(), envOr("NAGUS_OFFERS_DB", *offersDB), offersOn)
	if oerr != nil {
		return oerr
	}
	defer closeOffers()
	if offerStore != nil {
		opts.offers = offerStore
		logf("offer layer enabled (backend=%s)", *sflags.backend)
	}
	opts.hddMinCapacity = *minCap
	// Explicit connector flags override the env-seeded defaults (legacy path).
	opts.ebayClientID = orDefault(*clientID, opts.ebayClientID)
	opts.ebaySecret = orDefault(*clientSecret, opts.ebaySecret)

	legacy := legacySource{
		interval:    *interval,
		ebayQuery:   *query,
		ebayFixture: *fixture,
	}
	cfg, err := resolveRunConfig(*configPath, *cat, opts, legacy)
	if err != nil {
		return err
	}
	// One hub for every deal-submission source (nagus-4uu): they read the
	// same messages and share the status ledger.
	if opts.deals, err = buildDealHub(cfg.Sources, nil); err != nil {
		return err
	}
	// One runtime for every promo source (nagus-3ua): the vision client
	// and the daily call budget are shared, the GPU host is too.
	if slices.ContainsFunc(cfg.Sources, isPromoSource) {
		opts.promo = promoRuntimeFromEnv(logf)
	}

	opts.computeTally = &valcompute.Tally{}
	surfaces := make(map[string]*pipeline.Surface, len(cfg.Categories))
	for name, cc := range cfg.Categories {
		sf, serr := buildSurface(name, cc, st, opts)
		if serr != nil {
			return serr
		}
		if offerStore != nil {
			// Expired listings are hidden from every read of this surface
			// (nagus-417).
			sf.Offers = offerStore
		}
		surfaces[name] = sf
	}
	conns := map[string]imapConn{}
	opts.imapConns = &conns
	ingesters := make([]*pipeline.Ingester, 0, len(cfg.Sources))
	intervals := make([]time.Duration, 0, len(cfg.Sources))
	for _, src := range cfg.Sources {
		ing, ierr := buildIngester(src, cfg.Categories[src.Category], st, opts)
		if ierr != nil {
			return ierr
		}
		ingesters = append(ingesters, ing)
		intervals = append(intervals, time.Duration(src.IntervalMinutes)*time.Minute)
	}
	def := cfg.DefaultCategory
	if def == "" && len(cfg.Categories) == 1 {
		for name := range cfg.Categories {
			def = name
		}
	}
	srv := &server{
		ingesters: ingesters, surfaces: surfaces, store: st, defaultCategory: def, watches: watches, offers: offerStore,
		sanitizer: opts.sanitizer, deals: opts.deals, sourcePolicies: buildSourcePolicies(cfg.Sources, ingesters),
		computeTally: opts.computeTally,
	}
	if opts.promo != nil {
		srv.promo = opts.promo.metrics
	}
	srv.serveUngatedText = devServeUngatedText(logf)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// One ingest goroutine per source, each on its own configured interval;
	// per-source failure isolation (a bad source never blocks another's loop
	// or the HTTP surface). Cancelled by the same ctx as the HTTP shutdown.
	// The deals mailbox janitor (nagus-c0s): the mailbox's only writer.
	// Validated before any source starts.
	janitor, err := buildJanitor(cfg.IMAPJanitor, conns, ingesters, logf)
	if err != nil {
		return err
	}
	srv.startIngest(ctx, intervals)
	if janitor != nil {
		srv.janitor = janitor
		go runJanitor(ctx, janitor, time.Duration(cfg.IMAPJanitor.IntervalMinutes)*time.Minute, logf)
		logf("imap janitor enabled (markSeen=%v deleteAfterDays=%d dryRun=%v)", cfg.IMAPJanitor.MarkSeen, cfg.IMAPJanitor.DeleteAfterDays, cfg.IMAPJanitor.dryRun())
	}

	// One-time backfill of offers.price_changed_at_ns (nagus-417), in the
	// background and in short batches: reads already treat an unfilled row
	// as first_seen, and on a large table a startup-blocking UPDATE would
	// outlast the liveness probe. Every later startup answers from one probe.
	if b, ok := offerStore.(offer.Backfiller); ok {
		go func() {
			start := time.Now()
			n, err := b.BackfillPriceChangedAt(ctx, 0)
			if err != nil {
				logf("offer price_changed_at backfill stopped after %d rows: %v (reads fall back to first_seen; retried next start)", n, err)
				return
			}
			if n > 0 {
				logf("offer price_changed_at backfill: %d rows in %s", n, time.Since(start).Round(time.Millisecond))
			}
		}()
	}

	// quark resolution (nagus-6r6): a separate goroutine on its own interval.
	// Never part of ingest -- quark down or slow leaves offers unattempted.
	if e, why := buildEnricher(offerStore, cfg, ingesters, logf); e != nil {
		srv.enricher = e
		logf("quark resolution enabled (every %s)", e.Interval)
		go e.Run(ctx)
	} else {
		logf("quark resolution off: %s", why)
	}

	httpServer := &http.Server{
		Addr:              *listen,
		Handler:           srv.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errc := make(chan error, 1)
	go func() {
		fmt.Fprintf(os.Stderr, "nagus serve: categories=%d sources=%d backend=%s listen=%s\n", len(surfaces), len(ingesters), *sflags.backend, *listen)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()

	select {
	case <-ctx.Done():
		fmt.Fprintln(os.Stderr, "nagus serve: shutdown signal, draining...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return httpServer.Shutdown(shutdownCtx)
	case err := <-errc:
		return err
	}
}

// legacySource carries the pre-config CLI's single-source connector settings, so
// resolveRunConfig can synthesize a one-category/one-source RunConfig when no
// config.json is supplied (back-compat with the old flags).
type legacySource struct {
	interval    time.Duration
	ebayQuery   string
	ebayFixture string
}

// resolveRunConfig loads config.json when configPath != "", else synthesizes a
// single-source RunConfig from the legacy flags (back-compat with the old CLI).
// The synthesized config has exactly one category (cat, configured from o) and,
// only when scheduled ingest is enabled (legacy.interval > 0), one source of the
// type matching that category. With interval == 0 it is surface-only (no source).
func resolveRunConfig(configPath, cat string, o categoryOpts, legacy legacySource) (RunConfig, error) {
	if configPath != "" {
		return LoadRunConfig(configPath)
	}
	if !supportedCategory(cat) {
		return RunConfig{}, fmt.Errorf("unsupported category %q (want hdd or land)", cat)
	}
	cc := categoryConfigFromOpts(cat, o)
	rc := RunConfig{
		Categories:      map[string]CategoryConfig{cat: cc},
		DefaultCategory: cat,
	}
	// Only hdd has a connector in the legacy path. The land connector (zillapi) is
	// anchored on a bounding box, which these legacy flags cannot express, so
	// legacy land resolves to surface-only (no source) regardless of interval --
	// the same supported shape as interval == 0. Declare a zillapi source in a
	// config.json to ingest land.
	if legacy.interval > 0 && cat == "hdd" {
		rc.Sources = []SourceConfig{{
			Name:            cat + "-legacy",
			Category:        cat,
			IntervalMinutes: int(legacy.interval / time.Minute),
			Type:            "ebay",
			Query:           legacy.ebayQuery,
			Fixture:         legacy.ebayFixture,
		}}
	}
	return rc, nil
}

// startIngest launches one goroutine per source, each on its own interval.
// intervals[i] pairs with s.ingesters[i]; a non-positive interval disables that
// source's scheduled ingest. Per-source isolation: one source's error is logged
// and its loop continues, never affecting another source.
func (s *server) startIngest(ctx context.Context, intervals []time.Duration) {
	for i, ing := range s.ingesters {
		if i >= len(intervals) || intervals[i] <= 0 {
			continue
		}
		go runSourceIngestLoop(ctx, ing, intervals[i])
	}
}

// runSourceIngestLoop runs Ingest immediately, then on every tick, until ctx
// is done. It operates on exactly one source's Ingester; an error there is
// logged and the loop continues, never affecting any other source's loop.
//
// (A wine source's first pass used to wait for the LWIN dictionary to load,
// nagus-0k0. The dictionary moved to quark (quark QUARK-04), and identity now
// arrives asynchronously through the quark resolution pass, so no ingest waits
// on it: an offer ingested while quark's index warms is simply resolved on a
// later pass.)
func runSourceIngestLoop(ctx context.Context, ing *pipeline.Ingester, interval time.Duration) {
	ingestOnceSource(ctx, ing)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			ingestOnceSource(ctx, ing)
		}
	}
}

// ingestOnceSource runs a single ingest pass for one source, logging the
// outcome. It never panics or propagates an error -- a per-source failure
// (including eBay API budget exhaustion) is reported and swallowed so it
// cannot affect any other source's ingest loop.
func ingestOnceSource(ctx context.Context, ing *pipeline.Ingester) {
	res, err := ing.Ingest(ctx)
	if err != nil {
		if errors.Is(err, ebay.ErrBudgetExhausted) {
			fmt.Fprintf(os.Stderr, "nagus serve: source %s eBay budget exhausted; backing off\n", ing.SourceID())
			return
		}
		fmt.Fprintf(os.Stderr, "nagus serve: source %s ingest error: %v\n", ing.SourceID(), err)
		return
	}
	// Offer counters are reported SEPARATELY from item counters, and only when
	// the layer is on, so "stored 76 items" and "recorded 76 offers" can never be
	// read as each other -- and so an operator can actually see whether the offer
	// layer is doing anything, which is otherwise invisible.
	offers := ""
	if res.OffersRecorded > 0 || res.OffersExpired > 0 || res.OffersPurged > 0 {
		offers = fmt.Sprintf(" offers=%d offers-expired=%d offers-purged=%d",
			res.OffersRecorded, res.OffersExpired, res.OffersPurged)
	}
	fmt.Fprintf(os.Stderr, "nagus serve: source %s fetched=%d stored=%d purged=%d skipped=%d%s%s\n",
		ing.SourceID(), res.Fetched, res.Stored, res.Purged, len(res.Skips), skipReasons(res.Skips), offers)
}

// skipReasons renders " reasons=a:2,b:1" for skips whose error names a reason
// (interface SkipReason, as the compute extractor's do), so an operator sees
// WHY a category dropped listings, not only how many. Empty when none do.
func skipReasons(skips []pipeline.Skip) string {
	n := map[string]int{}
	for _, sk := range skips {
		var r interface{ SkipReason() string }
		if errors.As(sk.Err, &r) {
			n[r.SkipReason()]++
		}
	}
	if len(n) == 0 {
		return ""
	}
	keys := make([]string, 0, len(n))
	for k := range n {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s:%d", k, n[k])
	}
	return " reasons=" + strings.Join(parts, ",")
}

// --- env helpers (flag defaults seed from env; explicit flags override) ---

func envOr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

func envBool(key string) bool {
	v, _ := strconv.ParseBool(os.Getenv(key))
	return v
}

func envFloat(key string, def float64) float64 {
	if v, ok := os.LookupEnv(key); ok {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}

func envInt64(key string, def int64) int64 {
	if v, ok := os.LookupEnv(key); ok {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if v, ok := os.LookupEnv(key); ok {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}
