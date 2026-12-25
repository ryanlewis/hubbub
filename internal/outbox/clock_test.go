package outbox

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ryanlewis/hubbub/internal/adapter"
	"github.com/ryanlewis/hubbub/internal/notify"
)

// stepBack makes every date in a queued message d later. To the hub that is a
// clock which has been set back by d since they were written. By field name, so
// that a date added later is not forgotten.
func stepBack(t *testing.T, sp *spool, reqID string, d time.Duration) {
	t.Helper()
	path := filepath.Join(sp.dir, requestFile(t, sp, reqID))
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	for k, v := range fields {
		s, _ := v.(string)
		if at, err := time.Parse(time.RFC3339Nano, s); err == nil {
			fields[k] = at.Add(d)
		}
	}
	if data, err = json.Marshal(fields); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// clockForward sets the clock forward by d, as a running worker sees it.
func clockForward(t *testing.T, w *worker, d time.Duration) {
	t.Helper()
	for _, id := range requestIDs(t, w.sp) {
		stepBack(t, w.sp, id, -d)
	}
	step := func(h hold) hold {
		h.clock = h.clock.Add(-d)
		if !measured(h.until) {
			h.until = h.until.Add(-d)
		}
		return h
	}
	for file, h := range w.hold {
		w.hold[file] = step(h)
	}
	w.park = step(w.park)
	for file, at := range w.seen {
		if !measured(at) {
			w.seen[file] = at.Add(-d)
		}
	}
}

// measured reports whether setting the clock leaves at alone.
func measured(at time.Time) bool { return at != at.Round(0) }

// passTime lets d go by for a running worker, without the clock showing it.
func passTime(w *worker, d time.Duration) {
	for file, h := range w.hold {
		h.until = h.until.Add(-d)
		w.hold[file] = h
	}
	w.park.until = w.park.until.Add(-d)
	for file, at := range w.seen {
		w.seen[file] = at.Add(-d)
	}
}

// restarted is a new worker on the spool of an earlier one.
func restarted(t *testing.T, w *worker, fa adapter.Adapter) *worker {
	t.Helper()
	next, _ := newTestWorker(t, filepath.Dir(w.sp.dir), fa, w.opts)
	return next
}

// attemptOnce queues r_1 and has it refused with verdict.
func attemptOnce(t *testing.T, verdict error) *worker {
	t.Helper()
	dir := t.TempDir()
	fa := &fakeAdapter{fn: func(notify.Notification) error { return verdict }}
	w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
	if err := w.enqueue(note("r_1"), false); err != nil {
		t.Fatal(err)
	}
	name, it, _ := w.next()
	if it == nil {
		t.Fatal("a new message was not due")
	}
	w.process(name, it)
	return w
}

// wantHeldFor checks that r_1 is not due, and will be in d give or take the time
// the test itself takes.
func wantHeldFor(t *testing.T, w *worker, d time.Duration) {
	t.Helper()
	if _, it, _ := w.next(); it != nil {
		t.Fatalf("due at once, want it held for %v", d)
	}
	file := requestFile(t, w.sp, "r_1")
	left := w.hold[file].left(time.Now())
	if left > d || left < d-time.Minute/4 {
		t.Errorf("held for another %v, want %v", left, d)
	}
}

func TestClockSetBackDoesNotHoldAnUntriedAlert(t *testing.T) {
	t.Run("in a running hub", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			e, _ := newTestEngine(t, dir)
			fa := newHeldAdapter(nil)
			startHeldSend(t, e, fa, "r_1")
			if err := e.Enqueue(note("r_2"), "ch", false); err != nil {
				t.Fatal(err)
			}
			stepBack(t, e.workers["ch"].sp, "r_2", time.Hour)
			close(fa.release)
			if o := waitOutcome(t, dir, "r_2"); o != "ok" {
				t.Errorf("settled as %q", o)
			}
		})
	})
	t.Run("after a restart", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			stepBack(t, spoolItem(t, dir, "ch", "r_1", 0), "r_1", time.Hour)
			e, _ := newTestEngine(t, dir)
			if err := e.SetChannels([]ChannelRuntime{{ID: "ch", Enabled: true, Adapter: &fakeAdapter{}}}); err != nil {
				t.Fatal(err)
			}
			if o := waitOutcome(t, dir, "r_1"); o != "ok" {
				t.Errorf("settled as %q", o)
			}
		})
	})
}

func TestClockSetBackDoesNotStretchAHold(t *testing.T) {
	// Long enough to tell from a backoff, and from a hold that was cut short.
	const retryAfter = 40 * time.Minute
	for name, tc := range map[string]struct {
		verdict func() error
		hold    time.Duration
	}{
		"backoff":     {func() error { return adapter.Retryable("gateway 503") }, backoff(1)},
		"Retry-After": {func() error { return adapter.RateLimited(time.Now().Add(retryAfter), "429") }, retryAfter},
	} {
		t.Run(name+" in a running hub", func(t *testing.T) {
			w := attemptOnce(t, tc.verdict())
			stepBack(t, w.sp, "r_1", 24*time.Hour)
			wantHeldFor(t, w, tc.hold)
			passTime(w, tc.hold)
			if _, it, _ := w.next(); it == nil {
				t.Error("still held once its time was up")
			}
		})
		t.Run(name+" after a restart", func(t *testing.T) {
			w := attemptOnce(t, tc.verdict())
			stepBack(t, w.sp, "r_1", 24*time.Hour)
			wantHeldFor(t, restarted(t, w, &fakeAdapter{}), tc.hold)
		})
		t.Run(name+" after a restart with the clock left alone", func(t *testing.T) {
			w := attemptOnce(t, tc.verdict())
			wantHeldFor(t, restarted(t, w, &fakeAdapter{}), tc.hold)
		})
	}
}

// The message has been queued for longer than the clock was set back by, so its
// enqueue time looks fine.
func TestClockSetBackByLessThanTheAlertsAge(t *testing.T) {
	w := attemptOnce(t, adapter.Retryable("gateway 503"))
	file := requestFile(t, w.sp, "r_1")
	it, err := w.sp.load(file)
	if err != nil {
		t.Fatal(err)
	}
	it.EnqueuedAt = it.EnqueuedAt.Add(-50 * time.Minute)
	if err := w.sp.rewrite(file, it); err != nil {
		t.Fatal(err)
	}
	stepBack(t, w.sp, "r_1", 20*time.Minute)
	wantHeldFor(t, restarted(t, w, &fakeAdapter{}), backoff(1))
}

// What is left of a hold runs on across a restart; it does not start again.
func TestHoldRunsOnAcrossARestart(t *testing.T) {
	w := attemptOnce(t, adapter.RateLimited(time.Now().Add(40*time.Minute), "429"))
	stepBack(t, w.sp, "r_1", -30*time.Minute) // half an hour passes
	next := restarted(t, w, &fakeAdapter{})
	wantHeldFor(t, next, 10*time.Minute)
	clockForward(t, next, -time.Hour)
	wantHeldFor(t, next, 10*time.Minute)
}

// A machine without a clock battery starts in the past and is set right a little
// later. By then the hold may be long over.
func TestHoldFromAnEarlierRunEndsWhenTheClockIsCorrected(t *testing.T) {
	start := func(t *testing.T) *worker {
		w := attemptOnce(t, adapter.RateLimited(time.Now().Add(40*time.Minute), "429"))
		stepBack(t, w.sp, "r_1", 10*time.Minute)
		next := restarted(t, w, &fakeAdapter{})
		wantHeldFor(t, next, 40*time.Minute)
		return next
	}
	t.Run("past its end", func(t *testing.T) {
		w := start(t)
		clockForward(t, w, 5*time.Hour)
		if _, it, _ := w.next(); it == nil {
			t.Error("still held")
		}
	})
	t.Run("to before its end", func(t *testing.T) {
		w := start(t)
		clockForward(t, w, 20*time.Minute)
		wantHeldFor(t, w, 30*time.Minute)
	})
	t.Run("not at all", func(t *testing.T) {
		w := start(t)
		passTime(w, 40*time.Minute)
		if _, it, _ := w.next(); it == nil {
			t.Error("still held once its time was up")
		}
	})
}

// The clock may have been right to move: a suspended machine measures nothing
// while its alerts age. Waiting on could cost the alert its queue_ttl.
func TestClockSetForwardEndsAHold(t *testing.T) {
	dir := t.TempDir()
	first := true
	fa := &fakeAdapter{fn: func(notify.Notification) error {
		if first {
			first = false
			return adapter.RateLimited(time.Now().Add(20*time.Minute), "429")
		}
		return nil
	}}
	w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
	if err := w.enqueue(note("r_1"), false); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		name, it, _ := w.next()
		if it == nil {
			t.Fatal("not due")
		}
		w.process(name, it)
		if outcomeOf(t, dir, "r_1") == "" {
			clockForward(t, w, w.opts.TTL-time.Minute)
		}
	}
	wantOutcomes(t, dir, "r_1", "ok")
}

// The time that is left of queue_ttl caps a hold. It comes from a date on disk,
// and still has to be measured.
func TestClockSetBackDoesNotStretchACappedHold(t *testing.T) {
	dir := t.TempDir()
	fa := &fakeAdapter{fn: func(notify.Notification) error { return adapter.Retryable("gateway 503") }}
	w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
	at := time.Now().Add(-w.opts.TTL + 20*time.Second)
	if _, err := w.sp.put(&Item{Notification: note("r_1"), Channel: "ch", EnqueuedAt: at, NotBefore: at}); err != nil {
		t.Fatal(err)
	}
	name, it, _ := w.next()
	if it == nil {
		t.Fatal("not due")
	}
	w.process(name, it)
	clockForward(t, w, -24*time.Hour)
	wantHeldFor(t, w, 20*time.Second)
}

func TestHoldIsMeasured(t *testing.T) {
	for name, retryAfter := range map[string]time.Duration{"whole": time.Minute, "capped": 24 * time.Hour} {
		w := attemptOnce(t, adapter.RateLimited(time.Now().Add(retryAfter), "429"))
		file := requestFile(t, w.sp, "r_1")
		next := restarted(t, w, &fakeAdapter{})
		next.next()
		for from, h := range map[string]hold{"this run": w.hold[file], "an earlier run": next.hold[file]} {
			if !measured(h.until) || h.clock.IsZero() || measured(h.clock) {
				t.Errorf("%s hold from %s: until %v, clock %v; want the first measured and the second a date", name, from, h.until, h.clock)
			}
		}
	}
}

// Files from before the field existed go by the clock alone, as they always did.
func TestTriedMessageWithoutAttemptedAt(t *testing.T) {
	for name, left := range map[string]time.Duration{"held": 30 * time.Minute, "over": -time.Minute} {
		t.Run(name, func(t *testing.T) {
			w := attemptOnce(t, adapter.Retryable("gateway 503"))
			file := requestFile(t, w.sp, "r_1")
			it, err := w.sp.load(file)
			if err != nil {
				t.Fatal(err)
			}
			it.AttemptedAt, it.NotBefore = time.Time{}, time.Now().Add(left)
			if err := w.sp.rewrite(file, it); err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(filepath.Join(w.sp.dir, file)); err != nil || strings.Contains(string(data), "attemptedAt") {
				t.Fatalf("setup: %s (%v)", data, err)
			}
			next := restarted(t, w, &fakeAdapter{})
			if left > 0 {
				wantHeldFor(t, next, left)
			} else if _, it, _ := next.next(); it == nil {
				t.Error("still held")
			}
		})
	}
}
