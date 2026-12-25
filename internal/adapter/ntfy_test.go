package adapter

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/ryanlewis/hubbub/internal/notify"
)

// cfgFrom builds the Decode an adapter factory is handed. The config package
// supplies the real one; adapters never see the format themselves, so the
// test just needs something that fills their struct.
func cfgFrom(doc string) Decode {
	return func(v any) error {
		_, err := toml.Decode(doc, v)
		return err
	}
}

func ntfyFor(t *testing.T, srvURL string) Adapter {
	t.Helper()
	cfg := "server = \"" + srvURL + "\"\ntopic = \"tst\"\ntoken = \"tk_x\"\n"
	a, err := New("ntfy", "ntfy", cfgFrom(cfg))
	if err != nil {
		t.Fatal(err)
	}
	// Closing any httptest.Server also closes the idle connections of the default
	// transport. A connection counts as idle a moment before a reply without a body is
	// handed over, so with that transport a test that closes its server could turn the
	// answer of another one, running beside it, into a broken connection.
	tr := http.DefaultTransport.(*http.Transport).Clone()
	t.Cleanup(tr.CloseIdleConnections)
	a.(*ntfyAdapter).client.Transport = tr
	return a
}

func note() notify.Notification {
	return notify.Notification{
		Title: "hi", Message: "body", Priority: notify.PriorityHigh,
		Tags: []string{"a"}, RequestID: "r_test",
	}
}

func TestNtfySendOK(t *testing.T) {
	var got map[string]any
	var auth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &got)
	}))
	defer ts.Close()

	if err := ntfyFor(t, ts.URL).Send(context.Background(), note()); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got["topic"] != "tst" || got["title"] != "hi" || got["priority"] != float64(4) {
		t.Errorf("payload = %v", got)
	}
	if auth != "Bearer tk_x" {
		t.Errorf("auth header = %q", auth)
	}
}

// Urgent is the one that gets through a phone's do-not-disturb. And a server that
// takes anybody's messages can still refuse a header with an empty token.
func TestNtfySendsUrgentWithoutAToken(t *testing.T) {
	var got struct{ Priority int }
	var auth []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Values("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&got)
	}))
	defer ts.Close()

	a, n := ntfyFor(t, ts.URL), note()
	a.(*ntfyAdapter).token = ""
	n.Priority = notify.PriorityUrgent
	if err := a.Send(context.Background(), n); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got.Priority != 5 || len(auth) != 0 {
		t.Errorf("priority %d, Authorization %q; want 5 and no header", got.Priority, auth)
	}
}

func TestNtfyClassification(t *testing.T) {
	for _, tc := range []struct {
		status int
		kind   Kind
		after  string
		wait   time.Duration
	}{
		{429, KindRateLimited, "120", 2 * time.Minute},
		{429, KindRateLimited, "", 30 * time.Second},
		{500, KindRetryable, "", 0},
		{400, KindPermanent, "", 0},
		{403, KindPermanent, "", 0},
		{304, KindPermanent, "", 0}, // nowhere to go to, so no redirect, but not delivered
	} {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tc.after != "" {
				w.Header().Set("Retry-After", tc.after)
			}
			w.WriteHeader(tc.status)
		}))
		err := ntfyFor(t, ts.URL).Send(context.Background(), note())
		ts.Close()
		se, ok := err.(*SendError)
		if !ok {
			t.Fatalf("status %d: err = %v (not *SendError)", tc.status, err)
		}
		if se.Kind != tc.kind {
			t.Errorf("status %d: kind = %v, want %v", tc.status, se.Kind, tc.kind)
		}
		if d := time.Until(se.NotBefore); tc.wait > 0 && (d < tc.wait-10*time.Second || d > tc.wait) {
			t.Errorf("status %d: NotBefore in %v, want ~%v", tc.status, d, tc.wait)
		}
	}
}

// Go's default redirect policy turns a 301 into a GET and drops the body, so a
// followed redirect publishes nothing and hands back the landing page's 200 —
// which the adapter would report as delivered. Silent loss, with a success line
// in the delivery log.
func TestNtfyRefusesToFollowARedirect(t *testing.T) {
	var landed bool
	final := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		landed = true
		w.WriteHeader(http.StatusOK)
	}))
	defer final.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, final.URL, http.StatusMovedPermanently)
	}))
	defer redirector.Close()

	err := ntfyFor(t, redirector.URL).Send(context.Background(), note())
	se, ok := err.(*SendError)
	if !ok {
		t.Fatalf("err = %v, want a *SendError — a redirect must never read as success", err)
	}
	if se.Kind != KindPermanent {
		t.Errorf("kind = %v, want KindPermanent: a redirecting server= is a config error, not a blip", se.Kind)
	}
	if !strings.Contains(se.Reason, "server=") {
		t.Errorf("reason = %q, want it to say what to fix", se.Reason)
	}
	if landed {
		t.Error("the publish was forwarded to the redirect target")
	}
}

// strictNtfy refuses what a stock ntfy refuses for size, with the same
// off-by-one: a body or a message that *reaches* the limit is over it.
func strictNtfy(t *testing.T, got *ntfyPublish) string {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if len(body) >= 8192 {
			http.Error(w, "JSON body too large", http.StatusRequestEntityTooLarge)
			return
		}
		*got = ntfyPublish{}
		if err := json.Unmarshal(body, got); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		got.size = len(body)
		if len(got.Message) >= 4096 {
			http.Error(w, "attachments not allowed", http.StatusBadRequest)
		}
	}))
	t.Cleanup(ts.Close)
	return ts.URL
}

type ntfyPublish struct {
	Title, Message string
	Tags           []string
	size           int
}

// A size refusal is a 4xx, so it is permanent: the alert is dropped, not
// retried. Everything ingest accepts has to fit, whatever it is made of.
func TestNtfyFitsEveryAcceptedMessage(t *testing.T) {
	const marker = "…[truncated]"
	fill := func(s string, n int) string { return strings.Repeat(s, n/len(s)) }
	maxTags := make([]string, notify.MaxTags)
	for i := range maxTags {
		maxTags[i] = fill(`"`, notify.MaxTagLen)
	}

	for _, tc := range []struct {
		name, title, message string
		tags                 []string
		cut                  bool
	}{
		{name: "one byte under the message limit", message: fill("a", 4095)},
		{name: "at the message limit", message: fill("a", 4096), cut: true},
		{name: "emoji", message: fill("🔥", 4096), cut: true},
		{name: "replacement characters", message: fill("\uFFFD", 4096)},
		{name: "angle brackets", message: fill("<", 4095)},
		{name: "ampersands", message: fill("&", 4095)},
		{name: "xml log", message: fill("<item id=\"1\">a & b</item>\n", 4000)},
		{name: "quotes", message: fill(`"`, 4096), cut: true},
		{name: "backslashes", message: fill(`\`, 4096), cut: true},
		{name: "newlines", message: "x" + fill("\n", 4095), cut: true},
		{name: "tabs", message: "x" + fill("\t", 4095), cut: true},
		{name: "line separators", message: "x" + fill("\u2028", 4095), cut: true},
		{name: "quotes only at the front", message: fill(`"`, 3000) + fill("a", 1096),
			title: fill(`"`, notify.MaxTitleLen), tags: maxTags, cut: true},
		{name: "largest title and tags", message: "disk full",
			title: fill(`"`, notify.MaxTitleLen), tags: maxTags},
		{name: "largest everything", message: fill(`"`, 4096),
			title: fill(`"`, notify.MaxTitleLen), tags: maxTags, cut: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := note()
			n.Message, n.Tags = tc.message, tc.tags
			if tc.title != "" {
				n.Title = tc.title
			}
			if err := n.Validate(); err != nil {
				t.Fatalf("ingest would refuse this, so it proves nothing: %v", err)
			}
			var got ntfyPublish
			if err := ntfyFor(t, strictNtfy(t, &got)).Send(context.Background(), n); err != nil {
				t.Fatalf("Send: %v", err)
			}
			if got.Title != n.Title || strings.Join(got.Tags, ",") != strings.Join(n.Tags, ",") {
				t.Errorf("title or tags changed; only the message may give")
			}
			if !tc.cut {
				if got.Message != n.Message {
					t.Errorf("message changed: %d bytes became %d", len(n.Message), len(got.Message))
				}
				return
			}
			kept, marked := strings.CutSuffix(got.Message, marker)
			if !marked || !strings.HasPrefix(n.Message, kept) || strings.ContainsRune(kept, '\uFFFD') {
				t.Errorf("want a clean prefix and the marker, got %d bytes ending %q", len(got.Message), got.Message[len(got.Message)-20:])
			}
			// Cut to fit, not to be safe: what is dropped is the end of an alert.
			if len(got.Message) < 4095-8 && got.size < 8191-32 {
				t.Errorf("cut to %d bytes (JSON %d) with room to spare", len(got.Message), got.size)
			}
		})
	}
}

// The other side of the same limit: a body one byte inside it is accepted
// today, and must not start losing its tail to a margin.
func TestNtfyLeavesAFullBodyAlone(t *testing.T) {
	var got ntfyPublish
	a := ntfyFor(t, strictNtfy(t, &got))
	n := note()
	n.Message = strings.Repeat(`"`, 4000)
	if err := a.Send(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	room := 8191 - got.size
	n.Message += strings.Repeat(`"`, room/2) + strings.Repeat("a", room%2)
	if err := a.Send(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	if got.size != 8191 || got.Message != n.Message {
		t.Errorf("JSON %d bytes, message intact = %v; want 8191 and intact", got.size, got.Message == n.Message)
	}
}

func TestNtfyRejectsMissingTopic(t *testing.T) {
	if _, err := New("ntfy", "x", cfgFrom("")); err == nil {
		t.Error("missing topic must fail validation")
	}
}

func TestParseRetryAfter(t *testing.T) {
	if d := ParseRetryAfter("60", time.Second); d != 60*time.Second {
		t.Errorf("delta-seconds: %v", d)
	}
	if d := ParseRetryAfter("", 7*time.Second); d != 7*time.Second {
		t.Errorf("fallback: %v", d)
	}
	if d := ParseRetryAfter("garbage", 7*time.Second); d != 7*time.Second {
		t.Errorf("garbage fallback: %v", d)
	}
}

// A Retry-After of 0, or an HTTP-date already in the past (a few seconds of
// clock skew is enough), must not mean "retry immediately" against the server
// that just throttled us.
func TestParseRetryAfterNonPositiveFallsBack(t *testing.T) {
	const fallback = 30 * time.Second
	past := time.Now().Add(-time.Minute).UTC().Format(http.TimeFormat)
	for _, v := range []string{"0", "-5", past, "", "garbage"} {
		if got := ParseRetryAfter(v, fallback); got != fallback {
			t.Errorf("ParseRetryAfter(%q) = %v, want the %v fallback", v, got, fallback)
		}
	}
	if got := ParseRetryAfter("12", fallback); got != 12*time.Second {
		t.Errorf("ParseRetryAfter(\"12\") = %v, want 12s (a real delay is still honoured)", got)
	}
}

// A number of seconds that no Duration can hold is as long as one can be, up to where
// the caller caps it. It must not come out as a short wait.
func TestParseRetryAfterTooLongIsNotShort(t *testing.T) {
	const fallback = 30 * time.Second
	for _, v := range []string{"9223372036", "9223372037", "18446744074", "+18446744074", "9223372036854775807", "99999999999999999999"} {
		if got := ParseRetryAfter(v, fallback); got < 290*365*24*time.Hour {
			t.Errorf("ParseRetryAfter(%q) = %v", v, got)
		}
	}
	// Too long and not a number either.
	for _, v := range []string{"20000000000000000000A", "20000000000000000000+", "-99999999999999999999", "1.5", "+"} {
		if got := ParseRetryAfter(v, fallback); got != fallback {
			t.Errorf("ParseRetryAfter(%q) = %v, want the %v fallback", v, got, fallback)
		}
	}
}
