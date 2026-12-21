package metrics

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestBucketOf(t *testing.T) {
	cases := map[time.Duration]int{
		0: 0, 5 * time.Millisecond: 0, 5*time.Millisecond + 1: 1, 99 * time.Millisecond: 4,
		100 * time.Millisecond: 4, 10 * time.Second: 10, 11 * time.Second: 11, time.Hour: 11,
	}
	for d, want := range cases {
		if got := BucketOf(d); got != want {
			t.Errorf("BucketOf(%v) = %d, want %d", d, got, want)
		}
	}
	if len(Buckets)+1 != NumBuckets {
		t.Fatal("NumBuckets out of step with Buckets")
	}
}

func TestQuantile(t *testing.T) {
	var l Latency
	if !math.IsNaN(l.Quantile(0.5)) {
		t.Error("empty histogram should give NaN")
	}
	l[0] = 90 // 90 requests in (0, 5 ms]
	l[4] = 10 // 10 in (50, 100 ms]
	if got := l.Quantile(0.5); got < 2.7 || got > 2.8 {
		t.Errorf("p50 = %.2f, want about 2.78 (interpolated in the first bucket)", got)
	}
	if got := l.Quantile(0.99); math.Abs(got-95) > 0.01 {
		t.Errorf("p99 = %.2f, want 95 (90%% of the way through 50-100 ms)", got)
	}
	if got := l.AtMost(50); got != 90 {
		t.Errorf("AtMost(50) = %d", got)
	}
	var slow Latency
	slow[NumBuckets-1] = 5
	if got := slow.Quantile(0.99); got != 10000 {
		t.Errorf("p99 in the open bucket = %v, want its lower bound", got)
	}
	var m Latency
	m.Add(l)
	m.Add(l)
	if m.Count() != 200 || m.Quantile(0.99) != l.Quantile(0.99) {
		t.Error("merging two copies should double counts and keep quantiles")
	}
}

func TestPrometheusFormat(t *testing.T) {
	r := NewRegistry()
	c := r.NewCounter("haven_requests_total", "Requests by app and status class.", "host", "code")
	h := r.NewHistogram("haven_request_duration_seconds", "Request latency.", "host")
	c.Inc("a.test", "2xx")
	c.Add(2, "a.test", "5xx")
	c.Inc(`we"ird`, "2xx")
	h.Observe(3*time.Millisecond, "a.test")
	h.Observe(70*time.Millisecond, "a.test")
	r.NewGaugeFunc("haven_nodes", "Machines by state.", []string{"state"}, func() []Sample {
		return []Sample{{[]string{"ready"}, 2}, {[]string{"lost"}, 0}}
	})
	var b strings.Builder
	if err := r.WritePrometheus(&b); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{
		"# TYPE haven_requests_total counter",
		`haven_requests_total{host="a.test",code="5xx"} 2`,
		`haven_requests_total{host="we\"ird",code="2xx"} 1`,
		"# TYPE haven_request_duration_seconds histogram",
		`haven_request_duration_seconds_bucket{host="a.test",le="0.005"} 1`,
		`haven_request_duration_seconds_bucket{host="a.test",le="0.05"} 1`,
		`haven_request_duration_seconds_bucket{host="a.test",le="0.1"} 2`,
		`haven_request_duration_seconds_bucket{host="a.test",le="+Inf"} 2`,
		`haven_request_duration_seconds_sum{host="a.test"} 0.073`,
		`haven_request_duration_seconds_count{host="a.test"} 2`,
		`haven_nodes{state="lost"} 0`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	r.Forget("haven_requests_total", 0, "a.test")
	b.Reset()
	r.WritePrometheus(&b)
	if strings.Contains(b.String(), `haven_requests_total{host="a.test"`) {
		t.Error("Forget left the deleted app's series")
	}
}
