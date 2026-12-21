package router

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestTLSAsk(t *testing.T) {
	tbl := NewTable()
	u, _ := url.Parse("http://127.0.0.1:9")
	tbl.ReplaceAll(map[string][]*url.URL{"notes.haven.example.com": {u}}, []string{"napper.haven.example.com"})
	h := TLSAsk(tbl, "haven.example.com")
	cases := map[string]int{
		"notes.haven.example.com":     200, // an app
		"NOTES.haven.example.com.":    200, // case and trailing dot ignored
		"napper.haven.example.com":    200, // asleep apps still need their certificate
		"login.haven.example.com":     200,
		"console.haven.example.com":   200,
		"ghost.haven.example.com":     403, // no such app
		"a.b.haven.example.com":       403, // only one label under the domain
		"haven.example.com.evil.test": 403,
		"evil.test":                   403,
		"":                            400,
	}
	for name, want := range cases {
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest(http.MethodGet, "/tls-allow?domain="+url.QueryEscape(name), nil))
		if rec.Code != want {
			t.Errorf("%q: %d, want %d", name, rec.Code, want)
		}
	}
}
