// Command gateway is the Tokengate LLM gateway.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/sachin-nsk/tokengate/gateway/internal/admin"
	"github.com/sachin-nsk/tokengate/gateway/internal/auth"
	"github.com/sachin-nsk/tokengate/gateway/internal/config"
	"github.com/sachin-nsk/tokengate/gateway/internal/events"
	"github.com/sachin-nsk/tokengate/gateway/internal/fx"
	"github.com/sachin-nsk/tokengate/gateway/internal/metrics"
	"github.com/sachin-nsk/tokengate/gateway/internal/pipeline"
	"github.com/sachin-nsk/tokengate/gateway/internal/policy"
	"github.com/sachin-nsk/tokengate/gateway/internal/pricing"
	"github.com/sachin-nsk/tokengate/gateway/internal/proxy"
	"github.com/sachin-nsk/tokengate/gateway/internal/router"
	"github.com/sachin-nsk/tokengate/gateway/internal/state"
	"github.com/sachin-nsk/tokengate/gateway/internal/telemetry"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(log)
	if err := run(log); err != nil {
		log.Error("gateway failed", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	file, err := config.LoadFile(cfg.ConfigFile)
	if err != nil {
		return err
	}
	var keys *auth.Keys
	if cfg.KeysFile != "" {
		if keys, err = auth.LoadKeys(cfg.KeysFile); err != nil {
			return err
		}
	} else {
		log.Warn("TOKENGATE_KEYS_FILE not set: authentication disabled (development only)")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	shutdownTracing, err := telemetry.Setup(ctx, cfg.OTLPEndpoint, "tokengate-gateway", cfg.TraceSampleRate)
	if err != nil {
		return err
	}
	m := metrics.New()

	rates, err := fx.Load(cfg.FXFile)
	if err != nil {
		return err
	}
	prices, err := pricing.Load(cfg.PricesFile, rates)
	if err != nil {
		return err
	}

	var sink events.Sink = events.Nop{}
	var kafka *events.Kafka
	if len(cfg.KafkaBrokers) > 0 {
		if kafka, err = events.NewKafka(events.KafkaOptions{Brokers: cfg.KafkaBrokers, Topic: events.Topic, Buffer: cfg.EventBuffer}, m, log); err != nil {
			return err
		}
		sink = kafka
	} else {
		log.Warn("TOKENGATE_KAFKA_BROKERS not set: events are discarded")
	}
	var policies *policy.Store
	if cfg.PoliciesFile != "" {
		policies, err = policy.NewStore(cfg.PoliciesFile, file.Models, rates, log, func(ok bool) {
			result := "ok"
			if !ok {
				result = "error"
			}
			m.PolicyReloads.WithLabelValues(result).Inc()
		})
		if err != nil {
			return err
		}
		go policies.Watch(ctx, 2*time.Second)
	} else {
		log.Warn("TOKENGATE_POLICIES_FILE not set: every feature is passthrough")
	}
	var redis *state.Store
	if cfg.RedisAddr != "" {
		redis = state.New(cfg.RedisAddr, cfg.RedisTimeout, m)
		defer func() { _ = redis.Close() }()
	} else {
		log.Warn("TOKENGATE_REDIS_ADDR not set: no response cache, budgets or rate limits")
	}
	rtr := router.NewHolder(cfg.RouterModelFile, log)
	if cfg.RouterModelFile != "" {
		go rtr.Watch(ctx.Done(), 10*time.Second)
	}
	popts := pipeline.Options{
		Prices: prices, Policies: policies, Models: file.Models, State: redis, Router: rtr, Metrics: m, Log: log,
	}
	if kafka != nil {
		popts.Samples = kafka
	}
	pipe := pipeline.New(popts)
	if redis != nil {
		go pipe.RunOverrides(ctx, 5*time.Second)
	}

	for _, u := range file.MissingKeys(os.Getenv) {
		log.Warn("upstream api_key_env is empty: the client's own credentials are forwarded",
			"upstream", u.Name, "api_key_env", u.APIKeyEnv)
	}
	upstreams := map[string]*proxy.Upstream{}
	for _, u := range file.Upstreams {
		base, err := url.Parse(u.BaseURL)
		if err != nil {
			return fmt.Errorf("upstream %s: %w", u.Name, err)
		}
		up := &proxy.Upstream{Name: u.Name, Base: base}
		if u.APIKeyEnv != "" {
			up.APIKey = os.Getenv(u.APIKeyEnv)
		}
		upstreams[u.Name] = up
	}
	modelUpstream := func(model string) string {
		if mc, ok := file.Models[model]; ok {
			return mc.Upstream
		}
		return file.DefaultUpstream()
	}

	handler := proxy.New(proxy.Options{
		Upstreams:       upstreams,
		ModelUpstream:   modelUpstream,
		Keys:            keys,
		Sink:            sink,
		Hooks:           pipe,
		Metrics:         m,
		Log:             log,
		Client:          upstreamClient(),
		UpstreamTimeout: cfg.UpstreamTimeout,
		MaxBodyBytes:    cfg.MaxBodyBytes,
		Env:             cfg.Env,
	})

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           publicMux(handler),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	errc := make(chan error, 3)
	go func() { errc <- srv.ListenAndServe() }()

	metricsSrv := &http.Server{
		Addr:              cfg.MetricsAddr,
		Handler:           metricsMux(m),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { errc <- metricsSrv.ListenAndServe() }()

	var adminSrv *http.Server
	if cfg.AdminToken != "" && policies != nil {
		adminSrv = &http.Server{
			Addr:              cfg.AdminAddr,
			Handler:           admin.New(admin.Options{Token: cfg.AdminToken, Policies: policies, Pipeline: pipe, State: redis}),
			ReadHeaderTimeout: 5 * time.Second,
		}
		go func() { errc <- adminSrv.ListenAndServe() }()
		log.Info("admin API started", "addr", cfg.AdminAddr)
	} else {
		log.Warn("admin API disabled: set TOKENGATE_ADMIN_TOKEN and TOKENGATE_POLICIES_FILE")
	}
	log.Info("gateway started", "addr", cfg.ListenAddr, "metrics_addr", cfg.MetricsAddr, "env", cfg.Env, "upstreams", len(upstreams), "models", file.ModelNames())

	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		log.Info("shutting down: draining in-flight requests", "timeout", cfg.ShutdownTimeout)
		sctx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer cancel()
		if adminSrv != nil {
			_ = adminSrv.Shutdown(sctx)
		}
		_ = metricsSrv.Shutdown(sctx)
		if err := srv.Shutdown(sctx); err != nil {
			log.Error("shutdown", "err", err)
		}
		if kafka != nil {
			kafka.Close(sctx) // after Shutdown: no handler can emit any more
		}
		if err := shutdownTracing(sctx); err != nil {
			log.Warn("trace flush", "err", err)
		}
	}
	log.Info("gateway stopped")
	return nil
}

// upstreamClient keeps a large warm connection pool: every request goes to a small set of
// upstream hosts, so connection reuse dominates added latency.
func upstreamClient() *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           dialer.DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          1024,
			MaxIdleConnsPerHost:   512,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   5 * time.Second,
			ExpectContinueTimeout: time.Second,
		},
		// Redirects are never followed: the proxy returns what the upstream said.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}
