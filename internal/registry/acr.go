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
type ACR struct{ *OCI }

func NewACR(info Info, c *Client) *ACR {
	info.Type = "acr"
	info.Capabilities = Capabilities{TagTimestamps: true, Lock: true, ManifestListing: true, DeleteTagOnly: true, DeleteRepo: true}
	return &ACR{OCI: &OCI{info: info, c: c}}
}

func (a *ACR) Repositories(ctx context.Context) ([]string, error) {
	return a.catalog(ctx, "/acr/v1/_catalog?n=1000")
}

// Tags lists tags with ACR metadata and joins size/platform data from the
// manifest listing (best effort: a failure there only drops those columns).
func (a *ACR) Tags(ctx context.Context, repo string) ([]Tag, error) {
	var (
		wg   sync.WaitGroup
		mans []ManifestInfo
	)
	wg.Add(1)
	go func() { defer wg.Done(); mans, _ = a.Manifests(ctx, repo) }()
	tags, err := a.rawTags(ctx, repo)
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

func (a *ACR) rawTags(ctx context.Context, repo string) ([]Tag, error) {
	var out []Tag
	for next, pages := "/acr/v1/"+escRepo(repo)+"/_tags?n=100&orderby=timedesc", 0; next != "" && pages < 10000; pages++ {
		var r struct {
			Tags []struct {
				Name           string      `json:"name"`
				Digest         string      `json:"digest"`
				CreatedTime    *time.Time  `json:"createdTime"`
				LastUpdateTime *time.Time  `json:"lastUpdateTime"`
				Signed         bool        `json:"signed"`
				Attrs          *Attributes `json:"changeableAttributes"`
			} `json:"tags"`
		}
		h, err := a.c.getJSON(ctx, next, &r)
		if err != nil {
			return nil, err
		}
		for _, t := range r.Tags {
			out = append(out, Tag{Name: t.Name, Digest: t.Digest, CreatedAt: t.CreatedTime, UpdatedAt: t.LastUpdateTime,
				Signed: t.Signed, Attrs: t.Attrs, Locked: t.Attrs.Locked()})
		}
		next = nextLink(h)
	}
	return out, nil
}

func (a *ACR) Manifests(ctx context.Context, repo string) ([]ManifestInfo, error) {
	out := []ManifestInfo{}
	for next, pages := "/acr/v1/"+escRepo(repo)+"/_manifests?n=100&orderby=timedesc", 0; next != "" && pages < 10000; pages++ {
		var r struct {
			Manifests []struct {
				Digest         string      `json:"digest"`
				MediaType      string      `json:"mediaType"`
				ImageSize      int64       `json:"imageSize"`
				Architecture   string      `json:"architecture"`
				OS             string      `json:"os"`
				CreatedTime    *time.Time  `json:"createdTime"`
				LastUpdateTime *time.Time  `json:"lastUpdateTime"`
				Tags           []string    `json:"tags"`
				Attrs          *Attributes `json:"changeableAttributes"`
			} `json:"manifests"`
		}
		h, err := a.c.getJSON(ctx, next, &r)
		if err != nil {
			return nil, err
		}
		for _, m := range r.Manifests {
			if m.Tags == nil {
				m.Tags = []string{}
			}
			out = append(out, ManifestInfo{Digest: m.Digest, MediaType: m.MediaType, Size: m.ImageSize, Architecture: m.Architecture,
				OS: m.OS, CreatedAt: m.CreatedTime, UpdatedAt: m.LastUpdateTime, Tags: m.Tags, Attrs: m.Attrs, Locked: m.Attrs.Locked()})
		}
		next = nextLink(h)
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
