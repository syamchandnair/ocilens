package server

import (
	"context"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"stowage/internal/registry"
)

var (
	repoRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)
	tagRe    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	digestRe = regexp.MustCompile(`^sha(256|512):[a-f0-9]{64,128}$`)
)

func validRepo(r string) bool {
	return len(r) <= 255 && repoRe.MatchString(r) && !strings.Contains(r, "..") && !strings.Contains(r, "//")
}

// handleRepo routes /registries/{reg}/repositories/{repo...}/<action>.
// Repository names contain slashes, so the action is peeled off the tail.
func (s *Server) handleRepo(w http.ResponseWriter, r *http.Request) {
	g := s.lookup(w, r)
	if g == nil {
		return
	}
	id, rest := r.PathValue("reg"), r.PathValue("rest")
	var repo, action, arg string
	switch {
	case strings.HasSuffix(rest, "/tags"):
		repo, action = strings.TrimSuffix(rest, "/tags"), "tags"
	case strings.HasSuffix(rest, "/manifests"):
		repo, action = strings.TrimSuffix(rest, "/manifests"), "manifests"
	case strings.HasSuffix(rest, "/bulk-delete"):
		repo, action = strings.TrimSuffix(rest, "/bulk-delete"), "bulk-delete"
	case strings.HasSuffix(rest, "/lock"):
		repo, action = strings.TrimSuffix(rest, "/lock"), "lock"
	case strings.Contains(rest, "/inspect/"):
		i := strings.LastIndex(rest, "/inspect/")
		repo, action, arg = rest[:i], "inspect", rest[i+len("/inspect/"):]
	case strings.Contains(rest, "/tags/"):
		i := strings.LastIndex(rest, "/tags/")
		repo, action, arg = rest[:i], "tag", rest[i+len("/tags/"):]
	default:
		writeErr(w, 404, "unknown route")
		return
	}
	if !validRepo(repo) {
		writeErr(w, 400, "invalid repository name")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	r = r.WithContext(ctx)

	switch {
	case action == "tags" && r.Method == http.MethodGet:
		s.listTags(w, r, id, repo)
	case action == "manifests" && r.Method == http.MethodGet:
		s.listManifests(w, r, id, g, repo)
	case action == "inspect" && r.Method == http.MethodGet:
		s.inspect(w, r, g, repo, arg)
	case action == "tag" && r.Method == http.MethodDelete:
		s.deleteOne(w, r, id, g, repo, arg)
	case action == "bulk-delete" && r.Method == http.MethodPost:
		s.bulkDelete(w, r, id, g, repo)
	case action == "lock" && r.Method == http.MethodPost:
		s.lock(w, r, id, g, repo)
	default:
		w.Header().Set("Allow", "GET, POST, DELETE")
		writeErr(w, 405, "method not allowed")
	}
}

func (s *Server) listTags(w http.ResponseWriter, r *http.Request, id, repo string) {
	q := r.URL.Query()
	tags, err := s.tagList(r.Context(), id, repo, q.Get("refresh") == "1")
	if err != nil {
		upstreamErr(w, err)
		return
	}
	out := make([]registry.Tag, 0, len(tags))
	needle := strings.ToLower(q.Get("q"))
	for _, t := range tags {
		if needle == "" || strings.Contains(strings.ToLower(t.Name), needle) || strings.HasPrefix(t.Digest, "sha256:"+needle) {
			out = append(out, t)
		}
	}
	sortKey, desc := q.Get("sort"), q.Get("order") != "asc"
	ts := func(t *time.Time) int64 {
		if t == nil {
			return 0
		}
		return t.UnixNano()
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		var less, eq bool
		switch sortKey {
		case "name":
			less, eq = a.Name < b.Name, a.Name == b.Name
		case "size":
			less, eq = a.Size < b.Size, a.Size == b.Size
		case "created":
			less, eq = ts(a.CreatedAt) < ts(b.CreatedAt), ts(a.CreatedAt) == ts(b.CreatedAt)
		default:
			less, eq = ts(a.UpdatedAt) < ts(b.UpdatedAt), ts(a.UpdatedAt) == ts(b.UpdatedAt)
		}
		if eq {
			return false
		}
		return less != desc
	})
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 2000 {
		limit = 200
	}
	off, _ := strconv.Atoi(q.Get("cursor"))
	if off < 0 || off > len(out) {
		off = 0
	}
	end := min(off+limit, len(out))
	next := ""
	if end < len(out) {
		next = strconv.Itoa(end)
	}
	writeJSON(w, 200, map[string]any{"tags": out[off:end], "total": len(out), "nextCursor": next})
}

func (s *Server) listManifests(w http.ResponseWriter, r *http.Request, id string, g *reg, repo string) {
	m, err := s.mans.Get(r.Context(), cacheKey(id, repo), r.URL.Query().Get("refresh") == "1", func(c context.Context) ([]registry.ManifestInfo, error) {
		return g.p.Manifests(c, repo)
	})
	if err != nil {
		upstreamErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"manifests": m, "total": len(m)})
}

func (s *Server) inspect(w http.ResponseWriter, r *http.Request, g *reg, repo, ref string) {
	if !tagRe.MatchString(ref) && !digestRe.MatchString(ref) {
		writeErr(w, 400, "invalid tag or digest")
		return
	}
	d, err := g.p.Manifest(r.Context(), repo, ref)
	if err != nil {
		upstreamErr(w, err)
		return
	}
	writeJSON(w, 200, d)
}

// ---- mutations -----------------------------------------------------------

type item struct {
	Tag    string `json:"tag,omitempty"`
	Digest string `json:"digest,omitempty"`
	Mode   string `json:"mode,omitempty"` // untag | manifest
}

type result struct {
	item
	Status         string   `json:"status"` // ok | failed | skipped | planned
	Error          string   `json:"error,omitempty"`
	CollateralTags []string `json:"collateralTags,omitempty"`
}

// guard enforces the read-only and typed-confirmation rules server-side so
// they hold regardless of what the frontend does.
func (s *Server) guard(w http.ResponseWriter, g *reg, repo, confirm string, enforceConfirm bool) bool {
	if !g.allowDelete {
		writeErr(w, 403, "this registry is read-only (allowDelete is false)")
		return false
	}
	if enforceConfirm && g.requireConfirm && confirm != repo {
		writeErr(w, 400, "typed confirmation required: set confirm to the repository name")
		return false
	}
	return true
}

func (s *Server) deleteOne(w http.ResponseWriter, r *http.Request, id string, g *reg, repo, tag string) {
	if !tagRe.MatchString(tag) {
		writeErr(w, 400, "invalid tag")
		return
	}
	if !s.guard(w, g, repo, r.URL.Query().Get("confirm"), true) {
		return
	}
	mode := r.URL.Query().Get("mode")
	if mode == "" {
		mode = "untag"
	}
	res := s.runDeletes(r, id, g, repo, []item{{Tag: tag, Mode: mode}}, false)
	if res[0].Status != "ok" {
		code := 502
		if res[0].Status == "skipped" {
			code = 409
		}
		writeJSON(w, code, map[string]any{"error": res[0].Error, "result": res[0]})
		return
	}
	writeJSON(w, 200, res[0])
}

func (s *Server) bulkDelete(w http.ResponseWriter, r *http.Request, id string, g *reg, repo string) {
	var req struct {
		Items   []item `json:"items"`
		DryRun  bool   `json:"dryRun"`
		Confirm string `json:"confirm"`
	}
	if !decode(w, r, &req) {
		return
	}
	if len(req.Items) == 0 || len(req.Items) > 2000 {
		writeErr(w, 400, "items must contain 1..2000 entries")
		return
	}
	for i := range req.Items {
		it := &req.Items[i]
		if it.Mode == "" {
			it.Mode = "untag"
			if it.Tag == "" {
				it.Mode = "manifest"
			}
		}
		switch {
		case it.Mode != "untag" && it.Mode != "manifest":
			writeErr(w, 400, "mode must be untag or manifest")
			return
		case it.Tag == "" && it.Digest == "":
			writeErr(w, 400, "each item needs a tag or digest")
			return
		case it.Tag != "" && !tagRe.MatchString(it.Tag), it.Digest != "" && !digestRe.MatchString(it.Digest):
			writeErr(w, 400, "invalid tag or digest")
			return
		case it.Mode == "untag" && it.Tag == "":
			writeErr(w, 400, "untag mode requires a tag")
			return
		}
	}
	// A dry run changes nothing, so it only needs the read side (and still
	// refuses on read-only registries so the UI can't offer a doomed action).
	if !s.guard(w, g, repo, req.Confirm, !req.DryRun) {
		return
	}
	results := s.runDeletes(r, id, g, repo, req.Items, req.DryRun)
	sum := map[string]int{}
	for _, x := range results {
		sum[x.Status]++
	}
	if !req.DryRun {
		s.auditLog(r, "BULK_DELETE", id, repo, strconv.Itoa(len(req.Items))+" items", summarize(sum), nil)
	}
	writeJSON(w, 200, map[string]any{"results": results, "summary": sum, "dryRun": req.DryRun})
}

func summarize(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+strconv.Itoa(m[k]))
	}
	return strings.Join(parts, " ")
}

// runDeletes resolves each item against fresh tag data (lock state, digest,
// shared-manifest collateral) and then executes with a pool of 5 workers.
func (s *Server) runDeletes(r *http.Request, id string, g *reg, repo string, items []item, dry bool) []result {
	ctx := r.Context()
	tags, terr := s.tagList(ctx, id, repo, true)
	byName := map[string]registry.Tag{}
	byDigest := map[string][]string{}
	for _, t := range tags {
		byName[t.Name] = t
		byDigest[t.Digest] = append(byDigest[t.Digest], t.Name)
	}
	selected := map[string]bool{}
	for _, it := range items {
		if it.Tag != "" {
			selected[it.Tag] = true
		}
	}
	lockedMan := map[string]bool{}
	if g.p.Info().Capabilities.ManifestListing {
		if ms, err := s.mans.Get(ctx, cacheKey(id, repo), true, func(c context.Context) ([]registry.ManifestInfo, error) { return g.p.Manifests(c, repo) }); err == nil {
			for _, m := range ms {
				lockedMan[m.Digest] = m.Locked
			}
		}
	}

	out := make([]result, len(items))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 5)
	for i, it := range items {
		out[i] = result{item: it}
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, it item) {
			defer wg.Done()
			defer func() { <-sem }()
			res := &out[i]
			digest := it.Digest
			if it.Tag != "" {
				t, ok := byName[it.Tag]
				if terr != nil {
					res.Status, res.Error = "failed", "could not read current tags: "+terr.Error()
					return
				}
				if !ok {
					res.Status, res.Error = "skipped", "tag no longer exists"
					return
				}
				if t.Locked {
					res.Status, res.Error = "skipped", "tag is locked (deleteEnabled/writeEnabled is false)"
					return
				}
				digest = t.Digest
			}
			if it.Mode == "manifest" {
				res.Digest = digest
				if lockedMan[digest] {
					res.Status, res.Error = "skipped", "manifest is locked"
					return
				}
				for _, n := range byDigest[digest] {
					if !selected[n] {
						res.CollateralTags = append(res.CollateralTags, n)
					}
				}
				sort.Strings(res.CollateralTags)
			}
			if dry {
				res.Status = "planned"
				return
			}
			var err error
			action, target := "UNTAG", it.Tag
			if it.Mode == "manifest" {
				action, target = "DELETE_MANIFEST", digest
				err = g.p.DeleteManifest(ctx, repo, digest)
			} else {
				err = g.p.DeleteTag(ctx, repo, it.Tag)
			}
			if err != nil {
				res.Status, res.Error = "failed", err.Error()
				s.auditLog(r, action, id, repo, target, "failed", err)
				return
			}
			res.Status = "ok"
			s.auditLog(r, action, id, repo, target, "ok", nil)
		}(i, it)
	}
	wg.Wait()
	if !dry {
		s.invalidate(id, repo)
	}
	return out
}

func (s *Server) lock(w http.ResponseWriter, r *http.Request, id string, g *reg, repo string) {
	var req struct {
		Items  []item `json:"items"`
		Locked bool   `json:"locked"`
	}
	if !decode(w, r, &req) {
		return
	}
	if !s.guard(w, g, repo, "", false) {
		return
	}
	if !g.p.Info().Capabilities.Lock {
		writeErr(w, 501, "this registry type does not support locking")
		return
	}
	if len(req.Items) == 0 || len(req.Items) > 2000 {
		writeErr(w, 400, "items must contain 1..2000 entries")
		return
	}
	for _, it := range req.Items {
		if (it.Tag == "") == (it.Digest == "") || (it.Tag != "" && !tagRe.MatchString(it.Tag)) || (it.Digest != "" && !digestRe.MatchString(it.Digest)) {
			writeErr(w, 400, "each item needs exactly one valid tag or digest")
			return
		}
	}
	action := "UNLOCK"
	if req.Locked {
		action = "LOCK"
	}
	out := make([]result, len(req.Items))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 5)
	for i, it := range req.Items {
		out[i] = result{item: it}
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, it item) {
			defer wg.Done()
			defer func() { <-sem }()
			target := it.Tag
			if target == "" {
				target = it.Digest
			}
			if err := g.p.SetLock(r.Context(), registry.Target{Repository: repo, Tag: it.Tag, Digest: it.Digest}, req.Locked); err != nil {
				out[i].Status, out[i].Error = "failed", err.Error()
				s.auditLog(r, action, id, repo, target, "failed", err)
				return
			}
			out[i].Status = "ok"
			s.auditLog(r, action, id, repo, target, "ok", nil)
		}(i, it)
	}
	wg.Wait()
	s.invalidate(id, repo)
	writeJSON(w, 200, map[string]any{"results": out})
}
