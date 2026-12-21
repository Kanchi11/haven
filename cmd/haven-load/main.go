// haven-load sends HTTP load to a URL and reports latency percentiles.
//
//	haven-load -url http://127.0.0.1:8080/ -host notes.localhost -c 32 -d 20s
//	haven-load -url http://127.0.0.1:8080/ -host notes.localhost -rate 2000 -c 64 -d 20s
package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/Kanchi11/haven/internal/loadtest"
)

func main() {
	url := flag.String("url", "", "URL to request")
	host := flag.String("host", "", "Host header (an app's name, through the router)")
	c := flag.Int("c", 16, "concurrent connections")
	d := flag.Duration("d", 10*time.Second, "duration")
	rate := flag.Float64("rate", 0, "requests per second on a fixed schedule (0: as fast as the server answers)")
	timeout := flag.Duration("timeout", 10*time.Second, "per-request timeout")
	headers := http.Header{}
	flag.Func("header", `extra request header "Name: value"; repeatable (e.g. a session cookie)`, func(v string) error {
		k, val, ok := strings.Cut(v, ":")
		if !ok {
			return fmt.Errorf("want Name: value")
		}
		headers.Add(strings.TrimSpace(k), strings.TrimSpace(val))
		return nil
	})
	flag.Parse()
	if *url == "" {
		flag.Usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	res, err := loadtest.Run(ctx, loadtest.Config{URL: *url, Host: *host, Concurrency: *c, Duration: *d, Rate: *rate, Timeout: *timeout, Headers: headers})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(res)
}
