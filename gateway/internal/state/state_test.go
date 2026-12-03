package state

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/sachin-nsk/tokengate/gateway/internal/metrics"
)

func newStore(t *testing.T) (*Store, *miniredis.Miniredis, *metrics.Metrics) {
	t.Helper()
	mr := miniredis.RunT(t)
	m := metrics.New()
	s := New(mr.Addr(), 50*time.Millisecond, m)
	t.Cleanup(func() { _ = s.Close() })
	return s, mr, m
}

func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestGetSet(t *testing.T) {
	s, mr, _ := newStore(t)
	ctx := context.Background()
	if _, ok := s.Get(ctx, "k"); ok {
		t.Fatal("miss expected")
	}
	s.SetAsync("k", []byte("v"), time.Minute)
	eventually(t, func() bool { v, ok := s.Get(ctx, "k"); return ok && string(v) == "v" })
	if ttl := mr.TTL("k"); ttl != time.Minute {
		t.Fatalf("ttl %v", ttl)
	}
}

func TestCounters(t *testing.T) {
	s, mr, _ := newStore(t)
	ctx := context.Background()
	for i := int64(1); i <= 3; i++ {
		n, ok := s.IncrWindow(ctx, "rl", time.Minute)
		if !ok || n != i {
			t.Fatalf("incr %d: %d %v", i, n, ok)
		}
	}
	if mr.TTL("rl") != 2*time.Minute {
		t.Fatal("window key needs an expiry")
	}
	if n, ok := s.GetInt(ctx, "missing"); !ok || n != 0 {
		t.Fatalf("missing counter: %d %v", n, ok)
	}
	s.IncrByAsync("spend", 250, time.Hour)
	s.IncrByAsync("spend", 750, time.Hour)
	eventually(t, func() bool { n, _ := s.GetInt(ctx, "spend"); return n == 1000 })
}

func TestHash(t *testing.T) {
	s, _, _ := newStore(t)
	ctx := context.Background()
	if err := s.HSet(ctx, "h", "f", "v"); err != nil {
		t.Fatal(err)
	}
	m, ok := s.HGetAll(ctx, "h")
	if !ok || m["f"] != "v" {
		t.Fatalf("%v %v", m, ok)
	}
	if err := s.HDel(ctx, "h", "f"); err != nil {
		t.Fatal(err)
	}
}

func TestFailsOpenAndOpensBreaker(t *testing.T) {
	s, mr, m := newStore(t)
	ctx := context.Background()
	mr.Close() // Redis goes away

	for range breakerThreshold {
		if _, ok := s.Get(ctx, "k"); ok {
			t.Fatal("get must report a miss when Redis is down")
		}
	}
	if _, ok := s.IncrWindow(ctx, "rl", time.Minute); ok {
		t.Fatal("breaker should be open")
	}
	fails := testutil.ToFloat64(m.DependencyFails.WithLabelValues("redis", "get"))
	if fails != breakerThreshold {
		t.Fatalf("failures counted = %v", fails)
	}
	// While open, calls return immediately without touching the network.
	start := time.Now()
	for range 1000 {
		s.Get(ctx, "k")
	}
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Fatalf("open breaker still slow: %v", d)
	}
}

func TestNilStoreIsAlwaysDown(t *testing.T) {
	var s *Store
	ctx := context.Background()
	if _, ok := s.Get(ctx, "k"); ok {
		t.Fatal("nil store hit")
	}
	if _, ok := s.IncrWindow(ctx, "k", time.Second); ok {
		t.Fatal("nil store counted")
	}
	s.SetAsync("k", nil, time.Second)
	s.IncrByAsync("k", 1, time.Second)
	if s.HSet(ctx, "h", "f", "v") == nil || s.Ping(ctx) == nil || s.Close() != nil {
		t.Fatal("nil store must report unavailable")
	}
}
