// Package auth implements inbound (user -> OCILens) authentication.
package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"

	"ocilens/internal/config"
)

type ctxKey struct{}

// Actor returns the authenticated principal recorded by the middleware.
func Actor(ctx context.Context) string {
	if s, ok := ctx.Value(ctxKey{}).(string); ok {
		return s
	}
	return "anonymous"
}

// Middleware wraps next. Paths in public bypass authentication (probes).
func Middleware(cfg config.Auth, public func(*http.Request) bool, next http.Handler) http.Handler {
	with := func(r *http.Request, who string) *http.Request {
		return r.WithContext(context.WithValue(r.Context(), ctxKey{}, who))
	}
	switch cfg.Mode {
	case "basic":
		wantU := sha256.Sum256([]byte(cfg.Basic.Username))
		wantP := sha256.Sum256([]byte(cfg.Basic.Password))
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if public(r) {
				next.ServeHTTP(w, r)
				return
			}
			u, p, ok := r.BasicAuth()
			gotU, gotP := sha256.Sum256([]byte(u)), sha256.Sum256([]byte(p))
			okU := subtle.ConstantTimeCompare(gotU[:], wantU[:])
			okP := subtle.ConstantTimeCompare(gotP[:], wantP[:])
			if !ok || okU&okP != 1 {
				w.Header().Set("WWW-Authenticate", `Basic realm="OCILens", charset="UTF-8"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, with(r, u))
		})
	case "proxy":
		headers := []string{"X-OCILens-User", "X-Auth-Request-Email", "X-Auth-Request-User", "X-Forwarded-User"}
		if h := cfg.Proxy.UserHeader; h != "" {
			headers = []string{h}
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if public(r) {
				next.ServeHTTP(w, r)
				return
			}
			for _, h := range headers {
				if v := strings.TrimSpace(r.Header.Get(h)); v != "" {
					next.ServeHTTP(w, with(r, v))
					return
				}
			}
			http.Error(w, "unauthorized: no identity header from the authenticating proxy", http.StatusUnauthorized)
		})
	default:
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { next.ServeHTTP(w, with(r, "anonymous")) })
	}
}
