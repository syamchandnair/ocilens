package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestResumePath(t *testing.T) {
	const prefix = "/acr/v1/team/app/_tags?"
	ok := map[string]string{
		"": prefix + "n=100&orderby=timedesc",
		prefix + "last=v1.2&n=100&orderby=timedesc": prefix + "last=v1.2&n=100&orderby=timedesc",
		prefix + "last=sha256%3Aabc&n=100":          prefix + "last=sha256%3Aabc&n=100",
		prefix + "orderby=timeasc&last=latest":      prefix + "last=latest&orderby=timeasc",
	}
	for in, want := range ok {
		got, err := resumePath(in, prefix, prefix+"n=100&orderby=timedesc")
		if err != nil || got != want {
			t.Errorf("resumePath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"/acr/v1/other/_tags?n=1",                     // another endpoint
		"https://evil.example/acr/v1/team/app/_tags?", // absolute URL
		prefix + "n=100&x=1",                          // unknown parameter
		prefix + "n=0",                                // out of range
		prefix + "orderby=name",                       // not allow-listed
		prefix + "last=%2F..%2Fx",                     // not a tag or digest
		prefix + "n=1&n=2",                            // repeated
		prefix + "last=a%0d%0aX:1",                    // control characters
	} {
		if got, err := resumePath(in, prefix, ""); err == nil {
			t.Errorf("resumePath(%q) accepted as %q", in, got)
		}
	}
}

func TestResolveStaysOnRegistry(t *testing.T) {
	base, _ := url.Parse("https://reg.example.io")
	c := NewClient(base, nil, nil)
	if u, err := c.resolve("/v2/a/b/tags/list?n=1"); err != nil || u != "https://reg.example.io/v2/a/b/tags/list?n=1" {
		t.Fatalf("resolve = %q, %v", u, err)
	}
	for _, p := range []string{"//evil.example/v2/", "@evil.example/v2/", "v2/", ".evil.example/v2/", ":8443/v2/"} {
		if u, err := c.resolve(p); err == nil {
			t.Errorf("resolve(%q) = %q, want error", p, u)
		}
	}
}

func TestTokenRealmKeepsQuery(t *testing.T) {
	var got url.Values
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Query()
		fmt.Fprint(w, `{"token":"t"}`)
	}))
	defer ts.Close()
	ch := Challenge{Scheme: "bearer", Realm: ts.URL + "/token?account=ci", Service: "reg", Scope: "repository:a:pull"}
	if _, _, err := (TokenAuth{}).Authorize(context.Background(), ts.Client(), ch); err != nil {
		t.Fatal(err)
	}
	if got.Get("account") != "ci" || got.Get("service") != "reg" || got.Get("scope") != "repository:a:pull" {
		t.Fatalf("token query %v", got)
	}
}

// sloppyRegistry ignores n and last on tags/list, rejects DELETE by tag and
// counts full listings.
type sloppyRegistry struct {
	mu       sync.Mutex
	tags     []string
	listings int
	honorN   bool // honour n (but still ignore last)
}

func (f *sloppyRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.HasSuffix(r.URL.Path, "/tags/list"):
		f.listings++
		tags := f.tags
		if n, _ := strconv.Atoi(r.URL.Query().Get("n")); f.honorN && n > 0 && n < len(tags) {
			tags = tags[:n]
		}
		json.NewEncoder(w).Encode(map[string]any{"tags": tags})
	case strings.Contains(r.URL.Path, "/manifests/") && r.Method == http.MethodHead:
		ref := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		w.Header().Set("Docker-Content-Digest", "sha256:"+ref) // every tag its own manifest
	case strings.Contains(r.URL.Path, "/manifests/sha256:") && r.Method == http.MethodDelete:
		w.WriteHeader(202)
	case strings.Contains(r.URL.Path, "/manifests/") && r.Method == http.MethodDelete:
		w.WriteHeader(405)
	default:
		w.WriteHeader(404)
	}
}

func newSloppy(t *testing.T, n int) (*OCI, *sloppyRegistry) {
	f := &sloppyRegistry{}
	for i := 0; i < n; i++ {
		f.tags = append(f.tags, fmt.Sprintf("t%03d", i))
	}
	ts := httptest.NewServer(f)
	t.Cleanup(ts.Close)
	u, _ := url.Parse(ts.URL)
	return NewOCI(Info{ID: "o"}, NewClient(u, ts.Client(), TokenAuth{})), f
}

func TestOCIPagingWhenRegistryIgnoresNAndLast(t *testing.T) {
	o, _ := newSloppy(t, 25)
	var names []string
	cursor := ""
	for i := 0; i < 20; i++ {
		pg, err := o.TagsPage(context.Background(), "a", cursor, 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range pg.Tags {
			names = append(names, x.Name)
		}
		if cursor = pg.Next; cursor == "" {
			break
		}
	}
	if len(names) != 25 || names[0] != "t000" || names[24] != "t024" {
		t.Fatalf("got %d tags: %v", len(names), names)
	}
}

func TestOCIUntagFallbackListsOncePerRequest(t *testing.T) {
	o, f := newSloppy(t, 30)
	ctx := WithTagMemo(context.Background())
	for _, tag := range []string{"t001", "t002", "t003"} {
		if err := o.DeleteTag(ctx, "a", tag); err != nil {
			t.Fatal(err)
		}
	}
	if f.listings != 1 {
		t.Fatalf("full tag listings: %d, want 1", f.listings)
	}
}

func TestGHCRDeleteFindsVersionBeyondPageBudget(t *testing.T) {
	old := PageBudget
	PageBudget = 0 // every versions() call stops after one page
	defer func() { PageBudget = old }()
	g, f := newTestGHCR(t)
	if err := g.DeleteManifest(context.Background(), "acme/api", "sha256:a"); err != nil { // on page 3
		t.Fatal(err)
	}
	if fmt.Sprint(f.deleted) != "[api/1]" {
		t.Fatalf("deleted %v", f.deleted)
	}
}

func TestOCIPagingFailsWhenRegistryIgnoresOnlyLast(t *testing.T) {
	o, f := newSloppy(t, 25)
	f.honorN = true
	pg, err := o.TagsPage(context.Background(), "a", "", 10)
	if err != nil || pg.Next != "t009" {
		t.Fatalf("first page: %+v %v", pg, err)
	}
	if _, err := o.TagsPage(context.Background(), "a", pg.Next, 10); err == nil {
		t.Fatal("a registry that cannot page past the first page must be reported, not treated as complete")
	}
}

func TestOCIPagingIgnoringBothEndsCleanlyOnExactMultiple(t *testing.T) {
	o, _ := newSloppy(t, 20)
	var n int
	cursor := ""
	for i := 0; i < 10; i++ {
		pg, err := o.TagsPage(context.Background(), "a", cursor, 10)
		if err != nil {
			t.Fatal(err)
		}
		n += len(pg.Tags)
		if cursor = pg.Next; cursor == "" {
			break
		}
	}
	if n != 20 {
		t.Fatalf("got %d tags, want 20", n)
	}
}

func TestOCIPagingIgnoringBothWithExactlyOnePage(t *testing.T) {
	o, _ := newSloppy(t, 10)
	pg, err := o.TagsPage(context.Background(), "a", "", 10)
	if err != nil || len(pg.Tags) != 10 || pg.Next == "" {
		t.Fatalf("first page: %+v %v", pg, err)
	}
	pg, err = o.TagsPage(context.Background(), "a", pg.Next, 10)
	if err != nil || len(pg.Tags) != 0 || pg.Next != "" {
		t.Fatalf("a complete list must end cleanly, not error: %+v %v", pg, err)
	}
}
