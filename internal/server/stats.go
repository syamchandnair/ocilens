package server

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"stowage/internal/registry"
)

// Dashboard statistics are gathered in the background, one registry at a time,
// with bounded concurrency. ACR offers per-repository tag/manifest counts in a
// single call, so no tag or manifest is ever listed to build the dashboard.

const (
	staleAfter     = 180 * 24 * time.Hour
	topN           = 10
	retryAfterFail = time.Minute
	dirtyCooldown  = time.Minute
)

// Activity buckets by age of the last update.
var ageBounds = []time.Duration{7 * 24 * time.Hour, 30 * 24 * time.Hour, 90 * 24 * time.Hour, 180 * 24 * time.Hour, 365 * 24 * time.Hour}
var ageLabels = []string{"< 7 days", "7–30 days", "30–90 days", "90–180 days", "180 days – 1 year", "> 1 year"}

type repoRow struct {
	Registry  string     `json:"registry"`
	Repo      string     `json:"repo"`
	Tags      int        `json:"tags"`
	Manifests int        `json:"manifests"`
	UpdatedAt *time.Time `json:"updatedAt,omitempty"`
	CreatedAt *time.Time `json:"createdAt,omitempty"`
}

// mapCell is one repository in the fleet map: name, tag count and the age
// bucket of its last update (-1 when unknown).
type mapCell struct {
	R string `json:"r"`
	T int    `json:"t"`
	A int    `json:"a"`
}

const mapMax = 300

type regStats struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	Type        string     `json:"type"`
	Host        string     `json:"host"`
	AllowDelete bool       `json:"allowDelete"`
	Detail      bool       `json:"detail"`          // false: only the repository count is available (generic OCI)
	State       string     `json:"state"`           // idle | collecting | done | error
	Error       string     `json:"error,omitempty"` // set when state == error
	Done        int        `json:"done"`
	Total       int        `json:"total"`
	Failed      int        `json:"failed"` // repositories whose counters could not be read
	Repos       int        `json:"repos"`
	Tags        int64      `json:"tags"`
	Manifests   int64      `json:"manifests"`
	StaleRepos  int        `json:"staleRepos"`
	Age         []int      `json:"age"`
	Top         []repoRow  `json:"top"`
	Recent      []repoRow  `json:"recent"`
	Stale       []repoRow  `json:"stale"`
	Map         []mapCell  `json:"map"`       // largest repositories, compact, for the fleet map
	MapOthers   int        `json:"mapOthers"` // repositories not in Map
	CollectedAt *time.Time `json:"collectedAt,omitempty"`

	attempted time.Time
	dirty     bool
}

type statsStore struct {
	mu sync.Mutex
	m  map[string]*regStats
}

func (s *Server) initStats() {
	s.stats = &statsStore{m: map[string]*regStats{}}
	for _, id := range s.order {
		i := s.regs[id].p.Info()
		s.stats.m[id] = &regStats{ID: id, Name: i.Name, Type: i.Type, Host: i.Host, AllowDelete: s.regs[id].allowDelete,
			Detail: i.Capabilities.RepoStats, State: "idle", Age: make([]int, len(ageLabels))}
	}
}

// markStatsDirty is called after a mutation so the next dashboard view refreshes.
func (s *Server) markStatsDirty(id string) {
	s.stats.mu.Lock()
	if st := s.stats.m[id]; st != nil {
		st.dirty = true
	}
	s.stats.mu.Unlock()
}

// maybeCollect starts a collection if one is due. Never blocks.
func (s *Server) maybeCollect(id string, force bool) {
	st := s.stats.m[id]
	s.stats.mu.Lock()
	defer s.stats.mu.Unlock()
	if st.State == "collecting" {
		return
	}
	now := time.Now()
	due := false
	switch {
	case force:
		due = true
	case st.State == "idle":
		due = s.cfg.Server.Stats == "auto"
	case st.State == "error":
		due = s.cfg.Server.Stats == "auto" && now.Sub(st.attempted) > retryAfterFail
	case st.State == "done" && st.dirty:
		due = now.Sub(st.attempted) > dirtyCooldown
	case st.State == "done":
		due = s.cfg.Server.Stats == "auto" && st.CollectedAt != nil && now.Sub(*st.CollectedAt) > s.cfg.Server.StatsTTL
	}
	if !due {
		return
	}
	st.State, st.Done, st.Total, st.Error, st.attempted, st.dirty = "collecting", 0, 0, "", now, false
	go s.collect(id)
}

func (s *Server) collect(id string) {
	g := s.regs[id]
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancel()
	fail := func(err error) {
		s.stats.mu.Lock()
		st := s.stats.m[id]
		st.State, st.Error = "error", err.Error()
		s.stats.mu.Unlock()
	}

	repos, err := s.repoList(ctx, id, true)
	if err != nil {
		fail(err)
		return
	}
	s.stats.mu.Lock()
	s.stats.m[id].Total = len(repos)
	s.stats.mu.Unlock()

	var (
		rows   = make([]*registry.RepoStats, len(repos))
		done   atomic.Int64
		failed atomic.Int64
		lastEr atomic.Value
	)
	if g.p.Info().Capabilities.RepoStats {
		var wg sync.WaitGroup
		work := make(chan int)
		for w := 0; w < s.cfg.Server.StatsWorkers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range work {
					rs, err := g.p.RepoStats(ctx, repos[i])
					if err != nil {
						failed.Add(1)
						lastEr.Store(err.Error())
					} else {
						rows[i] = rs
					}
					done.Add(1)
				}
			}()
		}
		tick := time.NewTicker(300 * time.Millisecond)
		stop := make(chan struct{})
		go func() { // publish progress without taking the lock per repository
			for {
				select {
				case <-tick.C:
					s.stats.mu.Lock()
					s.stats.m[id].Done, s.stats.m[id].Failed = int(done.Load()), int(failed.Load())
					s.stats.mu.Unlock()
				case <-stop:
					return
				}
			}
		}()
	feed:
		for i := range repos {
			select {
			case work <- i:
			case <-ctx.Done():
				break feed
			}
		}
		close(work)
		wg.Wait()
		tick.Stop()
		close(stop)
		if err := ctx.Err(); err != nil {
			fail(errors.New("collection timed out"))
			return
		}
		if len(repos) > 0 && int(failed.Load()) == len(repos) {
			msg, _ := lastEr.Load().(string)
			fail(errors.New("could not read repository metadata: " + msg))
			return
		}
	}

	// Aggregate.
	now := time.Now()
	out := &regStats{Repos: len(repos), Failed: int(failed.Load()), Age: make([]int, len(ageLabels))}
	var all []repoRow
	for i, rs := range rows {
		if rs == nil {
			continue
		}
		out.Tags += int64(rs.TagCount)
		out.Manifests += int64(rs.ManifestCount)
		all = append(all, repoRow{Registry: id, Repo: repos[i], Tags: rs.TagCount, Manifests: rs.ManifestCount, UpdatedAt: rs.UpdatedAt, CreatedAt: rs.CreatedAt})
		if rs.UpdatedAt != nil {
			age := now.Sub(*rs.UpdatedAt)
			b := len(ageBounds)
			for j, bound := range ageBounds {
				if age < bound {
					b = j
					break
				}
			}
			out.Age[b]++
			if age >= staleAfter {
				out.StaleRepos++
			}
		}
	}
	out.Top = topRows(all, func(a, b repoRow) bool { return a.Tags > b.Tags }, nil)
	{
		sorted := append([]repoRow(nil), all...)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i].Tags > sorted[j].Tags })
		n := min(len(sorted), mapMax)
		out.Map = make([]mapCell, 0, n)
		for _, r := range sorted[:n] {
			a := -1
			if r.UpdatedAt != nil {
				a = len(ageBounds)
				for j, bound := range ageBounds {
					if now.Sub(*r.UpdatedAt) < bound {
						a = j
						break
					}
				}
			}
			out.Map = append(out.Map, mapCell{R: r.Repo, T: r.Tags, A: a})
		}
		out.MapOthers = len(sorted) - n
	}
	out.Recent = topRows(all, func(a, b repoRow) bool { return upd(a).After(upd(b)) }, func(r repoRow) bool { return r.UpdatedAt != nil })
	out.Stale = topRows(all, func(a, b repoRow) bool { return upd(a).Before(upd(b)) }, func(r repoRow) bool {
		return r.UpdatedAt != nil && now.Sub(*r.UpdatedAt) >= staleAfter
	})

	s.stats.mu.Lock()
	st := s.stats.m[id]
	st.State, st.Error, st.Done, st.Total, st.Failed = "done", "", len(repos), len(repos), out.Failed
	st.Repos, st.Tags, st.Manifests, st.StaleRepos, st.Age = out.Repos, out.Tags, out.Manifests, out.StaleRepos, out.Age
	st.Top, st.Recent, st.Stale = out.Top, out.Recent, out.Stale
	st.Map, st.MapOthers = out.Map, out.MapOthers
	st.CollectedAt = &now
	s.stats.mu.Unlock()
}

func upd(r repoRow) time.Time {
	if r.UpdatedAt == nil {
		return time.Time{}
	}
	return *r.UpdatedAt
}

func topRows(rows []repoRow, less func(a, b repoRow) bool, keep func(repoRow) bool) []repoRow {
	var f []repoRow
	for _, r := range rows {
		if keep == nil || keep(r) {
			f = append(f, r)
		}
	}
	sort.SliceStable(f, func(i, j int) bool { return less(f[i], f[j]) })
	if len(f) > topN {
		f = f[:topN]
	}
	if f == nil {
		f = []repoRow{}
	}
	return f
}

type statsTotals struct {
	Registries int   `json:"registries"`
	Writable   int   `json:"writable"`
	Repos      int   `json:"repos"`
	Tags       int64 `json:"tags"`
	Manifests  int64 `json:"manifests"`
	StaleRepos int   `json:"staleRepos"`
	Collecting int   `json:"collecting"`
	Errors     int   `json:"errors"`
	Age        []int `json:"age"`
}

// handleStats returns the current snapshot and kicks off any due collections.
func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	for _, id := range s.order {
		s.maybeCollect(id, false)
	}
	s.writeStats(w)
}

func (s *Server) handleStatsRefresh(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Registry string `json:"registry"`
	}
	if r.ContentLength != 0 && !decode(w, r, &req) {
		return
	}
	if req.Registry != "" {
		if _, ok := s.regs[req.Registry]; !ok {
			writeErr(w, 404, "unknown registry")
			return
		}
	}
	for _, id := range s.order {
		if req.Registry == "" || req.Registry == id {
			s.maybeCollect(id, true)
		}
	}
	s.writeStats(w)
}

func (s *Server) writeStats(w http.ResponseWriter) {
	s.stats.mu.Lock()
	regs := make([]regStats, 0, len(s.order))
	for _, id := range s.order {
		cp := *s.stats.m[id]
		cp.Age = append([]int(nil), cp.Age...)
		regs = append(regs, cp)
	}
	s.stats.mu.Unlock()

	t := statsTotals{Registries: len(regs), Age: make([]int, len(ageLabels))}
	var top, recent, stale []repoRow
	for _, st := range regs {
		if st.AllowDelete {
			t.Writable++
		}
		switch st.State {
		case "collecting":
			t.Collecting++
		case "error":
			t.Errors++
		}
		t.Repos += st.Repos
		t.Tags += st.Tags
		t.Manifests += st.Manifests
		t.StaleRepos += st.StaleRepos
		for i, n := range st.Age {
			t.Age[i] += n
		}
		top, recent, stale = append(top, st.Top...), append(recent, st.Recent...), append(stale, st.Stale...)
	}
	writeJSON(w, 200, map[string]any{
		"mode": s.cfg.Server.Stats, "ttlSeconds": int(s.cfg.Server.StatsTTL.Seconds()), "ageLabels": ageLabels, "staleDays": int(staleAfter.Hours() / 24),
		"totals": t, "registries": regs,
		"top":    topRows(top, func(a, b repoRow) bool { return a.Tags > b.Tags }, nil),
		"recent": topRows(recent, func(a, b repoRow) bool { return upd(a).After(upd(b)) }, nil),
		"stale":  topRows(stale, func(a, b repoRow) bool { return upd(a).Before(upd(b)) }, nil),
	})
}
