// Package state wraps Redis for the request path: response cache entries, budget counters
// and rate-limit windows. Every call has a hard timeout and fails open (ADR 0002): an error
// reads as "miss" or "allowed", and is counted. After repeated failures a circuit breaker
// skips Redis for a short cool-down, so an outage does not add the timeout to every request.
package state

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/sachin-nsk/tokengate/gateway/internal/metrics"
)

// Breaker settings.
const (
	breakerThreshold = 5
	breakerCooldown  = 2 * time.Second
	writeTimeout     = 100 * time.Millisecond // background writes are off the request path
)

// ErrUnavailable is returned while the breaker is open.
var ErrUnavailable = errors.New("redis unavailable (circuit open)")

// Store is a fail-open Redis client. A nil *Store behaves as if Redis were always down,
// which is how the gateway runs without Redis configured.
type Store struct {
	rdb      redis.UniversalClient
	timeout  time.Duration
	m        *metrics.Metrics
	failures atomic.Int32
	openTill atomic.Int64 // unix nanos
}

// New connects lazily to addr; nothing is dialled until the first command.
func New(addr string, timeout time.Duration, m *metrics.Metrics) *Store {
	rdb := redis.NewClient(&redis.Options{
		Addr:                  addr,
		DialTimeout:           250 * time.Millisecond,
		ContextTimeoutEnabled: true,
		MaxRetries:            -1, // fail fast; the caller falls back
		PoolSize:              256,
		MinIdleConns:          8,
	})
	return &Store{rdb: rdb, timeout: timeout, m: m}
}

// Close releases connections.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	return s.rdb.Close()
}

func (s *Store) available() bool {
	return s != nil && time.Now().UnixNano() >= s.openTill.Load()
}

func (s *Store) record(op string, err error) {
	if err == nil || errors.Is(err, redis.Nil) {
		s.failures.Store(0)
		return
	}
	s.m.DependencyFails.WithLabelValues("redis", op).Inc()
	if s.failures.Add(1) >= breakerThreshold {
		s.openTill.Store(time.Now().Add(breakerCooldown).UnixNano())
		s.failures.Store(0)
	}
}

// Get returns the value at key. ok is false on a miss or any failure.
func (s *Store) Get(ctx context.Context, key string) (val []byte, ok bool) {
	if !s.available() {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	b, err := s.rdb.Get(ctx, key).Bytes()
	s.record("get", err)
	return b, err == nil
}

// SetAsync stores key in the background with a TTL.
func (s *Store) SetAsync(key string, val []byte, ttl time.Duration) {
	if !s.available() {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
		defer cancel()
		s.record("set", s.rdb.Set(ctx, key, val, ttl).Err())
	}()
}

// GetInt reads an integer counter; a missing key is 0.
func (s *Store) GetInt(ctx context.Context, key string) (n int64, ok bool) {
	if !s.available() {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	n, err := s.rdb.Get(ctx, key).Int64()
	s.record("get", err)
	if errors.Is(err, redis.Nil) {
		return 0, true
	}
	return n, err == nil
}

// IncrWindow increments a fixed-window counter and returns the new count. ok is false on
// failure, in which case the caller must allow the request.
func (s *Store) IncrWindow(ctx context.Context, key string, window time.Duration) (n int64, ok bool) {
	if !s.available() {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	pipe := s.rdb.TxPipeline()
	incr := pipe.Incr(ctx, key)
	pipe.Expire(ctx, key, 2*window)
	_, err := pipe.Exec(ctx)
	s.record("incr", err)
	if err != nil {
		return 0, false
	}
	return incr.Val(), true
}

// IncrByAsync adds delta to a counter in the background and sets its expiry.
func (s *Store) IncrByAsync(key string, delta int64, ttl time.Duration) {
	if !s.available() || delta == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
		defer cancel()
		pipe := s.rdb.TxPipeline()
		pipe.IncrBy(ctx, key, delta)
		pipe.Expire(ctx, key, ttl)
		_, err := pipe.Exec(ctx)
		s.record("incrby", err)
	}()
}

// HGetAll reads a hash (used for route status overrides). ok is false on failure.
func (s *Store) HGetAll(ctx context.Context, key string) (map[string]string, bool) {
	if !s.available() {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond) // background poller
	defer cancel()
	m, err := s.rdb.HGetAll(ctx, key).Result()
	s.record("hgetall", err)
	return m, err == nil
}

// HSet writes one hash field synchronously (admin API, not the request path).
func (s *Store) HSet(ctx context.Context, key, field, value string) error {
	if s == nil {
		return ErrUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	err := s.rdb.HSet(ctx, key, field, value).Err()
	s.record("hset", err)
	return err
}

// HDel removes one hash field (admin API).
func (s *Store) HDel(ctx context.Context, key, field string) error {
	if s == nil {
		return ErrUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	err := s.rdb.HDel(ctx, key, field).Err()
	s.record("hdel", err)
	return err
}

// Ping checks connectivity (readiness).
func (s *Store) Ping(ctx context.Context) error {
	if s == nil {
		return ErrUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	return s.rdb.Ping(ctx).Err()
}
