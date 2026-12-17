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

## Installation

| Method | Best for |
|---|---|
| [Docker](#docker) | Trying it out, a single host |
| [Docker Compose](#docker-compose) | A single host with hardened defaults |
| [Helm](#helm-kubernetes) | Kubernetes (recommended) |
| [Plain Kubernetes manifests](#plain-kubernetes-manifests) | Kubernetes without Helm |
| [From source](#from-source) | Development, other platforms |

Released versions are listed under the repository's tags (`vX.Y.Z`). Images are tagged `X.Y.Z` (no `v`), `X.Y` and
`latest` (stable releases only); pin a full version in production. Images are multi-arch (`linux/amd64`,
`linux/arm64`) and run as the non-root user `65532` on distroless.

### Configuration (all methods)

1. Copy `config.example.yaml` to `config.yaml`. Every option is commented there; keep only the registries you need.
2. Put secrets in environment variables and reference them as `${VAR}` in the config. **A referenced variable that
   is not set fails startup**, so remove examples you do not use.
3. The config is read from `/etc/ocilens/config.yaml` by default; override with `--config` or `OCILENS_CONFIG`, and
   the port with `--port`.

A minimal config to start with:

```yaml
server: {port: 8080}
auth:
  mode: basic
  basic: {username: admin, password: "${OCILENS_ADMIN_PASSWORD}"}
registries:
  - id: prod
    name: Production ACR
    type: acr
    url: myregistry.azurecr.io
    authType: default_azure_credential
    allowDelete: false
```

Registry credentials by method: see [Registry types](#registry-types) and [Azure permissions](#azure-permissions).
For ACR, `default_azure_credential` picks up, in order: service principal environment variables
(`AZURE_TENANT_ID`, `AZURE_CLIENT_ID`, `AZURE_CLIENT_SECRET`), Workload Identity on AKS, a managed identity on Azure
hosts, and `az login` when run from source on a workstation.

### Docker

```bash
docker run -d --name ocilens -p 8080:8080 \
  -v "$PWD/config.yaml:/etc/ocilens/config.yaml:ro" \
  -e OCILENS_ADMIN_PASSWORD=change-me \
  -e AZURE_TENANT_ID -e AZURE_CLIENT_ID -e AZURE_CLIENT_SECRET \
  --read-only --cap-drop ALL --security-opt no-new-privileges \
  ghcr.io/syamchandnair/ocilens:X.Y.Z
```

Open http://localhost:8080. Outside Azure, a container has no `az login` session, so ACR needs a service principal
(the `AZURE_*` variables above) or a registry token (`authType: basic`). To build the image yourself instead:
`docker build --build-arg VERSION=dev -t ocilens .`

### Docker Compose

`deploy/docker-compose.yml` runs the released image with a read-only root filesystem, no capabilities and
`no-new-privileges`, and mounts `config.yaml` from the repository root:

```bash
cp config.example.yaml config.yaml      # then edit it
export OCILENS_ADMIN_PASSWORD=change-me # required by the compose file
docker compose -f deploy/docker-compose.yml up -d
```

Edit the `image:` tag in the compose file to pin a version, and add any other `${VAR}` your config references under
`environment:` (or in a `.env` file next to the compose file).

### Helm (Kubernetes)

The chart is published as an OCI artifact; its version equals the app version.

```bash
kubectl create namespace platform-tools
kubectl -n platform-tools create secret generic ocilens-secrets \
  --from-literal=OCILENS_ADMIN_PASSWORD=change-me

helm install ocilens oci://ghcr.io/syamchandnair/charts/ocilens --version X.Y.Z \
  -n platform-tools -f my-values.yaml
```

A `my-values.yaml` for ACR with Workload Identity behind an Ingress:

```yaml
config:
  auth:
    mode: basic
    basic: {username: admin, password: "${OCILENS_ADMIN_PASSWORD}"}
  registries:
    - {id: prod, name: Production ACR, type: acr, url: myregistry.azurecr.io, authType: workload_identity}
envFrom:
  - secretRef: {name: ocilens-secrets}
azureWorkloadIdentity:
  enabled: true
  clientId: <managed-identity-client-id>
ingress:
  enabled: true
  className: nginx
  hosts: [{host: ocilens.example.com, paths: [{path: /, pathType: Prefix}]}]
  tls: [{hosts: [ocilens.example.com], secretName: ocilens-tls}]
```

The chart renders `config:` into a ConfigMap (or set `existingConfigMap` to one with a `config.yaml` key), and rolls
the pods when it changes. See `deploy/helm/ocilens/values.yaml` for every value. Keep `replicaCount: 1` unless you
need more: each replica collects dashboard statistics on its own. For Workload Identity, federate the managed
identity with the chart's service account (`system:serviceaccount:<namespace>:ocilens` for a release named
`ocilens`, otherwise `<release>-ocilens`, unless you set `serviceAccount.name`) and grant it the roles under [Azure permissions](#azure-permissions).

Upgrade with `helm upgrade ocilens oci://ghcr.io/syamchandnair/charts/ocilens --version <new> -n platform-tools -f my-values.yaml`.

### Plain Kubernetes manifests

`deploy/kubernetes/ocilens.yaml` contains a ServiceAccount (Workload Identity), Deployment, Service and Ingress for
namespace `platform-tools`. Edit the image tag, `<client-id>` and the Ingress host, then:

```bash
kubectl create namespace platform-tools
kubectl -n platform-tools create configmap ocilens-config --from-file=config.yaml
kubectl -n platform-tools create secret generic ocilens-secrets \
  --from-literal=OCILENS_ADMIN_PASSWORD=change-me
kubectl apply -f deploy/kubernetes/ocilens.yaml
```

After changing the ConfigMap, restart the pods: `kubectl -n platform-tools rollout restart deploy/ocilens`.

### From source

Requires Go 1.26+ (the module pins toolchain go1.27.5, which `go` downloads automatically if needed).

```bash
go build -o ocilens ./cmd/ocilens
OCILENS_ADMIN_PASSWORD=change-me ./ocilens --config config.yaml   # http://localhost:8080
./ocilens --version
go test -race ./...
```

`go install …@latest` does not work (the module path is `ocilens`, not a URL): build from a clone.

### Check that it works

* `GET /healthz` returns `ok` while the process is up (liveness).
* `GET /readyz` reports each registry as `ok` or `unreachable` (readiness). It returns 503 only when **every**
  registry is unreachable, so one flaky registry does not take the pod out of rotation. Error details are in the
  logs, not the response.
* Startup logs list each registry; a config error (for example an unset `${VAR}`) stops the process with the reason.

### Release process (maintainers)

Pushing a tag `vX.Y.Z` runs `.github/workflows/release.yml`: tests, then the multi-arch image and the Helm chart,
both on GHCR. New packages start **private**; make them public in each package's settings for anonymous pulls.
`ci.yml` runs vet, race tests, govulncheck and `helm lint` on every push and pull request.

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

**Image sizes (ACR):** the dashboard shows the total image size, each registry card its own, and the *Largest
repositories* table can rank by size (the other tables show a Size column too). On a registry's folder pages the page
header shows the folder's total, folder tiles their totals, and repository tiles their own size.
A repository's image size is the sum of the compressed sizes of its manifests, as ACR reports them; image indexes are
left out because their platform manifests are counted on their own. **Layers shared between images are counted once per
image**, so actual registry storage (deduplicated, as billed) is usually smaller. Folder and registry totals come from
the last dashboard collection; repository tiles are computed on demand via
`GET /api/v1/registries/{reg}/sizes?repo=…&folder=…` (max 50 of each per call) and cached for `server.statsTTL`.
Sizes cost one manifest listing per repository (one call per 100 manifests); set `server.statsSizes: false` to turn
them off on very large registries.

**Storage used (ACR, matches the Azure portal):** set `azureResourceId` on an ACR registry and OCILens also reads the
registry's real, deduplicated storage from the Azure management API (*Registries – List Usages*, one call per
collection, no load on the registry itself). It is shown as **Storage used** on the dashboard, the registry card and the
registry's top page; image size is then shown alongside it. Requirements: an Azure `authType` (the same identity is
used) and the **Reader** role on the registry resource. If the call fails (for example, the role is missing), the card
says why and the rest of the dashboard is unaffected. For a geo-replicated registry the figure is the home region's,
as in the portal (multiply by the number of replicas for the total billed).

```yaml
registries:
  - id: prod
    url: myregistry.azurecr.io
    authType: workload_identity
    azureResourceId: /subscriptions/<subscription-id>/resourceGroups/<group>/providers/Microsoft.ContainerRegistry/registries/myregistry
```

Storage per repository or folder is not available from Azure, so repository and folder figures are image sizes.

The stats JSON carries a compact `map` (`[{r, t, a}]`, at most 300 per registry) and `mapOthers` for each ACR registry.

* **How it stays cheap:** ACR returns tag and manifest counts plus timestamps for a repository in one call
  (`GET /acr/v1/{repo}`), so no tag is listed. Image sizes add a manifest listing per repository (see above). Registries are read in the background by a bounded pool
  (`server.statsConcurrency`, default 8) with live progress on the card; the UI polls only while a collection runs.
* **Freshness:** `server.stats: auto` (default) collects on first view and again after `server.statsTTL` (15m) or after a
  delete/lock through OCILens. `manual` collects only when you press *Collect statistics* / *Refresh* (use it for registries
  with very many repositories, where a full pass costs thousands of API calls).
* **Limits:** generic OCI registries expose repository names only, so their cards show repository counts and no sizes (GHCR
  too). Deduplicated storage needs `azureResourceId` (see above). A registry whose credentials fail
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
For **Storage used** (`azureResourceId`), also assign **Reader** on the registry resource (management plane).
For AKS Workload Identity: federate the managed identity with the `ocilens-sa` ServiceAccount, annotate it with the
client id, and set label `azure.workload.identity/use: "true"` **on the pod template**.

## HTTP API (`${basePath}/api/v1`)

`GET config/ui` · `GET search?q=` · `GET stats` · `POST stats/refresh` `{registry?}` · `GET registries/{id}/tree[?q=&refresh=1]` ·
`GET registries/{id}/tag-counts?repo=…` · `GET registries/{id}/sizes?repo=…&folder=…` ·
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
