package outbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ryanlewis/hubbub/internal/adapter"
	"github.com/ryanlewis/hubbub/internal/notify"
)

// slowAdapter takes a second for each send, and gives up when its context does.
type slowAdapter struct{ fakeAdapter }

func (s *slowAdapter) Send(ctx context.Context, n notify.Notification) error {
	_ = s.fakeAdapter.Send(ctx, n)
	select {
	case <-time.After(time.Second):
		return nil
	case <-ctx.Done():
		return adapter.Retryable("%v", ctx.Err())
	}
}

// directHub is a running channel on simulated time.
func directHub(t *testing.T, a adapter.Adapter, opts func(*Options)) (*Engine, *Registry, string) {
	t.Helper()
	dir := t.TempDir()
	o := testOpts(filepath.Join(dir, "spool"))
	o.DrainPace = 2 * time.Second
	if opts != nil {
		opts(&o)
	}
	e, reg := newTestEngineWith(t, o, testLogger(t, dir))
	set(t, e, ChannelRuntime{ID: "ch", Enabled: true, Adapter: a})
	return e, reg, dir
}

// sendDirect asks for a direct send and returns how it ends for a caller that waits
// for window, as the request handler does.
func sendDirect(t *testing.T, e *Engine, reg *Registry, id string, window time.Duration) func() string {
	t.Helper()
	outcomes := reg.Add(id, []string{"ch"})
	d, err := e.SendDirect(note(id), "ch", time.Now().Add(window))
	if err != nil {
		return func() string { return "refused: " + err.Error() }
	}
	closed := time.After(window)
	return func() string {
		select {
		case o := <-outcomes:
			return o.Status
		case <-closed:
			reg.Cancel(id, []string{"ch"})
			return d.GiveUp()
		}
	}
}

func enqueueOn(t *testing.T, e *Engine, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if err := e.Enqueue(note(id), "ch", false); err != nil {
			t.Fatal(err)
		}
	}
}

// Behind the send under way, ahead of the queue, and one at a time.
func TestDirectSendsAndTheQueueTakeTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &slowAdapter{}
		e, reg, _ := directHub(t, a, func(o *Options) { o.DrainPace = time.Millisecond })
		enqueueOn(t, e, "r_1", "r_2", "r_3")
		time.Sleep(time.Second / 2) // r_1 is under way
		d1 := sendDirect(t, e, reg, "d_1", time.Minute)
		d2 := sendDirect(t, e, reg, "d_2", time.Minute)
		if got := d1() + " " + d2(); got != "ok ok" {
			t.Errorf("direct sends ended %q", got)
		}
		time.Sleep(time.Minute)
		wantCalls(t, &a.fakeAdapter, "r_1", "d_1", "r_2", "d_2", "r_3")
		e.Shutdown(time.Minute)
	})
}

func TestDirectSendsFollowEachOtherWithoutAGap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, reg, _ := directHub(t, &slowAdapter{}, nil)
		began := time.Now()
		d1 := sendDirect(t, e, reg, "d_1", time.Minute)
		d2 := sendDirect(t, e, reg, "d_2", time.Minute)
		d3 := sendDirect(t, e, reg, "d_3", time.Minute)
		if got := d1() + " " + d2() + " " + d3(); got != "ok ok ok" {
			t.Errorf("ended %q", got)
		}
		if took := time.Since(began); took != 3*time.Second {
			t.Errorf("took %v, want the 3s the sends take", took)
		}
		e.Shutdown(time.Minute)
	})
}

// The pace is for the backlog. A caller's window would be over before it was.
func TestDirectSendDoesNotWaitForThePace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &slowAdapter{}
		e, reg, _ := directHub(t, a, func(o *Options) { o.DrainPace = 10 * time.Second })
		enqueueOn(t, e, "r_1", "r_2")
		time.Sleep(2 * time.Second) // r_1 is done, r_2 is due in 9s
		began := time.Now()
		if got := sendDirect(t, e, reg, "d_1", 2500*time.Millisecond)(); got != "ok" {
			t.Errorf("ended %q", got)
		}
		if took := time.Since(began); took != time.Second {
			t.Errorf("took %v, want the second the send takes", took)
		}
		time.Sleep(10 * time.Second)
		wantCalls(t, &a.fakeAdapter, "r_1", "d_1", "r_2")
		e.Shutdown(time.Minute)
	})
}

func TestDirectSendIsCutOffByWhicheverLimitIsFirst(t *testing.T) {
	for name, tc := range map[string]struct{ attempt, window time.Duration }{
		"the window":      {time.Minute, 500 * time.Millisecond},
		"attempt_timeout": {500 * time.Millisecond, time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &slowAdapter{}
				e, reg, dir := directHub(t, a, func(o *Options) { o.AttemptTimeout = tc.attempt })
				began := time.Now()
				if got := sendDirect(t, e, reg, "d_1", tc.window)(); !strings.HasPrefix(got, "failed: outcome unknown: ") {
					t.Errorf("ended %q, want an unknown outcome", got)
				}
				if took := time.Since(began); took != 500*time.Millisecond {
					t.Errorf("took %v, want 500ms", took)
				}
				// The channel is free again at once.
				if got := sendDirect(t, e, reg, "d_2", 400*time.Millisecond)(); !strings.HasPrefix(got, "failed: outcome unknown: ") {
					t.Errorf("the next one ended %q, want it to have had its turn", got)
				}
				time.Sleep(time.Hour)
				wantCalls(t, &a.fakeAdapter, "d_1", "d_2")
				// The caller has reported it. The log must not add to that.
				wantOutcomes(t, dir, "d_1")
				e.Shutdown(time.Minute)
			})
		})
	}
}

// Its turn can come just as the window closes. Cut off at once, it would leave its
// caller with an unknown outcome for nothing.
// Nor may it start once its caller has been told that it was not sent.
func TestDirectSendDoesNotStartTooLate(t *testing.T) {
	dir := t.TempDir()
	fa := &fakeAdapter{}
	w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
	late := &Direct{n: note("d_1"), until: time.Now()}
	givenUp := &Direct{n: note("d_2"), until: time.Now().Add(time.Minute)}
	givenUp.GiveUp()
	for _, d := range []*Direct{late, givenUp} {
		w.direct = []*Direct{d}
		w.sendDirect()
		if got := d.GiveUp(); got != directNoTurn {
			t.Errorf("ended %q, want %q", got, directNoTurn)
		}
	}
	wantCalls(t, fa)
	wantCounted(t, w, "failed", 2)
}

func wantCounted(t *testing.T, w *worker, outcome string, n int) {
	t.Helper()
	line := fmt.Sprintf("notify_deliveries_total{channel=\"ch\",outcome=%q} %d\n", outcome, n)
	if got := w.metrics.Render(); !strings.Contains(got, line) {
		t.Errorf("metrics are\n%s\nwant %s", got, line)
	}
}

// The caller has passed on what it was told.
func TestLateAnswerChangesNothing(t *testing.T) {
	dir := t.TempDir()
	w, reg := newTestWorker(t, dir, &fakeAdapter{}, testOpts(dir)) // worker NOT running
	d := &Direct{n: note("d_1"), until: time.Now().Add(time.Minute)}
	d.start()
	d.GiveUp()
	outcomes := reg.Add("d_1", []string{"ch"})
	w.finishDirect(d, "ok", "ok")
	if got := d.GiveUp(); got != directCutOff || len(outcomes) != 0 {
		t.Errorf("ended %q with %d outcomes handed over, want %q and none", got, len(outcomes), directCutOff)
	}
	wantOutcomes(t, dir, "d_1")
}

func TestDirectSendWithoutATurnIsNotSent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &slowAdapter{}
		e, reg, dir := directHub(t, a, nil)
		enqueueOn(t, e, "r_1")
		time.Sleep(time.Millisecond)
		if got := sendDirect(t, e, reg, "d_1", 500*time.Millisecond)(); got != directNoTurn {
			t.Errorf("ended %q, want %q", got, directNoTurn)
		}
		time.Sleep(time.Hour)
		wantCalls(t, &a.fakeAdapter, "r_1")
		wantOutcomes(t, dir, "d_1")
		e.Shutdown(time.Minute)
	})
}

// One under way is finished like any other. One still waiting, or that comes later,
// is not sent and its caller is told at once.
func TestDirectSendAndAStop(t *testing.T) {
	for name, stop := range map[string]func(t *testing.T, e *Engine){
		"disabled": func(t *testing.T, e *Engine) { set(t, e, ChannelRuntime{ID: "ch"}) },
		"removed":  func(t *testing.T, e *Engine) { set(t, e, ChannelRuntime{ID: "other"}) },
		"shutdown": func(_ *testing.T, e *Engine) { e.Shutdown(time.Minute) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &slowAdapter{}
				e, reg, _ := directHub(t, a, nil)
				under := sendDirect(t, e, reg, "d_1", time.Minute)
				waiting := sendDirect(t, e, reg, "d_2", time.Minute)
				time.Sleep(time.Second / 2)
				began := time.Now()
				go stop(t, e)
				if got := under(); got != "ok" {
					t.Errorf("the one under way ended %q", got)
				}
				if got := waiting(); !strings.Contains(got, "not sent") {
					t.Errorf("the one waiting ended %q", got)
				}
				if took := time.Since(began); took != time.Second/2 {
					t.Errorf("took %v, want no longer than the send", took)
				}
				synctest.Wait()
				if got := sendDirect(t, e, reg, "d_3", time.Minute)(); !strings.HasPrefix(got, "refused: ") {
					t.Errorf("one that came later ended %q", got)
				}
				wantCalls(t, &a.fakeAdapter, "d_1")
				e.Shutdown(time.Minute)
			})
		})
	}
}

func TestDirectSendAndRateLimits(t *testing.T) {
	limited := func() *fakeAdapter { return refusing(10*time.Minute, "d_1", "r_1") }
	t.Run("one it meets parks the channel", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fa := limited()
			e, reg, _ := directHub(t, fa, nil)
			sendDirect(t, e, reg, "d_1", time.Second)()
			enqueueOn(t, e, "r_2")
			time.Sleep(9 * time.Minute)
			wantCalls(t, fa, "d_1")
			time.Sleep(time.Minute + time.Second)
			wantCalls(t, fa, "d_1", "r_2")
			e.Shutdown(time.Minute)
		})
	})
	t.Run("one the channel waits out holds it back", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fa := limited()
			e, reg, _ := directHub(t, fa, nil)
			enqueueOn(t, e, "r_1")
			time.Sleep(time.Second)
			if got := sendDirect(t, e, reg, "d_2", time.Second)(); !strings.Contains(got, "not sent") {
				t.Errorf("ended %q", got)
			}
			wantCalls(t, fa, "r_1")
			e.Shutdown(time.Minute)
		})
	})
	t.Run("one from an earlier run too", func(t *testing.T) {
		dir := t.TempDir()
		fa := limited()
		w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
		enqueueAll(t, w, "r_1")
		workOff(w)
		w = restarted(t, w, fa)
		d := &Direct{n: note("d_2"), until: time.Now().Add(time.Minute)}
		w.direct = []*Direct{d}
		w.sendDirect()
		if got := d.GiveUp(); !strings.Contains(got, "not sent") {
			t.Errorf("ended %q", got)
		}
		wantCalls(t, fa, "r_1")
	})
	t.Run("one met with old settings does not count", func(t *testing.T) {
		dir := t.TempDir()
		var w *worker
		fa := &fakeAdapter{fn: func(notify.Notification) error {
			w.configure(ChannelRuntime{ID: "ch", Enabled: true, Adapter: &fakeAdapter{}, Settings: [32]byte{1}})
			return adapter.RateLimited(time.Now().Add(10*time.Minute), "429")
		}}
		w, _ = newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
		w.direct = []*Direct{{n: note("d_1"), until: time.Now().Add(time.Minute)}}
		w.sendDirect()
		if left := w.park.left(time.Now()); left > 0 {
			t.Errorf("parked for another %v", left)
		}
	})
}

// The adapter knows how far it got. An error that does not say is no refusal.
func TestDirectSendReportsWhatTheAdapterKnows(t *testing.T) {
	for want, err := range map[string]error{
		"ok":                                     nil,
		"failed: 400 (":                          adapter.Permanent("400").NotDelivered(),
		"failed: no route (":                     adapter.Retryable("no route").NotDelivered(),
		"failed: 429 (":                          adapter.RateLimited(time.Now(), "429").NotDelivered(),
		"failed: outcome unknown: reset (":       adapter.Retryable("reset"),
		"failed: outcome unknown: exit 1 (":      adapter.Permanent("exit 1"),
		"failed: outcome unknown: plain error (": errors.New("plain error"),
	} {
		dir := t.TempDir()
		w, _ := newTestWorker(t, dir, &fakeAdapter{fn: func(notify.Notification) error { return err }}, testOpts(dir)) // worker NOT running
		d := &Direct{n: note("d_1"), until: time.Now().Add(time.Minute)}
		w.direct = []*Direct{d}
		w.sendDirect()
		if got := d.GiveUp(); !strings.HasPrefix(got, want) {
			t.Errorf("ended %q, want %q", got, want)
		}
		outcome := "failed"
		if err == nil {
			outcome = "ok"
		}
		wantCounted(t, w, outcome, 1)
	}
}

// Before the rename there is no message, whatever else is wrong with the directory.
// After it, only a look at the file can tell.
func TestWhatAFailedWriteLeavesDecides(t *testing.T) {
	setup := func(t *testing.T) *worker {
		dir := t.TempDir()
		w, _ := newTestWorker(t, dir, &fakeAdapter{}, testOpts(dir)) // worker NOT running
		return w
	}
	t.Run("the temp file could not be written, nor the directory read", func(t *testing.T) {
		w := setup(t)
		if err := os.Remove(w.sp.dir); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(w.sp.dir, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := w.enqueue(note("r_1"), false); !errors.Is(err, ErrNotQueued) {
			t.Errorf("err = %v, want ErrNotQueued", err)
		}
	})
	t.Run("the rename failed, and what is there cannot be read", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := setup(t)
			final := fileName(&Item{Notification: note("r_1"), EnqueuedAt: time.Now()})
			if err := os.Mkdir(filepath.Join(w.sp.dir, final), 0o700); err != nil {
				t.Fatal(err)
			}
			err := w.enqueue(note("r_1"), false)
			if err == nil || errors.Is(err, ErrNotQueued) || !strings.HasPrefix(err.Error(), "not sent, but may be queued") {
				t.Errorf("err = %v, want one that leaves it open", err)
			}
		})
	})
	broken := errors.New("rename: broken")
	t.Run("the rename failed, and nothing is there", func(t *testing.T) {
		if err := setup(t).renameFailed("1-1-r_1.json", broken); !errors.Is(err, ErrNotQueued) || !errors.Is(err, broken) {
			t.Errorf("err = %v, want ErrNotQueued and the reason", err)
		}
	})
	t.Run("the rename failed, and the message is there all the same", func(t *testing.T) {
		w := setup(t)
		enqueueAll(t, w, "r_1")
		if err := w.renameFailed(requestFile(t, w.sp, "r_1"), broken); err != nil {
			t.Errorf("err = %v, want none: it is queued", err)
		}
	})
}

// What a crash in the middle of a write leaves is a temp file, and it can be whole.
// Its caller may have had a direct send since.
func TestLeftoverOfAWriteIsNeverSent(t *testing.T) {
	dir := t.TempDir()
	fa := &fakeAdapter{}
	w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
	enqueueAll(t, w, "r_1")
	final := filepath.Join(w.sp.dir, requestFile(t, w.sp, "r_1"))
	if err := os.Rename(final, final+".OTHERPROCESS.tmp"); err != nil {
		t.Fatal(err)
	}
	workOff(restarted(t, w, fa))
	wantCalls(t, fa)
	if left, err := os.ReadDir(w.sp.dir); err != nil || len(left) != 0 {
		t.Errorf("left %v (%v), want nothing", left, err)
	}
}

// Putting a missing directory back costs nothing and keeps the retries. The direct
// send is for when that fails too.
func TestMissingSpoolDirThatCannotBeMadeAgain(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	e, _ := newTestEngine(t, dir)
	set(t, e, ChannelRuntime{ID: "ch", Enabled: true, Adapter: &fakeAdapter{}})
	spools := filepath.Join(dir, "spool")
	if err := os.RemoveAll(filepath.Join(spools, "ch")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(spools, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(spools, 0o700) })
	if err := e.Enqueue(note("r_1"), "ch", false); !errors.Is(err, ErrNotQueued) {
		t.Errorf("err = %v, want ErrNotQueued", err)
	}
}
