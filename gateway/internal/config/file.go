package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"sort"

	"go.yaml.in/yaml/v3"
)

// File is the static gateway configuration (deploy/config.yaml): upstreams and the
// per-model capability table (ADR 0007). Values may reference environment variables
// as ${NAME}.
type File struct {
	Upstreams []Upstream       `yaml:"upstreams"`
	Models    map[string]Model `yaml:"models"`
	Currency  Currency         `yaml:"currency"`
}

// Upstream is a provider endpoint speaking the Anthropic Messages wire format.
type Upstream struct {
	Name    string `yaml:"name"`
	BaseURL string `yaml:"base_url"`
	// APIKeyEnv names the environment variable holding the provider key. When it is
	// empty or unset, the client's own x-api-key / Authorization headers are forwarded.
	APIKeyEnv string `yaml:"api_key_env"`
}

// Model lists what a model supports. A route to a model that lacks a capability the
// feature needs is rejected when policies are loaded.
type Model struct {
	Upstream       string `yaml:"upstream"`
	PromptCache    bool   `yaml:"prompt_cache"`
	Effort         bool   `yaml:"effort"`
	MinCacheTokens int    `yaml:"min_cache_tokens"`
	// Tier orders models by capability and price (1 = cheapest); used for escalation.
	Tier int `yaml:"tier"`
}

// Currency configures display and accepted currencies (ADR 0008).
type Currency struct {
	Display   string   `yaml:"display"`
	Supported []string `yaml:"supported"`
}

// LoadFile reads and validates a config file, expanding ${ENV} references.
func LoadFile(path string) (*File, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f File
	if err := yaml.Unmarshal([]byte(os.ExpandEnv(string(b))), &f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := f.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &f, nil
}

func (f *File) validate() error {
	if len(f.Upstreams) == 0 {
		return errors.New("at least one upstream is required")
	}
	seen := map[string]bool{}
	for _, u := range f.Upstreams {
		if u.Name == "" || seen[u.Name] {
			return fmt.Errorf("upstream %q: empty or duplicate name", u.Name)
		}
		seen[u.Name] = true
		p, err := url.Parse(u.BaseURL)
		if err != nil || (p.Scheme != "http" && p.Scheme != "https") || p.Host == "" {
			return fmt.Errorf("upstream %q: base_url must be an absolute http(s) URL", u.Name)
		}
	}
	for name, m := range f.Models {
		if m.Upstream == "" {
			m.Upstream = f.Upstreams[0].Name
			f.Models[name] = m
		}
		if !seen[m.Upstream] {
			return fmt.Errorf("model %q: unknown upstream %q", name, m.Upstream)
		}
	}
	if f.Currency.Display == "" {
		f.Currency.Display = "USD"
	}
	return nil
}

// MissingKeys returns the upstreams that name an api_key_env whose variable is empty or
// unset. Such an upstream forwards the client's own credentials, which is intended when
// the clients hold the provider keys but is a silent downgrade after a typo or a missing
// secret, so the gateway reports it at startup.
func (f *File) MissingKeys(getenv func(string) string) []Upstream {
	var out []Upstream
	for _, u := range f.Upstreams {
		if u.APIKeyEnv != "" && getenv(u.APIKeyEnv) == "" {
			out = append(out, u)
		}
	}
	return out
}

// DefaultUpstream is the upstream used for models missing from the capability table.
func (f *File) DefaultUpstream() string { return f.Upstreams[0].Name }

// ModelNames returns the configured model names, sorted.
func (f *File) ModelNames() []string {
	names := make([]string, 0, len(f.Models))
	for n := range f.Models {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
