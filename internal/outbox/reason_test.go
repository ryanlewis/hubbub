package outbox

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ryanlewis/hubbub/internal/adapter"
	"github.com/ryanlewis/hubbub/internal/notify"
)

// An alert that is retried until it expires ends as "dropped: expired", which says
// nothing about the cause. Saying it at every attempt would fill the log in an outage.
func TestWhyAnAlertIsRetriedIsLoggedOnce(t *testing.T) {
	busy, limit := adapter.Retryable("503 busy\nfor now"), adapter.RateLimited(time.Now(), "429 slow down")
	const restart, fixed = "restart", "settings changed"
	for name, steps := range map[string][]any{
		"every attempt fails": {busy, busy, busy},
		"across a restart":    {busy, restart, busy},
		"after a rate limit":  {limit, busy, busy},
		"before one":          {busy, limit, busy},
		"after limits":        {limit, limit, limit, busy, busy},
		"after limits met with settings since changed": {limit, limit, fixed, busy, busy},
	} {
		t.Run(name, func(t *testing.T) {
			buf := logged(t)
			dir := t.TempDir()
			var verdict error
			fa := &fakeAdapter{fn: func(notify.Notification) error { return verdict }}
			w, _ := newTestWorker(t, dir, fa, testOpts(dir)) // worker NOT running
			enqueueAll(t, w, "r_1")
			tries := 0
			for _, step := range steps {
				switch step := step.(type) {
				case error:
					verdict = step
					workOff(w)
					tries++
					pass(t, w, 6*time.Minute)
				case string:
					if step == restart {
						w = restarted(t, w, fa)
						continue
					}
					ch := ChannelRuntime{ID: "ch", Enabled: true, Adapter: fa}
					ch.Settings[0]++
					w.configure(ch)
				}
			}
			if len(fa.calls) != tries {
				t.Fatalf("tried %d times, want %d", len(fa.calls), tries)
			}
			var lines []string
			for line := range strings.Lines(buf.String()) {
				if strings.Contains(line, "503 busy") {
					lines = append(lines, line)
				}
			}
			if len(lines) != 1 {
				t.Fatalf("%d lines with the reason, want 1:\n%s", len(lines), buf)
			}
			for _, want := range []string{"level=WARN", "channel=ch", "requestId=r_1", `reason="503 busy for now"`} {
				if !strings.Contains(lines[0], want) {
					t.Errorf("no %s in %s", want, lines[0])
				}
			}
		})
	}
}

// Callers are told to send an alert again if its reason says "not queued", and this
// one is certain not to have gone anywhere.
func TestAChannelWithoutAWorkerSaysNotQueued(t *testing.T) {
	dir := t.TempDir()
	e, _ := newTestEngine(t, dir)
	fa := &fakeAdapter{}
	if err := os.MkdirAll(filepath.Join(dir, "spool"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "spool", "ch"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.SetChannels([]ChannelRuntime{{ID: "ch", Enabled: true, Adapter: fa}, {ID: "paused", Adapter: fa}}); err == nil {
		t.Fatal("a spool was made where a file is")
	}
	for name, id := range map[string]string{"spool cannot be made": "ch", "unknown channel": "other", "disabled": "paused"} {
		err := e.Enqueue(note("r_1"), id, false)
		if err == nil || !strings.HasPrefix(err.Error(), "not queued, and not sent: ") {
			t.Errorf("%s: %v, want it to start with \"not queued, and not sent: \"", name, err)
		}
		// There is no worker to do a direct send, so none must be asked for.
		if !errors.Is(err, ErrNoWorker) || errors.Is(err, ErrNotQueued) {
			t.Errorf("%s: %v, want ErrNoWorker and not ErrNotQueued", name, err)
		}
	}
	wantCalls(t, fa)
}
