// Package logstore keeps each app's output: an append-only log, split into
// segment files, built from scratch on the same ideas as Kafka's log and a
// database's write-ahead log.
//
// On disk, a log is a folder of segments named by the sequence number of
// their first record (00000000000000000042.log). Each record is
//
//	[4-byte length][4-byte CRC-32C of the payload][payload]
//	payload = [8-byte time, Unix ns][1-byte stream][2-byte release length][release][line]
//
// The checksum lets Open find a record torn by a crash and cut the log back
// to the last whole record. A sparse in-memory index (every 4 KB) maps
// sequence numbers and times to file offsets, so "from record N" and "since
// 10 minutes ago" are binary searches, not scans. Old segments are deleted
// once a log passes its size limit.
package logstore

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Streams a line can come from.
const (
	Stdout byte = 0
	Stderr byte = 1
	System byte = 2 // messages from Haven itself
)

// Limits for one log.
type Limits struct {
	SegmentBytes int64 // start a new segment past this size
	MaxBytes     int64 // delete the oldest segments past this total
	MaxLine      int   // longer lines are cut
}

// DefaultLimits: 8 MB segments, 64 MB per app, 16 KB lines.
var DefaultLimits = Limits{SegmentBytes: 8 << 20, MaxBytes: 64 << 20, MaxLine: 16 << 10}

// Entry is one stored line.
type Entry struct {
	Seq     uint64    `json:"seq"`
	Time    time.Time `json:"time"`
	Stream  string    `json:"stream"` // stdout, stderr, system
	Release string    `json:"release,omitempty"`
	Line    string    `json:"line"`
}

var streamNames = map[byte]string{Stdout: "stdout", Stderr: "stderr", System: "system"}

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

const (
	headerSize = 8
	indexEvery = 4 << 10 // bytes between index points
	maxRecord  = 1 << 20
)

// ErrCorrupt is returned when a record in the middle of a log fails its checksum.
var ErrCorrupt = errors.New("logstore: corrupt record")

// Store holds the logs of many apps under one folder.
type Store struct {
	dir    string
	limits Limits

	mu   sync.Mutex
	logs map[string]*Log
}

// Open returns a store rooted at dir.
func Open(dir string, limits Limits) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &Store{dir: dir, limits: limits, logs: map[string]*Log{}}, nil
}

// Log returns the log called name, opening (and if needed repairing) it.
func (s *Store) Log(name string) (*Log, error) {
	if name == "" || strings.ContainsAny(name, `/\.`) {
		return nil, fmt.Errorf("logstore: bad log name %q", name)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if l, ok := s.logs[name]; ok {
		return l, nil
	}
	l, err := openLog(filepath.Join(s.dir, name), s.limits)
	if err != nil {
		return nil, err
	}
	s.logs[name] = l
	return l, nil
}

// Remove closes and deletes a log.
func (s *Store) Remove(name string) error {
	s.mu.Lock()
	l := s.logs[name]
	delete(s.logs, name)
	s.mu.Unlock()
	if l != nil {
		l.Close()
	}
	return os.RemoveAll(filepath.Join(s.dir, name))
}

// Close flushes and closes every open log.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for name, l := range s.logs {
		errs = append(errs, l.Close())
		delete(s.logs, name)
	}
	return errors.Join(errs...)
}

// ---- one log

type indexPoint struct {
	seq    uint64
	time   int64
	offset int64
}

type segment struct {
	base  uint64 // seq of the first record
	path  string
	size  int64
	index []indexPoint // sparse: the first record, then one every indexEvery bytes
	last  int64        // time of the newest record

	countCache uint64 // records in the segment
}

// Log is one app's log. Safe for concurrent use.
type Log struct {
	dir    string
	limits Limits

	mu       sync.RWMutex
	segments []*segment // oldest first
	active   *os.File   // the newest segment, open for appending
	w        *bufio.Writer
	next     uint64 // seq of the next record
	lastTime int64  // times only move forward, so time search can binary-search
	closed   bool
	changed  chan struct{} // closed and replaced on every append
}

func openLog(dir string, limits Limits) (*Log, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	l := &Log{dir: dir, limits: limits, changed: make(chan struct{})}
	names, err := filepath.Glob(filepath.Join(dir, "*.log"))
	if err != nil {
		return nil, err
	}
	sort.Strings(names) // zero-padded, so name order is seq order
	for i, name := range names {
		base, err := strconv.ParseUint(strings.TrimSuffix(filepath.Base(name), ".log"), 10, 64)
		if err != nil {
			continue
		}
		seg := &segment{base: base, path: name}
		last := i == len(names)-1
		if err := seg.load(last); err != nil {
			return nil, err
		}
		l.segments = append(l.segments, seg)
	}
	if len(l.segments) == 0 {
		if err := l.roll(0); err != nil {
			return nil, err
		}
	} else {
		seg := l.segments[len(l.segments)-1]
		l.next = seg.base + seg.count()
		l.lastTime = seg.last
		f, err := os.OpenFile(seg.path, os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return nil, err
		}
		l.active, l.w = f, bufio.NewWriterSize(f, 64<<10)
	}
	return l, nil
}

// load scans a segment to build its index. In the newest segment (repair),
// a torn or corrupt tail is cut off; in older ones it is an error.
func (seg *segment) load(repair bool) error {
	f, err := os.OpenFile(seg.path, os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64<<10)
	var off int64
	var n uint64
	var lastIndexed int64 = -indexEvery
	for {
		rec, size, err := readRecord(r)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if !repair {
				return fmt.Errorf("%w in %s at byte %d", ErrCorrupt, seg.path, off)
			}
			// A crash mid-write: keep everything before the torn record.
			if err := f.Truncate(off); err != nil {
				return err
			}
			break
		}
		if off-lastIndexed >= indexEvery {
			seg.index = append(seg.index, indexPoint{seq: seg.base + n, time: rec.time, offset: off})
			lastIndexed = off
		}
		seg.last = rec.time
		off += size
		n++
	}
	seg.size = off
	seg.countCache = n
	return nil
}

// count is the number of records in the segment.
func (seg *segment) count() uint64 { return seg.countCache }

type rawRecord struct {
	time    int64
	stream  byte
	release string
	line    string
}

// readRecord reads one record and its total size on disk.
func readRecord(r *bufio.Reader) (rawRecord, int64, error) {
	var hdr [headerSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return rawRecord{}, 0, ErrCorrupt // a torn header
		}
		return rawRecord{}, 0, err // clean EOF
	}
	n := binary.BigEndian.Uint32(hdr[:4])
	if n < 11 || n > maxRecord {
		return rawRecord{}, 0, ErrCorrupt
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return rawRecord{}, 0, ErrCorrupt
	}
	if crc32.Checksum(payload, castagnoli) != binary.BigEndian.Uint32(hdr[4:]) {
		return rawRecord{}, 0, ErrCorrupt
	}
	rl := int(binary.BigEndian.Uint16(payload[9:11]))
	if 11+rl > len(payload) {
		return rawRecord{}, 0, ErrCorrupt
	}
	return rawRecord{
		time:    int64(binary.BigEndian.Uint64(payload[:8])),
		stream:  payload[8],
		release: string(payload[11 : 11+rl]),
		line:    string(payload[11+rl:]),
	}, int64(headerSize + n), nil
}

func encode(rec rawRecord) []byte {
	payload := make([]byte, 11+len(rec.release)+len(rec.line))
	binary.BigEndian.PutUint64(payload[:8], uint64(rec.time))
	payload[8] = rec.stream
	binary.BigEndian.PutUint16(payload[9:11], uint16(len(rec.release)))
	copy(payload[11:], rec.release)
	copy(payload[11+len(rec.release):], rec.line)
	out := make([]byte, headerSize+len(payload))
	binary.BigEndian.PutUint32(out[:4], uint32(len(payload)))
	binary.BigEndian.PutUint32(out[4:8], crc32.Checksum(payload, castagnoli))
	copy(out[headerSize:], payload)
	return out
}

// roll starts a new segment whose first record will be seq base.
func (l *Log) roll(base uint64) error {
	if l.w != nil {
		if err := l.w.Flush(); err != nil {
			return err
		}
		if err := l.active.Sync(); err != nil { // a finished segment is durable
			return err
		}
		l.active.Close()
	}
	path := filepath.Join(l.dir, fmt.Sprintf("%020d.log", base))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	l.active, l.w = f, bufio.NewWriterSize(f, 64<<10)
	l.segments = append(l.segments, &segment{base: base, path: path})
	return nil
}

// Append adds a line and returns its sequence number. Lines longer than the
// limit are cut. Writes are buffered: Append is visible to readers at once
// (they read through Flush), and reaches the disk at Flush, Sync or roll.
func (l *Log) Append(t time.Time, stream byte, release, line string) (uint64, error) {
	if len(line) > l.limits.MaxLine {
		line = line[:l.limits.MaxLine] + " …[cut]"
	}
	if len(release) > 255 {
		release = release[:255]
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return 0, errors.New("logstore: log closed")
	}
	ts := max(t.UnixNano(), l.lastTime)
	seg := l.segments[len(l.segments)-1]
	if seg.size >= l.limits.SegmentBytes {
		if err := l.roll(l.next); err != nil {
			return 0, err
		}
		seg = l.segments[len(l.segments)-1]
		if err := l.retain(); err != nil {
			return 0, err
		}
	}
	buf := encode(rawRecord{time: ts, stream: stream, release: release, line: line})
	if _, err := l.w.Write(buf); err != nil {
		return 0, err
	}
	last := int64(-indexEvery)
	if len(seg.index) > 0 {
		last = seg.index[len(seg.index)-1].offset
	}
	if seg.size-last >= indexEvery {
		seg.index = append(seg.index, indexPoint{seq: l.next, time: ts, offset: seg.size})
	}
	seg.size += int64(len(buf))
	seg.countCache++
	seg.last = ts
	l.lastTime = ts
	seq := l.next
	l.next++
	close(l.changed)
	l.changed = make(chan struct{})
	return seq, nil
}

// retain deletes the oldest segments while the log is over MaxBytes, never
// the active one.
func (l *Log) retain() error {
	var total int64
	for _, s := range l.segments {
		total += s.size
	}
	for len(l.segments) > 1 && total > l.limits.MaxBytes {
		old := l.segments[0]
		if err := os.Remove(old.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		total -= old.size
		l.segments = l.segments[1:]
	}
	return nil
}

// Flush writes buffered records to the operating system.
func (l *Log) Flush() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	return l.w.Flush()
}

// Sync flushes and asks the disk to make the log durable (fsync).
func (l *Log) Sync() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	if err := l.w.Flush(); err != nil {
		return err
	}
	return l.active.Sync()
}

// Close syncs and closes the log.
func (l *Log) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	err := l.w.Flush()
	if serr := l.active.Sync(); err == nil {
		err = serr
	}
	if cerr := l.active.Close(); err == nil {
		err = cerr
	}
	close(l.changed)
	return err
}

// Next is the sequence number the next record will get.
func (l *Log) Next() uint64 {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.next
}

// First is the oldest sequence number still kept.
func (l *Log) First() uint64 {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.segments[0].base
}

// Query selects records.
type Query struct {
	After  uint64 // only records with seq >= After (0: from the oldest kept)
	Since  time.Time
	Match  func(Entry) bool // optional filter
	Limit  int              // most records to return (default 1000)
	Newest bool             // the last Limit matches instead of the first
}

// Read returns matching records in sequence order and the seq to continue from.
func (l *Log) Read(q Query) ([]Entry, uint64, error) {
	if q.Limit <= 0 {
		q.Limit = 1000
	}
	l.mu.Lock() // flush so buffered records are readable; then read under the lock
	if !l.closed {
		if err := l.w.Flush(); err != nil {
			l.mu.Unlock()
			return nil, 0, err
		}
	}
	// Copy the segments' metadata, so appends during the read do not race with it.
	segs := make([]*segment, len(l.segments))
	for i, sg := range l.segments {
		c := *sg
		segs[i] = &c
	}
	next := l.next
	l.mu.Unlock()

	from := max(q.After, segs[0].base)
	var out []Entry
	for i, seg := range segs {
		end := next
		if i+1 < len(segs) {
			end = segs[i+1].base
		}
		if end <= from || (!q.Since.IsZero() && seg.last < q.Since.UnixNano()) {
			continue // the whole segment is before what we want
		}
		var err error
		out, err = seg.scan(from, end, q, out)
		if err != nil {
			return nil, 0, err
		}
		if !q.Newest && len(out) >= q.Limit {
			out = out[:q.Limit]
			return out, out[len(out)-1].Seq + 1, nil
		}
	}
	if q.Newest && len(out) > q.Limit {
		out = out[len(out)-q.Limit:]
	}
	return out, next, nil
}

// scan reads records with from <= seq < end, starting at the best index point.
func (seg *segment) scan(from, end uint64, q Query, out []Entry) ([]Entry, error) {
	f, err := os.Open(seg.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, nil // removed by retention meanwhile
		}
		return nil, err
	}
	defer f.Close()
	// Binary search the sparse index for the last point at or before the
	// first wanted record (seq >= from and time >= Since). A point is safe to
	// start from if it is at or before from, or older than Since (times only
	// grow). Safe points form a prefix; find the first unsafe one.
	i := sort.Search(len(seg.index), func(i int) bool {
		p := seg.index[i]
		return p.seq > from && (q.Since.IsZero() || p.time >= q.Since.UnixNano())
	})
	start, seq := int64(0), seg.base
	if i > 0 {
		start, seq = seg.index[i-1].offset, seg.index[i-1].seq
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return nil, err
	}
	r := bufio.NewReaderSize(io.LimitReader(f, seg.size-start), 64<<10)
	for ; seq < end; seq++ {
		rec, _, err := readRecord(r)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w in %s", ErrCorrupt, seg.path)
		}
		if seq < from || (!q.Since.IsZero() && rec.time < q.Since.UnixNano()) {
			continue
		}
		e := Entry{Seq: seq, Time: time.Unix(0, rec.time).UTC(), Stream: streamNames[rec.stream], Release: rec.release, Line: rec.line}
		if q.Match != nil && !q.Match(e) {
			continue
		}
		out = append(out, e)
		if q.Newest && len(out) > 2*q.Limit { // keep memory bounded while looking for the newest
			out = append(out[:0], out[len(out)-q.Limit:]...)
		}
	}
	return out, nil
}

// Wait blocks until a record with seq >= after exists, ctx ends, or the log
// closes. It is how followers ("haven logs -f") tail without polling.
func (l *Log) Wait(ctx context.Context, after uint64) error {
	for {
		l.mu.RLock()
		next, ch, closed := l.next, l.changed, l.closed
		l.mu.RUnlock()
		if next > after {
			return nil
		}
		if closed {
			return errors.New("logstore: log closed")
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Bytes is the log's size on disk.
func (l *Log) Bytes() int64 {
	l.mu.RLock()
	defer l.mu.RUnlock()
	var n int64
	for _, s := range l.segments {
		n += s.size
	}
	return n
}
