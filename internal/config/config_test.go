package config

import (
	"strings"
	"testing"
)

func TestParseExpandsEnvAndDefaults(t *testing.T) {
	t.Setenv("TOK", "s3cret")
	c, err := Parse([]byte(`
# ${NOT_SET_BUT_COMMENTED}
server: {basePath: "ocilens/"}
registries:
  - {id: dev, url: foo.azurecr.io, authType: token, username: u, password: "${TOK}"}
`))
	if err != nil {
		t.Fatal(err)
	}
	r := c.Registries[0]
	if r.Password != "s3cret" || r.Type != "acr" || r.AllowDelete {
		t.Fatalf("unexpected: %+v", r) // deletes must default to off
	}
	if c.Server.BasePath != "/ocilens" || c.Server.Port != 8080 || c.Auth.Mode != "none" {
		t.Fatalf("defaults: %+v", c.Server)
	}
}

func TestParseErrors(t *testing.T) {
	for name, y := range map[string]string{
		"missing env":           "registries:\n  - {id: a, url: x, password: \"${DEFINITELY_UNSET_VAR}\"}",
		"dup id":                "registries:\n  - {id: a, url: x}\n  - {id: a, url: y}",
		"bad id":                "registries:\n  - {id: \"a/b\", url: x}",
		"basic empty":           "auth: {mode: basic}\nregistries:\n  - {id: a, url: x}",
		"bad mode":              "auth: {mode: oidc}\nregistries:\n  - {id: a, url: x}",
		"bad azure resource id": "registries:\n  - {id: a, url: x.azurecr.io, azureResourceId: /subscriptions/x/resourceGroups/g}",
	} {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: expected error", name)
		} else if name == "missing env" && !strings.Contains(err.Error(), "DEFINITELY_UNSET_VAR") {
			t.Errorf("error should name the variable: %v", err)
		}
	}
}

func TestParseGHCR(t *testing.T) {
	c, err := Parse([]byte("registries:\n  - {id: gh, type: ghcr, owner: Acme}\n  - {id: pub, url: ghcr.io, repositories: [a/b]}"))
	if err != nil {
		t.Fatal(err)
	}
	gh, pub := c.Registries[0], c.Registries[1]
	if gh.URL != "https://ghcr.io" || gh.Owner != "acme" || gh.APIURL != "https://api.github.com" {
		t.Fatalf("ghcr defaults: %+v", gh)
	}
	if pub.Type != "ghcr" || len(pub.Repositories) != 1 {
		t.Fatalf("type inferred from url: %+v", pub)
	}
	if _, err := Parse([]byte("registries:\n  - {id: gh, type: ghcr}")); err == nil {
		t.Fatal("ghcr without owner or repositories must fail")
	}
}

func TestParseAzureResourceID(t *testing.T) {
	const id = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg-platform/providers/Microsoft.ContainerRegistry/registries/myregistry"
	c, err := Parse([]byte("registries:\n  - {id: a, url: myregistry.azurecr.io, authType: default_azure_credential, azureResourceId: " + id + "}"))
	if err != nil || c.Registries[0].AzureResourceID != id {
		t.Fatalf("valid resource id rejected: %v %+v", err, c)
	}
}
