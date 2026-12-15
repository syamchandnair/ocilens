package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GHCR is the GitHub Container Registry. Its registry API (ghcr.io/v2) serves
// manifests, blobs and tags, but it has no /v2/_catalog and no timestamps or
// deletes. Those come from the GitHub Packages REST API: each image is a
// "container" package whose versions are its manifests (name = digest, with
// created/updated times and tags). That needs a classic personal access token
// with read:packages (and delete:packages to delete).
//
// Without an owner and token it degrades to a plain OCI provider over a
// configured repository list.
type GHCR struct {
	*OCI
	api    *ghAPI // nil: no Packages API access
	owner  string
	static []string

	kindMu sync.Mutex
	kind   string // "users" | "orgs", detected once

	ids sync.Map // repo + "@" + digest -> package version id
}

// NewGHCR builds the provider. api may be nil; static may be empty when api is set.
func NewGHCR(info Info, c *Client, api *ghAPI, owner string, static []string) *GHCR {
	info.Type = "ghcr"
	if api != nil {
		info.Capabilities = Capabilities{TagTimestamps: true, ManifestListing: true}
	}
	s := append([]string(nil), static...)
	sort.Strings(s)
	return &GHCR{OCI: &OCI{info: info, c: c}, api: api, owner: owner, static: s}
}

func (g *GHCR) Info() Info { return g.info }

func (g *GHCR) Ping(ctx context.Context) error {
	if g.api != nil {
		_, err := g.ownerKind(ctx)
		return err
	}
	if len(g.static) > 0 { // anonymous registry access is scoped per repository
		_, err := g.OCI.headDigestOrTags(ctx, g.static[0])
		return err
	}
	return g.OCI.Ping(ctx)
}

func (g *GHCR) Repositories(ctx context.Context) ([]string, error) {
	if len(g.static) > 0 || g.api == nil {
		if len(g.static) == 0 {
			return nil, fmt.Errorf("ghcr has no repository listing without the GitHub API: set owner and a token, or a repositories list")
		}
		return append([]string(nil), g.static...), nil
	}
	kind, err := g.ownerKind(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	first := g.api.path("/" + kind + "/" + url.PathEscape(g.owner) + "/packages?package_type=container&per_page=100")
	for page, n := "1", 0; page != "" && n < 500; n++ {
		var pk []struct {
			Name string `json:"name"`
		}
		h, err := g.api.getJSON(ctx, first+"&page="+page, &pk)
		if err != nil {
			return nil, err
		}
		for _, p := range pk {
			out = append(out, g.owner+"/"+strings.ToLower(p.Name))
		}
		page = nextPage(h)
	}
	sort.Strings(out)
	return out, nil
}

// ownerKind finds out whether the owner is a user or an organization; the
// Packages API has separate paths for each.
func (g *GHCR) ownerKind(ctx context.Context) (string, error) {
	g.kindMu.Lock()
	defer g.kindMu.Unlock()
	if g.kind != "" {
		return g.kind, nil
	}
	var u struct {
		Type string `json:"type"`
	}
	if _, err := g.api.getJSON(ctx, g.api.path("/users/"+url.PathEscape(g.owner)), &u); err != nil {
		return "", err
	}
	g.kind = "users"
	if u.Type == "Organization" {
		g.kind = "orgs"
	}
	return g.kind, nil
}

// pkgPath is the Packages API path of the container package behind repo ("owner/name").
func (g *GHCR) pkgPath(ctx context.Context, repo string) (string, error) {
	if g.api == nil {
		return "", ErrUnsupported
	}
	name, ok := strings.CutPrefix(repo, g.owner+"/")
	if !ok || name == "" {
		return "", &APIError{Status: 404, Message: fmt.Sprintf("repository %q does not belong to %q", repo, g.owner)}
	}
	kind, err := g.ownerKind(ctx)
	if err != nil {
		return "", err
	}
	return g.api.path("/" + kind + "/" + url.PathEscape(g.owner) + "/packages/container/" + url.PathEscape(name)), nil
}

type ghVersion struct {
	ID        int64      `json:"id"`
	Name      string     `json:"name"` // the manifest digest
	CreatedAt *time.Time `json:"created_at"`
	UpdatedAt *time.Time `json:"updated_at"`
	Metadata  struct {
		Container struct {
			Tags []string `json:"tags"`
		} `json:"container"`
	} `json:"metadata"`
}

// versions fetches version pages (newest first) until limit items were handled
// or the page budget ran out, and returns the cursor of the next page. The
// cursor is just the next page number.
func (g *GHCR) versions(ctx context.Context, repo, cursor string, limit int, handle func(ghVersion) int) (string, error) {
	base, err := g.pkgPath(ctx, repo)
	if err != nil {
		return "", err
	}
	page := "1"
	if cursor != "" {
		if n, err := strconv.Atoi(cursor); err != nil || n < 1 || n > 1000000 {
			return "", &APIError{Status: 400, Message: "invalid cursor"}
		}
		page = cursor
	}
	deadline, total := time.Now().Add(PageBudget), 0
	for page != "" {
		var vs []ghVersion
		h, err := g.api.getJSON(ctx, base+"/versions?per_page=100&page="+page, &vs)
		if err != nil {
			return "", err
		}
		for _, v := range vs {
			g.ids.Store(repo+"@"+v.Name, v.ID)
			total += handle(v)
		}
		page = nextPage(h)
		if page != "" && (total >= limit || time.Now().After(deadline)) {
			return page, nil
		}
	}
	return "", nil
}

// nextPage returns the page number of the Link rel="next" target ("" at the end).
func nextPage(h http.Header) string {
	m := linkNext.FindStringSubmatch(h.Get("Link"))
	if m == nil {
		return ""
	}
	u, err := url.Parse(m[1])
	if err != nil {
		return ""
	}
	p := u.Query().Get("page")
	if _, err := strconv.Atoi(p); err != nil {
		return ""
	}
	return p
}

func (g *GHCR) TagsPage(ctx context.Context, repo, cursor string, limit int) (*TagPage, error) {
	if g.api == nil {
		return g.OCI.TagsPage(ctx, repo, cursor, limit)
	}
	page := &TagPage{Tags: []Tag{}}
	next, err := g.versions(ctx, repo, cursor, clampLimit(limit, 500, 1000), func(v ghVersion) int {
		for _, t := range v.Metadata.Container.Tags {
			page.Tags = append(page.Tags, Tag{Name: t, Digest: v.Name, CreatedAt: v.CreatedAt, UpdatedAt: v.UpdatedAt})
		}
		return len(v.Metadata.Container.Tags)
	})
	if err != nil {
		return nil, err
	}
	page.Next = next
	return page, nil
}

func (g *GHCR) ManifestsPage(ctx context.Context, repo, cursor string, limit int) (*ManifestPage, error) {
	if g.api == nil {
		return nil, ErrUnsupported
	}
	page := &ManifestPage{Manifests: []ManifestInfo{}}
	next, err := g.versions(ctx, repo, cursor, clampLimit(limit, 500, 1000), func(v ghVersion) int {
		tags := v.Metadata.Container.Tags
		if tags == nil {
			tags = []string{}
		}
		page.Manifests = append(page.Manifests, ManifestInfo{Digest: v.Name, CreatedAt: v.CreatedAt, UpdatedAt: v.UpdatedAt, Tags: tags})
		return 1
	})
	if err != nil {
		return nil, err
	}
	page.Next = next
	return page, nil
}

func (g *GHCR) Tags(ctx context.Context, repo string) ([]Tag, error) {
	return allTags(ctx, g.TagsPage, repo)
}

func (g *GHCR) Manifests(ctx context.Context, repo string) ([]ManifestInfo, error) {
	if g.api == nil {
		return nil, ErrUnsupported
	}
	var out []ManifestInfo
	for cursor, i := "", 0; i < 100000; i++ {
		pg, err := g.ManifestsPage(ctx, repo, cursor, 1000)
		if err != nil {
			return nil, err
		}
		out = append(out, pg.Manifests...)
		if pg.Next == "" {
			break
		}
		cursor = pg.Next
	}
	return out, nil
}

// DeleteTag: GHCR deletes package versions (manifests) only, never a single tag.
func (g *GHCR) DeleteTag(ctx context.Context, repo, tag string) error {
	return &APIError{Status: 405, Message: "GHCR cannot remove a single tag; delete the manifest instead (this removes all of its tags)"}
}

// DeleteManifest deletes the package version whose name is digest.
func (g *GHCR) DeleteManifest(ctx context.Context, repo, digest string) error {
	if g.api == nil {
		return &APIError{Status: 405, Message: "deleting on GHCR needs the GitHub API: set owner and a token with delete:packages"}
	}
	base, err := g.pkgPath(ctx, repo)
	if err != nil {
		return err
	}
	id, ok := g.ids.Load(repo + "@" + digest)
	// Not seen yet: page through the versions (each call is time-boxed by
	// PageBudget, so follow its cursor) until the id is known or pages run out.
	for cursor := ""; !ok; {
		next, err := g.versions(ctx, repo, cursor, 1<<30, func(ghVersion) int { return 0 })
		if err != nil {
			return err
		}
		if id, ok = g.ids.Load(repo + "@" + digest); !ok && next == "" {
			return &APIError{Status: 404, Message: "manifest not found"}
		}
		cursor = next
	}
	if err := g.api.expect(ctx, http.MethodDelete, base+"/versions/"+strconv.FormatInt(id.(int64), 10)); err != nil {
		return err
	}
	g.ids.Delete(repo + "@" + digest)
	return nil
}

// headDigestOrTags proves that repo is reachable (used by Ping without the API).
func (o *OCI) headDigestOrTags(ctx context.Context, repo string) (string, error) {
	var r struct {
		Tags []string `json:"tags"`
	}
	_, err := o.c.getJSON(ctx, "/v2/"+escRepo(repo)+"/tags/list?n=1", &r)
	return "", err
}

// ghAPI is a minimal GitHub REST client.
type ghAPI struct {
	base  *url.URL
	hc    *http.Client
	token string
}

func newGHAPI(raw string, hc *http.Client, token string) (*ghAPI, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid apiUrl %q", raw)
	}
	return &ghAPI{base: u, hc: hc, token: token}, nil
}

// path prefixes p with the API base path (empty for api.github.com, /api/v3 on GitHub Enterprise Server).
func (a *ghAPI) path(p string) string { return a.base.Path + p }

func (a *ghAPI) do(ctx context.Context, method, uri string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, a.base.Scheme+"://"+a.base.Host+uri, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "ocilens/1.0")
	if a.token != "" {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	resp, err := a.hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var e struct {
			Message string `json:"message"`
		}
		msg := strings.TrimSpace(string(b))
		if json.Unmarshal(b, &e) == nil && e.Message != "" {
			msg = "GitHub API: " + e.Message
		}
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return nil, &APIError{Status: resp.StatusCode, Message: msg}
	}
	return resp, nil
}

func (a *ghAPI) getJSON(ctx context.Context, uri string, out any) (http.Header, error) {
	resp, err := a.do(ctx, http.MethodGet, uri)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(out); err != nil {
		return nil, fmt.Errorf("decoding GitHub API response: %w", err)
	}
	return resp.Header, nil
}

func (a *ghAPI) expect(ctx context.Context, method, uri string) error {
	resp, err := a.do(ctx, method, uri)
	if err != nil {
		return err
	}
	io.Copy(io.Discard, resp.Body)
	return resp.Body.Close()
}
