# OCILens — container registry explorer

A lightweight, self-hosted, multi-registry **file-explorer UI for container registries**, with first-class
**Azure Container Registry (ACR)** support and a provider interface for other OCI registries.

* **One static Go binary**, UI embedded (`go:embed`), no Node toolchain, ~distroless image.
* **Server-side registry calls (BFF)** — no browser CORS issues, registry credentials never reach the browser.
* **ACR-native**: uses `/acr/v1` for tag created/updated times, lock state (`deleteEnabled`/`writeEnabled`),
  per-tag size and platform, and **untagged manifests**; plain OCI V2 for everything else.
* **Entra ID auth done properly**: workload identity, managed identity, service principal, `az login`
  (via `azidentity`), exchanged for ACR tokens server-side and cached per scope. Scope-map tokens also work.
* **Cleanup that is hard in the portal**: multi-select + bulk delete, *Smart select* (older than N days,
  keep newest N, name regex, untagged only), cross-registry repository search.

## Run

```bash
go build -o ocilens ./cmd/ocilens
OCILENS_ADMIN_PASSWORD=change-me ./ocilens --config config.example.yaml   # http://localhost:8080
docker build -t ocilens . ; go test -race ./...
```
See `config.example.yaml` (every option commented), `deploy/docker-compose.yml`, `deploy/kubernetes/`.

### Released image and Helm chart (GitHub Container Registry)

Pushing a tag `vX.Y.Z` runs `.github/workflows/release.yml`: tests, then a multi-arch image (`linux/amd64`,
`linux/arm64`) and the Helm chart, both on GHCR. New packages start **private**; make them public in each package's
settings for anonymous pulls.

```bash
docker run -p 8080:8080 -v $PWD/config.yaml:/etc/ocilens/config.yaml:ro ghcr.io/syamchandnair/ocilens:X.Y.Z

helm install ocilens oci://ghcr.io/syamchandnair/charts/ocilens --version X.Y.Z \
  -n platform-tools --create-namespace -f my-values.yaml
```
The chart (`deploy/helm/ocilens`) renders `config:` from values into a ConfigMap (or use `existingConfigMap`),
takes secrets through `envFrom` for `${VAR}` references, and has `azureWorkloadIdentity.enabled/clientId` for ACR
with Workload Identity. `ci.yml` runs vet, race tests and `helm lint` on every push and pull request.

## Registry types

| type | listing | tag times | untagged manifests | delete | locks |
|---|---|---|---|---|---|
| `acr` | ACR API | yes | yes | tag or manifest | yes |
| `ghcr` with owner + token | GitHub Packages API | yes | yes | manifest (package version) | — |
| `ghcr` without token | `repositories:` list | — | — | — | — |
| `oci` | `/v2/_catalog` or `repositories:` | — | — | by digest | — |

**GHCR:** the registry has no `/v2/_catalog`, so OCILens lists the owner's container packages through the GitHub
REST API, and reads each package's versions (one version = one manifest, with its tags and times). That API needs a
*classic* PAT with `read:packages` (`delete:packages` to delete). GHCR cannot remove a single tag, only a whole
version, so deletes always remove the manifest with all its tags. Folder tiles and the dashboard show repository
counts only for GHCR (no cheap per-repository tag count). Helm charts, signatures and SBOMs stored as OCI artifacts
are labelled in the inspect panel.

> **Multi-arch images:** the platform manifests of an image index show up as *untagged* manifests (on ACR and GHCR).
> Deleting them would break the index, so OCILens skips any manifest (tagged or not) referenced by an index in the
> same repository (the delete preview lists them as skipped). On a very large repository the first index scan runs in
> the background; until it completes, manifest deletes there are skipped with "retry shortly".

## Overview dashboard

The landing page (`#/`, also the **OCILens** logo and the *All registries* entry in the switcher) consolidates every
registry: totals for registries / repositories / tags / manifests / stale repositories, one card per registry with its own
numbers and activity-age bar, a combined *repository activity by age* chart, and tables of the largest, most recently
updated and stale (cleanup-candidate) repositories across all registries. Clicking a repository opens it.

The page is a sequence of full-bleed tiles (dark hero with count-up totals, registry cards, dark **fleet map**, activity
tables). The fleet map is a treemap of the 400 largest repositories: area follows tag count (compressed scale), colour follows
the age of the last update; hover for details, click to open. `Ctrl/Cmd+K` (or `/`) opens a command palette that searches
repositories across every registry; `Esc` closes layers. Animations are skipped under `prefers-reduced-motion`.
Folder pages show a tag count on each repository tile (ACR only), loaded in the background via `GET /api/v1/registries/{reg}/tag-counts?repo=…` (max 50 per call, cached for `cacheTTL`).
The stats JSON carries a compact `map` (`[{r, t, a}]`, at most 300 per registry) and `mapOthers` for each ACR registry.

* **How it stays cheap:** ACR returns tag and manifest counts plus timestamps for a repository in one call
  (`GET /acr/v1/{repo}`), so nothing is listed per tag. Registries are read in the background by a bounded pool
  (`server.statsConcurrency`, default 8) with live progress on the card; the UI polls only while a collection runs.
* **Freshness:** `server.stats: auto` (default) collects on first view and again after `server.statsTTL` (15m) or after a
  delete/lock through OCILens. `manual` collects only when you press *Collect statistics* / *Refresh* (use it for registries
  with very many repositories, where a full pass costs thousands of API calls).
* **Limits:** generic OCI registries expose repository names only, so their cards show repository counts. Storage size is not
  shown: the registry data plane does not report it (it lives in the Azure management plane). A registry whose credentials fail
  shows the error on its card instead of zeros; repositories that cannot be read are counted as *unreadable*.

## Safety model (all enforced **server-side**, not just in the UI)

| Control | Behaviour |
|---|---|
| `allowDelete: false` (the default) | delete and lock endpoints return `403`; the UI shows `READ-ONLY` |
| `requireConfirm: true` | bulk/single delete rejected (`400`) unless `confirm` equals the repository name |
| Locked tags/manifests | skipped (never attempted) and reported as `skipped` |
| Dry run | the delete dialog first calls `bulk-delete` with `dryRun`; it lists **collateral tags** — tags you did not select that share a manifest being deleted |
| Input validation | repo / tag / digest are validated before being placed in upstream URLs |
| CSRF | mutating calls need `Content-Type: application/json` and a same-origin `Origin` |
| Audit | one JSON line per mutation on stdout: `actor, remote_ip, registry_id, repository, target, outcome` |

Untag (`DELETE /acr/v1/{repo}/_tags/{tag}`) and delete-manifest (`DELETE /v2/{repo}/manifests/{digest}`) are
separate choices in the UI. Generic OCI registries only delete by digest; OCILens refuses to do that for a
single tag if another tag points at the same manifest.

## Inbound authentication (`auth.mode`)

* `none` — dev only. A warning is logged if deletes are enabled.
* `basic` — one shared username/password (constant-time compare). Terminate TLS in front of it.
* `proxy` — trust an identity header from oauth2-proxy / Ingress auth (Entra ID, Okta, Keycloak…). **Only use when the
  pod is not reachable except through that proxy.** This replaces in-process OIDC on purpose: smaller attack surface,
  and your proxy already handles SSO, groups and session lifetime.

## Azure permissions

The identity needs, per registry: catalog list, repository read, and (only where `allowDelete: true`) delete and
metadata-write. In registries using *RBAC Registry + ABAC Repository Permissions* use the built-in
**Container Registry Repository Reader / Writer / Contributor** and **Catalog Lister** roles; in classic mode
`AcrPull` + `AcrDelete` (or Contributor). Verify role names against current Azure docs for your registry's permission mode.
For AKS Workload Identity: federate the managed identity with the `ocilens-sa` ServiceAccount, annotate it with the
client id, and set label `azure.workload.identity/use: "true"` **on the pod template**.

## HTTP API (`${basePath}/api/v1`)

`GET config/ui` · `GET search?q=` · `GET stats` · `POST stats/refresh` `{registry?}` · `GET registries/{id}/tree[?q=&refresh=1]` ·
`GET …/repositories/{repo}/tags[?limit=&cursor=]` · `GET …/repositories/{repo}/manifests[?limit=&cursor=]` (ACR) ·
(listings are **paged**: follow `nextCursor` until it is absent) · `GET …/repositories/{repo}/inspect?ref={tag|digest}` (or `…/inspect/{tag|digest}`) ·
`DELETE …/repositories/{repo}/tags/{tag}[?mode=untag|manifest&confirm=]` ·
`POST …/repositories/{repo}/bulk-delete` `{items:[{tag|digest,mode}],dryRun,confirm}` (worker pool of 5) ·
`POST …/repositories/{repo}/lock` `{items,locked}` · `GET /healthz` · `GET /readyz`.

`readyz` is 503 only if *every* registry is unreachable, so one flaky registry doesn't pull the pod out of rotation.
Subpath hosting: set `server.basePath` or let the Ingress send `X-Forwarded-Prefix`; `<base href>` is injected.

## Extending: add a registry type

Implement `registry.Provider` (`internal/registry/provider.go`), advertise what you support in `Capabilities`
(the UI adapts), and register it in `registry.New`. `OCI` is the reference implementation; `ACR` and `GHCR` embed it.

## Known limits

* **Huge repositories.** Tag and manifest listings are paged: each request is bounded by item count (default 200–500)
  and by a time budget (`registry.PageBudget`, 8s), then returns a cursor. The UI streams pages in (newest first,
  with Stop/Resume), renders rows in chunks of 300, and sends bulk deletes/locks in batches of 200 with progress, so no
  single request approaches a proxy/ingress timeout. Delete pre-checks use single-tag/manifest lookups instead of
  listing the repository. Sort, filter and Smart select act on the tags loaded so far (Smart select waits for loading to
  finish). Size/platform columns auto-load only for repositories up to 2,000 tags (one extra API pass otherwise
  offered as a button). The repository *catalog* (folder tree) is still loaded in full and cached; tens of thousands of
  repositories are fine, millions are not.
* Generic OCI tag listing does one `HEAD` per tag (no timestamps/sizes — those need the ACR API).
* The generic OCI provider is covered by shared client tests only; validate against your registry (Harbor, `registry:2`) before relying on it.
* GHCR: the read path was checked against public images on ghcr.io (tags, multi-arch index, Helm chart artifact) with
  anonymous tokens; the GitHub Packages API part (listing, versions, deletes) is tested against a fake only.
* ACR calls were tested against a faithful fake (bearer challenge, Entra exchange, Link pagination, 429 retry,
  locks), **not** a live registry — try it read-only against a non-production ACR first.
