package router

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"strconv"
	"time"

	"github.com/Kanchi11/haven/internal/metrics"
)

// Handler proxies each request to a running copy of the app registered for
// its Host header, balancing across copies and retrying safely on another
// copy when one fails. Unknown hosts get 404; an app with no answering copy
// gets 502.
type Handler struct {
	table    *Table
	proxy    *httputil.ReverseProxy
	log      *slog.Logger
	activity *Activity
	waker    *waker
	cache    *Cache

	metrics  *metrics.Registry
	requests metrics.Counter   // by host and status class
	duration metrics.Histogram // by host
}

// Metrics returns the router's metrics, for its /metrics endpoint.
func (h *Handler) Metrics() *metrics.Registry { return h.metrics }

// EnableSleep lets requests wake sleeping apps (holding each request up to
// timeout while the app starts) and records activity for idle detection.
func (h *Handler) EnableSleep(wake func(ctx context.Context, host string) error, timeout time.Duration, act *Activity) {
	h.activity = act
	if bt, ok := h.proxy.Transport.(*balancingTransport); ok && act != nil {
		bt.record = act.Record // outcomes for canary comparisons
	}
	h.waker = &waker{wake: wake, timeout: timeout, log: h.log, pending: map[string]time.Time{}}
}

// NewHandler returns an HTTP handler that routes by host using table.
func NewHandler(table *Table, log *slog.Logger) *Handler {
	if log == nil {
		log = slog.Default()
	}
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.MaxIdleConnsPerHost = 64 // keep connections to each app copy warm
	h := &Handler{table: table, log: log, metrics: metrics.NewRegistry()}
	h.requests = h.metrics.NewCounter("haven_requests_total",
		"Requests proxied to apps, by app host and status class (5xx includes apps that could not be reached).", "host", "code")
	h.duration = h.metrics.NewHistogram("haven_request_duration_seconds",
		"Time from the router receiving a request to the app's answer headers, waking included.", "host")
	h.proxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pool := pr.In.Context().Value(poolKey{}).(*Pool)
			pr.SetURL(pool.targets[0].URL) // scheme and path; the transport picks the copy (a pool always has targets here)
			pr.SetXForwarded()
			pr.Out.Host = pr.In.Host // apps see the hostname the user typed
		},
		Transport: &balancingTransport{base: base, now: time.Now},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			h.log.Warn("backend unreachable", "host", r.Host, "err", err)
			http.Error(w, "app is not responding", http.StatusBadGateway)
		},
	}
	return h
}

// ServeHTTP looks up the app for the request's host and proxies to it.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	pool, err := h.table.Lookup(r.Host)
	if err != nil {
		if errors.Is(err, ErrNoRoute) {
			http.Error(w, "no app at this address", http.StatusNotFound)
			return
		}
		http.Error(w, "bad host", http.StatusBadRequest)
		return
	}
	host, _ := normalizeHost(r.Host)
	if h.activity != nil {
		h.activity.Touch(host)
	}
	// Each request gets a W3C trace context, started here at the edge
	// (a client's own trace ids are not trusted); apps that log it can be
	// matched with the router's log, and users can quote the request id.
	traceID := newTraceID()
	r.Header.Set("Traceparent", "00-"+traceID+"-"+newSpanID()+"-01")
	w.Header().Set("X-Request-Id", traceID)
	start := time.Now()
	rec := &statusRecorder{ResponseWriter: w}
	w = rec
	defer func() { h.observe(host, rec.status(), rec.latency(start), traceID) }()
	if len(pool.targets) == 0 { // asleep, or between copies
		if h.waker == nil {
			http.Error(w, "app is not running", http.StatusServiceUnavailable)
			return
		}
		if pool, err = h.waker.await(r.Context(), h.table, host); err != nil {
			if errors.Is(err, context.Canceled) {
				return // the client gave up
			}
			w.Header().Set("Retry-After", "5")
			http.Error(w, "the app is waking up; try again in a few seconds", http.StatusServiceUnavailable)
			return
		}
	}
	r = r.WithContext(context.WithValue(r.Context(), poolKey{}, pool))
	if h.cache == nil {
		h.proxy.ServeHTTP(w, r)
		return
	}
	key := cacheKey(r, host, pool)
	if key == "" {
		h.cache.count("bypass")
		h.proxy.ServeHTTP(w, r)
		return
	}
	if h.cache.serve(w, r, key) {
		h.cache.count("hit")
		return
	}
	h.cache.count("miss")
	limit := h.cache.MaxObject
	if limit <= 0 {
		limit = 1 << 20
	}
	cw := &capture{ResponseWriter: w, limit: limit}
	h.proxy.ServeHTTP(cw, r)
	h.cache.store(key, r, cw)
}

// observe records one finished request.
func (h *Handler) observe(host string, code int, d time.Duration, traceID string) {
	h.requests.Inc(host, strconv.Itoa(code/100)+"xx")
	h.duration.Observe(d, host)
	if h.activity != nil {
		h.activity.Observe(host, code >= 500, d)
	}
	if code >= 500 || d > 5*time.Second {
		h.log.Warn("request", "host", host, "status", code, "ms", d.Milliseconds(), "trace_id", traceID)
	}
}

func newTraceID() string { return randomHex(16) }
func newSpanID() string  { return randomHex(8) }

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// statusRecorder notes the status an app answered with. Unwrap lets the
// proxy reach the real writer's Flush and Hijack (streaming, WebSockets).
//
// Latency is measured to the answer's headers, not its end: a stream or a
// WebSocket can stay open for minutes, and a slow client's download says
// nothing about the app.
type statusRecorder struct {
	http.ResponseWriter
	code     int
	headerAt time.Time
}

func (s *statusRecorder) answered(code int) {
	if s.code == 0 {
		s.code, s.headerAt = code, time.Now()
	}
}

func (s *statusRecorder) WriteHeader(code int) {
	if code >= 200 { // 1xx are interim answers
		s.answered(code)
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	s.answered(http.StatusOK)
	return s.ResponseWriter.Write(b)
}

func (s *statusRecorder) Flush() {
	s.answered(http.StatusOK)
	http.NewResponseController(s.ResponseWriter).Flush()
}

func (s *statusRecorder) latency(start time.Time) time.Duration {
	if s.headerAt.IsZero() {
		return time.Since(start)
	}
	return s.headerAt.Sub(start)
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func (s *statusRecorder) status() int {
	if s.code == 0 {
		return http.StatusOK // the handler wrote nothing: net/http sends 200
	}
	return s.code
}
