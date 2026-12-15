package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const acceptManifests = "application/vnd.oci.image.manifest.v1+json, application/vnd.oci.image.index.v1+json, " +
	"application/vnd.docker.distribution.manifest.v2+json, application/vnd.docker.distribution.manifest.list.v2+json"

// OCI is a provider for any OCI distribution / Docker Registry V2 endpoint.
type OCI struct {
	info Info
	c    *Client
}

func NewOCI(info Info, c *Client) *OCI {
	info.Type = "oci"
	info.Capabilities = Capabilities{DeleteTagOnly: false}
	return &OCI{info: info, c: c}
}

func (o *OCI) Info() Info { return o.info }

func (o *OCI) Ping(ctx context.Context) error {
	return o.c.expect(ctx, http.MethodGet, "/v2/", nil, nil)
}

func (o *OCI) Repositories(ctx context.Context) ([]string, error) {
	return o.catalog(ctx, "/v2/_catalog?n=1000")
}

// staticOCI is a generic OCI registry whose repositories come from configuration.
type staticOCI struct {
	*OCI
	repos []string
}

func (s *staticOCI) Repositories(ctx context.Context) ([]string, error) {
	out := append([]string(nil), s.repos...)
	sort.Strings(out)
	return out, nil
}

func (o *OCI) catalog(ctx context.Context, first string) ([]string, error) {
	var all []string
	for next, pages := first, 0; next != "" && pages < 1000; pages++ {
		var r struct {
			Repositories []string `json:"repositories"`
		}
		h, err := o.c.getJSON(ctx, next, &r)
		if err != nil {
			return nil, err
		}
		all = append(all, r.Repositories...)
		next = nextLink(h)
	}
	sort.Strings(all)
	return all, nil
}

var tagCursor = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

// TagsPage lists one page of tags using the standard n/last parameters and
// resolves each tag's digest with HEAD requests (bounded concurrency). The
// cursor is the last tag name of the previous page.
func (o *OCI) TagsPage(ctx context.Context, repo, cursor string, limit int) (*TagPage, error) {
	limit = clampLimit(limit, 200, 300) // each tag costs one HEAD; keep pages quick
	p := "/v2/" + escRepo(repo) + "/tags/list?n=" + strconv.Itoa(limit)
	if cursor != "" {
		if !tagCursor.MatchString(cursor) {
			return nil, &APIError{Status: 400, Message: "invalid cursor"}
		}
		p += "&last=" + url.QueryEscape(cursor)
	}
	var r struct {
		Tags []string `json:"tags"`
	}
	if _, err := o.c.getJSON(ctx, p, &r); err != nil {
		return nil, err
	}
	names := r.Tags
	if cursor != "" { // registry ignored last: resume after the cursor ourselves
		for i, n := range names {
			if n == cursor {
				names = names[i+1:]
				// Exactly n names ending at the cursor: either the registry
				// ignores both n and last and has exactly n tags (complete), or
				// it honours n but not last (later pages unreachable). Ask for
				// one more to tell them apart, and fail rather than pass a
				// partial list off as complete.
				if len(names) == 0 && len(r.Tags) == limit {
					var probe struct {
						Tags []string `json:"tags"`
					}
					if _, err := o.c.getJSON(ctx, "/v2/"+escRepo(repo)+"/tags/list?n="+strconv.Itoa(limit+1), &probe); err != nil {
						return nil, err
					}
					if len(probe.Tags) > limit {
						return nil, &APIError{Status: 502, Message: "registry ignores the tag pagination marker (last); cannot list past the first page"}
					}
				}
				break
			}
		}
	}
	more := len(names) >= limit
	if len(names) > limit { // registry ignored n
		names, more = names[:limit], true
	}
	page := &TagPage{Tags: make([]Tag, len(names))}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	var firstErr error
	var mu sync.Mutex
	for i, n := range names {
		page.Tags[i].Name = n
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, n string) {
			defer wg.Done()
			defer func() { <-sem }()
			d, mt, err := o.headManifest(ctx, repo, n)
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
				return
			}
			page.Tags[i].Digest, page.Tags[i].MediaType = d, mt
		}(i, n)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if more && len(names) > 0 {
		page.Next = names[len(names)-1]
	}
	return page, nil
}

func (o *OCI) Tags(ctx context.Context, repo string) ([]Tag, error) {
	return allTags(ctx, o.TagsPage, repo)
}

func allTags(ctx context.Context, page func(context.Context, string, string, int) (*TagPage, error), repo string) ([]Tag, error) {
	var out []Tag
	for cursor, i := "", 0; i < 100000; i++ {
		pg, err := page(ctx, repo, cursor, 1000)
		if err != nil {
			return nil, err
		}
		out = append(out, pg.Tags...)
		if pg.Next == "" {
			return out, nil
		}
		cursor = pg.Next
	}
	return out, nil
}

func (o *OCI) LookupTag(ctx context.Context, repo, tag string) (*Tag, error) {
	d, err := o.headDigest(ctx, repo, tag)
	if err != nil {
		return nil, err
	}
	return &Tag{Name: tag, Digest: d}, nil
}

func (o *OCI) RepoStats(ctx context.Context, repo string) (*RepoStats, error) {
	return nil, ErrUnsupported
}

func (o *OCI) LookupManifest(ctx context.Context, repo, digest string) (*ManifestInfo, error) {
	return nil, ErrUnsupported
}

func (o *OCI) ManifestsPage(ctx context.Context, repo, cursor string, limit int) (*ManifestPage, error) {
	return nil, ErrUnsupported
}

func (o *OCI) headDigest(ctx context.Context, repo, ref string) (string, error) {
	d, _, err := o.headManifest(ctx, repo, ref)
	return d, err
}

// headManifest returns a manifest's digest and media type from one HEAD.
func (o *OCI) headManifest(ctx context.Context, repo, ref string) (digest, mediaType string, err error) {
	resp, err := o.c.Do(ctx, http.MethodHead, "/v2/"+escRepo(repo)+"/manifests/"+ref, http.Header{"Accept": {acceptManifests}}, nil)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", "", errorFrom(resp)
	}
	return resp.Header.Get("Docker-Content-Digest"), resp.Header.Get("Content-Type"), nil
}

// MediaType returns a manifest's media type from a HEAD request (no body, no
// config blob), for listings that do not carry it.
func (o *OCI) MediaType(ctx context.Context, repo, ref string) (string, error) {
	_, mt, err := o.headManifest(ctx, repo, ref)
	return mt, err
}

func (o *OCI) Manifests(ctx context.Context, repo string) ([]ManifestInfo, error) {
	return nil, ErrUnsupported
}

func (o *OCI) Manifest(ctx context.Context, repo, ref string) (*ManifestDetail, error) {
	resp, err := o.c.Do(ctx, http.MethodGet, "/v2/"+escRepo(repo)+"/manifests/"+ref, http.Header{"Accept": {acceptManifests}}, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, errorFrom(resp)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	var m struct {
		MediaType    string            `json:"mediaType"`
		ArtifactType string            `json:"artifactType"`
		Config       *Descriptor       `json:"config"`
		Layers       []Descriptor      `json:"layers"`
		Manifests    []Descriptor      `json:"manifests"`
		Annotations  map[string]string `json:"annotations"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("parsing manifest: %w", err)
	}
	d := &ManifestDetail{Raw: string(raw),
		Digest: resp.Header.Get("Docker-Content-Digest"), MediaType: m.MediaType, ArtifactType: m.ArtifactType,
		Config: m.Config, Layers: m.Layers, Manifests: m.Manifests, Annotations: m.Annotations,
	}
	if d.MediaType == "" {
		d.MediaType = resp.Header.Get("Content-Type")
	}
	if m.Config != nil {
		d.TotalSize += m.Config.Size
	}
	for _, l := range m.Layers {
		d.TotalSize += l.Size
	}
	for _, x := range m.Manifests {
		d.TotalSize += x.Size
	}
	if m.Config != nil && m.Config.Digest != "" && m.Config.Size < 1<<20 && strings.Contains(m.Config.MediaType, "config") {
		o.fillConfig(ctx, repo, d)
	}
	return d, nil
}

// fillConfig best-effort enriches the detail from the image config blob.
func (o *OCI) fillConfig(ctx context.Context, repo string, d *ManifestDetail) {
	resp, err := o.c.Do(ctx, http.MethodGet, "/v2/"+escRepo(repo)+"/blobs/"+d.Config.Digest, nil, nil)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return
	}
	var cfg struct {
		Created      *time.Time `json:"created"`
		Architecture string     `json:"architecture"`
		OS           string     `json:"os"`
		Config       struct {
			Labels       map[string]string   `json:"Labels"`
			Entrypoint   []string            `json:"Entrypoint"`
			Cmd          []string            `json:"Cmd"`
			WorkingDir   string              `json:"WorkingDir"`
			User         string              `json:"User"`
			Env          []string            `json:"Env"`
			ExposedPorts map[string]struct{} `json:"ExposedPorts"`
		} `json:"config"`
		History []struct {
			CreatedBy  string `json:"created_by"`
			EmptyLayer bool   `json:"empty_layer"`
		} `json:"history"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&cfg) != nil {
		return
	}
	d.Created, d.Architecture, d.OS, d.Labels = cfg.Created, cfg.Architecture, cfg.OS, cfg.Config.Labels
	rt := &RuntimeConfig{Entrypoint: cfg.Config.Entrypoint, Cmd: cfg.Config.Cmd, WorkingDir: cfg.Config.WorkingDir,
		User: cfg.Config.User, Env: cfg.Config.Env}
	for p := range cfg.Config.ExposedPorts {
		rt.ExposedPorts = append(rt.ExposedPorts, p)
	}
	sort.Strings(rt.ExposedPorts)
	d.Runtime = rt
	for _, h := range cfg.History {
		d.History = append(d.History, HistoryEntry{CreatedBy: h.CreatedBy, EmptyLayer: h.EmptyLayer})
	}
}

// DeleteTag tries the OCI 1.1 tag-delete; if the registry only supports
// digest deletes it falls back to deleting the manifest, but only when no
// other tag points at it (otherwise those tags would vanish silently).
func (o *OCI) DeleteTag(ctx context.Context, repo, tag string) error {
	err := o.c.expect(ctx, http.MethodDelete, "/v2/"+escRepo(repo)+"/manifests/"+tag, nil, nil)
	var ae *APIError
	if err == nil || !errors.As(err, &ae) || (ae.Status != 400 && ae.Status != 405 && ae.Status != 404) {
		return err
	}
	digest, derr := o.headDigest(ctx, repo, tag)
	if derr != nil || digest == "" {
		return err
	}
	tags, terr := tagsMemo(ctx, repo, o.Tags) // one listing per bulk request
	if terr != nil {
		return err
	}
	for _, t := range tags {
		if t.Digest == digest && t.Name != tag {
			return fmt.Errorf("registry cannot delete a single tag; %q shares its manifest with tag %q (delete the manifest to remove both)", tag, t.Name)
		}
	}
	return o.DeleteManifest(ctx, repo, digest)
}

type tagMemoKey struct{}

type tagMemoEntry struct {
	once sync.Once
	tags []Tag
	err  error
}

type tagMemo struct {
	mu sync.Mutex
	m  map[string]*tagMemoEntry
}

// WithTagMemo returns a context in which full tag listings needed by
// DeleteTag's fallback are fetched at most once per repository, so a bulk
// request does not list the repository once per item.
func WithTagMemo(ctx context.Context) context.Context {
	return context.WithValue(ctx, tagMemoKey{}, &tagMemo{m: map[string]*tagMemoEntry{}})
}

func tagsMemo(ctx context.Context, repo string, list func(context.Context, string) ([]Tag, error)) ([]Tag, error) {
	tm, _ := ctx.Value(tagMemoKey{}).(*tagMemo)
	if tm == nil {
		return list(ctx, repo)
	}
	tm.mu.Lock()
	e := tm.m[repo]
	if e == nil {
		e = &tagMemoEntry{}
		tm.m[repo] = e
	}
	tm.mu.Unlock()
	e.once.Do(func() { e.tags, e.err = list(ctx, repo) })
	return e.tags, e.err
}

func (o *OCI) DeleteManifest(ctx context.Context, repo, digest string) error {
	return o.c.expect(ctx, http.MethodDelete, "/v2/"+escRepo(repo)+"/manifests/"+digest, nil, nil)
}

func (o *OCI) DeleteRepository(ctx context.Context, repo string) error { return ErrUnsupported }

func (o *OCI) SetLock(ctx context.Context, t Target, locked bool) error { return ErrUnsupported }
