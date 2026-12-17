package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

// armEndpoint is the Azure Resource Manager endpoint per cloud.
var armEndpoint = map[string]string{
	"":       "https://management.azure.com",
	"public": "https://management.azure.com",
	"usgov":  "https://management.usgovcloudapi.net",
	"china":  "https://management.chinacloudapi.cn",
}

const armUsageAPIVersion = "2023-07-01"

// armStorage reads a registry's storage use from the Azure management plane
// (Registries - List Usages). It is the deduplicated figure the portal shows;
// for a geo-replicated registry it is the home region's.
type armStorage struct {
	hc         *http.Client
	cred       azcore.TokenCredential
	endpoint   string
	resourceID string
}

// WithStorage makes StorageUsed read the registry's storage use from the
// Azure management API at endpoint (e.g. https://management.azure.com).
func (a *ACR) WithStorage(hc *http.Client, cred azcore.TokenCredential, endpoint, resourceID string) *ACR {
	a.arm = &armStorage{hc: hc, cred: cred, endpoint: strings.TrimRight(endpoint, "/"), resourceID: resourceID}
	return a
}

// HasStorage reports whether StorageUsed is configured.
func (a *ACR) HasStorage() bool { return a.arm != nil }

// StorageUsed returns the bytes the registry stores (one request).
func (a *ACR) StorageUsed(ctx context.Context) (int64, error) {
	if a.arm == nil {
		return 0, ErrUnsupported
	}
	return a.arm.used(ctx)
}

func (s *armStorage) used(ctx context.Context) (int64, error) {
	tok, err := s.cred.GetToken(ctx, policy.TokenRequestOptions{Scopes: []string{s.endpoint + "/.default"}})
	if err != nil {
		return 0, fmt.Errorf("acquiring Azure management token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.endpoint+s.resourceID+"/listUsages?api-version="+armUsageAPIVersion, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+tok.Token)
	req.Header.Set("Accept", "application/json")
	resp, err := s.hc.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error struct{ Code, Message string } `json:"error"`
		}
		msg := http.StatusText(resp.StatusCode)
		if json.Unmarshal(b, &e) == nil && e.Error.Code != "" {
			msg = e.Error.Code + ": " + e.Error.Message
		}
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
			msg += " (the identity needs Reader on the registry resource)"
		}
		return 0, &APIError{Status: resp.StatusCode, Message: "Azure management API: " + msg}
	}
	var r struct {
		Value []struct {
			Name         string `json:"name"`
			CurrentValue int64  `json:"currentValue"`
			Unit         string `json:"unit"`
		} `json:"value"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return 0, fmt.Errorf("Azure management API: %w", err)
	}
	for _, u := range r.Value {
		if strings.EqualFold(u.Name, "Size") {
			return u.CurrentValue, nil
		}
	}
	return 0, fmt.Errorf("Azure management API: no Size usage reported")
}
