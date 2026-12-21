// Package loadtest sends HTTP load and reports latency percentiles.
//
// Two modes:
//
//   - Closed loop (Rate 0): Concurrency workers each send a request, wait for
//     the answer, and send the next. Throughput is whatever the server allows.
//   - Open loop (Rate > 0): requests are scheduled at a fixed rate, and each
//     one's latency is measured from when it was scheduled, not from when a
//     worker got round to sending it. A closed-loop tester stops sending while
//     the server is slow, so slow periods produce few samples and the tail
//     looks better than users experience ("coordinated omission", Gil Tene).
package loadtest

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

type Config struct {
	URL         string
	Host        string // Host header, to reach one app through a router
	Headers     http.Header
	Concurrency int
	Duration    time.Duration
	Rate        float64 // requests per second; 0: closed loop
	Timeout     time.Duration
	Client      *http.Client
}

type Result struct {
	Requests   int
	Errors     int // transport errors and timeouts
	Status     map[int]int
	Elapsed    time.Duration
	Latencies  []time.Duration // sorted
	Throughput float64         // completed requests per second
	Late       int             // open loop: requests that could not even start on time (no free worker)
}

func (r *Result) Percentile(p float64) time.Duration {
	if len(r.Latencies) == 0 {
		return 0
	}
	i := int(p/100*float64(len(r.Latencies))+0.5) - 1
	if i < 0 {
		i = 0
	}
	if i >= len(r.Latencies) {
		i = len(r.Latencies) - 1
	}
	return r.Latencies[i]
}

func (r *Result) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "requests %d in %s: %.0f/s, errors %d", r.Requests, r.Elapsed.Round(time.Millisecond), r.Throughput, r.Errors)
	if r.Late > 0 {
		fmt.Fprintf(&b, ", %d started late", r.Late)
	}
	codes := make([]int, 0, len(r.Status))
	for c := range r.Status {
		codes = append(codes, c)
	}
	sort.Ints(codes)
	for _, c := range codes {
		fmt.Fprintf(&b, ", %d: %d", c, r.Status[c])
	}
	fmt.Fprintf(&b, "\nlatency p50 %s  p90 %s  p99 %s  p99.9 %s  max %s",
		ms(r.Percentile(50)), ms(r.Percentile(90)), ms(r.Percentile(99)), ms(r.Percentile(99.9)), ms(r.Percentile(100)))
	return b.String()
}

func ms(d time.Duration) string { return fmt.Sprintf("%.2fms", float64(d.Microseconds())/1000) }

type sample struct {
	lat    time.Duration
	status int // 0: transport error
}

func Run(ctx context.Context, cfg Config) (*Result, error) {
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 1
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 10 * time.Second
	}
	client := cfg.Client
	if client == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.MaxIdleConnsPerHost = cfg.Concurrency
		client = &http.Client{Transport: tr, Timeout: cfg.Timeout}
	}
	ctx, cancel := context.WithTimeout(ctx, cfg.Duration)
	defer cancel()

	one := func(scheduled time.Time) sample {
		req, err := http.NewRequest(http.MethodGet, cfg.URL, nil)
		if err != nil {
			return sample{}
		}
		if cfg.Host != "" {
			req.Host = cfg.Host
		}
		for k, vs := range cfg.Headers {
			req.Header[k] = vs
		}
		resp, err := client.Do(req)
		if err != nil {
			return sample{lat: time.Since(scheduled)}
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return sample{lat: time.Since(scheduled), status: resp.StatusCode}
	}

	var mu sync.Mutex
	var samples []sample
	late := 0
	record := func(s sample) {
		mu.Lock()
		samples = append(samples, s)
		mu.Unlock()
	}

	start := time.Now()
	var wg sync.WaitGroup
	if cfg.Rate <= 0 {
		for i := 0; i < cfg.Concurrency; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for ctx.Err() == nil {
					record(one(time.Now()))
				}
			}()
		}
	} else {
		// A fixed schedule; a pool of workers takes the next due request.
		interval := time.Duration(float64(time.Second) / cfg.Rate)
		due := make(chan time.Time, cfg.Concurrency)
		for i := 0; i < cfg.Concurrency; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for t := range due {
					record(one(t))
				}
			}()
		}
		next := start
	schedule:
		for {
			if d := time.Until(next); d > 0 {
				select {
				case <-ctx.Done():
					break schedule
				case <-time.After(d):
				}
			} else if ctx.Err() != nil {
				break
			}
			select {
			case due <- next:
			default:
				// Every worker busy: the request is still owed, and its wait counts.
				mu.Lock()
				late++
				mu.Unlock()
				select {
				case due <- next:
				case <-ctx.Done():
					break schedule
				}
			}
			next = next.Add(interval)
		}
		close(due)
	}
	wg.Wait()
	elapsed := time.Since(start)

	res := &Result{Status: map[int]int{}, Elapsed: elapsed, Late: late}
	for _, s := range samples {
		res.Requests++
		if s.status == 0 {
			res.Errors++
			continue
		}
		res.Status[s.status]++
		res.Latencies = append(res.Latencies, s.lat)
	}
	sort.Slice(res.Latencies, func(i, j int) bool { return res.Latencies[i] < res.Latencies[j] })
	res.Throughput = float64(res.Requests) / elapsed.Seconds()
	return res, nil
}
