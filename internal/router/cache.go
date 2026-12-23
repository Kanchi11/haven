package router

import (
	"container/list"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Kanchi11/haven/internal/metrics"
)

// Cache is a shared HTTP cache in front of apps: a small CDN edge.
//
// It follows the shared-cache rules of RFC 9111, cut down to what is safe
// without asking: it keeps only answers to GET requests without
// credentials that the app marked fresh for a while (s-maxage or max-age)
// and did not mark private, no-store or no-cache, that set no cookie and
// vary at most by Accept-Encoding. For an app behind the sign-in gate,
// whose answers may differ per person, the app must also say public. Each
// entry belongs to one set of serving copies, so a new release starts with
// an empty cache, and nothing is cached while a canary runs. Old entries
// leave first when the cache is full.
type Cache struct {
	MaxBytes  int64 // whole cache
	MaxObject int64 // one answer; default 1 MiB
	now       func() time.Time

	mu    sync.Mutex
	size  int64
	lru   *list.List // front: most recently used
	items map[string]*list.Element

	hits    metrics.Counter
	counted bool
}

type cached struct {
	key    string
	status int
	header http.Header
	body   []byte
	stored time.Time
	ttl    time.Duration
}

func (c *cached) bytes() int64 {
	n := int64(len(c.body) + len(c.key) + 64)
	for k, vs := range c.header {
		for _, v := range vs {
			n += int64(len(k) + len(v))
		}
	}
	return n
}

// NewCache returns a cache holding up to maxBytes.
func NewCache(maxBytes int64) *Cache {
	return &Cache{MaxBytes: maxBytes, MaxObject: 1 << 20, now: time.Now, lru: list.New(), items: map[string]*list.Element{}}
}

// EnableCache puts c in front of every app.
func (h *Handler) EnableCache(c *Cache) {
	c.hits = h.metrics.NewCounter("haven_cache_requests_total",
		"Requests that could be answered from the router's cache, by result (hit, miss, or bypass when not cacheable).", "result")
	c.counted = true
	h.cache = c
}

func (c *Cache) count(result string) {
	if c.counted {
		c.hits.Inc(result)
	}
}

// cacheKey returns the key for r, or "" when r must go to the app.
func cacheKey(r *http.Request, host string, pool *Pool) string {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return ""
	}
	if r.Header.Get("Authorization") != "" || r.Header.Get("Range") != "" || pool.canaryPercent > 0 || len(pool.canary) > 0 {
		return ""
	}
	if cc := directives(r.Header.Values("Cache-Control")); cc.has("no-cache") || cc.has("no-store") || strings.Contains(r.Header.Get("Pragma"), "no-cache") {
		return ""
	}
	var b strings.Builder
	b.WriteString(host)
	for _, t := range pool.targets {
		b.WriteByte(' ')
		b.WriteString(t.URL.Host)
	}
	b.WriteByte('\x00')
	b.WriteString(r.URL.RequestURI())
	b.WriteByte('\x00')
	if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		b.WriteString("gzip")
	}
	return b.String()
}

// serve answers from the cache, reporting whether it could.
func (c *Cache) serve(w http.ResponseWriter, r *http.Request, key string) bool {
	c.mu.Lock()
	el := c.items[key]
	var e *cached
	if el != nil {
		e = el.Value.(*cached)
		if age := c.now().Sub(e.stored); age >= e.ttl {
			c.remove(el)
			e = nil
		} else {
			c.lru.MoveToFront(el)
		}
	}
	c.mu.Unlock()
	if e == nil {
		return false
	}
	h := w.Header()
	for k, vs := range e.header {
		h[k] = vs
	}
	h.Set("Age", strconv.Itoa(int(c.now().Sub(e.stored).Seconds())))
	h.Set("X-Cache", "HIT")
	w.WriteHeader(e.status)
	if r.Method != http.MethodHead {
		w.Write(e.body)
	}
	return true
}

func (c *Cache) remove(el *list.Element) {
	e := el.Value.(*cached)
	c.lru.Remove(el)
	delete(c.items, e.key)
	c.size -= e.bytes()
}

// store keeps the answer captured in rec, if the rules allow.
func (c *Cache) store(key string, r *http.Request, rec *capture) {
	if rec.overflow || rec.flushed || r.Method != http.MethodGet {
		return
	}
	ttl, ok := freshFor(rec.status(), rec.header, r.Header.Get(userHeader) != "")
	if !ok {
		return
	}
	header := rec.header.Clone()
	for _, k := range []string{"Date", "Age", "X-Request-Id", "X-Cache"} {
		header.Del(k)
	}
	e := &cached{key: key, status: rec.status(), header: header, body: rec.body, stored: c.now(), ttl: ttl}
	if e.bytes() > c.MaxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if old := c.items[key]; old != nil {
		c.remove(old)
	}
	c.items[key] = c.lru.PushFront(e)
	c.size += e.bytes()
	for c.size > c.MaxBytes {
		c.remove(c.lru.Back())
	}
}

// freshFor reports how long an answer may be reused, if at all.
func freshFor(status int, h http.Header, signedIn bool) (time.Duration, bool) {
	switch status {
	case 200, 203, 204, 300, 301, 308, 404, 410:
	default:
		return 0, false
	}
	cc := directives(h.Values("Cache-Control"))
	if cc.has("no-store") || cc.has("private") || cc.has("no-cache") || h.Get("Set-Cookie") != "" {
		return 0, false
	}
	if signedIn && !cc.has("public") {
		return 0, false
	}
	for _, v := range h.Values("Vary") {
		for _, f := range strings.Split(v, ",") {
			if f = strings.TrimSpace(f); f != "" && !strings.EqualFold(f, "Accept-Encoding") {
				return 0, false
			}
		}
	}
	secs, ok := cc["s-maxage"]
	if !ok {
		secs, ok = cc["max-age"]
	}
	n, err := strconv.Atoi(secs)
	if !ok || err != nil || n <= 0 {
		return 0, false
	}
	return time.Duration(min(n, 86400)) * time.Second, true
}

type cacheControl map[string]string

func (c cacheControl) has(d string) bool { _, ok := c[d]; return ok }

func directives(values []string) cacheControl {
	out := cacheControl{}
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			name, val, _ := strings.Cut(strings.TrimSpace(part), "=")
			if name != "" {
				out[strings.ToLower(name)] = strings.Trim(val, `"`)
			}
		}
	}
	return out
}

// capture passes an answer to the client and keeps a copy, up to a limit.
type capture struct {
	http.ResponseWriter
	header   http.Header
	code     int
	body     []byte
	limit    int64
	overflow bool
	flushed  bool // a stream: never cached
}

func (c *capture) WriteHeader(code int) {
	if c.code == 0 && code >= 200 {
		c.code = code
		c.header = c.ResponseWriter.Header().Clone()
		c.ResponseWriter.Header().Set("X-Cache", "MISS")
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *capture) Write(b []byte) (int, error) {
	if c.code == 0 {
		c.WriteHeader(http.StatusOK)
	}
	if !c.overflow {
		if int64(len(c.body)+len(b)) > c.limit {
			c.overflow, c.body = true, nil
		} else {
			c.body = append(c.body, b...)
		}
	}
	return c.ResponseWriter.Write(b)
}

func (c *capture) Flush() {
	c.flushed = true
	http.NewResponseController(c.ResponseWriter).Flush()
}

func (c *capture) Unwrap() http.ResponseWriter { return c.ResponseWriter }

func (c *capture) status() int {
	if c.code == 0 {
		return http.StatusOK
	}
	return c.code
}
