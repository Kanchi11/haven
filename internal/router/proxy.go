package router

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"time"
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
}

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
	h := &Handler{table: table, log: log}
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
	h.proxy.ServeHTTP(w, r)
}
