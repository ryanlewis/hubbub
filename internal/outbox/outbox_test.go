package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ryanlewis/hubbub/internal/adapter"
	"github.com/ryanlewis/hubbub/internal/dlog"
	"github.com/ryanlewis/hubbub/internal/metrics"
	"github.com/ryanlewis/hubbub/internal/notify"
)

// fakeAdapter records calls and returns scripted errors.
type fakeAdapter struct {
	mu    sync.Mutex
	calls []string // request ids in delivery order
	fn    func(n notify.Notification) error
}

// heldAdapter keeps its first send open until release is closed, and gives up
// when its context does, as the real adapters do. Later sends succeed at once.
type heldAdapter struct {
	fakeAdapter
	started chan struct{}
	release chan struct{}
	verdict error
}

func newHeldAdapter(verdict error) *heldAdapter {
	return &heldAdapter{started: make(chan struct{}), release: make(chan struct{}), verdict: verdict}
}

func (h *heldAdapter) Send(ctx context.Context, n notify.Notification) error {
	h.mu.Lock()
	h.calls = append(h.calls, n.RequestID)
	first := len(h.calls) == 1
	h.mu.Unlock()
	if !first {
		return nil
	}
	close(h.started)
	select {
	case <-h.release:
		return h.verdict
	case <-ctx.Done():
		return adapter.Retryable("%v", ctx.Err())
	}
}

func (h *heldAdapter) sent() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.calls...)
}

// startHeldSend returns once the send is inside the adapter, its spool file
// still on disk.
func startHeldSend(t *testing.T, e *Engine, h *heldAdapter, reqID string) {
	t.Helper()
	if err := e.SetChannels([]ChannelRuntime{{ID: "ch", Enabled: true, Adapter: h}}); err != nil {
		t.Fatal(err)
	}
	if err := e.Enqueue(note(reqID), "ch", false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, h.started, "the send never started")
}

// waitUntil polls the engine's state under its lock, for the moments that have
// no channel to wait on. A sleep in its place fails on a slow machine.
func waitUntil(t *testing.T, e *Engine, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		e.mu.Lock()
		ok := cond()
		e.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never happened", what)
		}
	}
}

func async(fn func()) <-chan struct{} {
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	return done
}

func waitFor(t *testing.T, c <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(5 * time.Second):
		t.Fatal(msg)
	}
}

func wantOutcomes(t *testing.T, dir, reqID string, want ...string) {
	t.Helper()
	var got []string
	for _, r := range readLog(t, dir) {
		if r.Kind == "terminal" && r.RequestID == reqID {
			got = append(got, r.Outcome)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("%s settled as %q, want %q", reqID, got, want)
	}
}

func queued(t *testing.T, dir, channel string) int {
	t.Helper()
	n, err := (&spool{dir: filepath.Join(dir, "spool", channel)}).count()
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return n
}

func (f *fakeAdapter) Send(_ context.Context, n notify.Notification) error {
	f.mu.Lock()
	f.calls = append(f.calls, n.RequestID)
	f.mu.Unlock()
	if f.fn != nil {
		return f.fn(n)
	}
	return nil
}

func testOpts(dir string) Options {
	return Options{
		SpoolDir:       dir,
		TTL:            time.Hour,
		CapPerChannel:  100,
		DrainPace:      time.Millisecond,
		AttemptTimeout: 10 * time.Second,
	}
}

func testLogger(t *testing.T, dir string) *dlog.Logger {
	t.Helper()
	l, err := dlog.Open(filepath.Join(dir, "delivery.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

func readLog(t *testing.T, dir string) []dlog.Record {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "delivery.log"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var recs []dlog.Record
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var r dlog.Record
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("bad log line %q: %v", line, err)
		}
		recs = append(recs, r)
	}
	return recs
}

func newTestWorker(t *testing.T, dir string, fa adapter.Adapter, opts Options) (*worker, *Registry) {
	t.Helper()
	sp, err := newSpool(filepath.Join(dir, "ch"))
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	w := newWorker(ctx, ChannelRuntime{ID: "ch", Enabled: true, Adapter: fa}, sp, opts, reg, testLogger(t, dir), metrics.New())
	return w, reg
}

// run starts the worker, and ends it with the test. One that went on would still be
// writing while the test's directory is removed, or into a log that a later test
// has captured.
func run(t *testing.T, w *worker) {
	t.Helper()
	go w.run()
	t.Cleanup(func() {
		w.stop()
		<-w.done
	})
}

func note(id string) notify.Notification {
	return notify.Notification{Title: "t", Message: "m", Priority: notify.PriorityDefault, RequestID: id, CallerID: "test"}
}

func TestDeliverResolvesWaiter(t *testing.T) {
	dir := t.TempDir()
	w, reg := newTestWorker(t, dir, &fakeAdapter{}, testOpts(dir))
	run(t, w)

	outcomes := reg.Add("r_1", []string{"ch"})
	if err := w.enqueue(note("r_1"), false); err != nil {
		t.Fatal(err)
	}
	if o := <-outcomes; !o.OK || o.Status != "ok" {
		t.Errorf("outcome = %+v", o)
	}
	if cnt, _ := w.sp.count(); cnt != 0 {
		t.Errorf("spool should be empty, has %d", cnt)
	}
}

func TestPermanentFailureResolvesFailed(t *testing.T) {
	dir := t.TempDir()
	fa := &fakeAdapter{fn: func(notify.Notification) error { return adapter.Permanent("bad topic") }}
	w, reg := newTestWorker(t, dir, fa, testOpts(dir))
	run(t, w)

	outcomes := reg.Add("r_2", []string{"ch"})
	_ = w.enqueue(note("r_2"), false)
	o := <-outcomes
	if o.OK || o.Status != "failed: bad topic" {
		t.Errorf("outcome = %+v", o)
	}
	if cnt, _ := w.sp.count(); cnt != 0 {
		t.Error("permanent failure must not stay spooled")
	}
}

func TestRetryableStaysSpooledWithBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		fa := &fakeAdapter{fn: func(notify.Notification) error { return adapter.Retryable("gateway 503") }}
		w, _ := newTestWorker(t, dir, fa, testOpts(dir))
		run(t, w)

		_ = w.enqueue(note("r_3"), false)
		time.Sleep(300 * time.Millisecond)

		names, _ := w.sp.list()
		if len(names) != 1 {
			t.Fatalf("spool = %v, want 1 item", names)
		}
		it, err := w.sp.load(names[0])
		if err != nil {
			t.Fatal(err)
		}
		if it.Attempts < 1 {
			t.Errorf("attempts = %d, want >=1", it.Attempts)
		}
		if !it.NotBefore.After(time.Now().Add(10 * time.Second)) {
			t.Errorf("notBefore = %v, want ~30s out", it.NotBefore)
		}
	})
}

func TestRateLimitedSetsNotBefore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		nb := time.Now().Add(time.Hour).UTC()
		fa := &fakeAdapter{fn: func(notify.Notification) error { return adapter.RateLimited(nb, "429") }}
		w, _ := newTestWorker(t, dir, fa, testOpts(dir))
		run(t, w)

		_ = w.enqueue(note("r_4"), false)
		time.Sleep(300 * time.Millisecond)

		names, _ := w.sp.list()
		if len(names) != 1 {
			t.Fatalf("spool = %v, want 1 item", names)
		}
		it, _ := w.sp.load(names[0])
		if !it.NotBefore.Equal(nb) {
			t.Errorf("notBefore = %v, want %v (Retry-After honoured as not-before)", it.NotBefore, nb)
		}
		fa.mu.Lock()
		calls := len(fa.calls)
		fa.mu.Unlock()
		if calls != 1 {
			t.Errorf("adapter called %d times; 429 is terminal per attempt", calls)
		}
	})
}

func TestTTLExpiryDropsWithLogLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		opts := testOpts(dir)
		opts.TTL = 50 * time.Millisecond
		fa := &fakeAdapter{fn: func(notify.Notification) error { return adapter.Retryable("still down") }}
		w, _ := newTestWorker(t, dir, fa, opts)

		// Pre-spool an item already past its TTL.
		it := &Item{Notification: note("r_5"), Channel: "ch", EnqueuedAt: time.Now().Add(-time.Minute), NotBefore: time.Now().Add(-time.Minute)}
		if _, err := w.sp.put(it); err != nil {
			t.Fatal(err)
		}
		run(t, w)
		time.Sleep(300 * time.Millisecond)

		if cnt, _ := w.sp.count(); cnt != 0 {
			t.Error("expired item must be dropped")
		}
		var found bool
		for _, r := range readLog(t, dir) {
			if r.Kind == "terminal" && r.RequestID == "r_5" && r.Outcome == "dropped: expired" {
				found = true
			}
		}
		if !found {
			t.Error("expiry must settle in the delivery log (nothing dropped without a log line)")
		}
	})
}

func TestEvictOldestWhenFull(t *testing.T) {
	dir := t.TempDir()
	opts := testOpts(dir)
	opts.CapPerChannel = 2
	w, _ := newTestWorker(t, dir, &fakeAdapter{}, opts) // worker NOT running

	_ = w.enqueue(note("r_a"), false)
	time.Sleep(2 * time.Millisecond) // distinct enqueue nanos
	_ = w.enqueue(note("r_b"), false)
	time.Sleep(2 * time.Millisecond)
	_ = w.enqueue(note("r_c"), false)

	names, _ := w.sp.list()
	if len(names) != 2 {
		t.Fatalf("spool = %d items, want 2 (evict-oldest)", len(names))
	}
	for _, n := range names {
		it, _ := w.sp.load(n)
		if it.Notification.RequestID == "r_a" {
			t.Error("oldest (r_a) should have been evicted")
		}
	}
	var found bool
	for _, r := range readLog(t, dir) {
		if r.Kind == "terminal" && r.RequestID == "r_a" && r.Outcome == "dropped: evicted" {
			found = true
		}
	}
	if !found {
		t.Error("eviction must settle in the delivery log")
	}
}

func TestTestSendsJumpTheQueue(t *testing.T) {
	dir := t.TempDir()
	w, _ := newTestWorker(t, dir, &fakeAdapter{}, testOpts(dir)) // worker NOT running yet

	_ = w.enqueue(note("r_normal"), false)
	time.Sleep(2 * time.Millisecond)
	_ = w.enqueue(note("r_test"), true)

	names, _ := w.sp.list()
	if len(names) != 2 || !strings.HasPrefix(names[0], "0-") {
		t.Fatalf("test send must sort first: %v", names)
	}
	it, _ := w.sp.load(names[0])
	if it.Notification.RequestID != "r_test" {
		t.Errorf("head of queue = %s, want r_test", it.Notification.RequestID)
	}
}

// Eviction is plain oldest-first across both classes. Exempting test sends
// gave the ops port — unauthenticated, and deliberately uncapped — a way to
// evict an entire real backlog one test fire at a time.
func TestEvictionDoesNotSpareTestSends(t *testing.T) {
	dir := t.TempDir()
	opts := testOpts(dir)
	opts.CapPerChannel = 2
	w, _ := newTestWorker(t, dir, &fakeAdapter{}, opts) // worker NOT running

	_ = w.enqueue(note("r_test"), true) // oldest
	time.Sleep(2 * time.Millisecond)
	_ = w.enqueue(note("r_real_a"), false)
	time.Sleep(2 * time.Millisecond)
	_ = w.enqueue(note("r_real_b"), false) // over cap

	names, _ := w.sp.list()
	if len(names) != 2 {
		t.Fatalf("spool = %d items, want 2", len(names))
	}
	for _, n := range names {
		it, _ := w.sp.load(n)
		if it.Test {
			t.Error("the oldest item was a test send and should have been the victim")
		}
	}
	var evicted string
	for _, r := range readLog(t, dir) {
		if r.Outcome == "dropped: evicted" {
			evicted = r.RequestID
		}
	}
	if evicted != "r_test" {
		t.Errorf("evicted %q, want r_test (oldest); a real alert was destroyed by diagnostic traffic", evicted)
	}
}

// A delivered-but-un-removable item is already settled "ok". Evicting it later
// unlinks the file successfully and appends a second, contradictory terminal
// line under the same request id — and counts the notification twice.
func TestEvictionSkipsAnAlreadyDeliveredItem(t *testing.T) {
	dir := t.TempDir()
	opts := testOpts(dir)
	opts.CapPerChannel = 2
	w, _ := newTestWorker(t, dir, &fakeAdapter{}, opts) // worker NOT running

	_ = w.enqueue(note("r_stuck"), false) // oldest
	time.Sleep(2 * time.Millisecond)
	_ = w.enqueue(note("r_live"), false)

	// r_stuck was delivered and settled, but its file wouldn't unlink.
	names, _ := w.sp.list()
	w.mu.Lock()
	w.stuck[names[0]] = verdict{outcome: Outcome{OK: true}}
	w.mu.Unlock()

	_ = w.enqueue(note("r_new"), false) // over cap

	for _, r := range readLog(t, dir) {
		if r.RequestID == "r_stuck" && r.Outcome == "dropped: evicted" {
			t.Error("an already-delivered message was evicted: it now reads as both ok and dropped in the log")
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "ch", names[0])); os.IsNotExist(err) {
		t.Error("the delivered item's file was unlinked by eviction rather than by its own retry")
	}
}

// An unbounded Retry-After ("Retry-After: 86400" is a real free-tier answer)
// parked a message past its own TTL: next() skips a future not-before before
// process() ever reaches the expiry check, so the caller's 202 settled hours
// after the message was contractually dead.
func TestRateLimitedNotBeforeIsCappedAtTheTTL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		opts := testOpts(dir)
		opts.TTL = time.Minute
		fa := &fakeAdapter{fn: func(notify.Notification) error {
			return adapter.RateLimited(time.Now().Add(24*time.Hour), "429")
		}}
		w, _ := newTestWorker(t, dir, fa, opts)
		run(t, w)

		_ = w.enqueue(note("r_rl"), false)
		time.Sleep(300 * time.Millisecond)

		names, _ := w.sp.list()
		if len(names) != 1 {
			t.Fatalf("spool = %v, want the message still queued", names)
		}
		it, _ := w.sp.load(names[0])
		if it.Attempts == 0 {
			t.Fatal("no attempt was made, so nothing set a not-before")
		}
		deadline := it.EnqueuedAt.Add(opts.TTL)
		if it.NotBefore.After(deadline) {
			t.Errorf("notBefore = %v, past the TTL deadline %v: the message outlives its own expiry", it.NotBefore, deadline)
		}
	})
}

// A rewrite that fails leaves the old, already-past not-before on disk. Unless
// the backoff is also held in memory the worker re-fires every DrainPace at
// the server that just throttled it.
func TestBackoffSurvivesAFailedRewrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		fa := &fakeAdapter{fn: func(notify.Notification) error { return adapter.RateLimited(time.Now(), "429") }}
		w, _ := newTestWorker(t, dir, fa, testOpts(dir))
		spoolDir := filepath.Join(dir, "ch")

		_ = w.enqueue(note("r_rw"), false)
		// Read+execute only: the item can be read, but no rewrite can land.
		if err := os.Chmod(spoolDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(spoolDir, 0o700) })

		run(t, w)
		time.Sleep(300 * time.Millisecond) // ~300 DrainPace ticks

		fa.mu.Lock()
		calls := len(fa.calls)
		fa.mu.Unlock()
		if calls != 1 {
			t.Errorf("adapter called %d times; a backoff whose rewrite failed must still be honoured", calls)
		}
	})
}

func TestRegistryResolveAfterCancel(t *testing.T) {
	reg := NewRegistry()
	outcomes := reg.Add("r_x", []string{"a", "b"})
	if !reg.Resolve("r_x", "a", Outcome{Channel: "a", Status: "ok", OK: true}) {
		t.Error("resolve with live waiter must report consumed")
	}
	if reg.Resolve("r_x", "a", Outcome{Channel: "a", Status: "ok", OK: true}) {
		t.Error("a waiter takes one outcome; a second must report unconsumed")
	}
	reg.Cancel("r_x", []string{"a", "b"})
	if reg.Resolve("r_x", "b", Outcome{Channel: "b", Status: "ok"}) {
		t.Error("resolve after cancel must report unconsumed (worker owns the log line)")
	}
	if o := <-outcomes; o.Channel != "a" {
		t.Errorf("buffered outcome = %+v", o)
	}
}

// Eviction must never pick the message the worker is mid-Send on: settling it
// as "dropped: evicted" reports a failure for a message the upstream is about
// to accept, so the caller retries and the phone buzzes twice.
func TestEvictionSkipsTheInFlightItem(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		opts := testOpts(dir)
		opts.CapPerChannel = 1

		release := make(chan struct{})
		started := make(chan struct{}, 2)
		fa := &fakeAdapter{fn: func(notify.Notification) error {
			started <- struct{}{}
			<-release
			return nil
		}}
		w, reg := newTestWorker(t, dir, fa, opts)

		outA := reg.Add("r_a", []string{"ch"})
		if err := w.enqueue(note("r_a"), false); err != nil {
			t.Fatal(err)
		}
		run(t, w)
		<-started // r_a is now inside Send, with its spool file still on disk

		// A second message arrives with the spool at cap.
		if err := w.enqueue(note("r_b"), false); err != nil {
			t.Fatal(err)
		}
		close(release)

		select {
		case o := <-outA:
			if o.Status != "ok" {
				t.Errorf("in-flight message settled as %q, want ok", o.Status)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("no outcome for the in-flight message")
		}
		for _, r := range readLog(t, dir) {
			if r.RequestID == "r_a" && r.Outcome == "dropped: evicted" {
				t.Error("the in-flight message was evicted mid-delivery")
			}
		}
	})
}

// "Retry-After: 0" and dates already in the past both parse to "now". Without
// a floor the worker re-fires at DrainPace against the server that just
// throttled it.
func TestRateLimitedFloorsAnImmediateRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		fa := &fakeAdapter{fn: func(notify.Notification) error {
			return adapter.RateLimited(time.Now(), "429")
		}}
		w, _ := newTestWorker(t, dir, fa, testOpts(dir))
		run(t, w)

		_ = w.enqueue(note("r_rl"), false)
		time.Sleep(300 * time.Millisecond) // ~300 DrainPace ticks

		fa.mu.Lock()
		calls := len(fa.calls)
		fa.mu.Unlock()
		if calls != 1 {
			t.Errorf("adapter called %d times; a non-positive Retry-After must still back off", calls)
		}
		names, _ := w.sp.list()
		if len(names) != 1 {
			t.Fatalf("spool = %v, want the message still queued", names)
		}
		it, _ := w.sp.load(names[0])
		if !it.NotBefore.After(time.Now().Add(20 * time.Second)) {
			t.Errorf("notBefore = %v, want the 30s floor applied", it.NotBefore)
		}
	})
}

// The TTL is flat: a test send that can't be delivered must age out like any
// other message rather than occupying a spool slot indefinitely.
func TestTestSendsExpireLikeAnythingElse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		opts := testOpts(dir)
		opts.TTL = 50 * time.Millisecond
		fa := &fakeAdapter{fn: func(notify.Notification) error { return adapter.Retryable("still down") }}
		w, _ := newTestWorker(t, dir, fa, opts)

		it := &Item{
			Notification: note("r_test"), Channel: "ch", Test: true,
			EnqueuedAt: time.Now().Add(-time.Hour), NotBefore: time.Now().Add(-time.Hour),
		}
		if _, err := w.sp.put(it); err != nil {
			t.Fatal(err)
		}
		run(t, w)
		time.Sleep(300 * time.Millisecond)

		if cnt, _ := w.sp.count(); cnt != 0 {
			t.Error("an expired test send must be dropped, not kept forever")
		}
	})
}

// A corrupt file is deleted (with its log line, recovered from the filename);
// a file that merely won't read right now is left alone. Under fd exhaustion
// the old code deleted an entire backlog in one scan.
func TestUnreadableSpoolItemSurvivesButCorruptOneDrops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		w, _ := newTestWorker(t, dir, &fakeAdapter{}, testOpts(dir))
		spoolDir := filepath.Join(dir, "ch")

		corrupt := "1-00000000000000000001-r_corrupt.json"
		if err := os.WriteFile(filepath.Join(spoolDir, corrupt), []byte("{not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		unreadable := "1-00000000000000000002-r_locked.json"
		if err := os.WriteFile(filepath.Join(spoolDir, unreadable), []byte(`{"channel":"ch"}`), 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(filepath.Join(spoolDir, unreadable), 0o600) })

		run(t, w)
		time.Sleep(200 * time.Millisecond)

		if _, err := os.Stat(filepath.Join(spoolDir, corrupt)); !os.IsNotExist(err) {
			t.Error("a corrupt item should be dropped")
		}
		var logged bool
		for _, r := range readLog(t, dir) {
			if r.RequestID == "r_corrupt" && r.Outcome == "dropped: corrupt" {
				logged = true
			}
		}
		if !logged {
			t.Error("a corrupt drop still needs its terminal log line (id recovered from the filename)")
		}
		if os.Geteuid() == 0 {
			return // root ignores file permissions
		}
		if _, err := os.Stat(filepath.Join(spoolDir, unreadable)); err != nil {
			t.Error("a transient read failure must leave the message queued, not delete it")
		}
	})
}

// Delivered, but the spool file wouldn't unlink: the send must not repeat
// every DrainPace until someone restarts the process.
func TestDeliveredItemThatCannotBeRemovedIsNotResent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		w, reg := newTestWorker(t, dir, &fakeAdapter{}, testOpts(dir))
		spoolDir := filepath.Join(dir, "ch")

		outcomes := reg.Add("r_stuck", []string{"ch"})
		if err := w.enqueue(note("r_stuck"), false); err != nil {
			t.Fatal(err)
		}
		// Read+execute only: the file can be read and written, but not unlinked.
		if err := os.Chmod(spoolDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(spoolDir, 0o700) })

		run(t, w)
		select {
		case o := <-outcomes:
			if !o.OK {
				t.Fatalf("outcome = %+v, want ok (the send really happened)", o)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("no outcome")
		}
		time.Sleep(300 * time.Millisecond) // ~300 DrainPace ticks

		fa := w.adapter.Load().a.(*fakeAdapter)
		fa.mu.Lock()
		calls := len(fa.calls)
		fa.mu.Unlock()
		if calls != 1 {
			t.Errorf("adapter called %d times; an un-removable delivered item must not be re-sent", calls)
		}
	})
}

// The engine disowns a worker before its sweeps claim anything, so an item that
// vanished from under this worker has already been reported by one of them —
// settling it again puts two contradictory terminal lines under one request id.
func TestAnAlreadyClaimedItemIsNotSettledTwice(t *testing.T) {
	dir := t.TempDir()
	w, _ := newTestWorker(t, dir, &fakeAdapter{}, testOpts(dir))

	if err := w.enqueue(note("r_raced"), false); err != nil {
		t.Fatal(err)
	}
	names, err := w.sp.list()
	if err != nil || len(names) != 1 {
		t.Fatalf("list = %v, %v", names, err)
	}

	// Another settler gets there first: the disabled-channel reaper, or the purge
	// of a channel that left the config. It owns the terminal line.
	w.disown()
	claimed, err := w.sp.claim(names[0])
	if err != nil || !claimed {
		t.Fatalf("claim = %v, %v", claimed, err)
	}

	it := &Item{Notification: note("r_raced")}
	w.finishItem(names[0], it, Outcome{Channel: "ch", Status: "ok", OK: true}, "ok")
	if len(w.stuck) != 0 {
		t.Error("the item is remembered, though it is somebody else's")
	}
	for _, r := range readLog(t, dir) {
		if r.RequestID == "r_raced" && r.Kind == "terminal" {
			t.Errorf("the worker settled an item it did not claim: %+v", r)
		}
	}
}

// A temp file from a failed write is invisible to list(), which filters on
// .json, so nothing else would ever clean it up.
func TestSpoolTempFileIsCleanedUpWhenTheRenameFails(t *testing.T) {
	dir := t.TempDir()
	spoolDir := filepath.Join(dir, "ch")
	sp, err := newSpool(spoolDir)
	if err != nil {
		t.Fatal(err)
	}

	stamp := time.Now().UTC()
	it := &Item{Notification: note("r_blocked"), Channel: "ch", EnqueuedAt: stamp, NotBefore: stamp}
	// A file cannot be renamed over a directory, which forces the failure path
	// with the temp file already written and synced.
	blocker := filepath.Join(spoolDir, fileName(it))
	if err := os.Mkdir(blocker, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blocker, "occupied"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := sp.put(it); err == nil {
		t.Fatal("put should have failed: the destination is a non-empty directory")
	}
	entries, err := os.ReadDir(spoolDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("a failed write left %s behind", e.Name())
		}
	}
}

// The sweep is the only thing that applies the corrupt rule to a parked
// channel: the worker that would have is stopped, which is why the sweep
// exists. Skipping a corrupt file leaves it queued forever with its 202 never
// settled — while a file that merely won't read right now must still survive.
func TestCorruptItemInADisabledChannelIsSettled(t *testing.T) {
	dir := t.TempDir()
	e, _ := newTestEngine(t, dir)

	if err := e.SetChannels([]ChannelRuntime{{ID: "ch", Enabled: true, Adapter: &fakeAdapter{}}}); err != nil {
		t.Fatal(err)
	}
	if err := e.SetChannels([]ChannelRuntime{{ID: "ch", Enabled: false}}); err != nil {
		t.Fatal(err)
	}
	spoolDir := filepath.Join(dir, "spool", "ch")

	corrupt := "1-00000000000000000001-r_rotten.json"
	if err := os.WriteFile(filepath.Join(spoolDir, corrupt), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	unreadable := "1-00000000000000000002-r_locked.json"
	if err := os.WriteFile(filepath.Join(spoolDir, unreadable), []byte(`{"channel":"ch"}`), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(spoolDir, unreadable), 0o600) })

	e.reapDisabled()

	if _, err := os.Stat(filepath.Join(spoolDir, corrupt)); !os.IsNotExist(err) {
		t.Error("a corrupt item in a parked spool should be dropped")
	}
	var settled bool
	for _, r := range readLog(t, dir) {
		if r.RequestID == "r_rotten" && r.Outcome == "dropped: corrupt" {
			settled = true
		}
	}
	if !settled {
		t.Error("the drop needs its terminal log line — that's where the 202 gets settled")
	}
	if os.Geteuid() == 0 {
		return // root ignores file permissions
	}
	if _, err := os.Stat(filepath.Join(spoolDir, unreadable)); err != nil {
		t.Error("a transient read failure must leave the message queued, not delete it")
	}
}

func newTestEngine(t *testing.T, dir string) (*Engine, *Registry) {
	t.Helper()
	return newTestEngineWith(t, testOpts(filepath.Join(dir, "spool")), testLogger(t, dir))
}

func newTestEngineWith(t *testing.T, opts Options, log *dlog.Logger) (*Engine, *Registry) {
	t.Helper()
	reg := NewRegistry()
	e := NewEngine(context.Background(), opts, reg, log, metrics.New())
	// Not only stopped but gone: a worker still writing a retry would race the
	// removal of the test's directory.
	t.Cleanup(func() { e.Shutdown(5 * time.Second) })
	return e, reg
}

// Disabling a channel pauses it and keeps the spool; removing it entirely
// settles the backlog and cleans up. Without the second half those messages
// sit on disk forever, frozen at "queued" in the log.
func TestDisabledKeepsSpoolButRemovedIsPurged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		e, _ := newTestEngine(t, dir)
		fa := &fakeAdapter{fn: func(notify.Notification) error { return adapter.Retryable("down") }}

		if err := e.SetChannels([]ChannelRuntime{{ID: "ch", Enabled: true, Adapter: fa}}); err != nil {
			t.Fatal(err)
		}
		if err := e.Enqueue(note("r_gone"), "ch", false); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond) // let the attempt fail and re-spool

		chDir := filepath.Join(dir, "spool", "ch")
		if err := e.SetChannels([]ChannelRuntime{{ID: "ch", Enabled: false}}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(chDir); err != nil {
			t.Fatal("disabling a channel must not purge its spool — that's a pause, not a purge")
		}

		if err := e.SetChannels([]ChannelRuntime{{ID: "other", Enabled: false}}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(chDir); !os.IsNotExist(err) {
			t.Error("a removed channel's spool dir should be cleaned up")
		}
		var settled bool
		for _, r := range readLog(t, dir) {
			if r.RequestID == "r_gone" && r.Outcome == "dropped: channel removed" {
				settled = true
			}
		}
		if !settled {
			t.Error("a removed channel's backlog must be settled in the log, not abandoned")
		}
	})
}

// Disabling stops the worker that would otherwise apply the TTL, so without a
// sweep a parked channel's backlog outlives its TTL on disk: no terminal log
// line, and every 202 it holds stays unsettled forever.
func TestDisabledChannelBacklogStillExpires(t *testing.T) {
	dir := t.TempDir()
	e, _ := newTestEngine(t, dir)

	if err := e.SetChannels([]ChannelRuntime{{ID: "ch", Enabled: true, Adapter: &fakeAdapter{}}}); err != nil {
		t.Fatal(err)
	}
	if err := e.SetChannels([]ChannelRuntime{{ID: "ch", Enabled: false}}); err != nil {
		t.Fatal(err)
	}

	sp := &spool{dir: filepath.Join(dir, "spool", "ch")}
	stale := time.Now().Add(-2 * time.Hour) // testOpts TTL is 1h
	if _, err := sp.put(&Item{Notification: note("r_parked"), Channel: "ch", EnqueuedAt: stale, NotBefore: stale}); err != nil {
		t.Fatal(err)
	}

	e.reapDisabled()

	if cnt, _ := sp.count(); cnt != 0 {
		t.Error("a parked channel's expired backlog must be dropped, not held past its TTL")
	}
	var settled bool
	for _, r := range readLog(t, dir) {
		if r.RequestID == "r_parked" && r.Outcome == "dropped: expired" {
			settled = true
		}
	}
	if !settled {
		t.Error("the drop needs its terminal log line — that's where the 202 gets settled")
	}
}

// A delivery that lands in the shutdown window has already unlinked its spool
// file by the time it writes its terminal line. Exiting without waiting loses
// that outcome from the log with nothing left on disk to re-settle at boot.
//
// The signal context is cancelled first, as main does: that alone must not reach
// the attempt, whose upstream may already have the message.
func TestShutdownWaitsForInFlightDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		ctx, signalled := context.WithCancel(context.Background())
		defer signalled()
		e := NewEngine(ctx, testOpts(filepath.Join(dir, "spool")), NewRegistry(), testLogger(t, dir), metrics.New())
		fa := newHeldAdapter(nil)
		startHeldSend(t, e, fa, "r_late")

		signalled()
		done := async(func() { e.Shutdown(2 * time.Second) })
		select {
		case <-done:
			t.Fatal("Shutdown returned while a delivery was still in flight")
		case <-time.After(100 * time.Millisecond):
		}

		close(fa.release)
		waitFor(t, done, "Shutdown never returned")
		wantOutcomes(t, dir, "r_late", "ok")
		if n := queued(t, dir, "ch"); n != 0 {
			t.Errorf("%d messages still spooled: the next start would deliver it again", n)
		}
	})
}

// A channel id is joined straight into a spool path. `".."` aimed a worker's
// spool at the process working directory, whose config files the drain scan
// then read as zero-valued, long-expired items and deleted.
func TestEngineRefusesUnsafeChannelIDs(t *testing.T) {
	dir := t.TempDir()
	e, _ := newTestEngine(t, dir)
	for _, id := range []string{"..", ".", "a/b", ""} {
		if err := e.SetChannels([]ChannelRuntime{{ID: id, Enabled: true, Adapter: &fakeAdapter{}}}); err == nil {
			t.Errorf("channel id %q was accepted as a spool directory name", id)
		}
		if err := e.Enqueue(note("r_x"), id, false); err == nil {
			t.Errorf("enqueue to channel id %q must fail loudly", id)
		}
	}
}

// A spool that won't initialise (disk full, wrong ownership after a deploy)
// used to leave the channel dead until channels.toml next changed, 502-ing
// and dropping every notification in the meantime.
func TestEnqueueRetriesFailedSpoolInit(t *testing.T) {
	dir := t.TempDir()
	spoolRoot := filepath.Join(dir, "spool")
	if err := os.MkdirAll(spoolRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	// A regular file sitting where the channel's spool dir needs to be.
	blocker := filepath.Join(spoolRoot, "ch")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	e, _ := newTestEngine(t, dir)
	ch := ChannelRuntime{ID: "ch", Enabled: true, Adapter: &fakeAdapter{}}
	if err := e.SetChannels([]ChannelRuntime{ch}); err == nil {
		t.Fatal("a spool that won't initialise must be reported, not swallowed")
	}
	if err := e.Enqueue(note("r_1"), "ch", false); err == nil {
		t.Error("with no worker the enqueue must fail loudly")
	}

	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if err := e.Enqueue(note("r_2"), "ch", false); err != nil {
		t.Errorf("Enqueue must retry the spool init once the disk recovers: %v", err)
	}
}

// Removing a channel while its worker is live must not race: stop() used to
// read a cancel func the worker's own goroutine was still writing.
func TestSetChannelsStopsWorkerImmediately(t *testing.T) {
	dir := t.TempDir()
	e, _ := newTestEngine(t, dir)
	ch := ChannelRuntime{ID: "ch", Enabled: true, Adapter: &fakeAdapter{}}
	for i := 0; i < 20; i++ {
		if err := e.SetChannels([]ChannelRuntime{ch}); err != nil {
			t.Fatal(err)
		}
		if err := e.SetChannels(nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.Enqueue(note("r_x"), "ch", false); !errors.Is(err, ErrNoWorker) {
		t.Errorf("enqueue after removal = %v, want ErrNoWorker", err)
	}
}

func outcomeOf(t *testing.T, dir, reqID string) string {
	t.Helper()
	for _, r := range readLog(t, dir) {
		if r.Kind == "terminal" && r.RequestID == reqID {
			return r.Outcome
		}
	}
	return ""
}

func spoolItem(t *testing.T, dir, channel, reqID string, age time.Duration) *spool {
	t.Helper()
	sp, err := newSpool(filepath.Join(dir, "spool", channel))
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-age)
	if _, err := sp.put(&Item{Notification: note(reqID), Channel: channel, EnqueuedAt: at, NotBefore: at}); err != nil {
		t.Fatal(err)
	}
	return sp
}

// An empty channels.toml at startup makes every spool on disk an orphan, and
// used to settle and delete the lot before anyone could put the file back.
func TestEmptyChannelSetKeepsTheBacklog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		kept := spoolItem(t, dir, "back", "r_back", time.Minute)
		spoolItem(t, dir, "gone", "r_gone", time.Minute)
		spoolItem(t, dir, "gone", "r_stale", 2*time.Hour) // testOpts TTL is 1h
		e, _ := newTestEngine(t, dir)

		if err := e.SetChannels(nil); err != nil {
			t.Fatal(err)
		}
		if recs := readLog(t, dir); len(recs) != 0 {
			t.Fatalf("an empty channel set settled messages: %+v", recs)
		}

		// Kept is not kept for ever: the TTL still applies with no channel to own it.
		e.reapDisabled()
		if got := outcomeOf(t, dir, "r_stale"); got != "dropped: expired" {
			t.Errorf("expired message settled as %q, want dropped: expired", got)
		}
		if n := len(readLog(t, dir)); n != 1 {
			t.Errorf("the sweep settled %d messages, want only the expired one", n)
		}

		// The first real set decides the rest.
		fa := &fakeAdapter{}
		if err := e.SetChannels([]ChannelRuntime{{ID: "back", Enabled: true, Adapter: fa}}); err != nil {
			t.Fatal(err)
		}
		if got := outcomeOf(t, dir, "r_gone"); got != "dropped: channel removed" {
			t.Errorf("message for a removed channel settled as %q", got)
		}
		if _, err := os.Stat(filepath.Join(dir, "spool", "gone")); !os.IsNotExist(err) {
			t.Error("the removed channel's spool dir should be cleaned up")
		}
		for deadline := time.Now().Add(5 * time.Second); outcomeOf(t, dir, "r_back") == ""; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the message for the restored channel was never delivered")
			}
		}
		if got := outcomeOf(t, dir, "r_back"); got != "ok" {
			t.Errorf("message for the restored channel settled as %q, want ok", got)
		}
		if n, _ := kept.count(); n != 0 {
			t.Errorf("%d messages left in the restored channel's spool", n)
		}
	})
}

// A purge can fail part-way, leaving messages under an id nothing configures
// while other channels carry on.
func TestLeftoverSpoolExpiresAlongsideLiveChannels(t *testing.T) {
	dir := t.TempDir()
	e, _ := newTestEngine(t, dir)
	if err := e.SetChannels([]ChannelRuntime{{ID: "live", Enabled: true, Adapter: &fakeAdapter{}}}); err != nil {
		t.Fatal(err)
	}
	spoolItem(t, dir, "left", "r_old", 2*time.Hour)
	sp := spoolItem(t, dir, "left", "r_new", time.Minute)

	e.reapDisabled()
	if got := outcomeOf(t, dir, "r_old"); got != "dropped: expired" {
		t.Errorf("leftover message settled as %q, want dropped: expired", got)
	}
	if n, _ := sp.count(); n != 1 {
		t.Errorf("%d leftover messages remain, want the unexpired one", n)
	}
}

// A send accepted just as the set empties lands after the spool scan. It is part
// of the backlog that is being kept, not a stray to clean up.
func TestEnqueueRacingAnEmptySetIsKept(t *testing.T) {
	dir := t.TempDir()
	e, _ := newTestEngine(t, dir)
	fa := &fakeAdapter{fn: func(notify.Notification) error { return adapter.Retryable("down") }}
	if err := e.SetChannels([]ChannelRuntime{{ID: "ch", Enabled: true, Adapter: fa}}); err != nil {
		t.Fatal(err)
	}
	// The state Enqueue finds when SetChannels(nil) runs between its two looks.
	e.mu.Lock()
	e.wanted = map[string]ChannelRuntime{}
	e.mu.Unlock()

	if err := e.Enqueue(note("r_race"), "ch", false); err != nil {
		t.Fatal(err)
	}
	if got := outcomeOf(t, dir, "r_race"); got != "" {
		t.Errorf("message settled as %q, want it still queued", got)
	}
}

// Whatever stopped the worker, what the upstream said about the send it was on
// is still what happened to the message.
func TestVerdictAfterStopIsRecorded(t *testing.T) {
	parked := []ChannelRuntime{{ID: "ch", Enabled: false}}
	removed := []ChannelRuntime{{ID: "other", Enabled: false}}
	stops := map[string]func(e *Engine){
		"shutdown": func(e *Engine) { e.Shutdown(5 * time.Second) },
		"disabled": func(e *Engine) { _ = e.SetChannels(parked) },
		"removed":  func(e *Engine) { _ = e.SetChannels(removed) },
	}
	for name, tc := range map[string]struct {
		verdict  func() error
		outcome  string // "" when the message is to be tried again
		earliest time.Duration
	}{
		"delivered":    {func() error { return nil }, "ok", 0},
		"permanent":    {func() error { return adapter.Permanent("bad topic") }, "failed: bad topic", 0},
		"retryable":    {func() error { return adapter.Retryable("gateway 503") }, "", 25 * time.Second},
		"rate limited": {func() error { return adapter.RateLimited(time.Now().Add(10*time.Minute), "slow down") }, "", 9 * time.Minute},
	} {
		for how, stop := range stops {
			t.Run(name+"/"+how, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					dir := t.TempDir()
					e, _ := newTestEngine(t, dir)
					fa := newHeldAdapter(tc.verdict())
					startHeldSend(t, e, fa, "r_1")
					w := e.workers["ch"]
					done := async(func() { stop(e) })
					waitUntil(t, e, "the stop", func() bool { return w.ctx.Err() != nil })
					close(fa.release)
					waitFor(t, done, "the stop never finished")

					switch {
					case tc.outcome != "":
						wantOutcomes(t, dir, "r_1", tc.outcome)
					case how == "removed":
						// Nobody is left to try again, so the purge settles it.
						wantOutcomes(t, dir, "r_1", "dropped: channel removed")
					default:
						wantOutcomes(t, dir, "r_1")
						sp := &spool{dir: filepath.Join(dir, "spool", "ch")}
						names, _ := sp.list()
						if len(names) != 1 {
							t.Fatalf("%d messages spooled, want the one to try again", len(names))
						}
						it, err := sp.load(names[0])
						if err != nil {
							t.Fatal(err)
						}
						if it.Attempts != 1 || time.Until(it.NotBefore) < tc.earliest {
							t.Errorf("attempts = %d, not before %v from now; the next worker would press on regardless", it.Attempts, time.Until(it.NotBefore))
						}
						return
					}
					if n := queued(t, dir, "ch"); n != 0 {
						t.Errorf("%d messages still spooled after a terminal outcome", n)
					}
				})
			})
		}
	}
}

// A send that outlasts the allowance is cut off with nothing learnt about it, so
// the next start has to find the message exactly as it was.
func TestShutdownCutsOffASendThatOutlastsIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		e, _ := newTestEngine(t, dir)
		fa := newHeldAdapter(nil)
		opts := testOpts("")
		startHeldSend(t, e, fa, "r_hung")

		start := time.Now()
		waitFor(t, async(func() { e.Shutdown(50 * time.Millisecond) }), "Shutdown never returned")
		if took := time.Since(start); took >= opts.AttemptTimeout {
			t.Errorf("Shutdown took %v, so it waited for the attempt's own timeout", took)
		}
		wantOutcomes(t, dir, "r_hung")
		sp := &spool{dir: filepath.Join(dir, "spool", "ch")}
		names, _ := sp.list()
		if len(names) != 1 {
			t.Fatalf("%d messages spooled, want the one that was cut off", len(names))
		}
		if it, err := sp.load(names[0]); err != nil || it.Attempts != 0 || it.NotBefore.After(time.Now()) {
			t.Errorf("item = %+v, %v; want it untouched", it, err)
		}
	})
}

func TestNothingIsSentAfterShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		e, _ := newTestEngine(t, dir)
		fa := newHeldAdapter(nil)
		startHeldSend(t, e, fa, "r_first")
		if err := e.Enqueue(note("r_waiting"), "ch", false); err != nil {
			t.Fatal(err)
		}
		done := async(func() { e.Shutdown(5 * time.Second) })
		waitUntil(t, e, "the shutdown", func() bool { return e.closing })
		if err := e.Enqueue(note("r_during"), "ch", false); err != nil {
			t.Errorf("a message arriving during shutdown was refused: %v", err)
		}
		close(fa.release)
		waitFor(t, done, "Shutdown never returned")
		if err := e.Enqueue(note("r_after"), "ch", false); err != nil {
			t.Errorf("a message arriving after the drain was refused: %v", err)
		}

		time.Sleep(100 * time.Millisecond) // drain pace is 1ms
		if got := fa.sent(); len(got) != 1 {
			t.Errorf("sent %v, want nothing after r_first", got)
		}
		if n := queued(t, dir, "ch"); n != 3 {
			t.Errorf("%d messages spooled for the next start, want 3", n)
		}
	})
}

// The signal can arrive while a reload is still waiting on a disabled channel's
// last send. That worker has left the running set by then.
func TestShutdownWaitsForASendOnADisabledChannel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		e, _ := newTestEngine(t, dir)
		fa := newHeldAdapter(nil)
		startHeldSend(t, e, fa, "r_1")
		reload := async(func() { _ = e.SetChannels([]ChannelRuntime{{ID: "ch", Enabled: false}}) })
		waitUntil(t, e, "the disable", func() bool { return e.retiring["ch"] != nil })

		done := async(func() { e.Shutdown(5 * time.Second) })
		select {
		case <-done:
			t.Fatal("Shutdown returned while the disabled channel was still sending")
		case <-time.After(100 * time.Millisecond):
		}
		close(fa.release)
		waitFor(t, done, "Shutdown never returned")
		waitFor(t, reload, "SetChannels never returned")
		wantOutcomes(t, dir, "r_1", "ok")
	})
}

// The sweep of disabled channels would otherwise see the file of a send that is
// still going out, find it past its TTL and report it dropped.
func TestSweepLeavesASendThatIsFinishing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		e, _ := newTestEngine(t, dir)
		fa := newHeldAdapter(nil)
		startHeldSend(t, e, fa, "r_1")

		// Age the message past its TTL while it is being sent.
		sp := &spool{dir: filepath.Join(dir, "spool", "ch")}
		names, err := sp.list()
		if err != nil || len(names) != 1 {
			t.Fatalf("spool holds %v (%v), want one message", names, err)
		}
		it, err := sp.load(names[0])
		if err != nil {
			t.Fatal(err)
		}
		it.EnqueuedAt = it.EnqueuedAt.Add(-2 * time.Hour)
		if err := sp.rewrite(names[0], it); err != nil {
			t.Fatal(err)
		}

		reload := async(func() { _ = e.SetChannels([]ChannelRuntime{{ID: "ch", Enabled: false}}) })
		waitUntil(t, e, "the disable", func() bool { return e.retiring["ch"] != nil })
		e.reapDisabled()
		close(fa.release)
		waitFor(t, reload, "SetChannels never returned")
		wantOutcomes(t, dir, "r_1", "ok")
	})
}

// Shutdown can land while the engine is clearing out a spool on its own account,
// at any point in it. The hub closes the delivery log next, so from then on
// nothing may be taken off disk: there would be no record of where it went.
func TestShutdownNeverLosesAMessageBeingCleared(t *testing.T) {
	const n = 60
	removed := []ChannelRuntime{{ID: "other", Enabled: false}}
	for name, tc := range map[string]struct {
		age  time.Duration
		held bool // a last send keeps the removal waiting when the stop arrives
		run  func(e *Engine)
	}{
		"removal waiting on a send": {time.Minute, true, func(e *Engine) { _ = e.SetChannels(removed) }},
		"removal under way":         {time.Minute, false, func(e *Engine) { _ = e.SetChannels(removed) }},
		"sweep under way":           {2 * time.Hour, false, func(e *Engine) { e.reapDisabled() }},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				log := testLogger(t, dir)
				e, _ := newTestEngineWith(t, testOpts(filepath.Join(dir, "spool")), log)
				fa := newHeldAdapter(nil)
				if tc.held {
					startHeldSend(t, e, fa, "r_held")
				}
				for i := range n {
					spoolItem(t, dir, "ch", fmt.Sprintf("r_%02d", i), tc.age)
				}

				clearing := async(func() { tc.run(e) })
				if tc.held {
					waitUntil(t, e, "the removal", func() bool { return e.retiring["ch"] != nil })
					close(fa.release)
				} else {
					// Without a sleep: simulated time would let the clearing finish first.
					for over := false; len(readLog(t, dir)) == 0; {
						if over {
							t.Fatal("nothing was ever cleared")
						}
						select {
						case <-clearing:
							over = true
						default:
						}
					}
				}
				e.Shutdown(5 * time.Second)
				log.Close()
				waitFor(t, clearing, "the clearing never finished")

				logged := 0
				for _, r := range readLog(t, dir) {
					if r.RequestID != "r_held" {
						logged++
					}
				}
				if left := queued(t, dir, "ch"); left+logged != n {
					t.Errorf("%d messages on disk and %d in the log, of %d: the rest left no trace", left, logged, n)
				}
			})
		})
	}
}

// A request can pick a channel's worker just before the channel is removed, and
// write its message just after. Clearing that message up must not take the one
// still being sent with it.
func TestEnqueueRacingARemovalSparesTheSendInFlight(t *testing.T) {
	dir := t.TempDir()
	e, _ := newTestEngine(t, dir)
	fa := newHeldAdapter(nil)
	startHeldSend(t, e, fa, "r_sending")
	w := e.workers["ch"]

	w.mu.Lock() // holds the request between choosing the worker and writing
	enqueued := async(func() { _ = e.Enqueue(note("r_race"), "ch", false) })
	time.Sleep(200 * time.Millisecond) // nothing shows that it has got that far
	removal := async(func() { _ = e.SetChannels([]ChannelRuntime{{ID: "other", Enabled: false}}) })
	waitUntil(t, e, "the removal", func() bool { return e.retiring["ch"] != nil })
	w.mu.Unlock()
	waitFor(t, enqueued, "Enqueue never returned")

	close(fa.release)
	waitFor(t, removal, "SetChannels never returned")
	wantOutcomes(t, dir, "r_sending", "ok")
	wantOutcomes(t, dir, "r_race", "dropped: channel removed")
}

// The same request can find its channel removed and then, before it has cleared
// anything, put back. The spool belongs to someone again.
func TestPurgeSparesAChannelThatIsBack(t *testing.T) {
	down := &fakeAdapter{fn: func(notify.Notification) error { return adapter.Retryable("down") }}
	for name, back := range map[string]ChannelRuntime{
		"enabled":  {ID: "ch", Enabled: true, Adapter: down},
		"disabled": {ID: "ch", Enabled: false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			spoolItem(t, dir, "ch", "r_1", time.Minute)
			e, _ := newTestEngine(t, dir)
			if err := e.SetChannels([]ChannelRuntime{back}); err != nil {
				t.Fatal(err)
			}
			e.purgeSpool("ch")
			wantOutcomes(t, dir, "r_1")
			if n := queued(t, dir, "ch"); n != 1 {
				t.Errorf("%d messages queued, want the one that was waiting", n)
			}
		})
		t.Run(name+" with nothing queued", func(t *testing.T) {
			dir := t.TempDir()
			sp, err := newSpool(filepath.Join(dir, "spool", "ch"))
			if err != nil {
				t.Fatal(err)
			}
			e, _ := newTestEngine(t, dir)
			if err := e.SetChannels([]ChannelRuntime{back}); err != nil {
				t.Fatal(err)
			}
			e.purgeSpool("ch")
			if _, err := os.Stat(sp.dir); err != nil {
				t.Errorf("the channel's spool dir was taken away, so its next alert is refused: %v", err)
			}
		})
	}
}

// Config reloads go on while the hub drains, for the sake of revoked keys.
func TestReloadDuringShutdownOnlyAffectsWhereAlertsQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		e, _ := newTestEngine(t, dir)
		held, added := newHeldAdapter(nil), &fakeAdapter{}
		startHeldSend(t, e, held, "r_sending")
		spoolItem(t, dir, "ch", "r_waiting", time.Minute)
		stopped := async(func() { e.Shutdown(5 * time.Second) })
		waitUntil(t, e, "the shutdown", func() bool { return e.closing })

		reload := async(func() { _ = e.SetChannels([]ChannelRuntime{{ID: "new", Enabled: true, Adapter: added}}) })
		waitFor(t, reload, "the reload waited for the drain")
		if err := e.Enqueue(note("r_new"), "new", false); err != nil {
			t.Errorf("an alert for a channel added while stopping was refused: %v", err)
		}
		close(held.release)
		waitFor(t, stopped, "Shutdown never returned")
		time.Sleep(50 * time.Millisecond)

		wantOutcomes(t, dir, "r_sending", "ok")
		wantOutcomes(t, dir, "r_waiting")
		wantOutcomes(t, dir, "r_new")
		if a, b := queued(t, dir, "ch"), queued(t, dir, "new"); a != 1 || b != 1 {
			t.Errorf("%d and %d messages left for the next start, want 1 and 1", a, b)
		}
	})
}

// Such a worker is nobody's to wait for, so it must not touch the spool at all.
func TestWorkerStartedAfterShutdownClaimsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		e, _ := newTestEngine(t, dir)
		e.Shutdown(time.Second)
		sp := spoolItem(t, dir, "ch", "r_old", 2*time.Hour)
		if err := os.WriteFile(filepath.Join(sp.dir, "1-00000000000000000001-r_rotten.json"), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := e.SetChannels([]ChannelRuntime{{ID: "ch", Enabled: true, Adapter: &fakeAdapter{}}}); err != nil {
			t.Fatal(err)
		}
		if err := e.Enqueue(note("r_1"), "ch", false); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
		if n := queued(t, dir, "ch"); n != 3 || len(readLog(t, dir)) != 0 {
			t.Errorf("%d messages queued, log %+v; want 3 and nothing", n, readLog(t, dir))
		}
	})
}

// A request can still be holding the worker of a channel that has since been
// disabled and enabled again. That worker does not know what its successor is
// sending, so it is in no position to choose what to evict.
func TestStoppedWorkerDoesNotEvict(t *testing.T) {
	newEngine := func(t *testing.T, dir string, limit int) *Engine {
		opts := testOpts(filepath.Join(dir, "spool"))
		opts.CapPerChannel = limit
		e, _ := newTestEngineWith(t, opts, testLogger(t, dir))
		return e
	}

	for name, tc := range map[string]struct {
		verdict  error
		outcomes []string
	}{
		"successor delivers": {nil, []string{"ok"}},
		"successor retries":  {adapter.Retryable("gateway 503"), nil},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				e := newEngine(t, dir, 1)
				fa := newHeldAdapter(tc.verdict)
				if err := e.SetChannels([]ChannelRuntime{{ID: "ch", Enabled: true, Adapter: fa}}); err != nil {
					t.Fatal(err)
				}
				stale := e.workers["ch"]
				if err := e.SetChannels([]ChannelRuntime{{ID: "ch"}}); err != nil {
					t.Fatal(err)
				}
				startHeldSend(t, e, fa, "r_sending")
				if err := stale.enqueue(note("r_race"), false); err != nil {
					t.Fatal(err)
				}
				close(fa.release)
				for deadline := time.Now().Add(5 * time.Second); outcomeOf(t, dir, "r_race") == ""; time.Sleep(5 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatal("the racing message was never delivered")
					}
				}
				wantOutcomes(t, dir, "r_sending", tc.outcomes...)
				wantOutcomes(t, dir, "r_race", "ok")
			})
		})
	}

	// The delivery log closes soon after Shutdown, so an eviction could go
	// unrecorded.
	t.Run("after shutdown", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			e := newEngine(t, dir, 1)
			if err := e.SetChannels([]ChannelRuntime{{ID: "ch", Enabled: true, Adapter: &fakeAdapter{}}}); err != nil {
				t.Fatal(err)
			}
			e.Shutdown(time.Second)
			for _, id := range []string{"r_1", "r_2"} {
				if err := e.Enqueue(note(id), "ch", false); err != nil {
					t.Fatal(err)
				}
			}
			if n := queued(t, dir, "ch"); n != 2 || len(readLog(t, dir)) != 0 {
				t.Errorf("%d messages queued, log %+v; want 2 and nothing", n, readLog(t, dir))
			}
		})
	})
}

// next() can have picked an item just as the worker was stopped.
func TestStoppedWorkerStartsNoAttempt(t *testing.T) {
	dir := t.TempDir()
	fa := &fakeAdapter{}
	w, _ := newTestWorker(t, dir, fa, testOpts(dir))
	if err := w.enqueue(note("r_1"), false); err != nil {
		t.Fatal(err)
	}
	name, it, _ := w.next()
	if it == nil {
		t.Fatal("nothing was picked")
	}
	w.stop()
	w.process(name, it)
	if len(fa.calls) != 0 {
		t.Errorf("sent %v after the stop", fa.calls)
	}
	if n, _ := w.sp.count(); n != 1 {
		t.Errorf("%d messages spooled, want it left for the next worker", n)
	}
}

// Whoever took the file has settled the message, or is an operator who wanted it
// gone. Writing its new not-before would queue it all over again.
func TestRetryDoesNotBringBackAMessageThatIsGone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		e, _ := newTestEngine(t, dir)
		fa := newHeldAdapter(adapter.Retryable("gateway 503"))
		startHeldSend(t, e, fa, "r_1")
		sp := &spool{dir: filepath.Join(dir, "spool", "ch")}
		names, err := sp.list()
		if err != nil || len(names) != 1 {
			t.Fatalf("spool holds %v (%v), want one message", names, err)
		}
		if _, err := sp.claim(names[0]); err != nil {
			t.Fatal(err)
		}
		close(fa.release)
		e.Shutdown(5 * time.Second)
		if n := queued(t, dir, "ch"); n != 0 {
			t.Error("the message is queued again")
		}
	})
}
