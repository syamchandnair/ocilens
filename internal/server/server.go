// Package server is the HTTP API (BFF) in front of the registry providers.
package server

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"html"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"ocilens/internal/auth"
	"ocilens/internal/cache"
	"ocilens/internal/config"
	"ocilens/internal/registry"
)

//go:embed web
var webFS embed.FS

type reg struct {
	p              registry.Provider
	allowDelete    bool
	requireConfirm bool
}

type Server struct {
	cfg   *config.Config
	regs  map[string]*reg
	order []string
	audit *slog.Logger

	repos   *cache.Cache[[]string]
	tags    *cache.Cache[[]registry.Tag]
	counts  *cache.Cache[int]
	sizes   *cache.Cache[int64] // image size per repository (sum of manifest sizes)
	mans    *cache.Cache[[]registry.ManifestInfo]
	kids    *cache.Cache[*indexSet] // what image indexes reference, per repository
	idxMu   sync.Mutex
	idxBase map[string]*indexSet // last complete scan per repository (see indexScan)
	health  *cache.Cache[map[string]string]
	stats   *statsStore
}

func New(cfg *config.Config, providers map[string]registry.Provider) *Server {
	s := &Server{
		cfg: cfg, regs: map[string]*reg{},
		audit:  slog.New(slog.NewJSONHandler(os.Stdout, nil)),
		repos:  cache.New[[]string](cfg.Server.CacheTTL),
		tags:   cache.New[[]registry.Tag](cfg.Server.CacheTTL),
		counts: cache.New[int](cfg.Server.CacheTTL),
		// Sizes cost a full manifest listing: keep them as long as the dashboard
		// numbers; deletes through OCILens drop them (invalidate).
		sizes: cache.New[int64](max(cfg.Server.StatsTTL, cfg.Server.CacheTTL)).WithLoadTimeout(10 * time.Minute),
		mans:  cache.New[[]registry.ManifestInfo](cfg.Server.CacheTTL),
		// As fresh as the listings, so a newly pushed index is seen; rescans
		// are cheap because index manifests are reused from idxBase. A scan
		// of a huge repository may run long in the background.
		kids:    cache.New[*indexSet](cfg.Server.CacheTTL).WithLoadTimeout(15 * time.Minute),
		idxBase: map[string]*indexSet{},
		health:  cache.New[map[string]string](cfg.Server.CacheTTL),
	}
	for _, rc := range cfg.Registries {
		s.regs[rc.ID] = &reg{p: providers[rc.ID], allowDelete: rc.AllowDelete, requireConfirm: rc.RequireConfirm}
		s.order = append(s.order, rc.ID)
	}
	s.initStats()
	return s
}

var safePrefix = regexp.MustCompile(`^/[A-Za-z0-9._~/-]*$`)

// Handler returns the full handler tree mounted under the configured base path.
func (s *Server) Handler() http.Handler {
	api := http.NewServeMux()
	api.HandleFunc("GET /api/v1/config/ui", s.handleUIConfig)
	api.HandleFunc("GET /api/v1/search", s.handleSearch)
	api.HandleFunc("GET /api/v1/stats", s.handleStats)
	api.HandleFunc("POST /api/v1/stats/refresh", s.handleStatsRefresh)
	api.HandleFunc("GET /api/v1/registries/{reg}/tree", s.handleTree)
	api.HandleFunc("GET /api/v1/registries/{reg}/tag-counts", s.handleTagCounts)
	api.HandleFunc("GET /api/v1/registries/{reg}/sizes", s.handleSizes)
	api.HandleFunc("/api/v1/registries/{reg}/repositories/{rest...}", s.handleRepo)
	api.HandleFunc("/", s.handleStatic)

	inner := auth.Middleware(s.cfg.Auth, func(r *http.Request) bool {
		return r.URL.Path == "/healthz" || r.URL.Path == "/readyz"
	}, s.securityHeaders(api))

	root := http.NewServeMux()
	root.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok\n")) })
	root.HandleFunc("GET /readyz", s.handleReady)
	root.Handle("/", inner)

	if bp := s.cfg.Server.BasePath; bp != "" {
		outer := http.NewServeMux()
		outer.Handle(bp+"/", http.StripPrefix(bp, root))
		outer.HandleFunc(bp, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, bp+"/", http.StatusMovedPermanently) })
		return outer
	}
	return root
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			h.Set("Cache-Control", "no-store")
			// CSRF: browsers cannot send application/json cross-site without
			// a preflight, which we never answer; also reject foreign Origins.
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				if o := r.Header.Get("Origin"); o != "" && !strings.HasSuffix(o, "://"+r.Host) {
					writeErr(w, http.StatusForbidden, "cross-origin request rejected")
					return
				}
				if r.ContentLength != 0 && !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
					writeErr(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimPrefix(r.URL.Path, "/")
	if p == "" {
		p = "index.html"
	}
	b, err := webFS.ReadFile("web/" + p)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if p == "index.html" {
		prefix := s.cfg.Server.BasePath
		if fp := r.Header.Get("X-Forwarded-Prefix"); fp != "" && safePrefix.MatchString(fp) && !strings.Contains(fp, "//") {
			prefix = strings.TrimRight(fp, "/")
		}
		b = []byte(strings.Replace(string(b), "<!--BASE-->", `<base href="`+html.EscapeString(prefix)+`/">`, 1))
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
	}
	switch {
	case strings.HasSuffix(p, ".js"):
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	case strings.HasSuffix(p, ".css"):
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
	case strings.HasSuffix(p, ".svg"):
		w.Header().Set("Content-Type", "image/svg+xml")
	}
	w.Write(b)
}

// ---- helpers ----------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// upstreamErr maps provider errors to HTTP statuses.
func upstreamErr(w http.ResponseWriter, err error) {
	var ae *registry.APIError
	switch {
	case errors.Is(err, registry.ErrUnsupported):
		writeErr(w, http.StatusNotImplemented, err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		writeErr(w, http.StatusGatewayTimeout, "registry timed out")
	case errors.As(err, &ae) && (ae.Status == 400 || ae.Status == 404 || ae.Status == 403 || ae.Status == 405 || ae.Status == 409):
		writeErr(w, ae.Status, err.Error())
	default:
		writeErr(w, http.StatusBadGateway, err.Error())
	}
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

func (s *Server) lookup(w http.ResponseWriter, r *http.Request) *reg {
	g, ok := s.regs[r.PathValue("reg")]
	if !ok {
		writeErr(w, http.StatusNotFound, "unknown registry")
		return nil
	}
	return g
}

func (s *Server) auditLog(r *http.Request, action, regID, repo, target, outcome string, err error) {
	ip := r.RemoteAddr
	if s.cfg.Auth.Mode == "proxy" {
		if x := r.Header.Get("X-Forwarded-For"); x != "" {
			ip, _, _ = strings.Cut(x, ",")
		}
	}
	attrs := []any{"action", action, "actor", auth.Actor(r.Context()), "remote_ip", strings.TrimSpace(ip),
		"registry_id", regID, "repository", repo, "target", target, "outcome", outcome}
	if err != nil {
		attrs = append(attrs, "error", err.Error())
	}
	s.audit.Info("audit", attrs...)
}

func cacheKey(regID string, parts ...string) string {
	return regID + "\x00" + strings.Join(parts, "\x00")
}

func (s *Server) repoList(ctx context.Context, id string, fresh bool) ([]string, error) {
	return s.repos.Get(ctx, cacheKey(id), fresh, s.regs[id].p.Repositories)
}

func (s *Server) tagList(ctx context.Context, id, repo string, fresh bool) ([]registry.Tag, error) {
	return s.tags.Get(ctx, cacheKey(id, repo), fresh, func(c context.Context) ([]registry.Tag, error) {
		return s.regs[id].p.Tags(c, repo)
	})
}

func (s *Server) invalidate(id, repo string) {
	s.tags.InvalidatePrefix(cacheKey(id, repo))
	s.counts.InvalidatePrefix(cacheKey(id, repo))
	s.sizes.InvalidatePrefix(cacheKey(id, repo))
	s.mans.InvalidatePrefix(cacheKey(id, repo))
	s.repos.InvalidatePrefix(cacheKey(id))
	s.markStatsDirty(id)
}

// ---- handlers: config / tree / search ----------------------------------

func (s *Server) handleUIConfig(w http.ResponseWriter, r *http.Request) {
	type regOut struct {
		registry.Info
		AllowDelete    bool `json:"allowDelete"`
		RequireConfirm bool `json:"requireConfirm"`
		Sizes          bool `json:"sizes"` // image sizes available (dashboard, folder tiles)
	}
	out := make([]regOut, 0, len(s.order))
	for _, id := range s.order {
		g := s.regs[id]
		out = append(out, regOut{g.p.Info(), g.allowDelete, g.requireConfirm, s.sizesFor(g)})
	}
	writeJSON(w, 200, map[string]any{
		"title": s.cfg.Server.Title, "authMode": s.cfg.Auth.Mode, "user": auth.Actor(r.Context()), "registries": out,
	})
}

type treeNode struct {
	Name     string      `json:"name"`
	Path     string      `json:"path"`
	IsRepo   bool        `json:"isRepo"`
	Count    int         `json:"count"` // repositories at or below this node
	Children []*treeNode `json:"children,omitempty"`
}

func buildTree(repos []string) *treeNode {
	root := &treeNode{}
	for _, repo := range repos {
		n := root
		n.Count++
		parts := strings.Split(repo, "/")
		for i, part := range parts {
			var child *treeNode
			for _, c := range n.Children {
				if c.Name == part {
					child = c
					break
				}
			}
			if child == nil {
				child = &treeNode{Name: part, Path: strings.Join(parts[:i+1], "/")}
				n.Children = append(n.Children, child)
			}
			child.Count++
			n = child
		}
		n.IsRepo = true
	}
	var sortRec func(n *treeNode)
	sortRec = func(n *treeNode) {
		sort.Slice(n.Children, func(i, j int) bool { return n.Children[i].Name < n.Children[j].Name })
		for _, c := range n.Children {
			sortRec(c)
		}
	}
	sortRec(root)
	return root
}

func (s *Server) handleTree(w http.ResponseWriter, r *http.Request) {
	g := s.lookup(w, r)
	if g == nil {
		return
	}
	repos, err := s.repoList(r.Context(), r.PathValue("reg"), r.URL.Query().Get("refresh") == "1")
	if err != nil {
		upstreamErr(w, err)
		return
	}
	total := len(repos)
	if q := strings.ToLower(r.URL.Query().Get("q")); q != "" {
		var f []string
		for _, x := range repos {
			if strings.Contains(strings.ToLower(x), q) {
				f = append(f, x)
			}
		}
		repos = f
	}
	writeJSON(w, 200, map[string]any{"total": total, "matched": len(repos), "tree": buildTree(repos)})
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	if len(q) < 2 {
		writeErr(w, 400, "q must be at least 2 characters")
		return
	}
	type hit struct {
		Registry string `json:"registry"`
		Repo     string `json:"repo"`
	}
	var (
		mu   sync.Mutex
		hits = []hit{}
		errs = map[string]string{}
		wg   sync.WaitGroup
	)
	for _, id := range s.order {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			repos, err := s.repoList(r.Context(), id, false)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs[id] = err.Error()
				return
			}
			for _, x := range repos {
				if strings.Contains(strings.ToLower(x), q) {
					hits = append(hits, hit{id, x})
				}
			}
		}(id)
	}
	wg.Wait()
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Registry != hits[j].Registry {
			return hits[i].Registry < hits[j].Registry
		}
		return hits[i].Repo < hits[j].Repo
	})
	truncated := len(hits) > 200
	if truncated {
		hits = hits[:200]
	}
	writeJSON(w, 200, map[string]any{"hits": hits, "errors": errs, "truncated": truncated})
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	res, _ := s.health.Get(r.Context(), "h", false, func(ctx context.Context) (map[string]string, error) {
		out := map[string]string{}
		var mu sync.Mutex
		var wg sync.WaitGroup
		for _, id := range s.order {
			wg.Add(1)
			go func(id string) {
				defer wg.Done()
				c, cancel := context.WithTimeout(ctx, 8*time.Second)
				defer cancel()
				// Unauthenticated endpoint: report only up/down. Upstream
				// error text (tenant ids, registry messages) goes to the log.
				st := "ok"
				if err := s.regs[id].p.Ping(c); err != nil {
					st = "unreachable"
					slog.Warn("registry unreachable", "registry_id", id, "error", err.Error())
				}
				mu.Lock()
				out[id] = st
				mu.Unlock()
			}(id)
		}
		wg.Wait()
		return out, nil
	})
	up := 0
	for _, v := range res {
		if v == "ok" {
			up++
		}
	}
	// Ready unless every configured registry is down: one flaky ACR must not
	// take the whole tool out of rotation.
	status := 200
	if len(res) > 0 && up == 0 {
		status = 503
	}
	writeJSON(w, status, map[string]any{"registries": res})
}

// handleTagCounts returns tag counts for a handful of repositories (the tiles on a
// folder page). The UI asks in small batches and fills the numbers in as they arrive.
func (s *Server) handleTagCounts(w http.ResponseWriter, r *http.Request) {
	g := s.lookup(w, r)
	if g == nil {
		return
	}
	if !g.p.Info().Capabilities.RepoStats {
		writeJSON(w, 200, map[string]any{"supported": false, "counts": map[string]int{}})
		return
	}
	repos := r.URL.Query()["repo"]
	if len(repos) > 50 {
		writeErr(w, 400, "at most 50 repositories per request")
		return
	}
	for _, repo := range repos {
		if !validRepo(repo) {
			writeErr(w, 400, "invalid repository name")
			return
		}
	}
	id := r.PathValue("reg")
	var (
		mu     sync.Mutex
		counts = map[string]int{}
		failed int
		wg     sync.WaitGroup
		sem    = make(chan struct{}, 6)
	)
	for _, repo := range repos {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			n, err := s.counts.Get(r.Context(), cacheKey(id, repo), false, func(c context.Context) (int, error) {
				rs, err := g.p.RepoStats(c, repo)
				if err != nil {
					return 0, err
				}
				return rs.TagCount, nil
			})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failed++
			} else {
				counts[repo] = n
			}
		}()
	}
	wg.Wait()
	writeJSON(w, 200, map[string]any{"supported": true, "counts": counts, "failed": failed})
}
