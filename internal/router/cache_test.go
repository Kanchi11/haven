package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// cacheSetup runs an app whose answers carry the Cache-Control that the
// request's ?cc= asks for, and counts the requests that reach it.
func cacheSetup(t *testing.T) (*Handler, *Table, *atomic.Int64, *Cache) {
	var hits atomic.Int64
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if cc := r.URL.Query().Get("cc"); cc != "" {
			w.Header().Set("Cache-Control", cc)
		}
		if r.URL.Query().Get("cookie") != "" {
			w.Header().Set("Set-Cookie", "s=1")
		}
		if v := r.URL.Query().Get("vary"); v != "" {
			w.Header().Set("Vary", v)
		}
		fmt.Fprintf(w, "answer %d for %s", n, r.Header.Get(userHeader))
	}))
	t.Cleanup(app.Close)
	tbl := NewTable()
	if err := tbl.Set("shop.localhost", mustURL(t, app.URL)); err != nil {
		t.Fatal(err)
	}
	h := NewHandler(tbl, nil)
	c := NewCache(1 << 20)
	h.EnableCache(c)
	return h, tbl, &hits, c
}

func cget(h http.Handler, path string, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "http://shop.localhost"+path, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestCacheKeepsFreshPublicAnswers(t *testing.T) {
	h, _, hits, c := cacheSetup(t)
	path := "/?cc=max-age=60"
	first := cget(h, path)
	second := cget(h, path)
	if first.Body.String() != "answer 1 for " || second.Body.String() != first.Body.String() {
		t.Fatalf("bodies %q %q", first.Body, second.Body)
	}
	if hits.Load() != 1 || second.Header().Get("X-Cache") != "HIT" || first.Header().Get("X-Cache") != "MISS" {
		t.Fatalf("app hit %d times; X-Cache %q then %q", hits.Load(), first.Header().Get("X-Cache"), second.Header().Get("X-Cache"))
	}
	// After its lifetime the answer is fetched again.
	c.now = func() time.Time { return time.Now().Add(61 * time.Second) }
	if cget(h, path); hits.Load() != 2 {
		t.Fatalf("a stale answer was served (app hit %d times)", hits.Load())
	}
}

func TestCacheRefusesWhatItMustNotKeep(t *testing.T) {
	cases := map[string][]string{
		"no lifetime":               {"/?cc="},
		"private":                   {"/?cc=private,max-age=60"},
		"no-store":                  {"/?cc=no-store,max-age=60"},
		"sets a cookie":             {"/?cc=max-age=60&cookie=1"},
		"varies by cookie":          {"/?cc=max-age=60&vary=Cookie"},
		"credentials":               {"/?cc=max-age=60", "Authorization", "Bearer x"},
		"client no-cache":           {"/?cc=max-age=60", "Cache-Control", "no-cache"},
		"signed-in, public missing": {"/?cc=max-age=60", userHeader, "ann@example.com"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h, _, hits, _ := cacheSetup(t)
			cget(h, c[0], c[1:]...)
			cget(h, c[0], c[1:]...)
			if hits.Load() != 2 {
				t.Fatalf("cached: the app was asked %d times", hits.Load())
			}
		})
	}
}

func TestCacheSignedInNeedsPublic(t *testing.T) {
	h, _, hits, _ := cacheSetup(t)
	cget(h, "/?cc=public,max-age=60", userHeader, "ann@example.com")
	w := cget(h, "/?cc=public,max-age=60", userHeader, "bob@example.com")
	if hits.Load() != 1 || w.Header().Get("X-Cache") != "HIT" {
		t.Fatalf("an answer the app called public was not shared (asked %d times)", hits.Load())
	}
}

// A new release (new copies) never sees the old release's answers.
func TestCacheStartsEmptyForNewCopies(t *testing.T) {
	h, tbl, hits, _ := cacheSetup(t)
	cget(h, "/?cc=max-age=60")
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "new release")
	}))
	defer other.Close()
	tbl.Set("shop.localhost", mustURL(t, other.URL))
	if w := cget(h, "/?cc=max-age=60"); w.Body.String() != "new release" {
		t.Fatalf("served %q after the release changed", w.Body)
	}
	_ = hits
}

func TestCacheEvictsOldestWhenFull(t *testing.T) {
	h, _, hits, c := cacheSetup(t)
	c.MaxBytes = 1000
	for i := range 20 {
		cget(h, fmt.Sprintf("/?cc=max-age=60&i=%d", i))
	}
	if c.size > c.MaxBytes || len(c.items) == 0 || len(c.items) == 20 {
		t.Fatalf("size %d of %d, %d entries", c.size, c.MaxBytes, len(c.items))
	}
	before := hits.Load()
	cget(h, "/?cc=max-age=60&i=19") // the newest is still there
	cget(h, "/?cc=max-age=60&i=0")  // the oldest is gone
	if hits.Load() != before+1 {
		t.Fatalf("eviction order wrong: app asked %d more times", hits.Load()-before)
	}
}
