package outbox

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ryanlewis/hubbub/internal/adapter"
	"github.com/ryanlewis/hubbub/internal/notify"
)

// confirmAdapter hands each message over at once and then waits for the upstream
// to confirm it, for a minute at most, as smtp does.
type confirmAdapter struct {
	fakeAdapter
	takes time.Duration
}

func (c *confirmAdapter) Send(ctx context.Context, n notify.Notification) error {
	_ = c.fakeAdapter.Send(ctx, n)
	ctx, cancel := adapter.FinalWait(ctx, time.Minute)
	defer cancel()
	select {
	case <-time.After(c.takes):
		return nil
	case <-ctx.Done():
		return adapter.Retryable("%v", ctx.Err())
	}
}

// confirmHub is a running channel on simulated time, with 10s for an attempt.
func confirmHub(t *testing.T, a adapter.Adapter) (*Engine, *Registry, string) {
	t.Helper()
	return directHub(t, a, func(o *Options) { o.AttemptTimeout, o.TTL = 10*time.Second, 6*time.Hour })
}

func TestASlowConfirmationIsWaitedFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, quick := &confirmAdapter{takes: 40 * time.Second}, &fakeAdapter{}
		e, _, dir := confirmHub(t, a)
		set(t, e, ChannelRuntime{ID: "ch", Enabled: true, Adapter: a}, ChannelRuntime{ID: "other", Enabled: true, Adapter: quick})
		enqueueOn(t, e, "r_1", "r_2")
		if err := e.Enqueue(note("o_1"), "other", false); err != nil {
			t.Fatal(err)
		}

		time.Sleep(39 * time.Second)
		wantCalls(t, &a.fakeAdapter, "r_1")
		wantOutcomes(t, dir, "o_1", "ok") // another channel does not wait
		time.Sleep(2 * time.Second)
		wantOutcomes(t, dir, "r_1", "ok")
		time.Sleep(time.Hour)
		wantCalls(t, &a.fakeAdapter, "r_1", "r_2")
		wantOutcomes(t, dir, "r_2", "ok")
		e.Shutdown(time.Minute)
	})
}

func TestAMissingConfirmationIsTriedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &confirmAdapter{takes: 24 * time.Hour}
		e, _, dir := confirmHub(t, a)
		enqueueOn(t, e, "r_1")
		time.Sleep(61*time.Second + backoff(1) - 2*time.Second)
		wantCalls(t, &a.fakeAdapter, "r_1")
		time.Sleep(2 * time.Second)
		wantCalls(t, &a.fakeAdapter, "r_1", "r_1")
		wantOutcomes(t, dir, "r_1")
		e.Shutdown(time.Second)
	})
}

func TestADirectSendIsNotGivenTheConfirmationWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &confirmAdapter{takes: 5 * time.Second}
		e, reg, _ := confirmHub(t, a)
		began := time.Now()
		if got := sendDirect(t, e, reg, "d_1", 2*time.Second)(); !strings.HasPrefix(got, "failed: outcome unknown: ") {
			t.Errorf("ended %q, want an unknown outcome", got)
		}
		if took := time.Since(began); took != 2*time.Second {
			t.Errorf("the caller waited %v, want its window of 2s", took)
		}
		// The channel is free again.
		if got := sendDirect(t, e, reg, "d_2", 6*time.Second)(); got != "ok" {
			t.Errorf("the next one ended %q", got)
		}
		e.Shutdown(time.Minute)
	})
}

// A stop does not give the confirmation its full wait. What it cuts off is sent
// again if the channel is still there.
func TestStoppingDuringAConfirmationWait(t *testing.T) {
	for name, tc := range map[string]struct {
		stop  func(t *testing.T, e *Engine)
		grace time.Duration
		want  []string
	}{
		"shutdown": {func(_ *testing.T, e *Engine) { e.Shutdown(11 * time.Second) }, 11 * time.Second, nil},
		"disabled": {func(t *testing.T, e *Engine) { set(t, e, ChannelRuntime{ID: "ch"}) }, stopGrace, nil},
		"removed":  {func(t *testing.T, e *Engine) { set(t, e, ChannelRuntime{ID: "other"}) }, stopGrace, []string{"dropped: channel removed"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &confirmAdapter{takes: 50 * time.Second}
				e, _, dir := confirmHub(t, a)
				enqueueOn(t, e, "r_1", "r_2")
				time.Sleep(20 * time.Second)
				began := time.Now()
				tc.stop(t, e)
				if took := time.Since(began); took != tc.grace {
					t.Errorf("took %v, want %v", took, tc.grace)
				}
				wantCalls(t, &a.fakeAdapter, "r_1")
				wantOutcomes(t, dir, "r_1", tc.want...)
				wantOutcomes(t, dir, "r_2", tc.want...)
				if tc.want != nil {
					return
				}
				sp := &spool{dir: filepath.Join(dir, "spool", "ch")}
				names, _ := sp.list()
				if len(names) != 2 {
					t.Fatalf("%d messages spooled, want both", len(names))
				}
				if it, err := sp.load(names[0]); err != nil || it.Attempts != 0 || it.NotBefore.After(time.Now()) {
					t.Errorf("item = %+v, %v; want it untouched", it, err)
				}
			})
		})
	}
}
