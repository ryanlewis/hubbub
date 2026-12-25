package httpapi

import (
	"errors"
	"fmt"
	"html"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/ryanlewis/hubbub/internal/adapter"
	"github.com/ryanlewis/hubbub/internal/confedit"
	"github.com/ryanlewis/hubbub/internal/config"
)

// diffText is the diff on a confirmation page as it reads on screen.
func diffText(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	tags := regexp.MustCompile(`<[^>]*>`)
	return html.UnescapeString(tags.ReplaceAllString(diffOf(t, rec.Body.String()), ""))
}

// anyFile stands in for the loader where a test is about how a file is shown,
// and has settings in it that the hub does not know.
func anyFile([]byte, string) error { return nil }

func deleteChannel(t *testing.T, s *Server, id string) *httptest.ResponseRecorder {
	t.Helper()
	_, c := etags(t, s)
	return adminPost(t, s, "/admin/channels/"+id+"/delete", adminEmail, url.Values{"etag": {c}})
}

func (g *configGen) keys() string {
	var tops, tables string
	for _, id := range []string{"dev", "cron"} {
		key := g.secret()
		if g.IntN(2) == 0 {
			key = g.list(2, g.secret)
		}
		top, table := g.block(id, [][2]string{{"key", key}, {"channels", `["ntfy"]`}, {"url_token", g.secret()}})
		tops, tables = tops+top, tables+table
	}
	return "# Callers.\n\n" + tops + "\n" + tables
}

// However a file writes them, no stored credential is on any page: beyond, for
// a key, the characters shown on purpose.
func TestNoStoredCredentialReachesThePage(t *testing.T) {
	for seed := range uint64(editorSeeds) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			g := &configGen{Rand: rand.New(rand.NewPCG(seed, 5)), shapes: map[string]bool{}}
			chans, keys := g.channels(), g.keys()
			if g.IntN(3) == 0 {
				chans, keys = strings.ReplaceAll(chans, "\n", "\r\n"), strings.ReplaceAll(keys, "\n", "\r\n")
			}
			if _, err := config.ParseKeys([]byte(keys), "k"); err != nil {
				t.Fatalf("seed %d: the generator wrote a file that does not load: %v\n%s", seed, err, keys)
			}
			s, keysPath, chansPath := adminServer(t)
			writeFile(t, chansPath, chans)
			writeFile(t, keysPath, keys)

			check := func(what string, rec *httptest.ResponseRecorder) {
				t.Helper()
				page := html.UnescapeString(rec.Body.String())
				for _, secret := range g.secrets {
					if len(secret) > keyPrefixLen*2 {
						secret = secret[keyPrefixLen:]
					}
					if strings.Contains(page, secret) {
						t.Fatalf("seed %d: %s shows %q\n%s\n%s", seed, what, secret, chans, keys)
					}
				}
			}
			k, c := etags(t, s)
			check("a caller delete", adminPost(t, s, "/admin/callers/dev/delete", adminEmail, url.Values{"etag": {k}}))
			check("a refused create", adminPost(t, s, "/admin/channels", adminEmail, url.Values{"etag": {c}, "id": {"old"}, "type": {"ntfy"}}))
			for _, id := range []string{"ntfy", "email", "old"} {
				check("the editor", adminGet(t, s, "/admin?edit="+id, adminEmail))
				check("a delete", deleteChannel(t, s, id))
				if body, ok := openEditor(t, s, id); ok {
					check("a changed save", saveSettings(t, s, id, "helo = \"new\"\r\n"+body, false))
					check("a refused save", saveSettings(t, s, id, "broken\r\n"+body, false))
				}
			}
		})
	}
}

// Hiding what is not known to be public must not cost what is: with the shipped
// examples filled in, only the credentials are missing from the page.
func TestOrdinarySettingsStayReadable(t *testing.T) {
	uncomment := func(path string) string {
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(string(src), "\n")
		for i, l := range lines {
			var v map[string]any
			if text, ok := strings.CutPrefix(l, "# "); ok && text != "" {
				if _, err := toml.Decode(text, &v); err == nil && len(v) > 0 {
					lines[i] = text
				}
			}
		}
		return strings.Join(lines, "\n")
	}
	chans, keys := uncomment("../../example/channels.toml"), uncomment("../../example/keys.toml")
	s, keysPath, chansPath := adminServer(t)
	s.Admin.Channels.Validate, s.Admin.Keys.Validate = anyFile, anyFile
	writeFile(t, chansPath, chans)
	writeFile(t, keysPath, keys)

	masked := strings.ReplaceAll(chans, `"abcd-efgh-ijkl-mnop"`, maskedSecret)
	for _, id := range []string{"ntfy", "email", "sms", "standby"} {
		body, _ := openEditor(t, s, id)
		if body = strings.ReplaceAll(body, "\r\n", "\n"); body == "" || !strings.Contains(masked, "["+id+"]\n"+body) {
			t.Errorf("the editor for %s shows:\n%s", id, body)
		}
	}
	// What a diff shows is the file, less its first two columns.
	shown := func(d string) string {
		lines := strings.Split(strings.TrimSpace(d), "\n")
		for i, l := range lines {
			if r := []rune(l); len(r) > 1 {
				lines[i] = string(r[2:])
			}
		}
		return strings.Join(lines[1:], "\n")
	}
	if got, want := shown("\n"+diffText(t, deleteChannel(t, s, "email"))), strings.TrimSpace(masked); !strings.HasSuffix(want, got) || len(got) < len(want)/2 {
		t.Errorf("the channels diff shows:\n%s", got)
	}
	k, _ := etags(t, s)
	d := diffText(t, adminPost(t, s, "/admin/callers/dev/delete", adminEmail, url.Values{"etag": {k}}))
	for _, want := range []string{`− key = "••••••••"`, `− channels = ["ntfy"]`, `recent = true`, `key = ["••••••••", "••••••••"]`} {
		if !strings.Contains(d, want) {
			t.Errorf("the keys diff does not show %s:\n%s", want, d)
		}
	}
}

// Two masks look alike, so a credential that changes says that it did, and one
// that stays does not.
func TestConfirmationMarksANewCredential(t *testing.T) {
	const twin = "\n[y]\ntype = \"smtp\"\nenabled = false\npassword = \"shared-word\"\n"
	for _, tc := range []struct{ name, disk, submitted, want string }{
		{"changed", "password = \"pa55-word\"\n", "password = \"new-one\"\n", "− password = \"••••••••\"\n+ password = \"•••••••• (new value)\"\n"},
		{"changed over several lines", "password = '''\npa55\nword'''\n", "password = '''\npa55\nw0rd'''\n", "\n+ •••••••• (new value)\""},
		{"added", "host = \"h\"\n", "host = \"h\"\npassword = \"new-one\"\n", "+ password = \"•••••••• (new value)\"\n"},
		{"the same as another channel's", "password = \"pa55-word\"\n", "password = \"shared-word\"\n", "+ password = \"•••••••• (new value)\"\n"},
		{"one of a list", "tokens = [\"one\", \"two\"]\n", "tokens = [\"one\", \"new\"]\n", "+ tokens = [\"••••••••\", \"•••••••• (new value)\"]\n"},
		{"a name not known", "pin = 1234\n", "pin = 5678\n", "− pin = \"••••••••\"\n+ pin = \"•••••••• (new value)\"\n"},
		{"kept beside a new comment", "password = \"pa55-word\"\n", "password = \"••••••••\" # May\n", "+ password = \"••••••••\" # May\n"},
		{"commented out", "password = \"pa55-word\"\n", "# password = \"••••••••\"\n", "+ # password = \"••••••••\"\n"},
		{"commented out and replaced", "password = \"pa55-word\"\n", "# password = \"••••••••\"\npassword = \"new-one\"\n", "+ # password = \"••••••••\"\n+ password = \"•••••••• (new value)\"\n"},
		{"uncommented", "# password = \"old-word\"\n", "password = \"••••••••\"\n", "+ password = \"•••••••• (new value)\"\n"},
		{"new in a comment", "password = \"pa55-word\"\n", "password = \"••••••••\"\n# password = \"new-one\"\n", "+ # password = \"•••••••• (new value)\"\n"},
		{"one of a list made the same as another", "tokens = [\"one\", \"two\"]\n", "tokens = [\"one\", \"one\"]\n", "+ tokens = [\"•••••••• (new value)\", \"•••••••• (new value)\"]\n"},
		{"changed to a commented-out one", "password = \"pa55-word\"\n# password = \"old-word\"\n", "password = \"old-word\"\n", "+ password = \"•••••••• (new value)\"\n"},
		{"one of a list removed", "tokens = [\"one\", \"two\"]\n", "tokens = [\"two\"]\n", "+ tokens = [\"••••••••\"]\n"},
		{"emptied", "password = \"pa55-word\"\n", "password = \"\"\n", "− password = \"••••••••\"\n+ password = \"\"\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, chansPath := adminServer(t)
			writeFile(t, chansPath, parkedHead+tc.disk+twin)
			d := diffText(t, saveSettings(t, s, "x", "type = \"smtp\"\nenabled = false\n"+tc.submitted, false))
			if !strings.Contains(d, tc.want) || strings.Count(d, "(new value)") > strings.Count(tc.want, "(new value)")*2 {
				t.Errorf("want %q in:\n%s", tc.want, d)
			}
			if !strings.Contains(d, "  password = \"••••••••\"") {
				t.Errorf("the other channel's password does not read as unchanged:\n%s", d)
			}
		})
	}
}

// A line can be public in one version and part of a credential in the other. A
// note that reads like the mark on a new value is neither.
func TestUnchangedLinesInAConfirmation(t *testing.T) {
	s, _, chansPath := adminServer(t)
	writeFile(t, chansPath, parkedHead+"from_name = \"\"\"\nshared-line\nand more\n\"\"\"\nhost = \"h\" # port 25 (new value)\n")
	d := diffText(t, saveSettings(t, s, "x", "type = \"smtp\"\nenabled = false\npassword = \"\"\"\nshared-line\n\"\"\"\nhost = \"h\" # port 25 (new value)\n", false))
	if strings.Contains(d, "shared-line") || !strings.Contains(d, "\n  host = \"h\" # port 25 (new value)") {
		t.Errorf("shows:\n%s", d)
	}
}

// The parser accepts this block and drops a value from it, so what the file
// holds there cannot be confirmed. It stays off the page, and everything else
// still works.
func TestABlockThatCannotBeConfirmedIsHidden(t *testing.T) {
	const odd = "\n[odd]\ntype = \"smtp\"\nenabled = false\nhost.a = \"0dd-one\"\nhost = \"0dd-two\" # beside\n"
	s, _, chansPath := adminServer(t)
	s.Admin.Channels.Validate = anyFile
	writeFile(t, chansPath, parkedHead+"host = \"plain\"\n"+odd)
	if _, ok := openEditor(t, s, "odd"); ok {
		t.Error("the editor offers a block it cannot confirm")
	}
	for _, id := range []string{"x", "odd"} {
		rec := deleteChannel(t, s, id)
		if rec.Code != http.StatusOK {
			t.Fatalf("deleting %s: %d %s", id, rec.Code, banner(rec))
		}
		d := diffText(t, rec)
		if strings.Contains(d, "0dd") || strings.Contains(d, "beside") || !strings.Contains(d, "[odd]") || !strings.Contains(d, `host = "plain"`) {
			t.Errorf("deleting %s shows:\n%s", id, d)
		}
	}

	// Nothing at all is known about a file the parser refuses.
	before, after := []byte("[x]\nkey = \"one\n"), []byte("[x]\n")
	for _, l := range maskDiff(confedit.Diff(before, after), before, after, callerSettings) {
		if l.Text != maskedValue {
			t.Errorf("shows %q", l.Text)
		}
	}
}

// Every setting an adapter reads is on the public list or on this one, so which
// it is gets decided. Until then the page hides it, and this fails.
func TestEveryAdapterSettingIsClassified(t *testing.T) {
	hidden := []string{"token", "password"}
	for _, typ := range adapter.Types() {
		var fields []string
		_, _ = adapter.New(typ, "x", func(v any) error {
			st := reflect.TypeOf(v).Elem()
			for i := range st.NumField() {
				fields = append(fields, st.Field(i).Tag.Get("toml"))
			}
			return errors.New("only asking")
		})
		if len(fields) == 0 {
			t.Errorf("%s: no settings seen", typ)
		}
		for _, f := range fields {
			if slices.Contains(channelSettings.public, f) == slices.Contains(hidden, f) {
				t.Errorf("%s: %q must be on exactly one of the public and hidden lists", typ, f)
			}
		}
	}
}

// The parser quotes what it could not read, which here can be a credential that
// lost a quote. The page says where the file is wrong, and not what is there.
func TestParseErrorsDoNotQuoteTheFile(t *testing.T) {
	for _, value := range []string{"hunterabcdef", "12345678901234567890", "123456__789", "1234567.x", "2026-13-45", `"hunter\qabcdef"`} {
		s, keysPath, chansPath := adminServer(t)
		writeFile(t, chansPath, "[x]\ntype = \"smtp\"\npassword = "+value+"\n")
		writeFile(t, keysPath, "[dev]\nkey = "+value+"\nchannels = []\n")
		k, c := etags(t, s)
		for name, rec := range map[string]*httptest.ResponseRecorder{
			"page":   adminGet(t, s, "/admin?edit=x", adminEmail),
			"toggle": adminPost(t, s, "/admin/channels/x/toggle", adminEmail, url.Values{"etag": {c}}),
			"delete": adminPost(t, s, "/admin/channels/x/delete", adminEmail, url.Values{"etag": {c}}),
			"rotate": adminPost(t, s, "/admin/callers/dev/rotate", adminEmail, url.Values{"etag": {k}}),
		} {
			page := banner(rec)
			for _, part := range []string{value, strings.Trim(value, `"`), "hunter", "123456", "2026-13"} {
				if strings.Contains(page, part) {
					t.Errorf("%s, %s: %s", value, name, page)
				}
			}
			if !strings.Contains(page, "line ") {
				t.Errorf("%s, %s: does not say where: %s", value, name, page)
			}
		}
	}
}

// The places a credential can sit beside its own setting: a list with entries
// commented out, a list commented out whole, a user name that repeats it, and a
// sub-table's commented-out settings.
const (
	crowdedKeys = `[dev]
key = [
  "nh_live_key_0123456789abc",
  # "nh_past_key_0123456789abc",
  "nh_next_key_0123456789abc", # after "nh_gone_key_0123456789abc"
]
channels = [
  "ntfy",
  # "email",
]
# url_token = [
#   "nh_tokn_one_0123456789abc", # phone
#   "nh_tokn_two_0123456789abc"]
# channels = [

# "nh_lone_key_0123456789abc",
# key = "nh_note_key_0123456789abc" revoked in May
# recent = "me", key = "nh_both_key_0123456789abc"
# old key = 'nh_open_key_0123456789abc
# don't use: key = "nh_dont_key_0123456789abc"

[cron]
key = "nh_cron_key_0123456789abc"
channels = []
`
	crowdedChannels = `[x]
type = "smtp"
enabled = true
host = "mail.example"
from = "a@b.c"
to = ["a@b.c"]
username = "one-t0ken"
password = "one-t0ken"

[y]
type = "smtp"
enabled = false
# bob's password = "bobs-svc-key"
# don't use: password = "dont-svc-key"
# password (bob's) = "also-svc-key"
# if x = 1 it's "fine"
# to = [
#   "kept@b.c",
# ]

[hook]
type = "smtp"
enabled = false
[hook.credentials]
username = "live-svc-key"
# username = "past-svc-key"
# enabled = true
`
)

func TestCredentialsBesideTheirSettingStayHidden(t *testing.T) {
	s, keysPath, chansPath := adminServer(t)
	s.Admin.Channels.Validate = anyFile
	writeFile(t, keysPath, crowdedKeys)
	writeFile(t, chansPath, crowdedChannels)
	k, c := etags(t, s)

	hidden := regexp.MustCompile(`_0123456789abc|one-t0ken|svc-key`)
	check := func(name string, rec *httptest.ResponseRecorder, wants ...string) {
		t.Helper()
		page := html.UnescapeString(rec.Body.String())
		if rec.Code != http.StatusOK || hidden.MatchString(page) {
			t.Errorf("%s: %d, shows %q: %s", name, rec.Code, hidden.FindAllString(page, -1), banner(rec))
		}
		for _, want := range wants {
			if !strings.Contains(page, want) {
				t.Errorf("%s: does not show %q:\n%s", name, want, page)
			}
		}
	}
	keyLines := []string{`# "nh_past_ke…",`, `# after "nh_gone_ke…"`, `# "email",`, `#   "nh_tokn_on…", # phone`, `# "nh_lone_ke…",`, `# key = "nh_note_ke…" revoked in May`}
	check("revoke", adminPost(t, s, "/admin/callers/dev/revoke", adminEmail, url.Values{"etag": {k}, "prefix": {"nh_next_ke…"}}), keyLines...)
	check("delete caller", adminPost(t, s, "/admin/callers/cron/delete", adminEmail, url.Values{"etag": {k}}), keyLines...)
	check("delete channel", deleteChannel(t, s, "y"), `username = "••••••••"`, `# username = "••••••••"`, `# enabled = true`, `#   "kept@b.c"`, `# if x = 1 it's "fine"`, `host = "mail.example"`)
	check("editor", adminGet(t, s, "/admin?edit=x", adminEmail), `username = "••••••••"`, `host = "mail.example"`)
	check("editor", adminGet(t, s, "/admin?edit=y", adminEmail), `# bob's password = "••••••••"`, `# if x = 1 it's "fine"`)
	// Moving off the shared value must not bring it back through the user name.
	body, _ := openEditor(t, s, "x")
	body = strings.Replace(body, `password = "••••••••"`, `password = "new-one"`, 1)
	body = strings.Replace(body, `username = "••••••••"`, `username = "••••••••" # same`, 1)
	check("save", saveSettings(t, s, "x", body, false), `+ username = "••••••••" # same`, `+ password = "•••••••• (new value)"`)

	// The same actions carried out, on a file without the sub-table, which the
	// hub does not load.
	loads, _, _ := strings.Cut(crowdedChannels, "\n[hook]")
	writeFile(t, chansPath, loads)
	saveSettings(t, s, "x", body, true)
	if got := read(t, chansPath); !strings.Contains(got, "username = \"one-t0ken\" # same\npassword = \"new-one\"\n") {
		t.Errorf("saved:\n%s", got)
	}

	k, c = etags(t, s)
	for path, form := range map[string]url.Values{
		"/admin/channels/x/toggle":  {"etag": {c}, "enable": {"0"}},
		"/admin/callers/dev/revoke": {"etag": {k}, "prefix": {"nh_next_ke…"}, "confirm": {"1"}},
	} {
		if rec := adminPost(t, s, path, adminEmail, form); rec.Code != http.StatusOK || hidden.MatchString(strings.ReplaceAll(rec.Body.String(), "one-t0ken", "")) {
			t.Errorf("%s: %d %s", path, rec.Code, banner(rec))
		}
	}
	_, c = etags(t, s)
	if rec := adminPost(t, s, "/admin/channels/y/delete", adminEmail, url.Values{"etag": {c}, "confirm": {"1"}}); rec.Code != http.StatusOK {
		t.Errorf("delete: %d %s", rec.Code, banner(rec))
	}
	if got := read(t, chansPath); strings.Contains(got, "[y]") || !strings.Contains(got, "enabled = false\nhost") {
		t.Errorf("after disable and delete:\n%s", got)
	}
}
