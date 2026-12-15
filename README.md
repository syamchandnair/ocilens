# Stowage — container registry explorer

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
go build -o stowage ./cmd/stowage
STOWAGE_ADMIN_PASSWORD=change-me ./stowage --config config.example.yaml   # http://localhost:8080
docker build -t stowage . ; go test -race ./...
```
See `config.example.yaml` (every option commented), `deploy/docker-compose.yml`, `deploy/kubernetes/`.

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
separate choices in the UI. Generic OCI registries only delete by digest; Stowage refuses to do that for a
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
For AKS Workload Identity: federate the managed identity with the `stowage-sa` ServiceAccount, annotate it with the
client id, and set label `azure.workload.identity/use: "true"` **on the pod template**.

## HTTP API (`${basePath}/api/v1`)

`GET config/ui` · `GET search?q=` · `GET registries/{id}/tree[?q=&refresh=1]` ·
`GET …/repositories/{repo}/tags[?sort=name|size|created|updated&order=&q=&limit=&cursor=]` ·
`GET …/repositories/{repo}/manifests` (ACR) · `GET …/repositories/{repo}/inspect/{tag|digest}` ·
`DELETE …/repositories/{repo}/tags/{tag}[?mode=untag|manifest&confirm=]` ·
`POST …/repositories/{repo}/bulk-delete` `{items:[{tag|digest,mode}],dryRun,confirm}` (worker pool of 5) ·
`POST …/repositories/{repo}/lock` `{items,locked}` · `GET /healthz` · `GET /readyz`.

`readyz` is 503 only if *every* registry is unreachable, so one flaky registry doesn't pull the pod out of rotation.
Subpath hosting: set `server.basePath` or let the Ingress send `X-Forwarded-Prefix`; `<base href>` is injected.

## Extending: add a registry type

Implement `registry.Provider` (`internal/registry/provider.go`), advertise what you support in `Capabilities`
(the UI adapts), and register it in `registry.New`. `OCI` is the reference implementation; `ACR` embeds it.

## Known limits

* Repository/tag lists are loaded fully (following `Link` pagination) and cached for `cacheTTL`, then sorted/paged
  by the server. Fine into the tens of thousands; not designed for million-tag repositories.
* Generic OCI tag listing does one `HEAD` per tag (no timestamps/sizes — those need the ACR API).
* The generic OCI provider is covered by shared client tests only; validate against your registry (Harbor, GHCR, `registry:2`) before relying on it.
* ACR calls were tested against a faithful fake (bearer challenge, Entra exchange, Link pagination, 429 retry,
  locks), **not** a live registry — try it read-only against a non-production ACR first.
