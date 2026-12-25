# Deploying nagus

nagus runs as a single long-lived `nagus serve` process behind a read-only
surface (`/mcp`, `/search`, `/item`, `/watches`) with an optional in-process
ingest loop. It ships as the `charts/nagus` Helm chart. This guide covers a
quick local install, the gitops (Flux) deployment used on orac, storage
backends, secrets, and how openclaw consumes it.

> **Single-writer:** with the sqlite backend the chart runs **one** replica
> (`Recreate` strategy) -- the same pod ingests and serves, so there is no
> cross-pod file sharing. Do not scale it up on sqlite.

## Endpoints

All on the Service, port 8080:

| path | purpose |
|---|---|
| `/mcp` | MCP server (JSON-RPC 2.0 over POST), tools `search_items`, `get_item`, `new_deals`, `list_watches`, `price_history`, `deal_submission_spec`, `deal_submission_status` -- the agent-facing surface openclaw registers (its `toolFilter` decides which an agent sees) |
| `/search`, `/item` | plain-HTTP read-only pull (debug / non-MCP callers) |
| `/watches` | per-watch candidates + strong matches for the delivery cron |
| `/schemas/deal/v1.json` | the `nagus.deal/v1` JSON Schema for deal submissions |
| `/metrics` | Prometheus text (eBay call budget, ingest and promo counters) |
| `/healthz`, `/readyz` | probes |

Every row and item these return passes the exposure checks (nagus-7i2,
SECURITY.md): a link that is not plain https on its source's host is served
empty, and a row from a source that does not cross the glovebox gate (an
offer-only source, or one no longer configured) has its free text withheld
and carries `text_withheld: "ungated_source"`. Watch
`nagus_url_dropped_total{stage,source,reason}` on `/metrics`: a source whose
links all start failing shows up there, and the ingest log says
`ingest: <source> dropped N listing link(s) that failed the URL policy`.

**No glovebox, no text** (nagus-rgf, owner decision 2026-12-07). When neither
`NAGUS_GLOVEBOX_SANITIZE_URL` nor a token is set, listings cross only the
in-process Passthrough, which scans nothing, and every row is served with its
text withheld (`text_withheld: "no_glovebox_gate"`). For local development
only:

| env | effect |
|---|---|
| `NAGUS_DEV_SERVE_UNGATED_TEXT=1` | serve the text of Passthrough sources anyway; logs a startup `WARNING`. Never set it on a nagus an agent can reach. Offer-only and unconfigured sources stay withheld. `demo.enabled` sets it (the demo serves only its bundled fixture). |

Everything is **read-only** (eyes, not hands): `/search`, `/item` and
`/watches` reject any method but GET (the schema also allows HEAD), `/mcp`
answers anything but POST with 405, and no MCP tool mutates state.

## Quick local install (self-contained demo)

No secrets, no network -- ingests a bundled fixture and scores it offline:

```
helm install nag charts/nagus --set demo.enabled=true
kubectl port-forward svc/nag-nagus 8080:8080
curl -s -X POST localhost:8080/mcp -H 'content-type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search_items","arguments":{"limit":5}}}'
```

## Gitops deployment (Flux, orac)

The orac deployment (checked 2026-12-06) is ONE
multi-source HelmRelease `nagus` in namespace `nagus`, under
`clusters/orac/apps/nagus/` in the gitops repo. The chart comes from the
GitLab registry, not GHCR: an OCI `HelmRepository` `nagus` in `flux-system` at
`oci://registry.orac.local/agentic/nagus/charts`.

Shape of the HelmRelease (values abridged):

```yaml
spec:
  chart:
    spec:
      chart: nagus
      version: "X.Y.Z"
      sourceRef: { kind: HelmRepository, name: nagus, namespace: flux-system }
  values:
    image:
      repository: registry.orac.local/agentic/nagus/nagus
      tag: "X.Y.Z"           # pinned explicitly: bump it with the chart version
    storage:
      backend: postgres
    offers:
      enabled: true
    sources:                 # non-empty `sources` renders config.json (multi-source mode)
      - {name: ebay, category: hdd, type: ebay, intervalMinutes: 30}
      - {name: serverpartdeals, category: hdd, type: shopify, baseUrl: "https://serverpartdeals.com", intervalMinutes: 60}
    categories:
      hdd: {minCapacityTB: 6}
```

Roll a new version by bumping BOTH `chart.spec.version` and `image.tag` to the
released `X.Y.Z` (no `v`). With `sources` empty the chart falls back to the
legacy single-category values (`category`, `serve.ingestInterval`, ...).

## Storage backends

### sqlite (default)

A PVC-backed file at `/data/nagus.db`, plus a second file for the offer layer
when `offers.enabled` (`offers.sqlitePath`, default `/data/nagus-offers.db`) on
the same PVC. Zero external dependencies. Tune
`storage.sqlite.persistence.{size,storageClass}`.

### postgres (shared CloudNativePG)

`storage.backend: postgres` targets `postgres-rw.databases-app.svc.cluster.local`.
The chart does **not** create the cluster/database -- provisioning lives in
gitops under `clusters/orac/foundation/databases-app/` (done on orac: the CNPG
`Database` `nagus` exists in `databases-app`; prod runs this backend, with the
offer tables in the same database):

1. add a managed role `nagus` to `cluster-postgres.yaml`,
2. add `database-nagus.yaml` (`kind: Database`, owner `nagus`),
3. add `externalsecret-nagus-role.yaml` (Vault `eso/nagus/infrastructure`,
   property `postgres_password`).

**Prerequisite:** put `postgres_password` in Vault at
`secret/data/eso/nagus/infrastructure` first. A pod cannot mount the
`databases-app` secret cross-namespace, so the chart syncs the same Vault key
into a local `<release>-db` secret in its own namespace
(`storage.postgres.externalSecret.enabled`, default on).

pgvector is not in the shared image; v1 postgres is FTS-only.

## Secrets

Never commit credentials. All come from Vault via external-secrets, split into
two KV paths by tier: **`eso/nagus/infrastructure`** (platform/DB, also read by
the gitops CNPG role in `databases-app`) and **`eso/nagus/sources`** (the app's
outbound source-API creds -- one secret, one property per source).

| k8s secret | Vault path -> property | keys exposed | consumed via |
|---|---|---|---|
| Postgres role (`<release>-db`) | `eso/nagus/infrastructure` -> `postgres_password` | `username`, `password` | `storage.postgres.externalSecret` (on by default) |
| Rentcast (land) | `eso/nagus/sources` -> `rentcast_key` | `NAGUS_RENTCAST_KEY` | `land.rentcastExternalSecret` (or `land.rentcastSecret` override) |
| eBay OAuth (hdd live ingest) | `eso/nagus/sources` -> `ebay_client_id`, `ebay_client_secret` | `NAGUS_EBAY_CLIENT_ID`, `NAGUS_EBAY_CLIENT_SECRET` | `externalSecret` (or `ebay.existingSecret` override) |
| Zillapi (land live ingest) | `eso/nagus/sources` -> `zillapi_key` | `NAGUS_ZILLAPI_KEY` | `land.zillapiExternalSecret` (or `land.zillapiSecret` override) |
| Vision endpoint key (promo-vision-v1) | `eso/nagus/vision` -> `api_key` (chart default; a LiteLLM virtual key for nagus) | `NAGUS_VISION_API_KEY` | `vision.apiKeyExternalSecret` (optional secretKeyRef: missing = promo reading off) |

### Deals mailbox janitor

`imapJanitor` (chart value, rendered into config.json; off by default) is the
shared mailbox's only writer: it marks processed mail read
(`markSeen`, keyword `$NagusProcessed`) and deletes mail older than
`deleteAfterDays` at most once a day, which must exceed every imap source's
`imapLookbackDays` + 1. Start with `dryRun: true` and watch
`nagus_imap_janitor_dry_run_*`. Design:
[`docs/design/2026-10-16-promo-vision.md`](design/2026-10-16-promo-vision.md),
"Mailbox hygiene".

### Retailer promo mail (promo-vision-v1)

Image-only retailer newsletters on the deals mailbox are read by a vision
model (design: [`docs/design/2026-10-16-promo-vision.md`](design/2026-10-16-promo-vision.md)).
One imap source per retailer, `imapParser: promo-vision-v1`, `promoProfile`
one of `newegg`, `winecom`, `totalwine`, `imapSenders` the retailer's real
newsletter addresses (gitops only), and for wine `wineChannel`/`origin`.
Chart values `vision.baseURL`, `vision.model`, `vision.maxCallsPerPoll`,
`vision.maxCallsPerDay`, `vision.timeout` and `vision.apiKeyExternalSecret`
render `NAGUS_VISION_*`. nagus fetches images from the profiles' image CDNs
and follows tracked links once (egress to those hosts and the retailers'
redirectors); it never stores a tracked URL.

A source whose mail yields nothing is visible: the gauges
`nagus_promo_last_poll_messages{source}` and
`nagus_promo_last_poll_offers{source}` (alert on messages > 0 with offers ==
0 over a day), and a once-per-episode `WARNING: N message(s) this poll
produced 0 offers` log line. The chart's `NagusPromoSourceNoOffers` alert
(values `alerts.promo.window`, default 24h, and `alerts.promo.for`, default
1h) fires on that state. Each processed message's log line names the
image hosts it refused (`rejected_hosts`, hosts only) and the decoded size of
each image refused as too small (`small`).

The demo path (`demo.enabled=true`) needs no secrets at all.

## eBay API call budget

eBay production access is capped at ~5,000 calls/day (License 2.4). The connector
counts every OAuth + search call against a per-UTC-day budget
(`NAGUS_EBAY_DAILY_BUDGET`, default 5000) and, when present, honors a
rate-remaining response header. On exhaustion it backs off until the next UTC day
(logged, not errored) and **never rotates keys or otherwise circumvents the cap**.
`GET /metrics` exposes `nagus_ebay_api_calls_{budget,used,remaining}`
(Prometheus text). Size `serve.ingestInterval` so daily ingests stay under budget.

## eBay content freshness (License 8.1(b))

Stored eBay listings must be deleted once no longer public and displayed data
must be < 6h older than eBay. After each ingest -- an incomplete or
failed fetch included, so an outage over 6h empties them -- nagus purges eBay
items, offers and price history not re-seen within `EbayContentMaxAge` (6h): live listings are re-ingested
(their `SeenAt` refreshed), stale/ended ones fall past the cutoff and are removed.
**Set `serve.ingestInterval` well under 6h** (e.g. 30m-1h) so live listings are
refreshed before the window closes. Non-eBay sources are not eBay Content and are
not purged under this rule.

What survives the purge is `held_listings` (operator decision, 2026-11-30), one
row per listing from its first poll: source, item number, quark product id, first
known price and its currency, condition and dates, plus potential match keys:
up to 8 part-number codes and a capacity read from the listing's text, with
`match_vetted` false when that text had not passed glovebox (pass such codes
through glovebox before quark or an agent reads them). No text, link or seller. A row
is forgotten 24 hours after its stated end, or 90 days after the pass that last
saw the listing newly polled (for listings first held at the v0.17.3 upgrade: 90 days
after the upgrade), whichever is first. Forgetting runs with the source's own
polls and at startup; after removing the source or rolling back for good, run
`DELETE FROM held_listings`. Delete pre-upgrade dumps once the release is verified: they still hold the
purged rows.

### Sandbox testing

To validate against the real eBay APIs without spending the production budget,
use the eBay **Sandbox** (License 8.4, a separate test environment):
`NAGUS_EBAY_SANDBOX=true` routes the connector to `api.sandbox.ebay.com`. The
opt-in integration test is build-tagged so the default `go test ./...` stays
offline:

```
NAGUS_EBAY_SANDBOX_CLIENT_ID=... NAGUS_EBAY_SANDBOX_CLIENT_SECRET=... \
  go test -tags ebayintegration ./internal/connector/ebay/
```

Sandbox Application Keys live in Vault at `eso/nagus/testing`, under the **same
keys** as production `sources` (`ebay_client_id`, `ebay_client_secret`) -- export
them to `NAGUS_EBAY_SANDBOX_CLIENT_ID` / `_SECRET` for the test. Never publish PII
or restricted data to the sandbox.

### Seller profile enrichment (optional, off by default)

`NAGUS_EBAY_SELLER_PROFILE=true` enables a per-seller second API call (eBay
Shopping `GetUserProfile`) that adds `seller_account_age_tier` and
`seller_recent_sales_tier` to items. It is **off by default** because each
distinct seller costs one budgeted call. The seller username is used only as a
transient lookup argument (never stored); results are cached per fetch and taken
as a fresh snapshot each run. **Validate the `GetUserProfile` field mapping
against the sandbox / live keyset (nagus-hm0) before enabling in production.**

## Categories

- **hdd**: eBay source + `$/TB` valuation. Live ingest needs eBay credentials +
  `serve.ingestInterval`. nagus stores NO eBay user PII (no seller username or
  per-seller key); only coarse, per-listing seller-trust tiers land on the item,
  which is why we take the Marketplace Account Deletion opt-out. See SECURITY.md.
- **land**: structure-first scoring over a **Zillapi** source (`type: zillapi` in
  `sources[]`), which replaced the Craigslist RSS source (removed: Craigslist's
  Terms of Use bar automated collection, so it is a prohibited source). Set
  `land.budgetCents` / `land.minAcreageAcres` / `land.maxAcreageAcres` -- the
  connector pushes that window UPSTREAM, so it is a spend control as well as a
  filter. Enable `land.zillapiExternalSecret` for the API key, and
  `land.rentcastExternalSecret` for structure signals (without Rentcast, land
  surfaces as unassessed candidates).

  **Zillapi bills one credit per RESULT returned, not per call.** A land source is
  anchored on a bounding box (read `mapBounds` off a zillow.com map URL; a
  free-text place name is rejected upstream) and wants `intervalMinutes: 1440`
  with a small `maxItems` and a `daysOnZillow` window. Do NOT copy the 30m cadence
  used for eBay: a half-hourly poll of 50 lots is ~2,400 credits/day against a
  1,000-credit/month plan. See `docs/design/2026-07-29-zillapi-land-connector.md`.

## Watches (delivery)

Set `watches` in values (or mount a JSON config via `NAGUS_WATCHES`) -- each is a
saved query + threshold. openclaw's delivery cron polls `/watches` and routes
candidates -> quiet inbox and strong matches -> ping via the household/audience
resolver (see openclaw bead `openclaw-c0c4`). See
[`examples/watches.hdd.json`](examples/watches.hdd.json).

## Verify a deployment

```
kubectl -n <ns> port-forward svc/<release>-nagus 8080:8080
curl localhost:8080/healthz
curl -s -X POST localhost:8080/mcp -H 'content-type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
curl localhost:8080/watches
```

## Transient sources (serverpartdeals)

serverpartdeals' terms allow only temporary caching (nagus-03bk,
`internal/sourceterms`; not configurable). On the first ingest pass of each such
source after the upgrade nagus removes what it had stored and logs the counts:

- `ingest: <source> is transient-only: N stored offers, M with price-history fields and K price points to drop`
- `ingest: purged N <source> offers past their retention window`
- `ingest: purged N stale <source> items older than <window>`

Live offers are re-stored without history; anything unseen for three polls is
deleted. The `hdd reference:` and `compute reference:` log lines show the
remaining sample and how many items the exclusions kept out; `compute reference:`
also counts the identical variants it collapsed.
