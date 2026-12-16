package logstore

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func open(t *testing.T, dir string, lim Limits) *Log {
	t.Helper()
	s, err := Open(dir, lim)
	if err != nil {
		t.Fatal(err)
	}
	l, err := s.Log("app")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return l
}

func appendN(t *testing.T, l *Log, n int, start time.Time) {
	t.Helper()
	for i := 0; i < n; i++ {
		if _, err := l.Append(start.Add(time.Duration(i)*time.Second), Stdout, "r1", fmt.Sprintf("line %d", i)); err != nil {
			t.Fatal(err)
		}
	}
}

func lines(es []Entry) []string {
	var out []string
	for _, e := range es {
		out = append(out, e.Line)
	}
	return out
}

func TestAppendReadAcrossSegmentsAndReopen(t *testing.T) {
	dir := t.TempDir()
	lim := Limits{SegmentBytes: 2000, MaxBytes: 1 << 30, MaxLine: 1000}
	l := open(t, dir, lim)
	appendN(t, l, 500, time.Unix(1_700_000_000, 0))
	if len(l.segments) < 5 {
		t.Fatalf("only %d segments; rolling did not happen", len(l.segments))
	}
	es, next, err := l.Read(Query{After: 123, Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(lines(es), ",") != "line 123,line 124,line 125" || next != 126 {
		t.Fatalf("read from 123: %v next %d", lines(es), next)
	}
	l.Close()

	// Reopen: same records, appends continue the sequence.
	s2, _ := Open(dir, lim)
	defer s2.Close()
	l2, _ := s2.Log("app")
	if l2.Next() != 500 {
		t.Fatalf("next after reopen = %d", l2.Next())
	}
	seq, _ := l2.Append(time.Now(), Stderr, "r2", "after reopen")
	es, _, _ = l2.Read(Query{After: 498})
	if seq != 500 || strings.Join(lines(es), ",") != "line 498,line 499,after reopen" || es[2].Stream != "stderr" {
		t.Fatalf("after reopen: seq %d %+v", seq, es)
	}
}

func TestCrashRecoveryCutsTornTail(t *testing.T) {
	dir := t.TempDir()
	l := open(t, dir, DefaultLimits)
	appendN(t, l, 10, time.Now())
	l.Close()
	seg := filepath.Join(dir, "app", fmt.Sprintf("%020d.log", 0))
	good, _ := os.Stat(seg)

	// A crash mid-write leaves half a record; garbage after a torn header.
	f, _ := os.OpenFile(seg, os.O_WRONLY|os.O_APPEND, 0o644)
	whole := encode(rawRecord{time: time.Now().UnixNano(), line: "never finished"})
	f.Write(whole[:len(whole)-5])
	f.Close()

	l2 := open(t, dir, DefaultLimits)
	if l2.Next() != 10 {
		t.Fatalf("records after recovery: %d, want 10", l2.Next())
	}
	if st, _ := os.Stat(seg); st.Size() != good.Size() {
		t.Fatalf("file not cut back: %d vs %d", st.Size(), good.Size())
	}
	l2.Append(time.Now(), Stdout, "", "next")
	es, _, err := l2.Read(Query{After: 9})
	if err != nil || strings.Join(lines(es), ",") != "line 9,next" {
		t.Fatalf("after recovery: %v %v", lines(es), err)
	}
}

func TestBitFlipDetected(t *testing.T) {
	dir := t.TempDir()
	lim := Limits{SegmentBytes: 500, MaxBytes: 1 << 30, MaxLine: 1000}
	l := open(t, dir, lim)
	appendN(t, l, 100, time.Now())
	l.Close()
	// Flip a byte inside an older (sealed) segment: that is real corruption,
	// not a torn write, and must be reported rather than silently cut.
	seg := filepath.Join(dir, "app", fmt.Sprintf("%020d.log", 0))
	b, _ := os.ReadFile(seg)
	b[len(b)/2] ^= 0xff
	os.WriteFile(seg, b, 0o644)
	s, _ := Open(dir, lim)
	defer s.Close()
	if _, err := s.Log("app"); err == nil {
		t.Fatal("corruption in a sealed segment went unnoticed")
	}
}

func TestRetention(t *testing.T) {
	lim := Limits{SegmentBytes: 1000, MaxBytes: 5000, MaxLine: 1000}
	l := open(t, t.TempDir(), lim)
	appendN(t, l, 2000, time.Now())
	if b := l.Bytes(); b > lim.MaxBytes+lim.SegmentBytes+100 {
		t.Fatalf("log is %d bytes, limit %d", b, lim.MaxBytes)
	}
	if l.First() == 0 {
		t.Fatal("nothing was deleted")
	}
	es, _, _ := l.Read(Query{After: 0, Limit: 1})
	if es[0].Seq != l.First() {
		t.Fatalf("oldest readable %d, first kept %d", es[0].Seq, l.First())
	}
	es, _, _ = l.Read(Query{Newest: true, Limit: 2})
	if strings.Join(lines(es), ",") != "line 1998,line 1999" {
		t.Fatalf("newest: %v", lines(es))
	}
}

func TestSinceUsesTime(t *testing.T) {
	l := open(t, t.TempDir(), Limits{SegmentBytes: 3000, MaxBytes: 1 << 30, MaxLine: 1000})
	start := time.Unix(1_700_000_000, 0)
	appendN(t, l, 1000, start) // one line per second
	es, _, _ := l.Read(Query{Since: start.Add(990 * time.Second)})
	if len(es) != 10 || es[0].Line != "line 990" {
		t.Fatalf("since: %d lines, first %q", len(es), es[0].Line)
	}
	// A clock that jumps back does not reorder the log.
	l.Append(start, Stdout, "", "clock went back")
	es, _, _ = l.Read(Query{Newest: true, Limit: 2})
	if !es[1].Time.Equal(es[0].Time) && es[1].Time.Before(es[0].Time) {
		t.Fatal("time went backwards in the log")
	}
}

func TestMatchAndLimit(t *testing.T) {
	l := open(t, t.TempDir(), DefaultLimits)
	for i := 0; i < 100; i++ {
		l.Append(time.Now(), Stdout, "", fmt.Sprintf("GET /item/%d status=%d", i, 200+(i%2)*300))
	}
	errs, _, _ := l.Read(Query{Match: func(e Entry) bool { return strings.Contains(e.Line, "status=500") }, Limit: 5})
	if len(errs) != 5 || !strings.Contains(errs[0].Line, "/item/1 ") {
		t.Fatalf("match: %v", lines(errs))
	}
}

func TestWaitWakesFollowers(t *testing.T) {
	l := open(t, t.TempDir(), DefaultLimits)
	done := make(chan error, 1)
	go func() { done <- l.Wait(context.Background(), 0) }()
	time.Sleep(50 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("Wait returned before any record")
	default:
	}
	l.Append(time.Now(), Stdout, "", "hello")
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("follower not woken")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := l.Wait(ctx, 5); err == nil {
		t.Fatal("Wait ignored its context")
	}
}

func TestConcurrentWritersAndReaders(t *testing.T) {
	l := open(t, t.TempDir(), Limits{SegmentBytes: 4000, MaxBytes: 1 << 30, MaxLine: 1000})
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				l.Append(time.Now(), Stdout, "", fmt.Sprintf("w%d-%d", w, i))
			}
		}(w)
	}
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				if _, _, err := l.Read(Query{Newest: true, Limit: 20}); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	es, _, _ := l.Read(Query{Limit: 5000})
	if len(es) != 2000 {
		t.Fatalf("records: %d, want 2000", len(es))
	}
	for i, e := range es {
		if e.Seq != uint64(i) {
			t.Fatalf("gap at %d: seq %d", i, e.Seq)
		}
	}
}

func TestLineWriter(t *testing.T) {
	l := open(t, t.TempDir(), Limits{SegmentBytes: 1 << 20, MaxBytes: 1 << 30, MaxLine: 20})
	w := NewLineWriter(l, l.limits.MaxLine, Stderr, "r9", map[string]string{"API_KEY": "sk-live-12345", "SHORT": "abc", "DB_PASSWORD": "hunter2hunter2"})
	fmt.Fprint(w, "connecting with sk-live-12345\nab")
	fmt.Fprint(w, "c then hunter2hunter2\r\n")
	fmt.Fprint(w, strings.Repeat("x", 45)) // no newline, longer than MaxLine
	w.Close()
	es, _, _ := l.Read(Query{})
	got := lines(es)
	want := []string{
		"connecting with [red …[cut]", // redacted, then cut at MaxLine by Append
		"abc then [redacted D …[cut]",
		strings.Repeat("x", 20), strings.Repeat("x", 20), strings.Repeat("x", 5),
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	for _, e := range es {
		if strings.Contains(e.Line, "sk-live") || strings.Contains(e.Line, "hunter2") {
			t.Fatalf("secret stored: %q", e.Line)
		}
		if e.Stream != "stderr" || e.Release != "r9" {
			t.Fatalf("entry %+v", e)
		}
	}
}

func TestSecretSplitAcrossPiecesIsRedacted(t *testing.T) {
	l := open(t, t.TempDir(), Limits{SegmentBytes: 1 << 20, MaxBytes: 1 << 30, MaxLine: 10})
	w := NewLineWriter(l, l.limits.MaxLine, Stdout, "", map[string]string{"TOKEN": "SECRET-VALUE-42"})
	// No newline, written byte by byte, with the secret straddling the 10-byte piece boundary.
	for _, b := range []byte("0123456SECRET-VALUE-42 and more text without a newline") {
		w.Write([]byte{b})
	}
	w.Close()
	es, _, _ := l.Read(Query{})
	all := strings.Join(lines(es), "")
	if strings.Contains(all, "SECRET") || strings.Contains(all, "VALUE-42") {
		t.Fatalf("secret leaked across pieces: %q", lines(es))
	}
}

func TestBadNames(t *testing.T) {
	s, _ := Open(t.TempDir(), DefaultLimits)
	for _, n := range []string{"", "../x", "a/b", "."} {
		if _, err := s.Log(n); err == nil {
			t.Errorf("log name %q accepted", n)
		}
	}
}

// BenchmarkAppend measures buffered appends of 100-byte lines.
func BenchmarkAppend(b *testing.B) {
	s, _ := Open(b.TempDir(), DefaultLimits)
	defer s.Close()
	l, _ := s.Log("bench")
	line := strings.Repeat("a", 100)
	now := time.Now()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		l.Append(now, Stdout, "r", line)
	}
}

// BenchmarkReadSince measures finding the last minute of a 200,000-line log.
func BenchmarkReadSince(b *testing.B) {
	s, _ := Open(b.TempDir(), Limits{SegmentBytes: 8 << 20, MaxBytes: 1 << 30, MaxLine: 1000})
	defer s.Close()
	l, _ := s.Log("bench")
	start := time.Unix(1_700_000_000, 0)
	for i := 0; i < 200_000; i++ {
		l.Append(start.Add(time.Duration(i)*time.Second), Stdout, "r", "GET /some/path 200 12ms")
	}
	since := start.Add(199_940 * time.Second)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		es, _, _ := l.Read(Query{Since: since})
		if len(es) != 60 {
			b.Fatal(len(es))
		}
	}
}
