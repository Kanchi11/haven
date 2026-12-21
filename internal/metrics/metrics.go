// Package metrics holds Haven's counters and latency histograms and writes
// them in the Prometheus text format, so any Prometheus-compatible system
// can scrape the router and the control plane. It has no dependencies.
//
// Latency is kept in fixed buckets (as Prometheus histograms do): a bucket
// count is a small array that adds up across machines and over time, so
// routers can send summaries and the control plane can merge them and still
// compute percentiles. Averages cannot be merged that way, and a mean
// latency hides the slow requests users notice.
package metrics

import (
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Buckets are the upper bounds, in milliseconds, of the latency buckets;
// one more bucket holds everything slower.
var Buckets = []float64{5, 10, 25, 50, 100, 250, 500, 1000, 2500, 5000, 10000}

// NumBuckets is the length of a Latency's counts: len(Buckets)+1.
const NumBuckets = 12

// Latency counts requests per latency bucket.
type Latency [NumBuckets]int64

// BucketOf returns the index of the bucket for d.
func BucketOf(d time.Duration) int {
	ms := float64(d) / float64(time.Millisecond)
	return sort.SearchFloat64s(Buckets, ms) // first bound >= ms
}

// Add merges o into l.
func (l *Latency) Add(o Latency) {
	for i := range l {
		l[i] += o[i]
	}
}

// Count is the number of requests counted.
func (l Latency) Count() int64 {
	var n int64
	for _, c := range l {
		n += c
	}
	return n
}

// AtMost is how many requests took at most bound milliseconds, where bound
// is one of Buckets.
func (l Latency) AtMost(bound float64) int64 {
	var n int64
	for i, b := range Buckets {
		if b > bound {
			break
		}
		n += l[i]
	}
	return n
}

// Quantile estimates the q-quantile (0.99 = p99) in milliseconds by linear
// interpolation inside the bucket that holds it, as Prometheus's
// histogram_quantile does. It returns NaN with no requests; a quantile in
// the open-ended last bucket is reported as that bucket's lower bound.
func (l Latency) Quantile(q float64) float64 {
	total := l.Count()
	if total == 0 {
		return math.NaN()
	}
	rank := q * float64(total)
	var seen int64
	for i, c := range l {
		if c == 0 || float64(seen+c) < rank {
			seen += c
			continue
		}
		if i == len(Buckets) {
			return Buckets[len(Buckets)-1]
		}
		lo := 0.0
		if i > 0 {
			lo = Buckets[i-1]
		}
		return lo + (Buckets[i]-lo)*(rank-float64(seen))/float64(c)
	}
	return Buckets[len(Buckets)-1]
}

// Registry holds labelled counters, gauges and histograms.
type Registry struct {
	mu       sync.Mutex
	families map[string]*family
}

type family struct {
	name, help, kind string
	labels           []string
	series           map[string]*series // by joined label values
	gauge            func() []Sample    // computed when written, for gauges read from elsewhere
}

type series struct {
	values  []string
	counter atomic.Int64
	gauge   atomic.Int64 // float bits
	hist    struct {
		mu     sync.Mutex
		counts Latency
		sumMS  float64
	}
}

// Sample is a gauge's value for one set of label values.
type Sample struct {
	Labels []string
	Value  float64
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry { return &Registry{families: map[string]*family{}} }

func (r *Registry) family(name, help, kind string, labels []string) *family {
	r.mu.Lock()
	defer r.mu.Unlock()
	if f, ok := r.families[name]; ok {
		if f.kind != kind || strings.Join(f.labels, ",") != strings.Join(labels, ",") {
			panic(fmt.Sprintf("metrics: %s registered twice with different shapes", name))
		}
		return f
	}
	f := &family{name: name, help: help, kind: kind, labels: labels, series: map[string]*series{}}
	r.families[name] = f
	return f
}

func (f *family) with(mu *sync.Mutex, values []string) *series {
	if len(values) != len(f.labels) {
		panic(fmt.Sprintf("metrics: %s wants %d label values, got %d", f.name, len(f.labels), len(values)))
	}
	key := strings.Join(values, "\xff")
	mu.Lock()
	defer mu.Unlock()
	s := f.series[key]
	if s == nil {
		s = &series{values: append([]string(nil), values...)}
		f.series[key] = s
	}
	return s
}

// Counter is a family of counters.
type Counter struct {
	r *Registry
	f *family
}

// NewCounter registers a counter family.
func (r *Registry) NewCounter(name, help string, labels ...string) Counter {
	return Counter{r, r.family(name, help, "counter", labels)}
}

// Add adds n to the counter with these label values.
func (c Counter) Add(n int64, values ...string) { c.f.with(&c.r.mu, values).counter.Add(n) }

// Inc adds one.
func (c Counter) Inc(values ...string) { c.Add(1, values...) }

// Histogram is a family of latency histograms.
type Histogram struct {
	r *Registry
	f *family
}

// NewHistogram registers a latency histogram family (seconds in the output,
// as Prometheus convention asks).
func (r *Registry) NewHistogram(name, help string, labels ...string) Histogram {
	return Histogram{r, r.family(name, help, "histogram", labels)}
}

// Observe records one duration.
func (h Histogram) Observe(d time.Duration, values ...string) {
	s := h.f.with(&h.r.mu, values)
	s.hist.mu.Lock()
	s.hist.counts[BucketOf(d)]++
	s.hist.sumMS += float64(d) / float64(time.Millisecond)
	s.hist.mu.Unlock()
}

// NewGaugeFunc registers a gauge family whose samples are computed by fn
// each time metrics are written.
func (r *Registry) NewGaugeFunc(name, help string, labels []string, fn func() []Sample) {
	f := r.family(name, help, "gauge", labels)
	r.mu.Lock()
	f.gauge = fn
	r.mu.Unlock()
}

// Forget removes every series whose label at index i has value v (an app
// that was deleted), so the output does not grow without end.
func (r *Registry) Forget(name string, i int, v string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if f := r.families[name]; f != nil {
		for k, s := range f.series {
			if i < len(s.values) && s.values[i] == v {
				delete(f.series, k)
			}
		}
	}
}

// WritePrometheus writes every family in the Prometheus text format, sorted
// so the output is stable.
func (r *Registry) WritePrometheus(w io.Writer) error {
	r.mu.Lock()
	names := make([]string, 0, len(r.families))
	for n := range r.families {
		names = append(names, n)
	}
	sort.Strings(names)
	fams := make([]*family, len(names))
	for i, n := range names {
		fams[i] = r.families[n]
	}
	r.mu.Unlock()

	var b strings.Builder
	for _, f := range fams {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n", f.name, escapeHelp(f.help), f.name, f.kind)
		if f.gauge != nil {
			samples := f.gauge()
			sort.Slice(samples, func(i, j int) bool {
				return strings.Join(samples[i].Labels, "\xff") < strings.Join(samples[j].Labels, "\xff")
			})
			for _, s := range samples {
				fmt.Fprintf(&b, "%s%s %s\n", f.name, labelString(f.labels, s.Labels, "", ""), formatFloat(s.Value))
			}
			continue
		}
		r.mu.Lock()
		ss := make([]*series, 0, len(f.series))
		for _, s := range f.series {
			ss = append(ss, s)
		}
		r.mu.Unlock()
		sort.Slice(ss, func(i, j int) bool {
			return strings.Join(ss[i].values, "\xff") < strings.Join(ss[j].values, "\xff")
		})
		for _, s := range ss {
			switch f.kind {
			case "counter":
				fmt.Fprintf(&b, "%s%s %d\n", f.name, labelString(f.labels, s.values, "", ""), s.counter.Load())
			case "histogram":
				s.hist.mu.Lock()
				counts, sum := s.hist.counts, s.hist.sumMS
				s.hist.mu.Unlock()
				var cum int64
				for i, bound := range Buckets {
					cum += counts[i]
					fmt.Fprintf(&b, "%s_bucket%s %d\n", f.name, labelString(f.labels, s.values, "le", formatFloat(bound/1000)), cum)
				}
				cum += counts[len(Buckets)]
				fmt.Fprintf(&b, "%s_bucket%s %d\n", f.name, labelString(f.labels, s.values, "le", "+Inf"), cum)
				fmt.Fprintf(&b, "%s_sum%s %s\n", f.name, labelString(f.labels, s.values, "", ""), formatFloat(sum/1000))
				fmt.Fprintf(&b, "%s_count%s %d\n", f.name, labelString(f.labels, s.values, "", ""), cum)
			}
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func labelString(names, values []string, extraName, extraValue string) string {
	if len(names) == 0 && extraName == "" {
		return ""
	}
	parts := make([]string, 0, len(names)+1)
	for i, n := range names {
		parts = append(parts, n+`="`+escapeLabel(values[i])+`"`)
	}
	if extraName != "" {
		parts = append(parts, extraName+`="`+extraValue+`"`)
	}
	return "{" + strings.Join(parts, ",") + "}"
}

var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func escapeLabel(s string) string { return labelEscaper.Replace(s) }

var helpEscaper = strings.NewReplacer(`\`, `\\`, "\n", `\n`)

func escapeHelp(s string) string { return helpEscaper.Replace(s) }

func formatFloat(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "+Inf"
	case math.IsNaN(f):
		return "NaN"
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}
