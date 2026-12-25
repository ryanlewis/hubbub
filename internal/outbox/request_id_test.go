package outbox

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ryanlewis/hubbub/internal/metrics"
)

// The request id in the log is how anyone finds out which alert was given up. A file
// that parses can still have none, and then its name does.
func TestAFileWithoutARequestIDIsSettledUnderItsName(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339)
	fresh := `{"notification":{"title":"t","message":"m"},"enqueuedAt":"` + now + `"}`
	for _, tc := range []struct{ name, spool, data, id, outcome string }{
		{"empty", "in use", `{}`, "r_name", "dropped: expired"},
		{"null", "in use", `null`, "r_name", "dropped: expired"},
		{"delivered", "in use", fresh, "r_name", "ok"},
		{"with an id", "in use", `{"notification":{"requestId":"r_file"}}`, "r_file", "dropped: expired"},
		{"empty", "parked", `{}`, "r_name", "dropped: expired"},
		{"with an id", "parked", `{"notification":{"requestId":"r_file"}}`, "r_file", "dropped: expired"},
		{"empty", "purged", `{}`, "r_name", "dropped: channel removed"},
		{"with an id", "purged", `{"notification":{"requestId":"r_file"}}`, "r_file", "dropped: channel removed"},
	} {
		t.Run(tc.spool+", "+tc.name, func(t *testing.T) {
			dir := t.TempDir()
			opts, log := testOpts(filepath.Join(dir, "spool")), testLogger(t, dir)
			spoolDir := filepath.Join(opts.SpoolDir, "ch")
			if err := os.MkdirAll(spoolDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(spoolDir, "1-00000000000000000001-r_name.json"), []byte(tc.data), 0o600); err != nil {
				t.Fatal(err)
			}
			switch tc.spool {
			case "in use":
				sp, err := newSpool(spoolDir)
				if err != nil {
					t.Fatal(err)
				}
				fa := &fakeAdapter{}
				workOff(newWorker(t.Context(), ChannelRuntime{ID: "ch", Enabled: true, Adapter: fa}, sp, opts, NewRegistry(), log, metrics.New()))
				// The name is not good enough to go out: see requestIDOf.
				if tc.outcome == "ok" && (len(fa.calls) != 1 || fa.calls[0] != "") {
					t.Errorf("sent as %q, want one without an id", fa.calls)
				}
			case "parked":
				e, _ := newTestEngineWith(t, opts, log)
				e.expireSpool("ch")
			case "purged":
				e, _ := newTestEngineWith(t, opts, log)
				if err := e.SetChannels([]ChannelRuntime{{ID: "other"}}); err != nil {
					t.Fatal(err)
				}
			}
			recs := readLog(t, dir)
			if len(recs) != 1 || recs[0].RequestID != tc.id || recs[0].Outcome != tc.outcome {
				t.Errorf("logged %+v, want one line with %q for %q", recs, tc.outcome, tc.id)
			}
		})
	}
}
