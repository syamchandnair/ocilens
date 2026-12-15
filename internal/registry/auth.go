package registry

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

// TokenAuth implements the Docker token flow with optional basic credentials.
// With empty credentials it fetches anonymous pull tokens. For a "basic"
// challenge it answers with the credentials directly.
type TokenAuth struct{ Username, Password string }

func (a TokenAuth) Authorize(ctx context.Context, hc *http.Client, ch Challenge) (string, time.Time, error) {
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte(a.Username+":"+a.Password))
	if ch.Scheme == "basic" {
		if a.Username == "" {
			return "", time.Time{}, fmt.Errorf("registry requires credentials")
		}
		return basic, time.Time{}, nil
	}
	realm, err := url.Parse(ch.Realm)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("invalid token realm %q: %w", ch.Realm, err)
	}
	q := realm.Query() // keep parameters the realm already carries
	if ch.Service != "" {
		q.Set("service", ch.Service)
	}
	if ch.Scope != "" {
		q.Set("scope", ch.Scope)
	}
	realm.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return "", time.Time{}, err
	}
	if a.Username != "" {
		req.Header.Set("Authorization", basic)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", time.Time{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", time.Time{}, errorFrom(resp)
	}
	var tr struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tr); err != nil {
		return "", time.Time{}, err
	}
	tok := tr.Token
	if tok == "" {
		tok = tr.AccessToken
	}
	if tok == "" {
		return "", time.Time{}, fmt.Errorf("token endpoint returned no token")
	}
	if tr.ExpiresIn == 0 {
		tr.ExpiresIn = 60
	}
	return "Bearer " + tok, time.Now().Add(time.Duration(tr.ExpiresIn) * time.Second), nil
}

// EntraAuth authenticates to ACR with a Microsoft Entra ID credential
// (workload identity, managed identity, service principal, az CLI, ...). It
// performs the ACR token exchange server-side, so no browser CORS or
// docker-login step is involved:
//
//	AAD access token -> POST /oauth2/exchange -> ACR refresh token
//	ACR refresh token -> POST /oauth2/token (scope) -> ACR access token
type EntraAuth struct {
	Cred     azcore.TokenCredential
	Audience string // e.g. https://containerregistry.azure.net

	mu         sync.Mutex
	refresh    string
	refreshExp time.Time
	refreshFor string
}

func (e *EntraAuth) Authorize(ctx context.Context, hc *http.Client, ch Challenge) (string, time.Time, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if ch.Scheme != "bearer" {
		return "", time.Time{}, fmt.Errorf("ACR returned a %q challenge; Entra auth needs a bearer challenge", ch.Scheme)
	}
	if ch.Service == "" || ch.Realm == "" {
		return "", time.Time{}, fmt.Errorf("incomplete ACR challenge")
	}
	rt, err := e.refreshToken(ctx, hc, ch)
	if err != nil {
		return "", time.Time{}, err
	}
	form := url.Values{"grant_type": {"refresh_token"}, "service": {ch.Service}, "refresh_token": {rt}}
	if ch.Scope != "" {
		form.Set("scope", ch.Scope)
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := postForm(ctx, hc, ch.Realm, form, &out); err != nil {
		return "", time.Time{}, fmt.Errorf("ACR token request: %w", err)
	}
	return "Bearer " + out.AccessToken, jwtExpiry(out.AccessToken, 5*time.Minute), nil
}

func (e *EntraAuth) refreshToken(ctx context.Context, hc *http.Client, ch Challenge) (string, error) {
	if e.refresh != "" && e.refreshFor == ch.Service && time.Now().Add(time.Minute).Before(e.refreshExp) {
		return e.refresh, nil
	}
	aad, err := e.Cred.GetToken(ctx, policy.TokenRequestOptions{Scopes: []string{strings.TrimRight(e.Audience, "/") + "/.default"}})
	if err != nil {
		return "", fmt.Errorf("acquiring Entra ID token: %w", err)
	}
	u, err := url.Parse(ch.Realm)
	if err != nil {
		return "", err
	}
	u.Path, u.RawQuery = "/oauth2/exchange", ""
	var out struct {
		RefreshToken string `json:"refresh_token"`
	}
	form := url.Values{"grant_type": {"access_token"}, "service": {ch.Service}, "access_token": {aad.Token}}
	if err := postForm(ctx, hc, u.String(), form, &out); err != nil {
		return "", fmt.Errorf("ACR token exchange: %w", err)
	}
	e.refresh, e.refreshFor = out.RefreshToken, ch.Service
	e.refreshExp = jwtExpiry(out.RefreshToken, time.Hour)
	return e.refresh, nil
}

func postForm(ctx context.Context, hc *http.Client, u string, form url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return errorFrom(resp)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

// jwtExpiry reads the exp claim without verifying the token.
func jwtExpiry(tok string, fallback time.Duration) time.Time {
	parts := strings.Split(tok, ".")
	if len(parts) >= 2 {
		if b, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil {
			var c struct {
				Exp int64 `json:"exp"`
			}
			if json.Unmarshal(b, &c) == nil && c.Exp > 0 {
				return time.Unix(c.Exp, 0)
			}
		}
	}
	return time.Now().Add(fallback)
}
