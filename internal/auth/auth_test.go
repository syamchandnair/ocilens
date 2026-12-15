package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"stowage/internal/config"
)

func run(cfg config.Auth, mut func(*http.Request), path string) *httptest.ResponseRecorder {
	h := Middleware(cfg, func(r *http.Request) bool { return r.URL.Path == "/healthz" },
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(Actor(r.Context()))) }))
	r := httptest.NewRequest("GET", path, nil)
	if mut != nil {
		mut(r)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestBasic(t *testing.T) {
	var cfg config.Auth
	cfg.Mode, cfg.Basic.Username, cfg.Basic.Password = "basic", "admin", "pw"
	if w := run(cfg, nil, "/"); w.Code != 401 || w.Header().Get("WWW-Authenticate") == "" {
		t.Fatalf("no creds: %d", w.Code)
	}
	if w := run(cfg, func(r *http.Request) { r.SetBasicAuth("admin", "nope") }, "/"); w.Code != 401 {
		t.Fatalf("bad pw: %d", w.Code)
	}
	if w := run(cfg, func(r *http.Request) { r.SetBasicAuth("admin", "pw") }, "/"); w.Code != 200 || w.Body.String() != "admin" {
		t.Fatalf("good: %d %s", w.Code, w.Body)
	}
	if w := run(cfg, nil, "/healthz"); w.Code != 200 {
		t.Fatal("probes must bypass auth")
	}
}

func TestProxy(t *testing.T) {
	cfg := config.Auth{Mode: "proxy"}
	if w := run(cfg, nil, "/"); w.Code != 401 {
		t.Fatal("missing header must be rejected")
	}
	if w := run(cfg, func(r *http.Request) { r.Header.Set("X-Auth-Request-Email", "a@b.c") }, "/"); w.Body.String() != "a@b.c" {
		t.Fatalf("actor: %s", w.Body)
	}
}
