# SOP: add a data source

## 0. Check the source is legitimate FIRST

Before any code, establish that automated collection is permitted:

- Read `robots.txt` **and** the Terms of Use. A sanctioned API for *sellers*
  does not authorize buyer-side collection.
- Probe **without** `curl -L`. Following redirects reports the status of
  wherever you landed -- a 301 chain ending in an HTML page looks like a 200 and
  will fool you into thinking a store serves JSON.
- Record what you found **with the date** in the design doc's source-viability
  table (section A.8.1). Sources change their stance; an undated "we looked once" is
  worthless.

Craigslist is prohibited. Newegg prohibits automated access outright.

**Shopify `/products.json` (owner decision, 2026-12-15):** allowed even when the
store's Terms of Service carry the Shopify boilerplate "spider, crawl, or scrape"
clause (serverpartdeals, Beelink, Minisforum). It is treated as a public
storefront feature, not scraping. The ruling does not extend to HTML scraping, or
to sites whose own (non-boilerplate) terms single out automated access
(Craigslist, Newegg, Apple, Back Market stay prohibited).

**Storage clauses (owner ruling 2026-12-24, nagus-03bk):** a Terms clause about
storage or caching that is NOT platform boilerplate means the source is
TRANSIENT ONLY: its offers may be surfaced while live, never feed a price
reference, keep no price history, and are deleted when withdrawn or expired.
serverpartdeals (ToS s.13, "temporary caching") is one. Add such a store to
`Transient` in `internal/sourceterms` (code, not config) BEFORE configuring it;
for serverpartdeals the source name must start `serverpartdeals` or startup
fails.

## 1. Is it Shopify? Then it is config, not code

Any storefront serving `/products.json` is a config entry, no Go required:

```yaml
- name: <store>
  category: hdd          # OMIT for an offer-only speculative source
  type: shopify
  baseUrl: "https://<store>"
  intervalMinutes: 60    # politeness floor; these stores rate limit hard
  maxPages: 12           # watch for the TRUNCATED warning
  productTypePrefixes: ["Hard Drives", "HDDs"]   # if the catalogue is mixed
```

A compute store (`category: compute`) needs no prefixes if it is scoped by
`collection`; give a one-condition store `defaultCondition: new`. Two sources on
one host (serverpartdeals hdd and servers) need DIFFERENT `name`s: the name is the
source id, and expiry and retention are per source id. See
`docs/examples/config.compute.json`.

Include EVERY spelling a store uses for one category -- serverpartdeals uses both
`Hard Drives >` and `HDDs >`.

Not Shopify? Run `nagus fingerprint DOMAIN` (it probes politely, 2s between
requests) to classify the store. Stores on a platform nagus already reads
(`vinoshipper`, `commerce7`, `orderport`, `dynamics365`) are also config only;
each type's required fields are checked at startup in `buildConnectorForSource`
(`cmd/nagus/category.go`). A new platform is a new connector in
`internal/connector/`.

## 2. Product-identity hints: declare, never infer

Only set `brandTag` / `skuIsMpn` / `skuSuffixes` when the store genuinely states
a manufacturer. If `vendor` is the store's own name, leave them unset -- inferring
a brand there invents products.

## 3. No category? That is fine

A source with no category is offer-only: it accumulates offers with zero
evaluation cost. Use it for goods no category evaluates yet. It requires the
offer layer to be enabled, and refuses to start otherwise rather than silently
discarding everything.

## 4. Verify coverage, not just success

After deploying, check the log for `TRUNCATED`. A silent page cap makes partial
coverage look identical to full coverage -- two live sources were cut short for
days before the warning existed.
