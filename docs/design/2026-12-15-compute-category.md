# Design: compute category (servers, SFF PCs, SBCs, Mac mini / Mac Studio)

- **Status:** proposed 2026-12-15 (nagus-ic1), revised 2026-12-18 for the
  owner's eBay decision (nagus-onw): the reference is built from non-eBay data
  only. Slices 1 (extractor, nagus-bo5z) and 2 (reference and score, nagus-ly0d) are
  implemented; slices 3-5 are not (see "Slice 1 as built" and "Slice 2 as
  built", section 6).
- **Parent:** `2026-07-01-nagus-design.md` (the spine, category = plugin
  bundle). Read that first; this document only fills the compute bundle and
  records the source decisions.
- **Owner decisions (2026-12-14/15):** one category for all four classes; the
  deal rule is value ranking against a reference price, not a list of price
  caps; the specs that matter are RAM / unified memory, CPU generation / chip,
  and storage + NVMe slots / bays; conditions are used, refurbished, open-box
  and new-on-sale.

## 1. Scope and classes

One category id, `compute`. Each item carries `compute_class`:

| Class | In | Examples |
|---|---|---|
| `server` | complete rack or tower servers, including barebones | Dell PowerEdge R730, HPE DL360 Gen10, Supermicro 1U |
| `sff` | complete small form factor / mini PCs, including barebones | ThinkCentre M920q Tiny, EliteDesk 800 G4 Mini, OptiPlex 7060 Micro, NUC, Beelink, Minisforum |
| `sbc` | single board computers and compute modules | Raspberry Pi 5, CM5, Orange Pi 5, Rock 5B |
| `mac` | Apple desktops without a display | Mac mini, Mac Studio |

Out of scope, rejected at extract with `listing.ErrNotInCategory` and a named
reason:

- `laptop`, `all_in_one` (iMac included), `full_tower` consumer desktops
- `component`: loose motherboards, CPUs, DIMMs, drives (drives belong to `hdd`)
- `accessory`: cases, power supplies, rails, docks, cables, "for Mac mini"
- `lot`: more than one unit in one listing ("lot of 5"), since the price is
  not a unit price
- `network`, `storage_appliance`: switches, firewalls, NAS units, disk shelves
- `unclassified`: no rule placed it in one of the four classes

Also out of scope: GPUs and GPU value, performance benchmarks (no licensed
data source), power draw, any buying action.

## 2. Extract schema

`internal/extract/compute`, deterministic regex and dictionaries, no LLM, same
containment as `internal/extract/hdd`. Input is the gated title plus gated
aspects; on Shopify the RAM and storage of a mini PC are usually in
`aspects["variant"]`, which is read before the title. The output is typed
fields and closed enums in `item.Attributes`. **No listing text is copied into
an attribute:** a string value is either an enum member or a canonical string
from a table compiled into nagus.

| Attribute | Type / unit | Values | server | sff | sbc | mac |
|---|---|---|---|---|---|---|
| `compute_class` | enum | `server` `sff` `sbc` `mac` | required | required | required | required |
| `model` | enum (table) | e.g. `R730`, `M920q`, `Raspberry Pi 5`, `Mac mini` | when known | when known | when known | when known |
| `chip` | enum (table) | e.g. `i5-8500T`, `2x E5-2680 v4`, `M4 Pro`, `BCM2712` | when stated | when stated | implied by model | when stated |
| `chip_gen` | enum (table) | e.g. `intel-8`, `zen3`, `xeon-e5-v4`, `apple-m4` | from chip | from chip | from model | from chip |
| `ram_gb` | integer, GiB | 0..4096 | installed | installed | on board | unified |
| `storage_gb` | integer, GB (1 TB = 1000) | 0..1000000, sum of included drives | included | included | included eMMC/SSD, 0 if bare | internal |
| `storage_kind` | enum | `ssd` `hdd` `mixed` | when stated | when stated | when stated | omitted (always SSD, in the key) |
| `nvme_slots` | integer | 0..32 | from model table | from model table | from model table | omitted (soldered) |
| `drive_bays` | integer | 0..128 | stated or model table | from model table | omitted | omitted |
| `model_key` | string | see below | derived | derived | derived | derived |
| `listing_format` | enum | `fixed` `auction` | from eBay `buying_options`; `fixed` for stores | same | same | same |
| `bundle` | bool | `true`, else absent | - | - | kits: board plus case, PSU, card or accessories | - |
| `discount_pct`, `list_price_cents` | integer | as in wine | store "was" price | same | same | same |

`listing_format` is stored because the reference is computed from stored items
and connector aspects do not reach them. `discount_pct` is written only by the
wine extractor today, so compute's extractor writes it too.

`condition` is the item's existing field, with compute's own vocabulary:
`new`, `open-box`, `refurb`, `used`, `parts`. Unlike hdd, eBay 1500 maps to
`open-box`, not `new`; 2000-2500 range codes map to `refurb`, 3000 to `used`,
7000 to `parts`. A source may declare `defaultCondition` for listings that
state none (a manufacturer's own store sells new). There is no inferred
default.

**Unknown and none are different values.**

- Unknown = the attribute is **absent**. Never `0`, never `"unknown"`, never a
  guess.
- None = the attribute is **present and 0**, and only when the listing says so
  ("barebone", "no RAM", "no SSD/HDD") or the class rule says so (a bare
  Raspberry Pi has `storage_gb` 0).

Collapsing the two would make every listing that forgot to mention RAM look
like a barebone, and every barebone look like a bargain.

In v1 `chip` enters the score through the model key. `chip_gen`, `nvme_slots`
and `drive_bays` do **not** enter the score: they are attributes on the row for
reading and filtering. Ranking is within a model key (open question 5).

`nvme_slots` and `drive_bays` are properties of the chassis, so they come from
a small compiled model table, filled only for models someone has checked. A
model not in the table has neither attribute.

### Model key

The grouping key for the reference price. It contains what changes the price
and cannot be adjusted for afterwards:

| Class | Key | Example |
|---|---|---|
| `mac` | model + chip + ram + storage (all soldered) | `Mac mini M4 16GB 512GB` |
| `sbc` | model + ram (soldered) | `Raspberry Pi 5 8GB` |
| `sff` | model + chip (RAM and storage are swappable, adjusted in section 3) | `M920q i5-8500T` |
| `server` | model + chip including socket count | `R730 2x E5-2680 v4` |

If any component of the key is unknown, `model_key` is absent. The item is
still stored and searchable; it is unscored with reason `no_model_key`.

## 3. Hard filter and score

### Hard filter defaults

```
category = compute
RequirePriced = true
AllowedConditions = new, open-box, refurb, used
MaxPriceCents = budgetCents from category config, default 0 (none)
```

No RAM, storage or generation floors. `score.Filter` fails an item whose
bounded attribute is missing, so a RAM floor would silently drop every listing
whose RAM did not parse, and a category has one `Filter`, so a floor could not
differ by class. Specs act through the score instead. `parts` is excluded by
the condition list, and so is an empty condition; both are counted (below).

### The reference

**Owner decision 2026-12-18 (nagus-onw): "Non-eBay model, compare eBay".**
Reference prices are built only from non-eBay data. An eBay listing may be
scored against that reference but never feeds it. nagus does not ask eBay for
permission. This is the owner's decision and is recorded, not reopened here.

For a listing L with model key K, the reference is the **median of the
equivalent prices of the other stored, comparable, non-eBay listings with key
K**, computed at read time and never persisted. L itself is excluded. L may be
an eBay listing; the comparables never are.

A listing is a **reference source** only if its item source is not eBay. This
is fixed in the valuation code, by the item's source id, not by a config
switch: a flag that could be flipped to put eBay back in would undo the
decision with one line of gitops config, so the earlier per-source
`referenceComparable` switch is dropped. The eBay exclusion is tested
(slice 2).

A listing is comparable when it is a reference source, is priced in USD, has a `model_key`, has a
non-parts condition, has `listing_format` `fixed` (a current bid is not a
price), is not a `bundle`, and, for `sff` and `server`, has both `ram_gb` and
`storage_gb` present and, when `storage_gb` > 0, a `storage_kind` of `ssd` or
`hdd`. A listing that fails these is not scored either, whichever source it comes
from.

**Which v1 sources feed the reference** (all items in the `compute`
category, from the item store; the sources are in section 4):

- **Shopify stores** (Beelink, serverpartdeals servers, Minisforum once
  probed): the only v1 feeders. Their items are priced, gated and extracted
  like any listing.
- **rpilocator**: offer-only, so it creates no items and feeds nothing. It
  never supplies a price.
- **Deals mail** (the imapmail promo sources and the deal ledger): offers and
  deals, not `compute` items, so not a feeder in v1. A later slice could
  promote them; that is not in this design.
- **eBay**: never. It is scored, not a source.

Honest consequence: in v1 the reference exists only for model keys that at
least 5 other Shopify listings share. Beelink and Minisforum list one
listing per model, and serverpartdeals' server collections hold a few dozen
products across many keys, so **most keys will not reach the minimum and
most eBay listings will get no verdict at first**. That is accepted. The
outcome counters below measure how many, and more non-eBay sources are how
coverage grows.

**Condition and spec adjustment.** Every comparable is converted to a
used-condition price of the bare key before taking the median:

```
equiv(x)    = price(x) / factor(x.condition) - credit(x)
credit(x)   = x.ram_gb * ramCentsPerGB + x.storage_gb * centsPerGB[x.storage_kind]   (sff, server)
            = 0                                                             (mac, sbc: already in the key)
reference_K = median(equiv(c) for comparable c with key K, c != L)
expected(L) = (reference_K + credit(L)) * factor(L.condition)
ratio(L)    = price(L) / expected(L)
```

Starting values, all category config, all unmeasured priors to be revised once
a month of data exists: `factor` = new 1.35, open-box 1.20, refurb 1.10, used
1.00; `ramCentsPerGB` 200 for sff and 100 for server (ECC DDR4 is cheaper per
GB); `centsPerGB` ssd 6, hdd 1 (one rate for both would credit a server with
8x4TB of spinning disk about $1,900 and call it great). A comparable whose `equiv` is <= 0 is dropped as
`credit_exceeds_price`.

`ratio` is price over expected price, lower is better, which is exactly
`score.DealSignal.Ratio`. So the spine needs no change and the verdict cuts
are the hdd ones: great <= 0.80, good <= 0.95, market <= 1.10, else poor. This
is the "spec value per dollar": more RAM or storage for the same price raises
`expected` and lowers the ratio.

**Window.** The reference reads only non-eBay items, so the window is the
Shopify one: listings stay while the store lists them and are capped by the
30-day `SeenAt` bound, as in `internal/valuation/hdd.StoreSource`. eBay
listings (purged 6h after last seen, License 8.1(b)) are scored when listed
and are not in any window.

**Minimum sample: 5 other non-eBay comparables**, config
`minReferenceSamples`. hdd uses 3, but a compute key pools four conditions
through assumed factors and, for sff/server, assumed credits, so it needs more.

**Below the minimum: no score.** Verdict `unknown-no-reference`, no ratio,
for an eBay or a store listing alike. The item is logged and counted in the
outcome `below_min_samples` (below). There is **no fallback to eBay data** at
any level, however thin the non-eBay sample is, and no class-level fallback: the median of "all sff" mixes a $90 M700 with a $600
MS-01, and would emit a confident verdict that is mostly a statement about
which model the listing is.

**Is 5 reachable?** Only the non-eBay count matters, so the eBay query shape
no longer decides it; the stores do (see above). eBay sources should still be
narrow, one per product family ("thinkcentre tiny m920q"), so the 50 rows of an
unpaginated search fall into few keys and are not wasted on auctions and
accessories. The `below_min_samples` count per key is how we learn which
model keys need a non-eBay source, and which eBay queries are not worth
polling.

**New-on-sale.** New listings are scored like the rest. A single store's own
mini PC has one listing per model and will normally never reach the minimum;
for those the deal signal is the existing store-stated `discount_pct`, matched
by a watch with `min_discount_pct`. That says the seller cut the price, not
that the price is good.

**Shipping is not in the price** in v1; the eBay connector reads item price
only. See open question 3.

### Nothing disappears silently

The failure to avoid is a category that looks quiet because it is dropping or
failing to score everything. Required in slices 1 and 2:

- Every ingest pass logs one line per source: fetched, stored, and skipped by
  reason (the out-of-scope reasons of section 1, plus `no_price`).
- Every surface pass counts stored items by outcome: `scored`,
  `no_model_key`, `below_min_samples` (no verdict: fewer than the minimum
non-eBay comparables), `auction`, `bundle`, `non_usd`,
  `spec_unknown` (sff/server with RAM or storage absent, or storage of mixed or
  unknown kind), `filtered_condition`,
  `credit_exceeds_price`. Exported as
  `nagus_compute_items{class,outcome}` and logged once per pass.
- The reasons sum to the number of items considered. A test asserts it.
- An unscored row still surfaces, with tier `unranked` and the reason in its
  rationale.

## 4. Sources v1

Verdicts from the 2026-12-15 source check, also recorded in the parent doc's
A.8.1. "Listing" = items in the `compute` category, gated, extracted and
scored. "Offer-only" = no category: offers accumulate, no items.

| Source | Kind | Verdict 2026-12-15 | Work needed |
|---|---|---|---|
| eBay Browse | listing, all four classes; **scored against the non-eBay reference, never a reference source** (owner decision 2026-12-18) | YES (already in use for hdd) | code: category ids, shared call budget |
| Beelink (bee-link.com) | listing, `sff`, new | YES: `/products.json` returned JSON; boilerplate ToS allowed by owner ruling 2026-12-15 | config, plus `defaultCondition: new` |
| Minisforum (store.minisforum.com) | listing, `sff`, new | Terms covered by the ruling; **mechanically unconfirmed** (`/products.json` answered 429 twice, never seen) | config, after one successful probe |
| serverpartdeals | listing, `server` | Allowed (live for hdd), **server contents not inspected**: its `/collections.json` also lists server collections (e.g. `enterprise-data-center-server`, 42 products; checked 2026-12-15, contents not inspected) | config: a second source entry scoped by `collections`, on a host that rate limits hard |
| rpilocator.com RSS `/feed/` | **offer-only**, `sbc` stock events | YES for personal use; at most 1 request per minute | code: new connector |

Notes:

- **eBay category ids are resolved with the Taxonomy API** (tree 0, US), by
  configured category name, at startup. The resolved id and name are logged,
  a name that does not resolve is a startup error, and the calls count against
  the daily budget. The `111418` seen in Mac mini URLs is an inference from URL
  structure and must not be hardcoded.
- **The eBay call budget is per connector instance today**
  (`newCallBudget` in `ebay.NewConnector`), so N eBay sources each believe they
  own the 5,000 calls/day. Adding per-family sources needs one budget shared by
  the keyset first.
- **An eBay source with no `query` currently searches "internal hard drive".**
  For `compute` a missing query is a startup error.
- **rpilocator delivers little in v1.** Offer-only means no items, so nothing
  in `search_items`, no watch ping, no served text. v1 collects the events so
  their volume and shape are known; alerting is open question 4. Its items
  link to third-party retailers, so the connector needs an explicit link-host
  policy (`urlPolicyForSource`).
- **savemyserver** is already collected offer-only and is an obvious `server`
  candidate. Not in v1: promoting it sends a 36-page catalogue through the
  gate, and serverpartdeals answers the same question first.

Not sources: Apple Refurbished, Back Market, Newegg (terms prohibit automated
access); Best Buy Developer API (licence and 72h cache cap); Mac of All Trades,
OWC, PiShop.us, CanaKit, Discount Electronics (no Shopify feed found). Swappa,
Woot, Micro Center, Amazon Renewed, Adafruit, Reddit and PCLiquidations are
unverified and stay out until their terms are read.

## 5. Identity (later, not v1)

v1 groups on `model_key` inside nagus and sends quark nothing new. Later, in
quark's beads:

- **SKU level: Open Icecat** (CLEAR with conditions in quark
  `docs/design/2026-09-24-catalog-source-verification.md`), useful only if the
  brands here (Lenovo, Dell, HP, Apple, ...) are Open Icecat sponsors. That
  coverage could not be read on 2026-12-15 and is unverified.
- **Family level: Wikidata** (CC0): canonical names and aliases for chips and
  model families. No MPN or GTIN on the items sampled, so it cannot do SKU
  matching.
- **Constraint for both:** `search_items` is an LLM surface. Icecat-derived
  attributes must never reach one (quark's condition 4a/4b), so nothing
  Icecat-derived may be written into item attributes, the model key or the
  compiled tables of section 2. quark may use it for alignment and return an
  id.

## 6. Slices

Each is one MR. Order: 1, then 2 and 3 in either order, then 4; 5 is
independent.

1. **Extractor and bundle, unscored.** `internal/extract/compute`, the model
   and chip tables, `internal/category/compute.go`, config wiring,
   `defaultCondition`.
   *Tests:* table tests over captured real titles for each class, each
   out-of-scope reason, unknown-vs-none for RAM and storage, Shopify variant
   specs, open-box distinct from new. One end-to-end test from a run config
   with a fixture source through ingest into the memory store to `/search`,
   asserting stored attributes and the per-reason skip counts.
2. **Reference and score.** `internal/valuation/compute`, verdicts on the
   surface, outcome counters and metric. The reference reads non-eBay items
   only (section 3); no `referenceComparable` switch. Useful with eBay only
   after slice 3, and only for keys slice 4 populates.
   *Tests:* worked medians with exact ratios per class; L excluded from its own
   reference; an eBay item with the same key and price never changes any
   reference (median unchanged with and without it), yet is itself scored
   against a non-eBay reference; a key with 5 eBay and 4 non-eBay comparables
   gives `unknown-no-reference` and counts `below_min_samples`;
   4 comparables give `unknown-no-reference` and 5 give a verdict;
   no class fallback; auctions neither scored nor comparable; each condition
   factor; outcome counts sum to items considered; a watch with
   `strong_verdicts: [great]` fires on the fixture's great item only.
3. **eBay for compute.** Taxonomy resolution, `category_ids`, shared per-keyset
   budget, required query, and `filter` (`ebay.Config.Filter` exists but
   `buildEbayConnector` never sets it: ask for `FIXED_PRICE` and the non-parts
   condition ids, or auctions and parts use up the 50 rows). Sizing: a source
   polled every 30 min is 48 searches/day plus token calls, so 20 family
   queries are about 1,000 of the 5,000 calls shared with hdd.
   *Tests:* httptest server asserting the search URL carries the resolved id;
   unknown category name fails startup; two sources on one keyset stop at one
   combined budget; missing query fails startup; hdd's eBay request is
   unchanged.
4. **Shopify compute sources.** Beelink, serverpartdeals servers, Minisforum if
   its probe succeeds; chart/config examples and SOP notes. Production config
   is a gitops change and the owner's deploy decision.
   *Tests:* fixture `products.json` per store (trimmed captures) through the
   real config loader and ingester, asserting class, specs, condition `new`
   for Beelink and `discount_pct`; a second serverpartdeals source does not
   expire or purge the hdd source's offers.
5. **rpilocator connector, offer-only.** New source type, link-host policy,
   minimum interval enforced in config validation.
   *Tests:* fixture feed to offers in the memory offer store; an interval under
   1 minute fails startup; a link outside the allowed hosts is dropped and
   counted; a malformed feed is an incomplete fetch and expires nothing.

### Slice 5 as built (nagus-xlpp)

- The live feed's item links are `https://rpilocator.com?vendor=<v>&utm_...`
  (not retailer URLs), so the link policy pins to rpilocator.com. Categories
  are vendor, country, model, in that order; each becomes an aspect only if it
  matches a strict token shape. Items have a guid (the offer key) and no price.
- The 1/min floor is in config validation and in `Fetch` (in-memory, so a
  restart forgets it). Zero items counts as a broken feed, not "all sold out".
- Open question 4 (restock ping) stays open: decide after two weeks of events.

### Slice 4 as built

Config only (`docs/examples/config.compute.json`), no new connector (nagus-acpl):

- `beelink` (`bee-link.com`, `defaultCondition: new`) and
  `serverpartdeals-servers` (collection `enterprise-data-center-server` only;
  source id `shopify:serverpartdeals-servers`, separate from the hdd source
  `shopify:serverpartdeals`, so neither expires or purges the other).
- **Minisforum is not configured:** `/products.json` answered 429 again on
  2026-12-20.
- **Live contents are UNVERIFIED.** Every feed answered 429 during the build, so
  the test fixtures are SYNTHETIC (marked `_synthetic`, shaped like slice 1's
  `compute_products.json`), not captures. Before prod enablement, inspect the
  real feeds: nagus-63r3.
- Extractor: a `rail kit` listing is an accessory (a server store sells them).
- Prod config is a gitops change and the owner's decision; nothing is deployed.

### Slice 1 as built

Where the code made a choice the design left open (nagus-bo5z):

- **Parsing is conservative.** A size counts as RAM or storage only next to a
  keyword (`16GB RAM`, `SSD 512GB`, `512GB NVMe`) or in the two conventional
  unlabeled shapes: an SBC's lone size is its RAM, and two unlabeled sizes in
  ascending order are RAM then storage. One unlabeled size on an sff, server or
  mac, or two in descending order, leaves both absent. `Gb/s` link speeds,
  `10GbE` and GPU memory are not capacities. `2x 480GB` multiplies.
- **A Xeon without a stated socket count has no `chip`** (and so no
  `model_key`): the key needs the count and a guess would pool 1- and 2-socket
  prices. `dual cpu`, `2x` and `quad` state it.
- **Ryzen has a `chip` but no `chip_gen`:** a model number does not fix the Zen
  generation. A lone Mac size, or a Mac without a chip, has no `model_key`.
- **SBC kits** (`kit`, `bundle`, `with case/PSU/card`) are `bundle=true`, and a
  kit's storage is unknown (absent); a bare board is `storage_gb` 0.
- **`nvme_slots` / `drive_bays`** are filled only for the Raspberry Pi 5 (0
  NVMe); server bays are read from the listing (`8 bay`, `12x3.5`). Every
  other row is absent until someone checks its manual: the ThinkCentre Tiny
  models span generations whose slot counts differ, and nothing was read for
  them in slice 1.
- **A part noun rejects a listing even when it names a known model**
  (`M920q Motherboard`, `Pi 5 Active Cooler`), unless a "with/incl/+" precedes
  it (a bundle). The T-series PowerEdge needs "PowerEdge" or "Dell" in front,
  so a ThinkPad or HP thin client `T440`/`t630` is not a server.
- **Condition:** eBay 2000, 2010, 2020, 2030 and 2500 map to `refurb`; the
  Shopify words (`Refurbished`, `Used`, `New`) map the same; a bare "new" in a
  title is not a statement (only `brand new`, `sealed`, `new in box`).
- **Skips by reason** are in the serve log line (`reasons=lot:2,laptop:1`), and
  an unpriced listing is `no_price`. An item stored before a rule existed is
  deleted by the out-of-scope rules, not by `no_price`.
- **eBay + compute was refused at startup** until slice 3 (below).
- **Exposure:** the compute attributes are in both the row-detail and the
  constrained-attribute lists, so they are served even for an ungated source.

### Slice 2 as built

Where the code made a choice the design left open (nagus-ly0d,
`internal/valuation/compute`, `internal/category/compute.go`):

- **eBay exclusion reuses `hdd.IsEbay`** (the former unexported `isEbay`,
  exported, not forked). `Build` drops an eBay item before any other check;
  nothing configures it. Tested: a reference is identical with and without
  eBay items under `ebay` and `ebay:<name>`, and an eBay item is itself scored.
- **A store listing needs 5 OTHER comparables too.** With exactly 5 non-eBay
  listings of a key, each of them sees 4 and is `below_min_samples`; the eBay
  listings of that key see 5 and are scored. The listing under test is never
  in its own reference.
- **Config** (`categories.compute` in `config.json`, all optional, each key
  overrides one default): `conditionFactors` (`new` 1.35, `open-box` 1.20,
  `refurb` 1.10, `used` 1.00), `ramCentsPerGB` (`sff` 200, `server` 100),
  `storageCentsPerGB` (`ssd` 6, `hdd` 1), `minReferenceSamples` (5; 1 is
  refused as a self-reference, 0 means the default). An unknown condition,
  class or kind, or a non-positive factor, fails startup. The defaults are the
  design's unmeasured priors, in `valuation/compute.DefaultConfig`.
- **Comparability is one rule for reference and score**, checked in this order:
  `no_model_key`, `auction`, `bundle`, `non_usd`, unpriced (`filtered_price`),
  a condition with no factor (`filtered_condition`), `spec_unknown`,
  `credit_exceeds_price` (its equivalent price is <= 0; this also stops the
  listing itself being scored), then `below_min_samples`, else `scored`.
- **Outcomes added to the design's list:** `filtered_price` (unpriced or over
  `budgetCents`; the hard filter's price predicates) and `valuation_error`
  (the item store could not be read for the reference; the row still surfaces
  unranked). They keep the sum equal to the items considered.
- **Hook:** `pipeline.Surface.AfterPass` receives every candidate of a pass
  with its filter reason or deal signal; `DealSignal.Reason` carries the
  outcome into the rationale (`unknown-no-reference: no category reference
  available (below_min_samples)`), tier `unranked`.
- **The metric is a gauge of the latest whole-category pass.** A query with
  text or a price cap sees only part of the category, so it is logged
  (`compute: surface pass: considered=N outcome=n ...`) but does not replace
  the gauge. `nagus_compute_items{class,outcome}` has every class
  (`server sff sbc mac unknown`) x outcome series, zeros included, and is
  absent from `/metrics` until the first pass.
- **Cache:** the reference snapshot is rebuilt from the item store at most
  every 5 minutes (as `hdd.StoreSource`), over the 30-day `SeenAt` window. A
  new listing therefore reaches the reference up to 5 minutes late.
- **Verdict cuts** are the hdd constants (0.80 / 0.95 / 1.10), copied as
  constants, not configurable.

### Slice 3 as built

Where the code made a choice the design left open (nagus-hw6f):

- **Source config** (compute eBay sources): `query` and `ebayCategories` are
  both required (startup error). `ebayCategories` on a non-compute source is
  an error. hdd's eBay request is unchanged (`q` and `limit` only).
- **Category names resolve at startup** via Taxonomy `get_category_suggestions`
  (tree 0, EBAY_US only): every suggestion whose name equals the configured
  name (case-insensitive) is used; none is a startup error. Resolved ids are
  logged. A network or budget error at startup also fails it (loud, not a
  silent unfiltered search). The calls (token + one per name) are charged to
  the keyset budget. No id is hardcoded.
- **Filter** is `buyingOptions:{FIXED_PRICE},conditionIds:{1000|1500|2000|
  2010|2020|2030|2500|3000}`: everything the extractor maps except 7000 (parts).
- **One budget per keyset (client id)**, shared by hdd and compute sources
  alike (`ebay.Budget`, `ebayBudgets`). `nagus_ebay_api_calls_*` per source
  therefore reports the same keyset numbers for each source on it. Sandbox
  and production keys are different client ids, so never share.
- **Fixture sources** skip resolution and the budget (no network).

## 7. Open questions

1. **eBay and the reference: DECIDED 2026-12-18 (nagus-onw), "Non-eBay
   model, compare eBay".** The question was whether nagus may compute a median
   from eBay listings. The eBay API License Agreement (read 2026-12-15 at
   `https://edp.ebay.com/join/api-license-agreement`, by a fetch agent;
   unconfirmed date; not legal advice) bars, in s.9.5, using eBay Content
   "either alone or in combination with third-party information, to suggest
   or model prices for items listed on eBay Site", and, in s.8.1.4.1, deriving
   an "Average selling price ... for any eBay category" without eBay's
   "express prior written permission". The owner chose: reference prices are
   built only from non-eBay data; eBay listings are scored against it but
   never feed it; no permission request to eBay. Section 3 implements this.
   Residual, for the owner's awareness only: scoring an eBay listing still
   computes an expected price for an eBay item, which the owner has judged
   acceptable.

   **The live hdd category needs the same fix**, as a separate MR under
   nagus-onw: `internal/valuation/hdd.StoreSource` medians over items that
   include eBay listings today. Nothing in hdd changes in this design.
2. **Condition factors and RAM/storage credits** (section 3) are made-up
   starting values. *Recommendation:* ship them as config and revise after a
   month of scored listings; nothing to decide now.
3. **Should the compared price include shipping?** It matters for servers,
   where freight can be a third of the price. *Recommendation:* item price only
   in v1; add eBay's stated shipping cost as its own slice if server verdicts
   look wrong.
4. **Do Raspberry Pi restocks need a ping?** Offer-only gives none.
   *Recommendation:* decide after two weeks of collected events; if yes, it is
   a small gated category for stock events, not part of `compute` scoring.
5. **Should ranking compare across models?** As designed, a listing is great
   relative to others of its own model key, so an 8th-gen Tiny at a good price
   can outrank a fairly priced M4 Mac mini, and `chip_gen`, `nvme_slots` and
   `drive_bays` do not move the score. *Recommendation:* ship within-model
   ranking first. A cross-model "value per dollar" needs a performance number
   per chip, and no licensed benchmark source was found (PassMark unverified);
   a hand-made weight per generation would be our opinion presented as data.
