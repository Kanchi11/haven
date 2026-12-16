package router

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
)

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestLookupNormalizesHost(t *testing.T) {
	tbl := NewTable()
	if err := tbl.Set("App.Localhost", mustURL(t, "http://127.0.0.1:9001")); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"app.localhost", "APP.LOCALHOST", "app.localhost:8080", "app.localhost."} {
		got, err := tbl.Lookup(host)
		if err != nil {
			t.Fatalf("Lookup(%q): %v", host, err)
		}
		if got.Targets()[0].URL.Host != "127.0.0.1:9001" {
			t.Fatalf("Lookup(%q) = %v", host, got)
		}
	}
}

func TestLookupUnknownAndInvalid(t *testing.T) {
	tbl := NewTable()
	if _, err := tbl.Lookup("missing.localhost"); err != ErrNoRoute {
		t.Fatalf("want ErrNoRoute, got %v", err)
	}
	if _, err := tbl.Lookup(""); err == nil || err == ErrNoRoute {
		t.Fatalf("want an empty-host error, got %v", err)
	}
	if err := tbl.Set("x.localhost", mustURL(t, "relative/path")); err == nil {
		t.Fatal("Set accepted a relative backend URL")
	}
}

func TestDelete(t *testing.T) {
	tbl := NewTable()
	_ = tbl.Set("a.localhost", mustURL(t, "http://127.0.0.1:1"))
	tbl.Delete("A.localhost:80")
	if tbl.Len() != 0 {
		t.Fatalf("route not deleted, %d left", tbl.Len())
	}
}

// Many readers and writers at once: run with -race to catch data races.
func TestTableConcurrentUse(t *testing.T) {
	tbl := NewTable()
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			_ = tbl.Set(fmt.Sprintf("app%d.localhost", i), mustURL(t, "http://127.0.0.1:9000"))
		}(i)
		go func(i int) {
			defer wg.Done()
			_, _ = tbl.Lookup(fmt.Sprintf("app%d.localhost", i))
		}(i)
	}
	wg.Wait()
	if tbl.Len() != 50 {
		t.Fatalf("want 50 routes, got %d", tbl.Len())
	}
}

func TestHandlerProxiesByHost(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "host=%s path=%s fwd=%s", r.Host, r.URL.Path, r.Header.Get("X-Forwarded-Host"))
	}))
	defer backend.Close()

	tbl := NewTable()
	_ = tbl.Set("notes.localhost", mustURL(t, backend.URL))
	front := httptest.NewServer(NewHandler(tbl, nil))
	defer front.Close()

	req, _ := http.NewRequest("GET", front.URL+"/todo", nil)
	req.Host = "notes.localhost"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	want := "host=notes.localhost path=/todo fwd=notes.localhost"
	if resp.StatusCode != 200 || string(body) != want {
		t.Fatalf("got %d %q, want 200 %q", resp.StatusCode, body, want)
	}
}

func TestHandlerUnknownHostIs404(t *testing.T) {
	front := httptest.NewServer(NewHandler(NewTable(), nil))
	defer front.Close()
	req, _ := http.NewRequest("GET", front.URL, nil)
	req.Host = "nobody.localhost"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("want 404, got %d", resp.StatusCode)
	}
}

func TestHandlerDeadBackendIs502(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close() // nothing listens there any more

	tbl := NewTable()
	_ = tbl.Set("gone.localhost", mustURL(t, deadURL))
	front := httptest.NewServer(NewHandler(tbl, nil))
	defer front.Close()
	req, _ := http.NewRequest("GET", front.URL, nil)
	req.Host = "gone.localhost"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("want 502, got %d", resp.StatusCode)
	}
}
