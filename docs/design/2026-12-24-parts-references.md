# Design: parts price references (RAM, SSD, CPU) and barebones-equivalent compute pricing

- **Status:** proposed 2026-12-24 (nagus-1ish; fixes nagus-wvcd). Docs only: no
  code in this MR. Quark requirements are in a separate document
  (`QUARK-REQUIREMENTS.md`, routed by the coordinator).
- **Parent:** `2026-12-15-compute-category.md` (sections 2-3 are the reference
  rules this changes). eBay rule from nagus-onw is unchanged: references come
  from non-eBay data only, eBay is scored and never a source.
- **Owner decisions (2026-12-24, not reopened here):** build RAM, SSD and CPU
  price references in nagus; price compute `sff` and `server` listings as a
  **barebones-equivalent** (listing price minus the reference value of the
  included swappable RAM and SSD, and CPU where socketed); what is swappable is
  per model, not per class; long-term home of per-model upgradeability is
  quark; a model not in the table is not adjusted. PCPartPicker, Best Buy API,
  Newegg and Craigslist are prohibited. Shopify `/products.json` is allowed
  (bd memory `shopify-products-json-ruling`).

## 1. The problem, measured

Prod v0.18.1 (`2026-12-23/post-deploy-0181/compute.json`): GMKtec K12 Ryzen 7 H
255 barebones at $359 is `great` 0.48x against the same store's configured K12s;
the 32GB/1TB variant at $919 is `poor` 1.74x. Two causes:

1. The fixed credits (`ramCentsPerGB` 200, `storageCentsPerGB` ssd 6) are
   priors, not market prices, so a ladder of configurations of one chassis does
   not collapse to one number. The barebones sits far below a median made of
   configured units whose credit is under-counted.
2. The comparables are the same store's own ladder, and 265 of 276 rows are
   same-title same-price variants (colour, plug) that each count as a comparable.

A better credit fixes (1) only if it is the market price of the part, which is
what this design builds. (2) is independent of parts and is fixed in slice 1.

## 2. Source discovery (2026-12-24)

Method: at most a few polite probes per host (UA `nagus-terms-check/1.0`),
`/products.json?limit=1`, one `/collections.json`, `robots.txt`, the terms page
fetched and scanned (not only keywords: the clause text below was read). Stop
on 429. Rule applied: a terms clause banning bots, scraping or automated
collection is PROHIBITED by any mechanism; the Shopify boilerplate "spider,
crawl, or scrape" clause is covered by the owner ruling of 2026-12-15, which
does **not** cover non-boilerplate clauses.

| Host | Sells | Verdict | Deciding clause and URL |
|---|---|---|---|
| serverpartdeals.com | **RAM**: `enterprise-ram` 30, `ddr4-ram` 26, `8gb-ram`..`512gb-ram` (3-11 each). **SSD**: `solid-state-drives` 179, `sata-ssd` 91, `sas-ssds` 29, `u-2-nvme-enterprise-data-center-ssds` 40, `new-ssd-pcie` 27, `seller-refurbished-ssd` 135, `m-2` 2. **CPU**: `server-cpus` 2 only. Products-JSON shape for these collections not sampled (see "Honest limits") | **TRANSIENT-ONLY (owner ruling 2026-12-24): never a reference source** | Boilerplate (i) "spider, crawl, or scrape", (l) "automated use", (m) "harvest ... data" are covered by the ruling. But s.13 is NOT boilerplate: "You may not reproduce, distribute, modify, create derivative works from, publicly display, republish, download, store, or transmit any content from the Service without our prior written consent, except for temporary caching or as necessary for personal, non-commercial browsing ... Unauthorized use of any content, including reproduction of product listings, pricing data, or images for competitive purposes, is strictly prohibited and may result in legal action." It bars storage of any mechanism, not automated access specifically, so the ruling's carve-out does not clearly apply. Owner ruling 2026-12-24: offers may be surfaced but expire with the offer; no price history; deleted on withdrawal (nagus-03bk). https://serverpartdeals.com/policies/terms-of-service (read 2026-12-24). robots.txt: the Disallow lines seen are `/collections/vendors?...` query patterns only (first lines read; not the whole file) |
| cloudninjas.com | **SSD**: `all-ssds` 219, `2-5-nvme-u-2/u-3-solid-state-drives`, per-chassis "solid-state-drive-upgrades" collections. **RAM**: per-chassis "server-ram-memory-upgrades" collections (e.g. 19 products). CPU not confirmed. Also servers, NICs, Mac Pro parts | **CLEAR** (terms) | Terms page is a sales agreement (payment, scheduled-order pricing, warranty transfer); no clause on use of site content, robots or automated access. https://cloudninjas.com/policies/terms-of-service (read 2026-12-24). robots.txt Disallows only sort/`+` collection URLs. `www.` `/products.json?limit=1` answered 200 JSON; the next two requests (a 250-item feed, a collection feed) answered **429 Retry-After 60**, so probing stopped and shape is unsampled. Data-quality caveat: a configurator reseller, prices unmeasured |
| nemixram.com | RAM: DDR4/DDR5, UDIMM/SODIMM/RDIMM titles (3 products seen, `/products.json?limit=3` 200 JSON) | **UNVERIFIED** | `/collections.json` answered **429**; stopped. Terms not read. Seen titles are "OEM Compatible 370-BBZF" style (e.g. 32GB DDR5 ECC UDIMM at $1,059.99), i.e. OEM-part-number resale at a premium, not street price: if cleared, it needs a compatibility-listing exclusion (recommendation 5) |
| memory.net, memoryexpress.com, cpu-world.com, xbyte.com | RAM / CPUs | UNVERIFIED (treated DROP) | 403 on `/products.json`; bot-challenged, no polite path. Not retried |
| ramcity.com.au | RAM | DROP (out of scope) | 429; non-US, not USD |
| techbuyer.com, disctech.com, orionmemory.com, bargainhardware.com, centralcomputers.com | RAM / drives / servers | no feed | `/products.json` returned HTML or a redirect (not Shopify). Not worth custom code with terms unread |
| parts-people.com, mrmemory.com, ramdirect.com, itcreations.com | RAM / parts | no feed | `/products.json` 404 |
| ssd.com, store.teamgroupinc.com, memorymasters.com | - | not assessable | connection failed |
| PCPartPicker, Newegg, Best Buy API, Craigslist | - | **PROHIBITED / DROP** | owner list; unchanged, not probed |
| store.minisforum.com, ameridroid.com, apple.com | mini PCs, SBCs | PROHIBITED | 2026-12-21 `compute-sources` REPORT; unchanged, not probed |

Probe note: one request to `https://www.ebay.com/products.json?limit=1` was
sent by mistake in a batch of host probes; it answered a 302 and nothing was
read or stored. eBay is not a source.

### Honest limits of what discovery found

1. **No allowed source covers what mini PCs use.** A GMKtec K12 holds DDR5
   SO-DIMM and an M.2 2280 NVMe. What was found is enterprise: RDIMM / UDIMM
   server memory, SAS/SATA/U.2 enterprise SSDs, two server CPUs. Consumer
   SO-DIMM and M.2 NVMe have **no CLEAR source** (nemixram is UNVERIFIED and
   priced as OEM-compatible resale). The headline K12 fix therefore cannot
   ship on discovered sources alone. See owner decision 2.
2. **CPU has almost no coverage** (2 products). The CPU reference is designed
   (section 3) but its slice is gated on a source (slice 5).
3. serverpartdeals and Cloud Ninjas product feeds were not sampled in this
   round (serverpartdeals returned a non-JSON body (status not captured, probably
   429) on the collection feeds after the collections list; Cloud Ninjas as above). Title shape, variant structure and
   condition fields are unverified. Slice 1 starts with a recorded fixture.
4. The server `storage_kind` hdd credit does not need a new reference: the
   existing `hdd.StoreSource` already medians $/TB from non-eBay offers.

## 3. Parts: category or reference-only feed?

**Recommendation: a new category `parts`, scored never, surfaced by search
only.** It reuses everything: the Shopify connector (config only, scoped by
`collections`), the glovebox gate, the item store, retention (30-day `SeenAt`
window for stores), the `StoreSource`-style read-time median. A "reference-only
feed" would need a second store path with its own retention and no benefit.
The cost is that parts rows exist in `search_items`; they are public prices and
harmless, and a later slice can add part deals without migration. No watch is
configured on `parts` in v1. The category config marks it
`referenceOnly: true`, which the surface honours by excluding `parts` from
default `search_items` results unless `category=parts` is asked for (so the
compute and hdd result sets are not diluted). A host may feed two categories as
two source entries with different `name`s (existing SOP).

### Parts extract schema

`internal/extract/parts`, deterministic regex plus compiled dictionaries, no
LLM, same containment as hdd/compute: every string attribute is an enum member
or a canonical string from a compiled table; **no listing text is copied**.
Unknown = absent, never 0 (as compute).

| Attribute | Type | Values | ram | ssd | cpu |
|---|---|---|---|---|---|
| `part_kind` | enum | `ram` `ssd` `cpu` | req | req | req |
| `capacity_gb` | int, GB (1 TB = 1000) | 1..65536 (module total for a kit) | req | req | - |
| `module_count` | int | 1..16 (kit "2x16GB" = 2) | when stated | - | - |
| `ram_gen` | enum | `ddr3` `ddr4` `ddr5` | req | - | - |
| `ram_form` | enum | `udimm` `sodimm` `rdimm` `lrdimm` | req | - | - |
| `ecc` | bool, present only when true | | when stated | - | - |
| `speed_mts` | int | 800..9600 | when stated | - | - |
| `ssd_interface` | enum | `nvme` `sata` `sas` | - | req | - |
| `ssd_form` | enum | `m2` `2.5` `3.5` `u2` `u3` `e1s` `aic` | - | when stated | - |
| `ssd_class` | enum | `consumer` `enterprise` | - | derived: sas/u2/u3/e1s/aic = enterprise; sata/nvme m2 = consumer | - |
| `cpu_model` | enum (table) | `E5-2680 v4`, `Gold 6130`, `EPYC 7302`, `i5-8500T` | - | - | req |
| `cpu_socket` | enum (table) | `LGA2011-3`, `LGA3647`, `SP3`, `LGA1151` | - | - | from table |
| `condition` | the item field | `new` `open-box` `refurb` `used` (`parts` excluded) | | | |
| `listing_format`, `bundle` | as compute | | | | |
| `part_key` | string | derived, see below | | | |

Out of scope, rejected with `listing.ErrNotInCategory` and a named reason, in
the same shape as compute: `hdd` (belongs to the hdd category), `gpu`,
`motherboard`, `cooler_psu_case`, `adapter_caddy_tray` (a "caddy" is not an
SSD), `lot` (several units), `server_system` (a whole server with parts
installed: belongs to compute), `unclassified`. A listing that says "compatible
with <OEM part number>" is tagged `oem_compat` and excluded from the reference
(recommendation 5).

**Part key** (the grouping key for the reference):

| Kind | Key | Unit of the reference |
|---|---|---|
| `ram` | `ram:<gen>:<form>[:ecc]:<band>` where band is the module-size band `<=8` `16` `32` `64+` | median cents per GB |
| `ssd` | `ssd:<class>:<interface>:<form>:<band>` where band is `<=500` `1000` `2000` `4000+` GB | median cents per GB |
| `cpu` | `cpu:<cpu_model>` | median cents per CPU |

Per-GB with capacity bands (not exact capacity) so a 16 GB and 32 GB module
share evidence while a $/GB at 4 GB (high) does not price 64 GB. Speed
(`speed_mts`) and endurance are extracted but **not in the key** in v1: the
samples are too thin to split further; they stay on the row for a later
dispersion test.

### 3a. What the owner rulings mean for v1 coverage

serverpartdeals is transient-only (decision 1): it is **never** a reference
source for hdd, compute or parts, and keeps no price history. The only CLEAR
parts source is therefore Cloud Ninjas, one source. With `minPartSources` = 2
**no parts reference is reachable in v1**: every `nagus_parts_reference` key
reports `below_min_sources` and every adjusted compute listing is
`parts_reference_missing`. This is the intended, measured gap (decision 2), not
a bug; the default stays 2 so a one-store price is never presented as a market
reference. Coverage grows only when a second CLEAR source is found (item 6).
Consequence outside this design: serverpartdeals leaves the `hdd` store median
and the compute server comparables; nagus-03bk owns that change, and slice 1's
>= 2 sources rule must be tested without it.

### The reference per part key

Computed at read time from stored items, never persisted, exactly the
`hdd.StoreSource` pattern (cache TTL, 30-day max age, `Now` injected):

- Comparable = non-eBay (by source id, structural, no switch), USD, `fixed`
  listing, not `bundle`, not `oem_compat`, `part_key` present, price > 0.
- **Dedupe first**: items with the same (source id, `part_key`, capacity,
  condition, price) count once.
- **Condition bucket**: `new` and `used` (`open-box`, `refurb`, `used`). A
  host's included parts are credited from the bucket of the host's own
  condition class (a new mini PC's RAM is new). No factor guesswork across
  buckets: a missing bucket is a missing reference.
- Reference = median over **per-source medians** (each source counted once, so
  one store with a large ladder cannot dominate), over >= `minPartSamples`
  (default 5) deduped listings from >= `minPartSources` (default 2; see section 3a) distinct sources.
- **Below the minimum: no reference.** A host that needs it becomes
  `parts_reference_missing` (section 4). No class-level fallback and no eBay
  fallback, as in the compute design.

## 4. How compute uses it

### Barebones-equivalent price

```
bare(L)  = price(L) / factor(L.condition) - credit(L)         (unchanged shape)
credit(L)= sum over swappable parts p of L of included_qty(p) * partref(p, bucket(L))
```

Only the **swappable** parts of L are credited. A part that is soldered in L's
model is part of the key instead (as mac and sbc are today): `model_key` gains
the soldered dimension, e.g. `EVO-X2 AI Max+ 395 128GB`. The reference is then
the median of `bare(c)` over comparable c with the same key, as today. The
credit constants `ramCentsPerGB` / `storageCentsPerGB` are removed for swappable
parts. The hdd `$/TB` reference supplies the credit for `storage_kind` hdd.

### Per-model swappability table

`internal/extract/compute`, next to `nvme_slots` (`tables.go`), checked and
dated, the same discipline: **filled only for models someone has verified; a
model not in the table has none of these attributes and is not adjusted.** Until
quark serves the data (QUARK-REQUIREMENTS.md) this table is the source.

```
model          ram                      ssd                  cpu       note
K12            swappable ddr5 sodimm 2  swappable nvme m2 1  soldered  checked <date> <url>
EVO-X2         soldered                 swappable nvme m2 1  soldered  Strix Halo, LPDDR5X
M920q          swappable ddr4 sodimm 2  swappable nvme m2 1  socketed LGA1151 (35W T-parts)
R730           swappable ddr4 rdimm 24  bays                  socketed LGA2011-3
```

A model's state per dimension is one of `swappable` / `soldered`, with
`gen`/`form` for RAM and `interface`/`form` for SSD. Each row cites where it was
checked. A test enforces that every row names a class and a date.

### What is not adjusted, and what is logged

A listing (or comparable) falls into exactly one basis:

| Basis | When | Effect |
|---|---|---|
| `adjusted` | model in the table, every swappable part has a reference in its bucket | scored, key = model + soldered dimensions |
| `exact_config` | model **not** in the table | **not adjusted**. The key becomes model + chip + ram + storage (all of it, as for mac), so only identical configurations compare; scored only if >= 5 deduped identical-config comparables from >= 2 sources exist |
| `parts_reference_missing` | model in the table but a swappable part's reference is missing or below minimum | **unscored**, no verdict |

`exact_config` is the no-guessing rule applied honestly: it is stricter than
today and will leave most unknown models `unknown-no-reference`.

New outcome `parts_reference_missing` joins the existing ones (the sum test
still holds). Each pass logs, once per distinct `(model, part_key)`, one line:
`compute: parts reference missing model=<m> part_key=<k> have=<n> need=<N>
sources=<s> listings=<count>` and exports
`nagus_compute_items{class,outcome="parts_reference_missing"}`; the per-part
coverage is `nagus_parts_reference{part_kind,outcome}` with outcomes `ok`,
`below_min_samples`, `below_min_sources`, `no_bucket`. The rationale of an
unscored row says which part was missing. This is the "failure that looks
like success" guard: a silent drop of every K12 would otherwise look like a
quiet category.

### The nagus-wvcd fixes that remain (independent of parts)

1. **Identical spec+price variants count once.** Comparables with the same
   (source id, `model_key`, `ram_gb`, `storage_gb`, `storage_kind`, condition,
   `price_cents`) collapse to one; the listing being scored also excludes its own
   duplicate group, so a colour variant never references its twin.
2. **A verdict needs comparables from >= 2 distinct sources.** After dedupe and
   excluding L's group, fewer than 2 distinct non-eBay sources among the
   comparables is `below_min_sources`: no verdict, counted, logged. Per-source
   medians are then medianed (a ladder of 6 K12 variants is one voice).
3. The 39 keyed servers whose RAM is not in the title stay `spec_unknown`;
   unchanged.

## 5. Slices

One MR each. Order: 1 independent; 2, 3 in either order after 1's fixture; 4
needs 2 and 3; 5 is gated on a source. t3 files the beads.

1. **wvcd fixes: dedupe and >= 2 sources.** `internal/valuation/compute`
   only; no parts. *Tests:* from `valuation/compute.Source` over a memory store:
   (a) 265 same-spec same-price variants of one key produce one comparable and
   a sibling is not its own reference; (b) a key whose only comparables come
   from one source yields `below_min_sources`, no ratio; (c) the outcomes still
   sum to items considered; (d) a regression fixture built from the GMKtec K12
   rows shows the verdict no longer depends on variant count.
2. **Parts extractor and category `parts` (unscored).**
   `internal/extract/parts`, `internal/category/parts.go`, config wiring,
   `referenceOnly`, the OEM-compat flag, a recorded fixture of the Cloud Ninjas feed
   (serverpartdeals is never a parts source). *Tests:* table tests on captured real
   titles for each kind, each out-of-scope reason, kit vs module capacity,
   unknown-vs-none; an end-to-end test from a run config with a fixture source
   through ingest to `search_items` asserting stored attributes, the per-reason
   skip counts, and that default `search_items` excludes `parts`.
3. **Parts reference.** `internal/valuation/parts`: per-source medians, bands,
   buckets, dedupe, min samples and sources, structural eBay exclusion, cache.
   *Tests:* hand-built corpora: eBay row never enters (mutate a source id to
   eBay, ratio unchanged); below minimum returns no reference for each of the
   three reasons; two stores of unequal size weigh equally; a part key with a
   single source returns `below_min_sources` at the default; metric outcomes sum.
4. **Swappability table and barebones-equivalent scoring.** The model table
   (checked rows for the K12, EVO-X2, M920q and a few servers), the soldered
   dimension in `model_key`, `credit` from `valuation/parts`, the three bases,
   `parts_reference_missing`, hdd credit from `hdd.StoreSource`, the removed
   constants (config migration noted in CHANGELOG). *Tests:* from the outermost
   surface entry point: with a synthetic parts reference the K12 barebones
   ($359), 16GB/512GB and 32GB/1TB variants land within one verdict band of
   each other and none is `great`/`poor` merely because of config; a model not
   in the table is `exact_config` and never receives a credit; a soldered-RAM
   model (EVO-X2) never has RAM credited; a missing part reference yields
   `parts_reference_missing` with the logged line asserted.
5. **CPU reference and chassis keys.** `partref` for `cpu`; for socketed server
   models only, `model_key` drops the chip and the CPU is credited, widening
   samples (an R730 with E5-2620 v3 compares with one with E5-2680 v4).
   **Gated on a CLEAR CPU source** (only 2 products found). *Tests:* a key
   built from two chips yields the same `bare` for the same chassis; soldered
   CPUs are never credited.

Each slice's docs: CHANGELOG, `.agent/system/architecture.md` (reference
section), `docs/DEPLOY.md` (config) in the same MR.

## 6. Owner decisions (2026-12-24) and recommendations

Owner decisions:

1. **serverpartdeals is TRANSIENT-ONLY under its terms s.13.** Offers may be
   surfaced but expire with the offer: never a reference source (hdd, compute
   or parts), no price history, deleted on withdrawal (bead nagus-03bk).
   Parts v1 sources = Cloud Ninjas only; see section 3a for what that means for
   `minPartSources` = 2 (no parts reference reachable until a second source).
2. **No source for consumer SO-DIMM and M.2 NVMe: accept the gap and measure.**
   Ship slices 1-3; `nagus_parts_reference` and `parts_reference_missing` are
   the measurement. A one-source reference and a hand-kept table were not
   adopted.
3. **Parts is a searchable category `parts`** with `referenceOnly` default
   exclusion from `search_items` (section 3).

Recommendations kept open (not yet ruled):

4. **Credit in a model not in the table:** `exact_config` (stricter, honest)
   over the old fixed credit; most unknown models stay unscored.
5. **OEM-compatible resale listings** ("compatible with Dell 370-BBZF"): flag
   `oem_compat` and exclude from the reference; a premium channel, not the part
   price.
6. **Probe more hosts** (Shopify RAM/SSD stores, e.g. nemixram once
   Retry-After passes) before slice 2: yes, one polite pass by a human or a
   later session; this round stopped on 429 at three hosts.

## 7. Verification habits applied

- Every dropped or unadjusted listing is counted and logged by reason; coverage
  per part key is a metric, not an absence of errors.
- A bound that drops data logs what it dropped (min samples, min sources, bucket
  missing).
- After deploying a config-only change (new sources, `referenceOnly`), confirm
  the pod restarted before reading the metrics.
