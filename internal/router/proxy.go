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
	table *Table
	proxy *httputil.ReverseProxy
	log   *slog.Logger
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
			pr.SetURL(pool.targets[0].URL) // scheme and path; the transport picks the copy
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
	r = r.WithContext(context.WithValue(r.Context(), poolKey{}, pool))
	h.proxy.ServeHTTP(w, r)
}
