package outbox

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/ryanlewis/hubbub/internal/adapter"
	"github.com/ryanlewis/hubbub/internal/notify"
)

// waitOutcome waits for reqID's terminal line and returns its outcome.
func waitOutcome(t *testing.T, dir, reqID string) string {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if o := outcomeOf(t, dir, reqID); o != "" {
			return o
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s was never settled", reqID)
		}
	}
}

func requestIDs(t *testing.T, sp *spool) []string {
	t.Helper()
	names, err := sp.list()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, n := range names {
		ids = append(ids, requestIDFromName(n))
	}
	return ids
}

func requestFile(t *testing.T, sp *spool, reqID string) string {
	t.Helper()
	names, err := sp.list()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if requestIDFromName(n) == reqID {
			return n
		}
	}
	t.Fatalf("%s is not queued: %v", reqID, names)
	return ""
}

// Removing the directory is the obvious way to clear a backlog by hand.
func TestSpoolDirIsMadeAgainForTheNextAlert(t *testing.T) {
	for _, gone := range []string{"spool/ch", "spool"} {
		t.Run(gone, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				e, _ := newTestEngine(t, dir)
				if err := e.SetChannels([]ChannelRuntime{{ID: "ch", Enabled: true, Adapter: &fakeAdapter{}}}); err != nil {
					t.Fatal(err)
				}
				if err := os.RemoveAll(filepath.Join(dir, gone)); err != nil {
					t.Fatal(err)
				}
				for _, id := range []string{"r_1", "r_2"} {
					if err := e.Enqueue(note(id), "ch", false); err != nil {
						t.Fatalf("%s refused: %v", id, err)
					}
					if o := waitOutcome(t, dir, id); o != "ok" {
						t.Errorf("%s settled as %q", id, o)
					}
				}
			})
		})
	}
}

// A request can still hold the worker of a channel that has just been removed.
func TestRemovedChannelDoesNotGetItsSpoolDirBack(t *testing.T) {
	dir := t.TempDir()
	e, _ := newTestEngine(t, dir)
	if err := e.SetChannels([]ChannelRuntime{{ID: "ch", Enabled: true, Adapter: &fakeAdapter{}}}); err != nil {
		t.Fatal(err)
	}
	stale := e.workers["ch"]
	if err := e.SetChannels([]ChannelRuntime{{ID: "other", Enabled: true, Adapter: &fakeAdapter{}}}); err != nil {
		t.Fatal(err)
	}
	if err := stale.enqueue(note("r_1"), false); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("err = %v, want the directory to be missing", err)
	}
	if e.remakeSpool("ch", stale) {
		t.Error("made again for a worker that has lost its channel")
	}
	if _, err := os.Stat(stale.sp.dir); !os.IsNotExist(err) {
		t.Errorf("the directory is back (%v)", err)
	}
}

func TestMissingSpoolDirIsLoggedOnce(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	dir := t.TempDir()
	w, _ := newTestWorker(t, dir, &fakeAdapter{}, testOpts(dir)) // worker NOT running
	for round := 1; round <= 2; round++ {
		if err := os.Remove(w.sp.dir); err != nil {
			t.Fatal(err)
		}
		for range 5 {
			w.next()
		}
		if n := strings.Count(buf.String(), "\n"); n != round {
			t.Errorf("%d lines after the directory went %d time(s):\n%s", n, round, &buf)
		}
		if err := os.Mkdir(w.sp.dir, 0o700); err != nil {
			t.Fatal(err)
		}
		w.next()
	}
}

func TestAnAlertThatCannotBeWrittenEvictsNothing(t *testing.T) {
	dir := t.TempDir()
	opts := testOpts(dir)
	opts.CapPerChannel = 2
	w, _ := newTestWorker(t, dir, &fakeAdapter{}, opts) // worker NOT running
	for _, id := range []string{"r_1", "r_2"} {
		if err := w.enqueue(note(id), false); err != nil {
			t.Fatal(err)
		}
	}
	// The slash fails the write, as a full disk would.
	if err := w.enqueue(note("r_no/such"), false); err == nil {
		t.Fatal("setup: the write should fail")
	}
	if got, want := requestIDs(t, w.sp), []string{"r_1", "r_2"}; !slices.Equal(got, want) {
		t.Errorf("queued %v, want %v", got, want)
	}
	if recs := readLog(t, dir); len(recs) != 0 {
		t.Errorf("log %+v, want nothing", recs)
	}
}

// The caller waits while its alert evicts, so a long backlog shrinks a little
// with each one and is never cut in one go.
func TestLoweredCapShrinksTheBacklog(t *testing.T) {
	dir := t.TempDir()
	opts := testOpts(dir)
	opts.CapPerChannel = 2
	w, _ := newTestWorker(t, dir, &fakeAdapter{}, opts) // worker NOT running
	for i, id := range []string{"r_1", "r_2", "r_3", "r_4", "r_5"} {
		at := time.Now().Add(time.Duration(i-10) * time.Minute)
		if _, err := w.sp.put(&Item{Notification: note(id), Channel: "ch", EnqueuedAt: at, NotBefore: at}); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []struct {
		id   string
		left []string
	}{
		{"r_6", []string{"r_3", "r_4", "r_5", "r_6"}},
		{"r_7", []string{"r_5", "r_6", "r_7"}},
		{"r_8", []string{"r_7", "r_8"}},
		{"r_9", []string{"r_8", "r_9"}},
	} {
		if err := w.enqueue(note(step.id), false); err != nil {
			t.Fatal(err)
		}
		if got := requestIDs(t, w.sp); !slices.Equal(got, step.left) {
			t.Errorf("queued %v after %s, want %v", got, step.id, step.left)
		}
	}
	for _, id := range []string{"r_1", "r_2", "r_3", "r_4", "r_5", "r_6", "r_7"} {
		wantOutcomes(t, dir, id, "dropped: evicted")
	}
}

// With the only other message on its way out, the new one is all there is to
// evict.
func TestCapSparesTheNewAlert(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		opts := testOpts(filepath.Join(dir, "spool"))
		opts.CapPerChannel = 1
		e, _ := newTestEngineWith(t, opts, testLogger(t, dir))
		fa := newHeldAdapter(nil)
		startHeldSend(t, e, fa, "r_1")
		if err := e.Enqueue(note("r_2"), "ch", false); err != nil {
			t.Fatal(err)
		}
		close(fa.release)
		waitOutcome(t, dir, "r_2")
		wantOutcomes(t, dir, "r_1", "ok")
		wantOutcomes(t, dir, "r_2", "ok")
	})
}

// A refusal is final, so the message is not sent again. It is not failed either
// while the file is there: a restart would send it.
func TestRefusedMessageThatCannotBeRemoved(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	// setup returns with r_1 refused, r_2 delivered, and neither file removable.
	setup := func(t *testing.T) (dir, ch string, e *Engine, fa *heldAdapter) {
		dir = t.TempDir()
		ch = filepath.Join(dir, "spool", "ch")
		e, _ = newTestEngine(t, dir)
		fa = newHeldAdapter(adapter.Permanent("400"))
		startHeldSend(t, e, fa, "r_1")
		if err := e.Enqueue(note("r_2"), "ch", false); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(ch, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(ch, 0o700) })
		close(fa.release)
		// The one behind it still goes out, which also shows the worker moved on.
		if o := waitOutcome(t, dir, "r_2"); o != "ok" {
			t.Fatalf("r_2 settled as %q", o)
		}
		return dir, ch, e, fa
	}

	t.Run("settled once it is gone", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir, ch, e, fa := setup(t)
			wantOutcomes(t, dir, "r_1")
			if err := os.Chmod(ch, 0o700); err != nil {
				t.Fatal(err)
			}
			waitOutcome(t, dir, "r_1")
			e.Shutdown(5 * time.Second)
			wantOutcomes(t, dir, "r_1", "failed: 400")
			wantOutcomes(t, dir, "r_2", "ok")
			if want := []string{"r_1", "r_2"}; !slices.Equal(fa.sent(), want) {
				t.Errorf("sent %v, want %v", fa.sent(), want)
			}
			if n := queued(t, dir, "ch"); n != 0 {
				t.Errorf("%d messages still queued", n)
			}
		})
	})
	t.Run("sent again after a restart", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir, ch, e, _ := setup(t)
			e.Shutdown(5 * time.Second)
			wantOutcomes(t, dir, "r_1")
			if err := os.Chmod(ch, 0o700); err != nil {
				t.Fatal(err)
			}
			next, _ := newTestEngine(t, dir)
			if err := next.SetChannels([]ChannelRuntime{{ID: "ch", Enabled: true, Adapter: &fakeAdapter{}}}); err != nil {
				t.Fatal(err)
			}
			waitOutcome(t, dir, "r_1")
			next.Shutdown(5 * time.Second)
			wantOutcomes(t, dir, "r_1", "ok")
		})
	})
}

// Whoever clears the file away by hand settles nothing, so the refusal still has
// to reach the log.
func TestRefusedMessageRemovedByHandIsSettled(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	for name, tc := range map[string]struct {
		remove func(w *worker, file string) error
		look   func(w *worker)
	}{
		"file": {
			func(w *worker, file string) error { return os.Remove(filepath.Join(w.sp.dir, file)) },
			func(w *worker) { w.next(); w.next() },
		},
		"whole directory": {
			func(w *worker, _ string) error { return os.RemoveAll(w.sp.dir) },
			func(w *worker) { w.next(); w.next() },
		},
		"just before the worker stops": {
			func(w *worker, file string) error { return os.Remove(filepath.Join(w.sp.dir, file)) },
			func(w *worker) { w.stop(); w.run() },
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			fa := &fakeAdapter{fn: func(notify.Notification) error { return adapter.Permanent("400") }}
			w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
			if err := w.enqueue(note("r_1"), false); err != nil {
				t.Fatal(err)
			}
			file, it, _ := w.next()
			if it == nil {
				t.Fatal("nothing was picked")
			}
			if err := os.Chmod(w.sp.dir, 0o500); err != nil {
				t.Fatal(err)
			}
			w.process(file, it)
			wantOutcomes(t, dir, "r_1")
			if err := os.Chmod(w.sp.dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := tc.remove(w, file); err != nil {
				t.Fatal(err)
			}
			tc.look(w)
			wantOutcomes(t, dir, "r_1", "failed: 400")
			if len(w.stuck) != 0 {
				t.Errorf("still remembered: %v", w.stuck)
			}
		})
	}
}

// A worker still finishing a send can have a refusal it could not settle, while
// the one that replaced it is sending that message again. What the second gets is
// the outcome, and the only one.
func TestReplacedWorkerSettlesNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		ch := filepath.Join(dir, "spool", "ch")
		e, _ := newTestEngine(t, dir)
		refuse, sending, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
		first := &fakeAdapter{fn: func(n notify.Notification) error {
			if n.RequestID == "r_1" {
				<-refuse
				return adapter.Permanent("400")
			}
			close(sending)
			<-release
			return nil
		}}
		on := func(a adapter.Adapter) []ChannelRuntime {
			return []ChannelRuntime{{ID: "ch", Enabled: true, Adapter: a}}
		}
		if err := e.SetChannels(on(first)); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"r_1", "r_2"} {
			if err := e.Enqueue(note(id), "ch", false); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chmod(ch, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(ch, 0o700) })
		close(refuse)
		waitFor(t, sending, "the second send never started")
		if err := os.Chmod(ch, 0o700); err != nil {
			t.Fatal(err)
		}

		stopped := async(func() { _ = e.SetChannels([]ChannelRuntime{{ID: "ch"}}) })
		waitUntil(t, e, "the stop", func() bool { return e.retiring["ch"] != nil })
		second := newHeldAdapter(nil)
		if err := e.SetChannels(on(second)); err != nil {
			t.Fatal(err)
		}
		waitFor(t, second.started, "the refused message was never sent again")
		close(release)
		waitFor(t, stopped, "the first worker never finished")
		close(second.release)
		waitOutcome(t, dir, "r_2")
		e.Shutdown(5 * time.Second)
		wantOutcomes(t, dir, "r_1", "ok")
		wantOutcomes(t, dir, "r_2", "ok")
	})
}

// Once a channel is disabled its messages are the engine's to settle, and a worker
// that has outlasted the wait for it has to leave them alone.
func TestRetiredWorkerSettlesNothing(t *testing.T) {
	dir := t.TempDir()
	e, _ := newTestEngine(t, dir)
	if err := e.SetChannels([]ChannelRuntime{{ID: "ch", Enabled: true, Adapter: &fakeAdapter{}}}); err != nil {
		t.Fatal(err)
	}
	stale := e.workers["ch"]
	if err := e.SetChannels([]ChannelRuntime{{ID: "ch"}}); err != nil {
		t.Fatal(err)
	}
	sp := spoolItem(t, dir, "ch", "r_1", 0)
	name := requestFile(t, sp, "r_1")
	it, err := sp.load(name)
	if err != nil {
		t.Fatal(err)
	}
	stale.finishItem(name, it, Outcome{Channel: "ch", Status: "ok", OK: true}, "ok")
	wantOutcomes(t, dir, "r_1")
	if n := queued(t, dir, "ch"); n != 1 {
		t.Errorf("%d messages queued, want 1", n)
	}
}

// The end of one worker must not make the engine lose track of the next, or a
// shutdown would not wait for the send that one is on.
func TestRetiringWorkerIsNotForgottenForItsPredecessor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		e, _ := newTestEngine(t, dir)
		first, second := newHeldAdapter(nil), newHeldAdapter(nil)
		startHeldSend(t, e, first, "r_1")
		off := []ChannelRuntime{{ID: "ch"}}
		firstStopped := async(func() { _ = e.SetChannels(off) })
		waitUntil(t, e, "the first stop", func() bool { return e.retiring["ch"] != nil })
		if err := e.SetChannels([]ChannelRuntime{{ID: "ch", Enabled: true, Adapter: second}}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, second.started, "the second send never started")
		successor := e.workers["ch"]
		secondStopped := async(func() { _ = e.SetChannels(off) })
		waitUntil(t, e, "the second stop", func() bool { return e.retiring["ch"] == successor })
		close(first.release)
		waitFor(t, firstStopped, "the first worker never finished")
		waitUntil(t, e, "the second worker staying known", func() bool { return e.retiring["ch"] == successor })
		close(second.release)
		waitFor(t, secondStopped, "the second worker never finished")
		wantOutcomes(t, dir, "r_1", "ok")
	})
}

// A script that is done can keep the exec adapter waiting for a child it left
// behind. A send cut off just then can still report success, and has to be in time
// to be recorded, or the message goes out again.
func TestCutOffOutlastsTheSlowestAdapter(t *testing.T) {
	a, err := adapter.New("exec", "ch", func(v any) error {
		_, err := toml.Decode("command = \"/bin/sh\"\nargs = [\"-c\", \"sleep 5 & exit 0\"]", v)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_ = a.Send(context.Background(), note("r_1"))
	if d := time.Since(start); d >= cutOffGrace {
		t.Errorf("answered %v after the script was done, cutOffGrace is %v", d, cutOffGrace)
	}
}

// Clearing the file away by hand settles nothing, and the upstream has answered.
func TestMessageRemovedByHandWhileSendingIsSettled(t *testing.T) {
	for want, verdict := range map[string]error{"ok": nil, "failed: 400": adapter.Permanent("400")} {
		t.Run(want, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				e, _ := newTestEngine(t, dir)
				fa := newHeldAdapter(verdict)
				startHeldSend(t, e, fa, "r_1")
				if err := os.RemoveAll(filepath.Join(dir, "spool", "ch")); err != nil {
					t.Fatal(err)
				}
				close(fa.release)
				e.Shutdown(5 * time.Second)
				wantOutcomes(t, dir, "r_1", want)
			})
		})
	}
}

// A crash part-way through a write leaves its temp file, alert text and all.
func TestStrayTempFilesAreSwept(t *testing.T) {
	stray := func(t *testing.T, dir string) string {
		t.Helper()
		ch := filepath.Join(dir, "spool", "ch")
		if err := os.MkdirAll(ch, 0o700); err != nil {
			t.Fatal(err)
		}
		tmp := filepath.Join(ch, "1-00000000000000000001-r_x.json.tmp")
		if err := os.WriteFile(tmp, []byte("half"), 0o600); err != nil {
			t.Fatal(err)
		}
		return tmp
	}
	t.Run("when the spool opens", func(t *testing.T) {
		dir := t.TempDir()
		tmp := stray(t, dir)
		e, _ := newTestEngine(t, dir)
		if err := e.SetChannels([]ChannelRuntime{{ID: "ch", Enabled: true, Adapter: &fakeAdapter{}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(tmp); !os.IsNotExist(err) {
			t.Errorf("still there (%v)", err)
		}
	})
	t.Run("but not one being written", func(t *testing.T) {
		dir := t.TempDir()
		sp, err := newSpool(dir)
		if err != nil {
			t.Fatal(err)
		}
		live := filepath.Join(dir, "1-00000000000000000001-r_x.json"+tempSuffix)
		if err := os.WriteFile(live, []byte("half"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := newSpool(dir); err != nil {
			t.Fatal(err)
		}
		sp.sweepTemp()
		if _, err := os.Stat(live); err != nil {
			t.Error(err)
		}
	})
	t.Run("when the channel is gone", func(t *testing.T) {
		dir := t.TempDir()
		tmp := stray(t, dir)
		e, _ := newTestEngine(t, dir)
		if err := e.SetChannels([]ChannelRuntime{{ID: "other", Enabled: true, Adapter: &fakeAdapter{}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Dir(tmp)); !os.IsNotExist(err) {
			t.Errorf("it kept the directory (%v)", err)
		}
	})
}

// An adapter that does not say what an error means has not said that trying again is
// no use.
func TestAnErrorOfNoKindIsTriedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		fa := &fakeAdapter{}
		fa.fn = func(notify.Notification) error {
			if len(fa.calls) == 1 {
				return errors.New("no idea")
			}
			return nil
		}
		w, _ := newTestWorker(t, dir, fa, testOpts(dir))
		run(t, w)
		if err := w.enqueue(note("r_1"), false); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		wantOutcomes(t, dir, "r_1", "ok")
	})
}

type stubbornAdapter struct{}

func (stubbornAdapter) Send(ctx context.Context, _ notify.Notification) error {
	<-ctx.Done()
	time.Sleep(cutOffGrace / 2)
	return nil
}

// Without the wait after a cut-off the hub would exit first, with the message still in
// the spool, and send it again at the next start.
func TestShutdownWaitsForASendThatGetsThroughAfterTheCutOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		e, _ := newTestEngine(t, dir)
		set(t, e, ChannelRuntime{ID: "ch", Enabled: true, Adapter: stubbornAdapter{}})
		enqueueOn(t, e, "r_1")
		synctest.Wait()
		e.Shutdown(time.Second)
		wantOutcomes(t, dir, "r_1", "ok")
		if n := queued(t, dir, "ch"); n != 0 {
			t.Errorf("%d messages queued for the next start, want none", n)
		}
	})
}

// Either the caller who waits is told or the log is, and only once, however many
// sweeps meet over the same message.
func TestWhatTheEngineClearsIsSettledOnce(t *testing.T) {
	dir := t.TempDir()
	e, reg := newTestEngine(t, dir)
	sp := spoolItem(t, dir, "gone", "r_waiting", time.Minute)
	spoolItem(t, dir, "gone", "r_logged", time.Minute)
	names, err := sp.list()
	if err != nil || len(names) != 2 {
		t.Fatalf("list = %v, %v", names, err)
	}
	told := reg.Add("r_waiting", []string{"gone"})
	set(t, e, ChannelRuntime{ID: "other"})

	const want = "dropped: channel removed"
	select {
	case o := <-told:
		if o.Status != want {
			t.Errorf("the caller was told %q, want %q", o.Status, want)
		}
	default:
		t.Error("the caller who waits was not told")
	}
	for _, name := range names {
		claimed, err := e.dropSpooled(sp, "gone", name, e.unownedLocked, requestIDFromName(name), "", want, "removed")
		if claimed || err != nil {
			t.Errorf("a second sweep over %s: %v, %v", name, claimed, err)
		}
	}
	wantOutcomes(t, dir, "r_waiting")
	wantOutcomes(t, dir, "r_logged", want)
	for _, r := range readLog(t, dir) {
		if r.Kind == "terminal" && r.CallerID != note("").CallerID {
			t.Errorf("%s is settled without its caller: %+v", r.RequestID, r)
		}
	}
}

// A copy that someone made of a spool, say, before they cleared it.
func TestAFolderThatIsNoChannelIsLeftAlone(t *testing.T) {
	dir := t.TempDir()
	spoolItem(t, dir, "ch (copy)", "r_1", 2*time.Hour)
	e, _ := newTestEngine(t, dir)
	set(t, e, ChannelRuntime{ID: "ch"})
	e.reapDisabled()
	wantOutcomes(t, dir, "r_1")
	if n := queued(t, dir, "ch (copy)"); n != 1 {
		t.Errorf("%d messages in the folder, want the one that was there", n)
	}
}
