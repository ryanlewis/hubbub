// Package dlog is the JSONL delivery log: one line per notification as it is
// answered, a second terminal line for queued outcomes, plus auth-failure,
// rate-cap, admin-change and log-read lines. Always encoder-built (never
// hand-concatenated); content is already control-char-stripped at ingest.
package dlog

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"slices"
	"sync"
	"time"
)

type Record struct {
	Time      time.Time         `json:"ts"`
	Kind      string            `json:"kind"` // request | terminal | auth_fail | admin | read
	RequestID string            `json:"requestId,omitempty"`
	CallerID  string            `json:"callerId,omitempty"`
	Result    string            `json:"result,omitempty"`
	Channels  map[string]string `json:"channels,omitempty"`
	Title     string            `json:"title,omitempty"`
	MsgBytes  int               `json:"msgBytes,omitempty"`
	HTMLBytes int               `json:"htmlBytes,omitempty"`
	Priority  string            `json:"priority,omitempty"`
	Channel   string            `json:"channel,omitempty"` // terminal lines
	Outcome   string            `json:"outcome,omitempty"` // terminal lines
	// admin and read lines: who changed what, and who read it back. The actor
	// is an operator's own address from the admin identity provider, not a
	// caller id — a permission change is worth being able to attribute months
	// later, and the delivery log is already the file that survives restarts
	// and gets rotated. A read carries whichever of the two credentials was
	// used: CallerID for a key, Actor for an operator. An auth_fail
	// line has the same two, if the request had a known caller or an
	// allowlisted operator.
	Actor     string `json:"actor,omitempty"`
	Action    string `json:"action,omitempty"`
	Peer      string `json:"peer,omitempty"` // auth_fail lines
	ClaimedIP string `json:"claimedIp,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

type Logger struct {
	mu sync.Mutex
	f  file
	// last is the time of the newest line in the file, and read whether anyone has
	// looked at the file since. See stamp.
	last time.Time
	read bool
	// warned is whether the operator has been told that the clock is behind last.
	warned bool
}

// file is the *os.File behind a Logger, as far as it is used. Tests put a disk that
// fails in its place.
type file interface {
	io.Writer
	io.ReaderAt
	io.Closer
	Stat() (os.FileInfo, error)
	Sync() error
}

// Open opens (or creates) the delivery log for appending.
//
// O_RDWR rather than O_WRONLY because Recent reads back through this same
// descriptor. Reading by path instead would diverge from what is being written
// the moment the file is rotated by rename: this process keeps appending to the
// renamed inode, so a path read would answer from a fresh empty file while the
// hub's actual log carried on elsewhere.
func Open(path string) (*Logger, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	l := &Logger{f: f}
	l.last = l.lastTime()
	l.warnIfBehind(time.Now().UTC())
	return l, nil
}

// lastTime is the time of the newest line in the file, so that a clock set back while
// hubbub was not running is treated as one set back while it was. A file that cannot
// be read is no reason not to start: it may still take new lines.
func (l *Logger) lastTime() time.Time {
	buf, _, _, _ := l.tail(initialTailBytes)
	for _, line := range slices.Backward(bytes.Split(buf, []byte{'\n'})) {
		var r Record
		if json.Unmarshal(line, &r) == nil && !r.Time.IsZero() {
			return r.Time.UTC()
		}
	}
	return time.Time{}
}

func (l *Logger) Append(r Record) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if r.Time.IsZero() {
		r.Time = l.stamp(time.Now)
	}
	line, err := json.Marshal(r)
	if err != nil {
		slog.Error("delivery log encode failed", "err", err)
		return
	}
	line = append(line, '\n')
	if l.midLine() {
		line = append([]byte{'\n'}, line...)
	}
	n, err := l.f.Write(line)
	// Only the newline may be missing from a line that can be read.
	if n >= len(line)-1 {
		l.wrote(r.Time)
	}
	if err != nil {
		slog.Error("delivery log write failed", "err", err)
		return
	}
	// A terminal line is the only surviving record of a settled 202: the spool
	// file it describes was deliberately unlinked before this write, because the
	// reverse order risks re-delivering a message that already went out. So this
	// one kind gets flushed to disk. A request line can ride the page cache — the
	// message it describes is still spooled, and will be settled again later.
	if r.Kind == "terminal" {
		if err := l.f.Sync(); err != nil {
			slog.Error("delivery log sync failed", "err", err)
		}
	}
}

// maxHold is how far the clock may be behind the last line before the log follows it.
// It covers an ordinary correction. A clock that was years ahead must not leave every
// line after it with a wrong time.
const maxHold = time.Minute

// stamp is the time for the line about to be written. Someone polling the log asks
// for what is newer than the newest time they were given, so a line that goes in
// after they looked must not carry a time they already have, or an earlier one: they
// would never be told of it. Hence under the lock, not before waiting for it, and
// hence a clock that is set back is not followed until it has caught up, within
// maxHold.
//
// Nor may a line share its millisecond, which is all a reader sees of a time, with
// one that has been read already; it gets the next one. That millisecond is waited
// for. Taking it in advance would let a reader that never pauses carry the log ahead
// of the clock, in the end by more than maxHold.
//
// Caller holds l.mu.
func (l *Logger) stamp(clock func() time.Time) time.Time {
	// UTC also drops the monotonic reading. Comparing by that would not notice that
	// the clock was set back.
	now, floor := clock().UTC(), l.last
	if l.read {
		floor = floor.Truncate(timeResolution).Add(timeResolution)
		if wait := floor.Sub(now); wait > 0 && l.last.Sub(now) <= maxHold {
			// Everyone else waits meanwhile, so never for the clock to catch up.
			time.Sleep(min(wait, timeResolution))
			now = clock().UTC()
		}
	}
	if l.last.Sub(now) <= maxHold && now.Before(floor) {
		return floor
	}
	return now
}

// wrote notes the time of a line that is in the file. One that did not get there must
// leave no trace: parseRecent sees a clock set back only between two lines of the file,
// and a last time that no line has would make one step look like two smaller ones.
// Caller holds l.mu.
func (l *Logger) wrote(t time.Time) {
	l.warnIfBehind(t)
	l.last, l.read, l.warned = t, false, false
}

// warnIfBehind tells the operator, once, that the clock was set back too far to hold
// the last time.
func (l *Logger) warnIfBehind(now time.Time) {
	if l.warned || l.last.Sub(now) <= maxHold {
		return
	}
	l.warned = true
	slog.Warn("clock set back, delivery log follows it: pollers of /v1/recent get items again until the clock has passed the last time; to end that, rotate the log and have them start again without since",
		"last", l.last, "now", now)
}

// midLine reports whether the file ends part-way through a line, as after a write
// that a full disk or a crash cut short. A record added to that would be as
// unreadable as the piece before it. The piece stays: readers skip it.
//
// It looks at the file each time rather than remember how the last write went. An
// earlier process may have left the piece, and a rotation by copytruncate may have
// taken it away. Caller holds l.mu.
func (l *Logger) midLine() bool {
	st, err := l.f.Stat()
	if err != nil {
		return true // a blank line costs nothing
	}
	if st.Size() == 0 {
		return false
	}
	var last [1]byte
	if _, err := l.f.ReadAt(last[:], st.Size()-1); err != nil {
		return !errors.Is(err, io.EOF) // truncated since
	}
	return last[0] != '\n'
}

func (l *Logger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.f.Close()
}
