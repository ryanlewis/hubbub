package outbox

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ryanlewis/hubbub/internal/notify"
)

// Item is one spooled message. One file per pending message; the filename
// orders the queue and the atomic rename is the transaction.
type Item struct {
	Notification notify.Notification `json:"notification"`
	Channel      string              `json:"channel"`
	Attempts     int                 `json:"attempts"`
	NotBefore    time.Time           `json:"notBefore"`
	// AttemptedAt is what the clock said when NotBefore was set. Without it a
	// not-before can't be told from one that a since corrected clock wrote.
	AttemptedAt time.Time `json:"attemptedAt,omitzero"`
	// ParkedUntil is set if the last attempt was refused for a rate limit: how
	// long that parks the whole channel, as of AttemptedAt. NotBefore can be
	// earlier, because it ends with the message's own TTL.
	ParkedUntil time.Time `json:"parkedUntil,omitzero"`
	// Refusals is how many attempts met a rate limit. More than one costs the
	// message its place in the queue; see next. Attempts counts every failure.
	Refusals int `json:"refusals,omitempty"`
	// ReasonLogged is set once the service log says why the message is retried. Rate
	// limits do not count, they have lines of their own.
	ReasonLogged bool      `json:"reasonLogged,omitempty"`
	EnqueuedAt   time.Time `json:"enqueuedAt"`
	Test         bool      `json:"test,omitempty"`

	expired bool // what next found, for process; never stored
}

// Filenames sort lexicographically into delivery order:
//
//	<class>-<enqueue-nanos, zero-padded>-<requestID>.json
//
// class "0" = test sends (jump the queue), "1" = normal traffic.
func fileName(it *Item) string {
	class := "1"
	if it.Test {
		class = "0"
	}
	return fmt.Sprintf("%s-%020d-%s.json", class, it.EnqueuedAt.UnixNano(), it.Notification.RequestID)
}

type spool struct {
	dir string
}

func newSpool(dir string) (*spool, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &spool{dir: dir}
	s.sweepTemp()
	return s, nil
}

// tempSuffix marks the temp files of this process. A write cleans up after
// itself, so one with any other mark was left by a process that died part-way.
// A pid would not do: in a container every run has the same one.
var tempSuffix = "." + rand.Text() + ".tmp"

// sweepTemp removes what earlier processes left half-written. They hold alert
// text, and nothing else would ever look at them. This process's own are left
// alone: a stopped worker can still be writing to a spool that is being opened
// again or purged.
func (s *spool) sweepTemp() {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return // whoever lists the spool next reports it
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".tmp") || strings.HasSuffix(e.Name(), tempSuffix) {
			continue
		}
		if err := os.Remove(filepath.Join(s.dir, e.Name())); err != nil && !os.IsNotExist(err) {
			slog.Warn("stray temp file not removed", "dir", s.dir, "file", e.Name(), "err", err)
		}
	}
}

// put writes the item under a temp name, flushes it, then renames it into
// place. Returns the name it got.
//
// ErrNotQueued means that it failed before the rename. No message had that name
// before, as a request id is used once, so there is none now either. After an error
// from the rename itself that is not certain.
func (s *spool) put(it *Item) (string, error) {
	name := fileName(it)
	tmp, err := s.stage(name, it)
	if err != nil {
		return name, fmt.Errorf("%w: %w", ErrNotQueued, err)
	}
	return name, s.commit(tmp, name)
}

// rewrite persists updated attempt state under the SAME name, keeping the
// item's queue position (write tmp, rename over).
//
// It refuses a file that is gone: whoever took it has settled the message, or is
// an operator who wanted it off the queue, and the rename would put it back.
// There is no rename that insists on a target, so a claim landing between the
// check and the rename still loses. Nothing in the hub claims an item that a
// worker is sending, so that leaves only a hand on the spool.
func (s *spool) rewrite(name string, it *Item) error {
	if _, err := os.Lstat(filepath.Join(s.dir, name)); os.IsNotExist(err) {
		return err
	}
	tmp, err := s.stage(name, it)
	if err != nil {
		return err
	}
	return s.commit(tmp, name)
}

// stage and commit are the durable write both paths share.
//
// The syncs are what make a 202 mean "spooled" rather than "probably spooled".
// Rename is atomic but not durable: after a power loss the directory entry can
// be visible while the data blocks are not, which leaves a zero-length or torn
// item that the next drain scan reads as corrupt and drops — for a message the
// caller was already promised. Same two syncs, and the same reasoning, as the
// config writes in internal/confedit.
func (s *spool) stage(name string, it *Item) (tmp string, err error) {
	data, err := json.Marshal(it)
	if err != nil {
		return "", err
	}
	tmp = filepath.Join(s.dir, name+tempSuffix)
	if err := writeSync(tmp, data); err != nil {
		// A temp file from a failed write is invisible to list(), which filters
		// on .json, so nothing would ever clean it up.
		os.Remove(tmp)
		return "", err
	}
	return tmp, nil
}

func (s *spool) commit(tmp, name string) error {
	if err := os.Rename(tmp, filepath.Join(s.dir, name)); err != nil {
		os.Remove(tmp)
		return err
	}
	// Past the rename the message is queued and will be delivered. Reporting an
	// error now would tell the caller its notification failed while the worker
	// goes on to send it, so a directory sync that fails is logged, not returned.
	if err := syncDir(s.dir); err != nil {
		slog.Error("spool dir sync failed", "dir", s.dir, "file", name, "err", err)
	}
	return nil
}

func writeSync(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// syncDir flushes the directory entry a rename just created. Deliberately a
// local copy of what confedit does rather than a shared helper: outbox does not
// import the config side of the tree, and this is ten lines.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	// Directory fsync is not supported everywhere; the data sync above is the
	// part that matters most, so a platform that refuses this is not fatal.
	if err := d.Sync(); err != nil && !errors.Is(err, os.ErrInvalid) {
		return err
	}
	return nil
}

// claim removes name and reports whether this caller is the one that unlinked
// it. Every unlink of a message goes through here.
//
// The engine has to look at the bool: two of its sweeps racing over the same item
// would otherwise both write a terminal line for it. A worker need not, because
// nobody else settles anything while it owns the spool; see disown.
func (s *spool) claim(name string) (bool, error) {
	if err := os.Remove(filepath.Join(s.dir, name)); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// list returns spooled filenames in queue order (test sends first, then
// oldest first — the zero-padded nanos make lexicographic == chronological).
func (s *spool) list() ([]string, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		names = append(names, e.Name())
	}
	slices.Sort(names)
	return names, nil
}

// errCorrupt marks a spool file whose bytes were read but don't parse — the
// only load failure where deleting the file is the right answer. A failed
// *read* (fd exhaustion, EIO, permissions changed under the process) is
// transient and must leave the message on disk.
var errCorrupt = errors.New("spool item corrupt")

func (s *spool) load(name string) (*Item, error) {
	data, err := os.ReadFile(filepath.Join(s.dir, name))
	if err != nil {
		return nil, err
	}
	var it Item
	if err := json.Unmarshal(data, &it); err != nil {
		return nil, fmt.Errorf("%w: %v", errCorrupt, err)
	}
	return &it, nil
}

// requestIDFromName recovers the request id encoded in a spool filename, so a
// corrupt item can still be settled in the delivery log under its own id.
// Returns "" if the name doesn't match the <class>-<nanos>-<reqID>.json shape.
func requestIDFromName(name string) string {
	base := strings.TrimSuffix(name, ".json")
	parts := strings.SplitN(base, "-", 3)
	if len(parts) != 3 {
		return ""
	}
	return parts[2]
}

// requestIDOf is the id to settle an item under. The one in its name is for the log
// only, where a line without any helps nobody. It is not to be sent: a name that hubbub
// did not write can hold anything, and two files can share what looks like an id, which
// a mail program takes for the same mail twice.
func requestIDOf(name string, it *Item) string {
	return cmp.Or(it.Notification.RequestID, requestIDFromName(name))
}

// count returns how many messages are pending.
func (s *spool) count() (int, error) {
	names, err := s.list()
	return len(names), err
}

// oldestFirst returns the names in the order the cap evicts them, without those
// this hub did not write; the drain loop settles them as corrupt.
//
// By *enqueue time*, across both classes: the design's eviction rule is plain
// evict-oldest. Exempting test sends would let the unauthenticated ops CTA push
// out an entire real backlog one fire at a time, and lexicographic order can't
// be used either — that sorts class "0" first, which is delivery order, not age.
func oldestFirst(names []string) []string {
	byAge := slices.DeleteFunc(slices.Clone(names), func(n string) bool {
		_, ok := enqueueNanosFromName(n)
		return !ok
	})
	slices.SortStableFunc(byAge, func(a, b string) int {
		x, _ := enqueueNanosFromName(a)
		y, _ := enqueueNanosFromName(b)
		return cmp.Compare(x, y)
	})
	return byAge
}

// enqueueNanosFromName recovers the enqueue timestamp encoded in a spool
// filename. Returns false if the name isn't the shape fileName writes.
func enqueueNanosFromName(name string) (int64, bool) {
	base := strings.TrimSuffix(name, ".json")
	parts := strings.SplitN(base, "-", 3)
	if len(parts) != 3 {
		return 0, false
	}
	ns, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return 0, false
	}
	return ns, true
}
