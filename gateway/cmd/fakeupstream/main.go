// Command fakeupstream serves an Anthropic-compatible mock for CI, load tests and demos.
package main

import (
	"flag"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/sachin-nsk/tokengate/gateway/internal/fakeupstream"
)

func main() {
	addr := flag.String("addr", ":9090", "listen address")
	latency := flag.Duration("latency", 0, "delay before the first byte")
	tps := flag.Float64("tokens-per-sec", 0, "simulated output speed (0 = instant)")
	in := flag.Int("input-tokens", 0, "fixed input tokens (0 = derive from the request)")
	out := flag.Int("output-tokens", 0, "fixed output tokens (0 = derive from the request)")
	errRate := flag.Float64("error-rate", 0, "fraction of requests failing with 529")
	reply := flag.String("reply", "", "fixed reply text (empty = simulated answer)")
	flag.Parse()

	srv := &http.Server{
		Addr: *addr,
		Handler: fakeupstream.Handler(fakeupstream.Options{
			Latency: *latency, TokensPerSec: *tps, InputTokens: *in, OutputTokens: *out, ErrorRate: *errRate, ReplyText: *reply,
		}),
		ReadHeaderTimeout: 5 * time.Second,
	}
	slog.Info("fake upstream started", "addr", *addr, "latency", *latency, "tokens_per_sec", *tps)
	if err := srv.ListenAndServe(); err != nil {
		slog.Error("server", "err", err)
		os.Exit(1)
	}
}
