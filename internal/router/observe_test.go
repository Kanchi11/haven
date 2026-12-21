package router

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestRequestsMeasuredAndTraced(t *testing.T) {
	var gotTrace string
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTrace = r.Header.Get("Traceparent")
		switch r.URL.Path {
		case "/fail":
			http.Error(w, "boom", http.StatusInternalServerError)
		case "/slow":
			time.Sleep(150 * time.Millisecond)
			fmt.Fprint(w, "late")
		case "/stream":
			w.Write([]byte("first\n"))
			http.NewResponseController(w).Flush()
			time.Sleep(200 * time.Millisecond)
			w.Write([]byte("second\n"))
		default:
			fmt.Fprint(w, "ok")
		}
	}))
	defer app.Close()

	table := NewTable()
	table.Set("shop.test", mustURL(t, app.URL))
	h := NewHandler(table, nil)
	act := NewActivity()
	h.EnableSleep(func(context.Context, string) error { return nil }, time.Second, act)
	front := httptest.NewServer(h)
	defer front.Close()

	get := func(path string) *http.Response {
		req, _ := http.NewRequest(http.MethodGet, front.URL+path, nil)
		req.Host = "shop.test"
		req.Header.Set("Traceparent", "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbb-01") // a client's: replaced
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	for range 2 {
		get("/").Body.Close()
	}
	get("/slow").Body.Close()
	resp := get("/fail")
	resp.Body.Close()
	id := resp.Header.Get("X-Request-Id")
	if !regexp.MustCompile(`^00-[0-9a-f]{32}-[0-9a-f]{16}-01$`).MatchString(gotTrace) || strings.Contains(gotTrace, "aaaa") {
		t.Errorf("app saw traceparent %q, want a fresh one", gotTrace)
	}
	if len(id) != 32 || !strings.Contains(gotTrace, id) {
		t.Errorf("X-Request-Id %q does not match the trace %q", id, gotTrace)
	}

	// Streaming still reaches the client before the app finishes.
	resp = get("/stream")
	start := time.Now()
	line, _ := bufio.NewReader(resp.Body).ReadString('\n')
	if line != "first\n" || time.Since(start) > 150*time.Millisecond {
		t.Errorf("first streamed line %q after %v: flushing broke", line, time.Since(start))
	}
	resp.Body.Close()
	time.Sleep(300 * time.Millisecond) // let the stream's request finish and be counted

	var b strings.Builder
	h.Metrics().WritePrometheus(&b)
	out := b.String()
	for _, want := range []string{
		`haven_requests_total{host="shop.test",code="2xx"} 4`,
		`haven_requests_total{host="shop.test",code="5xx"} 1`,
		`haven_request_duration_seconds_count{host="shop.test"} 5`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	st := act.DrainStats()["shop.test"]
	if st.Requests != 5 || st.Errors != 1 || st.Latency.Count() != 5 {
		t.Errorf("stats %+v", st)
	}
	// The slow answer is the one in the 100-250 ms bucket; the stream, whose
	// headers came at once, counts as fast however long it stayed open.
	if st.Latency[5] != 1 || st.Latency[0] != 4 {
		t.Errorf("latency buckets %v, want 4 fast and the 150 ms one in (100, 250]", st.Latency)
	}

	// An app that cannot be reached counts as a failure.
	table.Set("shop.test", &url.URL{Scheme: "http", Host: "127.0.0.1:1"})
	get("/").Body.Close()
	if st := act.DrainStats()["shop.test"]; st.Requests != 1 || st.Errors != 1 {
		t.Errorf("unreachable app: %+v", st)
	}
}
