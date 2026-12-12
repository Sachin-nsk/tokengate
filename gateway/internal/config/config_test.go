package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var envKeys = []string{
	"TOKENGATE_LISTEN_ADDR", "TOKENGATE_SHUTDOWN_TIMEOUT", "TOKENGATE_UPSTREAM_TIMEOUT",
	"TOKENGATE_KAFKA_BROKERS", "TOKENGATE_MAX_BODY_BYTES", "TOKENGATE_TRACE_SAMPLE_RATE",
	"TOKENGATE_REDIS_TIMEOUT", "TOKENGATE_EVENT_BUFFER", "TOKENGATE_METRICS_ADDR",
}

func TestFromEnv(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		check   func(t *testing.T, c Config)
		wantErr bool
	}{
		{
			name: "defaults",
			check: func(t *testing.T, c Config) {
				if c.MetricsAddr != ":9102" {
					t.Errorf("metrics must default to their own listener: %q", c.MetricsAddr)
				}
				if c.ListenAddr != ":8080" || c.ShutdownTimeout != 10*time.Second || c.RedisTimeout != 5*time.Millisecond ||
					c.MaxBodyBytes != 32<<20 || c.TraceSampleRate != 1 || c.KafkaBrokers != nil || c.EventBuffer != 10000 {
					t.Errorf("unexpected defaults: %+v", c)
				}
			},
		},
		{
			name: "overrides",
			env: map[string]string{
				"TOKENGATE_LISTEN_ADDR": ":9000", "TOKENGATE_SHUTDOWN_TIMEOUT": "3s",
				"TOKENGATE_KAFKA_BROKERS": "a:9092, b:9092,", "TOKENGATE_TRACE_SAMPLE_RATE": "0.1",
			},
			check: func(t *testing.T, c Config) {
				if c.ListenAddr != ":9000" || c.ShutdownTimeout != 3*time.Second || c.TraceSampleRate != 0.1 ||
					!slices.Equal(c.KafkaBrokers, []string{"a:9092", "b:9092"}) {
					t.Errorf("unexpected overrides: %+v", c)
				}
			},
		},
		{name: "bad timeout", env: map[string]string{"TOKENGATE_SHUTDOWN_TIMEOUT": "soon"}, wantErr: true},
		{name: "negative timeout", env: map[string]string{"TOKENGATE_UPSTREAM_TIMEOUT": "-1s"}, wantErr: true},
		{name: "bad body limit", env: map[string]string{"TOKENGATE_MAX_BODY_BYTES": "0"}, wantErr: true},
		{name: "bad sample rate", env: map[string]string{"TOKENGATE_TRACE_SAMPLE_RATE": "2"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, k := range envKeys {
				t.Setenv(k, "")
			}
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			got, err := FromEnv()
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.check != nil {
				tt.check(t, got)
			}
		})
	}
}

func writeConfig(t *testing.T, s string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadFile(t *testing.T) {
	t.Setenv("TG_TEST_URL", "http://fake:9090")
	f, err := LoadFile(writeConfig(t, `
upstreams:
  - {name: anthropic, base_url: "${TG_TEST_URL}", api_key_env: ANTHROPIC_API_KEY}
  - {name: ollama, base_url: "http://ollama:11434"}
models:
  claude-haiku-5-5: {prompt_cache: true, effort: true, tier: 1}
  llama3.2:1b: {upstream: ollama}
`))
	if err != nil {
		t.Fatal(err)
	}
	if f.Upstreams[0].BaseURL != "http://fake:9090" {
		t.Errorf("env not expanded: %q", f.Upstreams[0].BaseURL)
	}
	if f.Models["claude-haiku-5-5"].Upstream != "anthropic" {
		t.Errorf("default upstream not applied")
	}
	if f.Currency.Display != "USD" {
		t.Errorf("display currency default = %q", f.Currency.Display)
	}
	if got := f.ModelNames(); !slices.Equal(got, []string{"claude-haiku-5-5", "llama3.2:1b"}) {
		t.Errorf("ModelNames = %v", got)
	}
}

func TestMissingKeys(t *testing.T) {
	f, err := LoadFile(writeConfig(t, `
upstreams:
  - {name: anthropic, base_url: "http://a", api_key_env: SECRET_SET}
  - {name: typo, base_url: "http://b", api_key_env: SECRET_TYPO}
  - {name: blank, base_url: "http://c", api_key_env: SECRET_BLANK}
  - {name: ollama, base_url: "http://d"}
`))
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"SECRET_SET": "sk-x", "SECRET_BLANK": ""}
	var got []string
	for _, u := range f.MissingKeys(func(k string) string { return env[k] }) {
		got = append(got, u.Name)
	}
	// An upstream without api_key_env forwards client credentials by design: not reported.
	if !slices.Equal(got, []string{"typo", "blank"}) {
		t.Fatalf("MissingKeys = %v", got)
	}
}

func TestLoadFileErrors(t *testing.T) {
	for name, s := range map[string]string{
		"no upstreams":     "models: {}",
		"relative url":     "upstreams: [{name: a, base_url: /x}]",
		"duplicate":        "upstreams: [{name: a, base_url: 'http://x'}, {name: a, base_url: 'http://y'}]",
		"unknown upstream": "upstreams: [{name: a, base_url: 'http://x'}]\nmodels: {m: {upstream: b}}",
	} {
		_, err := LoadFile(writeConfig(t, s))
		if err == nil || !strings.Contains(err.Error(), "config.yaml") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}
