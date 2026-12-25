package config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Store holds the live keyring and channel set, hot-reloading both when their
// content changes. Reload trigger is a poll (stdlib-only; an atomic rename swaps
// the inode out from under a kernel watch anyway). A failed parse keeps the old
// set — validate-before-swap.
type Store struct {
	keys     atomic.Pointer[Keyring]
	channels atomic.Pointer[ChannelSet]

	keysFile     *watchedFile
	channelsFile *watchedFile

	// OnChannelsChange is invoked (from the channels file's watch goroutine)
	// after a successful channels reload, so the outbox can rebuild its workers.
	OnChannelsChange func(*ChannelSet)
}

// watchedFile is the reload state of one config file. Everything but wake and
// the dashboard's saves belongs to that file's watch goroutine alone.
type watchedFile struct {
	path    string
	what    string // names the file in log lines
	load    func(src []byte) error
	changed func() // runs after a reload, not after the load at startup

	// wake brings the next look at the file forward. Buffered at 1 and sent to
	// without blocking: a pending wake-up already covers any number of callers.
	wake chan struct{}

	// Content hash of the last *successful* load, and a token for the last
	// failure already reported. A file is retried every poll until it loads, so
	// the second keeps a permanently-broken file from repeating one error line
	// forever.
	loaded   string
	reported string

	// seen is the hash the previous poll read, or "" if it read nothing or the
	// dashboard has saved since. A change is acted on once two polls in a row
	// agree on it.
	seen string

	// saved holds the hashes of what the dashboard has written since the last
	// time this file was read. Content rather than a "just saved" flag: a hand
	// edit can land between the save and the read, and a flag would wave that
	// through unsettled. A set, because two saves can report in either order.
	// loading is that set while a check works through it.
	mu      sync.Mutex
	saved   map[string]struct{}
	loading map[string]struct{}
}

func NewStore(cfg *Config) (*Store, error) {
	s := &Store{}
	s.keysFile = &watchedFile{path: cfg.KeysFile, what: "keys", load: s.loadKeys, changed: s.keysChanged}
	s.channelsFile = &watchedFile{path: cfg.ChannelsFile, what: "channels", load: s.loadChannels, changed: s.channelsChanged}

	for _, f := range []*watchedFile{s.keysFile, s.channelsFile} {
		f.wake = make(chan struct{}, 1)
		src, hash, err := readHashed(f.path)
		if err != nil {
			return nil, err
		}
		if err := f.load(src); err != nil {
			return nil, err
		}
		// Stamped from the bytes that were actually parsed, so the first poll
		// cannot see a spurious change.
		f.loaded = hash
	}
	return s, nil
}

func (s *Store) Keyring() *Keyring     { return s.keys.Load() }
func (s *Store) Channels() *ChannelSet { return s.channels.Load() }

// RefusesKeys reports whether src, the keys file as it is on disk, is a blank
// one the store will not load over the callers it is serving. Editing it would
// not be refused the same way: the result has content, and replaces everyone
// the blank file is missing.
//
// Safe from any goroutine. The blank a dashboard delete leaves behind is not
// refused, including in the moment before the watcher has loaded it. That is
// why the live set is read second: a load finishing in between has updated it.
func (s *Store) RefusesKeys(src []byte) bool {
	return isBlank(src) && !s.keysFile.isSaved(src) && len(s.Keyring().Callers()) > 0
}

// RefusesChannels is RefusesKeys for the channels file.
func (s *Store) RefusesChannels(src []byte) bool {
	return isBlank(src) && !s.channelsFile.isSaved(src) && len(s.Channels().IDs()) > 0
}

// IsLoadingChannels reports whether src is a channels file the dashboard has saved and
// the store has not finished loading. Safe from any goroutine.
func (s *Store) IsLoadingChannels(src []byte) bool { return s.channelsFile.isSaved(src) }

func (s *Store) loadKeys(src []byte) error {
	ring, err := ParseKeys(src, s.keysFile.path)
	if err != nil {
		return err
	}
	s.keys.Store(ring)
	ring.warnInert(s.keysFile.path)
	return nil
}

func (s *Store) keysChanged() {
	slog.Info("keys reloaded", "file", s.keysFile.path)
}

func (s *Store) loadChannels(src []byte) error {
	chs, err := ParseChannels(src, s.channelsFile.path)
	if err != nil {
		return err
	}
	s.channels.Store(chs)
	return nil
}

func (s *Store) channelsChanged() {
	chs := s.Channels()
	slog.Info("channels reloaded", "file", s.channelsFile.path, "channels", chs.IDs())
	if s.OnChannelsChange != nil {
		s.OnChannelsChange(chs)
	}
}

// Watch polls both files until ctx is done. A hand edit is live within two
// intervals of the last write to the file, which is what bounds revocation
// latency; a few seconds keeps "revoke in under a minute" honest.
//
// Each file has a goroutine of its own because OnChannelsChange waits for a
// retired channel's last send to finish. On a shared one, a revoked key would go
// on authenticating for as long as that took.
func (s *Store) Watch(ctx context.Context, interval time.Duration) {
	go s.keysFile.watch(ctx, interval)
	s.channelsFile.watch(ctx, interval)
}

func (f *watchedFile) watch(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			f.check(true)
			// A channel reload can block for seconds on a retiring worker, with
			// the next tick queued behind it. Unreset, that tick and the one after
			// could fall any distance apart, and it is the full interval between
			// two polls that tells a finished file from one still being written.
			t.Reset(interval)
		case <-f.wake:
			// Not a poll: it lands at an arbitrary moment, so counting it would let
			// two reads a millisecond apart wave through a hand edit that is
			// half-way through being written.
			f.check(false)
		}
	}
}

// ReloadKeysNow asks the watcher to load a keys file this process just wrote,
// so the change is live in milliseconds rather than up to two poll intervals
// later. saved is what was written: only a file still holding exactly those
// bytes skips the wait, because only the dashboard's atomic rename is known not
// to be half-finished.
//
// It signals rather than reloading inline, deliberately. The reload state is
// unsynchronised, and safe only because exactly one goroutine — the file's
// watcher — ever touches it; reloading from an HTTP handler would race those
// fields and could run two OnChannelsChange callbacks (and so two
// Engine.SetChannels reconciles) concurrently, which today cannot happen.
// Waking the owner keeps that property for free.
//
// Non-blocking: a wake-up already queued covers this caller too, and the
// ticker is the backstop if the wake-up's read fails.
func (s *Store) ReloadKeysNow(saved []byte) { s.keysFile.reloadNow(saved) }

// ReloadChannelsNow is ReloadKeysNow for the channels file.
func (s *Store) ReloadChannelsNow(saved []byte) { s.channelsFile.reloadNow(saved) }

func (f *watchedFile) reloadNow(saved []byte) {
	// Before the wake-up, or the watcher could run and find nothing to load.
	f.addSaved(hashOf(saved))
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

// check reads the file once and loads it if it is due. polling says whether this
// is one of the evenly spaced reads that settling is judged by.
//
// loaded is stamped only on success. Consuming the change up front means a
// single transient failure — fd exhaustion, EIO — permanently swallows that
// edit: no later poll sees a difference, so a revoked key keeps authenticating
// until someone touches the file again. The spool guards this same
// transient-vs-permanent distinction; the config watcher has to as well.
func (f *watchedFile) check(polling bool) {
	// Taken before the read. The other way round, a save landing between the two
	// would be compared with the file it had just replaced, and forgotten.
	saved := f.takeSaved()
	defer f.doneLoading()
	if !polling && len(saved) == 0 {
		return
	}
	src, hash, err := readHashed(f.path)
	if err != nil {
		// A file that will not read is not a change. Parsing what we did not get
		// would hand the loader an empty document, which is a *valid* file with
		// nothing in it — every key revoked, from one EIO.
		f.seen = ""
		for h := range saved {
			f.addSaved(h)
		}
		f.reportFailure("unread:"+err.Error(), f.what+" unreadable; keeping previous set, will retry", err)
		return
	}
	// A save since the last poll means the file changed since then, whatever it
	// reads as now, so the two polls either side of one settle nothing between
	// them. True of a save that is refused or fails to load as much as of one
	// that loads.
	settled := polling && len(saved) == 0 && hash == f.seen
	f.seen = ""
	if polling {
		f.seen = hash
	}
	if hash == f.loaded {
		f.reported = ""
		return
	}
	if _, ours := saved[hash]; !ours {
		// scp, cp, a shell redirect and some editors empty the file and then
		// write it, and any prefix that ends between two tables parses. Loading
		// one reads as "everything below here was removed": callers refused, and
		// a removed channel's backlog is settled and deleted, which the finished
		// file arriving a moment later does not bring back.
		if !settled {
			return
		}
		// Settling cannot help a file left blank for good, which is what a full
		// disk does, and a blank file parses. Nothing on disk tells that from an
		// operator removing every entry, so the operator has to leave a comment.
		if isBlank(src) {
			f.reportFailure("blank", f.what+" file is blank; keeping previous set, will retry",
				fmt.Errorf("%s: no content (to remove every entry on purpose, leave a comment in the file)", f.path))
			return
		}
	}
	if err := f.load(src); err != nil {
		f.reportFailure(hash, f.what+" reload failed; keeping previous set, will retry", err)
		return
	}
	f.loaded = hash
	f.reported = ""
	f.changed()
}

// reportFailure logs a failed reload once per distinct token. The retry runs
// every poll regardless — this only stops a file left broken from filling the
// journal with the same line every few seconds.
func (f *watchedFile) reportFailure(token, msg string, err error) {
	if f.reported == token {
		return
	}
	f.reported = token
	slog.Error(msg, "err", err)
}

func (f *watchedFile) addSaved(hash string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.saved == nil {
		f.saved = make(map[string]struct{})
	}
	f.saved[hash] = struct{}{}
}

func (f *watchedFile) takeSaved() map[string]struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loading, f.saved = f.saved, nil
	return f.loading
}

func (f *watchedFile) doneLoading() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loading = nil
}

func (f *watchedFile) isSaved(src []byte) bool {
	hash := hashOf(src)
	f.mu.Lock()
	defer f.mu.Unlock()
	_, waiting := f.saved[hash]
	_, loading := f.loading[hash]
	return waiting || loading
}

// isBlank is the test for a file with nothing in it at all. Comments count as
// something: an emptied or truncated file does not have any.
func isBlank(src []byte) bool { return len(bytes.TrimSpace(src)) == 0 }

// readHashed reads a config file and hashes what it read.
//
// Content, not mtime. Two writes inside one filesystem timestamp tick — the
// dashboard saving twice in a second, an editor that puts the mtime back — are
// indistinguishable by timestamp, and because the comparison is against the
// last *loaded* state, missing one misses it permanently: no later poll sees a
// difference either, so a key revoked by the second write goes on
// authenticating until something unrelated touches the file. These files are a
// few kilobytes and the poll is seconds apart, so hashing every one of them
// costs nothing worth measuring.
func readHashed(path string) (src []byte, hash string, err error) {
	src, err = os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	return src, hashOf(src), nil
}

func hashOf(src []byte) string {
	sum := sha256.Sum256(src)
	return hex.EncodeToString(sum[:])
}
