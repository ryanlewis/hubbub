package httpapi

import (
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ryanlewis/hubbub/internal/dlog"
	"github.com/ryanlewis/hubbub/internal/notify"
	"github.com/ryanlewis/hubbub/internal/outbox"
)

// unwritable is a server whose spools take nothing, as on a full disk. The function
// it returns ends that.
func unwritable(t *testing.T, mode os.FileMode, upstream http.HandlerFunc) (*Server, *atomic.Int32, func()) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		upstream(w, r)
	}))
	t.Cleanup(up.Close)
	dir := t.TempDir()
	s := newTestServerWithKeys(t, dir, up.URL, "", "[dev]\nkey = \""+devKey+"\"\nchannels = [\"ntfy\"]\n")
	spool := filepath.Join(dir, "spool", "ntfy")
	if err := os.Chmod(spool, mode); err != nil {
		t.Fatal(err)
	}
	writable := func() { os.Chmod(spool, 0o700) }
	t.Cleanup(writable)
	return s, &hits, writable
}

func ntfyStatus(t *testing.T, body map[string]any) string {
	t.Helper()
	chs, _ := body["channels"].(map[string]any)
	status, _ := chs["ntfy"].(string)
	return status
}

const alert = `{"title":"disk full","message":"/ is at 100%"}`

func TestAlertThatCannotBeQueuedIsSentOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		upstream http.HandlerFunc
		code     int
		status   string // part of it
	}{
		"taken":        {func(http.ResponseWriter, *http.Request) {}, 200, "ok"},
		"refused":      {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(400) }, 502, "failed: ntfy: 400"},
		"unavailable":  {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) }, 502, "failed: outcome unknown: ntfy: 503"},
		"rate limited": {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(429) }, 502, "failed: ntfy: 429"},
		"taken, then dropped": {func(_ http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			panic(http.ErrAbortHandler)
		}, 502, "failed: outcome unknown: ntfy: "},
	} {
		t.Run(name, func(t *testing.T) {
			s, hits, _ := unwritable(t, 0o500, tc.upstream)
			rec, body := post(t, s.PublicMux(), "/v1/notify", devKey, alert)
			if got := ntfyStatus(t, body); rec.Code != tc.code || !strings.HasPrefix(got, tc.status) {
				t.Errorf("answered %d %q, want %d %q", rec.Code, got, tc.code, tc.status)
			}
			if n := hits.Load(); n != 1 {
				t.Errorf("sent %d times, want once", n)
			}
		})
	}
}

// A directory that takes no files need not be one that can be read either, one that
// belongs to another user for example.
func TestAlertIsSentWhenTheSpoolCannotBeReadEither(t *testing.T) {
	s, hits, _ := unwritable(t, 0, func(http.ResponseWriter, *http.Request) {})
	rec, body := post(t, s.PublicMux(), "/v1/notify", devKey, alert)
	if got := ntfyStatus(t, body); rec.Code != 200 || got != "ok" || hits.Load() != 1 {
		t.Errorf("answered %d %q after %d sends, want 200 ok after one", rec.Code, got, hits.Load())
	}
}

func TestTestSendThatCannotBeQueuedIsSentOnce(t *testing.T) {
	s, hits, _ := unwritable(t, 0o500, func(http.ResponseWriter, *http.Request) {})
	rec, _ := post(t, s.OpsMux(), "/test/ntfy", "", "")
	if n := hits.Load(); rec.Code != 200 || n != 1 {
		t.Errorf("answered %d after %d sends, want 200 after one", rec.Code, n)
	}
}

// The window is the promise to the caller. What the channel would have said later
// is not known, and nothing is left to find out.
func TestDirectSendEndsWithTheWindow(t *testing.T) {
	release := make(chan struct{})
	s, hits, writable := unwritable(t, 0o500, func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	defer close(release)
	s.Window = 200 * time.Millisecond
	began := time.Now()
	rec, body := post(t, s.PublicMux(), "/v1/notify", devKey, alert)
	took := time.Since(began)
	if got := ntfyStatus(t, body); rec.Code != 502 || !strings.HasPrefix(got, "failed: outcome unknown") {
		t.Errorf("answered %d %q, want 502 and an unknown outcome", rec.Code, got)
	}
	if took < s.Window || took > s.Window+2*time.Second {
		t.Errorf("answered after %v, want the %v window", took, s.Window)
	}
	writable()
	time.Sleep(100 * time.Millisecond) // nothing to wait for: it is about what does not come
	if n := hits.Load(); n != 1 {
		t.Errorf("sent %d times, want once", n)
	}
}

// What nobody waits for any more must not hold up the alerts behind it.
func TestDirectSendIsCutOffWithTheWindow(t *testing.T) {
	ended := make(chan time.Time, 1)
	s, _, _ := unwritable(t, 0o500, func(_ http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) // or the server does not notice the client leave
		<-r.Context().Done()
		ended <- time.Now()
	})
	s.Window = 200 * time.Millisecond
	began := time.Now()
	post(t, s.PublicMux(), "/v1/notify", devKey, alert)
	// Without that it would go on until attempt_timeout, a second here.
	select {
	case at := <-ended:
		if took := at.Sub(began); took > 700*time.Millisecond {
			t.Errorf("the send went on for %v, want it to end with the %v window", took, s.Window)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no send began, or it never ended")
	}
}

// One whose curl gives up on a slow server exits like this, and the server has it.
func TestScriptThatAsksForARetryMayHaveDelivered(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "hook.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncat > "+dir+"/arrived\nexit 75\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := newTestServerWithKeys(t, dir, "", "[ntfy]\ntype = \"exec\"\ncommand = \""+script+"\"\n", "[dev]\nkey = \""+devKey+"\"\nchannels = [\"ntfy\"]\n")
	spool := filepath.Join(dir, "spool", "ntfy")
	if err := os.Chmod(spool, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(spool, 0o700)
	_, body := post(t, s.PublicMux(), "/v1/notify", devKey, alert)
	if _, err := os.Stat(filepath.Join(dir, "arrived")); err != nil {
		t.Fatal(err)
	}
	if got := ntfyStatus(t, body); !strings.HasPrefix(got, "failed: outcome unknown") {
		t.Errorf("answered %q for an alert that arrived", got)
	}
}

// A 202 is a promise that the log settles. A result handed to a caller who has gone
// would be lost instead.
func TestQueuedAlertIsSettledInTheLog(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer up.Close()
	dir := t.TempDir()
	s := newTestServerWithKeys(t, dir, up.URL, "", "[dev]\nkey = \""+devKey+"\"\nchannels = [\"ntfy\"]\n")
	s.Window = 50 * time.Millisecond
	rec, body := post(t, s.PublicMux(), "/v1/notify", devKey, alert)
	close(release)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("answered %d %v, want 202", rec.Code, body)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		log, err := os.ReadFile(filepath.Join(dir, "delivery.log"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(log), `"kind":"terminal"`) {
			lines := readLog(t, filepath.Join(dir, "keys.toml"))
			if last := lines[len(lines)-1]; last["callerId"] != "dev" {
				t.Errorf("the line that settles it does not name its sender: %v", last)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no terminal line; the log is\n%s", log)
		}
	}
}

func TestDirectSendWaitsOutARateLimitLikeAnyOther(t *testing.T) {
	s, hits, _ := unwritable(t, 0o500, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(429) })
	post(t, s.PublicMux(), "/v1/notify", devKey, alert)
	began := time.Now()
	rec, body := post(t, s.PublicMux(), "/v1/notify", devKey, alert)
	if got := ntfyStatus(t, body); rec.Code != 502 || !strings.Contains(got, "not sent") {
		t.Errorf("answered %d %q, want 502 and not sent", rec.Code, got)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("%d connections, want 1", n)
	}
	if took := time.Since(began); took > s.Window/2 {
		t.Errorf("took %v to say so", took)
	}
}

// Each caller gets the result of its own alert, within its own window.
func TestDirectSendsTakeTurns(t *testing.T) {
	s, hits, _ := unwritable(t, 0o500, func(http.ResponseWriter, *http.Request) {
		time.Sleep(150 * time.Millisecond)
	})
	s.Window = 500 * time.Millisecond
	mux := s.PublicMux()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var ok, unknown, unsent int
	for range 8 {
		wg.Go(func() {
			rec, body := post(t, mux, "/v1/notify", devKey, alert)
			got := ntfyStatus(t, body)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case rec.Code == 200 && got == "ok":
				ok++
			case rec.Code == 502 && strings.HasPrefix(got, "failed: outcome unknown"):
				unknown++
			case rec.Code == 502 && strings.HasPrefix(got, "failed: "):
				unsent++ // no turn, or out of time before it had a connection
			default:
				t.Errorf("answered %d %q", rec.Code, got)
			}
		})
	}
	wg.Wait()
	if ok == 0 || unsent == 0 {
		t.Errorf("%d ok, %d unknown, %d not sent; want some of the first and last", ok, unknown, unsent)
	}
	if n := int(hits.Load()); n < ok || n > ok+unknown {
		t.Errorf("%d reached the server, but %d were reported ok and %d unknown", n, ok, unknown)
	}
}

// The delivery log is as a rule on the disk that is full.
func TestResultIsTrueWithoutADeliveryLog(t *testing.T) {
	s, hits, _ := unwritable(t, 0o500, func(http.ResponseWriter, *http.Request) {})
	full, err := dlog.Open("/dev/full")
	if err != nil {
		t.Skip("no /dev/full here")
	}
	defer full.Close()
	s.Log = full
	rec, body := post(t, s.PublicMux(), "/v1/notify", devKey, alert)
	if got := ntfyStatus(t, body); rec.Code != 200 || got != "ok" || hits.Load() != 1 {
		t.Errorf("answered %d %q after %d sends, want 200 ok after one", rec.Code, got, hits.Load())
	}
}

func TestOnlyTheChannelThatCannotQueueSendsDirectly(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer up.Close()
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) }))
	defer down.Close()
	dir := t.TempDir()
	s := newTestServerWithKeys(t, dir, "",
		"[a]\ntype = \"ntfy\"\nserver = \""+up.URL+"\"\ntopic = \"t\"\n[b]\ntype = \"ntfy\"\nserver = \""+down.URL+"\"\ntopic = \"t\"\n",
		"[dev]\nkey = \""+devKey+"\"\nchannels = [\"a\", \"b\"]\n")
	spool := filepath.Join(dir, "spool", "a")
	if err := os.Chmod(spool, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(spool, 0o700)
	rec, body := post(t, s.PublicMux(), "/v1/notify", devKey, alert)
	chs, _ := body["channels"].(map[string]any)
	if rec.Code != 207 || chs["a"] != "ok" || chs["b"] != "queued" {
		t.Errorf("answered %d %v, want 207 with a ok and b queued", rec.Code, chs)
	}
}

// The outbox can lack a channel that the config has, for as long as a reload takes.
// Nothing holds the alert then, so the sender has to hear that it is on its own.
func TestAlertForAChannelWithoutAWorkerIsNotCalledQueued(t *testing.T) {
	s := newTestServer(t, "http://unused.invalid", "")
	if err := s.Engine.SetChannels(nil); err != nil {
		t.Fatal(err)
	}
	rec, body := post(t, s.PublicMux(), "/v1/notify", devKey, alert)
	if got := ntfyStatus(t, body); rec.Code != http.StatusBadGateway || !strings.HasPrefix(got, "failed: not queued") {
		t.Errorf("answered %d %q, want 502 and failed: not queued", rec.Code, got)
	}
}

type sendFunc func(context.Context, notify.Notification) error

func (f sendFunc) Send(ctx context.Context, n notify.Notification) error { return f(ctx, n) }

// A send that finishes as the window closes can go either way, but not both and not
// neither: "queued" is a promise that the log settles, and any other answer is the
// only record there is.
func TestSendThatFinishesAsTheWindowClosesIsReportedOnce(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		s := newTestServerWithKeys(t, dir, "http://unused.invalid", "", "[dev]\nkey = \""+devKey+"\"\nchannels = [\"ntfy\"]\n")
		s.Rate = NewRateLimiter(0, time.Hour) // no cap
		if err := s.Engine.SetChannels([]outbox.ChannelRuntime{{ID: "ntfy", Enabled: true, Adapter: sendFunc(
			func(context.Context, notify.Notification) error { time.Sleep(s.Window); return nil })}}); err != nil {
			t.Fatal(err)
		}
		queued := map[any]bool{}
		for range 200 {
			rec, body := post(t, s.PublicMux(), "/v1/notify", devKey, alert)
			switch rec.Code {
			case http.StatusAccepted:
				queued[body["requestId"]] = true
			case http.StatusOK:
			default:
				t.Fatalf("answered %d %v", rec.Code, body)
			}
			time.Sleep(time.Second) // past the pause between two sends
		}
		settled := map[any]bool{}
		for _, l := range readLog(t, filepath.Join(dir, "keys.toml")) {
			if l["kind"] == "terminal" {
				settled[l["requestId"]] = true
			}
		}
		if !maps.Equal(queued, settled) {
			t.Errorf("%d answered as queued, %d settled in the log", len(queued), len(settled))
		}
		s.Engine.Shutdown(time.Second)
	})
}
