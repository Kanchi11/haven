package router

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
)

// Handler proxies each request to the app registered for its Host header.
// Unknown hosts get 404; an app that does not answer gets 502.
type Handler struct {
	table *Table
	proxy *httputil.ReverseProxy
	log   *slog.Logger
}

// backendKey carries the looked-up backend from ServeHTTP to the proxy's
// Rewrite step, so the table is read once per request.
type backendKey struct{}

// NewHandler returns an HTTP handler that routes by host using table.
func NewHandler(table *Table, log *slog.Logger) *Handler {
	if log == nil {
		log = slog.Default()
	}
	h := &Handler{table: table, log: log}
	h.proxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			backend := pr.In.Context().Value(backendKey{}).(*url.URL)
			pr.SetURL(backend)
			pr.SetXForwarded()
			pr.Out.Host = pr.In.Host // apps see the hostname the user typed
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			h.log.Warn("backend unreachable", "host", r.Host, "err", err)
			http.Error(w, "app is not responding", http.StatusBadGateway)
		},
	}
	return h
}

// ServeHTTP looks up the app for the request's host and proxies to it.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	backend, err := h.table.Lookup(r.Host)
	if err != nil {
		if errors.Is(err, ErrNoRoute) {
			http.Error(w, "no app at this address", http.StatusNotFound)
			return
		}
		http.Error(w, "bad host", http.StatusBadRequest)
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), backendKey{}, backend))
	h.proxy.ServeHTTP(w, r)
}
