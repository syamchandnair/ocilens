package registry

import (
	"crypto/tls"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"

	"ocilens/internal/config"
)

var acrAudience = map[string]string{
	"":       "https://containerregistry.azure.net",
	"public": "https://containerregistry.azure.net",
	"usgov":  "https://containerregistry.azure.us",
	"china":  "https://containerregistry.azure.cn",
}

// New builds a Provider from configuration.
func New(rc config.Registry) (Provider, error) {
	raw := rc.URL
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("registry %q: invalid url %q", rc.ID, rc.URL)
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if rc.InsecureSkipVerify {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // explicit opt-in per registry
	}
	hc := &http.Client{Transport: tr, Timeout: 90 * time.Second}

	var auth Authenticator
	if rc.Type == "ghcr" && rc.AuthType == "" && rc.Password != "" {
		rc.AuthType = "token" // a PAT works for both the registry and the Packages API
	}
	switch rc.AuthType {
	case "", "none":
		auth = TokenAuth{} // anonymous: public registries still hand out pull tokens
	case "basic", "token":
		auth = TokenAuth{Username: rc.Username, Password: rc.Password}
	case "default_azure_credential", "workload_identity", "managed_identity", "client_secret", "azure_cli":
		if rc.Type != "acr" {
			return nil, fmt.Errorf("registry %q: authType %q is only valid for type acr", rc.ID, rc.AuthType)
		}
		cred, err := azureCredential(rc)
		if err != nil {
			return nil, fmt.Errorf("registry %q: %w", rc.ID, err)
		}
		aud, ok := acrAudience[rc.Cloud]
		if !ok {
			return nil, fmt.Errorf("registry %q: cloud %q is not public|usgov|china", rc.ID, rc.Cloud)
		}
		auth = &EntraAuth{Cred: cred, Audience: aud}
	default:
		return nil, fmt.Errorf("registry %q: unknown authType %q", rc.ID, rc.AuthType)
	}

	info := Info{ID: rc.ID, Name: rc.Name, Host: u.Host}
	c := NewClient(u, hc, auth)
	switch rc.Type {
	case "acr":
		return NewACR(info, c), nil
	case "ghcr":
		var api *ghAPI
		if rc.Owner != "" && rc.Password != "" {
			if api, err = newGHAPI(rc.APIURL, hc, rc.Password); err != nil {
				return nil, fmt.Errorf("registry %q: %w", rc.ID, err)
			}
		} else if len(rc.Repositories) == 0 {
			return nil, fmt.Errorf("registry %q: ghcr without a token cannot list repositories; set password (a PAT with read:packages) or a repositories list", rc.ID)
		}
		return NewGHCR(info, c, api, rc.Owner, rc.Repositories), nil
	}
	if len(rc.Repositories) > 0 {
		return &staticOCI{OCI: NewOCI(info, c), repos: rc.Repositories}, nil
	}
	return NewOCI(info, c), nil
}

func azureCredential(rc config.Registry) (azcore.TokenCredential, error) {
	var cc cloud.Configuration
	switch rc.Cloud {
	case "usgov":
		cc = cloud.AzureGovernment
	case "china":
		cc = cloud.AzureChina
	default:
		cc = cloud.AzurePublic
	}
	co := azcore.ClientOptions{Cloud: cc}
	switch rc.AuthType {
	case "workload_identity":
		return azidentity.NewWorkloadIdentityCredential(&azidentity.WorkloadIdentityCredentialOptions{
			ClientOptions: co, ClientID: rc.ClientID, TenantID: rc.TenantID})
	case "managed_identity":
		o := &azidentity.ManagedIdentityCredentialOptions{ClientOptions: co}
		if rc.ClientID != "" {
			o.ID = azidentity.ClientID(rc.ClientID)
		}
		return azidentity.NewManagedIdentityCredential(o)
	case "client_secret":
		if rc.TenantID == "" || rc.ClientID == "" || rc.ClientSecret == "" {
			return nil, fmt.Errorf("client_secret requires tenantId, clientId and clientSecret")
		}
		return azidentity.NewClientSecretCredential(rc.TenantID, rc.ClientID, rc.ClientSecret, &azidentity.ClientSecretCredentialOptions{ClientOptions: co})
	case "azure_cli":
		return azidentity.NewAzureCLICredential(&azidentity.AzureCLICredentialOptions{TenantID: rc.TenantID})
	default:
		return azidentity.NewDefaultAzureCredential(&azidentity.DefaultAzureCredentialOptions{ClientOptions: co, TenantID: rc.TenantID})
	}
}
