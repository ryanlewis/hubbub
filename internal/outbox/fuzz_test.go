package outbox

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ryanlewis/hubbub/internal/adapter"
	"github.com/ryanlewis/hubbub/internal/dlog"
	"github.com/ryanlewis/hubbub/internal/metrics"
	"github.com/ryanlewis/hubbub/internal/notify"
)

// verdictAdapter sends one request id and answers everything else with a verdict.
type verdictAdapter struct {
	good    string
	verdict error
	others  int
}

func (v *verdictAdapter) Send(_ context.Context, n notify.Notification) error {
	if n.RequestID == v.good {
		return nil
	}
	v.others++
	return v.verdict
}

// A spool directory can hold anything: what an older version wrote, a file that a crash
// or a hand left there. None of it may stop the alerts behind it, or stay for good
// without a word in the log.
//
// It runs in a bubble, so that the time in which a message has to be settled can pass.
// Its clock starts in 2000, and the worker so many minutes later: the dates in the file
// can be any time ahead of that or behind it.
func FuzzSpoolFile(f *testing.F) {
	const attempted = `{"notification":{"title":"t","message":"m","requestId":"r_1"},"channel":"ch","attempts":2,`
	for _, seed := range []struct{ name, data string }{
		{"1-00000946684800000000-r_1", `{"notification":{"title":"t","message":"m","requestId":"r_1"},"enqueuedAt":"2000-01-01T00:00:00Z"}`},
		{"1-00000946684800000000-r_1", attempted + `"notBefore":"2000-01-01T00:01:00Z","attemptedAt":"2000-01-01T00:00:00Z","enqueuedAt":"2000-01-01T00:00:00Z"}`},
		{"0-00000946684800000000-r_1", attempted + `"notBefore":"2000-01-01T00:01:00Z","attemptedAt":"2000-01-01T00:00:00Z","parkedUntil":"2000-01-01T00:02:00Z","refusals":3,"enqueuedAt":"2000-01-01T00:00:00Z"}`},
		{"1-1-r_1", attempted + `"enqueuedAt":"1999-01-01T00:00:00Z"}`},
		{"1-00000946684800000000-r_1", ""}, {"1-00000946684800000000-r_1", "{"}, {"1-x-r_1", "\x00\xff"}, {"notes", "[]"}, {"1-2-\xff\n", "nope"},
		{"1-1-r_1", "{}"}, {"1-1-r_1", "null"},
		// Not before 2002, with a few minutes left.
		{"1-00000946684800000000-r_1", attempted + `"notBefore":"2002-01-01T00:01:00Z","enqueuedAt":"2000-01-01T00:00:00Z"}`},
		// Dated ahead of the clock, or not: that depends on the minutes.
		{"1-00000946685100000000-r_1", `{"notification":{"title":"t","message":"m","requestId":"r_1"},"enqueuedAt":"2000-01-01T00:05:00Z"}`},
		{"1-01893456000000000000-r_1", attempted + `"notBefore":"2030-01-01T00:00:30Z","attemptedAt":"2030-01-01T00:00:00Z","enqueuedAt":"2030-01-01T00:00:00Z"}`},
		{"1-01893456000000000000-r_1", attempted + `"notBefore":"2030-01-01T00:02:00Z","attemptedAt":"2030-01-01T00:00:00Z","parkedUntil":"2030-01-01T00:02:00Z","refusals":3,"enqueuedAt":"2030-01-01T00:00:00Z"}`},
	} {
		for verdict := range byte(3) {
			for _, minutes := range []uint16{0, 4, 12} {
				f.Add(seed.name, []byte(seed.data), verdict, minutes)
			}
		}
	}
	f.Fuzz(func(t *testing.T, name string, data []byte, verdict byte, minutes uint16) {
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
		defer slog.SetDefault(old)

		dir := t.TempDir()
		spoolDir := filepath.Join(dir, "ch")
		if err := os.Mkdir(spoolDir, 0o700); err != nil {
			t.Fatal(err)
		}
		// Only what ends in .json is a message to the spool.
		file := filepath.Join(spoolDir, name+".json")
		if filepath.Dir(file) != spoolDir || os.WriteFile(file, data, 0o600) != nil {
			t.Skip() // no file can have that name
		}
		var it Item
		parses := json.Unmarshal(data, &it) == nil

		synctest.Test(t, func(t *testing.T) {
			time.Sleep(time.Duration(minutes) * time.Minute)
			good := note("r_good")
			if it.Notification.RequestID == good.RequestID || strings.Contains(name, good.RequestID) {
				return
			}
			answers := []error{nil, adapter.Permanent("no"), adapter.Retryable("later")}
			fa := &verdictAdapter{good: good.RequestID, verdict: answers[int(verdict)%len(answers)]}
			opts := Options{SpoolDir: dir, TTL: 5 * time.Minute, CapPerChannel: 100, DrainPace: time.Second, AttemptTimeout: time.Second}
			log, err := dlog.Open(filepath.Join(dir, "delivery.log"))
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()
			sp, err := newSpool(spoolDir)
			if err != nil {
				t.Fatal(err)
			}
			w := newWorker(t.Context(), ChannelRuntime{ID: "ch", Enabled: true, Adapter: fa}, sp, opts, NewRegistry(), log, metrics.New())
			if err := w.enqueue(good, false); err != nil {
				t.Fatal(err)
			}
			go w.run()
			defer func() { w.stop(); <-w.done }()
			time.Sleep(opts.TTL + time.Minute)
			synctest.Wait()

			var forGood, forFile []dlog.Record
			for _, r := range readLog(t, dir) {
				if r.RequestID == good.RequestID {
					forGood = append(forGood, r)
				} else {
					forFile = append(forFile, r)
				}
			}
			// A rate limit in the file holds the whole channel, as it is meant to.
			parked := parses && it.Attempts != 0 && !it.ParkedUntil.IsZero()
			if len(forGood) != 1 || forGood[0].Outcome != "ok" && !(parked && forGood[0].Outcome == "dropped: expired") {
				t.Errorf("the good alert ended as %+v", forGood)
			}
			// Whatever its dates say, no worker has it for longer than the TTL.
			if _, err := os.Lstat(file); err == nil {
				t.Fatalf("still in the spool a minute after it was due to expire, and the log has %+v", forFile)
			}
			if len(forFile) != 1 || forFile[0].Kind != "terminal" || forFile[0].Outcome == "" {
				t.Fatalf("gone from the spool, and the log has %+v", forFile)
			}
			// The id is how anyone finds out which alert it was.
			if known := requestIDFromName(name + ".json"); forFile[0].RequestID == "" && (known != "" || parses && it.Notification.RequestID != "") {
				t.Errorf("settled without a request id: %+v", forFile[0])
			}
			if forFile[0].Outcome == "ok" && fa.others != 1 {
				t.Errorf("delivered, and sent %d times", fa.others)
			}
		})
	})
}
