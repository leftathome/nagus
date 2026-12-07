# Releasing nagus

nagus follows [Semantic Versioning](https://semver.org). A release is a git tag
`vX.Y.Z`; pushing it triggers the build + publish pipelines. The chart's
`version` and `appVersion` track the release.

## Cutting a release

1. Ensure `main` is green: its latest pipeline (lint, test with `-race` and the
   Postgres service, govulncheck) passed.
2. Update `CHANGELOG.md` -- move the pending notes under a new `## [X.Y.Z]`
   heading with the date.
3. Bump `charts/nagus/Chart.yaml` `version` **and** `appVersion` to `X.Y.Z`
   (on a tag the pipelines stamp the chart from the tag anyway, but keep the
   committed values in sync so a plain `main` build publishes the right number).
   **`X.Y.Z` must be greater than the chart `version` already on `main`**: MRs
   between releases bump the chart (new values, templates), and the tag
   pipeline publishes chart `X.Y.Z`, so a lower release number would publish a
   chart below one already deployed and later collide with an existing chart
   version. (0.17.0 re-synced the two after 0.5.1 / chart 0.16.0 drifted.)
   Corollary: after a release, `main` pushes republish chart `X.Y.Z`, so the
   next MR that changes the chart must also bump its `version`.
4. Commit (`chore(release): vX.Y.Z`) on a release branch and open an MR. It
   gets an independent review that fact-checks the release notes against the
   merged code; the operator merges it.
5. Tag the merge commit and push the tag:

   ```
   git tag vX.Y.Z
   git push origin vX.Y.Z
   ```

   Use the `v` prefix -- the GitHub image/release workflows trigger on `v*`.

## What the tag builds

**GitLab (primary, `gitlab.orac.local`)** -- `.gitlab-ci.yml`, on `$CI_COMMIT_TAG`:

| stage | artifact |
|---|---|
| `test` | `lint` and vet + `-race` tests (Postgres service) in parallel |
| `vulncheck` | govulncheck |
| `build` | kaniko amd64 + arm64 legs and a multi-arch index -> `registry.orac.local/agentic/nagus/nagus:X.Y.Z` (no `v`) |
| `chart` | `charts/nagus` -> `oci://registry.orac.local/agentic/nagus/charts/nagus:X.Y.Z`, version stamped from the tag |
| `release` | a GitLab Release for the tag (`allow_failure` while the runner image does not trust the orac CA) |

These are the artifacts prod deploys: the orac HelmRelease takes the chart
from the `nagus` HelmRepository (`oci://registry.orac.local/agentic/nagus/charts`)
and pins `image.repository` to the GitLab registry.

Homelab specifics (kaniko CA workaround, registry Service, pod sizing) live in
the private `homelab/ci-templates` include; this file carries none.

**GitHub (downstream public mirror)** -- GitLab push-mirrors the tag, and the
GitHub workflows publish the public copies (not used by the orac deployment):

| workflow | artifact |
|---|---|
| `docker.yml` | `ghcr.io/leftathome/nagus:X.Y.Z` + `:latest` (amd64/arm64) |
| `ci.yml` (helm job) | chart -> `oci://ghcr.io/leftathome/charts/nagus:X.Y.Z` |
| `release.yml` | cross-platform binaries + checksums on a GitHub Release |

## After tagging

- Watch the GitLab pipeline for the tag (build -> chart -> release).
- Confirm the image and chart exist in the registry prod pulls from:

  ```
  helm pull oci://registry.orac.local/agentic/nagus/charts/nagus --version X.Y.Z
  ```

  (GitLab API, project 67: `registry/repositories/84` is the image, `86` the
  chart.)
- Roll the deployment by bumping BOTH the HelmRelease `chart.spec.version` and
  `values.image.tag` to `X.Y.Z` in the gitops repo (see [DEPLOY.md](DEPLOY.md)
  and `.agent/sops/deployment/deploy-nagus.md`). Prod deploys are the owner's
  decision.

## Version stamping

The binary reports its version via `nagus version`; it is injected at build time
(`-ldflags "-X main.version=..."`, from the `VERSION` build-arg). Both CI
systems pass it: GitHub Actions and GitLab (the `build-amd64`/`build-arm64`
legs, via ci-templates v0.2.2 `EXTRA_BUILD_ARGS`) stamp a tag build with the
tag (`v0.17.2`) and GitLab stamps a main build with the short commit sha. Only
a local `docker build` without `--build-arg VERSION=...` reports `dev`.
Check a deployed image with `nagus version` or the MCP `initialize`
`serverInfo.version`.
