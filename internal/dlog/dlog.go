// Package dlog is the JSONL delivery log: one line per notification at
// accept time, a second terminal line for queued outcomes, plus auth-failure,
// rate-cap, admin-change and log-read lines. Always encoder-built (never
// hand-concatenated); content is already control-char-stripped at ingest.
package dlog

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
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
	return &Logger{f: f}, nil
}

func (l *Logger) Append(r Record) {
	if l == nil {
		return
	}
	if r.Time.IsZero() {
		r.Time = time.Now().UTC()
	}
	line, err := json.Marshal(r)
	if err != nil {
		slog.Error("delivery log encode failed", "err", err)
		return
	}
	line = append(line, '\n')
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.midLine() {
		line = append([]byte{'\n'}, line...)
	}
	if _, err := l.f.Write(line); err != nil {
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
