package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ACR extends the OCI provider with the Azure Container Registry REST API
// (/acr/v1), which exposes per-tag timestamps, lock attributes and untagged
// manifests that the plain V2 API cannot.
type ACR struct {
	*OCI
	arm *armStorage // optional: storage use from the Azure management API
}

func NewACR(info Info, c *Client) *ACR {
	info.Type = "acr"
	info.Capabilities = Capabilities{TagTimestamps: true, Lock: true, ManifestListing: true, DeleteTagOnly: true, DeleteRepo: true, RepoStats: true}
	return &ACR{OCI: &OCI{info: info, c: c}}
}

func (a *ACR) Repositories(ctx context.Context) ([]string, error) {
	return a.catalog(ctx, "/acr/v1/_catalog?n=1000")
}

type acrTag struct {
	Name           string      `json:"name"`
	Digest         string      `json:"digest"`
	CreatedTime    *time.Time  `json:"createdTime"`
	LastUpdateTime *time.Time  `json:"lastUpdateTime"`
	Signed         bool        `json:"signed"`
	Attrs          *Attributes `json:"changeableAttributes"`
}

func (t acrTag) tag() Tag {
	return Tag{Name: t.Name, Digest: t.Digest, CreatedAt: t.CreatedTime, UpdatedAt: t.LastUpdateTime,
		Signed: t.Signed, Attrs: t.Attrs, Locked: t.Attrs.Locked()}
}

type acrManifest struct {
	Digest         string      `json:"digest"`
	MediaType      string      `json:"mediaType"`
	ImageSize      int64       `json:"imageSize"`
	Architecture   string      `json:"architecture"`
	OS             string      `json:"os"`
	CreatedTime    *time.Time  `json:"createdTime"`
	LastUpdateTime *time.Time  `json:"lastUpdateTime"`
	Tags           []string    `json:"tags"`
	Attrs          *Attributes `json:"changeableAttributes"`
}

func (m acrManifest) info() ManifestInfo {
	if m.Tags == nil {
		m.Tags = []string{}
	}
	return ManifestInfo{Digest: m.Digest, MediaType: m.MediaType, Size: m.ImageSize, Architecture: m.Architecture, OS: m.OS,
		CreatedAt: m.CreatedTime, UpdatedAt: m.LastUpdateTime, Tags: m.Tags, Attrs: m.Attrs, Locked: m.Attrs.Locked()}
}

// TagsPage returns newest-first tags. It keeps pulling ACR pages (100 each)
// until `limit` tags are collected or PageBudget runs out, then hands back a
// cursor, so no single request runs long however many tags the repo has.
func (a *ACR) TagsPage(ctx context.Context, repo, cursor string, limit int) (*TagPage, error) {
	limit = clampLimit(limit, 200, 1000)
	prefix := "/acr/v1/" + escRepo(repo) + "/_tags?"
	start, err := resumePath(cursor, prefix, prefix+"n=100&orderby=timedesc")
	if err != nil {
		return nil, err
	}
	page := &TagPage{Tags: []Tag{}}
	page.Next, err = pageLoop(ctx, a.c, start, limit, func(r struct {
		Tags []acrTag `json:"tags"`
	}) int {
		for _, t := range r.Tags {
			page.Tags = append(page.Tags, t.tag())
		}
		return len(r.Tags)
	})
	if err != nil {
		return nil, err
	}
	return page, nil
}

func (a *ACR) ManifestsPage(ctx context.Context, repo, cursor string, limit int) (*ManifestPage, error) {
	limit = clampLimit(limit, 200, 1000)
	prefix := "/acr/v1/" + escRepo(repo) + "/_manifests?"
	start, err := resumePath(cursor, prefix, prefix+"n=100&orderby=timedesc")
	if err != nil {
		return nil, err
	}
	page := &ManifestPage{Manifests: []ManifestInfo{}}
	page.Next, err = pageLoop(ctx, a.c, start, limit, func(r struct {
		Manifests []acrManifest `json:"manifests"`
	}) int {
		for _, m := range r.Manifests {
			page.Manifests = append(page.Manifests, m.info())
		}
		return len(r.Manifests)
	})
	if err != nil {
		return nil, err
	}
	return page, nil
}

// RepoStats reads GET /acr/v1/{repo}: tag and manifest counts plus timestamps
// in one call, with no listing of tags or manifests.
func (a *ACR) RepoStats(ctx context.Context, repo string) (*RepoStats, error) {
	var r struct {
		ImageName      string     `json:"imageName"`
		CreatedTime    *time.Time `json:"createdTime"`
		LastUpdateTime *time.Time `json:"lastUpdateTime"`
		ManifestCount  int        `json:"manifestCount"`
		TagCount       int        `json:"tagCount"`
	}
	if _, err := a.c.getJSON(ctx, "/acr/v1/"+escRepo(repo), &r); err != nil {
		return nil, err
	}
	return &RepoStats{Name: repo, TagCount: r.TagCount, ManifestCount: r.ManifestCount, CreatedAt: r.CreatedTime, UpdatedAt: r.LastUpdateTime}, nil
}

// LookupTag fetches one tag's metadata directly (GET .../_tags/{tag}).
func (a *ACR) LookupTag(ctx context.Context, repo, tag string) (*Tag, error) {
	var raw json.RawMessage
	if _, err := a.c.getJSON(ctx, "/acr/v1/"+escRepo(repo)+"/_tags/"+url.PathEscape(tag), &raw); err != nil {
		return nil, err
	}
	var w struct {
		Tag *acrTag `json:"tag"`
	}
	t := acrTag{}
	if json.Unmarshal(raw, &w) == nil && w.Tag != nil {
		t = *w.Tag
	} else if err := json.Unmarshal(raw, &t); err != nil {
		return nil, err
	}
	out := t.tag()
	return &out, nil
}

// LookupManifest fetches one manifest incl. the tags that point at it.
func (a *ACR) LookupManifest(ctx context.Context, repo, digest string) (*ManifestInfo, error) {
	var raw json.RawMessage
	if _, err := a.c.getJSON(ctx, "/acr/v1/"+escRepo(repo)+"/_manifests/"+digest, &raw); err != nil {
		return nil, err
	}
	var w struct {
		Manifest *acrManifest `json:"manifest"`
	}
	m := acrManifest{}
	if json.Unmarshal(raw, &w) == nil && w.Manifest != nil {
		m = *w.Manifest
	} else if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	out := m.info()
	return &out, nil
}

// Tags follows every page (slow on huge repositories; fallback only) and joins
// size/platform data from the manifest listing.
func (a *ACR) Tags(ctx context.Context, repo string) ([]Tag, error) {
	var (
		wg   sync.WaitGroup
		mans []ManifestInfo
	)
	wg.Add(1)
	go func() { defer wg.Done(); mans, _ = a.Manifests(ctx, repo) }()
	tags, err := allTags(ctx, a.TagsPage, repo)
	wg.Wait()
	if err != nil {
		return nil, err
	}
	by := make(map[string]ManifestInfo, len(mans))
	for _, m := range mans {
		by[m.Digest] = m
	}
	for i := range tags {
		if m, ok := by[tags[i].Digest]; ok {
			tags[i].Size, tags[i].Architecture, tags[i].OS = m.Size, m.Architecture, m.OS
			tags[i].MultiArch = strings.Contains(m.MediaType, "index") || strings.Contains(m.MediaType, "manifest.list")
		}
	}
	return tags, nil
}

func (a *ACR) Manifests(ctx context.Context, repo string) ([]ManifestInfo, error) {
	out := []ManifestInfo{}
	for cursor, i := "", 0; i < 100000; i++ {
		pg, err := a.ManifestsPage(ctx, repo, cursor, 1000)
		if err != nil {
			return nil, err
		}
		out = append(out, pg.Manifests...)
		if pg.Next == "" {
			return out, nil
		}
		cursor = pg.Next
	}
	return out, nil
}

// DeleteTag removes only the tag; the manifest and its other tags remain.
func (a *ACR) DeleteTag(ctx context.Context, repo, tag string) error {
	return a.c.expect(ctx, http.MethodDelete, "/acr/v1/"+escRepo(repo)+"/_tags/"+url.PathEscape(tag), nil, nil)
}

func (a *ACR) DeleteRepository(ctx context.Context, repo string) error {
	return a.c.expect(ctx, http.MethodDelete, "/acr/v1/"+escRepo(repo), nil, nil)
}

// SetLock toggles deleteEnabled and writeEnabled together (the "locked" state
// shown in the Azure portal).
func (a *ACR) SetLock(ctx context.Context, t Target, locked bool) error {
	p := "/acr/v1/" + escRepo(t.Repository)
	switch {
	case t.Tag != "":
		p += "/_tags/" + url.PathEscape(t.Tag)
	case t.Digest != "":
		p += "/_manifests/" + t.Digest
	default:
		return ErrUnsupported
	}
	body, _ := json.Marshal(map[string]any{"value": map[string]bool{"deleteEnabled": !locked, "writeEnabled": !locked}})
	return a.c.expect(ctx, http.MethodPatch, p, http.Header{"Content-Type": {"application/json"}}, bytes.TrimSpace(body))
}
