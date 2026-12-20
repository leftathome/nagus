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
   (on a tag the pipelines stamp the chart from the tag anyway; keep the
   committed values in sync so the source says what was released).
   **`X.Y.Z` must be greater than the chart `version` already on `main`**: MRs
   between releases bump the chart (new values, templates), and the tag
   pipeline publishes chart `X.Y.Z`, so a lower release number would publish a
   chart below one already deployed and later collide with an existing chart
   version. (0.17.0 re-synced the two after 0.5.1 / chart 0.16.0 drifted.)
   Charts are published ONLY by tag pipelines (GitLab `chart` job and the
   GitHub `ci.yml` helm job, nagus-9q5). Before that, every `main` pipeline
   re-pushed chart `X.Y.Z` -- the last release's number -- over the released
   chart, and prod, which pins `X.Y.Z`, deployed the new digest (0.17.3:
   tag pipeline 5200 pushed `sha256:ab912cc7`, main pipeline 5206 replaced it
   with `sha256:b6696ec`). A chart change merged to `main` now reaches the
   registry only with the next release.
4. Commit (`chore(release): vX.Y.Z`) on a release branch and open an MR. It
   gets an independent review that fact-checks the release notes against the
   merged code; the operator merges it.
5. Wait until the merge commit's **main** pipeline has FINISHED green, then
   tag it. Do not tag while that pipeline is running or pending: the main and
   tag pipelines of one commit both write the per-arch image legs
   `:<short-sha>-amd64` / `:<short-sha>-arm64` (homelab/ci-templates), and the
   tag pipeline's manifest job indexes `:X.Y.Z` from those legs. A main
   pipeline still building them overwrites the tag's legs, so the published
   `:X.Y.Z` image reports the short sha instead of `vX.Y.Z` (v0.17.2 shipped
   reporting `781e1a71`, nagus-y37). Code and digests are still the tested
   ones; only the stamped version is wrong, and a published tag image is not
   rebuilt to fix the string.

   ```
   git fetch origin
   M=$(git rev-parse origin/main); git log -1 --format='%H %s' $M   # must be the release MR's merge commit
   TOK=$(glab config get token --host gitlab.orac.local)
   curl -sk -H "PRIVATE-TOKEN: $TOK" \
     "https://gitlab.orac.local/api/v4/projects/67/pipelines?ref=main&sha=$M" \
     | python3 -c 'import json,sys;[print(p["id"],p["status"]) for p in json.load(sys.stdin)]'
   # proceed only when this prints the pipeline with status "success"
   git tag vX.Y.Z $M
   git push origin vX.Y.Z
   ```

   Use the `v` prefix -- the GitHub image/release workflows trigger on `v*`.

   Merging the release MR and pushing the tag each START a pipeline, and the
   homelab CI runs one pipeline at a time cluster-wide (the amd64 node is
   shared and IO-bound). Treat the merge and the tag push like any other
   pipeline start: take the CI slot before each, and do not push the tag until
   the main pipeline has released it. The tag pipeline then runs alone.

   The robust fix -- tag pipelines writing their own leg tags (`:X.Y.Z-amd64`)
   and indexing those -- belongs in homelab/ci-templates (nagus-y37). Until
   it lands, this ordering is what keeps the tag image stamped correctly.

## What the tag builds

**GitLab (primary, `gitlab.orac.local`)** -- `.gitlab-ci.yml`, on `$CI_COMMIT_TAG`:

| stage | artifact |
|---|---|
| `test` | `lint` and vet + `-race` tests (Postgres service) in parallel |
| `vulncheck` | govulncheck |
| `build` | kaniko amd64 + arm64 legs and a multi-arch index -> `registry.orac.local/agentic/nagus/nagus:X.Y.Z` (no `v`) |
| `chart` | `charts/nagus` -> `oci://registry.orac.local/agentic/nagus/charts/nagus:X.Y.Z`, version stamped from the tag. Tag pipelines only: `main` pipelines publish no chart |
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

## Bumping the Go patch

The Go patch (currently 1.26.12) is pinned in four places that must move
together; `scripts/check-go-pin.sh` (run by the GitLab `lint` job) fails the
pipeline if they disagree:

- `.gitlab-ci.yml`: `GO_IMAGE` (amd64 digest) and the `lint` job's `GOTOOLCHAIN`.
- `Dockerfile`: the `build-amd64` and `build-arm64` digests (the amd64 one must
  equal `GO_IMAGE`; the arm64 digest cannot be checked offline).
- `.github/workflows/ci.yml` and `release.yml`: every `actions/setup-go`
  `go-version` (the public mirror builds its release binaries from these).

`go.mod` carries no `toolchain` line, so it is not a pin.
