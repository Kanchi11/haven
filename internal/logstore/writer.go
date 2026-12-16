package logstore

import (
	"bytes"
	"sort"
	"strings"
	"sync"
	"time"
)

// Appender receives lines: a Log on the control plane, or a node agent's
// shipper that forwards them.
type Appender interface {
	Append(t time.Time, stream byte, release, line string) (uint64, error)
}

// LineWriter turns a byte stream (an app's stdout or stderr) into log lines.
// It is an io.Writer, so it can be handed to a process directly. Secret
// values are replaced before anything is stored.
type LineWriter struct {
	log     Appender
	maxLine int
	stream  byte
	release string
	redact  *strings.Replacer
	longest int // longest secret value

	mu      sync.Mutex
	partial []byte
}

// NewLineWriter writes to log. Each value in secrets (name -> value) that is
// 6 characters or longer is replaced by "[redacted NAME]" wherever it appears.
func NewLineWriter(log Appender, maxLine int, stream byte, release string, secrets map[string]string) *LineWriter {
	w := &LineWriter{log: log, maxLine: maxLine, stream: stream, release: release}
	var names []string
	for name, v := range secrets {
		if len(v) >= 6 { // short values would redact ordinary words
			names = append(names, name)
		}
	}
	// Longest values first, so a secret containing another is replaced whole.
	sort.Slice(names, func(i, j int) bool { return len(secrets[names[i]]) > len(secrets[names[j]]) })
	var pairs []string
	for _, n := range names {
		pairs = append(pairs, secrets[n], "[redacted "+n+"]")
		w.longest = max(w.longest, len(secrets[n]))
	}
	if len(pairs) > 0 {
		w.redact = strings.NewReplacer(pairs...)
	}
	return w
}

// Write stores every complete line in p and keeps the rest for later.
func (w *LineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.partial = append(w.partial, p...)
	for {
		i := bytes.IndexByte(w.partial, '\n')
		if i < 0 {
			break
		}
		w.emit(w.partial[:i])
		w.partial = w.partial[i+1:]
	}
	// A line without a newline for too long is stored in pieces. Redact
	// first, and keep back enough bytes that a secret starting inside a piece
	// is wholly in the buffer, so it is never split across two pieces.
	keep := max(w.longest-1, 0)
	if len(w.partial) >= w.maxLine+keep && w.redact != nil {
		w.partial = []byte(w.redact.Replace(string(w.partial)))
	}
	for len(w.partial) >= w.maxLine+keep {
		w.log.Append(time.Now(), w.stream, w.release, string(w.partial[:w.maxLine]))
		w.partial = w.partial[w.maxLine:]
	}
	return len(p), nil
}

// Close stores any unfinished last line.
func (w *LineWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.partial) > 0 {
		rest := string(w.partial)
		if w.redact != nil {
			rest = w.redact.Replace(rest)
		}
		for len(rest) > w.maxLine {
			w.log.Append(time.Now(), w.stream, w.release, rest[:w.maxLine])
			rest = rest[w.maxLine:]
		}
		w.log.Append(time.Now(), w.stream, w.release, rest)
		w.partial = nil
	}
	return nil
}

func (w *LineWriter) emit(b []byte) {
	line := strings.TrimSuffix(string(b), "\r")
	if w.redact != nil {
		line = w.redact.Replace(line)
	}
	w.log.Append(time.Now(), w.stream, w.release, line)
}
