package server

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"ocilens/internal/registry"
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
	id := r.PathValue("reg")
	repo, action, arg, ok := parseRepoRoute(r.Method, r.PathValue("rest"), r.URL.Query().Get("ref"))
	if !ok {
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
		s.listTags(w, r, g, repo)
	case action == "manifests" && r.Method == http.MethodGet:
		s.listManifests(w, r, g, repo)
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

var repoActions = map[string]bool{"tags": true, "manifests": true, "bulk-delete": true, "lock": true}

// parseRepoRoute splits {repo...}/<action>[/<arg>] from the right. Repository
// names may contain segments such as "inspect" or "tags", and tags may be named
// like actions, so segments are matched at their exact position and the method
// breaks ties: DELETE .../tags/{tag} is always a tag, GET .../inspect/{ref}
// is an inspect unless the last segment is a listing. GET .../inspect?ref=
// is the unambiguous inspect form.
func parseRepoRoute(method, rest, ref string) (repo, action, arg string, ok bool) {
	i := strings.LastIndex(rest, "/")
	if i <= 0 {
		return "", "", "", false
	}
	head, last := rest[:i], rest[i+1:]
	var head2, prev string
	if j := strings.LastIndex(head, "/"); j > 0 {
		head2, prev = head[:j], head[j+1:]
	}
	switch {
	case method == http.MethodDelete && prev == "tags":
		return head2, "tag", last, true
	case method == http.MethodGet && last == "inspect" && ref != "":
		return head, "inspect", ref, true
	case method == http.MethodGet && prev == "inspect" && last != "tags" && last != "manifests":
		return head2, "inspect", last, true
	case repoActions[last]:
		return head, last, "", true
	case prev == "inspect":
		return head2, "inspect", last, true
	case prev == "tags":
		return head2, "tag", last, true
	}
	return "", "", "", false
}

// pageParams reads limit/cursor. The cursor is opaque to clients and is
// validated by the provider before use.
func pageParams(r *http.Request) (int, string) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	return limit, r.URL.Query().Get("cursor")
}

// listTags serves ONE bounded page (count- and time-limited). Clients follow
// nextCursor; this keeps every request short however many tags a repository has,
// so ingress / server timeouts are never hit.
func (s *Server) listTags(w http.ResponseWriter, r *http.Request, g *reg, repo string) {
	limit, cursor := pageParams(r)
	pg, err := g.p.TagsPage(r.Context(), repo, cursor, limit)
	if err != nil {
		upstreamErr(w, err)
		return
	}
	writeJSON(w, 200, pg)
}

func (s *Server) listManifests(w http.ResponseWriter, r *http.Request, g *reg, repo string) {
	limit, cursor := pageParams(r)
	pg, err := g.p.ManifestsPage(r.Context(), repo, cursor, limit)
	if err != nil {
		upstreamErr(w, err)
		return
	}
	writeJSON(w, 200, pg)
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
	Warning        string   `json:"warning,omitempty"`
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

// resolver answers "what is this tag/manifest right now" with O(1) upstream
// lookups when the provider supports them, and only falls back to listing the
// whole repository (once, lazily) when it does not. That keeps delete
// pre-checks fast on repositories with enormous tag counts.
type resolver struct {
	s    *Server
	ctx  context.Context
	id   string
	repo string
	g    *reg

	once      sync.Once
	ferr      error
	idxOnce   sync.Once // full (blocking) index scan
	idxSet    *indexSet
	idxErr    error
	quickOnce sync.Once // index scan bounded by tagIndexBudget
	quickSet  *indexSet
	quickErr  error
	byName    map[string]registry.Tag
	byDigest  map[string][]string
	lockedMan map[string]bool
}

func (rs *resolver) full() {
	rs.once.Do(func() {
		tags, err := rs.s.tagList(rs.ctx, rs.id, rs.repo, true)
		if err != nil {
			rs.ferr = err
			return
		}
		rs.byName, rs.byDigest, rs.lockedMan = map[string]registry.Tag{}, map[string][]string{}, map[string]bool{}
		for _, t := range tags {
			rs.byName[t.Name] = t
			rs.byDigest[t.Digest] = append(rs.byDigest[t.Digest], t.Name)
		}
		if rs.g.p.Info().Capabilities.ManifestListing {
			if ms, err := rs.g.p.Manifests(rs.ctx, rs.repo); err == nil {
				for _, m := range ms {
					rs.lockedMan[m.Digest] = m.Locked
				}
			}
		}
	})
}

func is404(err error) bool {
	var ae *registry.APIError
	return errors.As(err, &ae) && ae.Status == 404
}

func isIndex(mediaType string) bool {
	return strings.Contains(mediaType, "index") || strings.Contains(mediaType, "manifest.list")
}

// tagIndexBudget bounds how long a delete of a tagged manifest waits for the
// repository's index scan. Untagged manifests are the usual platform
// manifests of an index, so they always wait for the full scan; a tagged one
// rarely is, and on a huge repository the scan must not block its delete.
var tagIndexBudget = 10 * time.Second

// indexChild reports whether digest is referenced by an image index in the
// repository. For untagged manifests it waits for the scan. For tagged ones it
// waits at most tagIndexBudget; checked=false means the scan was still running
// (it continues in the background and later requests use its result).
func (rs *resolver) indexChild(digest string, untagged bool) (parent, checked bool, err error) {
	key := cacheKey(rs.id, rs.repo)
	load := rs.s.indexScan(rs.g, rs.repo)
	if untagged {
		rs.idxOnce.Do(func() { rs.idxSet, rs.idxErr = rs.s.kids.Get(rs.ctx, key, false, load) })
		if rs.idxErr != nil {
			return false, false, rs.idxErr
		}
		return rs.idxSet.children[digest], true, nil
	}
	rs.quickOnce.Do(func() {
		c, cancel := context.WithTimeout(rs.ctx, tagIndexBudget)
		defer cancel()
		rs.quickSet, rs.quickErr = rs.s.kids.Get(c, key, false, load)
		if errors.Is(rs.quickErr, context.DeadlineExceeded) && rs.ctx.Err() == nil {
			rs.quickErr = nil // budget spent, scan still running: not checked
		}
	})
	if rs.quickErr != nil {
		return false, false, rs.quickErr
	}
	if rs.quickSet == nil {
		return false, false, nil
	}
	return rs.quickSet.children[digest], true, nil
}

// indexSet is what a repository's image indexes reference.
type indexSet struct {
	indexes  map[string]bool // digests of the image indexes themselves
	children map[string]bool // digests they reference
}

// mediaTyper is implemented by providers that can tell a manifest's media type
// without downloading it (a HEAD request).
type mediaTyper interface {
	MediaType(ctx context.Context, repo, ref string) (string, error)
}

// indexScan returns the loader for a repository's indexSet. Candidates come
// from the manifest listing when the provider has one, otherwise from the tag
// listing. Unknown media types are learnt with a HEAD; only real indexes are
// downloaded. Results are cached in s.kids, which a delete of an index drops.
func (s *Server) indexScan(g *reg, repo string) func(context.Context) (*indexSet, error) {
	return func(c context.Context) (*indexSet, error) {
		set := &indexSet{indexes: map[string]bool{}, children: map[string]bool{}}
		mt, _ := g.p.(mediaTyper)
		var cands []registry.ManifestInfo
		if g.p.Info().Capabilities.ManifestListing {
			ms, err := g.p.Manifests(c, repo)
			if err != nil {
				return nil, err
			}
			cands = ms
		} else {
			if mt == nil {
				return set, nil
			}
			tags, err := g.p.Tags(c, repo)
			if err != nil {
				return nil, err
			}
			seen := map[string]bool{}
			for _, t := range tags {
				if t.Digest != "" && !seen[t.Digest] {
					seen[t.Digest] = true
					cands = append(cands, registry.ManifestInfo{Digest: t.Digest, Tags: []string{t.Name}})
				}
			}
		}
		var (
			mu    sync.Mutex
			wg    sync.WaitGroup
			first error
			sem   = make(chan struct{}, 8)
		)
		for _, m := range cands {
			// Without a media type, ask with a HEAD for tagged manifests
			// (indexes are pushed under a tag).
			if m.MediaType == "" && (mt == nil || len(m.Tags) == 0) || m.MediaType != "" && !isIndex(m.MediaType) {
				continue
			}
			wg.Add(1)
			sem <- struct{}{}
			go func(m registry.ManifestInfo) {
				defer wg.Done()
				defer func() { <-sem }()
				var kids []string
				typ, err := m.MediaType, error(nil)
				if typ == "" {
					typ, err = mt.MediaType(c, repo, m.Digest)
				}
				isIdx := err == nil && isIndex(typ)
				if isIdx {
					var md *registry.ManifestDetail
					if md, err = g.p.Manifest(c, repo, m.Digest); err == nil {
						for _, x := range md.Manifests {
							kids = append(kids, x.Digest)
						}
					}
				}
				mu.Lock()
				defer mu.Unlock()
				if err != nil && first == nil {
					first = err
				}
				if isIdx {
					set.indexes[m.Digest] = true
				}
				for _, k := range kids {
					set.children[k] = true
				}
			}(m)
		}
		wg.Wait()
		if first != nil {
			return nil, first
		}
		return set, nil
	}
}

// tag returns the current state of a tag; found=false if it no longer exists.
func (rs *resolver) tag(name string) (t registry.Tag, found bool, err error) {
	got, err := rs.g.p.LookupTag(rs.ctx, rs.repo, name)
	switch {
	case err == nil:
		return *got, true, nil
	case is404(err):
		return t, false, nil
	case !errors.Is(err, registry.ErrUnsupported):
		return t, false, err
	}
	rs.full()
	if rs.ferr != nil {
		return t, false, rs.ferr
	}
	t, found = rs.byName[name]
	return t, found, nil
}

// manifest returns the tags that point at a digest and whether it is locked.
func (rs *resolver) manifest(digest string) (tags []string, locked bool, err error) {
	m, err := rs.g.p.LookupManifest(rs.ctx, rs.repo, digest)
	switch {
	case err == nil:
		return m.Tags, m.Locked, nil
	case is404(err):
		return nil, false, nil
	case !errors.Is(err, registry.ErrUnsupported):
		return nil, false, err
	}
	rs.full()
	if rs.ferr != nil {
		return nil, false, rs.ferr
	}
	return rs.byDigest[digest], rs.lockedMan[digest], nil
}

// runDeletes resolves each item against current registry state (lock state,
// digest, shared-manifest collateral) and then executes with 5 workers.
func (s *Server) runDeletes(r *http.Request, id string, g *reg, repo string, items []item, dry bool) []result {
	ctx := registry.WithTagMemo(r.Context())
	rs := &resolver{s: s, ctx: ctx, id: id, repo: repo, g: g}
	// One delete per digest: selected tags that share a manifest must not
	// race to delete it twice (the loser would see 404 and report failure).
	type once struct {
		sync.Once
		err error
	}
	var omu sync.Mutex
	onces := map[string]*once{}
	deleteOnce := func(digest string) (first bool, err error) {
		omu.Lock()
		o := onces[digest]
		if o == nil {
			o = &once{}
			onces[digest] = o
		}
		omu.Unlock()
		o.Do(func() { first = true; o.err = g.p.DeleteManifest(ctx, repo, digest) })
		return first, o.err
	}
	selected := map[string]bool{}
	for _, it := range items {
		if it.Tag != "" {
			selected[it.Tag] = true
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
				t, found, err := rs.tag(it.Tag)
				switch {
				case err != nil:
					res.Status, res.Error = "failed", "could not read tag: "+err.Error()
					return
				case !found:
					res.Status, res.Error = "skipped", "tag no longer exists"
					return
				case t.Locked:
					res.Status, res.Error = "skipped", "tag is locked (deleteEnabled/writeEnabled is false)"
					return
				}
				digest = t.Digest
			}
			if it.Mode == "manifest" {
				res.Digest = digest
				tags, locked, err := rs.manifest(digest)
				if err != nil {
					res.Status, res.Error = "failed", "could not read manifest: "+err.Error()
					return
				}
				if locked {
					res.Status, res.Error = "skipped", "manifest is locked"
					return
				}
				// Tagged or not, a manifest an index points at must stay.
				parent, checked, err := rs.indexChild(digest, len(tags) == 0)
				if err != nil {
					res.Status, res.Error = "failed", "could not check image indexes: "+err.Error()
					return
				}
				if parent {
					res.Status, res.Error = "skipped", "platform manifest of a multi-arch image index (deleting it would break that image)"
					return
				}
				if !checked {
					res.Warning = "not checked against multi-arch image indexes yet (large repository; the scan continues in the background)"
				}
				for _, n := range tags {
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
				var first bool
				if first, err = deleteOnce(digest); !first {
					if err != nil {
						res.Status, res.Error = "failed", err.Error()
					} else {
						res.Status = "ok" // removed together with another selected tag
					}
					return
				}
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
		// The index scan survives ordinary deletes (they can only shrink what
		// indexes reference), but not the delete of an index itself: its
		// platform manifests are free to go now.
		if set, ok := s.kids.Peek(cacheKey(id, repo)); ok {
			for _, x := range out {
				if x.Status == "ok" && set.indexes[x.Digest] {
					s.kids.InvalidatePrefix(cacheKey(id, repo))
					break
				}
			}
		}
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
