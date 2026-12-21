package endpoints

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestParseAndRotate(t *testing.T) {
	l, err := Parse(" http://a:1/ , http://b:2,, ")
	if err != nil || l.Len() != 2 || l.Base() != "http://a:1" {
		t.Fatalf("%v %v", l, err)
	}
	l.Failed("http://b:2") // not current: ignored
	if l.Base() != "http://a:1" {
		t.Fatal("moved on a stale report")
	}
	l.Failed("http://a:1")
	if l.Base() != "http://b:2" {
		t.Fatal("did not move on")
	}
	l.Failed("http://b:2")
	if l.Base() != "http://a:1" {
		t.Fatal("did not wrap around")
	}
	for _, bad := range []string{"", ",", "ftp://x", "nohost"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestConcurrentFailuresMoveOnce(t *testing.T) {
	l := MustParse("http://a:1,http://b:2,http://c:3")
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ { // fifty requests all see a fail at once
		wg.Add(1)
		go func() { defer wg.Done(); l.Failed("http://a:1") }()
	}
	wg.Wait()
	if l.Base() != "http://b:2" {
		t.Fatalf("skipped past a healthy server: %s", l.Base())
	}
}

func TestUnreachable(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close() // nothing listens there now
	_, err := http.Get("http://" + addr + "/")
	if !Unreachable(err) {
		t.Errorf("refused connection not unreachable: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic(http.ErrAbortHandler) // reached the server, then failed
	}))
	defer srv.Close()
	_, err = http.Get(srv.URL)
	if err == nil || Unreachable(err) {
		t.Errorf("a request that reached the server counts as unreachable: %v", err)
	}
	if Unreachable(context.Canceled) || Unreachable(nil) {
		t.Error("cancel or nil counted")
	}
}
