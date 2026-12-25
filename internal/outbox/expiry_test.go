package outbox

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ryanlewis/hubbub/internal/adapter"
	"github.com/ryanlewis/hubbub/internal/notify"
)

// queueItem puts a message in the spool as an earlier run left it.
func queueItem(t *testing.T, sp *spool, it *Item) string {
	t.Helper()
	it.Channel = "ch"
	name, err := sp.put(it)
	if err != nil {
		t.Fatal(err)
	}
	return name
}

// Both would outlast queue_ttl by their dates alone.
func TestAnAlertExpiresAfterOneTTL(t *testing.T) {
	const ttl = 5 * time.Minute
	for name, it := range map[string]func(now time.Time) *Item{
		"waiting for longer than a lowered queue_ttl": func(now time.Time) *Item {
			return &Item{EnqueuedAt: now, Attempts: 1, AttemptedAt: now, NotBefore: now.Add(6 * time.Hour)}
		},
		"dated ahead": func(now time.Time) *Item {
			at := now.AddDate(30, 0, 0)
			return &Item{EnqueuedAt: at, NotBefore: at}
		},
		"dated ahead, and tried": func(now time.Time) *Item {
			at := now.AddDate(30, 0, 0)
			return &Item{EnqueuedAt: at, Attempts: 1, AttemptedAt: at, NotBefore: at.Add(30 * time.Second)}
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				opts := testOpts(dir)
				opts.TTL = ttl
				fa := &fakeAdapter{fn: func(notify.Notification) error { return adapter.Retryable("gateway 503") }}
				w, _ := newTestWorker(t, dir, fa, opts)
				item := it(time.Now())
				item.Notification = note("r_1")
				queueItem(t, w.sp, item)
				run(t, w)

				time.Sleep(ttl - time.Second)
				synctest.Wait()
				wantOutcomes(t, dir, "r_1")
				time.Sleep(3 * time.Second)
				synctest.Wait()
				wantOutcomes(t, dir, "r_1", "dropped: expired")
			})
		})
	}
}

// Measuring may only end what this worker has had for a whole queue_ttl. In
// both of these the date looked wrong at the start, and it was the clock.
func TestAWrongClockAtTheStartDoesNotShortenTheTTL(t *testing.T) {
	const minute = time.Minute
	for name, tc := range map[string]struct {
		age     time.Duration // by the clock, at the start
		correct time.Duration // how far it is then set forward
		wait    time.Duration // measured, after that
	}{
		"behind, then set forward": {age: -5 * time.Hour, correct: 5*time.Hour + 10*minute, wait: 40 * minute},
		"ahead, then set back":     {age: 50 * minute, correct: -45 * minute, wait: 50 * minute},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			fa := &fakeAdapter{}
			w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
			at := time.Now().Add(-tc.age)
			file := queueItem(t, w.sp, &Item{Notification: note("r_1"), EnqueuedAt: at, NotBefore: at})
			if _, it, _ := w.next(); it == nil || it.expired {
				t.Fatalf("at the start: %+v", it)
			}
			clockForward(t, w, tc.correct)
			passTime(w, tc.wait)
			name, it, _ := w.next()
			if name != file {
				t.Fatalf("picked %q", name)
			}
			w.process(name, it)
			wantOutcomes(t, dir, "r_1", "ok")
		})
	}
}

// By its date this one has years left. Only next knows that its time is up, and
// process has to take its word for it.
func TestWhatIsPickedAsExpiredIsNotSent(t *testing.T) {
	dir := t.TempDir()
	fa := &fakeAdapter{}
	w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
	at := time.Now().AddDate(30, 0, 0)
	queueItem(t, w.sp, &Item{Notification: note("r_1"), EnqueuedAt: at, NotBefore: at})
	w.next()
	passTime(w, w.opts.TTL+time.Second)
	name, it, _ := w.next()
	if it == nil {
		t.Fatal("not picked")
	}
	w.process(name, it)
	wantOutcomes(t, dir, "r_1", "dropped: expired")
	if n := len(fa.calls); n != 0 {
		t.Errorf("sent %d times", n)
	}
}

// A message is measured from the first look at the queue, not from its turn, and
// another look starts nothing again. That goes for a file that will not read, too.
func TestMeasuringStartsAtTheFirstLook(t *testing.T) {
	dir := t.TempDir()
	w, _ := newTestWorker(t, dir, &fakeAdapter{}, testOpts(dir)) // worker NOT running
	for _, id := range []string{"r_1", "r_2", "r_3"} {
		if err := w.enqueue(note(id), false); err != nil {
			t.Fatal(err)
		}
	}
	unreadable := filepath.Join(w.sp.dir, requestFile(t, w.sp, "r_3"))
	if err := os.Remove(unreadable); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(unreadable, unreadable); err != nil { // reading it fails, for root as well
		t.Fatal(err)
	}
	w.next()
	first := make(map[string]time.Time)
	for _, id := range []string{"r_1", "r_2", "r_3"} {
		at := w.seen[requestFile(t, w.sp, id)]
		if !measured(at) {
			t.Fatalf("%s is not being measured: %v", id, at)
		}
		first[id] = at
	}
	w.next()
	for id, at := range first {
		if again := w.seen[requestFile(t, w.sp, id)]; again != at {
			t.Errorf("%s: measured from %v, then from %v", id, at, again)
		}
	}
}

// A queue that can't be listed is not an empty one: what it holds was not gone, and
// does not start its time again when the directory reads once more.
func TestMeasuringSurvivesAFailedLook(t *testing.T) {
	dir := t.TempDir()
	w, _ := newTestWorker(t, dir, &fakeAdapter{}, testOpts(dir)) // worker NOT running
	if err := w.enqueue(note("r_1"), false); err != nil {
		t.Fatal(err)
	}
	w.next()
	file := requestFile(t, w.sp, "r_1")
	first := w.seen[file]

	// A file in its place fails for root as well.
	aside := w.sp.dir + ".aside"
	if err := os.Rename(w.sp.dir, aside); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(w.sp.dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := w.sp.list(); err == nil {
		t.Fatal("the queue can still be listed")
	}
	w.next()
	if err := os.Remove(w.sp.dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(aside, w.sp.dir); err != nil {
		t.Fatal(err)
	}
	w.next()
	if at := w.seen[file]; !measured(first) || at != first {
		t.Errorf("measured from %v, then from %v", first, at)
	}
}

// Most messages are never held, so to forget them can't hang on one that is.
func TestWhatIsGoneIsForgotten(t *testing.T) {
	dir := t.TempDir()
	w, _ := newTestWorker(t, dir, &fakeAdapter{}, testOpts(dir)) // worker NOT running
	for i := range 50 {
		if err := w.enqueue(note(fmt.Sprintf("r_%d", i)), false); err != nil {
			t.Fatal(err)
		}
		name, it, _ := w.next()
		if it == nil {
			t.Fatal("not due")
		}
		if n := len(w.seen); n != 1 {
			t.Fatalf("1 message queued, %d measured", n)
		}
		w.process(name, it)
	}
	w.hold["1-1-r_gone.json"] = hold{}
	w.next()
	if len(w.seen) != 0 || len(w.hold) != 0 {
		t.Errorf("nothing queued, and still measuring %v and holding %v", w.seen, w.hold)
	}
}
