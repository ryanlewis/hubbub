// Package outbox is the delivery engine: every accepted notification is
// enqueued into a maildir-style spool and delivered by one serial worker
// goroutine per channel instance. The HTTP handler just waits on outcomes
// for the response window. A channel outage means late delivery, not loss.
package outbox

import (
	"context"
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
	retiring map[string]*worker        // stopped by SetChannels, send still finishing
	wanted   map[string]ChannelRuntime // every configured channel, enabled or not

	// baseCtx is every worker's parent, so stopAll reaches one that Enqueue
	// starts after Shutdown as well as those already running.
	baseCtx  context.Context
	stopAll  context.CancelFunc
	shutdown sync.Once
	drained  chan struct{}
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
func (e *Engine) SetChannels(chs []ChannelRuntime) error {
	e.mu.Lock()

	want := make(map[string]ChannelRuntime, len(chs))
	for _, ch := range chs {
		want[ch.ID] = ch
	}
	e.wanted = want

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
			w.setAdapter(ch.Adapter)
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
		delete(e.retiring, w.channelID)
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
			reqID, callerID = it.Notification.RequestID, it.Notification.CallerID
		}
		// claim, not remove: a retired worker that outran its stop grace, or a
		// concurrent purge, may own this item's terminal line already.
		claimed, err := sp.claim(name)
		if err != nil {
			slog.Error("orphan spool item removal failed", "channel", id, "file", name, "err", err)
			continue
		}
		if !claimed {
			continue
		}
		purged++
		e.settle(id, reqID, callerID, status, "removed")
	}
	if purged > 0 {
		slog.Info("orphan spool purged", "channel", id, "messages", purged)
	}
	// Only succeeds once empty, which is what we want: leftovers keep the dir.
	if err := os.Remove(dir); err != nil && !os.IsNotExist(err) {
		slog.Warn("orphan spool dir not removed", "channel", id, "err", err)
	}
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
// A channel whose last send is still finishing is left for the next sweep:
// expiring that item would report a message dropped as it is being delivered.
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
	ids = slices.DeleteFunc(ids, func(id string) bool { return e.retiring[id] != nil })
	e.mu.Unlock()
	for _, id := range ids {
		e.expireSpool(id)
	}
}

// expireSpool settles every item in a workerless spool that has outlived the
// TTL. It claims each file before settling, so re-enabling the channel
// mid-sweep can't produce two terminal lines for one message.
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
			if claimed, err := sp.claim(name); err != nil || !claimed {
				continue
			}
			corrupt++
			e.settle(id, requestIDFromName(name), "", "dropped: corrupt", "corrupt")
			continue
		}
		if time.Since(it.EnqueuedAt) <= e.opts.TTL {
			continue
		}
		if claimed, err := sp.claim(name); err != nil || !claimed {
			continue
		}
		expired++
		e.settle(id, it.Notification.RequestID, it.Notification.CallerID, "dropped: expired", "expired")
	}
	if expired > 0 || corrupt > 0 {
		slog.Info("parked spool swept", "channel", id, "expired", expired, "corrupt", corrupt)
	}
}

var ErrNoWorker = errors.New("channel has no running worker")

// Enqueue spools a notification for one channel and wakes its worker.
// Callers must register a waiter first (Registry.Add) if they intend to
// wait out the response window.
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
	if err := w.enqueue(n, test); err != nil {
		return err
	}
	// SetChannels purges a removed channel's spool outside e.mu, so a purge
	// that scanned the directory before this write landed would leave the item
	// with no worker to deliver it and no terminal line to settle it. Re-check
	// and clean up here; purgeSpool claims each file, so racing the purge
	// itself can't double-settle. With nothing configured there was no purge to
	// race, and the item waits with the rest of the backlog.
	e.mu.Lock()
	_, stillWanted := e.wanted[channel]
	noneWanted := len(e.wanted) == 0
	e.mu.Unlock()
	if !stillWanted && !noneWanted {
		e.purgeSpool(channel)
	}
	return nil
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
		ws := slices.Concat(slices.Collect(maps.Values(e.workers)), slices.Collect(maps.Values(e.retiring)))
		e.mu.Unlock()
		drain(ws, timeout)
		close(e.drained)
	})
}

// Drained is closed when Shutdown has finished with the last send. Nothing will
// be delivered after that, so there is no outcome left to wait for.
func (e *Engine) Drained() <-chan struct{} { return e.drained }
