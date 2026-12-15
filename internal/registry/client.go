package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Challenge is a parsed WWW-Authenticate challenge.
type Challenge struct {
	Scheme  string // "bearer" or "basic"
	Realm   string
	Service string
	Scope   string
}

func (c Challenge) key() string { return c.Scheme + "|" + c.Realm + "|" + c.Service + "|" + c.Scope }

var challengeParam = regexp.MustCompile(`(\w+)="([^"]*)"`)

func parseChallenges(h http.Header) (Challenge, bool) {
	var best Challenge
	found := false
	for _, v := range h.Values("Www-Authenticate") {
		scheme, rest, _ := strings.Cut(strings.TrimSpace(v), " ")
		ch := Challenge{Scheme: strings.ToLower(scheme)}
		for _, m := range challengeParam.FindAllStringSubmatch(rest, -1) {
			switch strings.ToLower(m[1]) {
			case "realm":
				ch.Realm = m[2]
			case "service":
				ch.Service = m[2]
			case "scope":
				ch.Scope = m[2]
			}
		}
		if ch.Scheme != "bearer" && ch.Scheme != "basic" {
			continue
		}
		if !found || ch.Scheme == "bearer" {
			best, found = ch, true
		}
	}
	return best, found
}

// Authenticator turns a challenge into an Authorization header value.
type Authenticator interface {
	Authorize(ctx context.Context, hc *http.Client, ch Challenge) (header string, expires time.Time, err error)
}

// APIError is a non-2xx response from a registry.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("registry returned %d: %s", e.Status, e.Message)
}

type cachedAuth struct {
	header  string
	expires time.Time
}

// Client is a small authenticated HTTP client for registry APIs. It follows
// the Docker token-auth challenge flow and caches tokens by scope.
type Client struct {
	base *url.URL
	hc   *http.Client
	auth Authenticator

	mu     sync.Mutex
	chal   map[string]Challenge  // request key -> last challenge (preemptive auth)
	tokens map[string]cachedAuth // challenge key -> header
}

func NewClient(base *url.URL, hc *http.Client, auth Authenticator) *Client {
	return &Client{base: base, hc: hc, auth: auth, chal: map[string]Challenge{}, tokens: map[string]cachedAuth{}}
}

var repoInPath = regexp.MustCompile(`^/(?:v2|acr/v1)/(.+?)/(?:manifests|tags|blobs|_tags|_manifests)(?:/|$)`)

// requestKey groups requests that share an auth scope.
func requestKey(method, p string) string {
	path, _, _ := strings.Cut(p, "?")
	class := "r"
	if method != http.MethodGet && method != http.MethodHead {
		class = "w"
	}
	switch {
	case path == "/v2/_catalog" || path == "/acr/v1/_catalog":
		return class + "|catalog"
	case path == "/v2/" || path == "/v2":
		return class + "|ping"
	}
	if m := repoInPath.FindStringSubmatch(path); m != nil {
		return class + "|" + m[1]
	}
	if strings.HasPrefix(path, "/acr/v1/") { // DELETE /acr/v1/{repo}
		return class + "|" + strings.TrimPrefix(path, "/acr/v1/")
	}
	return class + "|" + path
}

func (c *Client) authorize(ctx context.Context, ch Challenge, force bool) (string, error) {
	if c.auth == nil {
		return "", fmt.Errorf("registry requires authentication but none is configured")
	}
	k := ch.key()
	c.mu.Lock()
	if ca, ok := c.tokens[k]; ok && !force && (ca.expires.IsZero() || time.Now().Add(30*time.Second).Before(ca.expires)) {
		c.mu.Unlock()
		return ca.header, nil
	}
	c.mu.Unlock()
	h, exp, err := c.auth.Authorize(ctx, c.hc, ch)
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	c.tokens[k] = cachedAuth{h, exp}
	c.mu.Unlock()
	return h, nil
}

func (c *Client) send(ctx context.Context, method, p string, hdr http.Header, body []byte, authz string) (*http.Response, error) {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	u, err := c.resolve(p)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, u, r)
	if err != nil {
		return nil, err
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	if authz != "" {
		req.Header.Set("Authorization", authz)
	}
	req.Header.Set("User-Agent", "ocilens/1.0")
	return c.hc.Do(req)
}

// resolve joins an API path onto the registry base URL. p is built from
// validated names and cursors, but as a last line of defence the result must
// still point at the configured registry (same scheme and host).
func (c *Client) resolve(p string) (string, error) {
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") {
		return "", &APIError{Status: 400, Message: "invalid upstream path"}
	}
	u, err := url.Parse(strings.TrimRight(c.base.String(), "/") + p)
	if err != nil || u.Scheme != c.base.Scheme || u.Host != c.base.Host || u.User != nil {
		return "", &APIError{Status: 400, Message: "invalid upstream path"}
	}
	return u.String(), nil
}

// Do performs a request, transparently answering 401 challenges once.
func (c *Client) Do(ctx context.Context, method, p string, hdr http.Header, body []byte) (*http.Response, error) {
	key := requestKey(method, p)
	c.mu.Lock()
	prev, havePrev := c.chal[key]
	c.mu.Unlock()
	var authz string
	if havePrev {
		if a, err := c.authorize(ctx, prev, false); err == nil {
			authz = a
		}
	}
	resp, err := c.sendRetry(ctx, method, p, hdr, body, authz)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	ch, ok := parseChallenges(resp.Header)
	if !ok {
		return resp, nil
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	c.mu.Lock()
	c.chal[key] = ch
	c.mu.Unlock()
	a, err := c.authorize(ctx, ch, true)
	if err != nil {
		return nil, fmt.Errorf("authenticating to registry: %w", err)
	}
	return c.sendRetry(ctx, method, p, hdr, body, a)
}

// sendRetry retries throttled (429) and transiently unavailable (503)
// responses with exponential backoff and jitter, honouring Retry-After.
func (c *Client) sendRetry(ctx context.Context, method, p string, hdr http.Header, body []byte, authz string) (*http.Response, error) {
	const maxRetries = 4
	delay := 500 * time.Millisecond
	for attempt := 0; ; attempt++ {
		resp, err := c.send(ctx, method, p, hdr, body, authz)
		if err != nil || attempt >= maxRetries || (resp.StatusCode != 429 && resp.StatusCode != 503) {
			return resp, err
		}
		wait := delay + time.Duration(rand.Int63n(int64(delay)/2+1))
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s >= 0 && s <= 30 {
			wait = time.Duration(s) * time.Second
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		delay *= 2
	}
}

func errorFrom(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	msg := strings.TrimSpace(string(b))
	var e struct {
		Errors []struct{ Code, Message string } `json:"errors"`
	}
	if json.Unmarshal(b, &e) == nil && len(e.Errors) > 0 {
		parts := make([]string, 0, len(e.Errors))
		for _, x := range e.Errors {
			parts = append(parts, strings.TrimSpace(x.Code+": "+x.Message))
		}
		msg = strings.Join(parts, "; ")
	}
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}
	return &APIError{Status: resp.StatusCode, Message: msg}
}

// getJSON GETs p and decodes the JSON body into out; it returns the headers.
func (c *Client) getJSON(ctx context.Context, p string, out any) (http.Header, error) {
	resp, err := c.Do(ctx, http.MethodGet, p, nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, errorFrom(resp)
	}
	if out != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(out); err != nil {
			return nil, fmt.Errorf("decoding %s: %w", p, err)
		}
	}
	return resp.Header, nil
}

// expect performs a request that must return 2xx and discards the body.
func (c *Client) expect(ctx context.Context, method, p string, hdr http.Header, body []byte) error {
	resp, err := c.Do(ctx, method, p, hdr, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return errorFrom(resp)
	}
	io.Copy(io.Discard, resp.Body)
	return nil
}

var linkNext = regexp.MustCompile(`<([^>]+)>\s*;\s*rel="?next"?`)

// nextLink extracts the rel="next" target of a Link header as a path+query.
func nextLink(h http.Header) string {
	m := linkNext.FindStringSubmatch(h.Get("Link"))
	if m == nil {
		return ""
	}
	u, err := url.Parse(m[1])
	if err != nil {
		return ""
	}
	return u.RequestURI()
}

func escRepo(repo string) string {
	parts := strings.Split(repo, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// PageBudget bounds how long one page request may keep fetching upstream pages
// to fill itself. Whatever was fetched is returned with a cursor to resume.
var PageBudget = 8 * time.Second

// pageLoop fetches successive Link-paginated pages starting at start until at
// least limit items were handled or PageBudget elapsed. It returns the path of
// the next page ("" at the end), which doubles as the client-facing cursor.
func pageLoop[R any](ctx context.Context, c *Client, start string, limit int, handle func(R) int) (string, error) {
	deadline := time.Now().Add(PageBudget)
	total := 0
	for next := start; next != ""; {
		var r R
		h, err := c.getJSON(ctx, next, &r)
		if err != nil {
			return "", err
		}
		total += handle(r)
		next = nextLink(h)
		if next != "" && (total >= limit || time.Now().After(deadline)) {
			return next, nil
		}
	}
	return "", nil
}

// cursorLast matches the "last" marker of an ACR page: a tag name or digest.
var cursorLast = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.:-]{0,140}$`)

// resumePath turns a client-supplied cursor (the next-page link handed out
// earlier) back into an upstream path. The cursor is never used as-is: it
// must address the expected endpoint, and its query is rebuilt from an
// allow-list of validated parameters.
func resumePath(cursor, prefix, first string) (string, error) {
	if cursor == "" {
		return first, nil
	}
	bad := &APIError{Status: 400, Message: "invalid cursor"}
	rest, ok := strings.CutPrefix(cursor, prefix)
	if !ok || len(cursor) > 2048 {
		return "", bad
	}
	in, err := url.ParseQuery(rest)
	if err != nil {
		return "", bad
	}
	out := url.Values{}
	for k, vs := range in {
		if len(vs) != 1 {
			return "", bad
		}
		switch v := vs[0]; k {
		case "n":
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 1000 {
				return "", bad
			}
			out.Set("n", strconv.Itoa(n))
		case "orderby":
			switch v {
			case "timedesc", "timeasc":
				out.Set("orderby", v)
			default:
				return "", bad
			}
		case "last":
			if !cursorLast.MatchString(v) {
				return "", bad
			}
			out.Set("last", v)
		default:
			return "", bad
		}
	}
	return prefix + out.Encode(), nil
}

func clampLimit(limit, def, max int) int {
	if limit <= 0 {
		return def
	}
	if limit > max {
		return max
	}
	return limit
}
