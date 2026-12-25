package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/ryanlewis/hubbub/internal/adapter"
	"github.com/ryanlewis/hubbub/internal/config"
	"github.com/ryanlewis/hubbub/internal/dlog"
	"github.com/ryanlewis/hubbub/internal/metrics"
	"github.com/ryanlewis/hubbub/internal/notify"
	"github.com/ryanlewis/hubbub/internal/outbox"
)

const devKey = "nh_test_key_0123456789"

// newTestServer wires the full vertical — Store → Engine → worker → ntfy
// adapter → the given upstream — with a short response window.
func newTestServer(t *testing.T, upstreamURL string, channelsTOML string) *Server {
	t.Helper()
	return newTestServerWithKeys(t, t.TempDir(), upstreamURL, channelsTOML, "[dev]\nkey = \""+devKey+"\"\nchannels = [\"ntfy\"]\n")
}

// newTestServerWithKeys is the same vertical for tests that turn on a
// permission the default caller does not have. The directory is the caller's so
// that a test can read back the delivery log this server writes.
func newTestServerWithKeys(t *testing.T, dir, upstreamURL, channelsTOML, keysTOML string) *Server {
	t.Helper()

	if channelsTOML == "" {
		channelsTOML = "[ntfy]\ntype = \"ntfy\"\nserver = \"" + upstreamURL + "\"\ntopic = \"tst\"\n"
	}
	keysPath := filepath.Join(dir, "keys.toml")
	chansPath := filepath.Join(dir, "channels.toml")
	os.WriteFile(keysPath, []byte(keysTOML), 0o600)
	os.WriteFile(chansPath, []byte(channelsTOML), 0o600)

	store, err := config.NewStore(&config.Config{KeysFile: keysPath, ChannelsFile: chansPath})
	if err != nil {
		t.Fatal(err)
	}
	logger, err := dlog.Open(filepath.Join(dir, "delivery.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { logger.Close() })

	m := metrics.New()
	reg := outbox.NewRegistry()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	engine := outbox.NewEngine(ctx, outbox.Options{
		SpoolDir:       filepath.Join(dir, "spool"),
		TTL:            time.Hour,
		CapPerChannel:  10,
		DrainPace:      time.Millisecond,
		AttemptTimeout: time.Second,
	}, reg, logger, m)
	var rts []outbox.ChannelRuntime
	for _, ch := range store.Channels().All() {
		rts = append(rts, outbox.ChannelRuntime{ID: ch.ID, Enabled: ch.Enabled, Adapter: ch.Adapter})
	}
	if err := engine.SetChannels(rts); err != nil {
		t.Fatal(err)
	}

	return &Server{
		Store:   store,
		Engine:  engine,
		Reg:     reg,
		Log:     logger,
		Metrics: m,
		Rate:    NewRateLimiter(100, time.Hour),
		Window:  500 * time.Millisecond,
	}
}

func post(t *testing.T, mux http.Handler, path, key, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var parsed map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &parsed)
	return rec, parsed
}

func TestNotifyDelivered(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer up.Close()
	s := newTestServer(t, up.URL, "")

	rec, body := post(t, s.PublicMux(), "/v1/notify", devKey, `{"title":"hi","message":"there"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body)
	}
	if body["result"] != "delivered" {
		t.Errorf("result = %v", body["result"])
	}
	chans := body["channels"].(map[string]any)
	if chans["ntfy"] != "ok" {
		t.Errorf("channels = %v", chans)
	}
	if !strings.HasPrefix(body["requestId"].(string), "r_") {
		t.Errorf("requestId = %v", body["requestId"])
	}
}

// partAdapter delivers, but not to everyone, unless it is set to all.
type partAdapter struct{ all bool }

func (p partAdapter) Send(ctx context.Context, _ notify.Notification) error {
	if !p.all {
		adapter.Missed(ctx, "someone@b.test", "550 5.1.1 <someone@b.test> no such user")
	}
	return nil
}

// A partial delivery is `ok`, and whose address was refused is nobody's business but
// the operator's.
func TestPartialDeliveryNamesNoAddress(t *testing.T) {
	dir := t.TempDir()
	s := newTestServerWithKeys(t, dir, "http://127.0.0.1:1", "", "[dev]\nkey = \""+devKey+"\"\nchannels = [\"ntfy\"]\nrecent = true\n")
	if err := s.Engine.SetChannels([]outbox.ChannelRuntime{{ID: "ntfy", Enabled: true, Adapter: partAdapter{}, Settings: [32]byte{1}}}); err != nil {
		t.Fatal(err)
	}
	rec, body := post(t, s.PublicMux(), "/v1/notify", devKey, `{"title":"hi","message":"there"}`)
	if rec.Code != http.StatusOK || body["result"] != "delivered" || body["channels"].(map[string]any)["ntfy"] != "ok" {
		t.Errorf("answer = %d %s, want a plain ok", rec.Code, rec.Body)
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/recent", nil)
	req.Header.Set("Authorization", "Bearer "+devKey)
	recent := httptest.NewRecorder()
	s.PublicMux().ServeHTTP(recent, req)
	if !strings.Contains(recent.Body.String(), `"outcome":"ok"`) {
		t.Errorf("recent = %s", recent.Body)
	}
	log, err := os.ReadFile(filepath.Join(dir, "delivery.log"))
	if err != nil {
		t.Fatal(err)
	}
	metrics := s.Metrics.Render()
	if !strings.Contains(metrics, "notify_partial_deliveries_total{channel=\"ntfy\"} 1\n") {
		t.Errorf("metrics = %s", metrics)
	}
	for where, text := range map[string]string{"the answer": rec.Body.String(), "recent": recent.Body.String(), "the delivery log": string(log), "the metrics": metrics} {
		if strings.Contains(text, "someone") {
			t.Errorf("the address is in %s: %s", where, text)
		}
	}
}

// Somebody who adds an address and presses the button is looking right then.
func TestDashboardTestSaysThatAnAddressWasRefused(t *testing.T) {
	s, _, _ := adminServer(t)
	press := func() string {
		t.Helper()
		rec := adminPost(t, s, "/admin/channels/ntfy/test", adminEmail, url.Values{})
		if rec.Code != http.StatusOK || !strings.Contains(banner(rec), "delivered (ok)") {
			t.Fatalf("status %d: %s", rec.Code, banner(rec))
		}
		return banner(rec)
	}
	s.Metrics.PartialDelivery("ntfy") // an earlier one is not this one
	for i, all := range []bool{true, false, false, true} {
		if err := s.Engine.SetChannels([]outbox.ChannelRuntime{{ID: "ntfy", Enabled: true, Adapter: partAdapter{all}, Settings: [32]byte{byte(i + 1)}}}); err != nil {
			t.Fatal(err)
		}
		got := press()
		if strings.Contains(got, "address of this channel was refused") == all || strings.Contains(got, "someone@") {
			t.Errorf("send %d, everyone got it: %v, but the page says %q", i, all, got)
		}
	}
}

// busyAdapter fails, while another message to the channel goes out in part.
type busyAdapter struct{ m *metrics.Metrics }

func (b busyAdapter) Send(context.Context, notify.Notification) error {
	b.m.PartialDelivery("ntfy")
	return adapter.Permanent("no")
}

func TestDashboardTestThatFailedSaysOnlyThat(t *testing.T) {
	s, _, _ := adminServer(t)
	if err := s.Engine.SetChannels([]outbox.ChannelRuntime{{ID: "ntfy", Enabled: true, Adapter: busyAdapter{s.Metrics}, Settings: [32]byte{1}}}); err != nil {
		t.Fatal(err)
	}
	got := banner(adminPost(t, s, "/admin/channels/ntfy/test", adminEmail, url.Values{}))
	if !strings.Contains(got, "failed: no") || strings.Contains(got, "was refused") {
		t.Errorf("the page says %q, want only that the test failed", got)
	}
}

func TestNotifyQueuedWhenChannelDown(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer up.Close()
	s := newTestServer(t, up.URL, "")

	rec, body := post(t, s.PublicMux(), "/v1/notify", devKey, `{"title":"hi","message":"m"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 (all queued)", rec.Code)
	}
	if body["result"] != "queued" {
		t.Errorf("result = %v", body["result"])
	}
}

func TestNotifyTotalPermanentFailureIs502(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden) // permanent
	}))
	defer up.Close()
	s := newTestServer(t, up.URL, "")

	rec, body := post(t, s.PublicMux(), "/v1/notify", devKey, `{"title":"hi","message":"m"}`)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	if body["result"] != "failed" {
		t.Errorf("result = %v", body["result"])
	}
}

func TestNotifyAuthRequired(t *testing.T) {
	s := newTestServer(t, "http://unused.invalid", "")
	rec, _ := post(t, s.PublicMux(), "/v1/notify", "", `{"title":"a","message":"b"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("no key: %d", rec.Code)
	}
	rec, _ = post(t, s.PublicMux(), "/v1/notify", "nh_wrong_key_00000000", `{"title":"a","message":"b"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("bad key: %d", rec.Code)
	}
	// The first is what a script sends when its variable for the key is empty.
	for _, header := range []string{"Bearer", "Digest " + devKey} {
		req := httptest.NewRequest(http.MethodPost, "/v1/notify", strings.NewReader(`{"title":"a","message":"b"}`))
		req.Header.Set("Authorization", header)
		rec := httptest.NewRecorder()
		s.PublicMux().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("Authorization %q: %d", header, rec.Code)
		}
	}
}

func TestPublicListenerHasNoOperatorRoutes(t *testing.T) {
	s := newTestServer(t, "http://unused.invalid", "")
	for path, method := range map[string]string{"/test/ntfy": "POST", "/metrics": "GET", "/admin": "GET"} {
		rec := httptest.NewRecorder()
		s.PublicMux().ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404", method, path, rec.Code)
		}
	}
}

func TestLogKeepsOnlyTheStartOfALongClaimedAddress(t *testing.T) {
	dir := t.TempDir()
	s := newTestServerWithKeys(t, dir, "http://unused.invalid", "", "[dev]\nkey = \""+devKey+"\"\nchannels = []\n")
	claimed := strings.Repeat("1", 10*maxClaimedIPBytes)
	for path, method := range map[string]string{"/v1/notify": "POST", "/v1/recent": "GET"} {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("X-Forwarded-For", claimed)
		s.PublicMux().ServeHTTP(httptest.NewRecorder(), req)
	}
	lines := readLog(t, filepath.Join(dir, "keys.toml"))
	if len(lines) != 2 {
		t.Fatalf("%d lines for two refusals", len(lines))
	}
	for _, l := range lines {
		if got := l["claimedIp"]; got != claimed[:maxClaimedIPBytes]+"…" {
			t.Errorf("logged %v", got)
		}
	}
}

// A script goes by the status alone, so an alert that reached nobody must not
// share one with an alert that did.
func TestStatusForEveryMixOfOutcomes(t *testing.T) {
	const failed, evicted = "failed: 403", "dropped: evicted"
	for _, tc := range []struct {
		results []string
		code    int
		result  string
	}{
		{[]string{"ok", "ok"}, 200, "delivered"},
		{[]string{"queued", "queued"}, 202, "queued"},
		{[]string{failed, evicted}, 502, "failed"},
		{[]string{evicted}, 502, "failed"},
		{[]string{"disabled"}, 207, "partial"},
		{[]string{"ok", "queued"}, 207, "partial"},
		{[]string{"ok", failed}, 207, "partial"},
		{[]string{"ok", evicted}, 207, "partial"},
		{[]string{"queued", failed}, 207, "partial"},
		{[]string{"disabled", failed}, 207, "partial"},
	} {
		results := map[string]string{}
		for i, r := range tc.results {
			results[strconv.Itoa(i)] = r
		}
		if code, result := statusFor(results); code != tc.code || result != tc.result {
			t.Errorf("%q = %d %s, want %d %s", tc.results, code, result, tc.code, tc.result)
		}
	}
}

func TestRateLimiterWindowSlides(t *testing.T) {
	start := time.Now()
	rl := NewRateLimiter(2, time.Hour)
	for _, step := range []struct {
		at    time.Duration
		ok    bool
		retry time.Duration
	}{
		{0, true, 0},
		{20 * time.Minute, true, 0},
		{30 * time.Minute, false, 30 * time.Minute},
		{59 * time.Minute, false, time.Minute}, // a refusal does not push it back
		{60 * time.Minute, true, 0},
		{61 * time.Minute, false, 19 * time.Minute},
		{80 * time.Minute, true, 0},
	} {
		if ok, retry := rl.Allow(start.Add(step.at)); ok != step.ok || retry != step.retry {
			t.Errorf("after %v: %v, retry in %v; want %v, %v", step.at, ok, retry, step.ok, step.retry)
		}
	}
}

func TestNotifyRejectsUnknownFields(t *testing.T) {
	s := newTestServer(t, "http://unused.invalid", "")
	rec, _ := post(t, s.PublicMux(), "/v1/notify", devKey, `{"title":"a","message":"b","priorty":"high"}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("unknown field: %d, want 400 (stale schema must be loud)", rec.Code)
	}
}

func TestNotifyForbiddenChannel(t *testing.T) {
	s := newTestServer(t, "http://unused.invalid", "")
	rec, _ := post(t, s.PublicMux(), "/v1/notify", devKey, `{"title":"a","message":"b","channels":["discord"]}`)
	if rec.Code != http.StatusForbidden {
		t.Errorf("unpermitted channel: %d, want 403 (never silently intersected)", rec.Code)
	}
}

// A disabled channel was never attempted, so it is not a permanent failure:
// 502 is defined as "every selected channel failed permanently". Answering 502
// invites generic 5xx retry machinery to hammer a request that cannot succeed
// until channels.toml is edited; 207 keeps it the visible config nag the
// design calls for.
func TestNotifyDisabledChannelIsVisibleNag(t *testing.T) {
	chans := "[ntfy]\ntype = \"ntfy\"\nserver = \"http://unused.invalid\"\ntopic = \"t\"\nenabled = false\n"
	s := newTestServer(t, "", chans)
	rec, body := post(t, s.PublicMux(), "/v1/notify", devKey, `{"title":"a","message":"b"}`)
	if rec.Code != http.StatusMultiStatus {
		t.Errorf("all-disabled: %d, want 207 (a config nag, not a gateway failure)", rec.Code)
	}
	if body["result"] != "partial" {
		t.Errorf("result = %v, want partial", body["result"])
	}
	if body["channels"].(map[string]any)["ntfy"] != "disabled" {
		t.Errorf("per-channel result = %v, want disabled (never a silent skip)", body["channels"])
	}
}

// The design's rule is "optional channels narrows, never widens". An explicit
// empty list was the one input that widened: it read as "field absent" and
// fanned a caller that had computed no targets out to everything its key
// permits.
func TestNotifyRejectsAnExplicitlyEmptyChannelList(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("an empty channel selection must not deliver anything")
	}))
	defer up.Close()
	s := newTestServer(t, up.URL, "")

	rec, _ := post(t, s.PublicMux(), "/v1/notify", devKey, `{"title":"a","message":"b","channels":[]}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("empty channels: %d, want 400 (never a silent widen to the full permission set)", rec.Code)
	}
}

// `null` is the same shape of hazard as `[]`, and a *[]string could not tell it
// from an omitted field: encoding/json sets the pointer to nil for both, so a
// caller whose target list came back null fanned out to everything its key
// permits.
func TestNotifyRejectsANullChannelList(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("a null channel selection must not deliver anything")
	}))
	defer up.Close()
	s := newTestServer(t, up.URL, "")

	rec, body := post(t, s.PublicMux(), "/v1/notify", devKey, `{"title":"a","message":"b","channels":null}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("null channels: %d, want 400 (never a silent widen to the full permission set)", rec.Code)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "null") {
		t.Errorf("error = %q, want it to name what was wrong", msg)
	}
}

// dec.More() is not a trailing-data check: it reports whether another *value*
// follows, and a stray closing brace is not the start of one.
func TestNotifyRejectsTrailingData(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer up.Close()
	s := newTestServer(t, up.URL, "")

	for _, body := range []string{
		`{"title":"a","message":"b"}}`,
		`{"title":"a","message":"b"}]`,
		`{"title":"a","message":"b"} {"title":"c","message":"d"}`,
		`{"title":"a","message":"b"}garbage`,
	} {
		rec, _ := post(t, s.PublicMux(), "/v1/notify", devKey, body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", body, rec.Code)
		}
	}
}

// RFC 7235 §2.1: the auth-scheme token is case-insensitive. Rejecting
// "bearer " 401'd a valid key and wrote an auth_fail line, making a client
// casing bug indistinguishable from someone guessing keys.
func TestAuthSchemeIsCaseInsensitive(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer up.Close()
	s := newTestServer(t, up.URL, "")

	for _, scheme := range []string{"bearer", "BEARER", "BeArEr"} {
		req := httptest.NewRequest(http.MethodPost, "/v1/notify", strings.NewReader(`{"title":"a","message":"b"}`))
		req.Header.Set("Authorization", scheme+" "+devKey)
		rec := httptest.NewRecorder()
		s.PublicMux().ServeHTTP(rec, req)
		if rec.Code == http.StatusUnauthorized {
			t.Errorf("scheme %q: 401 for a valid key", scheme)
		}
	}
}

func TestRateCap(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer up.Close()
	s := newTestServer(t, up.URL, "")
	s.Rate = NewRateLimiter(1, time.Hour)

	post(t, s.PublicMux(), "/v1/notify", devKey, `{"title":"a","message":"b"}`)
	rec, body := post(t, s.PublicMux(), "/v1/notify", devKey, `{"title":"a","message":"b"}`)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("429 must carry Retry-After")
	}
	// Rounded up, not to nearest: a machine that obeys Retry-After to the second
	// must not land back inside the same window and get a second 429.
	s.Rate = NewRateLimiter(1, 1400*time.Millisecond)
	post(t, s.PublicMux(), "/v1/notify", devKey, `{"title":"a","message":"b"}`)
	rec, _ = post(t, s.PublicMux(), "/v1/notify", devKey, `{"title":"a","message":"b"}`)
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Errorf("Retry-After = %q with ~1.4s of window left, want \"2\"", got)
	}
	if body["result"] != "rate_capped" {
		t.Errorf("result = %v", body["result"])
	}
}

// capServer has two keys, one of which may not send at all, and counts what
// reaches the upstream.
func capServer(t *testing.T, limit int) (s *Server, dir string, delivered *atomic.Int32) {
	t.Helper()
	delivered = new(atomic.Int32)
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { delivered.Add(1) }))
	t.Cleanup(up.Close)
	dir = t.TempDir()
	ntfy := "type = \"ntfy\"\nserver = \"" + up.URL + "\"\ntopic = \"tst\"\n"
	s = newTestServerWithKeys(t, dir, up.URL, "[ntfy]\n"+ntfy+"[second]\n"+ntfy,
		"[dev]\nkey = \""+devKey+"\"\nchannels = [\"ntfy\", \"second\"]\n"+
			"[reader]\nkey = \""+readerKey+"\"\nchannels = []\nrecent = true\n")
	s.Rate = NewRateLimiter(limit, time.Hour)
	return s, dir, delivered
}

const goodBody = `{"title":"a","message":"b","channels":["ntfy"]}`

// escaped writes every character of s as \uXXXX, the longest way JSON has.
func escaped(s string) string {
	var b strings.Builder
	for _, u := range utf16.Encode([]rune(s)) {
		fmt.Fprintf(&b, `\u%04x`, u)
	}
	return b.String()
}

// The limits are on the text of the fields. How a caller's JSON library writes that
// text, or lays out the object, must not decide whether an alert gets through.
func TestAnAlertWithinTheFieldLimitsIsNeverTooLarge(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer up.Close()
	mux := newTestServer(t, up.URL, "").PublicMux()

	asIs := func(s string) string { return s }
	for _, tc := range []struct {
		name, char string
		write      func(string) string
	}{
		{"ASCII", "a", asIs},
		{"ASCII, escaped", "a", escaped},
		{"Cyrillic", "Ж", asIs},
		{"Cyrillic, escaped", "Ж", escaped},
		{"three bytes, escaped", "語", escaped},
		{"four bytes, escaped", "🔥", escaped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			field := func(name string, max int) string {
				return `"` + tc.write(name) + `"` + " : \"" + tc.write(strings.Repeat(tc.char, max/len(tc.char))) + `"`
			}
			tag := `"` + tc.write(strings.Repeat(tc.char, notify.MaxTagLen/len(tc.char))) + `"`
			body := func(html int) string {
				return "{\n\t" + strings.Join([]string{
					field("title", notify.MaxTitleLen),
					field("message", notify.MaxMessageLen),
					field("html", html),
					`"tags" : [` + strings.Repeat(tag+",\n\t\t", notify.MaxTags-1) + tag + `]`,
					`"priority" : "` + tc.write("default") + `"`,
					`"channels" : ["` + tc.write("ntfy") + `"]`,
				}, ",\n\t") + "\n}\n"
			}
			if rec, _ := post(t, mux, "/v1/notify", devKey, body(notify.MaxHTMLLen)); rec.Code != http.StatusOK {
				t.Errorf("with every field at its limit: %d %s", rec.Code, rec.Body)
			}
			rec, answer := post(t, mux, "/v1/notify", devKey, body(notify.MaxHTMLLen+len(tc.char)))
			if msg, _ := answer["error"].(string); rec.Code != http.StatusBadRequest || !strings.HasPrefix(msg, "html exceeds") {
				t.Errorf("with one character more: %d %s, want the field named", rec.Code, rec.Body)
			}
		})
	}

	rec, answer := post(t, mux, "/v1/notify", devKey, `{"html":"`+strings.Repeat("a", maxBodyBytes)+`"}`)
	if msg, _ := answer["error"].(string); rec.Code != http.StatusBadRequest || !strings.HasPrefix(msg, "request body exceeds") {
		t.Errorf("over the body limit: %d %s", rec.Code, rec.Body)
	}
}

// Every key shares the cap, so one caller's malformed requests must leave it for
// the others. They keep their own answer once it is spent, too.
func TestOnlyAValidRequestCountsAgainstTheRateCap(t *testing.T) {
	const limit = 3
	s, dir, delivered := capServer(t, limit)
	mux := s.PublicMux()
	invalid := []struct {
		name, key, body string
		want            int
	}{
		{"empty body", devKey, ``, 400},
		{"not JSON", devKey, `{"title":`, 400},
		{"unknown field", devKey, `{"title":"a","message":"b","nope":1}`, 400},
		{"trailing data", devKey, goodBody + `}`, 400},
		{"over the body limit", devKey, `{"html":"` + strings.Repeat("a", maxBodyBytes) + `"}`, 400},
		{"unknown priority", devKey, `{"title":"a","message":"b","priority":"loud"}`, 400},
		{"channels of the wrong type", devKey, `{"title":"a","message":"b","channels":"ntfy"}`, 400},
		{"no channels", devKey, `{"title":"a","message":"b","channels":[]}`, 400},
		{"null channels", devKey, `{"title":"a","message":"b","channels":null}`, 400},
		{"a channel not permitted", devKey, `{"title":"a","message":"b","channels":["ntfy","other"]}`, 403},
		{"a key with no channels", readerKey, `{"title":"a","message":"b"}`, 400},
		{"no title or message", devKey, `{}`, 400},
		{"nothing left once sanitised", devKey, `{"title":"\u0007","message":"\u0007"}`, 400},
		{"title too long", devKey, `{"title":"` + strings.Repeat("a", 300) + `","message":"b"}`, 400},
		{"unknown key", "nh_unknown_key_0123456789", goodBody, 401},
	}
	sendInvalid := func(when string) {
		t.Helper()
		for _, tc := range invalid {
			if rec, _ := post(t, mux, "/v1/notify", tc.key, tc.body); rec.Code != tc.want || rec.Header().Get("Retry-After") != "" {
				t.Errorf("%s, %s: %d %s, want %d", when, tc.name, rec.Code, rec.Body, tc.want)
			}
		}
	}

	sendInvalid("before")
	// One request to two channels is one request.
	bodies := []string{`{"title":"a","message":"b"}`, goodBody, goodBody}
	for i, body := range bodies {
		if rec, _ := post(t, mux, "/v1/notify", devKey, body); rec.Code != http.StatusOK {
			t.Errorf("valid request %d of %d: %d %s", i+1, limit, rec.Code, rec.Body)
		}
	}
	if rec, _ := post(t, mux, "/v1/notify", devKey, goodBody); rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Errorf("one over the cap: %d, Retry-After %q", rec.Code, rec.Header().Get("Retry-After"))
	}
	sendInvalid("after")

	if n := delivered.Load(); n != limit+1 {
		t.Errorf("%d deliveries, want %d", n, limit+1)
	}
	got := s.Metrics.Render()
	for _, want := range []string{
		`notify_requests_total{outcome="delivered"} 3`,
		`notify_requests_total{outcome="forbidden"} 2`,
		`notify_requests_total{outcome="rate_capped"} 1`,
		`notify_requests_total{outcome="rejected"} 26`,
		"notify_auth_failures_total 2",
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("metrics lack %s:\n%s", want, got)
		}
	}
	// A rejection writes no line of its own; the caller has the answer.
	kinds := map[string]int{}
	for _, l := range readLog(t, filepath.Join(dir, "keys.toml")) {
		kind, _ := l["kind"].(string)
		result, _ := l["result"].(string)
		kinds[kind+" "+result]++
	}
	if want := map[string]int{"request delivered": 3, "request rate_capped": 1, "auth_fail ": 2}; !maps.Equal(kinds, want) {
		t.Errorf("logged %v, want %v", kinds, want)
	}
}

// The cap holds for requests that arrive together, and one over it leaves
// nothing behind to deliver later.
func TestTheRateCapHoldsForConcurrentRequests(t *testing.T) {
	const limit, senders = 5, 40
	s, dir, delivered := capServer(t, limit)
	mux := s.PublicMux()
	codes := make([][2]int, senders)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Go(func() {
			for j, body := range []string{`{"nope":1}`, goodBody} {
				req := httptest.NewRequest(http.MethodPost, "/v1/notify", strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+devKey)
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, req)
				codes[i][j] = rec.Code
			}
		})
	}
	wg.Wait()
	count := map[int]int{}
	for _, pair := range codes {
		if pair[0] != http.StatusBadRequest {
			t.Errorf("an invalid request got %d", pair[0])
		}
		count[pair[1]]++
	}
	if accepted := count[http.StatusOK] + count[http.StatusAccepted]; accepted != limit || count[http.StatusTooManyRequests] != senders-limit {
		t.Errorf("answers %v, want %d accepted and the rest 429", count, limit)
	}
	pending := func() []string {
		files, err := filepath.Glob(filepath.Join(dir, "spool", "*", "*.json"))
		if err != nil {
			t.Fatal(err)
		}
		return files
	}
	for deadline := time.Now().Add(5 * time.Second); len(pending()) > 0 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	if files := pending(); len(files) > 0 || delivered.Load() != limit {
		t.Errorf("%d deliveries, want %d; still spooled: %v", delivered.Load(), limit, files)
	}
}

func TestHealthAndMetrics(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer up.Close()
	s := newTestServer(t, up.URL, "")

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	s.PublicMux().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("/health = %d", rec.Code)
	}

	post(t, s.PublicMux(), "/v1/notify", devKey, `{"title":"a","message":"b"}`)
	req = httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec = httptest.NewRecorder()
	s.OpsMux().ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `notify_requests_total{outcome="delivered"} 1`) {
		t.Errorf("metrics missing request counter:\n%s", rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `notify_deliveries_total{channel="ntfy",outcome="ok"} 1`) {
		t.Errorf("metrics missing delivery counter:\n%s", rec.Body)
	}
}

func TestTestCTA(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer up.Close()
	ntfy := "type = \"ntfy\"\nserver = \"" + up.URL + "\"\ntopic = \"tst\"\n"
	s := newTestServer(t, up.URL, "[ntfy]\n"+ntfy+"[off]\nenabled = false\n"+ntfy)
	s.Rate = NewRateLimiter(1, time.Hour)

	rec, body := post(t, s.OpsMux(), "/test/ntfy", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("test CTA = %d body = %s", rec.Code, rec.Body)
	}
	if body["result"] != "delivered" {
		t.Errorf("result = %v", body["result"])
	}

	rec, _ = post(t, s.OpsMux(), "/test/nope", "", "")
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown channel test = %d, want 404", rec.Code)
	}
	if rec, _ = post(t, s.OpsMux(), "/test/off", "", ""); rec.Code != http.StatusConflict {
		t.Errorf("disabled channel test = %d, want 409", rec.Code)
	}
	if rec, _ = post(t, s.PublicMux(), "/v1/notify", devKey, alert); rec.Code != http.StatusOK {
		t.Errorf("alert after a test = %d, want 200: a test does not use up the cap", rec.Code)
	}
}

// A repeated channel id must be delivered once and must not pin the handler
// for the whole response window waiting on an outcome that can never arrive
// (the registry keys waiters on request+channel, so the second enqueue has
// nobody left to resolve).
func TestNotifyDeduplicatesRepeatedChannel(t *testing.T) {
	var hits int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
	}))
	defer up.Close()
	s := newTestServer(t, up.URL, "")

	start := time.Now()
	rec, body := post(t, s.PublicMux(), "/v1/notify", devKey, `{"title":"a","message":"b","channels":["ntfy","ntfy"]}`)
	elapsed := time.Since(start)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body)
	}
	if body["result"] != "delivered" {
		t.Errorf("result = %v", body["result"])
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Errorf("upstream delivered %d times, want 1 — a duplicate id must not double-buzz the phone", got)
	}
	if elapsed >= s.Window {
		t.Errorf("handler took %v (window %v): a duplicate id stalled the response", elapsed, s.Window)
	}
}

// Tags go through the same ingest choke-point as title and message. The ntfy
// adapter JSON-encodes them so the wire is safe today, but the exec adapter
// hands them to a subprocess.
func TestNotifyTagsAreSanitised(t *testing.T) {
	bodies := make(chan []byte, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies <- b
	}))
	defer up.Close()
	s := newTestServer(t, up.URL, "")

	rec, _ := post(t, s.PublicMux(), "/v1/notify", devKey,
		"{\"title\":\"a\",\"message\":\"b\",\"tags\":[\"de\\u001b[31mploy\"]}")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body)
	}

	var payload struct {
		Tags []string `json:"tags"`
	}
	select {
	case b := <-bodies:
		if err := json.Unmarshal(b, &payload); err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("upstream never received the publish")
	}
	if len(payload.Tags) != 1 {
		t.Fatalf("tags = %v", payload.Tags)
	}
	if strings.ContainsRune(payload.Tags[0], 0x1b) {
		t.Errorf("tag %q still carries an ESC; tags must be stripped at ingest like titles", payload.Tags[0])
	}
	if payload.Tags[0] != "de[31mploy" {
		t.Errorf("tag = %q, want the control char stripped and the rest kept", payload.Tags[0])
	}
}

// A zero cap is rejected by config, but the limiter must not be a landmine if
// one ever reaches it: indexing an empty slice panicked every notify request
// while /health stayed green.
func TestRateLimiterZeroCapDoesNotPanic(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("Allow panicked with a zero cap: %v", r)
		}
	}()
	for _, c := range []int{0, -1} {
		rl := NewRateLimiter(c, time.Hour)
		if ok, _ := rl.Allow(time.Now()); !ok {
			t.Errorf("cap %d: want uncapped fallback, got a rejection", c)
		}
	}
}

// Once the outbox has stopped there is nothing left to wait for. A request that
// sat out a long response window anyway could outlast the hub, and any outcome
// it had already been handed would go with it, unlogged.
func TestShutdownAnswersWaitingRequests(t *testing.T) {
	tried := make(chan struct{}, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tried <- struct{}{}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer up.Close()
	dir := t.TempDir()
	s := newTestServerWithKeys(t, dir, up.URL, "", "[dev]\nkey = \""+devKey+"\"\nchannels = [\"ntfy\"]\n")
	s.Window = 30 * time.Second
	mux := s.PublicMux()

	answered := make(chan int, 2)
	send := func() {
		rec, _ := post(t, mux, "/v1/notify", devKey, `{"title":"hi","message":"there"}`)
		answered <- rec.Code
	}
	go send()
	<-tried
	s.Engine.Shutdown(5 * time.Second)
	go send() // still accepted, for the next start to deliver

	for range 2 {
		select {
		case code := <-answered:
			if code != http.StatusAccepted {
				t.Errorf("status = %d, want 202", code)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a request is still waiting for an outcome that cannot arrive")
		}
	}
	if len(tried) != 0 {
		t.Error("something was sent after shutdown")
	}
	files, err := filepath.Glob(filepath.Join(dir, "spool", "ntfy", "*.json"))
	if err != nil || len(files) != 2 {
		t.Errorf("%d messages spooled (%v), want both", len(files), err)
	}
}

// What arrived of a cut-off request can read as a whole one, so the end of the
// body has to have been seen.
func TestNotifyRefusesACutOffBody(t *testing.T) {
	sent := 0
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { sent++ }))
	defer up.Close()
	dir := t.TempDir()
	s := newTestServerWithKeys(t, dir, up.URL, "", "[dev]\nkey = \""+devKey+"\"\nchannels = [\"ntfy\"]\n")

	const whole = `{"title":"a","message":"b"}`
	for name, keep := range map[string]int{"inside the object": len(whole) - 5, "after the object": len(whole)} {
		status, answer := cutOff(t, s.PublicMux(), "/v1/notify", "Authorization: Bearer "+devKey+"\r\nContent-Type: application/json", whole+"   ", keep)
		if status != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400: %s", name, status, answer)
		}
	}
	queued, err := filepath.Glob(filepath.Join(dir, "spool", "*", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(queued) != 0 || sent != 0 {
		t.Errorf("%d queued and %d sent, want none", len(queued), sent)
	}
}
