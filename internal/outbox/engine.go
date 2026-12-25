// Package outbox is the delivery engine: every accepted notification is
// enqueued into a maildir-style spool and delivered by one serial worker
// goroutine per channel instance. The HTTP handler just waits on outcomes
// for the response window. A channel outage means late delivery, not loss.
package outbox

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/ryanlewis/hubbub/internal/adapter"
	"github.com/ryanlewis/hubbub/internal/dlog"
	"github.com/ryanlewis/hubbub/internal/metrics"
	"github.com/ryanlewis/hubbub/internal/notify"
)

// stopGrace bounds how long SetChannels waits for retired workers to finish
// their current attempts before cutting them off and purging their spools.
const stopGrace = 15 * time.Second

// reapInterval is how often spools no worker is draining are swept for expired
// items: those of disabled channels, and those no configured channel owns. The
// worker is what would otherwise apply the TTL, so without the sweep such a
// backlog outlives its TTL on disk with no terminal log line and every 202 it
// holds stays unsettled.
const reapInterval = time.Minute

// ChannelRuntime is what the engine needs to run one channel instance —
// deliberately not the config package's type, to keep packages acyclic.
//
// Disabled channels are passed too, with a nil Adapter: the engine has to
// tell "paused" (keep the spool) from "removed" (settle it and clean up),
// and it can only do that if it hears about both.
type ChannelRuntime struct {
	ID      string
	Enabled bool
	Adapter adapter.Adapter
	// Settings differs when the channel's own settings do. A reload rebuilds
	// every adapter, so a new Adapter says nothing.
	Settings [sha256.Size]byte
}

type Options struct {
	SpoolDir       string
	TTL            time.Duration
	CapPerChannel  int
	DrainPace      time.Duration
	AttemptTimeout time.Duration
}

type Engine struct {
	opts    Options
	reg     *Registry
	log     *dlog.Logger
	metrics *metrics.Metrics

	mu       sync.Mutex
	workers  map[string]*worker
	retiring map[string]*worker           // stopped by SetChannels, send still finishing
	wanted   map[string]ChannelRuntime    // every configured channel, enabled or not
	settings map[string][sha256.Size]byte // what each worker last ran with

	// baseCtx is every worker's parent, so stopAll reaches one that Enqueue
	// starts after Shutdown as well as those already running.
	baseCtx  context.Context
	stopAll  context.CancelFunc
	shutdown sync.Once
	drained  chan struct{}
	closing  bool // set as Shutdown begins; see dropSpooled. Guarded by mu.
}

func NewEngine(ctx context.Context, opts Options, reg *Registry, log *dlog.Logger, m *metrics.Metrics) *Engine {
	ctx, stopAll := context.WithCancel(ctx)
	e := &Engine{
		opts:     opts,
		reg:      reg,
		log:      log,
		metrics:  m,
		workers:  make(map[string]*worker),
		retiring: make(map[string]*worker),
		wanted:   make(map[string]ChannelRuntime),
		settings: make(map[string][sha256.Size]byte),
		baseCtx:  ctx,
		stopAll:  stopAll,
		drained:  make(chan struct{}),
	}
	go e.reapLoop()
	return e
}

// safeSpoolName reports whether id can be used as a single spool directory
// component. Config validates this too, but the engine joins the id straight
// into a filesystem path and a bad one is destructive: `".."` points a
// channel's spool at the config directory, whose files the drain scan then
// reads as zero-valued, long-expired items and deletes.
func safeSpoolName(id string) bool {
	if id == "" || id == "." || id == ".." || len(id) > 64 {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-' || r == '_' || r == '.':
		default:
			return false
		}
	}
	return true
}

// SetChannels reconciles running workers with the (re)loaded channel set:
// enabled channels get a worker, disabled ones are stopped but keep their
// spool (disabling is a pause, not a purge), and channels that have left the
// config entirely have their backlog settled and their spool removed — unless
// nothing at all is configured, when every spool is left where it is.
//
// Returns an error naming the channels whose spool could not be initialised.
// They stay wanted — Enqueue retries the init rather than leaving the channel
// dead until channels.toml next changes.
//
// Config reloads outlive the workers at shutdown. From then on this only records
// the set, so that Enqueue can spool for a channel that has just been added.
func (e *Engine) SetChannels(chs []ChannelRuntime) error {
	e.mu.Lock()

	want := make(map[string]ChannelRuntime, len(chs))
	for _, ch := range chs {
		want[ch.ID] = ch
	}
	e.wanted = want
	if e.closing {
		e.mu.Unlock()
		return nil
	}

	for id := range want {
		e.metrics.Channel(id)
	}

	var retired []*worker
	for id, w := range e.workers {
		if ch, ok := want[id]; !ok || !ch.Enabled {
			w.stop()
			retired = append(retired, w)
			delete(e.workers, id)
			e.retiring[id] = w
			slog.Info("outbox worker stopped", "channel", id)
		}
	}

	var errs []error
	for id, ch := range want {
		if !ch.Enabled {
			continue
		}
		if w, ok := e.workers[id]; ok {
			w.configure(ch)
			e.settings[id] = ch.Settings
			continue
		}
		if _, err := e.startWorkerLocked(ch); err != nil {
			errs = append(errs, fmt.Errorf("channel %q: %w", id, err))
		}
	}
	e.mu.Unlock()

	// Outside the lock: retired workers may still be inside an attempt, and
	// their spool must not be purged from under them.
	drain(retired, stopGrace)
	e.mu.Lock()
	for _, w := range retired {
		w.disown()
		// Not a successor's entry, if that has been retired in the meantime.
		if e.retiring[w.channelID] == w {
			delete(e.retiring, w.channelID)
		}
	}
	e.mu.Unlock()
	e.purgeOrphanSpools(want)

	return errors.Join(errs...)
}

// startWorkerLocked builds the spool and starts the delivery goroutine.
// Caller holds e.mu.
func (e *Engine) startWorkerLocked(ch ChannelRuntime) (*worker, error) {
	if !safeSpoolName(ch.ID) {
		err := fmt.Errorf("channel id %q is not a usable spool directory name", ch.ID)
		slog.Error("outbox refused channel; channel inactive", "channel", ch.ID, "err", err)
		return nil, err
	}
	sp, err := newSpool(filepath.Join(e.opts.SpoolDir, ch.ID))
	if err != nil {
		slog.Error("outbox spool init failed; channel inactive", "channel", ch.ID, "err", err)
		return nil, err
	}
	w := newWorker(e.baseCtx, ch, sp, e.opts, e.reg, e.log, e.metrics)
	e.workers[ch.ID] = w
	old := e.retiring[ch.ID]
	if last, ran := e.settings[ch.ID]; ran && last != ch.Settings {
		// Changed while the channel was disabled. If the last worker is still
		// sending it has to know, or it stores what the old server answers.
		owner := w
		if old != nil {
			owner = old
		}
		owner.mu.Lock()
		owner.forgetLimitsLocked()
		owner.mu.Unlock()
	}
	e.settings[ch.ID] = ch.Settings
	if old != nil {
		old.disown()
	}
	go w.run()
	slog.Info("outbox worker started", "channel", ch.ID)
	return w, nil
}

// purgeOrphanSpools settles and clears the spool of any channel that is no
// longer configured at all. Without this a renamed or deleted channel's
// backlog would wait out its TTL for a channel that is not coming back, and its
// directory would stay for good.
//
// An empty set purges nothing. It is what a truncated or not yet restored
// channels.toml looks like at startup, it makes every spool an orphan at once,
// and a purge cannot be undone when the real file arrives. The sweep still
// applies the TTL, so waiting holds nothing for ever.
func (e *Engine) purgeOrphanSpools(want map[string]ChannelRuntime) {
	entries, err := os.ReadDir(e.opts.SpoolDir)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Error("spool dir scan failed", "dir", e.opts.SpoolDir, "err", err)
		}
		return
	}
	for _, ent := range entries {
		id := ent.Name()
		if !ent.IsDir() {
			continue
		}
		if _, ok := want[id]; ok {
			continue
		}
		if !safeSpoolName(id) {
			slog.Warn("spool dir with an unusable channel name left alone", "dir", id)
			continue
		}
		if len(want) == 0 {
			sp := &spool{dir: filepath.Join(e.opts.SpoolDir, id)}
			if n, err := sp.count(); err != nil {
				slog.Error("orphan spool scan failed", "channel", id, "err", err)
			} else if n > 0 {
				slog.Warn("no channels configured; keeping spool until its messages expire or a channel is configured",
					"channel", id, "messages", n)
			}
			continue
		}
		e.purgeSpool(id)
	}
}

func (e *Engine) purgeSpool(id string) {
	dir := filepath.Join(e.opts.SpoolDir, id)
	sp := &spool{dir: dir}
	names, err := sp.list()
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Error("orphan spool scan failed", "channel", id, "err", err)
		}
		return
	}
	const status = "dropped: channel removed"
	var purged int
	for _, name := range names {
		reqID, callerID := requestIDFromName(name), ""
		if it, err := sp.load(name); err == nil {
			reqID, callerID = requestIDOf(name, it), it.Notification.CallerID
		}
		claimed, err := e.dropSpooled(sp, id, name, e.orphanLocked, reqID, callerID, status, "removed")
		if err != nil {
			slog.Error("orphan spool item removal failed", "channel", id, "file", name, "err", err)
			continue
		}
		if !claimed {
			continue
		}
		purged++
	}
	if purged > 0 {
		slog.Info("orphan spool purged", "channel", id, "messages", purged)
	}
	// Under the lock a worker is started under, or this could take the directory
	// away from one that has just been given it.
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.orphanLocked(id) {
		return
	}
	sp.sweepTemp()
	// Only succeeds once empty, which is what we want: leftovers keep the dir.
	if err := os.Remove(dir); err != nil && !os.IsNotExist(err) {
		slog.Warn("orphan spool dir not removed", "channel", id, "err", err)
	}
}

// unownedLocked reports whether the engine may take messages out of id's spool
// itself. A worker owns its spool until it has gone, the send a retiring one is
// finishing included. Caller holds e.mu.
func (e *Engine) unownedLocked(id string) bool {
	return !e.closing && e.workers[id] == nil && e.retiring[id] == nil
}

// orphanLocked reports whether id's spool may be purged: unowned, and its
// channel removed from a config that still has others. Caller holds e.mu.
func (e *Engine) orphanLocked(id string) bool {
	_, wanted := e.wanted[id]
	return !wanted && len(e.wanted) > 0 && e.unownedLocked(id)
}

// dropSpooled takes one message out of a spool and settles it, if allowed still
// holds for the channel. Everything the engine clears without a worker goes
// through here.
//
// It asks, claims and settles under one hold of e.mu, per message, because the
// answer can change between any two of them: a reload puts the channel back, or
// a shutdown begins. Shutdown sets closing under the same lock, so by the time
// the delivery log is closed every message claimed has its line in it, and the
// rest are on disk for the next start to deal with.
func (e *Engine) dropSpooled(sp *spool, id, name string, allowed func(id string) bool, reqID, callerID, status, metricOutcome string) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !allowed(id) {
		return false, nil
	}
	// claim, not remove: a retired worker that outran its stop grace, or a
	// concurrent purge, may own this item's terminal line already.
	claimed, err := sp.claim(name)
	if err != nil || !claimed {
		return false, err
	}
	e.settle(id, reqID, callerID, status, metricOutcome)
	return true, nil
}

// settle hands a terminal outcome to a waiting handler, or writes the delivery
// log line that settles the 202 when nobody is left waiting.
func (e *Engine) settle(id, reqID, callerID, status, metricOutcome string) {
	e.metrics.Delivery(id, metricOutcome)
	if e.reg.Resolve(reqID, id, Outcome{Channel: id, Status: status}) {
		return
	}
	e.log.Append(dlog.Record{
		Kind:      "terminal",
		RequestID: reqID,
		CallerID:  callerID,
		Channel:   id,
		Outcome:   status,
	})
}

// reapLoop applies the flat TTL to spools that are kept on purpose with no
// worker: a disabled channel's, because disabling is a pause and not a purge,
// and every spool while no channel is configured at all. The worker is the only
// other goroutine that would ever expire their contents.
func (e *Engine) reapLoop() {
	t := time.NewTicker(reapInterval)
	defer t.Stop()
	for {
		select {
		case <-e.baseCtx.Done():
			return
		case <-t.C:
			e.reapDisabled()
		}
	}
}

// reapDisabled sweeps the disabled channels' spools and any directory no
// configured channel owns, whether that was kept because nothing is configured
// or because its purge failed part-way.
//
// An emptied directory is left for the next purge. Removing it here could pull
// it out from under a worker starting on the same id, whose every enqueue would
// then fail.
func (e *Engine) reapDisabled() {
	entries, err := os.ReadDir(e.opts.SpoolDir)
	if err != nil && !os.IsNotExist(err) {
		slog.Error("spool dir scan failed", "dir", e.opts.SpoolDir, "err", err)
	}
	e.mu.Lock()
	var ids []string
	for id, ch := range e.wanted {
		if !ch.Enabled && safeSpoolName(id) {
			ids = append(ids, id)
		}
	}
	for _, ent := range entries {
		if _, ok := e.wanted[ent.Name()]; !ok && ent.IsDir() && safeSpoolName(ent.Name()) {
			ids = append(ids, ent.Name())
		}
	}
	e.mu.Unlock()
	for _, id := range ids {
		e.expireSpool(id)
	}
}

// expireSpool settles every item in a workerless spool that has outlived the
// TTL, leaving any that a worker turns out to own after all: a channel re-enabled
// mid-sweep, or one whose last send is still finishing.
func (e *Engine) expireSpool(id string) {
	sp := &spool{dir: filepath.Join(e.opts.SpoolDir, id)}
	names, err := sp.list()
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Error("parked spool scan failed", "channel", id, "err", err)
		}
		return
	}
	var expired, corrupt int
	for _, name := range names {
		it, err := sp.load(name)
		if err != nil {
			if !errors.Is(err, errCorrupt) {
				// Transient read failure — leave the message on disk, exactly as
				// the worker would.
				continue
			}
			// Corrupt is the one load failure where deleting is right, and this
			// sweep is the only thing that will ever apply that rule here: the
			// worker that would have is stopped, which is why the sweep exists.
			// Skipping it would leave the file queued forever with its 202 never
			// settled.
			slog.Error("spool item corrupt in parked spool; dropping",
				"channel", id, "file", name, "err", err)
			if claimed, err := e.dropSpooled(sp, id, name, e.unownedLocked, requestIDFromName(name), "", "dropped: corrupt", "corrupt"); err == nil && claimed {
				corrupt++
			}
			continue
		}
		// By the date alone, unlike a worker: one dated ahead of the clock stays for
		// as much longer, but nothing is sent from here, so all it costs is the room.
		if time.Since(it.EnqueuedAt) <= e.opts.TTL {
			continue
		}
		if claimed, err := e.dropSpooled(sp, id, name, e.unownedLocked, requestIDOf(name, it), it.Notification.CallerID, "dropped: expired", "expired"); err == nil && claimed {
			expired++
		}
	}
	if expired > 0 || corrupt > 0 {
		slog.Info("parked spool swept", "channel", id, "expired", expired, "corrupt", corrupt)
	}
}

// ErrNoWorker says "not queued" because callers go by those words to send an alert
// again. It is not ErrNotQueued: without a worker there is nobody to send directly.
var ErrNoWorker = errors.New("not queued, and not sent: the channel has no running worker")

// Enqueue spools a notification for one channel and wakes its worker.
// Callers must register a waiter first (Registry.Add) if they intend to
// wait out the response window. After ErrNotQueued they may try SendDirect.
func (e *Engine) Enqueue(n notify.Notification, channel string, test bool) error {
	e.mu.Lock()
	w, ok := e.workers[channel]
	if !ok {
		// The channel is configured and enabled but has no worker, which means
		// its spool init failed earlier (disk full, wrong ownership after a
		// deploy). Retry now — otherwise the channel stays dead until
		// channels.toml next changes, and every notification for it is lost
		// rather than queued.
		if ch, wanted := e.wanted[channel]; wanted && ch.Enabled {
			var err error
			if w, err = e.startWorkerLocked(ch); err != nil {
				e.mu.Unlock()
				return fmt.Errorf("%w (spool unavailable: %v)", ErrNoWorker, err)
			}
			ok = true
		}
	}
	e.mu.Unlock()
	if !ok {
		return ErrNoWorker
	}
	err := w.enqueue(n, test)
	if errors.Is(err, ErrNotQueued) && errors.Is(err, os.ErrNotExist) && e.remakeSpool(channel, w) {
		err = w.enqueue(n, test)
	}
	if err != nil {
		return err
	}
	// A purge of a channel removed meanwhile may have scanned the directory
	// before this write landed, which would leave the item with no worker to
	// deliver it and no terminal line to settle it. Re-check and clean up here.
	// Where that purge is still to come, waiting on the channel's last send, it
	// will find the item itself. With nothing configured there is no purge, and
	// the item waits with the rest of the backlog.
	e.mu.Lock()
	orphan := e.orphanLocked(channel)
	e.mu.Unlock()
	if orphan {
		e.purgeSpool(channel)
	}
	return nil
}

// remakeSpool puts back a spool directory that has gone from under its worker,
// as when someone clears a backlog by hand. Otherwise only the start of a worker
// makes it, and every alert would be refused until a restart.
//
// Under the lock, and only for the worker that still has the channel. A removed
// channel's directory is gone on purpose.
func (e *Engine) remakeSpool(id string, w *worker) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.workers[id] != w {
		return false
	}
	if err := os.MkdirAll(w.sp.dir, 0o700); err != nil {
		slog.Error("spool dir not made again", "channel", id, "err", err)
		return false
	}
	slog.Warn("spool dir was missing; made it again", "channel", id)
	return true
}

// Shutdown stops every worker and waits for in-flight attempts to settle,
// cutting off any still going after timeout.
//
// Without the wait a send the upstream has already accepted would go out again
// at the next start. One that lands in the shutdown window has also unlinked its
// spool file by the time it writes its terminal line, so exiting (or closing the
// delivery log) first would lose that outcome from the only place a 202's
// promise gets settled, with nothing left on disk to re-settle at next boot.
//
// The stopped workers stay registered, so Enqueue goes on spooling for the next
// start. Only the first call does anything; a later one waits for it.
func (e *Engine) Shutdown(timeout time.Duration) {
	e.shutdown.Do(func() {
		e.stopAll()
		e.mu.Lock()
		e.closing = true
		ws := slices.Concat(slices.Collect(maps.Values(e.workers)), slices.Collect(maps.Values(e.retiring)))
		e.mu.Unlock()
		drain(ws, timeout)
		close(e.drained)
	})
}

// Drained is closed when Shutdown has finished with the last send. Nothing will
// be delivered after that, so there is no outcome left to wait for.
func (e *Engine) Drained() <-chan struct{} { return e.drained }
