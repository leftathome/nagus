# Security policy

## Reporting

Report suspected vulnerabilities privately to the maintainer rather than opening a
public issue. Include reproduction steps and affected version/commit.

## Threat model notes

nagus ingests untrusted, potentially adversarial third-party listing content.
Core invariants:

- All external listing content crosses the glovebox sanitization boundary before
  any processing.
- The extract/tokenize stage emits a constrained typed schema; free text is
  carried as data and quoted, never as agent instructions (prompt-injection
  containment).
- What reaches an agent is checked again at exposure (nagus-7i2), on every
  row-returning surface (`search_items`, `get_item`, `new_deals`,
  `list_watches`, `/search`, `/item`, `/watches`):
  - **Links** are vetted structurally, not by the gate: a listing's link is
    kept only when it is plain `https` on a host its source is known to serve
    (the store's own host from `baseUrl`, the platform's hosts for eBay,
    Vinoshipper, TTB and Zillow, a promo profile's product hosts; a deal
    submission may link any public DNS host). No userinfo, no port but 443,
    no IP literal, printable ASCII only, at most 2048 characters. A failing
    link is dropped at ingest (the listing is kept, without a link) and again
    at serve time for items stored before the check, and counted in
    `nagus_url_dropped_total`. The check bounds where a link points, not what
    a seller-chosen path says (nagus-324).
  - **Text of a source that never crosses the gate** -- an offer-only source,
    or a source no longer configured -- is withheld: the row's title is
    empty, details keep only constrained values (numbers, dates, flags, fixed
    vocabularies), get_item also drops canonical_id and tokens, and the row
    carries `text_withheld: "ungated_source"`. Offer rows' own free text
    (title, body, seller, link) is never served by any tool. Residuals:
    items stored before the gate went live (nagus-xmp).
  - **No glovebox configured** (the in-process Passthrough, which scans
    nothing): every row's text is withheld the same way, with
    `text_withheld: "no_glovebox_gate"` (owner decision nagus-rgf). Only
    `NAGUS_DEV_SERVE_UNGATED_TEXT=1` serves it, for local development, with
    a startup WARNING; never set it on a nagus an agent can reach.
- The `search_items` interface is read-only. nagus performs no purchases, bids, or
  seller contact; such actions are out of scope and human-gated elsewhere.
- Third-party API credentials are provided at runtime from Vault and never
  committed to the repository.

## eBay user data: no-PII posture (Marketplace Account Deletion opt-out)

nagus stores **no eBay user personal data**, which is why it qualifies for the
opt-out from eBay's Marketplace Account Deletion/Closure notification rather than
implementing the deletion endpoint. The guarantees behind that attestation:

- **No seller identifier is stored.** Nothing keyed to a seller (username, id, or
  any hash/HMAC of one) is ever persisted or logged. A hash of an enumerable
  username is pseudonymous, not anonymous, and a per-seller keyed record would
  itself be the profile the policy protects -- so we don't create one. The
  username is decoded only as a **transient argument** to the optional per-seller
  profile lookup (account-age / recent-sales tiers), held at most in an ephemeral
  per-fetch cache that is discarded when the fetch returns, and never written to
  an aspect, item, or log.
- **Snapshot-only.** The profile lookup takes a fresh point-in-time reading each
  fetch; nagus never accumulates per-seller history across runs (that would
  rebuild a keyed profile). The feature is OFF by default.
- **Only coarse, non-identifying buckets are stored, on the item.** Seller-quality
  signals are derived from eBay's PUBLIC data into tiers written to the *listing's*
  `item.Attributes` (`seller_feedback_tier`, `seller_volume_tier`, `ships_from_us`),
  never keyed to the seller. Raw values (exact feedback %, exact counts) are never
  persisted -- a fine-grained tuple would be a quasi-identifier.
- **Snapshot-only.** Every seller signal is derived from a single point-in-time API
  read. nagus never accumulates per-seller observations across runs; doing so would
  rebuild a keyed profile and void the opt-out.
- When a seller deletes their eBay account, eBay removes the listing (the stored
  `SourceURL` 404s) and the coarse tiers point at no live identity -- there is
  nothing about a specific user to erase, by construction.

- **`held_listings` outlives the 6-hour purge** (operator decision, 2026-11-30):
  item number, product id, starting price, condition and dates, with no seller,
  text or link column, to check a listing once when it ends. It also keeps up
  to 8 codes and a capacity, so the listing can be matched later. Every code
  is a token of letters, digits and `. _ / -` holding a letter and a digit, or
  a valid GTIN: a declared part number (whole), a declared GTIN, or a token of
  the hint text or the title. Never free text, never a link or address.
  `match_vetted = false` unless glovebox passed the text they came from;
  unvetted codes are vetted before any agent or quark reads them. An item number is an
  indirect handle to a listing, and so to its seller while eBay resolves it, so
  rows are forgotten 24 hours after the stated end or after at most 90 days
  without being seen.

Enforcement: `internal/extract/hdd` (bucketing) and `internal/connector/ebay`
(no-username decode) carry tests, including `TestExtract_NeverStoresSellerIdentity`
and `TestFetch_SellerAspects_NoUsername`, that fail if a username or raw seller
value could reach a persisted field.
