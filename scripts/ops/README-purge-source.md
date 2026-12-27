# purge-source.sql

Deletes every offers, offer_price_history and items row of ONE source (psql
variable `source`), in one transaction, child first. No time cutoff. Required
psql variables: `source`, `exp_offers`, `exp_history`, `exp_items`, `finish`
(ROLLBACK or COMMIT). It aborts, deleting nothing, unless the counts equal the
expected ones from a fresh read-only count. See the header for the command.

Order for a source removal: take the source out of the nagus config and confirm
the pod rolled, back up the rows off-cluster, dry run (`finish=ROLLBACK`), then
re-count and run with `finish=COMMIT`. It is destructive: any COMMIT run needs
explicit owner approval. Pattern from scrub-serverpartdeals-7d.sql.

Tests: `scripts/ops/purge-source_test.sh` (throwaway Postgres container,
synthetic data): dry run leaves tables unchanged, wrong count aborts, missing
or bad finish refused, COMMIT removes only the named source.
