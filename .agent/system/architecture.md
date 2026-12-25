# nagus architecture

Last checked against the code at main 52bf05a and the orac deployment
(v0.17.2): 2026-12-06.

Authoritative design lives in `docs/design/2026-07-01-nagus-design.md` (READ IT
before changing architecture) and `docs/superpowers/specs/2026-07-26-nagus-offer-product-rearchitecture.md`.
Both are dated records; where they disagree with this file, this file and the
code describe the current state.
This file is the orientation you want *before* those: what exists, why it is
shaped this way, and which parts are load-bearing.

## What nagus is

Monitor sources -> glovebox gate -> extract -> normalize -> store -> hard-filter
-> enrich -> score -> surface. It finds and reports; **it never acts.**
`search_items` is eyes, not hands: no auto-buy, no bidding, no contacting
sellers.

## The two stores, and why there are two

    SOURCES --> OFFER STORE ---------------> (evaluation) --> ITEM STORE --> SURFACE
               every listing, always        only for            typed,        search_items
               untrusted bytes at rest      active categories   scored        /search /watches

**Item store** (`internal/store`) holds typed, category-specific items. It feeds
the live read surface. Adapters: memory / sqlite / postgres, all passing one
reference contract.

**Offer store** (`internal/offer`) is a layer IN FRONT. It records every listing
a source returns, whether or not any category evaluates it. This exists so that
activating a category later does not cold-start, and so price history survives
for goods nothing currently scores. Same three adapters, same contract discipline
(`internal/offer/offerstoretest` is the specification; each adapter is one
implementation). It is off unless `NAGUS_OFFERS` (chart `offers.enabled`) is
set; prod runs with it on.

On **postgres** both live in ONE database as separate, loosely-related table
sets -- backup and restore are then a single unit, so item and offer state cannot
be restored out of step. On **sqlite** the offer store is a separate FILE
(`NAGUS_OFFERS_DB`, chart default `/data/nagus-offers.db`), because SQLite's
constraints are real there: a VACUUM takes a database-wide lock and the pool is
capped at one connection, so sharing a file would put offer maintenance in
front of the read path. Prod runs postgres.

## Three distinctions that are easy to conflate and expensive to get wrong

1. **Expiry is not deletion.** An offer the source stops showing becomes
   `expired` and is RETAINED -- "vendor X ran this at $Y last week" is real
   evidence. Only per-source *retention policy* deletes.
2. **Expired is not purchasable.** An expired listing is gone; recommending it
   wastes the reader's time at best. `offer.Query` therefore returns only
   purchasable offers unless `IncludeExpired` is set. Surfacing history is always
   deliberate.
3. **A listing is not a transaction.** Anyone can list anything at any price, so
   an offer's existence is weak price evidence; made-AND-fulfilled is strong.
   `Offer.Outcome` (unknown|sold|unsold) carries that, defaulting to unknown.

## Source terms: `internal/sourceterms`

The one place that says which sources are restricted, fixed in code. Every price
reference (hdd, compute, any future one) asks `ReferenceExclusion` before it
admits a sample: eBay (s.9.5) and transient sources are out. A TRANSIENT source
(serverpartdeals, ToS s.13, nagus-03bk) also keeps no price history
(`Store.Put` in all three offer adapters stores no first_seen, lowest price,
price change or history rows, and `Summary.Scrubbed` hides any stored earlier)
and is purged, offers and items, once unseen for three polls, after failed
fetches too. So its rows carry only the current price, last_seen, status and
expiry, and never appear in `new_deals`. Taking a transient source out of the
config leaves its rows in place: retention runs from its ingester.

## Retention is a property of the SOURCE

Not of the category evaluating it. eBay's License 8.1(b) requires forgetting
eBay Content within ~6h; a Shopify storefront has no such obligation, and purging
it would have been actively harmful (a few hours of rate-limiting would have
wiped its corpus). `cmd/nagus.retentionForSource` is the policy table.
`summarize-decay` is carried in config but deliberately REJECTED at validation
rather than silently downgraded -- both plausible downgrades are wrong in ways
nobody would notice.

**Expiry and retention run on different conditions** (`internal/pipeline`,
`Ingester.keepOffers`). Expiry (3 missed poll intervals) needs a COMPLETE fetch.
Retention is about age, not absence, so it runs after every ingest, an
incomplete or failed fetch included (nagus-z6y): an eBay source whose fetches
fail for more than 6h loses its offers and items.

**Held listings** (nagus-z6y): before the eBay purge deletes an offer, the same
transaction copies it into `held_listings` -- source, item number, quark product
id, first known price, condition, dates, and up to 8 potential match codes plus
a capacity (`match_vetted` false when they came from text glovebox had not
passed). No text, link or seller. A row is forgotten 24h after its stated end,
or 90 days (`offer.MaxHold`) after it was last newly seen. Nothing reads it yet;
it exists for the end-of-listing check (nagus-dhh).

**Price history** (`offer_price_history`, nagus-0ta) follows the same rule:
eBay rows are deleted with the offer and never outlive the 6h window; other
sources keep them for `NAGUS_PRICE_HISTORY_RETENTION` (default 365 days). One
row per price CHANGE (the nagus-417 rule), plus the first known price, written
in `Put`'s transaction; `offer.HistoryRows` is that rule for every adapter.
Design: `docs/design/2026-10-03-offer-price-history.md`.

## The glovebox gate

Every source with a category calls the glovebox sanitize gate once per listing
before its offer is recorded (`internal/glovebox`; without a configured
glovebox the in-process Passthrough is used, and it vets nothing). Product
hints (brand, MPN, GTIN, model, text) are stored with `offers.hint_vetted`, set
only when glovebox passed the listing, and only vetted hints are sent to quark
(nagus-voe). An offer-only source records no hint.

The gate classifies title, body and aspect values, not the link. Links are
vetted structurally instead (`sanitize.URLPolicy`, nagus-7i2): each ingester
carries its source's policy (`urlPolicyForSource`, cmd/nagus/exposure.go) and
drops a failing link before the offer or item is written. The read path
re-checks links and withholds the free text of any item whose source does not
gate text now (`pipeline.Ingester.GatesText`): see cmd/nagus/exposure.go. The
check is per SOURCE; a per-item verdict is nagus-xmp.

## Sources

Connectors live in `internal/connector/` (in this repo, not in glovebox). A
connector returns `listing.Raw`; `Title`/`Body`/aspect VALUES are UNTRUSTED and
are never interpreted. The source `type` values are the cases of
`buildConnectorForSource` in `cmd/nagus/category.go`.

| `type` | Notes |
|---|---|
| `ebay` | Browse API, OAuth client_credentials. Budgeted (~5k calls/day). |
| `shopify` | ONE generic connector, N store configs. Public `/products.json`, no auth. |
| `rpilocator` | rpilocator.com RSS stock events, offer-only (no category), at most 1 request/min (terms, checked 2026-12-15); links pinned to rpilocator.com. |
| `commerce7`, `vinoshipper`, `orderport`, `dynamics365` | Winery storefront platforms (wine). One generic connector per platform; `nagus fingerprint` identifies which a store runs. |
| `ttbcola` | TTB label approvals (COLA) for named brands: unpriced release signals for the `release` category. |
| `zillapi` | Land. Built and tested, **not deployed** -- bills per RESULT returned. |
| `imap` | The deals mailbox (`internal/connector/imapmail`, DKIM verified by nagus; a first-read pass is remembered in `mail_auth_passes` so Gmail's 7-day DKIM expiry does not unverify mail, nagus-aoq). Parsers: `deal-jsonl-v1` (household submissions, `internal/deal`) and `promo-vision-v1` (image-only retailer mail read by a vision model, `internal/promo`). |

**Craigslist is a PROHIBITED source** -- see the hard rule in CLAUDE.md.

### Promo mail read by a vision model (`internal/promo`)

A Newegg / wine.com / Total Wine newsletter is pictures. `promo-vision-v1`
picks product images by per-retailer PROFILE (data: `profiles.json`), fetches
them https-only from the profile's image hosts (public addresses only, 2 MiB
cap), reads each twice with two differently worded prompts and keeps a
product only when the reads agree on the price (and roughly on the title).
The URL is built from the Newegg item number in the alt text, or by following
the tracked link by hand (<= 5 hops, every hop on the profile's hosts) and
stopping at the first product URL WITHOUT requesting the page; only that
canonical URL is stored. Each product then goes through `deal.Decode` and
`deal.ToRaw` exactly like a household submission, then the gate and the
category extractor. Load-bearing details: vision calls are budgeted (per
poll, per UTC day, shared GPU); a deferred image makes the fetch INCOMPLETE
so nothing expires; processed messages (with their products), readings by image hash and the
daily vision usage are persisted in the offers database (nagus-p7x), so a
restart re-emits processed mail without a vision call; a mailbox janitor
(the shared mailbox's only writer; sources stay read-only) marks processed
mail read and deletes it after deleteAfterDays (nagus-c0s);
the two reads must carry the same numbers, and a followed link's slug must
match the title; an hdd promo product must also
look like a drive (`categoryFit`) because the hdd extractor does not refuse
laptops.

A source may declare **no category**, making it offer-only: it feeds the offer
store with no glovebox crossing, no extraction, no items. That is gate-at-eval's
first increment and how speculative sources (savemyserver) are collected.

### Per-store configuration is declared, not inferred

Product-identity hints are the sharp example. One store's `vendor` is the real
manufacturer ("Western Digital"); another's is its own house label on generic
hardware. Inferring brand from `vendor` would mint false product identities, so
`brandTag` / `skuIsMpn` / `skuSuffixes` are per-store and default to emitting
nothing. A store whose data cannot identify a product stays ungrouped -- the
honest answer.

## Categories

`hdd`, `land`, `wine`, `release` and `compute` (`cmd/nagus/category.go`).
`release` carries unpriced facts about upcoming bottlings (TTB label
approvals), never offers.

`compute` (`internal/extract/compute`, `internal/category/compute.go`,
`internal/valuation/compute`) is scored against a reference built from
**non-eBay listings only** (see Scoring below). Its extractor is regex plus compiled
tables; a string attribute is a closed enum, a table name, or a canonical form
built from validated digits. Unknown = attribute absent; none = present `0`
(only when the listing or the class rule says so). A source may declare
`defaultCondition` (compute only); nothing else infers a condition. A skip is
an `*compute.OutOfScope` (matches `listing.ErrNotInCategory`, so a stored copy
is removed) or `compute.ErrNoPrice`; the serve log line carries
`reasons=<reason>:<n>,...` for any skip whose error has a `SkipReason()`.
An eBay compute source (slice 3, nagus-hw6f) needs its own `query` and
`ebayCategories` (names, resolved to ids by the Taxonomy API at startup; an
unknown name fails startup), asks for FIXED_PRICE non-parts conditions, and
shares one call budget with every other eBay source on the same client id
(`ebayBudgets` in `cmd/nagus/category.go`). The taxonomy calls spend that budget.

## Scoring and the reference

The `$/TB` reference derives from **our own ingested corpus**
(`valuation/hdd.StoreSource`), not a live third-party fetch. The old approach
fetched one retailer's catalogue page per query, which left the entire 6-14TB
band unscoreable and put an external call on the read path. `MinSamples` (default
3) guards the self-comparison trap: a reference computed over the corpus being
scored would otherwise return a listing's own price, scoring "market" forever
while looking authoritative.

The reference **never includes eBay offers** (source id `ebay` or `ebay:<name>`):
eBay API License s.9.5 bars using eBay Content to suggest or model prices
(owner decision 2026-12-18, nagus-onw). eBay listings are still scored against
it. A bucket that eBay alone filled now has no reference; `StoreSource.Stats()`
and the refresh log line count the exclusions and the misses they cause.

### Compute reference

`valuation/compute.Build` indexes stored compute items by `model_key` as
used-condition, bare-key prices; an item from eBay or a transient source
(`sourceterms.ReferenceExclusion`) is never indexed. Items of one source that
agree on key, RAM, storage, condition and price (colour/plug variants) are one
comparable, and a listing's own variants are never its reference. The reference
is the median of the per-source medians of the OTHER comparables of its key.
A verdict needs them from >= 2 sources (fixed; `below_min_sources`, checked
first) and >= 5 of them (`minReferenceSamples`; `below_min_samples`). Otherwise
the listing is `unknown-no-reference`, unranked, with the reason in the
rationale, and there is no fallback. Condition factors and RAM/storage credits are config
(`categories.compute`). Every pass counts items by outcome
(`pipeline.Surface.AfterPass` -> `nagus_compute_items{class,outcome}`, latest
whole-category pass); the counts sum to the items considered. Watch it after a
deploy: `below_min_sources` is expected to dominate until two sources share
model keys (on the 2026-12-23 prod snapshot, none did: no compute row had a
verdict). The `hdd` category does not yet share this code.

## Deployment

Flux HelmRelease `nagus` in `steve/gitops` -> `clusters/orac/apps/nagus/`, one
multi-source release (`sources` / `categories` values rendered into
`config.json`). Chart in `charts/nagus`. Prod consumes the chart from the
GitLab registry (`HelmRepository` `nagus` in `flux-system`,
`oci://registry.orac.local/agentic/nagus/charts`) and the image from
`registry.orac.local/agentic/nagus/nagus`, both pinned to a release version
(`X.Y.Z`, no `v`). Images are multi-arch (the cluster is mostly arm64; an
amd64-only image once crashlooped a rollout into an outage). Secrets come from
Vault via ExternalSecrets -- never in `config.json`, which is committed via a
ConfigMap.

## Where the bodies are buried

- **Image tags:** a tag pipeline publishes `X.Y.Z` (no `v`); a main pipeline
  publishes the 8-char commit SHA (`$CI_COMMIT_SHORT_SHA`), not 7.
- **`kubectl rollout status` can report success for a change that did not
  apply** -- it describes the *previous* rollout. Chart 0.5.1 added checksum
  annotations so config-only edits roll the pod; before that they silently did
  not.
- **Paginated fetches can cap silently.** The connector now warns; two live
  sources had been truncated for days.
- **Expiry requires complete coverage** -- a partial fetch cannot distinguish a
  withdrawn listing from one it never reached. Retention does not wait for it.
- **The CI amd64 leg OOMs intermittently** under node memory pressure. Retrying
  the job usually succeeds.
- **Zillapi bills per RESULT**, so the poll window must equal the poll interval
  or every listing is re-billed each cycle.
