# Security Policy

OCILens holds credentials for your container registries and can delete images. This document says how to report a
vulnerability, what counts as one, how OCILens is built to limit damage, and how to deploy it safely.

## Reporting a vulnerability

**Do not open a public issue, discussion or pull request for a security problem.**

Report it privately through GitHub: **Security → Report a vulnerability** on
[github.com/syamchandnair/ocilens](https://github.com/syamchandnair/ocilens/security/advisories/new).
This opens a private advisory that only you and the maintainers can see.

Please include:

- the OCILens version (`ocilens --version`, image tag or commit) and how it is deployed (binary, Docker, Helm, behind which proxy);
- the relevant configuration with **all secrets removed** (`auth.mode`, registry `type` and `authType`, `allowDelete`, `basePath`);
- steps to reproduce, and what an attacker gains (read access, deletes, credential exposure, ...);
- a proof of concept if you have one. Test only against registries and deployments you own.

### What to expect

OCILens is maintained by a small team in spare time; these are targets, not guarantees:

| Step | Target |
|---|---|
| Acknowledge the report | within 3 business days |
| Initial assessment (accepted / need more info / not a vulnerability) | within 10 business days |
| Fix released for confirmed critical or high severity issues | within 30 days, sooner when actively exploited |

We will keep you updated in the advisory, agree a disclosure date with you (normally when the fix is released, at most
90 days after the report), and credit you in the advisory and release notes unless you prefer to stay anonymous.
There is no bug bounty.

## Supported versions

OCILens is pre-1.0. Security fixes go into the **latest minor release** only; upgrade to receive them.

| Version | Supported |
|---|---|
| latest `0.x` release | ✅ |
| older `0.x` releases | ❌ |
| unreleased `main` | best effort |

## Scope

**In scope** — anything in this repository that lets someone do more than the deployment intends, for example:

- bypassing inbound authentication (`basic`, `proxy`) or acting as another user;
- deleting or locking images on a registry with `allowDelete: false`, or without the typed confirmation that
  `requireConfirm` demands, or deleting more than was selected (for example tags that silently share a manifest);
- reading registry credentials, tokens or secrets from the UI, the API, logs or error messages;
- server-side request forgery: making OCILens call hosts or paths other than the configured registries and their
  auth endpoints (for example through pagination cursors, repository names or redirects);
- cross-site request forgery, cross-site scripting or clickjacking against the UI;
- path traversal or injection through repository names, tags, digests or `X-Forwarded-Prefix`;
- weaknesses in the published container image or Helm chart defaults.

**Out of scope:**

- deployments that ignore the hardening guidance below, in particular `auth.mode: none` exposed to untrusted
  networks, or `auth.mode: proxy` reachable without going through the proxy (both are documented as unsafe);
- actions a legitimately authenticated user is allowed to take (every user of an instance has the same rights;
  OCILens has no per-user roles — see *Known limitations*);
- vulnerabilities in the registries themselves (Azure Container Registry, GHCR, Harbor ...), in identity providers, or
  in the authenticating proxy you put in front of OCILens — report those to their vendors;
- vulnerabilities in dependencies without a demonstrated impact on OCILens (we still welcome a heads-up);
- denial of service that needs an authenticated user or very high request volumes, missing rate limiting, and
  findings from automated scanners without a working exploit;
- secrets that image authors put in their images' `ENV` or labels: OCILens shows image configuration as stored.

## Security model

OCILens is a *backend for frontend*: the browser only talks to the OCILens server, and the server talks to the
registries. The points below are enforced **on the server**, not just in the UI.

### Credentials

- Registry credentials (passwords, tokens, client secrets, Entra ID / Workload Identity tokens) stay in the server
  process. They are never sent to the browser, and the UI cannot read them through the API.
- Configuration values can reference environment variables (`${VAR}`), so secrets live in a secret store or Kubernetes
  Secret instead of the config file. A missing variable stops startup rather than failing later.
- On Azure, OCILens can use Workload Identity or managed identity, so no long-lived secret is needed at all.
- Registry access tokens are cached in memory only, per scope, until shortly before they expire. Nothing is written
  to disk.

### Inbound authentication (`auth.mode`)

- `basic`: one shared username and password, compared in constant time. Use it only over HTTPS.
- `proxy`: OCILens trusts an identity header (`X-OCILens-User`, `X-Auth-Request-Email`, `X-Auth-Request-User`,
  `X-Forwarded-User`, or the one set in `auth.proxy.userHeader`) set by an authenticating reverse proxy such as
  oauth2-proxy. **Anyone who can reach OCILens directly can forge that header.** See the hardening checklist.
- `none`: no authentication. OCILens logs a warning at startup when `none` is combined with any registry that allows
  deletes.
- `/healthz` and `/readyz` are always unauthenticated; they return no registry data beyond up/down status.

### Destructive operations

- Deletes and locks are refused with `403` on registries where `allowDelete` is false (the default).
- With `requireConfirm: true`, every delete must carry the repository name as a typed confirmation.
- Bulk deletes first run as a dry run that reports which tags would disappear as a side effect (other tags pointing
  at the same manifest) and which items are locked. Locked items are never deleted.
- Generic OCI registries can only delete by manifest; OCILens refuses to delete a tag if that would silently remove
  other tags too.
- Every delete and lock is written to a JSON audit log with the user, client IP, registry, repository, target and
  outcome. In `proxy` mode the client IP comes from `X-Forwarded-For`, which only means something if your proxy sets it.

### Web and API hardening

- Strict `Content-Security-Policy` (`default-src 'self'`, no inline or third-party scripts, `frame-ancestors 'none'`),
  `X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`, and `no-store` on API
  responses.
- The UI builds every page from text nodes; registry data (repository names, tags, labels, manifests) is never
  inserted as HTML.
- CSRF: state-changing requests must be JSON (which a cross-site form cannot send without a CORS preflight that
  OCILens never answers), and requests with a foreign `Origin` are rejected.
- Repository names, tags and digests are validated against the OCI grammar before use. Pagination cursors returned to
  the browser are rebuilt from an allow-list of validated parameters before they are sent upstream, and every
  upstream URL is checked to still point at the configured registry, so a client cannot steer OCILens to other
  paths or hosts.
  `X-Forwarded-Prefix` is validated before it is used as the page base path.
- Request bodies are limited to 4 MiB, bulk requests to 2,000 items, and upstream calls have timeouts.

### Supply chain

- One static Go binary with three direct dependencies (Azure SDK `azcore` / `azidentity`, `yaml.v3`). The UI is plain
  JavaScript embedded in the binary: no npm packages and no CDN at runtime.
- The container image is built on `gcr.io/distroless/static` and runs as non-root user `65532`. The Helm chart and the
  Kubernetes example use a read-only root filesystem, drop all capabilities, disallow privilege escalation and use the
  `RuntimeDefault` seccomp profile.
- Images and charts are built and published by GitHub Actions from tagged commits in this repository, with the latest
  Go patch release.
- CI runs `govulncheck` on every push, CodeQL scans the code, and Dependabot proposes weekly updates for Go modules,
  GitHub Actions and the base images.

## Hardening checklist for operators

1. **Always put authentication in front of OCILens.** Prefer `auth.mode: proxy` behind your SSO proxy, or `basic` over
   HTTPS. Never expose `auth.mode: none` beyond `localhost` or a trusted admin network.
2. **With `proxy` mode, make the proxy the only way in.** Use a Kubernetes `NetworkPolicy` (or a firewall) so only the
   proxy can reach the OCILens pod, and have the proxy strip any identity headers sent by clients before setting its
   own. Otherwise anyone can send `X-OCILens-User: admin`.
3. **Terminate TLS** at the ingress or proxy. Basic credentials and session cookies must never cross the network in
   clear text.
4. **Give OCILens the least registry access that works:**
   - ACR, read-only: **Catalog Lister** + **Container Registry Repository Reader** (registries using ABAC repository
     permissions) or `AcrPull` (classic mode). Add Writer/Contributor or `AcrDelete` only on registries where you set
     `allowDelete: true`. See *Azure permissions* in the README. Prefer Workload Identity over client secrets.
   - GHCR: a classic personal access token with `read:packages` only; add `delete:packages` only if deletes are
     enabled. Use a dedicated machine account, not a personal admin account.
   - Generic OCI: a robot or service account limited to the repositories you want to browse.
5. **Keep `allowDelete: false` by default** and enable it per registry where cleanup is actually done there. Turn on
   `requireConfirm: true` for production registries.
6. **Keep secrets out of the config file and the Helm values.** Use `${VAR}` references with `envFrom` a Kubernetes
   Secret (or your secret manager's CSI driver).
7. **Never set `insecureSkipVerify: true`** outside a lab. It disables TLS verification for that registry and exposes
   its credentials to anyone able to intercept the connection. Add your private CA to the image instead.
8. **Collect the audit log** (container stdout) in your log platform and alert on unexpected `BULK_DELETE` events.
9. **Run the published image by digest or exact version** and upgrade when a security advisory is published. Watch the
   repository's *Security advisories* to be notified.

## Known limitations

These are design decisions, not vulnerabilities. Plan your deployment around them.

- **No per-user authorization.** Every authenticated user has the same rights on an instance: whatever the registry
  configuration allows. Run separate instances (or separate registry configurations) for groups that need different
  rights, for example a read-only instance for developers and a delete-enabled one for platform admins.
- **Shared registry identity.** OCILens calls registries with its own credentials, so the registry's own logs show
  OCILens, not the end user. The OCILens audit log is the record of who did what.
- **Multi-architecture images:** the per-platform manifests of an image index appear as *untagged* manifests on ACR and
  GHCR. OCILens refuses to delete a manifest that an index in the repository references; if the index manifests
  cannot be read, or the scan has not completed yet, the delete is refused rather than proceeding. Tagged manifests
  may be checked against the last complete scan (at most 30 minutes old) while a fresh one is still running.
- **Image configuration is shown as stored.** Environment variables and labels baked into images are visible to every
  OCILens user who can see the repository.
- **In-memory state only.** Caches and dashboard statistics are lost on restart; there is nothing to back up and
  nothing sensitive at rest.

## Security updates

Fixes are published as GitHub Security Advisories on this repository and called out in the release notes, together
with the patched image tag and Helm chart version.
