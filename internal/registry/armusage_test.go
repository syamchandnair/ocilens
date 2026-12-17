package registry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"

	"ocilens/internal/config"
)

type scopeCred struct{ scopes *[]string }

func (c scopeCred) GetToken(_ context.Context, o policy.TokenRequestOptions) (azcore.AccessToken, error) {
	*c.scopes = append(*c.scopes, o.Scopes...)
	return azcore.AccessToken{Token: "arm-token"}, nil
}

const testResourceID = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/Microsoft.ContainerRegistry/registries/myregistry"

func TestStorageUsed(t *testing.T) {
	var gotPath, gotAuth string
	status := 200
	arm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.RequestURI(), r.Header.Get("Authorization")
		w.WriteHeader(status)
		if status != 200 {
			w.Write([]byte(`{"error":{"code":"AuthorizationFailed","message":"no access"}}`))
			return
		}
		w.Write([]byte(`{"value":[{"name":"Webhooks","currentValue":2,"unit":"Count"},{"name":"Size","limit":536870912000,"currentValue":64142328496537,"unit":"Bytes"}]}`))
	}))
	defer arm.Close()
	var scopes []string
	a := NewACR(Info{ID: "r"}, nil).WithStorage(arm.Client(), scopeCred{&scopes}, arm.URL+"/", testResourceID)

	n, err := a.StorageUsed(context.Background())
	if err != nil || n != 64142328496537 {
		t.Fatalf("StorageUsed = %d, %v", n, err)
	}
	if gotPath != testResourceID+"/listUsages?api-version="+armUsageAPIVersion || gotAuth != "Bearer arm-token" {
		t.Fatalf("request %s auth %q", gotPath, gotAuth)
	}
	if len(scopes) != 1 || scopes[0] != arm.URL+"/.default" {
		t.Fatalf("token scope %v", scopes)
	}

	status = 403
	if _, err := a.StorageUsed(context.Background()); err == nil || !strings.Contains(err.Error(), "AuthorizationFailed") || !strings.Contains(err.Error(), "Reader") {
		t.Fatalf("403 should explain the missing role: %v", err)
	}
	if _, err := NewACR(Info{ID: "r"}, nil).StorageUsed(context.Background()); err != ErrUnsupported {
		t.Fatalf("unconfigured: %v", err)
	}
}

func TestFactoryStorageNeedsAzureAuth(t *testing.T) {
	_, err := New(configRegistry("basic"))
	if err == nil || !strings.Contains(err.Error(), "azureResourceId needs an Azure authType") {
		t.Fatalf("expected an error, got %v", err)
	}
}

func configRegistry(authType string) config.Registry {
	return config.Registry{ID: "a", Type: "acr", URL: "https://myregistry.azurecr.io", AuthType: authType, Username: "u", Password: "p", AzureResourceID: testResourceID}
}
