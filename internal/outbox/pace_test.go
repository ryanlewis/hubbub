package outbox

import (
	"fmt"
	"os"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ryanlewis/hubbub/internal/adapter"
	"github.com/ryanlewis/hubbub/internal/notify"
)

// expiredBacklog queues n alerts, x_0 onwards, that are all past the TTL.
func expiredBacklog(t *testing.T, w *worker, n int) {
	t.Helper()
	at := time.Now().Add(-2 * w.opts.TTL)
	for i := range n {
		at = at.Add(time.Millisecond)
		queueItem(t, w.sp, &Item{Notification: note(fmt.Sprintf("x_%d", i)), EnqueuedAt: at, NotBefore: at})
	}
}

// With a pace for each of these, the backlog takes over 6 minutes to settle and
// the new alert expires behind it without one try.
func TestAnExpiredBacklogDoesNotHoldUpANewAlert(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		opts := testOpts(dir)
		opts.TTL, opts.DrainPace, opts.CapPerChannel = 5*time.Minute, 2*time.Second, 1000
		fa := &fakeAdapter{}
		w, _ := newTestWorker(t, dir, fa, opts)
		expiredBacklog(t, w, 200)
		if err := w.enqueue(note("r_new"), false); err != nil {
			t.Fatal(err)
		}
		run(t, w)

		time.Sleep(time.Second)
		synctest.Wait()
		wantOutcomes(t, dir, "r_new", "ok")
		if n := len(readLog(t, dir)); n != 201 {
			t.Errorf("%d lines in the log for 201 alerts", n)
		}
		if n := len(fa.calls); n != 1 {
			t.Errorf("%d sends for 1 alert that had not expired", n)
		}
	})
}

// Whatever came of it: a try is what the pace is there to space out.
func TestEveryTryIsPaced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		opts := testOpts(dir)
		opts.DrainPace = 2 * time.Second
		start := time.Now()
		var at []time.Duration
		fa := &fakeAdapter{fn: func(n notify.Notification) error {
			at = append(at, time.Since(start))
			return map[string]error{"r_2": adapter.Permanent("400"), "r_3": adapter.Retryable("503")}[n.RequestID]
		}}
		w, _ := newTestWorker(t, dir, fa, opts)
		expiredBacklog(t, w, 3)
		for _, id := range []string{"r_1", "r_2", "r_3", "r_4"} {
			if err := w.enqueue(note(id), false); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Nanosecond) // the queue is ordered by time
		}
		start = time.Now()
		run(t, w)

		time.Sleep(20 * time.Second)
		synctest.Wait()
		if want := []time.Duration{0, 2 * time.Second, 4 * time.Second, 6 * time.Second}; !slices.Equal(at, want) {
			t.Errorf("sent at %v, want %v", at, want)
		}
	})
}

// The worker does not pause after these, so it must not come back to them either:
// in a bubble a loop without a wait never ends.
func TestExpiredAlertsThatCannotBeRemoved(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		opts := testOpts(dir)
		opts.DrainPace = 2 * time.Second
		fa := &fakeAdapter{}
		w, _ := newTestWorker(t, dir, fa, opts)
		expiredBacklog(t, w, 3)
		if err := w.enqueue(note("r_new"), false); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(w.sp.dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(w.sp.dir, 0o700) })
		run(t, w)

		time.Sleep(time.Minute)
		synctest.Wait()
		wantOutcomes(t, dir, "r_new", "ok")
		wantOutcomes(t, dir, "x_0") // still in the queue, so not settled
		if err := os.Chmod(w.sp.dir, 0o700); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		for i := range 3 {
			wantOutcomes(t, dir, fmt.Sprintf("x_%d", i), "dropped: expired")
		}
		if n := len(fa.calls); n != 1 {
			t.Errorf("%d sends for 1 alert that had not expired", n)
		}
	})
}

// Settling a long backlog can take a while, and a shutdown does not wait for it. The
// direct sends are a way in between two of them: one goes out ahead of each.
func TestAStopGetsThroughAnExpiredBacklog(t *testing.T) {
	const backlog = 10
	dir := t.TempDir()
	fa := &fakeAdapter{}
	w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
	sends := 0
	fa.fn = func(notify.Notification) error {
		if sends++; sends == 3 {
			w.stop()
		}
		return nil
	}
	expiredBacklog(t, w, backlog)
	for range 3 {
		w.direct = append(w.direct, &Direct{n: note("r_direct"), until: time.Now().Add(time.Minute)})
	}
	w.run()

	// The third had been sent, so the look at the queue that follows it still came.
	left, err := w.sp.count()
	if err != nil {
		t.Fatal(err)
	}
	if left != backlog-3 {
		t.Errorf("%d of %d left, want %d", left, backlog, backlog-3)
	}
	for i := range backlog {
		if i < 3 {
			wantOutcomes(t, dir, fmt.Sprintf("x_%d", i), "dropped: expired")
		} else {
			wantOutcomes(t, dir, fmt.Sprintf("x_%d", i))
		}
	}
}
