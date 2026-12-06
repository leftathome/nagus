# nagus -- `.agent/` index

nagus is the acquisition/watch subsystem: sources -> glovebox gate -> extract
-> store -> filter -> enrich -> score -> read-only surface (`/mcp`, `/search`,
`/item`, `/watches`). Go 1.26, one `nagus serve` binary, Helm chart in
`charts/nagus`, deployed by Flux on orac.

This directory holds **architecture notes and SOPs only**. It does not track
work: issues, plans and progress live in **beads** (`bd ready`, `bd show <id>`,
`bd update <id> --claim`, `bd close <id>`), per the repo `CLAUDE.md`. Do not add
`TASK-XX.md` files to `tasks/` (see `tasks/README.md`).

## Read first

1. [`../CLAUDE.md`](../CLAUDE.md) -- hard rules (surface, don't act; listing
   content is untrusted; no secrets in git; Craigslist is prohibited; storage
   is an adapter) and the verification habits ("the failure looked like
   success").
2. [`system/architecture.md`](system/architecture.md) -- what exists and which
   parts are load-bearing: the item store and the offer store, retention by
   source, the glovebox gate, the source types, scoring, deployment, known traps.
3. [`../docs/design/2026-07-01-nagus-design.md`](../docs/design/2026-07-01-nagus-design.md)
   -- the original design and decision log. It is a dated record: read its
   amendments; `system/architecture.md` describes the current state.

## Architecture notes (`system/`)

| file | read it when |
|---|---|
| [`system/architecture.md`](system/architecture.md) | before any change; before touching retention, expiry, the offer layer, a connector, or the deploy |

## SOPs (`sops/`)

| file | procedure |
|---|---|
| [`sops/development/add-a-source.md`](sops/development/add-a-source.md) | check a source is legitimate, configure a Shopify store, declare identity hints, verify coverage |
| [`sops/deployment/deploy-nagus.md`](sops/deployment/deploy-nagus.md) | land a change through an MR, release it, pin it in gitops, verify the pod really changed, query prod |

## Elsewhere in the repo

- [`../README.md`](../README.md) -- what nagus is; the agent surface (MCP tools).
- [`../docs/DEPLOY.md`](../docs/DEPLOY.md) -- chart install, gitops, storage
  backends, secrets, eBay budget and content freshness, held listings.
- [`../docs/RELEASE.md`](../docs/RELEASE.md) -- cutting a tagged release.
- [`../CHANGELOG.md`](../CHANGELOG.md) -- changes, `Unreleased` first.
- [`../SECURITY.md`](../SECURITY.md) -- the threat model and what is never stored.
- `../docs/design/` -- dated design records, one per feature.

## Other contents

- `grafana/` -- Navigator's optional local OpenTelemetry dashboard for Claude
  Code sessions (docker compose). Not part of nagus.
- `.nav-config.json` -- Navigator settings: `project_management: beads`,
  `task_prefix: nagus`.
