package dlog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Anything can stand in the log: a crash cuts a line short, a full disk leaves a piece
// of one, somebody edits it. The good lines on both sides still have to come back, and
// the hub has to go on writing.
func FuzzLogWithJunk(f *testing.F) {
	for _, junk := range []string{
		"", "\n", "\n\n", "{", `{"ts":"2026-01-01T00:00:00Z","kind":"requ`, "null\n", "[]\n", "{}\n", "\x00\xff\n", "\r\n",
		`{"ts":"2026-13-01T00:00:00Z","kind":"request"}` + "\n",
		`{"ts":"9999-12-31T23:59:59Z","kind":"request","requestId":"x","channels":{"a":"ok"}}` + "\n",
		`{"kind":"request","channels":{"":""}}` + "\n" + `{"kind":"terminal"}` + "\n" + `{"kind":"terminal"}` + "\n",
		`{"ts":"0001-01-01T00:00:00Z","kind":"terminal","requestId":"x","channel":"a","outcome":"ok"}`,
		`{"kind":"request","kind":"terminal","ts":null,"channels":null}`,
	} {
		f.Add([]byte(junk), uint16(0))
		f.Add([]byte(junk), uint16(40))
	}
	f.Fuzz(func(t *testing.T, junk []byte, window uint16) {
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
		defer slog.SetDefault(old)
		if bytes.Contains(junk, []byte("good")) {
			t.Skip() // it speaks of the good ones
		}
		var file bytes.Buffer
		now := time.Now().UTC().Add(-time.Hour)
		for _, r := range []Record{
			{Time: now, Kind: "request", RequestID: "good_1", CallerID: "c", Title: "one", Channels: map[string]string{"a": "queued", "b": "ok"}},
			{Time: now.Add(time.Second), Kind: "terminal", RequestID: "good_1", Channel: "a", Outcome: "ok"},
		} {
			if err := json.NewEncoder(&file).Encode(r); err != nil {
				t.Fatal(err)
			}
		}
		file.Write(junk)
		path := filepath.Join(t.TempDir(), "delivery.log")
		if err := os.WriteFile(path, file.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		l, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		l.Append(Record{Kind: "request", RequestID: "good_2", Title: "two", Channels: map[string]string{"a": "ok"}})

		good := func(p Page) string {
			got := map[string]string{}
			for _, d := range p.Deliveries {
				if d.RequestID != "good_1" && d.RequestID != "good_2" {
					continue
				}
				key := d.RequestID + " " + d.Channel
				if _, twice := got[key]; twice {
					t.Errorf("%s comes back twice", key)
				}
				got[key] = d.Title + " " + d.Outcome
			}
			return fmt.Sprint(got)
		}
		all, err := l.Recent(Query{})
		if err != nil {
			t.Fatal(err)
		}
		if got, want := good(all), "map[good_1 a:one ok good_1 b:one ok good_2 a:two ok]"; got != want {
			t.Errorf("read back %s, want %s", got, want)
		}
		// The junk can have any date, but nothing written after a poll is held back by it.
		since, err := l.Recent(Query{Since: now.Add(time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		if got := good(since); !strings.Contains(got, "good_2 a:two ok") {
			t.Errorf("since after the first, read back %s, without the second", got)
		}
		// Reading may start anywhere: in a character, a line or the junk. A line that is
		// whole comes back.
		st, err := l.f.Stat()
		if err != nil {
			t.Fatal(err)
		}
		last := st.Size() - int64(file.Len())
		from := last + int64(window)
		p, err := l.recent(Query{}, from, from)
		if err != nil {
			t.Fatal(err)
		}
		if got := good(p); !strings.Contains(got, "good_2 a:two ok") {
			t.Errorf("the last %d bytes give %s, and the last line has %d", from, got, last)
		}
	})
}
