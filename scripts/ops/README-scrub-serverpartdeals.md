# scrub-serverpartdeals-7d.sql

One-off ops script, run 2026-12-24 on the nagus primary (owner-approved, with
an off-cluster backup of the affected rows taken first). It deletes
shopify:serverpartdeals and shopify:serverpartdeals-servers data older than 7
days from offers, offer_price_history and items, in one transaction, child
first, and aborts unless the counts equal a fresh read-only count.

Kept as a reference and a seed for the policy scrub command (nagus-0nf1). It is
NOT a schedule: any run deletes data and needs explicit owner approval. The
owner has since ruled serverpartdeals strictly transient (nagus-03bk), which
supersedes the 7-day window; adjust the cutoff before reuse.

Usage and tests are described in the header of the SQL file. Tested on a
throwaway Postgres container with synthetic data (dry run leaves tables
unchanged; wrong expected count aborts; bad finish refused; unrelated source
untouched).
