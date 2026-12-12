// Package proxy implements the transparent Anthropic Messages API proxy (ADR 0003).
package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/sachin-nsk/tokengate/gateway/internal/auth"
	"github.com/sachin-nsk/tokengate/gateway/internal/events"
	"github.com/sachin-nsk/tokengate/gateway/internal/message"
	"github.com/sachin-nsk/tokengate/gateway/internal/metrics"
	"github.com/sachin-nsk/tokengate/gateway/internal/usage"
)

// Request headers interpreted by the gateway. All X-Tokengate-* headers are stripped
// before the request is forwarded.
const (
	FeatureHeader   = "X-Tokengate-Feature"
	RequestIDHeader = "X-Tokengate-Request-Id"
	ServedHeader    = "X-Tokengate-Served-Model"
	CacheHeader     = "X-Tokengate-Cache"
	CostHeader      = "X-Tokengate-Cost-Usd"
	gatewayPrefix   = "X-Tokengate-"
	defaultFeature  = "default"
)

// Upstream is a provider endpoint speaking the Anthropic wire format.
type Upstream struct {
	Name   string
	Base   *url.URL
	APIKey string // when set, replaces the client's credentials
}

// Options configure a Handler.
type Options struct {
	Upstreams       map[string]*Upstream
	ModelUpstream   func(model string) string // upstream name for a model
	Keys            *auth.Keys                // nil disables authentication
	Sink            events.Sink
	Metrics         *metrics.Metrics
	Log             *slog.Logger
	Client          *http.Client
	UpstreamTimeout time.Duration
	MaxBodyBytes    int64
	Env             string
	// Hooks adds policy, caching, routing and costing. Nil means plain passthrough.
	Hooks Hooks
}

// Handler serves the Messages API.
type Handler struct {
	o      Options
	tracer trace.Tracer
	mux    *http.ServeMux
}

// New returns a Handler. Required options: Upstreams, ModelUpstream, Metrics, Client.
func New(o Options) *Handler {
	if o.Sink == nil {
		o.Sink = events.Nop{}
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Hooks == nil {
		o.Hooks = NopHooks{}
	}
	h := &Handler{o: o, tracer: otel.Tracer("tokengate/gateway")}
	h.mux = http.NewServeMux()
	h.mux.HandleFunc("POST /v1/messages", h.messages)
	h.mux.HandleFunc("POST /v1/messages/count_tokens", h.countTokens)
	h.mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "not_found_error", "Tokengate serves POST /v1/messages and /v1/messages/count_tokens")
	})
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mux.ServeHTTP(w, r) }

// Exchange is the state of one client request as it moves through the pipeline.
type Exchange struct {
	Start    time.Time
	Identity auth.Identity
	Feature  string
	Header   http.Header      // client request headers (read-only)
	Req      *message.Request // as sent by the client
	Out      *message.Request // as sent upstream; hooks may rewrite it
	Event    *events.Event
	// Result is the outcome of the final upstream attempt.
	Result usage.Result
	// CollectText asks the proxy to keep the streamed answer text in Result.Text.
	CollectText bool
	// Ext holds hook-private state for this request.
	Ext any
	// upstreamTime accumulates time spent waiting on upstreams; the rest is overhead.
	upstreamTime time.Duration
}

func (h *Handler) messages(w http.ResponseWriter, r *http.Request) {
	x := &Exchange{Start: time.Now(), Event: &events.Event{
		SchemaVersion: events.SchemaVersion, RequestID: newID(), Env: h.o.Env,
		RouteReason: events.RoutePassthrough, ResponseCache: events.CacheBypass,
	}}
	ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
	ctx, span := h.tracer.Start(ctx, "POST /v1/messages", trace.WithSpanKind(trace.SpanKindServer))
	h.o.Metrics.InFlight.Inc()
	defer func() {
		h.o.Metrics.InFlight.Dec()
		h.finish(x, span)
		span.End()
	}()
	w.Header().Set(RequestIDHeader, x.Event.RequestID)

	if !h.admit(ctx, w, r, x) {
		return
	}
	if res, ok := h.o.Hooks.Lookup(ctx, x); ok { // response cache hit
		h.replay(w, x, res)
		return
	}
	h.callUpstream(ctx, w, r, x)
}

// admit authenticates, reads and parses the request and applies policy hooks. It writes
// an error response and returns false when the request must not go upstream.
func (h *Handler) admit(ctx context.Context, w http.ResponseWriter, r *http.Request, x *Exchange) bool {
	id, err := h.o.Keys.Authenticate(r.Header.Get(auth.Header))
	if err != nil {
		h.reject(w, x, http.StatusUnauthorized, "authentication_error", err.Error())
		return false
	}
	x.Identity, x.Header = id, r.Header
	x.Event.Tenant, x.Event.APIKeyID = id.Tenant, id.KeyID

	x.Feature = r.Header.Get(FeatureHeader)
	if x.Feature == "" {
		x.Feature = defaultFeature
	}
	if !auth.ValidName(x.Feature) {
		x.Feature = "invalid"
		h.reject(w, x, http.StatusBadRequest, "invalid_request_error", FeatureHeader+" must match [a-z0-9][a-z0-9._-]{0,63}")
		return false
	}
	x.Event.Feature = x.Feature

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, h.o.MaxBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			h.reject(w, x, http.StatusRequestEntityTooLarge, "request_too_large", "request body too large")
		} else {
			h.reject(w, x, http.StatusBadRequest, "invalid_request_error", "could not read request body")
		}
		return false
	}
	req, err := message.Parse(body)
	if err != nil {
		h.reject(w, x, http.StatusBadRequest, "invalid_request_error", err.Error())
		return false
	}
	x.Req, x.Out = req, req.Clone()
	x.Event.Requested, x.Event.Served, x.Event.Baseline, x.Event.Stream = req.Model, req.Model, req.Model, req.Stream

	if rej := h.o.Hooks.Admit(ctx, x); rej != nil {
		h.reject(w, x, rej.Status, rej.Type, rej.Message)
		return false
	}
	return true
}

// callUpstream sends the request, retrying on a stronger model when hooks ask for it, and
// relays the final response to the client.
func (h *Handler) callUpstream(ctx context.Context, w http.ResponseWriter, r *http.Request, x *Exchange) {
	for {
		x.Event.Attempts++
		x.Event.Served = x.Out.Model
		up := h.upstreamFor(x.Out.Model)
		x.Event.Upstream = up.Name
		body, err := x.Out.Body()
		if err != nil {
			h.reject(w, x, http.StatusInternalServerError, "api_error", "could not encode request")
			return
		}
		resp, err := h.send(ctx, r, up, body, x)
		if err != nil {
			x.Event.HTTPStatus, x.Event.Status = http.StatusBadGateway, events.StatusUpstreamError
			x.Event.ErrorType = "upstream_unreachable"
			if ctx.Err() != nil {
				x.Event.Status, x.Event.ErrorType = events.StatusCanceled, "client_canceled"
			}
			h.o.Log.WarnContext(ctx, "upstream request failed", "upstream", up.Name, "err", err, "request_id", x.Event.RequestID)
			writeError(w, http.StatusBadGateway, "api_error", "upstream unavailable")
			return
		}
		if isSSE(resp) {
			h.relayStream(w, resp, x)
			return
		}
		res, raw, err := h.readBody(resp, x)
		if err != nil {
			x.Event.HTTPStatus, x.Event.Status, x.Event.ErrorType = http.StatusBadGateway, events.StatusUpstreamError, "upstream_read_failed"
			writeError(w, http.StatusBadGateway, "api_error", "upstream response interrupted")
			return
		}
		h.account(x, resp.StatusCode, res)
		if h.o.Hooks.Escalate(ctx, x, resp.StatusCode, res) {
			x.Event.RouteReason = events.RouteEscalated
			continue
		}
		h.writeBuffered(w, resp, raw, x)
		h.o.Hooks.Store(ctx, x, resp, raw)
		return
	}
}

// send forwards one request upstream and returns the response with headers read.
func (h *Handler) send(ctx context.Context, in *http.Request, up *Upstream, body []byte, x *Exchange) (*http.Response, error) {
	u := *up.Base
	u.Path = strings.TrimSuffix(u.Path, "/") + in.URL.Path
	u.RawQuery = in.URL.RawQuery

	ctx, cancel := context.WithTimeout(ctx, h.o.UpstreamTimeout)
	ctx, span := h.tracer.Start(ctx, "upstream "+up.Name, trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("gen_ai.request.model", x.Out.Model)))
	out, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		span.End()
		cancel()
		return nil, err
	}
	copyRequestHeaders(out.Header, in.Header)
	if up.APIKey != "" {
		out.Header.Del("Authorization")
		out.Header.Set("X-Api-Key", up.APIKey)
	}
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(out.Header))

	t := time.Now()
	resp, err := h.o.Client.Do(out)
	if err != nil {
		x.upstreamTime += time.Since(t)
		span.RecordError(err)
		span.SetStatus(codes.Error, "upstream request failed")
		span.End()
		cancel()
		return nil, err
	}
	span.SetAttributes(attribute.Int("http.response.status_code", resp.StatusCode))
	resp.Body = &timedBody{rc: resp.Body, start: t, x: x, span: span, cancel: cancel}
	return resp, nil
}

// timedBody attributes the time until the body is closed to the upstream, and records the
// first byte for time-to-first-token.
type timedBody struct {
	rc     io.ReadCloser
	start  time.Time
	x      *Exchange
	span   trace.Span
	cancel context.CancelFunc
	first  bool
	done   bool
}

func (b *timedBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 && !b.first {
		b.first = true
		if b.x.Event.TTFTMs == 0 {
			b.x.Event.TTFTMs = ms(time.Since(b.x.Start))
		}
	}
	if err != nil {
		b.finish()
	}
	return n, err
}

func (b *timedBody) Close() error {
	b.finish()
	err := b.rc.Close()
	b.cancel()
	return err
}

func (b *timedBody) finish() {
	if b.done {
		return
	}
	b.done = true
	b.x.upstreamTime += time.Since(b.start)
	b.span.End()
}

func (h *Handler) readBody(resp *http.Response, x *Exchange) (usage.Result, []byte, error) {
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return usage.Result{}, nil, err
	}
	res, err := usage.FromJSON(raw)
	if err != nil && resp.StatusCode < 300 {
		h.o.Log.Warn("unparseable upstream response", "request_id", x.Event.RequestID, "status", resp.StatusCode)
	}
	return res, raw, nil
}

// account adds one attempt's usage and outcome to the event.
func (h *Handler) account(x *Exchange, status int, res usage.Result) {
	x.Result = res
	e := x.Event
	e.HTTPStatus = status
	e.StopReason, e.ErrorType = res.StopReason, res.ErrorType
	if status >= 400 && e.ErrorType == "" {
		e.ErrorType = fmt.Sprintf("http_%d", status)
	}
	e.Status = events.StatusOK
	if status >= 400 || res.ErrorType != "" {
		e.Status = events.StatusUpstreamError
	}
	h.o.Hooks.Cost(x, x.Out.Model, res.Usage)
	e.InputTokens += res.Usage.InputTokens
	e.OutputTokens += res.Usage.OutputTokens
	e.CacheRead += res.Usage.CacheReadTokens
	e.CacheWrite += res.Usage.CacheWriteTokens
}

func (h *Handler) writeBuffered(w http.ResponseWriter, resp *http.Response, raw []byte, x *Exchange) {
	copyResponseHeaders(w.Header(), resp.Header)
	w.Header().Set(ServedHeader, x.Out.Model)
	w.Header().Set(CacheHeader, x.Event.ResponseCache)
	w.Header().Set(CostHeader, x.Event.CostUSD.String()) // known only for buffered responses
	w.Header().Del("Content-Length")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(raw)
}

// relayStream forwards an SSE response chunk by chunk, flushing after every read, while
// the parser collects usage on the side.
func (h *Handler) relayStream(w http.ResponseWriter, resp *http.Response, x *Exchange) {
	defer func() { _ = resp.Body.Close() }()
	copyResponseHeaders(w.Header(), resp.Header)
	w.Header().Set(ServedHeader, x.Out.Model)
	w.Header().Set(CacheHeader, x.Event.ResponseCache)
	w.Header().Del("Content-Length")
	w.WriteHeader(resp.StatusCode)
	rc := http.NewResponseController(w)

	p := usage.SSEParser{CollectText: x.CollectText}
	tee := h.o.Hooks.StreamRecorder(x, resp) // nil unless the response may be cached
	buf := make([]byte, 32<<10)
	clientGone := false
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			_, _ = p.Write(buf[:n])
			if tee != nil {
				_, _ = tee.Write(buf[:n])
			}
			if !clientGone {
				if _, werr := w.Write(buf[:n]); werr != nil {
					clientGone = true
				} else {
					_ = rc.Flush()
				}
			}
		}
		if err != nil {
			res := p.Result()
			h.account(x, resp.StatusCode, res)
			if !errors.Is(err, io.EOF) && res.StopReason == "" {
				x.Event.Status, x.Event.ErrorType = events.StatusUpstreamError, "stream_interrupted"
			}
			if clientGone {
				x.Event.Status = events.StatusCanceled
			}
			if tee != nil && errors.Is(err, io.EOF) && !clientGone {
				tee.Commit(res)
			}
			return
		}
	}
}

func (h *Handler) replay(w http.ResponseWriter, x *Exchange, c *Cached) {
	for k, v := range c.Header {
		w.Header()[k] = v
	}
	w.Header().Set(ServedHeader, c.Model)
	w.Header().Set(CacheHeader, events.CacheHit)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(c.Body)
	e := x.Event
	e.HTTPStatus, e.Status, e.ResponseCache, e.Served = http.StatusOK, events.StatusOK, events.CacheHit, c.Model
	e.StopReason = c.StopReason
	e.TTFTMs = ms(time.Since(x.Start))
}

// countTokens forwards token counting requests without metering them.
func (h *Handler) countTokens(w http.ResponseWriter, r *http.Request) {
	if _, err := h.o.Keys.Authenticate(r.Header.Get(auth.Header)); err != nil {
		writeError(w, http.StatusUnauthorized, "authentication_error", err.Error())
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, h.o.MaxBodyBytes))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body too large")
		return
	}
	req, err := message.Parse(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	x := &Exchange{Start: time.Now(), Out: req, Event: &events.Event{}}
	resp, err := h.send(r.Context(), r, h.upstreamFor(req.Model), body, x)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "upstream unavailable")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (h *Handler) upstreamFor(model string) *Upstream {
	return h.o.Upstreams[h.o.ModelUpstream(model)]
}

// reject answers with a gateway-generated error and marks the event as a client error.
func (h *Handler) reject(w http.ResponseWriter, x *Exchange, status int, typ, msg string) {
	x.Event.HTTPStatus, x.Event.Status, x.Event.ErrorType = status, events.StatusClientError, typ
	if x.Event.Feature == "" {
		x.Event.Feature = x.Feature
	}
	w.Header().Set("X-Tokengate-Error", "true")
	writeError(w, status, typ, msg)
}

// finish records metrics, the trace span attributes and the event.
func (h *Handler) finish(x *Exchange, span trace.Span) {
	e := x.Event
	total := time.Since(x.Start)
	e.EventTime = events.Time(x.Start)
	e.TotalMs = ms(total)
	overhead := max(total-x.upstreamTime, 0)
	e.OverheadMs = ms(overhead)
	h.o.Hooks.Finish(x)

	feature := "none" // rejected before the feature was read
	if e.Feature != "" {
		feature = h.o.Hooks.FeatureLabel(e.Feature)
	}
	m := h.o.Metrics
	model := h.o.Hooks.ModelLabel(e.Served)
	m.Requests.WithLabelValues(feature, model, e.Status, e.RouteReason, e.ResponseCache).Inc()
	m.Duration.WithLabelValues(feature).Observe(total.Seconds())
	if e.Status != events.StatusClientError {
		m.Overhead.Observe(overhead.Seconds())
	}
	if e.TTFTMs > 0 {
		m.TTFT.WithLabelValues(feature).Observe(e.TTFTMs / 1000)
	}
	if e.Served != "" {
		m.Tokens.WithLabelValues(feature, model, "input").Add(float64(e.InputTokens))
		m.Tokens.WithLabelValues(feature, model, "output").Add(float64(e.OutputTokens))
		m.Tokens.WithLabelValues(feature, model, "cache_read").Add(float64(e.CacheRead))
		m.Tokens.WithLabelValues(feature, model, "cache_write").Add(float64(e.CacheWrite))
		m.CostUSD.WithLabelValues(feature, model).Add(float64(e.CostUSD) / 1e9)
		m.BaselineUSD.WithLabelValues(feature).Add(float64(e.BaselineUSD) / 1e9)
	}

	span.SetAttributes(
		attribute.String("tokengate.request_id", e.RequestID),
		attribute.String("tokengate.feature", e.Feature),
		attribute.String("tokengate.tenant", e.Tenant),
		attribute.String("tokengate.route_reason", e.RouteReason),
		attribute.String("tokengate.response_cache", e.ResponseCache),
		attribute.String("gen_ai.request.model", e.Requested),
		attribute.String("gen_ai.response.model", e.Served),
		attribute.Int64("gen_ai.usage.input_tokens", e.InputTokens),
		attribute.Int64("gen_ai.usage.output_tokens", e.OutputTokens),
		attribute.Int("http.response.status_code", e.HTTPStatus),
	)
	if e.Status != events.StatusOK {
		span.SetStatus(codes.Error, e.ErrorType)
	}
	if x.Req == nil {
		return // unauthenticated or malformed requests carry nothing worth analysing
	}
	h.o.Sink.Emit(e)
}

func isSSE(resp *http.Response) bool {
	return strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
}

// hopHeaders are connection-specific and never forwarded (RFC 9110 §7.6.1).
var hopHeaders = map[string]bool{
	"Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true, "Proxy-Authorization": true,
	"Proxy-Connection": true, "Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true,
}

func copyRequestHeaders(dst, src http.Header) {
	for k, vs := range src {
		if hopHeaders[k] || k == "Host" || k == "Content-Length" || k == "Accept-Encoding" || strings.HasPrefix(k, gatewayPrefix) {
			continue
		}
		dst[k] = append([]string(nil), vs...)
	}
}

func copyResponseHeaders(dst, src http.Header) {
	for k, vs := range src {
		if hopHeaders[k] {
			continue
		}
		dst[k] = append([]string(nil), vs...)
	}
}

func writeError(w http.ResponseWriter, status int, typ, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]string{"type": typ, "message": msg}})
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	s := hex.EncodeToString(b[:])
	return s[0:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:]
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
