package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ryanlewis/hubbub/internal/notify"
	"github.com/ryanlewis/hubbub/internal/outbox"
)

// keepAdapter takes every message and keeps it.
type keepAdapter struct {
	mu  sync.Mutex
	got []notify.Notification
}

func (k *keepAdapter) Send(_ context.Context, n notify.Notification) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.got = append(k.got, n)
	return nil
}

func (k *keepAdapter) take() []notify.Notification {
	k.mu.Lock()
	defer k.mu.Unlock()
	got := k.got
	k.got = nil
	return got
}

// The body is the one input that a caller writes freely. Whatever it holds, the answer
// is JSON under a status that a script can go by, and only what is clean and within the
// limits is sent, to channels the key has.
func FuzzNotifyBody(f *testing.F) {
	for _, body := range []string{
		`{"title":"hi","message":"there"}`,
		`{"title":"a\u001b[31m\n","message":"b\r\n\u0000c","html":"<p>\u0007</p>","priority":" HIGH ","tags":["x\ny","\u0000"],"channels":["a","a"]}`,
		`{"title":"t","message":"m","channels":["a","b","off","gone"]}`,
		`{"title":"t","message":"m","channels":["c"]}`,
		`{"title":"t","message":"m","channels":[]}`, `{"title":"t","message":"m","channels":null}`,
		`{"title":"t","message":"m","channels":[null]}`, `{"title":"t","message":"m","channels":"a"}`,
		`{"title":"t","message":"m","channels":["c"],"CHANNELS":["a"]}`,
		`{"title":"t","message":"m","priority":"shouty"}`, `{"title":"t","message":"m","x":1}`,
		`{"title":"\ud800","message":"` + "\xff\xfe" + `"}`, `{"title":" ","message":"m"}`,
		`{"title":"t","message":"m"}}`, `{"title":"t","message":"m"} {}`, `{"title":"t"`, `null`, `[]`, `"`, ``,
		`{"title":"` + strings.Repeat(`\u0416`, notify.MaxTitleLen/2) + `","message":"m"}`,
		`{"title":"t","message":"` + strings.Repeat("x", notify.MaxMessageLen+1) + `"}`,
		strings.Repeat("[", 20000),
	} {
		f.Add([]byte(body))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		discardLogs(t)
		s := newTestServerWithKeys(t, t.TempDir(), "", "[a]\ntype = \"ntfy\"\ntopic = \"t\"\n[b]\ntype = \"ntfy\"\ntopic = \"t\"\n"+
			"[c]\ntype = \"ntfy\"\ntopic = \"t\"\n[off]\ntype = \"ntfy\"\nenabled = false\n",
			"[dev]\nkey = \""+devKey+"\"\nchannels = [\"a\", \"b\", \"off\", \"gone\"]\n")
		s.Window = time.Minute // a disk that stalls must not turn an answer into a 202
		sent := map[string]*keepAdapter{"a": {}, "b": {}, "c": {}}
		rts := []outbox.ChannelRuntime{{ID: "off"}}
		for id, a := range sent {
			rts = append(rts, outbox.ChannelRuntime{ID: id, Enabled: true, Adapter: a, Settings: [32]byte{1}})
		}
		if err := s.Engine.SetChannels(rts); err != nil {
			t.Fatal(err)
		}
		defer s.Engine.SetChannels(nil)

		rec, answer := post(t, s.PublicMux(), "/v1/notify", devKey, string(body))
		if !json.Valid(rec.Body.Bytes()) || answer == nil {
			t.Fatalf("the answer is not a JSON object: %q", rec.Body)
		}
		got := map[string][]notify.Notification{}
		for id, a := range sent {
			got[id] = a.take()
		}
		if len(got["c"]) > 0 {
			t.Fatalf("sent to a channel that the key does not have")
		}
		results, _ := answer["channels"].(map[string]any)
		switch rec.Code {
		case http.StatusBadRequest, http.StatusForbidden:
			if msg, _ := answer["error"].(string); msg == "" || len(got["a"])+len(got["b"]) > 0 {
				t.Fatalf("%d %s, and sent %v", rec.Code, rec.Body, got)
			}
			return
		case http.StatusOK, http.StatusMultiStatus:
			if len(results) == 0 {
				t.Fatalf("%d without a result: %s", rec.Code, rec.Body)
			}
		default:
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		for _, id := range []string{"a", "b"} {
			want := 0
			if results[id] == "ok" {
				want = 1
			}
			if len(got[id]) != want {
				t.Fatalf("%q was sent %d times, and the answer is %s", id, len(got[id]), rec.Body)
			}
			for _, n := range got[id] {
				checkAccepted(t, n)
			}
		}
	})
}

// checkAccepted holds a message to what the README says of the fields.
func checkAccepted(t *testing.T, n notify.Notification) {
	t.Helper()
	clean := func(s, kept string, limit int) {
		if !utf8.ValidString(s) || len(s) > limit ||
			strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) && !strings.ContainsRune(kept, r) }) {
			t.Errorf("sent %d bytes, limit %d: %q", len(s), limit, s)
		}
	}
	clean(n.Title, "", 256)
	clean(n.Message, "\n\t", 4096)
	clean(n.HTML, "\n\t", 128<<10)
	for _, tag := range n.Tags {
		clean(tag, "", 64)
	}
	if strings.TrimSpace(n.Title) == "" || strings.TrimSpace(n.Message) == "" || len(n.Tags) > 16 || slices.Contains(n.Tags, "") {
		t.Errorf("sent %+v", n)
	}
	if !slices.Contains([]notify.Priority{"low", "default", "high", "urgent"}, n.Priority) {
		t.Errorf("sent with priority %q", n.Priority)
	}
}

// discardLogs keeps the service log of thousands of runs out of the output.
func discardLogs(t *testing.T) {
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
}

// A filter that a poller asked for is applied, or the poller is told. It never gets rows
// under another one than it wrote.
func FuzzRecentQuery(f *testing.F) {
	for _, raw := range []string{
		"", "limit=5", "limit=0", "limit=501", "limit=+7", "limit=5&limit=9", "limit=99999999999999999999",
		"since=2026-08-08T09:30:00Z", "since=2026-08-08T09:30:00.123%2B02:00", "since=2026-08-08T09:30:00+02:00", "since=now",
		"since=0001-01-01T00:00:00Z", "since=9999-12-31T23:59:59-23:59",
		"channel=email", "channel=%zz", "channel=a;limit=5", "chanel=a", "channel=%00%ff", "&&=", "limit=&since=&channel=",
	} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		q, err := parseRecentQuery(raw)
		if err != nil {
			return
		}
		if q.Limit < 1 || q.Limit > 500 {
			t.Errorf("limit %d from %q", q.Limit, raw)
		}
		asked, err := url.ParseQuery(raw)
		if err != nil {
			t.Fatalf("accepted %q: %v", raw, err)
		}
		for name := range asked {
			if !slices.Contains([]string{"limit", "since", "channel"}, name) {
				t.Errorf("%q in %q went by without an error", name, raw)
			}
		}
		if limit := asked.Get("limit"); limit == "" && q.Limit != 50 || limit != "" && strings.TrimLeft(limit, "+0") != fmt.Sprint(q.Limit) {
			t.Errorf("limit %d from %q", q.Limit, raw)
		}
		if q.Channel != asked.Get("channel") {
			t.Errorf("channel %q from %q", q.Channel, raw)
		}
		if since := asked.Get("since"); since != "" {
			if want, err := time.Parse(time.RFC3339, since); err != nil || !q.Since.Equal(want) {
				t.Errorf("since %v from %q", q.Since, raw)
			}
		} else if !q.Since.IsZero() {
			t.Errorf("since %v from %q", q.Since, raw)
		}
	})
}
