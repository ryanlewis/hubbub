package outbox

import (
	"fmt"
	"maps"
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

// If they shared the pace of the sends, the backlog would take over 6 minutes to
// settle and the new alert expire behind it without one try.
func TestAnExpiredBacklogDoesNotHoldUpANewAlert(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const backlog = 200
		dir := t.TempDir()
		opts := testOpts(dir)
		opts.TTL, opts.DrainPace, opts.CapPerChannel = 5*time.Minute, 2*time.Second, 1000
		fa := &fakeAdapter{}
		w, _ := newTestWorker(t, dir, fa, opts)
		expiredBacklog(t, w, backlog)
		if err := w.enqueue(note("r_new"), false); err != nil {
			t.Fatal(err)
		}
		run(t, w)

		time.Sleep(time.Second)
		synctest.Wait()
		wantOutcomes(t, dir, "r_new", "ok")
		time.Sleep(backlog * opts.DrainPace)
		synctest.Wait()
		if n := len(readLog(t, dir)); n != backlog+1 {
			t.Errorf("%d lines in the log for %d alerts", n, backlog+1)
		}
		if n := len(fa.calls); n != 1 {
			t.Errorf("%d sends for 1 alert that had not expired", n)
		}
	})
}

// A machine can start with its clock hours ahead, and have it set right a little
// later. By then a whole queue of good alerts must not have been dropped.
func TestAWrongClockDoesNotDropAWholeQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const queue, ahead = 100, 8 * time.Hour
		dir := t.TempDir()
		opts := testOpts(dir)
		opts.TTL, opts.DrainPace = 6*time.Hour, 2*time.Second
		w, _ := newTestWorker(t, dir, &fakeAdapter{}, opts)
		at := time.Now().Add(-ahead)
		for i := range queue {
			at = at.Add(time.Millisecond)
			queueItem(t, w.sp, &Item{Notification: note(fmt.Sprintf("r_%d", i)), EnqueuedAt: at, NotBefore: at})
		}
		run(t, w)

		time.Sleep(9 * time.Second)
		synctest.Wait()
		for _, id := range requestIDs(t, w.sp) {
			stepBack(t, w.sp, id, ahead)
		}
		time.Sleep(queue * opts.DrainPace)
		synctest.Wait()
		got := make(map[string]int)
		for _, r := range readLog(t, dir) {
			got[r.Outcome]++
		}
		// One at once, and one for each pace that passed.
		if want := map[string]int{"dropped: expired": 5, "ok": queue - 5}; !maps.Equal(got, want) {
			t.Errorf("settled as %v, want %v", got, want)
		}
	})
}

// A clock that jumps ahead and is set right again before the next send is due.
func TestAClockThatJumpsBetweenSendsDropsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const queue, jumps, ahead = 50, 5, 8 * time.Hour
		dir := t.TempDir()
		opts := testOpts(dir)
		opts.TTL, opts.DrainPace = 6*time.Hour, 2*time.Second
		w, _ := newTestWorker(t, dir, &fakeAdapter{}, opts)
		for i := range queue {
			if err := w.enqueue(note(fmt.Sprintf("r_%d", i)), false); err != nil {
				t.Fatal(err)
			}
		}
		setClock := func(d time.Duration) {
			synctest.Wait()
			for _, id := range requestIDs(t, w.sp) {
				stepBack(t, w.sp, id, -d)
			}
		}
		run(t, w)
		for range jumps { // one after each send
			time.Sleep(400 * time.Millisecond)
			setClock(ahead)
			time.Sleep(1200 * time.Millisecond) // long enough for a look at the queue
			setClock(-ahead)
			time.Sleep(400 * time.Millisecond)
		}
		time.Sleep(queue * opts.DrainPace)
		synctest.Wait()
		if n := expiredIn(t, dir); n != 0 {
			t.Errorf("%d good alerts dropped in %d jumps", n, jumps)
		}
		if n := len(readLog(t, dir)); n != queue {
			t.Errorf("%d of %d alerts settled", n, queue)
		}
	})
}

// Sends put off the expiries, but there may always be one more to send, and the
// expired alerts must get their turn all the same.
func TestExpiredAlertsAreSettledBetweenSends(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const backlog = 20
		dir := t.TempDir()
		opts := testOpts(dir)
		opts.DrainPace = 2 * time.Second
		w, _ := newTestWorker(t, dir, &fakeAdapter{}, opts)
		expiredBacklog(t, w, backlog)
		run(t, w)
		time.Sleep(time.Second) // so that the first send comes in the middle of a pace
		for i := range 2 * (backlog + 1) {
			if err := w.enqueue(note(fmt.Sprintf("r_%d", i)), false); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Second)
		}
		synctest.Wait()
		if n := expiredIn(t, dir); n != backlog {
			t.Errorf("%d of %d expired alerts settled while others were sent", n, backlog)
		}
		if left, err := w.sp.count(); err != nil || left == 0 {
			t.Errorf("%d left to send, %v; the sends were to go on throughout", left, err)
		}
	})
}

func expiredIn(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	for _, r := range readLog(t, dir) {
		if r.Outcome == "dropped: expired" {
			n++
		}
	}
	return n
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

// These are set aside, and must not keep the worker busy, nor from the alert behind
// them. In a bubble a loop without a wait never ends.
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

// Settling a long backlog takes a while, and a shutdown does not wait for it.
func TestAStopGetsThroughAnExpiredBacklog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const backlog, settled = 10, 3
		dir := t.TempDir()
		opts := testOpts(dir)
		opts.DrainPace = 2 * time.Second
		w, _ := newTestWorker(t, dir, &fakeAdapter{}, opts)
		expiredBacklog(t, w, backlog)
		go w.run()
		time.Sleep(5 * time.Second)
		stopped := time.Now()
		w.stop()
		<-w.done

		if d := time.Since(stopped); d != 0 {
			t.Errorf("took %v to stop", d)
		}
		if left, err := w.sp.count(); err != nil || left != backlog-settled {
			t.Errorf("%d left, %v; want %d", left, err, backlog-settled)
		}
		for i := range backlog {
			var want []string
			if i < settled {
				want = []string{"dropped: expired"}
			}
			wantOutcomes(t, dir, fmt.Sprintf("x_%d", i), want...)
		}
	})
}
