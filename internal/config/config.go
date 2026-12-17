// Package config loads the YAML configuration with ${ENV_VAR} interpolation.
package config

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Server     Server     `yaml:"server"`
	Auth       Auth       `yaml:"auth"`
	Registries []Registry `yaml:"registries"`
}

type Server struct {
	Port         int           `yaml:"port"`
	BasePath     string        `yaml:"basePath"`
	ReadTimeout  time.Duration `yaml:"readTimeout"`
	WriteTimeout time.Duration `yaml:"writeTimeout"`
	CacheTTL     time.Duration `yaml:"cacheTTL"`
	Title        string        `yaml:"title"`
	Stats        string        `yaml:"stats"`            // auto (default) | manual
	StatsTTL     time.Duration `yaml:"statsTTL"`         // how long dashboard numbers stay fresh (auto mode)
	StatsWorkers int           `yaml:"statsConcurrency"` // parallel per-repository lookups per registry
	// StatsSizes adds image sizes to the dashboard and folder tiles (ACR). It
	// lists every manifest of every repository, so it costs one call per 100
	// manifests. nil = true.
	StatsSizes *bool `yaml:"statsSizes"`
}

// Sizes reports whether image sizes are collected.
func (s Server) Sizes() bool { return s.StatsSizes == nil || *s.StatsSizes }

type Auth struct {
	Mode  string `yaml:"mode"` // none | basic | proxy
	Basic struct {
		Username string `yaml:"username"`
		Password string `yaml:"password"`
	} `yaml:"basic"`
	Proxy struct {
		UserHeader string `yaml:"userHeader"`
	} `yaml:"proxy"`
}

type Registry struct {
	ID                 string `yaml:"id"`
	Name               string `yaml:"name"`
	Type               string `yaml:"type"` // acr | oci | ghcr
	URL                string `yaml:"url"`
	AuthType           string `yaml:"authType"` // none | basic | token | default_azure_credential | workload_identity | managed_identity | client_secret | azure_cli
	Username           string `yaml:"username"`
	Password           string `yaml:"password"`
	TenantID           string `yaml:"tenantId"`
	ClientID           string `yaml:"clientId"`
	ClientSecret       string `yaml:"clientSecret"`
	Cloud              string `yaml:"cloud"` // public (default) | usgov | china
	AllowDelete        bool   `yaml:"allowDelete"`
	RequireConfirm     bool   `yaml:"requireConfirm"`
	InsecureSkipVerify bool   `yaml:"insecureSkipVerify"`
	// Owner is the GitHub user or organization whose packages a ghcr registry lists.
	Owner string `yaml:"owner"`
	// APIURL is the GitHub REST API base for ghcr (default https://api.github.com).
	APIURL string `yaml:"apiUrl"`
	// AzureResourceID is the ACR's Azure resource ID
	// (/subscriptions/…/resourceGroups/…/providers/Microsoft.ContainerRegistry/registries/…).
	// With it, OCILens reads the registry's storage use from the Azure
	// management API (the figure the portal shows). Needs an Azure authType and
	// Reader on the registry resource.
	AzureResourceID string `yaml:"azureResourceId"`
	// Repositories is a fixed repository list, used instead of the registry's own
	// listing (for registries without /v2/_catalog, or to show only some repositories).
	Repositories []string `yaml:"repositories"`
}

var acrResourceID = regexp.MustCompile(`(?i)^/subscriptions/[0-9a-f-]{36}/resourceGroups/[-\w._()]{1,90}/providers/Microsoft\.ContainerRegistry/registries/[A-Za-z0-9]{5,50}$`)

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// Expand substitutes ${VAR}. An unset variable is an error, so a missing
// secret fails at startup rather than as a confusing 401 later.
func Expand(s string) (string, error) {
	var missing []string
	out := envRef.ReplaceAllStringFunc(s, func(m string) string {
		name := envRef.FindStringSubmatch(m)[1]
		v, ok := os.LookupEnv(name)
		if !ok {
			missing = append(missing, name)
		}
		return v
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("environment variable(s) not set: %s", strings.Join(missing, ", "))
	}
	return out, nil
}

func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(raw)
}

func Parse(raw []byte) (*Config, error) {
	// Expand only values, not comments, so commented examples don't need env vars.
	var node yaml.Node
	if err := yaml.Unmarshal(raw, &node); err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}
	var expandErr error
	var walk func(n *yaml.Node)
	walk = func(n *yaml.Node) {
		if n.Kind == yaml.ScalarNode && n.Tag == "!!str" {
			v, err := Expand(n.Value)
			if err != nil && expandErr == nil {
				expandErr = err
			}
			n.Value = v
		}
		for _, c := range n.Content {
			walk(c)
		}
	}
	walk(&node)
	if expandErr != nil {
		return nil, expandErr
	}
	var c Config
	if err := node.Decode(&c); err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}
	return &c, c.normalize()
}

func (c *Config) normalize() error {
	s := &c.Server
	if s.Port == 0 {
		s.Port = 8080
	}
	s.BasePath = "/" + strings.Trim(s.BasePath, "/")
	if s.BasePath == "/" {
		s.BasePath = ""
	}
	if s.ReadTimeout == 0 {
		s.ReadTimeout = 15 * time.Second
	}
	if s.WriteTimeout == 0 {
		s.WriteTimeout = 120 * time.Second
	}
	if s.CacheTTL == 0 {
		s.CacheTTL = 30 * time.Second
	}
	switch s.Stats {
	case "":
		s.Stats = "auto"
	case "auto", "manual":
	default:
		return fmt.Errorf("server.stats %q is not auto|manual", s.Stats)
	}
	if s.StatsTTL == 0 {
		s.StatsTTL = 15 * time.Minute
	}
	if s.StatsWorkers <= 0 || s.StatsWorkers > 32 {
		s.StatsWorkers = 8
	}
	if s.Title == "" {
		s.Title = "OCILens"
	}
	switch c.Auth.Mode {
	case "":
		c.Auth.Mode = "none"
	case "none", "basic", "proxy":
	default:
		return fmt.Errorf("auth.mode %q is not one of none|basic|proxy", c.Auth.Mode)
	}
	if c.Auth.Mode == "basic" && (c.Auth.Basic.Username == "" || c.Auth.Basic.Password == "") {
		return fmt.Errorf("auth.mode basic requires auth.basic.username and password")
	}
	seen := map[string]bool{}
	for i := range c.Registries {
		r := &c.Registries[i]
		if r.ID == "" || !regexp.MustCompile(`^[A-Za-z0-9_.-]+$`).MatchString(r.ID) {
			return fmt.Errorf("registries[%d]: id is required and may only contain letters, digits, '_', '.', '-'", i)
		}
		if seen[r.ID] {
			return fmt.Errorf("duplicate registry id %q", r.ID)
		}
		seen[r.ID] = true
		if r.URL == "" && r.Type == "ghcr" {
			r.URL = "https://ghcr.io"
		}
		if r.URL == "" {
			return fmt.Errorf("registry %q: url is required", r.ID)
		}
		if r.Name == "" {
			r.Name = r.ID
		}
		if r.AzureResourceID != "" && !acrResourceID.MatchString(r.AzureResourceID) {
			return fmt.Errorf("registry %q: azureResourceId must look like /subscriptions/<id>/resourceGroups/<group>/providers/Microsoft.ContainerRegistry/registries/<name>", r.ID)
		}
		if r.Type == "" {
			r.Type = "oci"
			if strings.Contains(r.URL, ".azurecr.") {
				r.Type = "acr"
			} else if strings.Contains(r.URL, "ghcr.io") {
				r.Type = "ghcr"
			}
		}
		if r.Type != "acr" && r.Type != "oci" && r.Type != "ghcr" {
			return fmt.Errorf("registry %q: type %q is not acr|oci|ghcr", r.ID, r.Type)
		}
		if r.Type == "ghcr" {
			r.Owner = strings.ToLower(r.Owner)
			if r.Owner == "" && len(r.Repositories) == 0 {
				return fmt.Errorf("registry %q: ghcr needs owner (a GitHub user or organization) or a repositories list", r.ID)
			}
			if r.APIURL == "" {
				r.APIURL = "https://api.github.com"
			}
		}
	}
	return nil
}
