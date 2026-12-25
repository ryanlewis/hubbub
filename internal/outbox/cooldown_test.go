package outbox

import (
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/ryanlewis/hubbub/internal/adapter"
	"github.com/ryanlewis/hubbub/internal/notify"
)

// limitedServers are upstreams that refuse everything for sending too much. Each
// returns the real adapter for it and the number of connections so far.
var limitedServers = map[string]func(t *testing.T) (adapter.Adapter, *atomic.Int32){
	"ntfy": func(t *testing.T) (adapter.Adapter, *atomic.Int32) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		t.Cleanup(srv.Close)
		return channel(t, "ntfy", fmt.Sprintf("server = %q\ntopic = \"t\"", srv.URL)), &hits
	},
	"email": func(t *testing.T) (adapter.Adapter, *atomic.Int32) {
		var hits atomic.Int32
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				hits.Add(1)
				fmt.Fprint(c, "421 4.7.0 too many messages\r\n")
				c.Close()
			}
		}()
		return channel(t, "smtp", fmt.Sprintf("host = \"127.0.0.1\"\nport = %d\ntls = \"none\"\nfrom = \"a@example.test\"\nto = [\"b@example.test\"]",
			ln.Addr().(*net.TCPAddr).Port)), &hits
	},
}

func channel(t *testing.T, kind, cfg string) adapter.Adapter {
	t.Helper()
	a, err := adapter.New(kind, "ch", func(v any) error {
		_, err := toml.Decode(cfg, v)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// workOff does what the worker would do now, until nothing is due.
func workOff(w *worker) {
	for {
		name, it, _ := w.next()
		if it == nil {
			return
		}
		w.process(name, it)
	}
}

func enqueueAll(t *testing.T, w *worker, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if err := w.enqueue(note(id), false); err != nil {
			t.Fatal(err)
		}
	}
}

// The limit is the server's, not the message's. Trying the rest only presses on it.
func TestRateLimitParksTheChannel(t *testing.T) {
	for name, server := range limitedServers {
		t.Run(name, func(t *testing.T) {
			a, hits := server(t)
			dir := t.TempDir()
			w, _ := newTestWorker(t, dir, a, testOpts(dir)) // worker NOT running
			enqueueAll(t, w, "r_1", "r_2", "r_3")
			workOff(w)
			if n := hits.Load(); n != 1 {
				t.Errorf("%d connections with a backlog, want 1", n)
			}
			enqueueAll(t, w, "r_4")
			if err := w.enqueue(note("r_test"), true); err != nil {
				t.Fatal(err)
			}
			workOff(w)
			if n := hits.Load(); n != 1 {
				t.Errorf("%d connections after new alerts, want 1", n)
			}
			workOff(restarted(t, w, a))
			if n := hits.Load(); n != 1 {
				t.Errorf("%d connections after a restart, want 1", n)
			}
			if n, _ := w.sp.count(); n != 5 {
				t.Errorf("%d messages queued, want all 5", n)
			}
		})
	}
}

func TestPlainFailureParksNothing(t *testing.T) {
	dir := t.TempDir()
	fa := &fakeAdapter{fn: func(notify.Notification) error { return adapter.Retryable("gateway 503") }}
	w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
	enqueueAll(t, w, "r_1", "r_2", "r_3")
	workOff(w)
	if len(fa.calls) != 3 {
		t.Errorf("tried %v, want all three", fa.calls)
	}
}

// pass lets d go by, on the clock as well.
func pass(t *testing.T, w *worker, d time.Duration) {
	t.Helper()
	passTime(w, d)
	clockForward(t, w, d)
}

// refusing is an upstream that answers 429 with a Retry-After to the messages in
// ids, and takes the rest.
func refusing(retryAfter time.Duration, ids ...string) *fakeAdapter {
	return &fakeAdapter{fn: func(n notify.Notification) error {
		if slices.Contains(ids, n.RequestID) {
			return adapter.RateLimited(time.Now().Add(retryAfter), "429")
		}
		return nil
	}}
}

func wantCalls(t *testing.T, fa *fakeAdapter, want ...string) {
	t.Helper()
	fa.mu.Lock()
	defer fa.mu.Unlock()
	if !slices.Equal(fa.calls, want) {
		t.Errorf("tried %v, want %v", fa.calls, want)
	}
}

func TestBacklogDrainsInOrderAfterAPark(t *testing.T) {
	dir := t.TempDir()
	fa := refusing(10*time.Minute, "r_1")
	w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
	enqueueAll(t, w, "r_1", "r_2", "r_3")
	workOff(w)
	pass(t, w, 9*time.Minute)
	workOff(w)
	wantCalls(t, fa, "r_1")
	pass(t, w, time.Minute)
	fa.fn = nil
	workOff(w)
	wantCalls(t, fa, "r_1", "r_1", "r_2", "r_3")
}

func TestSecondRateLimitIsAFullPark(t *testing.T) {
	dir := t.TempDir()
	fa := refusing(10*time.Minute, "r_1", "r_2")
	w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
	enqueueAll(t, w, "r_1", "r_2")
	workOff(w)
	pass(t, w, 10*time.Minute)
	workOff(w)
	wantCalls(t, fa, "r_1", "r_1")
	wantParkedFor(t, w, 10*time.Minute)
}

func TestMessagesExpireOnTimeInAPark(t *testing.T) {
	dir := t.TempDir()
	fa := refusing(40*time.Minute, "r_2")
	w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
	old := time.Now().Add(-w.opts.TTL + 10*time.Minute)
	enqueueAll(t, w, "r_2")
	workOff(w)
	if _, err := w.sp.put(&Item{Notification: note("r_1"), Channel: "ch", EnqueuedAt: old, NotBefore: old}); err != nil {
		t.Fatal(err)
	}
	pass(t, w, 9*time.Minute)
	workOff(w)
	wantOutcomes(t, dir, "r_1")
	pass(t, w, 2*time.Minute)
	workOff(w)
	wantOutcomes(t, dir, "r_1", "dropped: expired")
	wantCalls(t, fa, "r_2")
}

// wantParkedFor checks the park, give or take the time the test itself takes.
func wantParkedFor(t *testing.T, w *worker, d time.Duration) {
	t.Helper()
	w.next()
	if left := w.park.left(time.Now()); left > d || left < d-time.Minute/4 {
		t.Errorf("parked for another %v, want %v", left, d)
	}
}

func TestParkNeverOutlastsTheTTL(t *testing.T) {
	dir := t.TempDir()
	fa := refusing(24*time.Hour, "r_1")
	w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
	enqueueAll(t, w, "r_1")
	workOff(w)
	wantParkedFor(t, w, w.opts.TTL)
	wantParkedFor(t, restarted(t, w, fa), w.opts.TTL)
}

// The message that was refused is about to expire. The limit is not.
func TestParkOutlastsTheRefusedMessage(t *testing.T) {
	dir := t.TempDir()
	fa := refusing(40*time.Minute, "r_1")
	w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
	old := time.Now().Add(-w.opts.TTL + 5*time.Minute)
	if _, err := w.sp.put(&Item{Notification: note("r_1"), Channel: "ch", EnqueuedAt: old, NotBefore: old}); err != nil {
		t.Fatal(err)
	}
	enqueueAll(t, w, "r_2")
	workOff(w)
	wantParkedFor(t, restarted(t, w, fa), 40*time.Minute)
	pass(t, w, 10*time.Minute)
	workOff(w)
	wantOutcomes(t, dir, "r_1", "dropped: expired")
	wantCalls(t, fa, "r_1")
	wantParkedFor(t, w, 30*time.Minute)
}

func TestTheLaterOfTwoParksCountsAfterARestart(t *testing.T) {
	dir := t.TempDir()
	w, _ := newTestWorker(t, dir, &fakeAdapter{}, testOpts(dir)) // worker NOT running
	now := time.Now()
	for i, d := range []time.Duration{10 * time.Minute, 30 * time.Minute, 20 * time.Minute} {
		at := now.Add(time.Duration(i-10) * time.Minute)
		if _, err := w.sp.put(&Item{Notification: note(fmt.Sprintf("r_%d", i)), Channel: "ch", Attempts: 1,
			EnqueuedAt: at, NotBefore: now.Add(d), AttemptedAt: now, ParkedUntil: now.Add(d)}); err != nil {
			t.Fatal(err)
		}
	}
	wantParkedFor(t, w, 30*time.Minute)
}

func TestParkHoldsWhenItCannotBeStored(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	fa := refusing(10*time.Minute, "r_1")
	w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
	enqueueAll(t, w, "r_1", "r_2")
	if err := os.Chmod(w.sp.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(w.sp.dir, 0o700) })
	workOff(w)
	wantCalls(t, fa, "r_1")
	wantParkedFor(t, w, 10*time.Minute)
}

// Setting the clock moves a park no more than it does a single message's wait.
func TestParkAndTheClock(t *testing.T) {
	parkedWorker := func(t *testing.T) *worker {
		dir := t.TempDir()
		w, _ := newTestWorker(t, dir, refusing(20*time.Minute, "r_1"), testOpts(dir)) // worker NOT running
		enqueueAll(t, w, "r_1", "r_2")
		workOff(w)
		return w
	}
	t.Run("set back", func(t *testing.T) {
		w := parkedWorker(t)
		clockForward(t, w, -5*time.Hour)
		wantParkedFor(t, w, 20*time.Minute)
		wantParkedFor(t, restarted(t, w, &fakeAdapter{}), 20*time.Minute)
	})
	t.Run("set forward", func(t *testing.T) {
		w := parkedWorker(t)
		clockForward(t, w, 30*time.Minute)
		if _, it, _ := w.next(); it == nil {
			t.Error("still parked")
		}
	})
}

// A 5xx after a rate limit is no limit. Left in the file, the old one would park
// the channel again after a restart if the clock is set back.
func TestLaterFailureClearsTheStoredPark(t *testing.T) {
	dir := t.TempDir()
	fa := refusing(10*time.Minute, "r_1")
	w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
	enqueueAll(t, w, "r_1")
	workOff(w)
	fa.fn = func(notify.Notification) error { return adapter.Retryable("gateway 503") }
	pass(t, w, 10*time.Minute)
	workOff(w)
	it, err := w.sp.load(requestFile(t, w.sp, "r_1"))
	if err != nil {
		t.Fatal(err)
	}
	if it.Attempts != 2 || !it.ParkedUntil.IsZero() {
		t.Errorf("stored %+v, want two attempts and no park", it)
	}
}

// Files from before the field existed hold their own message and nothing else.
func TestRateLimitedMessageWithoutParkedUntil(t *testing.T) {
	dir := t.TempDir()
	fa := &fakeAdapter{}
	w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
	now := time.Now()
	if _, err := w.sp.put(&Item{Notification: note("r_1"), Channel: "ch", Attempts: 1,
		EnqueuedAt: now, NotBefore: now.Add(10 * time.Minute), AttemptedAt: now}); err != nil {
		t.Fatal(err)
	}
	enqueueAll(t, w, "r_2")
	workOff(w)
	wantCalls(t, fa, "r_2")
}

func TestParkIsPerChannel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		e, _ := newTestEngine(t, dir)
		parked := newHeldAdapter(adapter.RateLimited(time.Now().Add(10*time.Minute), "429"))
		if err := e.SetChannels([]ChannelRuntime{
			{ID: "ch", Enabled: true, Adapter: parked},
			{ID: "other", Enabled: true, Adapter: &fakeAdapter{}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := e.Enqueue(note("r_1"), "ch", false); err != nil {
			t.Fatal(err)
		}
		waitFor(t, parked.started, "the send never started")
		close(parked.release)
		if err := e.Enqueue(note("r_2"), "other", false); err != nil {
			t.Fatal(err)
		}
		if o := waitOutcome(t, dir, "r_2"); o != "ok" {
			t.Errorf("r_2 settled as %q", o)
		}
	})
}

// One message the server never takes must not cost the backlog a park between every
// two sends.
func TestOneRefusedMessageDoesNotHoldUpTheBacklog(t *testing.T) {
	dir := t.TempDir()
	opts := testOpts(dir)
	opts.TTL = 6 * time.Hour
	fa := refusing(15*time.Minute, "r_00")
	w, _ := newTestWorker(t, dir, fa, opts) // worker NOT running
	want := map[string]string{"r_00": "dropped: expired"}
	for i := range 61 {
		id := fmt.Sprintf("r_%02d", i)
		enqueueAll(t, w, id)
		if i > 0 {
			want[id] = "ok"
		}
	}
	for range 25 {
		workOff(w)
		pass(t, w, 15*time.Minute)
	}
	got := map[string]string{}
	for _, e := range readLog(t, dir) {
		got[e.RequestID] = e.Outcome
	}
	if !maps.Equal(got, want) {
		t.Errorf("settled as %v, want all but r_00 delivered", got)
	}
}

func TestNewSettingsEndThePark(t *testing.T) {
	old := ChannelRuntime{ID: "ch", Enabled: true, Settings: [32]byte{1}}
	changed := ChannelRuntime{ID: "ch", Enabled: true, Settings: [32]byte{2}}
	// The server that refused r_1 once takes everything after that.
	parked := func(t *testing.T, ch ChannelRuntime) (*worker, *fakeAdapter) {
		dir := t.TempDir()
		fa := refusing(10*time.Minute, "r_1")
		w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
		old.Adapter, ch.Adapter = fa, fa
		w.configure(old)
		enqueueAll(t, w, "r_1", "r_2")
		workOff(w)
		w.configure(ch)
		fa.fn = nil
		workOff(w)
		return w, fa
	}
	t.Run("changed", func(t *testing.T) {
		_, fa := parked(t, changed)
		wantCalls(t, fa, "r_1", "r_1", "r_2")
	})
	t.Run("the same", func(t *testing.T) {
		w, fa := parked(t, old)
		wantCalls(t, fa, "r_1")
		wantParkedFor(t, w, 10*time.Minute)
	})
	t.Run("changed during the send", func(t *testing.T) {
		dir := t.TempDir()
		var w *worker
		fa := &fakeAdapter{}
		w, _ = newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
		old.Adapter, changed.Adapter = fa, fa
		w.configure(old)
		fa.fn = func(n notify.Notification) error {
			if len(fa.calls) > 2 {
				return nil
			}
			if len(fa.calls) == 2 {
				w.configure(changed)
			}
			return adapter.RateLimited(time.Now().Add(10*time.Minute), "429")
		}
		enqueueAll(t, w, "r_1", "r_2")
		workOff(w)
		pass(t, w, 10*time.Minute)
		workOff(w)
		wantCalls(t, fa, "r_1", "r_1", "r_1", "r_2")
	})
	t.Run("changed during a send that times out", func(t *testing.T) {
		dir := t.TempDir()
		var w *worker
		fa := &fakeAdapter{fn: func(notify.Notification) error {
			w.configure(changed)
			return adapter.Retryable("timed out")
		}}
		w, _ = newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
		old.Adapter, changed.Adapter = fa, fa
		w.configure(old)
		enqueueAll(t, w, "r_1")
		if name, it, _ := w.next(); it != nil {
			w.process(name, it)
		}
		wantHeldFor(t, w, backoff(1))
		w.mu.Lock()
		w.inFlight = ""
		w.mu.Unlock()
		w.configure(old)
		wantHeldFor(t, w, backoff(1))
	})
}

// A spool file that won't read says nothing about a park. It must neither hide one
// nor hold up the channel.
func TestParkIsFoundOnceItsFileReads(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	dir := t.TempDir()
	fa := refusing(10*time.Minute, "r_2")
	w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
	enqueueAll(t, w, "r_2")
	workOff(w)
	file := filepath.Join(w.sp.dir, requestFile(t, w.sp, "r_2"))
	if err := os.Chmod(file, 0); err != nil {
		t.Fatal(err)
	}
	fa = &fakeAdapter{}
	w = restarted(t, w, fa)
	enqueueAll(t, w, "r_3")
	workOff(w)
	wantCalls(t, fa, "r_3")
	if err := os.Chmod(file, 0o600); err != nil {
		t.Fatal(err)
	}
	enqueueAll(t, w, "r_4")
	workOff(w)
	wantCalls(t, fa, "r_3")
	wantParkedFor(t, w, 10*time.Minute)
}

func TestRestoredParkIsCutToALoweredTTL(t *testing.T) {
	dir := t.TempDir()
	fa := refusing(50*time.Minute, "r_1")
	w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
	enqueueAll(t, w, "r_1")
	workOff(w)
	w.opts.TTL = 20 * time.Minute
	wantParkedFor(t, restarted(t, w, fa), 20*time.Minute)
}

// fixDuring queues r_1 on a server that asks for a day, has the operator change
// the channel with fix, and queues r_2 and r_3. It returns what the new server got
// within a minute.
func fixDuring(t *testing.T, sendTakes time.Duration, fix func(e *Engine, old, fixed ChannelRuntime)) []string {
	var got []string
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		opts := testOpts(filepath.Join(dir, "spool"))
		opts.TTL = 6 * time.Hour
		e, _ := newTestEngineWith(t, opts, testLogger(t, dir))
		full := &fakeAdapter{fn: func(notify.Notification) error {
			time.Sleep(sendTakes)
			return adapter.RateLimited(time.Now().Add(24*time.Hour), "429")
		}}
		good := &fakeAdapter{fn: func(n notify.Notification) error {
			if n.RequestID == "r_0" {
				time.Sleep(10 * time.Second)
			}
			return nil
		}}
		old := ChannelRuntime{ID: "ch", Enabled: true, Adapter: full, Settings: [32]byte{1}}
		send := func(id string) {
			if err := e.Enqueue(note(id), "ch", false); err != nil {
				t.Fatal(err)
			}
		}
		set(t, e, old)
		send("r_1")
		time.Sleep(5 * time.Second)
		fix(e, old, ChannelRuntime{ID: "ch", Enabled: true, Adapter: good, Settings: [32]byte{2}})
		send("r_2")
		time.Sleep(20 * time.Second)
		send("r_3")
		time.Sleep(40 * time.Second)
		e.Shutdown(time.Second)
		got = good.calls
	})
	slices.Sort(got)
	return got
}

func set(t *testing.T, e *Engine, chs ...ChannelRuntime) {
	t.Helper()
	if err := e.SetChannels(chs); err != nil {
		t.Error(err)
	}
}

// The wait was asked for by a server or an account that is no longer in use, of
// the refused message as much as of the rest.
func TestFixedChannelSendsAtOnce(t *testing.T) {
	off := ChannelRuntime{ID: "ch"}
	for name, tc := range map[string]struct {
		sendTakes time.Duration
		fix       func(e *Engine, old, fixed ChannelRuntime)
		more      []string
	}{
		"in place": {0, func(e *Engine, _, fixed ChannelRuntime) { set(t, e, fixed) }, nil},
		"disabled meanwhile": {0, func(e *Engine, _, fixed ChannelRuntime) {
			set(t, e, off)
			time.Sleep(time.Minute)
			set(t, e, fixed)
		}, nil},
		"disabled again afterwards": {0, func(e *Engine, _, fixed ChannelRuntime) {
			set(t, e, fixed)
			set(t, e, off)
			set(t, e, fixed)
		}, nil},
		"in place during the send": {9 * time.Second, func(e *Engine, _, fixed ChannelRuntime) { set(t, e, fixed) }, nil},
		"disabled during the send": {9 * time.Second, func(e *Engine, _, fixed ChannelRuntime) {
			// A slow test send keeps the new worker busy until the old one is done.
			if err := e.Enqueue(note("r_0"), "ch", true); err != nil {
				t.Error(err)
			}
			go set(t, e, off)
			time.Sleep(time.Second)
			set(t, e, fixed)
		}, []string{"r_0"}},
	} {
		t.Run(name, func(t *testing.T) {
			if got, want := fixDuring(t, tc.sendTakes, tc.fix), append(tc.more, "r_1", "r_2", "r_3"); !slices.Equal(got, want) {
				t.Errorf("the new server got %v, want %v", got, want)
			}
		})
	}
}

func TestDisablingDoesNotEndAPark(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		e, _ := newTestEngine(t, dir)
		fa := newHeldAdapter(adapter.RateLimited(time.Now().Add(10*time.Minute), "429"))
		ch := ChannelRuntime{ID: "ch", Enabled: true, Adapter: fa, Settings: [32]byte{1}}
		set(t, e, ChannelRuntime{ID: "ch", Enabled: true, Adapter: fa, Settings: [32]byte{9}})
		set(t, e, ch) // the park is about these
		if err := e.Enqueue(note("r_1"), "ch", false); err != nil {
			t.Fatal(err)
		}
		waitFor(t, fa.started, "the send never started")
		close(fa.release)
		set(t, e, ChannelRuntime{ID: "ch"})
		set(t, e, ch)
		waitUntil(t, e, "the park was not taken up again", func() bool {
			w := e.workers["ch"]
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.park.left(time.Now()) > 9*time.Minute
		})
	})
}

// orderOf is the order in which messages were delivered.
func orderOf(t *testing.T, dir string) (ids []string) {
	t.Helper()
	for _, r := range readLog(t, dir) {
		if r.Outcome == "ok" {
			ids = append(ids, r.RequestID)
		}
	}
	return ids
}

// A server can object to some messages only. Each of them parks the channel, but
// they must not keep the turn from the rest.
func TestRefusedMessagesDoNotKeepTheirTurn(t *testing.T) {
	restart := func(t *testing.T, w *worker, fa *fakeAdapter) *worker { return restarted(t, w, fa) }
	same := func(_ *testing.T, w *worker, _ *fakeAdapter) *worker { return w }
	for name, next := range map[string]func(*testing.T, *worker, *fakeAdapter) *worker{"one run": same, "restarts": restart} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			fa := refusing(10*time.Minute, "r_1", "r_2")
			w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
			enqueueAll(t, w, "r_1", "r_2", "r_3", "r_4")
			for range 5 {
				workOff(w)
				pass(t, w, 10*time.Minute)
				w = next(t, w, fa)
			}
			wantCalls(t, fa, "r_1", "r_1", "r_2", "r_2", "r_3", "r_4", "r_1")
		})
	}
}

// Once is what any limit does to the first message it meets. Twice, and among
// those that were, the queue's order counts again.
func TestOrderAfterALongLimit(t *testing.T) {
	dir := t.TempDir()
	fa := refusing(10*time.Minute, "r_1", "r_2", "r_3")
	w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
	enqueueAll(t, w, "r_1", "r_2", "r_3", "r_4")
	for range 5 {
		workOff(w)
		pass(t, w, 10*time.Minute)
	}
	wantCalls(t, fa, "r_1", "r_1", "r_2", "r_2", "r_3")
	fa.fn = nil
	workOff(w)
	if got, want := orderOf(t, dir), []string{"r_3", "r_4", "r_1", "r_2"}; !slices.Equal(got, want) {
		t.Errorf("delivered %v, want %v", got, want)
	}
}

// With nothing else to send, those refused more than once take turns.
func TestRefusedMessagesTakeTurns(t *testing.T) {
	dir := t.TempDir()
	fa := refusing(3*time.Minute, "r_1", "r_2", "r_3")
	w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
	enqueueAll(t, w, "r_1", "r_2", "r_3")
	for range 12 {
		workOff(w)
		pass(t, w, 3*time.Minute)
	}
	wantCalls(t, fa, "r_1", "r_1", "r_2", "r_2", "r_3", "r_3", "r_1", "r_2", "r_3", "r_1", "r_2", "r_3")
}

// A 5xx or a timeout costs no message its place, not even next to a rate limit.
func TestAnOutageDrainsOldestFirst(t *testing.T) {
	dir := t.TempDir()
	down := func(notify.Notification) error { return adapter.Retryable("gateway 503") }
	fa := &fakeAdapter{fn: down}
	w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
	enqueueAll(t, w, "r_1", "r_2")
	for range 3 {
		workOff(w)
		pass(t, w, 5*time.Minute)
	}
	enqueueAll(t, w, "r_3")
	fa.fn = refusing(10*time.Minute, "r_1").fn
	workOff(w)
	pass(t, w, 10*time.Minute)
	fa.fn = nil
	workOff(w)
	if got, want := orderOf(t, dir), []string{"r_1", "r_2", "r_3"}; !slices.Equal(got, want) {
		t.Errorf("delivered %v, want %v", got, want)
	}
}

func TestTestSendJumpsTheQueueUnlessRefusedTwice(t *testing.T) {
	for refusals, want := range [][]string{{"r_test", "r_1"}, {"r_test", "r_1"}, {"r_1", "r_test"}} {
		dir := t.TempDir()
		fa := refusing(10*time.Minute, "r_test")
		w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
		if err := w.enqueue(note("r_test"), true); err != nil {
			t.Fatal(err)
		}
		for range refusals {
			workOff(w)
			pass(t, w, 10*time.Minute)
		}
		enqueueAll(t, w, "r_1")
		fa.fn = nil
		workOff(w)
		if got := orderOf(t, dir); !slices.Equal(got, want) {
			t.Errorf("after %d refusals: delivered %v, want %v", refusals, got, want)
		}
	}
}

// Waiting for its turn must not keep a message past its TTL.
func TestRefusedMessageExpiresAheadOfItsTurn(t *testing.T) {
	dir := t.TempDir()
	fa := refusing(25*time.Minute, "r_1")
	w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
	enqueueAll(t, w, "r_1")
	for range 3 {
		workOff(w)
		pass(t, w, 25*time.Minute)
	}
	enqueueAll(t, w, "r_2")
	if name, _, _ := w.next(); requestIDFromName(name) != "r_1" {
		t.Errorf("%q is next, want the expired r_1", name)
	}
}

// blockRewrite puts a directory where the new version of a message would be written.
func blockRewrite(t *testing.T, sp *spool, reqID string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(sp.dir, requestFile(t, sp, reqID)+tempSuffix, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
}

// The running worker goes by the new settings even if the file still says to wait.
func TestChangeOfSettingsHoldsWhenItCannotBeStored(t *testing.T) {
	dir := t.TempDir()
	fa := refusing(10*time.Minute, "r_1")
	w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
	enqueueAll(t, w, "r_1", "r_2")
	workOff(w)
	blockRewrite(t, w.sp, "r_1")
	w.configure(ChannelRuntime{ID: "ch", Enabled: true, Adapter: fa, Settings: [32]byte{1}})
	fa.fn = nil
	workOff(w)
	wantCalls(t, fa, "r_1", "r_1", "r_2")
}

// The files are changed one at a time and can fail to be. What was not changed
// waits again after a restart. Nothing is lost or sent twice.
func TestInterruptedChangeOfSettingsLosesNothing(t *testing.T) {
	dir := t.TempDir()
	fa := refusing(10*time.Minute, "r_1", "r_2")
	w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
	enqueueAll(t, w, "r_1", "r_2", "r_3")
	for range 3 {
		workOff(w)
		pass(t, w, 10*time.Minute)
	}
	workOff(w)
	wantCalls(t, fa, "r_1", "r_1", "r_2", "r_2")
	blockRewrite(t, w.sp, "r_2")
	w.configure(ChannelRuntime{ID: "ch", Enabled: true, Adapter: fa, Settings: [32]byte{1}})
	if left := w.park.left(time.Now()); left > 0 {
		t.Errorf("parked for another %v after the change", left)
	}
	fa = &fakeAdapter{}
	w = restarted(t, w, fa)
	workOff(w)
	wantCalls(t, fa)
	wantParkedFor(t, w, 10*time.Minute)
	pass(t, w, 10*time.Minute)
	workOff(w)
	wantCalls(t, fa, "r_1", "r_3", "r_2") // r_2 also kept its two refusals
	if got := orderOf(t, dir); !slices.Equal(got, fa.calls) {
		t.Errorf("delivered %v, want each once", got)
	}
}
