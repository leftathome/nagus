# SOP: deploy a nagus change

Procedure as of 2026-12-06 (prod on v0.17.2). Prod deploys are the OWNER's
decision: an agent may prepare every step up to the gitops edit, not make it.

## 1. Land the code through an MR

```bash
gofmt -l .            # must be empty
go vet ./... && go test ./... -count=1 -race
scripts/lint.sh       # golangci-lint v2, the same command as the CI lint job
helm lint charts/nagus
git push origin <branch>   # then open an MR on gitlab.orac.local agentic/nagus
```

The MR pipeline runs `lint`, `test` (with a Postgres service) and `vulncheck`.
The image and chart are NOT built for an MR. The image is built on `main` and on
tags; the chart is published ONLY on tags (nagus-9q5: a `main` chart push
overwrote the released version prod pins).
GitLab push-mirrors protected branches (`main`) and tags to GitHub, so there
is no need to push to the `github` remote by hand.

## 2. Release it

Prod runs release versions, not main builds. Cut a release per
[`docs/RELEASE.md`](../../../docs/RELEASE.md): release MR, merge, tag
`vX.Y.Z`. The tag pipeline publishes image `X.Y.Z` (no `v`) and chart
`X.Y.Z` to the GitLab registry.

The amd64 kaniko leg **OOMs intermittently** (`exit code 137`) under node
memory pressure. The build jobs retry up to twice on their own
(`.build_retry`); if they still fail, retry the job by hand -- it has
succeeded on retry every time so far.

Verify the artifacts exist before touching gitops:

```bash
helm pull oci://registry.orac.local/agentic/nagus/charts/nagus --version X.Y.Z
# GitLab API, project 67: registry/repositories/84 = image, 86 = chart
```

## 3. Update gitops

`steve/gitops` -> `clusters/orac/apps/nagus/helmrelease-nagus.yaml`: set
`spec.chart.spec.version` AND `spec.values.image.tag` to `X.Y.Z`. The release
pins the image tag explicitly, so bumping only the chart version leaves the old
image running.

**Other people work in this repo.** Use `git -c rebase.autostash=true pull
--rebase` so their uncommitted work survives; do not blanket-stash.

## 4. Reconcile and VERIFY IT ACTUALLY APPLIED

```bash
flux reconcile source git flux-system
flux reconcile kustomization apps
flux reconcile helmrelease nagus -n nagus
kubectl rollout status deployment/nagus -n nagus
```

`rollout status` reporting success is **not** proof your change applied -- it
describes whatever rollout is current. Confirm the running image, and that the
pod is newer than the config:

```bash
kubectl get pods -n nagus -o jsonpath='{.items[0].spec.containers[0].image}'
kubectl get pods -n nagus -o jsonpath='{.items[0].metadata.creationTimestamp}'
kubectl get cm nagus-config -n nagus -o jsonpath='{.metadata.managedFields[0].time}'
```

Since chart 0.5.1 a config-only change rolls the pod automatically (checksum
annotations). If the pod is OLDER than the ConfigMap, the change did not take --
`kubectl rollout restart deployment/nagus -n nagus`.

## 5. Confirm behaviour, not just health

```bash
kubectl logs -n nagus deploy/nagus | grep -e 'serve:' -e 'TRUNCATED'
```

Each source should report `fetched=N stored=N ... offers=N`. An offer-only source
shows `stored=0` by design. A `TRUNCATED` line means a page cap is cutting a
catalogue short.

## Querying prod

The service is ClusterIP on **port 8080** (not 80). Prod runs the postgres
backend; query over HTTP:

```bash
kubectl run q -n nagus --rm -i --restart=Never --image=docker.io/curlimages/curl:latest \
  -- curl -s 'http://nagus.nagus.svc.cluster.local:8080/search?category=hdd&limit=20'
```

For SQL, sync the Vault password into a throwaway ExternalSecret
(`eso/nagus/infrastructure` -> `postgres_password`), run a `postgres:17-alpine`
pod, and delete both afterwards. The local `vault` CLI token is expired; ESO's
own auth works.
