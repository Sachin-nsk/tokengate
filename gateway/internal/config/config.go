// Package config loads gateway settings from environment variables and the static
// config file.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds runtime settings for the gateway, read from TOKENGATE_* variables.
type Config struct {
	Env             string
	ListenAddr      string
	AdminAddr       string
	MetricsAddr     string // Prometheus scrape endpoint, kept off the client-facing port
	AdminToken      string
	ConfigFile      string
	KeysFile        string // empty disables authentication (development only)
	PoliciesFile    string
	PricesFile      string
	FXFile          string
	RouterModelFile string
	KafkaBrokers    []string
	RedisAddr       string
	OTLPEndpoint    string
	TraceSampleRate float64
	ShutdownTimeout time.Duration
	UpstreamTimeout time.Duration
	RedisTimeout    time.Duration
	MaxBodyBytes    int64
	EventBuffer     int
}

// FromEnv reads configuration from TOKENGATE_* variables, applying defaults.
func FromEnv() (Config, error) {
	c := Config{
		Env:             get("TOKENGATE_ENV", "dev"),
		ListenAddr:      get("TOKENGATE_LISTEN_ADDR", ":8080"),
		AdminAddr:       get("TOKENGATE_ADMIN_ADDR", ":8081"),
		MetricsAddr:     get("TOKENGATE_METRICS_ADDR", ":9102"),
		AdminToken:      os.Getenv("TOKENGATE_ADMIN_TOKEN"),
		ConfigFile:      get("TOKENGATE_CONFIG_FILE", "deploy/config.yaml"),
		KeysFile:        os.Getenv("TOKENGATE_KEYS_FILE"),
		PoliciesFile:    get("TOKENGATE_POLICIES_FILE", "deploy/policies.yaml"),
		PricesFile:      get("TOKENGATE_PRICES_FILE", "deploy/prices.yaml"),
		FXFile:          get("TOKENGATE_FX_FILE", "deploy/fx.yaml"),
		RouterModelFile: os.Getenv("TOKENGATE_ROUTER_MODEL_FILE"),
		KafkaBrokers:    split(os.Getenv("TOKENGATE_KAFKA_BROKERS")),
		RedisAddr:       os.Getenv("TOKENGATE_REDIS_ADDR"),
		OTLPEndpoint:    os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"),
	}
	var err error
	durations := []struct {
		key string
		def time.Duration
		dst *time.Duration
	}{
		{"TOKENGATE_SHUTDOWN_TIMEOUT", 10 * time.Second, &c.ShutdownTimeout},
		{"TOKENGATE_UPSTREAM_TIMEOUT", 10 * time.Minute, &c.UpstreamTimeout},
		{"TOKENGATE_REDIS_TIMEOUT", 5 * time.Millisecond, &c.RedisTimeout},
	}
	for _, d := range durations {
		if *d.dst, err = duration(d.key, d.def); err != nil {
			return Config{}, err
		}
	}
	if c.MaxBodyBytes, err = integer("TOKENGATE_MAX_BODY_BYTES", 32<<20); err != nil {
		return Config{}, err
	}
	buf, err := integer("TOKENGATE_EVENT_BUFFER", 10000)
	if err != nil {
		return Config{}, err
	}
	c.EventBuffer = int(buf)
	c.TraceSampleRate = 1
	if v := os.Getenv("TOKENGATE_TRACE_SAMPLE_RATE"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f < 0 || f > 1 {
			return Config{}, fmt.Errorf("TOKENGATE_TRACE_SAMPLE_RATE: must be a number in [0,1]")
		}
		c.TraceSampleRate = f
	}
	return c, nil
}

func get(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func duration(key string, def time.Duration) (time.Duration, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s: must be a positive duration", key)
	}
	return d, nil
}

func integer(key string, def int64) (int64, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s: must be a positive integer", key)
	}
	return n, nil
}

func split(s string) []string {
	var out []string
	for p := range strings.SplitSeq(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
