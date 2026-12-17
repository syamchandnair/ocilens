package server_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"

	"ocilens/internal/config"
	"ocilens/internal/registry"
	"ocilens/internal/server"
)

type fakeTag struct {
	name, digest string
	created      time.Time
	locked       bool
}

// fakeACR implements the slice of ACR the app uses, incl. Entra token exchange.
type fakeACR struct {
	mu        sync.Mutex
	repos     map[string][]*fakeTag
	throttled bool // first _tags call returns 429
	exchanges int
	deleted   []string
	perPage   int                 // >0: paginate _tags with Link headers
	delay     time.Duration       // per _tags list page
	listCalls int                 // number of full-list _tags GETs
	index     map[string][]string // image index digest -> platform manifest digests
	untagged  map[string][]string // repo -> untagged manifest digests
	noMedia   bool                // manifest listing omits mediaType (like GHCR)
	indexGets int                 // GETs of image index manifests
	manDelay  time.Duration       // per _manifests list page
	base      string              // the fake's URL
}

func jwt(exp time.Time) string {
	p, _ := json.Marshal(map[string]any{"exp": exp.Unix()})
	return "h." + base64.RawURLEncoding.EncodeToString(p) + ".s"
}

func (f *fakeACR) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	host := r.Host
	js := func(v any) { w.Header().Set("Content-Type", "application/json"); json.NewEncoder(w).Encode(v) }
	switch {
	case r.URL.Path == "/oauth2/exchange":
		r.ParseForm()
		if r.PostForm.Get("access_token") != "aad-token" || r.PostForm.Get("grant_type") != "access_token" {
			http.Error(w, `{"errors":[{"code":"UNAUTHORIZED","message":"bad aad"}]}`, 401)
			return
		}
		f.exchanges++
		js(map[string]string{"refresh_token": jwt(time.Now().Add(time.Hour))})
		return
	case r.URL.Path == "/oauth2/token":
		r.ParseForm()
		if r.PostForm.Get("grant_type") != "refresh_token" || r.PostForm.Get("refresh_token") == "" {
			http.Error(w, "bad", 401)
			return
		}
		js(map[string]string{"access_token": "acc-" + jwt(time.Now().Add(time.Hour)) + "|" + r.PostForm.Get("scope")})
		return
	}
	if a := r.Header.Get("Authorization"); !strings.HasPrefix(a, "Bearer acc-") {
		w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="http://%s/oauth2/token",service="%s",scope="repository:x:*"`, host, host))
		w.WriteHeader(401)
		return
	}
	path := r.URL.Path
	switch {
	case path == "/v2/":
		w.WriteHeader(200)
	case path == "/acr/v1/_catalog" || path == "/v2/_catalog":
		var names []string
		for n := range f.repos {
			names = append(names, n)
		}
		sortStrings(names)
		last := r.URL.Query().Get("last")
		var page []string
		for _, n := range names {
			if n > last {
				page = append(page, n)
			}
		}
		if len(page) > 2 { // force Link pagination
			page = page[:2]
			w.Header().Set("Link", fmt.Sprintf(`<%s?last=%s&n=2>; rel="next"`, path, url.QueryEscape(page[1])))
		}
		js(map[string]any{"repositories": page})
	case strings.HasPrefix(path, "/acr/v1/") && strings.Contains(path, "/_tags"):
		repo, tag, _ := strings.Cut(strings.TrimPrefix(path, "/acr/v1/"), "/_tags")
		tag = strings.TrimPrefix(tag, "/")
		ts := f.repos[repo]
		switch r.Method {
		case http.MethodGet:
			if tag != "" { // single-tag lookup
				for _, x := range ts {
					if x.name == tag {
						js(map[string]any{"tag": map[string]any{"name": x.name, "digest": x.digest, "createdTime": x.created, "lastUpdateTime": x.created,
							"changeableAttributes": map[string]bool{"deleteEnabled": !x.locked, "writeEnabled": !x.locked}}})
						return
					}
				}
				w.WriteHeader(404)
				return
			}
			f.listCalls++
			if f.delay > 0 {
				time.Sleep(f.delay)
			}
			if f.throttled {
				f.throttled = false
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(429)
				return
			}
			start, end := 0, len(ts)
			if last := r.URL.Query().Get("last"); last != "" {
				for i, x := range ts {
					if x.name == last {
						start = i + 1
					}
				}
			}
			if f.perPage > 0 && start+f.perPage < end {
				end = start + f.perPage
				w.Header().Set("Link", fmt.Sprintf(`</acr/v1/%s/_tags?last=%s&n=100&orderby=timedesc>; rel="next"`, repo, url.QueryEscape(ts[end-1].name)))
			}
			var out []map[string]any
			for _, t := range ts[start:end] {
				out = append(out, map[string]any{"name": t.name, "digest": t.digest, "createdTime": t.created, "lastUpdateTime": t.created,
					"changeableAttributes": map[string]bool{"deleteEnabled": !t.locked, "writeEnabled": !t.locked}})
			}
			js(map[string]any{"imageName": repo, "tags": out})
		case http.MethodDelete:
			for i, t := range ts {
				if t.name == tag {
					if t.locked {
						http.Error(w, `{"errors":[{"code":"DENIED","message":"locked"}]}`, 405)
						return
					}
					f.repos[repo] = append(ts[:i:i], ts[i+1:]...)
					f.deleted = append(f.deleted, repo+":"+tag)
					w.WriteHeader(202)
					return
				}
			}
			w.WriteHeader(404)
		case http.MethodPatch:
			var b struct{ Value struct{ DeleteEnabled bool } }
			json.NewDecoder(r.Body).Decode(&b)
			for _, t := range ts {
				if t.name == tag {
					t.locked = !b.Value.DeleteEnabled
				}
			}
			w.WriteHeader(200)
		}
	case strings.HasPrefix(path, "/acr/v1/") && strings.Contains(path, "/_manifests/"):
		repo, dg, _ := strings.Cut(strings.TrimPrefix(path, "/acr/v1/"), "/_manifests/")
		var tags []string
		for _, x := range f.repos[repo] {
			if x.digest == dg {
				tags = append(tags, x.name)
			}
		}
		if tags == nil {
			w.WriteHeader(404)
			return
		}
		js(map[string]any{"manifest": map[string]any{"digest": dg, "tags": tags, "changeableAttributes": map[string]bool{"deleteEnabled": true, "writeEnabled": true}}})
	case strings.HasPrefix(path, "/v2/") && strings.HasSuffix(path, "/tags/list"):
		repo := strings.TrimSuffix(strings.TrimPrefix(path, "/v2/"), "/tags/list")
		var names []string
		for _, t := range f.repos[repo] {
			names = append(names, t.name)
		}
		sortStrings(names)
		js(map[string]any{"name": repo, "tags": names})
	case strings.HasPrefix(path, "/acr/v1/") && strings.HasSuffix(path, "/_manifests"):
		if f.manDelay > 0 {
			time.Sleep(f.manDelay)
		}
		repo := strings.TrimSuffix(strings.TrimPrefix(path, "/acr/v1/"), "/_manifests")
		seen := map[string]bool{}
		var out []map[string]any
		for _, t := range f.repos[repo] {
			if seen[t.digest] {
				continue
			}
			seen[t.digest] = true
			var tags []string
			for _, u := range f.repos[repo] {
				if u.digest == t.digest {
					tags = append(tags, u.name)
				}
			}
			mt := "application/vnd.oci.image.manifest.v1+json"
			if f.index[t.digest] != nil {
				mt = "application/vnd.oci.image.index.v1+json"
			}
			if f.noMedia {
				mt = ""
			}
			out = append(out, map[string]any{"digest": t.digest, "imageSize": 1000, "architecture": "amd64", "os": "linux", "tags": tags,
				"mediaType": mt, "createdTime": t.created})
		}
		for _, d := range f.untagged[repo] {
			mt := "application/vnd.oci.image.manifest.v1+json"
			if f.noMedia {
				mt = ""
			}
			out = append(out, map[string]any{"digest": d, "tags": []string{}, "mediaType": mt})
		}
		js(map[string]any{"manifests": out})
	case r.Method == http.MethodHead && strings.HasPrefix(path, "/v2/") && strings.Contains(path, "/manifests/"):
		repo, dg, _ := strings.Cut(strings.TrimPrefix(path, "/v2/"), "/manifests/")
		for _, t := range f.repos[repo] { // a tag reference resolves to its digest
			if t.name == dg {
				dg = t.digest
			}
		}
		w.Header().Set("Docker-Content-Digest", dg)
		if f.index[dg] != nil {
			w.Header().Set("Content-Type", "application/vnd.oci.image.index.v1+json")
		} else {
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
		}
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/v2/") && strings.Contains(path, "/manifests/"):
		dg := path[strings.LastIndex(path, "/")+1:]
		children, ok := f.index[dg]
		if !ok {
			w.WriteHeader(404)
			return
		}
		f.indexGets++
		var ms []map[string]any
		for _, c := range children {
			ms = append(ms, map[string]any{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": c, "size": 500})
		}
		w.Header().Set("Docker-Content-Digest", dg)
		js(map[string]any{"schemaVersion": 2, "mediaType": "application/vnd.oci.image.index.v1+json", "manifests": ms})
	case r.Method == http.MethodDelete && strings.Contains(path, "/manifests/"):
		repo, dg, _ := strings.Cut(strings.TrimPrefix(path, "/v2/"), "/manifests/")
		var keep []*fakeTag
		for _, t := range f.repos[repo] {
			if t.digest != dg {
				keep = append(keep, t)
			}
		}
		f.repos[repo] = keep
		f.deleted = append(f.deleted, repo+"@"+dg)
		w.WriteHeader(202)
	case strings.HasPrefix(path, "/acr/v1/") && r.Method == http.MethodGet && !strings.Contains(strings.TrimPrefix(path, "/acr/v1/"), "/_"):
		repo := strings.TrimPrefix(path, "/acr/v1/")
		ts, ok := f.repos[repo]
		if !ok {
			w.WriteHeader(404)
			return
		}
		digests := map[string]bool{}
		var newest time.Time
		for _, x := range ts {
			digests[x.digest] = true
			if x.created.After(newest) {
				newest = x.created
			}
		}
		js(map[string]any{"imageName": repo, "tagCount": len(ts), "manifestCount": len(digests), "createdTime": newest, "lastUpdateTime": newest})
	default:
		http.NotFound(w, r)
	}
}

func sortStrings(s []string) {
	for i := range s {
		for j := i + 1; j < len(s); j++ {
			if s[j] < s[i] {
				s[i], s[j] = s[j], s[i]
			}
		}
	}
}

type fakeCred struct{}

func (fakeCred) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "aad-token", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

func dg(c byte) string { return "sha256:" + strings.Repeat(string(c), 64) }

type env struct {
	f  *fakeACR
	ts *httptest.Server
}

func setup(t *testing.T, allowDelete, requireConfirm bool) env {
	t.Helper()
	now := time.Now()
	f := &fakeACR{repos: map[string][]*fakeTag{
		"platform/api":  {{"v3", dg('c'), now.Add(-1 * time.Hour), false}, {"v2", dg('b'), now.Add(-48 * time.Hour), false}, {"v1", dg('a'), now.Add(-96 * time.Hour), true}, {"v2-alias", dg('b'), now.Add(-48 * time.Hour), false}},
		"platform/web":  {{"latest", dg('d'), now, false}},
		"tools/cli":     {{"1.0", dg('e'), now, false}},
		"standalone":    {{"x", dg('f'), now, false}},
		"platform/jobs": {{"j", dg('1'), now, false}},
	}, throttled: true}
	up := httptest.NewServer(f)
	t.Cleanup(up.Close)
	f.base = up.URL
	u, _ := url.Parse(up.URL)
	c := registry.NewClient(u, up.Client(), &registry.EntraAuth{Cred: fakeCred{}, Audience: "https://containerregistry.azure.net"})
	p := registry.NewACR(registry.Info{ID: "prod", Name: "Prod", Host: u.Host}, c)
	cfg := &config.Config{Server: config.Server{CacheTTL: time.Second, Title: "t"}, Auth: config.Auth{Mode: "none"},
		Registries: []config.Registry{{ID: "prod", AllowDelete: allowDelete, RequireConfirm: requireConfirm}}}
	s := httptest.NewServer(server.New(cfg, map[string]registry.Provider{"prod": p}).Handler())
	t.Cleanup(s.Close)
	return env{f, s}
}

func call(t *testing.T, method, u string, body any) (int, map[string]any) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, u, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestTreeTagsAndEntraAuth(t *testing.T) {
	e := setup(t, true, false)
	code, out := call(t, "GET", e.ts.URL+"/api/v1/registries/prod/tree", nil)
	if code != 200 || out["total"].(float64) != 5 { // 5 repos needs 3 catalog pages (Link pagination)
		t.Fatalf("tree: %d %v", code, out)
	}
	tree := out["tree"].(map[string]any)
	var names []string
	for _, c := range tree["children"].([]any) {
		names = append(names, c.(map[string]any)["name"].(string))
	}
	if strings.Join(names, ",") != "platform,standalone,tools" {
		t.Fatalf("folders: %v", names)
	}
	// first _tags call is throttled with 429; client must retry transparently
	code, out = call(t, "GET", e.ts.URL+"/api/v1/registries/prod/repositories/platform/api/tags?limit=1000", nil)
	if code != 200 || len(out["tags"].([]any)) != 4 || out["nextCursor"] != nil {
		t.Fatalf("tags: %d %v", code, out)
	}
	var sawLocked bool
	for _, x := range out["tags"].([]any) {
		m := x.(map[string]any)
		if m["name"] == "v1" && m["locked"] == true {
			sawLocked = true
		}
	}
	if !sawLocked {
		t.Fatalf("lock state missing: %v", out)
	}
	if e.f.exchanges != 1 {
		t.Fatalf("expected the AAD->ACR exchange to be cached across scopes, got %d", e.f.exchanges)
	}
}

func TestBulkDeleteGuardrails(t *testing.T) {
	e := setup(t, true, false)
	u := e.ts.URL + "/api/v1/registries/prod/repositories/platform/api/bulk-delete"
	// dry run of a manifest delete flags the alias tag that would vanish too
	_, out := call(t, "POST", u, map[string]any{"dryRun": true, "items": []map[string]string{{"tag": "v2", "mode": "manifest"}}})
	r0 := out["results"].([]any)[0].(map[string]any)
	if r0["status"] != "planned" || fmt.Sprint(r0["collateralTags"]) != "[v2-alias]" {
		t.Fatalf("dry run: %v", r0)
	}
	if len(e.f.deleted) != 0 {
		t.Fatal("dry run must not delete")
	}
	// real run: locked tag skipped, v3 untagged
	_, out = call(t, "POST", u, map[string]any{"items": []map[string]string{{"tag": "v1"}, {"tag": "v3"}, {"tag": "ghost"}}})
	sum := out["summary"].(map[string]any)
	if sum["ok"] != 1.0 || sum["skipped"] != 2.0 {
		t.Fatalf("summary: %v", sum)
	}
	if fmt.Sprint(e.f.deleted) != "[platform/api:v3]" {
		t.Fatalf("deleted: %v", e.f.deleted)
	}
	// path-injection attempts are rejected before reaching the registry
	code, _ := call(t, "POST", u, map[string]any{"items": []map[string]string{{"tag": "../../x"}}})
	if code != 400 {
		t.Fatalf("expected 400, got %d", code)
	}
}

func TestReadOnlyAndConfirm(t *testing.T) {
	ro := setup(t, false, false)
	code, _ := call(t, "DELETE", ro.ts.URL+"/api/v1/registries/prod/repositories/platform/web/tags/latest", nil)
	if code != 403 || len(ro.f.deleted) != 0 {
		t.Fatalf("read-only registry must refuse deletes, got %d", code)
	}
	code, _ = call(t, "POST", ro.ts.URL+"/api/v1/registries/prod/repositories/platform/web/lock", map[string]any{"locked": true, "items": []map[string]string{{"tag": "latest"}}})
	if code != 403 {
		t.Fatalf("read-only must refuse lock, got %d", code)
	}
	cf := setup(t, true, true)
	base := cf.ts.URL + "/api/v1/registries/prod/repositories/platform/web/tags/latest"
	if code, _ := call(t, "DELETE", base, nil); code != 400 {
		t.Fatalf("missing confirm should be 400, got %d", code)
	}
	if code, _ := call(t, "DELETE", base+"?confirm=platform/web", nil); code != 200 {
		t.Fatalf("confirmed delete should pass, got %d", code)
	}
}

func TestLockToggle(t *testing.T) {
	e := setup(t, true, false)
	b := e.ts.URL + "/api/v1/registries/prod/repositories/platform/web/"
	call(t, "POST", b+"lock", map[string]any{"locked": true, "items": []map[string]string{{"tag": "latest"}}})
	_, out := call(t, "POST", b+"bulk-delete", map[string]any{"items": []map[string]string{{"tag": "latest"}}})
	if out["summary"].(map[string]any)["skipped"] != 1.0 {
		t.Fatalf("locked tag must be skipped: %v", out)
	}
}

func TestBasePathAndSearch(t *testing.T) {
	e := setup(t, false, false)
	code, out := call(t, "GET", e.ts.URL+"/api/v1/search?q=platform", nil)
	if code != 200 || len(out["hits"].([]any)) != 3 {
		t.Fatalf("search: %d %v", code, out)
	}
	resp, _ := http.Get(e.ts.URL + "/healthz")
	if resp.StatusCode != 200 {
		t.Fatal("healthz")
	}
	resp, _ = http.Get(e.ts.URL + "/readyz")
	if resp.StatusCode != 200 {
		t.Fatalf("readyz %d", resp.StatusCode)
	}
}

func TestBasePathAndCSRF(t *testing.T) {
	cfg := &config.Config{Server: config.Server{BasePath: "/ocilens", CacheTTL: time.Second, Title: "t"}, Auth: config.Auth{Mode: "none"},
		Registries: []config.Registry{{ID: "r", AllowDelete: true}}}
	f := &fakeACR{repos: map[string][]*fakeTag{}}
	up := httptest.NewServer(f)
	defer up.Close()
	u, _ := url.Parse(up.URL)
	p := registry.NewACR(registry.Info{ID: "r"}, registry.NewClient(u, up.Client(), nil))
	s := httptest.NewServer(server.New(cfg, map[string]registry.Provider{"r": p}).Handler())
	defer s.Close()

	get := func(path string, hdr map[string]string) (int, string) {
		req, _ := http.NewRequest("GET", s.URL+path, nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if c, b := get("/ocilens/", nil); c != 200 || !strings.Contains(b, `<base href="/ocilens/">`) {
		t.Fatalf("base injection: %d %s", c, b)
	}
	if c, b := get("/ocilens/", map[string]string{"X-Forwarded-Prefix": "/team/tools"}); c != 200 || !strings.Contains(b, `<base href="/team/tools/">`) {
		t.Fatalf("X-Forwarded-Prefix: %s", b)
	}
	if _, b := get("/ocilens/", map[string]string{"X-Forwarded-Prefix": `/"><script>alert(1)</script>`}); strings.Contains(b, "<script>alert") {
		t.Fatal("unsafe forwarded prefix must be ignored")
	}
	if c, _ := get("/api/v1/config/ui", nil); c != 404 {
		t.Fatalf("API must only exist under base path, got %d", c)
	}
	if c, _ := get("/ocilens/api/v1/config/ui", nil); c != 200 {
		t.Fatal("api under base path")
	}
	// cross-origin mutation is rejected
	req, _ := http.NewRequest("POST", s.URL+"/ocilens/api/v1/registries/r/repositories/a/lock", strings.NewReader(`{}`))
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Content-Type", "application/json")
	resp, _ := http.DefaultClient.Do(req)
	if resp.StatusCode != 403 {
		t.Fatalf("CSRF: got %d", resp.StatusCode)
	}
	// non-JSON content type is rejected (blocks form-post CSRF)
	req, _ = http.NewRequest("POST", s.URL+"/ocilens/api/v1/registries/r/repositories/a/lock", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "text/plain")
	resp, _ = http.DefaultClient.Do(req)
	if resp.StatusCode != 415 {
		t.Fatalf("content-type: got %d", resp.StatusCode)
	}
}

func collect(t *testing.T, e env, repo string, limit int) (pages int, names []string) {
	t.Helper()
	cursor := ""
	for i := 0; i < 100; i++ {
		u := e.ts.URL + "/api/v1/registries/prod/repositories/" + repo + "/tags?limit=" + fmt.Sprint(limit)
		if cursor != "" {
			u += "&cursor=" + url.QueryEscape(cursor)
		}
		code, out := call(t, "GET", u, nil)
		if code != 200 {
			t.Fatalf("page: %d %v", code, out)
		}
		pages++
		for _, x := range out["tags"].([]any) {
			names = append(names, x.(map[string]any)["name"].(string))
		}
		next, _ := out["nextCursor"].(string)
		if next == "" {
			return
		}
		cursor = next
	}
	t.Fatal("cursor never ended")
	return
}

func bigRepo(f *fakeACR, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := 0; i < n; i++ {
		f.repos["big"] = append(f.repos["big"], &fakeTag{fmt.Sprintf("t%03d", i), dg(byte('a' + i%6)), time.Now(), false})
	}
}

func TestPagedTagsFollowCursor(t *testing.T) {
	e := setup(t, false, false)
	e.f.perPage = 2
	pages, names := collect(t, e, "platform/api", 2)
	if pages < 2 || len(names) != 4 {
		t.Fatalf("pages=%d names=%v", pages, names)
	}
}

// A slow upstream with many pages must not make one request run long: the
// server returns what it has plus a cursor once PageBudget is spent.
func TestPageBudgetBoundsRequestTime(t *testing.T) {
	old := registry.PageBudget
	registry.PageBudget = 150 * time.Millisecond
	defer func() { registry.PageBudget = old }()
	e := setup(t, false, false)
	e.f.perPage, e.f.delay = 2, 60*time.Millisecond
	bigRepo(e.f, 30)

	start := time.Now()
	_, out := call(t, "GET", e.ts.URL+"/api/v1/registries/prod/repositories/big/tags?limit=1000", nil)
	took := time.Since(start)
	got, next := len(out["tags"].([]any)), out["nextCursor"]
	if next == nil || got >= 30 || got == 0 {
		t.Fatalf("expected a partial page with a cursor, got %d tags next=%v", got, next)
	}
	if took > 900*time.Millisecond {
		t.Fatalf("a single page took %v; budget not enforced", took)
	}
	_, names := collect(t, e, "big", 1000)
	if len(names) != 30 {
		t.Fatalf("following cursors should reach all 30 tags, got %d", len(names))
	}
}

func TestInvalidCursorRejected(t *testing.T) {
	e := setup(t, false, false)
	for _, c := range []string{"/etc/passwd", "/acr/v1/other/_tags?n=1", "x y"} {
		code, _ := call(t, "GET", e.ts.URL+"/api/v1/registries/prod/repositories/platform/api/tags?cursor="+url.QueryEscape(c), nil)
		if code != 400 {
			t.Errorf("cursor %q: expected 400, got %d", c, code)
		}
	}
}

// Delete pre-checks must use single-item lookups, never list the repository.
func TestDeletePrecheckDoesNotListRepo(t *testing.T) {
	e := setup(t, true, false)
	bigRepo(e.f, 30)
	e.f.mu.Lock()
	e.f.listCalls = 0
	e.f.mu.Unlock()
	_, out := call(t, "POST", e.ts.URL+"/api/v1/registries/prod/repositories/big/bulk-delete",
		map[string]any{"dryRun": true, "items": []map[string]string{{"tag": "t000", "mode": "manifest"}, {"tag": "t001"}}})
	r0 := out["results"].([]any)[0].(map[string]any)
	if r0["status"] != "planned" || len(r0["collateralTags"].([]any)) == 0 {
		t.Fatalf("dry run: %v", out)
	}
	if e.f.listCalls != 0 {
		t.Fatalf("delete pre-check listed the repository %d time(s)", e.f.listCalls)
	}
}

func waitStats(t *testing.T, base string) map[string]any {
	t.Helper()
	for i := 0; i < 100; i++ {
		_, out := call(t, "GET", base+"/api/v1/stats", nil)
		if out["totals"].(map[string]any)["collecting"].(float64) == 0 {
			return out
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatal("stats never finished")
	return nil
}

func TestDashboardStatsAcrossRegistries(t *testing.T) {
	now := time.Now()
	f := &fakeACR{repos: map[string][]*fakeTag{
		"platform/api":   {{"v3", dg('c'), now.Add(-time.Hour), false}, {"v2", dg('b'), now.Add(-48 * time.Hour), false}, {"v2-alias", dg('b'), now.Add(-48 * time.Hour), false}},
		"platform/web":   {{"latest", dg('d'), now.Add(-10 * 24 * time.Hour), false}},
		"legacy/tool":    {{"1.0", dg('e'), now.Add(-400 * 24 * time.Hour), false}, {"0.9", dg('f'), now.Add(-500 * 24 * time.Hour), false}},
		"legacy/ancient": {{"x", dg('1'), now.Add(-900 * 24 * time.Hour), false}},
	}}
	up := httptest.NewServer(f)
	defer up.Close()
	u, _ := url.Parse(up.URL)
	auth := &registry.EntraAuth{Cred: fakeCred{}, Audience: "https://containerregistry.azure.net"}
	acr := registry.NewACR(registry.Info{ID: "prod", Name: "Prod", Host: u.Host}, registry.NewClient(u, up.Client(), auth))
	plain := registry.NewOCI(registry.Info{ID: "plain", Name: "Plain", Host: u.Host}, registry.NewClient(u, up.Client(), auth))
	cfg := &config.Config{Server: config.Server{CacheTTL: time.Second, Stats: "auto", StatsTTL: time.Hour, StatsWorkers: 3},
		Auth: config.Auth{Mode: "none"}, Registries: []config.Registry{{ID: "prod", AllowDelete: true}, {ID: "plain"}}}
	s := httptest.NewServer(server.New(cfg, map[string]registry.Provider{"prod": acr, "plain": plain}).Handler())
	defer s.Close()

	out := waitStats(t, s.URL)
	tot := out["totals"].(map[string]any)
	// ACR: 4 repos, 7 tags, 6 manifests (v2/v2-alias share one); OCI contributes repos only.
	if tot["registries"] != 2.0 || tot["writable"] != 1.0 || tot["repos"] != 8.0 || tot["tags"] != 7.0 || tot["manifests"] != 6.0 || tot["staleRepos"] != 2.0 {
		t.Fatalf("totals: %v", tot)
	}
	regs := out["registries"].([]any)
	prod, pl := regs[0].(map[string]any), regs[1].(map[string]any)
	if prod["state"] != "done" || prod["detail"] != true || pl["state"] != "done" || pl["detail"] != false || pl["repos"] != 4.0 {
		t.Fatalf("registries: %v %v", prod, pl)
	}
	pm := prod["map"].([]any)
	if len(pm) != 4 || pm[0].(map[string]any)["r"] != "platform/api" || pm[0].(map[string]any)["t"] != 3.0 || pm[0].(map[string]any)["a"] != 0.0 || prod["mapOthers"] != 0.0 {
		t.Fatalf("fleet map data: %v", pm)
	}
	age := tot["age"].([]any) // <7d, 7-30d, 30-90d, 90-180d, 180-365d, >1y
	// prod only (plain OCI has no timestamps): api <7d, web 7-30d, legacy/tool and legacy/ancient >1y
	if fmt.Sprint(age) != "[1 1 0 0 0 2]" {
		t.Fatalf("age buckets: %v", age)
	}
	if top := out["top"].([]any); top[0].(map[string]any)["repo"] != "platform/api" || top[0].(map[string]any)["tags"] != 3.0 {
		t.Fatalf("top: %v", top)
	}
	if st := out["stale"].([]any); st[0].(map[string]any)["repo"] != "legacy/ancient" {
		t.Fatalf("stale list must start with the oldest repo: %v", st)
	}
	if rec := out["recent"].([]any); rec[0].(map[string]any)["repo"] != "platform/api" {
		t.Fatalf("recent: %v", rec)
	}

	// A mutation marks the registry dirty; after the cooldown logic a forced refresh recollects.
	code, _ := call(t, "POST", s.URL+"/api/v1/stats/refresh", map[string]string{"registry": "nope"})
	if code != 404 {
		t.Fatalf("unknown registry: %d", code)
	}
	code, _ = call(t, "POST", s.URL+"/api/v1/stats/refresh", map[string]string{"registry": "prod"})
	if code != 200 {
		t.Fatalf("refresh: %d", code)
	}
	waitStats(t, s.URL)
}

func TestStatsErrorWhenEveryRepoFails(t *testing.T) {
	f := &fakeACR{repos: map[string][]*fakeTag{"a": {{"v", dg('a'), time.Now(), false}}}}
	up := httptest.NewServer(f)
	defer up.Close()
	u, _ := url.Parse(up.URL)
	// credential the fake rejects at /oauth2/exchange: every upstream call fails
	bad := &registry.EntraAuth{Cred: badCred{}, Audience: "https://containerregistry.azure.net"}
	p := registry.NewACR(registry.Info{ID: "r", Name: "R", Host: u.Host}, registry.NewClient(u, up.Client(), bad))
	cfg := &config.Config{Server: config.Server{CacheTTL: time.Second, Stats: "auto", StatsTTL: time.Hour, StatsWorkers: 2}, Auth: config.Auth{Mode: "none"}, Registries: []config.Registry{{ID: "r"}}}
	s := httptest.NewServer(server.New(cfg, map[string]registry.Provider{"r": p}).Handler())
	defer s.Close()
	out := waitStats(t, s.URL)
	r0 := out["registries"].([]any)[0].(map[string]any)
	if r0["state"] != "error" || r0["error"] == "" {
		t.Fatalf("expected a clear error state, got %v", r0)
	}
}

type badCred struct{}

func (badCred) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "wrong", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

func TestStatsManualModeDoesNotAutoCollect(t *testing.T) {
	f := &fakeACR{repos: map[string][]*fakeTag{"a": {{"v", dg('a'), time.Now(), false}}}}
	up := httptest.NewServer(f)
	defer up.Close()
	u, _ := url.Parse(up.URL)
	p := registry.NewACR(registry.Info{ID: "r", Name: "R", Host: u.Host}, registry.NewClient(u, up.Client(), &registry.EntraAuth{Cred: fakeCred{}, Audience: "https://containerregistry.azure.net"}))
	cfg := &config.Config{Server: config.Server{CacheTTL: time.Second, Stats: "manual", StatsTTL: time.Hour, StatsWorkers: 2}, Auth: config.Auth{Mode: "none"}, Registries: []config.Registry{{ID: "r"}}}
	s := httptest.NewServer(server.New(cfg, map[string]registry.Provider{"r": p}).Handler())
	defer s.Close()
	_, out := call(t, "GET", s.URL+"/api/v1/stats", nil)
	time.Sleep(100 * time.Millisecond)
	_, out = call(t, "GET", s.URL+"/api/v1/stats", nil)
	if out["registries"].([]any)[0].(map[string]any)["state"] != "idle" {
		t.Fatalf("manual mode must not collect on view: %v", out)
	}
	call(t, "POST", s.URL+"/api/v1/stats/refresh", nil)
	out = waitStats(t, s.URL)
	if out["registries"].([]any)[0].(map[string]any)["state"] != "done" {
		t.Fatalf("manual refresh: %v", out)
	}
}

func TestTagCounts(t *testing.T) {
	e := setup(t, true, false)
	u := e.ts.URL + "/api/v1/registries/prod/tag-counts?repo=platform/api&repo=platform/web&repo=nope/missing"
	code, out := call(t, "GET", u, nil)
	if code != 200 || out["supported"] != true {
		t.Fatalf("counts: %d %v", code, out)
	}
	c := out["counts"].(map[string]any)
	if c["platform/api"] != 4.0 || c["platform/web"] != 1.0 || out["failed"] != 1.0 {
		t.Fatalf("counts: %v", out)
	}
	if code, _ := call(t, "GET", e.ts.URL+"/api/v1/registries/prod/tag-counts?repo=..%2Fx", nil); code != 400 {
		t.Fatalf("invalid repo: %d", code)
	}
}

func TestReadyzHidesUpstreamErrors(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "tenant 0000-secret-detail is not allowed", http.StatusForbidden)
	}))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	cfg := &config.Config{Server: config.Server{CacheTTL: time.Second, Title: "t"}, Auth: config.Auth{Mode: "basic"},
		Registries: []config.Registry{{ID: "r"}}}
	cfg.Auth.Basic.Username, cfg.Auth.Basic.Password = "u", "p"
	p := registry.NewOCI(registry.Info{ID: "r"}, registry.NewClient(u, up.Client(), nil))
	s := httptest.NewServer(server.New(cfg, map[string]registry.Provider{"r": p}).Handler())
	defer s.Close()
	resp, err := http.Get(s.URL + "/readyz") // unauthenticated by design
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 503 || strings.Contains(string(b), "secret") || !strings.Contains(string(b), `"r":"unreachable"`) {
		t.Fatalf("readyz %d %s", resp.StatusCode, b)
	}
}

func TestManifestDeleteOncePerDigest(t *testing.T) {
	e := setup(t, true, false)
	// v2 and v2-alias share one manifest: both selected, one delete, both ok.
	code, out := call(t, "POST", e.ts.URL+"/api/v1/registries/prod/repositories/platform/api/bulk-delete",
		map[string]any{"items": []map[string]string{{"tag": "v2", "mode": "manifest"}, {"tag": "v2-alias", "mode": "manifest"}}})
	if code != 200 || fmt.Sprint(out["summary"]) != "map[ok:2]" {
		t.Fatalf("bulk: %d %v", code, out)
	}
	n := 0
	for _, d := range e.f.deleted {
		if strings.Contains(d, "@") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("manifest deletes: %v", e.f.deleted)
	}
}

func TestUntaggedIndexChildrenAreSkipped(t *testing.T) {
	e := setup(t, true, false)
	e.f.mu.Lock()
	e.f.repos["tools/cli"] = append(e.f.repos["tools/cli"], &fakeTag{"multi", dg('9'), time.Now(), false})
	e.f.index = map[string][]string{dg('9'): {dg('7'), dg('8')}}
	e.f.untagged = map[string][]string{"tools/cli": {dg('7'), dg('8'), dg('6')}}
	e.f.mu.Unlock()
	code, out := call(t, "POST", e.ts.URL+"/api/v1/registries/prod/repositories/tools/cli/bulk-delete",
		map[string]any{"items": []map[string]string{{"digest": dg('7')}, {"digest": dg('6')}}})
	if code != 200 {
		t.Fatalf("bulk: %d %v", code, out)
	}
	res := out["results"].([]any)
	if st := res[0].(map[string]any)["status"]; st != "skipped" {
		t.Fatalf("platform manifest of an index must be skipped: %v", res[0])
	}
	if st := res[1].(map[string]any)["status"]; st != "ok" {
		t.Fatalf("orphan manifest must be deleted: %v", res[1])
	}
}

func TestRouteWithActionLikeSegments(t *testing.T) {
	e := setup(t, true, false)
	e.f.mu.Lock()
	e.f.repos["tools/inspect/web"] = []*fakeTag{{"v1", dg('2'), time.Now(), false}, {"lock", dg('3'), time.Now(), false}}
	e.f.mu.Unlock()
	if code, out := call(t, "DELETE", e.ts.URL+"/api/v1/registries/prod/repositories/tools/inspect/web/tags/v1", nil); code != 200 {
		t.Fatalf("delete tag in repo with an inspect segment: %d %v", code, out)
	}
	if code, out := call(t, "GET", e.ts.URL+"/api/v1/registries/prod/repositories/tools/inspect/web/tags", nil); code != 200 || len(out["tags"].([]any)) != 1 {
		t.Fatalf("list tags: %d %v", code, out)
	}
}

// withIndex adds tools/cli:multi = index of dg('7') (tagged 1.0-amd64) and
// dg('8') (untagged), plus an orphan untagged manifest dg('6').
func withIndex(e env, noMedia bool) {
	e.f.mu.Lock()
	defer e.f.mu.Unlock()
	now := time.Now()
	e.f.repos["tools/cli"] = append(e.f.repos["tools/cli"], &fakeTag{"multi", dg('9'), now, false}, &fakeTag{"1.0-amd64", dg('7'), now, false})
	e.f.index = map[string][]string{dg('9'): {dg('7'), dg('8')}}
	e.f.untagged = map[string][]string{"tools/cli": {dg('8'), dg('6')}}
	e.f.noMedia = noMedia
}

func statuses(t *testing.T, out map[string]any) string {
	t.Helper()
	var st []string
	for _, x := range out["results"].([]any) {
		st = append(st, x.(map[string]any)["status"].(string))
	}
	return strings.Join(st, ",")
}

func TestTaggedIndexChildIsSkipped(t *testing.T) {
	e := setup(t, true, false)
	withIndex(e, false)
	_, out := call(t, "POST", e.ts.URL+"/api/v1/registries/prod/repositories/tools/cli/bulk-delete",
		map[string]any{"items": []map[string]string{{"tag": "1.0-amd64", "mode": "manifest"}}})
	if got := statuses(t, out); got != "skipped" {
		t.Fatalf("tagged platform manifest of an index must be skipped: %v", out)
	}
}

func TestIndexScanSharedAcrossBatches(t *testing.T) {
	e := setup(t, true, false)
	withIndex(e, false)
	for _, d := range []string{dg('8'), dg('6')} { // two requests, as two UI batches
		call(t, "POST", e.ts.URL+"/api/v1/registries/prod/repositories/tools/cli/bulk-delete",
			map[string]any{"dryRun": true, "items": []map[string]string{{"digest": d}}})
	}
	if e.f.indexGets != 1 {
		t.Fatalf("index manifest read %d times, want 1", e.f.indexGets)
	}
}

func TestIndexCheckWithoutListingMediaType(t *testing.T) {
	e := setup(t, true, false)
	withIndex(e, true) // GHCR-like listing: media types come from HEAD
	_, out := call(t, "POST", e.ts.URL+"/api/v1/registries/prod/repositories/tools/cli/bulk-delete",
		map[string]any{"items": []map[string]string{{"digest": dg('8')}, {"digest": dg('6')}}})
	if got := statuses(t, out); got != "skipped,ok" {
		t.Fatalf("statuses %s: %v", got, out)
	}
	if e.f.indexGets != 1 {
		t.Fatalf("only the index should be downloaded, got %d GETs", e.f.indexGets)
	}
}

func TestTaggedDeleteDoesNotWaitForIndexScan(t *testing.T) {
	defer server.SetTagIndexBudget(50 * time.Millisecond)()
	e := setup(t, true, false)
	withIndex(e, false)
	e.f.mu.Lock()
	e.f.manDelay = 600 * time.Millisecond // huge repository: the scan is slow
	e.f.mu.Unlock()
	dry := func() map[string]any {
		_, out := call(t, "POST", e.ts.URL+"/api/v1/registries/prod/repositories/tools/cli/bulk-delete",
			map[string]any{"dryRun": true, "items": []map[string]string{{"tag": "1.0", "mode": "manifest"}}})
		return out["results"].([]any)[0].(map[string]any)
	}
	start := time.Now()
	r := dry()
	if time.Since(start) > 400*time.Millisecond || r["status"] != "planned" || r["warning"] == nil {
		t.Fatalf("tagged delete must not wait for the scan: %v after %v", r, time.Since(start))
	}
	time.Sleep(800 * time.Millisecond) // background scan finishes and is cached
	if r := dry(); r["status"] != "planned" || r["warning"] != nil {
		t.Fatalf("after the scan the item is checked: %v", r)
	}
}

func TestDeletingIndexReleasesItsPlatformManifests(t *testing.T) {
	e := setup(t, true, false)
	withIndex(e, false)
	u := e.ts.URL + "/api/v1/registries/prod/repositories/tools/cli/bulk-delete"
	if _, out := call(t, "POST", u, map[string]any{"dryRun": true, "items": []map[string]string{{"digest": dg('8')}}}); statuses(t, out) != "skipped" {
		t.Fatalf("child of a live index: %v", out)
	}
	if _, out := call(t, "POST", u, map[string]any{"items": []map[string]string{{"tag": "multi", "mode": "manifest"}}}); statuses(t, out) != "ok" {
		t.Fatalf("delete index: %v", out)
	}
	if _, out := call(t, "POST", u, map[string]any{"dryRun": true, "items": []map[string]string{{"digest": dg('8')}}}); statuses(t, out) != "planned" {
		t.Fatalf("after its index is gone the manifest may be deleted: %v", out)
	}
}

func TestIndexProtectionOnGenericOCI(t *testing.T) {
	e := setup(t, true, false) // reuse the fake: it also speaks plain V2 tags/list
	withIndex(e, false)
	up, _ := url.Parse(e.f.base)
	c := registry.NewClient(up, http.DefaultClient, &registry.EntraAuth{Cred: fakeCred{}, Audience: "https://containerregistry.azure.net"})
	p := registry.NewOCI(registry.Info{ID: "oci", Host: up.Host}, c)
	cfg := &config.Config{Server: config.Server{CacheTTL: time.Second, Title: "t"}, Auth: config.Auth{Mode: "none"},
		Registries: []config.Registry{{ID: "oci", AllowDelete: true}}}
	s := httptest.NewServer(server.New(cfg, map[string]registry.Provider{"oci": p}).Handler())
	defer s.Close()
	_, out := call(t, "POST", s.URL+"/api/v1/registries/oci/repositories/tools/cli/bulk-delete",
		map[string]any{"dryRun": true, "items": []map[string]string{{"tag": "1.0-amd64", "mode": "manifest"}, {"tag": "1.0", "mode": "manifest"}}})
	if got := statuses(t, out); got != "skipped,planned" {
		t.Fatalf("statuses %s: %v", got, out)
	}
}

func TestUncheckedManifestIsNotDeleted(t *testing.T) {
	defer server.SetTagIndexBudget(50 * time.Millisecond)()
	e := setup(t, true, false)
	withIndex(e, false)
	e.f.mu.Lock()
	e.f.manDelay = 600 * time.Millisecond // the first scan is slow
	e.f.mu.Unlock()
	u := e.ts.URL + "/api/v1/registries/prod/repositories/tools/cli/bulk-delete"
	del := func() map[string]any {
		_, out := call(t, "POST", u, map[string]any{"items": []map[string]string{{"tag": "1.0", "mode": "manifest"}}})
		return out["results"].([]any)[0].(map[string]any)
	}
	if r := del(); r["status"] != "skipped" || !strings.Contains(r["error"].(string), "still running") {
		t.Fatalf("a manifest must not be deleted before the index check: %v", r)
	}
	time.Sleep(800 * time.Millisecond) // the scan finishes in the background
	if r := del(); r["status"] != "ok" {
		t.Fatalf("after the scan the delete proceeds: %v", r)
	}
}

func TestRescanSeesNewIndexAndReusesKnownOnes(t *testing.T) {
	e := setup(t, true, false)
	withIndex(e, false)
	u := e.ts.URL + "/api/v1/registries/prod/repositories/tools/cli/bulk-delete"
	if _, out := call(t, "POST", u, map[string]any{"dryRun": true, "items": []map[string]string{{"digest": dg('6')}}}); statuses(t, out) != "planned" {
		t.Fatalf("not referenced yet: %v", out)
	}
	e.f.mu.Lock() // a new multi-arch image is pushed that references it
	e.f.repos["tools/cli"] = append(e.f.repos["tools/cli"], &fakeTag{"multi2", dg('5'), time.Now(), false})
	e.f.index[dg('5')] = []string{dg('6')}
	e.f.mu.Unlock()
	time.Sleep(1100 * time.Millisecond) // past cacheTTL
	if _, out := call(t, "POST", u, map[string]any{"dryRun": true, "items": []map[string]string{{"digest": dg('6')}}}); statuses(t, out) != "skipped" {
		t.Fatalf("child of the new index must be protected: %v", out)
	}
	e.f.mu.Lock()
	defer e.f.mu.Unlock()
	if e.f.indexGets != 2 {
		t.Fatalf("index manifests read %d times, want 2 (the known one is reused)", e.f.indexGets)
	}
}

func TestDeletingIndexDuringRescan(t *testing.T) {
	defer server.SetTagIndexBudget(50 * time.Millisecond)()
	e := setup(t, true, false)
	withIndex(e, false)
	u := e.ts.URL + "/api/v1/registries/prod/repositories/tools/cli/bulk-delete"
	call(t, "POST", u, map[string]any{"dryRun": true, "items": []map[string]string{{"digest": dg('6')}}}) // complete scan
	time.Sleep(1100 * time.Millisecond)
	e.f.mu.Lock()
	e.f.manDelay = 500 * time.Millisecond // the rescan is in flight during the delete
	e.f.mu.Unlock()
	if _, out := call(t, "POST", u, map[string]any{"items": []map[string]string{{"tag": "multi", "mode": "manifest"}}}); statuses(t, out) != "ok" {
		t.Fatalf("delete index: %v", out)
	}
	time.Sleep(700 * time.Millisecond) // the stale rescan finishes
	e.f.mu.Lock()
	e.f.manDelay = 0
	e.f.mu.Unlock()
	if _, out := call(t, "POST", u, map[string]any{"dryRun": true, "items": []map[string]string{{"digest": dg('8')}}}); statuses(t, out) != "planned" {
		t.Fatalf("after its index is gone the manifest may be deleted: %v", out)
	}
}

func TestImageSizes(t *testing.T) {
	now := time.Now()
	f := &fakeACR{repos: map[string][]*fakeTag{ // the fake reports 1000 bytes per tagged manifest
		"platform/api":   {{"v3", dg('c'), now, false}, {"v2", dg('b'), now, false}, {"v2-alias", dg('b'), now, false}, {"multi", dg('9'), now, false}},
		"platform/web":   {{"latest", dg('d'), now, false}},
		"legacy/tool":    {{"1.0", dg('e'), now.Add(-400 * 24 * time.Hour), false}, {"0.9", dg('f'), now.Add(-500 * 24 * time.Hour), false}},
		"legacy/ancient": {{"x", dg('1'), now.Add(-900 * 24 * time.Hour), false}},
	}, index: map[string][]string{dg('9'): {dg('c')}}} // an index is not counted: its platform manifests are
	up := httptest.NewServer(f)
	defer up.Close()
	u, _ := url.Parse(up.URL)
	auth := &registry.EntraAuth{Cred: fakeCred{}, Audience: "https://containerregistry.azure.net"}
	acr := registry.NewACR(registry.Info{ID: "prod", Name: "Prod", Host: u.Host}, registry.NewClient(u, up.Client(), auth))
	plain := registry.NewOCI(registry.Info{ID: "plain", Name: "Plain", Host: u.Host}, registry.NewClient(u, up.Client(), auth))
	cfg := &config.Config{Server: config.Server{CacheTTL: time.Second, Stats: "auto", StatsTTL: time.Hour, StatsWorkers: 3},
		Auth: config.Auth{Mode: "none"}, Registries: []config.Registry{{ID: "prod", AllowDelete: true}, {ID: "plain"}}}
	s := httptest.NewServer(server.New(cfg, map[string]registry.Provider{"prod": acr, "plain": plain}).Handler())
	defer s.Close()

	out := waitStats(t, s.URL)
	tot := out["totals"].(map[string]any)
	if tot["sizes"] != true || tot["size"] != 6000.0 || tot["sizeUnknown"] != 0.0 {
		t.Fatalf("totals: %v", tot)
	}
	regs := out["registries"].([]any)
	if p := regs[0].(map[string]any); p["sizes"] != true || p["size"] != 6000.0 {
		t.Fatalf("prod: %v", p)
	}
	if p := regs[1].(map[string]any); p["sizes"] != false || p["size"] != 0.0 {
		t.Fatalf("generic OCI reports no sizes: %v", p)
	}
	if top := out["topSize"].([]any); len(top) != 4 || top[0].(map[string]any)["size"] != 2000.0 || top[3].(map[string]any)["size"] != 1000.0 {
		t.Fatalf("topSize: %v", top)
	}
	if st := out["stale"].([]any); st[0].(map[string]any)["size"] != 1000.0 {
		t.Fatalf("cleanup candidates carry sizes: %v", st)
	}

	base := s.URL + "/api/v1/registries/prod/sizes?"
	_, got := call(t, "GET", base+"repo=platform/web&repo=legacy/tool&folder=&folder=platform&folder=legacy", nil)
	if fmt.Sprint(got["sizes"]) != "map[legacy/tool:2000 platform/web:1000]" {
		t.Fatalf("repository sizes: %v", got)
	}
	if fmt.Sprint(got["folders"]) != "map[:map[size:6000 unknown:0] legacy:map[size:3000 unknown:0] platform:map[size:3000 unknown:0]]" {
		t.Fatalf("folder sizes: %v", got["folders"])
	}
	if code, _ := call(t, "GET", base+"repo=../x", nil); code != 400 {
		t.Fatalf("invalid repository: %d", code)
	}
	if _, got := call(t, "GET", s.URL+"/api/v1/registries/plain/sizes?repo=a", nil); got["supported"] != false {
		t.Fatalf("generic OCI: %v", got)
	}

	// A delete through OCILens drops the cached size.
	call(t, "DELETE", s.URL+"/api/v1/registries/prod/repositories/platform/web/tags/latest?mode=manifest", nil)
	if _, got := call(t, "GET", base+"repo=platform/web", nil); fmt.Sprint(got["sizes"]) != "map[platform/web:0]" {
		t.Fatalf("size after delete: %v", got)
	}
}

func TestImageSizesCanBeTurnedOff(t *testing.T) {
	off := false
	f := &fakeACR{repos: map[string][]*fakeTag{"a": {{"1", dg('a'), time.Now(), false}}}}
	up := httptest.NewServer(f)
	defer up.Close()
	u, _ := url.Parse(up.URL)
	acr := registry.NewACR(registry.Info{ID: "prod"}, registry.NewClient(u, up.Client(), &registry.EntraAuth{Cred: fakeCred{}, Audience: "https://containerregistry.azure.net"}))
	cfg := &config.Config{Server: config.Server{CacheTTL: time.Second, Stats: "auto", StatsTTL: time.Hour, StatsWorkers: 1, StatsSizes: &off},
		Auth: config.Auth{Mode: "none"}, Registries: []config.Registry{{ID: "prod"}}}
	s := httptest.NewServer(server.New(cfg, map[string]registry.Provider{"prod": acr}).Handler())
	defer s.Close()
	if tot := waitStats(t, s.URL)["totals"].(map[string]any); tot["sizes"] != false {
		t.Fatalf("sizes must be off: %v", tot)
	}
	if _, got := call(t, "GET", s.URL+"/api/v1/registries/prod/sizes?repo=a", nil); got["supported"] != false {
		t.Fatalf("endpoint must report unsupported: %v", got)
	}
}

func TestRegistryStorageFromAzure(t *testing.T) {
	now := time.Now()
	f := &fakeACR{repos: map[string][]*fakeTag{"a/one": {{"1", dg('a'), now, false}}, "a/two": {{"1", dg('b'), now, false}}}}
	up := httptest.NewServer(f)
	defer up.Close()
	fail := false
	arm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail {
			w.WriteHeader(403)
			w.Write([]byte(`{"error":{"code":"AuthorizationFailed","message":"denied"}}`))
			return
		}
		w.Write([]byte(`{"value":[{"name":"Size","currentValue":1500,"unit":"Bytes"}]}`))
	}))
	defer arm.Close()
	u, _ := url.Parse(up.URL)
	auth := &registry.EntraAuth{Cred: fakeCred{}, Audience: "https://containerregistry.azure.net"}
	const rid = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/Microsoft.ContainerRegistry/registries/prod"
	acr := registry.NewACR(registry.Info{ID: "prod", Name: "Prod", Host: u.Host}, registry.NewClient(u, up.Client(), auth)).WithStorage(arm.Client(), fakeCred{}, arm.URL, rid)
	other := registry.NewACR(registry.Info{ID: "other", Name: "Other", Host: u.Host}, registry.NewClient(u, up.Client(), auth))
	cfg := &config.Config{Server: config.Server{CacheTTL: time.Second, Stats: "auto", StatsTTL: time.Hour, StatsWorkers: 2},
		Auth: config.Auth{Mode: "none"}, Registries: []config.Registry{{ID: "prod"}, {ID: "other"}}}
	s := httptest.NewServer(server.New(cfg, map[string]registry.Provider{"prod": acr, "other": other}).Handler())
	defer s.Close()

	out := waitStats(t, s.URL)
	tot := out["totals"].(map[string]any)
	if tot["storage"] != 1500.0 || tot["storageRegs"] != 1.0 || tot["size"] != 4000.0 {
		t.Fatalf("totals: %v", tot) // image size: 2 repos × 1000 per registry, both registries
	}
	regs := out["registries"].([]any)
	if p := regs[0].(map[string]any); p["hasStorage"] != true || p["storage"] != 1500.0 {
		t.Fatalf("prod: %v", p)
	}
	if p := regs[1].(map[string]any); p["hasStorage"] != false || p["storage"] != nil {
		t.Fatalf("other has no resource id: %v", p)
	}
	if _, got := call(t, "GET", s.URL+"/api/v1/registries/prod/sizes?folder=", nil); got["storage"] != 1500.0 {
		t.Fatalf("registry page storage: %v", got)
	}

	fail = true // a missing role is reported on the card; the rest still works
	call(t, "POST", s.URL+"/api/v1/stats/refresh", map[string]string{"registry": "prod"})
	out = waitStats(t, s.URL)
	p := out["registries"].([]any)[0].(map[string]any)
	if p["state"] != "done" || !strings.Contains(fmt.Sprint(p["storageError"]), "Reader") {
		t.Fatalf("storage error: %v", p)
	}
}
