package registry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeGitHub serves the slice of the Packages API that the GHCR provider uses.
type fakeGitHub struct {
	mu       sync.Mutex
	versions map[string][]ghVersion // package name -> versions, newest first
	deleted  []string
	auth     string
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auth = r.Header.Get("Authorization")
	p := r.URL.EscapedPath()
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page == 0 {
		page = 1
	}
	link := func(more bool) {
		if more {
			q := r.URL.Query()
			q.Set("page", strconv.Itoa(page+1))
			w.Header().Set("Link", fmt.Sprintf(`<http://%s%s?%s>; rel="next"`, r.Host, r.URL.Path, q.Encode()))
		}
	}
	switch {
	case p == "/users/acme":
		fmt.Fprint(w, `{"login":"acme","type":"Organization"}`)
	case p == "/orgs/acme/packages":
		if r.URL.Query().Get("package_type") != "container" {
			w.WriteHeader(400)
			return
		}
		if page == 1 {
			link(true)
			fmt.Fprint(w, `[{"name":"api"}]`)
		} else {
			fmt.Fprint(w, `[{"name":"charts/web"}]`)
		}
	case strings.HasPrefix(p, "/orgs/acme/packages/container/"):
		rest := strings.TrimPrefix(p, "/orgs/acme/packages/container/")
		name, tail, _ := strings.Cut(rest, "/")
		name, _ = url.PathUnescape(name)
		vs, ok := f.versions[name]
		if !ok {
			w.WriteHeader(404)
			fmt.Fprint(w, `{"message":"Package not found."}`)
			return
		}
		if tail == "versions" && r.Method == http.MethodGet {
			const per = 2
			lo, hi := (page-1)*per, page*per
			if hi > len(vs) {
				hi = len(vs)
			}
			link(hi < len(vs))
			out := []string{}
			for _, v := range vs[lo:hi] {
				tags := `[]`
				if len(v.Metadata.Container.Tags) > 0 {
					tags = `["` + strings.Join(v.Metadata.Container.Tags, `","`) + `"]`
				}
				out = append(out, fmt.Sprintf(`{"id":%d,"name":%q,"created_at":"2026-01-0%dT00:00:00Z","updated_at":"2026-01-0%dT00:00:00Z","metadata":{"package_type":"container","container":{"tags":%s}}}`, v.ID, v.Name, v.ID, v.ID, tags))
			}
			fmt.Fprint(w, "["+strings.Join(out, ",")+"]")
			return
		}
		if id, ok := strings.CutPrefix(tail, "versions/"); ok && r.Method == http.MethodDelete {
			f.deleted = append(f.deleted, name+"/"+id)
			w.WriteHeader(204)
			return
		}
		w.WriteHeader(404)
	default:
		w.WriteHeader(404)
	}
}

func ver(id int64, digest string, tags ...string) ghVersion {
	v := ghVersion{ID: id, Name: digest}
	v.Metadata.Container.Tags = tags
	return v
}

func newTestGHCR(t *testing.T) (*GHCR, *fakeGitHub) {
	f := &fakeGitHub{versions: map[string][]ghVersion{
		"api":        {ver(5, "sha256:e", "v3", "latest"), ver(4, "sha256:d"), ver(3, "sha256:c", "v2"), ver(2, "sha256:b"), ver(1, "sha256:a", "v1")},
		"charts/web": {ver(1, "sha256:w", "0.1.0")},
	}}
	ts := httptest.NewServer(f)
	t.Cleanup(ts.Close)
	api, err := newGHAPI(ts.URL, ts.Client(), "pat-123")
	if err != nil {
		t.Fatal(err)
	}
	reg, _ := url.Parse(ts.URL) // registry side is unused by these tests
	return NewGHCR(Info{ID: "gh"}, NewClient(reg, ts.Client(), nil), api, "acme", nil), f
}

func TestGHCRRepositoriesAndListings(t *testing.T) {
	g, f := newTestGHCR(t)
	ctx := context.Background()
	if c := g.Info().Capabilities; !c.TagTimestamps || !c.ManifestListing || c.DeleteTagOnly {
		t.Fatalf("capabilities: %+v", c)
	}
	repos, err := g.Repositories(ctx)
	if err != nil || fmt.Sprint(repos) != "[acme/api acme/charts/web]" {
		t.Fatalf("repos %v %v", repos, err)
	}
	if f.auth != "Bearer pat-123" {
		t.Fatalf("auth header %q", f.auth)
	}

	// Tags come from versions, page by page, with timestamps; untagged versions add none.
	var tags []string
	cursor := ""
	for i := 0; i < 10; i++ {
		pg, err := g.TagsPage(ctx, "acme/api", cursor, 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range pg.Tags {
			if x.UpdatedAt == nil || x.Digest == "" {
				t.Fatalf("tag without time or digest: %+v", x)
			}
			tags = append(tags, x.Name+"="+x.Digest[7:])
		}
		if cursor = pg.Next; cursor == "" {
			break
		}
	}
	if fmt.Sprint(tags) != "[v3=e latest=e v2=c v1=a]" {
		t.Fatalf("tags %v", tags)
	}

	ms, err := g.Manifests(ctx, "acme/api")
	if err != nil || len(ms) != 5 || len(ms[1].Tags) != 0 || ms[1].Tags == nil {
		t.Fatalf("manifests %+v %v", ms, err)
	}
	if _, err := g.TagsPage(ctx, "acme/api", "../x", 10); err == nil {
		t.Fatal("bad cursor must fail")
	}
	if _, err := g.TagsPage(ctx, "other/api", "", 10); err == nil {
		t.Fatal("repository of another owner must fail")
	}
	if pg, err := g.TagsPage(ctx, "acme/charts/web", "", 10); err != nil || len(pg.Tags) != 1 {
		t.Fatalf("nested package name: %+v %v", pg, err)
	}
}

func TestGHCRDeletes(t *testing.T) {
	g, f := newTestGHCR(t)
	ctx := context.Background()
	// The id is not cached yet: the provider scans the versions to find it.
	if err := g.DeleteManifest(ctx, "acme/api", "sha256:b"); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(f.deleted) != "[api/2]" {
		t.Fatalf("deleted %v", f.deleted)
	}
	var ae *APIError
	if err := g.DeleteManifest(ctx, "acme/api", "sha256:zzz"); !errors.As(err, &ae) || ae.Status != 404 {
		t.Fatalf("unknown digest: %v", err)
	}
	if err := g.DeleteTag(ctx, "acme/api", "v1"); !errors.As(err, &ae) || ae.Status != 405 {
		t.Fatalf("tag delete must be refused: %v", err)
	}
}

func TestGHCRWithoutAPI(t *testing.T) {
	reg, _ := url.Parse("http://127.0.0.1:1")
	g := NewGHCR(Info{ID: "gh"}, NewClient(reg, http.DefaultClient, nil), nil, "", []string{"b/x", "a/y"})
	if c := g.Info().Capabilities; c.ManifestListing || c.TagTimestamps {
		t.Fatalf("no API means plain OCI capabilities: %+v", c)
	}
	repos, _ := g.Repositories(context.Background())
	if fmt.Sprint(repos) != "[a/y b/x]" {
		t.Fatalf("static repos %v", repos)
	}
	if err := g.DeleteManifest(context.Background(), "a/y", "sha256:a"); err == nil {
		t.Fatal("delete without API must fail")
	}
}
