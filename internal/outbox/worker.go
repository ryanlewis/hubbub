package outbox

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/ryanlewis/hubbub/internal/adapter"
	"github.com/ryanlewis/hubbub/internal/dlog"
	"github.com/ryanlewis/hubbub/internal/metrics"
	"github.com/ryanlewis/hubbub/internal/notify"
)

// rateLimitFloor is the minimum wait after an upstream 429, whatever
// Retry-After asked for.
const rateLimitFloor = 30 * time.Second

// cutOffGrace is how long a cut-off send gets to return. ntfy and smtp give up as
// soon as their context ends, but exec can wait another two seconds for a script's
// output to close and then report success. An answer that comes after the worker is
// disowned is not recorded, and the message is sent again.
const cutOffGrace = 3 * time.Second

// evictPerAlert bounds what one alert evicts, because its caller waits for it and
// every eviction syncs a log line. More than one, or a backlog over a lowered cap
// would never shrink.
const evictPerAlert = 2

// worker is the single serial delivery goroutine for one channel instance.
// Serial by design: exec scripts never race themselves, alerts go out in order
// but for those that wait to be tried again, and cooldown/pacing state lives in
// exactly one goroutine.
type worker struct {
	channelID string
	adapter   atomic.Pointer[adapterHolder] // swapped on config reload
	sp        *spool
	opts      Options
	reg       *Registry
	log       *dlog.Logger
	metrics   *metrics.Metrics

	wake chan struct{}
	// ctx/cancel are built by newWorker, before run's goroutine exists, so
	// stop() can never observe a half-constructed worker.
	ctx    context.Context
	cancel context.CancelFunc
	// sendCtx is what attempts run on, and is deliberately not derived from ctx
	// or its parent. Cancelling a send that has reached the upstream does not
	// recall it; it only loses the answer, and the message goes out again.
	// cutOff ends it for a caller that has waited long enough.
	sendCtx context.Context
	cutOff  context.CancelFunc
	done    chan struct{} // closed when run returns

	mu       sync.Mutex         // guards enqueue/eviction against the in-flight item
	inFlight string             // spool file currently being delivered ("" when idle)
	stuck    map[string]verdict // decided but un-removable: never re-send
	hold     map[string]hold    // what each tried message is waiting for
	park     hold               // what the whole channel is waiting for
	changed  bool               // the settings changed since the send began
	restored bool               // park has been read back from the spool
	direct   []*Direct          // messages that could not be queued, oldest first
	missing  bool               // the spool directory is gone, and that is logged
	disowned bool               // the messages are someone else's now; see disown

	// seen is when this worker first saw each message that is queued. Never made from
	// a date: only what comes straight from the clock measures anything.
	seen map[string]time.Time

	// nextSend and nextExpiry are when the pace allows another of each. Only run's
	// goroutine uses them. Expiries have a pace too, because the clock can be wrong,
	// at boot say: whatever a backlog would lose by that before it is corrected, it
	// must not lose at once. It is their own, or an expired backlog would hold up the
	// alerts behind it until those expire as well.
	//
	// A send puts off the next expiry, though not the other way round. While a good
	// backlog drains nothing has expired yet, so without that a clock that jumps
	// ahead for a second between two sends would cost an alert each time.
	nextSend, nextExpiry time.Time
}

// verdict is the outcome of a message whose file would not unlink.
type verdict struct {
	reqID, callerID string
	outcome         Outcome
	metric          string
}

type adapterHolder struct {
	a        adapter.Adapter
	settings [sha256.Size]byte
}

func newWorker(parent context.Context, ch ChannelRuntime, sp *spool, opts Options, reg *Registry, log *dlog.Logger, m *metrics.Metrics) *worker {
	ctx, cancel := context.WithCancel(parent)
	sendCtx, cutOff := context.WithCancel(context.Background())
	w := &worker{
		channelID: ch.ID,
		sp:        sp,
		opts:      opts,
		reg:       reg,
		log:       log,
		metrics:   m,
		wake:      make(chan struct{}, 1),
		ctx:       ctx,
		cancel:    cancel,
		sendCtx:   sendCtx,
		cutOff:    cutOff,
		done:      make(chan struct{}),
		stuck:     make(map[string]verdict),
		seen:      make(map[string]time.Time),
		hold:      make(map[string]hold),
	}
	w.adapter.Store(&adapterHolder{ch.Adapter, ch.Settings})
	return w
}

// configure takes a reloaded channel.
func (w *worker) configure(ch ChannelRuntime) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if ch.Settings != w.adapter.Load().settings {
		w.forgetLimitsLocked()
	}
	w.adapter.Store(&adapterHolder{ch.Adapter, ch.Settings})
}

// forgetLimitsLocked is for when the channel's own settings have changed. A rate
// limit is about the server and the account that were refused, so it lets go of
// all it held, on disk too, or the next worker would take it up again. The message
// being sent is left to reschedule: that writes the file without w.mu, and two
// writers would share one temp file. Caller holds w.mu.
func (w *worker) forgetLimitsLocked() {
	w.park, w.changed = hold{}, true
	names, err := w.sp.list()
	if err != nil {
		return // next logs it
	}
	for _, name := range names {
		it, err := w.sp.load(name)
		if err != nil || it.ParkedUntil.IsZero() || name == w.inFlight {
			continue
		}
		it.NotBefore, it.ParkedUntil, it.Refusals = it.AttemptedAt, time.Time{}, 0
		w.hold[name] = hold{} // stands even if the file can't be changed
		if err := w.sp.rewrite(name, it); err != nil {
			slog.Error("spool rewrite failed; a restart brings the rate limit back",
				"channel", w.channelID, "file", name, "err", err)
		}
	}
}

// stop signals the worker to exit once the send it is on, if any, has finished.
// It does not block; callers that need the goroutine actually gone (before
// purging its spool, say) then drain().
func (w *worker) stop() { w.cancel() }

// disown takes the spool away from a stopped worker, before a successor or the
// engine may touch it. From then on this one settles nothing. Until then nobody
// else does, so a file it finds gone was cleared by hand.
func (w *worker) disown() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.disowned = true
}

// wait reports whether run returned before the deadline.
func (w *worker) wait(deadline time.Time) bool {
	t := time.NewTimer(time.Until(deadline))
	defer t.Stop()
	select {
	case <-w.done:
		return true
	case <-t.C:
	}
	// Both can be ready once the deadline has passed, and a worker that is gone
	// must not be reported as cut off.
	select {
	case <-w.done:
		return true
	default:
		return false
	}
}

// drain waits for stopped workers to finish the send each is on. Whatever is
// still going after grace is cut off, and its message stays spooled.
func drain(ws []*worker, grace time.Duration) {
	deadline := time.Now().Add(grace)
	var late []*worker
	for _, w := range ws {
		if !w.wait(deadline) {
			slog.Warn("send did not finish in time; cutting it off, its message stays queued", "channel", w.channelID)
			w.cutOff()
			late = append(late, w)
		}
	}
	// Cutting off is only a request, and the caller is about to purge the spool
	// or close the log under a worker that has not gone yet.
	deadline = time.Now().Add(cutOffGrace)
	for _, w := range late {
		if !w.wait(deadline) {
			slog.Warn("outbox worker did not stop in time", "channel", w.channelID)
		}
	}
}

func (w *worker) kick() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// enqueue spools an item, evicting the oldest normal messages when over the cap —
// fresh news beats stale news, and nothing drops without a log line.
//
// The write comes first, so one that fails has cost nothing: a full disk would
// otherwise take a queued alert along with every new one it refuses.
func (w *worker) enqueue(n notify.Notification, test bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	now := time.Now().UTC()
	name, err := w.sp.put(&Item{
		Notification: n,
		Channel:      w.channelID,
		EnqueuedAt:   now,
		NotBefore:    now,
		Test:         test,
	})
	if err != nil && !errors.Is(err, ErrNotQueued) {
		err = w.renameFailed(name, err)
	}
	if err != nil {
		return err
	}
	w.evictLocked(name)
	w.kick()
	return nil
}

// renameFailed looks at what became of a rename that reported err. Only a message that is
// certain not to be in the spool may be sent another way, or it could go out twice.
func (w *worker) renameFailed(name string, err error) error {
	_, inSpool := w.sp.load(name)
	switch {
	case inSpool == nil:
		slog.Warn("spool write reported an error, but the message is queued", "channel", w.channelID, "file", name, "err", err)
		return nil
	case os.IsNotExist(inSpool):
		return fmt.Errorf("%w: %w", ErrNotQueued, err)
	}
	return fmt.Errorf("not sent, but may be queued: %w; nor can it be read back: %w", err, inSpool)
}

// evictLocked brings the spool down towards the cap, sparing the item just added.
// Caller holds w.mu.
func (w *worker) evictLocked(added string) {
	names, err := w.sp.list()
	if err != nil {
		slog.Error("spool eviction scan failed", "channel", w.channelID, "err", err)
		return
	}
	over := min(len(names)-w.opts.CapPerChannel, evictPerAlert)
	if over <= 0 {
		return
	}
	for _, name := range oldestFirst(names) {
		// A stopped worker leaves the spool over cap instead. Its channel may have
		// a new worker by now, whose send in flight it cannot see; or the hub is
		// stopping, and the log line an eviction owes might not get written.
		if over == 0 || w.ctx.Err() != nil {
			return
		}
		// Never evict the item the worker is mid-Send on: its delivery is
		// already under way, and settling it as "dropped" would report a
		// failure for a message the upstream is about to accept. Nor a stuck
		// one: its outcome is already decided, and evicting it now would
		// contradict that — for a delivered one with a second terminal line
		// under the same request id, counted twice in the metrics.
		if _, decided := w.stuck[name]; decided || name == added || name == w.inFlight {
			continue
		}
		if w.finishLocked(name, requestIDFromName(name), "",
			Outcome{Channel: w.channelID, Status: "dropped: evicted"}, "evicted") {
			over--
		}
	}
	// Still over cap if too little was evictable, or after the cap was lowered over
	// a backlog; later alerts bring it down.
}

func (w *worker) run() {
	defer close(w.done)
	defer w.failDirect()
	defer func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.settleStuckLocked()
	}()
	defer w.cancel()
	defer w.cutOff()

	// Checked before the first look at the spool, not only after: next() settles
	// what it finds corrupt, and a worker that Enqueue starts after Shutdown has
	// nobody waiting for it to get that into the log.
	//
	// A direct send has a caller waiting, so it goes ahead of the queue, but only
	// one at a time: a queued message never waits for more than one of them.
	for w.ctx.Err() == nil {
		w.sendDirect()
		name, it, wait := w.next()
		if it != nil {
			w.process(name, it)
			if it.expired {
				w.nextExpiry = time.Now().Add(w.opts.DrainPace)
			} else if cnt, err := w.sp.count(); err == nil && cnt > 0 {
				// Paced drain: if a backlog remains, trickle rather than storm.
				w.nextSend = time.Now().Add(w.opts.DrainPace)
				if w.nextExpiry.Before(w.nextSend) {
					w.nextExpiry = w.nextSend
				}
			}
			continue
		}
		select {
		case <-w.ctx.Done():
			return
		case <-w.wake:
		case <-time.After(wait):
		}
	}
}

// next picks an eligible item, as a rule the first in queue order, and claims it
// as in-flight, or returns how long to sleep until one becomes eligible. Holds
// w.mu for the scan so a concurrent enqueue can't evict what it just claimed.
func (w *worker) next() (string, *Item, time.Duration) {
	const idleWait = time.Second
	w.mu.Lock()
	defer w.mu.Unlock()

	w.settleStuckLocked()
	names, err := w.sp.list()
	if err != nil {
		// Once for a directory that is gone. It stays gone until the next alert
		// makes it again, and there is nothing in it to deliver.
		gone := os.IsNotExist(err)
		if !gone || !w.missing {
			slog.Error("spool list failed", "channel", w.channelID, "err", err)
		}
		w.missing = gone
		return "", nil, idleWait
	}
	w.missing = false
	w.trackLocked(names)
	w.restoreLocked()
	wait := idleWait
	now := time.Now()
	closed := max(w.park.left(now), w.nextSend.Sub(now)) // for sends
	var (
		pick   string
		pickIt *Item
		best   int
	)
	for _, name := range names {
		if _, decided := w.stuck[name]; decided {
			continue
		}
		it, err := w.sp.load(name)
		if err != nil {
			if errors.Is(err, errCorrupt) {
				slog.Error("spool item corrupt; dropping", "channel", w.channelID, "file", name, "err", err)
				w.finishLocked(name, requestIDFromName(name), "",
					Outcome{Channel: w.channelID, Status: "dropped: corrupt"}, "corrupt")
				continue
			}
			// Transient read failure — fd exhaustion, EIO, permissions changed
			// under the process. Leave the message spooled; deleting here
			// would wipe an entire backlog in one scan.
			slog.Error("spool item unreadable; leaving queued", "channel", w.channelID, "file", name, "err", err)
			continue
		}
		h := w.holdLocked(name, it)
		left := h.left(now)
		// Queue order, but what a rate limit has refused more than once goes after
		// what it has refused less. A server can object to some messages only, and
		// the first of those would otherwise be the only one ever tried, parking the
		// channel each time. Once is no reason: any limit refuses the first it meets.
		turn := max(it.Refusals, 1)
		// Flat TTL for every message, test sends included: a per-class exemption
		// would make test items immortal, since eviction also passes over them
		// while real traffic is queued.
		//
		// By its date, or once this worker has had it for that long. The date alone
		// would have a message that was dated ahead of the clock tried for as much
		// longer. Its date is not corrected for that, because it can't be told from a
		// right one while the clock is behind.
		if now.Sub(it.EnqueuedAt) > w.opts.TTL || now.Sub(w.seen[name]) > w.opts.TTL {
			// For process() to settle. Nothing it waits for delays that: not its
			// not-before, which a TTL lowered since can end ahead of, nor a park, nor
			// its turn. Only the expiry before it does, and those behind go ahead.
			it.expired, left, turn = true, w.nextExpiry.Sub(now), 1
		} else {
			left = max(left, closed)
		}
		if left > 0 {
			wait = min(wait, left)
			continue
		}
		if pickIt == nil || turn < best {
			pick, pickIt, best = name, it, turn
		}
		if best == 1 {
			break
		}
	}
	if pickIt == nil {
		return "", nil, wait
	}
	w.inFlight = pick
	return pick, pickIt, 0
}

// restoreLocked takes up what an earlier run left waiting, before the first send:
// that must not go out ahead of a park found further on. A file that won't read may
// hold one, so it looks again until all of them do. Caller holds w.mu.
func (w *worker) restoreLocked() {
	if w.restored {
		return
	}
	names, err := w.sp.list()
	if err != nil {
		return // next logs it
	}
	w.restored = true
	for _, name := range names {
		if it, err := w.sp.load(name); err == nil {
			w.holdLocked(name, it)
		} else if !errors.Is(err, errCorrupt) {
			w.restored = false
		}
	}
}

// holdLocked is what a message waits for. w.hold wins: the rewrite that persisted
// a backoff may have failed, and the clock may have been set back since. The dates
// on disk are for what an earlier run left, and only if it was tried. A message
// that never was has nothing to wait for, whatever the clock said when it came in.
//
// It also takes up the park stored with the message. The one that lasts longest
// counts, up to the TTL, which can have been lowered since. Caller holds w.mu.
func (w *worker) holdLocked(name string, it *Item) hold {
	h, held := w.hold[name]
	if held || it.Attempts == 0 {
		return h
	}
	h = newHold(it.NotBefore, it.AttemptedAt)
	if !it.ParkedUntil.IsZero() {
		now := time.Now()
		p := newHold(it.ParkedUntil, it.AttemptedAt)
		if limit := now.Add(w.opts.TTL); p.until.After(limit) {
			p.until = limit
		}
		if p.left(now) > w.park.left(now) {
			w.park = p
		}
	}
	w.hold[name] = h
	return h
}

// hold is a wait, over when it has been measured out or when the clock passes its
// date, whichever comes first. Only measuring would stretch it by any time the
// machine was suspended, or by a wrong clock being put right after the start; only
// the date, by as much as the clock is set back. Being early costs one more
// refusal, being late can cost an alert its queue_ttl. The zero hold is over.
//
// Always made by newHold: a time that has been through JSON, UTC or a TTL has no
// monotonic reading any more, and measures nothing.
type hold struct {
	until time.Time // measured
	clock time.Time // the date
}

// newHold is a hold until notBefore, given what the clock said when that was set.
// If that was in an earlier run the clock can have been set back since, but no
// more than the whole hold is left.
func newHold(notBefore, set time.Time) hold {
	now := time.Now()
	return hold{
		until: now.Add(min(notBefore.Sub(now), notBefore.Sub(set))),
		clock: notBefore.Round(0),
	}
}

func (h hold) left(now time.Time) time.Duration {
	return min(h.until.Sub(now), h.clock.Sub(now))
}

// settleStuckLocked retries the removal of messages that are decided but whose
// file wouldn't delete. They are never re-sent. A delivery was settled when it
// happened; anything else is settled only once the file is gone, because until
// then a restart would send it.
//
// A file already gone was cleared by hand, which settles nothing, so that is still
// ours to do. A disowned worker forgets them all: its successor sends them again.
// Caller holds w.mu.
func (w *worker) settleStuckLocked() {
	for name, v := range w.stuck {
		if !w.disowned {
			if _, err := w.sp.claim(name); err != nil {
				continue
			}
			if !v.outcome.OK {
				w.record(v)
			}
		}
		delete(w.stuck, name)
	}
}

// trackLocked starts measuring how long this worker has had each message, and
// forgets what has left the spool, so neither map can outgrow the queue.
//
// By name, for everything that is queued: next reads no further than the first
// message that is due, and one behind a backlog, or one that won't read, would
// otherwise start its time only when its turn came. A restart starts it again:
// nothing measured outlives the process. Caller holds w.mu.
func (w *worker) trackLocked(names []string) {
	now := time.Now()
	seen := make(map[string]time.Time, len(names))
	for _, n := range names {
		at, ok := w.seen[n]
		if !ok {
			at = now
		}
		seen[n] = at
	}
	w.seen = seen
	for n := range w.hold {
		if _, ok := seen[n]; !ok {
			delete(w.hold, n)
		}
	}
}

func (w *worker) process(name string, it *Item) {
	defer func() {
		w.mu.Lock()
		w.inFlight = ""
		w.mu.Unlock()
	}()

	// As next found it. By the date alone, one that it picked because its time was
	// up could still be sent.
	if it.expired {
		w.finishItem(name, it, Outcome{Channel: w.channelID, Status: "dropped: expired"}, "expired")
		return
	}

	// The attempt no longer ends with the worker, so this is what keeps a stopped
	// one from starting another: next() can have picked an item just as stop()
	// was called.
	if w.ctx.Err() != nil {
		return
	}
	attemptCtx, cancel := context.WithTimeout(w.sendCtx, w.opts.AttemptTimeout)
	se := w.send(adapter.WithFinalWait(attemptCtx, w.sendCtx), it.Notification)
	cancel()

	if se == nil {
		w.finishItem(name, it, Outcome{Channel: w.channelID, Status: "ok", OK: true}, "ok")
		return
	}
	// An attempt that was cut off is not a verdict on the message: leave it
	// spooled untouched for the next worker. Its channel's spool may also have
	// been purged by now, and rewriting the item would bring it back.
	//
	// Any other failure is a verdict even if the worker was stopped meanwhile.
	// Persisting it is what stops the next worker from pressing on against an
	// upstream that has just asked this one to wait.
	if w.sendCtx.Err() != nil {
		return
	}

	switch se.Kind {
	case adapter.KindPermanent:
		w.finishItem(name, it, Outcome{Channel: w.channelID, Status: "failed: " + se.Reason}, "failed")

	case adapter.KindRateLimited:
		// Terminal per attempt: never sleep a caller's window away.
		it.Attempts++
		it.Refusals++
		it.NotBefore, it.ParkedUntil = w.limitedUntil(se, time.Now())
		w.reschedule(name, it)
		slog.Warn("rate limited", "channel", w.channelID, "parkedUntil", it.ParkedUntil, "reason", se.Reason)
		w.metrics.Delivery(w.channelID, "rate_limited")

	default: // retryable
		it.Attempts++
		// Once per message: in an outage every one of them is tried every few minutes.
		if !it.ReasonLogged {
			it.ReasonLogged = true
			slog.Warn("send failed; trying again until it expires", "channel", w.channelID,
				"requestId", requestIDOf(name, it), "reason", oneLine(se.Reason))
		}
		it.NotBefore = time.Now().Add(backoff(it.Attempts))
		it.ParkedUntil = time.Time{}
		w.reschedule(name, it)
		w.metrics.Delivery(w.channelID, "retry")
	}
}

// send makes one attempt with the channel as it is configured now.
func (w *worker) send(ctx context.Context, n notify.Notification) *adapter.SendError {
	w.mu.Lock()
	w.changed = false
	a := w.adapter.Load().a
	w.mu.Unlock()
	partial := false
	err := a.Send(adapter.WithMissed(ctx, func(target, reason string) {
		partial = true
		// The only place that names the target. The counter leads here.
		slog.Warn("delivered, but not to this target", "channel", w.channelID, "requestId", n.RequestID,
			"target", target, "reason", oneLine(reason))
	}), n)
	if err == nil {
		if partial {
			w.metrics.PartialDelivery(w.channelID)
		}
		return nil
	}
	var se *adapter.SendError
	if !errors.As(err, &se) {
		se = adapter.Retryable("%v", err)
	}
	return se
}

// oneLine makes an upstream's words fit for the log: they can hold line breaks,
// terminal escapes or anything else, at any length.
func oneLine(s string) string {
	s = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "\ufffd"))
	return notify.TruncateBytes(s, 200, "…")
}

// limitedUntil is how long a rate limit holds the message that met it, and the
// channel.
//
// The not-before honours Retry-After across requests, floored — a "Retry-After: 0"
// or a date already past (a few seconds of clock skew is enough) would otherwise
// re-fire at DrainPace against the server that just throttled us.
//
// The limit is on the channel, not on the message, so everything waits: any other
// send would only press on it. No longer than the TTL, or a server could stop the
// channel for good.
func (w *worker) limitedUntil(se *adapter.SendError, now time.Time) (message, channel time.Time) {
	message = se.NotBefore
	if floor := now.Add(rateLimitFloor); message.Before(floor) {
		message = floor
	}
	channel = message
	if limit := now.Add(w.opts.TTL); channel.After(limit) {
		channel = limit
	}
	return message, channel
}

// reschedule caps an item's new not-before at its TTL deadline, records it in
// memory and persists it, along with the park if the item carries one.
//
// next() expires an item at that deadline whatever it is waiting for, so to wait
// for longer is no use, and an unbounded Retry-After ("Retry-After: 86400" is a
// real free-tier answer) asks for it. If the clock is set back meanwhile the
// deadline moves away, and a capped item gets another try when it would have
// expired, instead of being held until it does.
//
// The in-memory copy is what next() honours: a rewrite that fails (spool full,
// or read-only after a deploy) would otherwise leave a past not-before on disk
// and the worker would re-fire every DrainPace at the server that just
// throttled it — the exact storm the floor exists to prevent.
func (w *worker) reschedule(name string, it *Item) {
	if deadline := it.EnqueuedAt.Add(w.opts.TTL); it.NotBefore.After(deadline) {
		it.NotBefore = deadline
	}
	it.AttemptedAt = time.Now()
	w.mu.Lock()
	if w.changed && !it.ParkedUntil.IsZero() {
		// The limit was met with settings no longer in use.
		it.NotBefore, it.ParkedUntil, it.Refusals = it.AttemptedAt, time.Time{}, 0
	}
	w.hold[name] = newHold(it.NotBefore, it.AttemptedAt)
	if !it.ParkedUntil.IsZero() {
		w.park = newHold(it.ParkedUntil, it.AttemptedAt)
	}
	w.mu.Unlock()
	switch err := w.sp.rewrite(name, it); {
	case os.IsNotExist(err):
		slog.Warn("spool item gone while it was being sent; not queueing it again",
			"channel", w.channelID, "file", name)
	case err != nil:
		slog.Error("spool rewrite failed; holding not-before in memory",
			"channel", w.channelID, "file", name, "notBefore", it.NotBefore, "err", err)
	}
}

// finishItem ends an item for good. If its file won't go it is remembered, or the
// drain loop would send the same notification again every DrainPace until someone
// restarts the process.
func (w *worker) finishItem(name string, it *Item, o Outcome, metricOutcome string) {
	reqID, callerID := requestIDOf(name, it), it.Notification.CallerID
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.finishLocked(name, reqID, callerID, o, metricOutcome) {
		w.stuck[name] = verdict{reqID, callerID, o, metricOutcome}
	}
}

// finishLocked unspools an item and settles its terminal outcome. Removal comes
// first, and its error is not ignored: reporting "dropped" for a message
// still on disk is a lie the next drain loop exposes by delivering it anyway.
// Reports whether this worker is done with the item.
//
// The right to settle comes with owning the spool. The engine's sweeps — the
// disabled-channel reaper, the purge of a channel that left the config — settle
// what a disowned worker leaves, and a second line from here would contradict
// theirs under the same request id and count the notification twice. Caller holds
// w.mu, so the spool can't change hands half-way.
func (w *worker) finishLocked(name, reqID, callerID string, o Outcome, metricOutcome string) bool {
	if w.disowned {
		slog.Info("spool no longer owned; leaving the item to its new owner",
			"channel", w.channelID, "file", name, "outcome", o.Status)
		return true
	}
	if _, err := w.sp.claim(name); err != nil {
		slog.Error("spool remove failed", "channel", w.channelID, "file", name, "outcome", o.Status, "err", err)
		if o.OK {
			// Delivered: the send genuinely happened, so the caller is owed its
			// outcome even though cleanup failed.
			w.record(verdict{reqID, callerID, o, metricOutcome})
		}
		// Otherwise it is not delivered and not removed: it's still queued, so
		// don't settle a terminal outcome the caller would act on.
		return false
	}
	w.record(verdict{reqID, callerID, o, metricOutcome})
	return true
}

// record counts an outcome and settles it.
func (w *worker) record(v verdict) {
	w.metrics.Delivery(w.channelID, v.metric)
	w.settle(v.reqID, v.callerID, v.outcome)
}

// settle hands a terminal outcome to a waiting handler; if none is waiting
// (window closed, or a restart orphaned the item), the worker owns the
// terminal delivery-log line — the log is where a 202's promise is settled.
func (w *worker) settle(reqID, callerID string, o Outcome) {
	if w.reg.Resolve(reqID, w.channelID, o) {
		return
	}
	w.log.Append(dlog.Record{
		Kind:      "terminal",
		RequestID: reqID,
		CallerID:  callerID,
		Channel:   w.channelID,
		Outcome:   o.Status,
	})
}

// backoff: 30s, 1m, 2m, then 5m capped. Tuning, not contract.
func backoff(attempts int) time.Duration {
	switch {
	case attempts <= 1:
		return 30 * time.Second
	case attempts == 2:
		return time.Minute
	case attempts == 3:
		return 2 * time.Minute
	default:
		return 5 * time.Minute
	}
}
