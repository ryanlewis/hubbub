package outbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/ryanlewis/hubbub/internal/adapter"
	"github.com/ryanlewis/hubbub/internal/notify"
)

// ErrNotQueued is what Enqueue returns when a message could not be written and is
// certain not to be in the spool. Nothing will send it later, so SendDirect may.
var ErrNotQueued = errors.New("not queued")

// Direct is the one attempt at a message that could not be queued. There is no
// file and there will be no terminal line, so whoever asked for it is the only one
// who will ever report on it.
type Direct struct {
	n     notify.Notification
	until time.Time

	mu      sync.Mutex
	started bool
	outcome string // "" until it is decided
}

const (
	directCutOff = "failed: outcome unknown: not queued, and the send was cut off before the channel answered"
	directNoTurn = "failed: not queued, and not sent: the channel was busy until the response window closed"
)

// GiveUp ends the wait for d and reports its outcome, for a caller whose response
// window has closed. A send that has not started never will.
func (d *Direct) GiveUp() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.outcome == "" {
		d.outcome = directNoTurn
		if d.started {
			d.outcome = directCutOff
		}
	}
	return d.outcome
}

// start reports whether the send may go ahead. One that could only be cut off at
// once may not: its caller would be left with an outcome that is not known.
func (d *Direct) start() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.started = d.outcome == "" && time.Now().Before(d.until)
	return d.started
}

// SendDirect has the channel's worker try a message once, without a file, when
// Enqueue has returned ErrNotQueued. The outcome goes to the waiter registered for
// it; at until the caller stops waiting and asks GiveUp instead.
//
// It is the worker's to send so that a channel still has one send at a time, and
// waits out its rate limits.
func (e *Engine) SendDirect(n notify.Notification, channel string, until time.Time) (*Direct, error) {
	e.mu.Lock()
	w, ok := e.workers[channel]
	e.mu.Unlock()
	if !ok {
		return nil, ErrNoWorker
	}
	d := &Direct{n: n, until: until}
	w.mu.Lock()
	defer w.mu.Unlock()
	// A stopped worker empties the list once, on its way out.
	if w.ctx.Err() != nil {
		return nil, errors.New("not queued, and not sent: the channel is stopping")
	}
	w.direct = append(w.direct, d)
	w.kick()
	return d, nil
}

// sendDirect tries the message that has waited longest for a direct send, if any.
func (w *worker) sendDirect() {
	w.mu.Lock()
	if len(w.direct) == 0 {
		w.mu.Unlock()
		return
	}
	d := w.direct[0]
	if w.direct = w.direct[1:]; len(w.direct) > 0 {
		w.kick()
	}
	w.restoreLocked() // or a park from an earlier run would not be known yet
	parked := w.park.left(time.Now()) > 0
	w.mu.Unlock()

	if parked {
		w.finishDirect(d, "failed: not queued, and not sent: the channel is waiting out a rate limit", "failed")
		return
	}
	if !d.start() {
		w.metrics.Delivery(w.channelID, "failed")
		return
	}
	until := time.Now().Add(w.opts.AttemptTimeout)
	if d.until.Before(until) {
		until = d.until
	}
	ctx, cancel := context.WithDeadline(w.sendCtx, until)
	defer cancel()
	se := w.send(ctx, d.n)
	if se != nil && se.Kind == adapter.KindRateLimited {
		// There is no file to keep this park in, so a restart forgets it.
		now := time.Now()
		_, parked := w.limitedUntil(se, now)
		w.mu.Lock()
		if !w.changed {
			w.park = newHold(parked, now)
		}
		w.mu.Unlock()
		slog.Warn("rate limited", "channel", w.channelID, "parkedUntil", parked, "reason", se.Reason)
		w.metrics.Delivery(w.channelID, "rate_limited")
	}
	if se == nil {
		w.finishDirect(d, "ok", "ok")
		return
	}
	verdict := "failed: outcome unknown"
	if se.Undelivered {
		verdict = "failed"
	}
	w.finishDirect(d, fmt.Sprintf("%s: %s (not queued, so not retried)", verdict, se.Reason), "failed")
}

// failDirect settles what is still waiting for a direct send when the worker ends.
func (w *worker) failDirect() {
	w.mu.Lock()
	ds := w.direct
	w.direct = nil
	w.mu.Unlock()
	for _, d := range ds {
		w.finishDirect(d, "failed: not queued, and not sent: the channel is stopping", "failed")
	}
}

// finishDirect counts the outcome and hands it over. If the caller has given up it
// has reported on the message already, and a terminal line would contradict that.
func (w *worker) finishDirect(d *Direct, status, metric string) {
	w.metrics.Delivery(w.channelID, metric)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.outcome != "" {
		slog.Warn("direct send ended after its caller was answered", "channel", w.channelID,
			"requestId", d.n.RequestID, "outcome", status, "reported", d.outcome)
		return
	}
	d.outcome = status
	w.reg.Resolve(d.n.RequestID, w.channelID, Outcome{Channel: w.channelID, Status: status, OK: status == "ok"})
}
