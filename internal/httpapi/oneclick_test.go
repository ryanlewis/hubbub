package httpapi

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/ryanlewis/hubbub/internal/config"
	"github.com/ryanlewis/hubbub/internal/tomledit"
)

// The edits that show no diff first, on a file annotated in place.
func TestOneClickEditsKeepComments(t *testing.T) {
	s, keysPath, chansPath := adminServer(t)
	writeFile(t, chansPath, "[ntfy]\ntype = \"ntfy\"\ntopic = \"tst\"\nenabled = false  # parked: change the topic before enabling\n")
	writeFile(t, keysPath, `[dev]
key = [
  "nh_test_key_0123456789", # laptop
  # "nh_past_key_0123456789", # gone in May
  "nh_other_key_0123456789" # nas, flip by Friday
]
channels = ["zeta", "ntfy", "email"] # never sms: it pages the family
`)
	post := func(path string, form url.Values) {
		t.Helper()
		k, c := etags(t, s)
		form.Set("etag", k)
		if strings.HasPrefix(path, "/admin/channels") {
			form.Set("etag", c)
		}
		if rec := adminPost(t, s, path, adminEmail, form); rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, banner(rec))
		}
	}
	post("/admin/channels/ntfy/toggle", url.Values{"enable": {"1"}})
	post("/admin/callers/dev/grants", url.Values{"channel": {"ntfy"}})
	post("/admin/callers/dev/rotate", url.Values{})
	minted := mustCaller(t, keysPath, "dev").Keys[2]
	post("/admin/callers/dev/revoke", url.Values{"prefix": {prefixOf("nh_test_key_0123456789")}, "position": {"1"}, "confirm": {"1"}})

	if got, want := read(t, chansPath), "[ntfy]\ntype = \"ntfy\"\ntopic = \"tst\"\nenabled = true  # parked: change the topic before enabling\n"; got != want {
		t.Errorf("channels.toml:\n%s", got)
	}
	if got, want := read(t, keysPath), `[dev]
key = [
  # "nh_past_key_0123456789", # gone in May
  "nh_other_key_0123456789", # nas, flip by Friday
  "`+minted+`"
]
channels = ["ntfy"] # never sms: it pages the family
`; got != want {
		t.Errorf("keys.toml:\n%s", got)
	}
}

// fileMaker writes config files the way people might, and worse.
type fileMaker struct {
	*rand.Rand
	eol string
	n   int  // comments and keys so far; each has its own number
	off bool // one of the files is slightly wrong
}

func (m *fileMaker) pick(from ...string) string { return from[m.IntN(len(from))] }

func (m *fileMaker) comment() string {
	m.n++
	return fmt.Sprintf("#%s c%d%s", m.pick("", "#", " \"q", " 'q"), m.n, m.pick("", " ]", ", [x]", " = 1", " \"q\"", " \\")) + m.eol
}

// gap is what may stand between two parts of a list.
func (m *fileMaker) gap(secret bool) string {
	var b strings.Builder
	for m.IntN(5) < 2 {
		switch m.IntN(4) {
		case 0:
			b.WriteString(m.eol)
		case 1:
			b.WriteString(m.pick(" ", "  ", "\t"))
		case 2:
			b.WriteString(m.comment())
		case 3:
			if secret {
				m.n++
				b.WriteString(fmt.Sprintf(" # \"nh_parked__c%d_0123456789\",", m.n) + m.eol)
			}
		}
	}
	return b.String()
}

func (m *fileMaker) quote(s string) string {
	return m.pick(`"`+s+`"`, `"`+s+`"`, `'`+s+`'`, `"""`+s+`"""`, "'''"+m.eol+s+"'''", fmt.Sprintf(`"\u%04x%s"`, s[0], s[1:]))
}

func (m *fileMaker) list(secret bool, elements []string) string {
	b := "[" + m.gap(secret)
	for i, e := range elements {
		b += m.quote(e) + m.gap(secret)
		if i < len(elements)-1 || m.IntN(2) == 0 {
			b += "," + m.gap(secret)
		}
	}
	return b + "]"
}

func (m *fileMaker) set(name, value string) string {
	line := m.pick("", "", "  ") + name + m.pick(" = ", "=", " =\t") + value + m.pick("", " ")
	if m.IntN(2) == 0 {
		return line + m.comment()
	}
	return line + m.eol
}

// table puts settings under a header, in any order, with comments anywhere.
func (m *fileMaker) table(id string, settings ...string) string {
	var b strings.Builder
	loose := func() {
		for m.IntN(3) == 0 {
			b.WriteString(m.pick(m.eol, m.comment()))
		}
	}
	loose()
	b.WriteString("[" + id + "]" + m.pick("", " "+strings.TrimSuffix(m.comment(), m.eol)) + m.eol)
	m.Shuffle(len(settings), func(i, j int) { settings[i], settings[j] = settings[j], settings[i] })
	for _, s := range settings {
		loose()
		b.WriteString(s)
	}
	loose()
	return b.String()
}

func (m *fileMaker) finish(file string) string {
	if m.IntN(4) == 0 {
		file = strings.TrimRight(file, "\r\n")
	}
	if m.IntN(8) == 0 && len(file) > 0 { // slightly wrong, and often still legal
		m.off = true
		i := m.IntN(len(file))
		return file[:i] + m.pick("", ",", "]", `"`, "#", "\n", "=") + file[i+1:]
	}
	return file
}

var oneClickChannels = []string{"ntfy", "email", "phone", "log"}

func (m *fileMaker) files() (keys, channels string) {
	m.eol, m.off = m.pick("\n", "\n", "\r\n"), false
	for _, id := range oneClickChannels {
		settings := []string{m.set("type", `"ntfy"`), m.set("topic", m.quote("tst")), m.set("server", `"http://127.0.0.1:1"`)}
		if m.IntN(3) > 0 {
			settings = append(settings, m.set("enabled", m.pick("true", "false")))
		}
		channels += m.table(id, settings...)
	}
	for _, id := range []string{"dev", "cron", "nas"} {
		var held, grants []string
		for range 1 + m.IntN(4) {
			m.n++
			held = append(held, fmt.Sprintf("nh_%s%d_0123456789", m.pick("live_k", "k"), m.n))
		}
		for _, ch := range append(slices.Clone(oneClickChannels), "retired") {
			if m.IntN(2) == 0 {
				grants = append(grants, ch)
			}
		}
		m.Shuffle(len(grants), func(i, j int) { grants[i], grants[j] = grants[j], grants[i] })
		key := m.list(true, held)
		if len(held) == 1 && m.IntN(2) == 0 {
			key = m.quote(held[0])
		}
		settings := []string{m.set("key", key), m.set("channels", m.list(false, grants))}
		if m.IntN(3) == 0 {
			settings = append(settings, m.set("recent", "true"))
		}
		keys += m.table(id, settings...)
	}
	return m.finish(keys), m.finish(channels)
}

// commentsLeft lists the comments an edit has to leave: all but those that share
// a line with an element that goes and with none that stays.
func commentsLeft(t *testing.T, src string, path []string, gone []string) []string {
	t.Helper()
	tokens, err := tomledit.Tokens([]byte(src))
	if err != nil {
		t.Fatalf("%v\n%s", err, src)
	}
	var left []string
	for _, c := range tokens {
		if !c.Comment {
			continue
		}
		goes, stays := false, false
		for _, e := range tokens {
			if e.Comment || !c.Inside || !slices.Equal(e.Path, path) || e.End > c.Start || strings.Contains(src[e.End:c.Start], "\n") {
				continue
			}
			var v map[string]string
			if _, err := toml.Decode("v = "+src[e.Start:e.End], &v); err != nil {
				t.Fatal(err)
			}
			if slices.Contains(gone, v["v"]) {
				goes = true
			} else {
				stays = true
			}
		}
		if !goes || stays {
			left = append(left, src[c.Start:c.End])
		}
	}
	return left
}

// Any series of one-click edits, on any files the hub would load: each changes
// what it says and nothing else, comments included. On a file that does not load
// it changes nothing at all.
//
// HUBBUB_ONECLICK=1m runs it for that long instead of a fixed number of files.
func TestOneClickEditsOnRandomFiles(t *testing.T) {
	budget, _ := time.ParseDuration(os.Getenv("HUBBUB_ONECLICK"))
	seed := rand.Uint64()
	for shard := range uint64(6) {
		t.Run(fmt.Sprint(shard), func(t *testing.T) {
			t.Parallel()
			m := &fileMaker{Rand: rand.New(rand.NewPCG(seed, shard))}
			s, keysPath, chansPath := adminServer(t)
			// The files change under a store that only has to know the channels.
			writeFile(t, chansPath, "["+strings.Join(oneClickChannels, "]\ntype = \"ntfy\"\nenabled = false\n[")+"]\ntype = \"ntfy\"\nenabled = false\n")
			store, err := config.NewStore(&config.Config{KeysFile: keysPath, ChannelsFile: chansPath})
			if err != nil {
				t.Fatal(err)
			}
			s.Store = store

			files, edits, refused := 0, 0, 0
			for start := time.Now(); !t.Failed() && (files < 40 || time.Since(start) < budget); files++ {
				keys, chans := m.files()
				writeFile(t, keysPath, keys)
				writeFile(t, chansPath, chans)
				for range 1 + m.IntN(6) {
					if oneClick(t, s, m, keysPath, chansPath) {
						edits++
					} else {
						refused++
					}
				}
			}
			t.Logf("seed %d: %d files, %d edits, %d refused", seed, files, edits, refused)
		})
	}
}

// oneClick carries out one edit and checks what it did. It reports false for a
// file that does not load, which has to stay as it was.
func oneClick(t *testing.T, s *Server, m *fileMaker, keysPath, chansPath string) bool {
	t.Helper()
	file, path := s.Admin.Keys, keysPath
	action := m.pick("toggle", "grants", "rotate", "revoke", "revoke")
	if action == "toggle" {
		file, path = s.Admin.Channels, chansPath
	}
	src, etag, err := file.Read()
	if err != nil {
		t.Fatal(err)
	}
	before := string(src)
	loads := file.Validate(src, path) == nil

	form := url.Values{"etag": {etag}, "confirm": {"1"}}
	var id, setting string
	var want any
	var gone []string
	anyOf := func(list []string) []any {
		out := make([]any, len(list))
		for i, v := range list {
			out[i] = v
		}
		return out
	}
	if action == "toggle" {
		id, setting = m.pick(oneClickChannels...), "enabled"
		on := m.IntN(2)
		form.Set("enable", fmt.Sprint(on))
		want = on == 1
	} else {
		id = m.pick("dev", "cron", "nas")
		c := &config.Caller{Keys: []string{"nh_unknown_0123456789", ""}}
		if ring, err := config.ParseKeys(src, path); err == nil {
			found, ok := findCaller(ring, id)
			if !ok {
				return false // the header was the slightly wrong part
			}
			c = found
		}
		switch action {
		case "grants":
			setting = "channels"
			var grants []string
			for _, ch := range oneClickChannels {
				if m.IntN(2) == 0 {
					form.Add("channel", ch)
				}
			}
			for _, ch := range c.Channels {
				if slices.Contains(form["channel"], ch) {
					grants = append(grants, ch)
				} else {
					gone = append(gone, ch)
				}
			}
			for _, ch := range slices.Sorted(slices.Values(form["channel"])) {
				if !slices.Contains(grants, ch) {
					grants = append(grants, ch)
				}
			}
			want = anyOf(grants)
		case "rotate":
			setting = "key"
		case "revoke":
			setting = "key"
			if len(c.Keys) < 2 {
				return true
			}
			i := m.IntN(len(c.Keys))
			form.Set("prefix", prefixOf(c.Keys[i]))
			form.Set("position", fmt.Sprint(i+1))
			gone = c.Keys[i : i+1]
			want = anyOf(slices.Delete(slices.Clone(c.Keys), i, i+1))
			if loads {
				form.Del("confirm")
				page := adminPost(t, s, "/admin/callers/"+id+"/revoke", adminEmail, form)
				if page.Code != http.StatusOK || !m.off && strings.Contains(page.Body.String(), "nh_parked__") {
					t.Errorf("the confirmation is %d, or shows a parked key:\n%s", page.Code, before)
				}
				form.Set("confirm", "1")
			}
		}
	}
	url := "/admin/callers/" + id + "/" + action
	if action == "toggle" {
		url = "/admin/channels/" + id + "/toggle"
	}
	rec := adminPost(t, s, url, adminEmail, form)
	after := read(t, path)
	if !loads {
		if after != before && file.Validate([]byte(after), path) != nil {
			t.Errorf("%s left a file that does not load:\n%s\n--- from\n%s", url, after, before)
		}
		return false
	}
	fail := func(format string, args ...any) {
		t.Helper()
		t.Errorf("%s %v: %s\n--- before\n%s\n--- after\n%s", url, form, fmt.Sprintf(format, args...), before, after)
	}
	if rec.Code != http.StatusOK {
		// A file that is slightly wrong can load and still not take the edit:
		// a channel that lost its topic cannot be enabled.
		if !m.off || after != before {
			fail("%d %s", rec.Code, banner(rec))
		}
		return false
	}

	var b, a map[string]map[string]any
	if _, err := toml.Decode(before, &b); err != nil {
		t.Fatal(err)
	}
	if _, err := toml.Decode(after, &a); err != nil {
		fail("%v", err)
		return true
	}
	if b[id] == nil {
		return true
	}
	got := a[id][setting]
	if action == "rotate" {
		old, isList := b[id][setting].([]any)
		if !isList {
			old = []any{b[id][setting]}
		}
		list, _ := got.([]any)
		if len(list) != len(old)+1 || !reflect.DeepEqual(list[:len(old)], old) || len(fmt.Sprint(list[len(old)])) < 20 {
			fail("%q is %v", setting, got)
		}
	} else if !reflect.DeepEqual(got, want) {
		fail("%q is %v, want %v", setting, got, want)
	}
	delete(b[id], setting)
	delete(a[id], setting)
	if !reflect.DeepEqual(a, b) {
		fail("another value changed: %v, was %v", a, b)
	}
	if left, want := commentsLeft(t, after, nil, nil), commentsLeft(t, before, []string{id, setting}, gone); !slices.Equal(left, want) {
		fail("comments %q, want %q", left, want)
	}
	if crlf := strings.Count(before, "\r\n"); crlf > 0 && crlf == strings.Count(before, "\n") && bytes.Count([]byte(after), []byte("\n")) != strings.Count(after, "\r\n") {
		fail("line endings are mixed")
	}
	return true
}

// A token can be both user name and password. Where the password is commented
// out below the last setting, the user name is still hidden, though the comment
// is not part of what the editor shows; and a save puts the real one back.
func TestAParkedPasswordBelowTheSettingsHidesItsRepeats(t *testing.T) {
	const token = "one-t0ken-value"
	const head = "[mail]\ntype = \"smtp\"\nenabled = false\nusername = \"" + token + "\"\n"
	const next = "[ntfy]\ntype = \"ntfy\"\ntopic = \"t\"\nenabled = false\n"
	for name, between := range map[string]string{
		"touching the next header": "# password = \"" + token + "\"\n",
		"after a blank line":       "\n# password = \"" + token + "\"\n",
		"among others":             "\n# note\n\n# password = \"" + token + "\"\n\n# note\n",
	} {
		s, _, chansPath := adminServer(t)
		writeFile(t, chansPath, head+between+next)
		shown := func(rec *httptest.ResponseRecorder) bool { return strings.Contains(rec.Body.String(), token) }

		body, ok := openEditor(t, s, "mail")
		if !ok || !strings.Contains(body, "username = "+maskedSecret) || shown(adminGet(t, s, "/admin?edit=mail", adminEmail)) {
			t.Errorf("%s: the editor shows %q", name, body)
		}
		for _, confirm := range []bool{false, true} {
			if rec := saveSettings(t, s, "mail", body, confirm); rec.Code != http.StatusOK || shown(rec) || read(t, chansPath) != head+between+next {
				t.Errorf("%s: saved as it was: %d %s\n%s", name, rec.Code, banner(rec), read(t, chansPath))
			}
		}
		for _, confirm := range []bool{false, true} {
			if rec := saveSettings(t, s, "mail", body+"helo = \"h\"\n", confirm); rec.Code != http.StatusOK || shown(rec) {
				t.Errorf("%s: saved with a change: %d %s, or shows the token", name, rec.Code, banner(rec))
			}
		}
		if got := read(t, chansPath); got != head+"helo = \"h\"\n"+between+next {
			t.Errorf("%s: saved:\n%s", name, got)
		}
	}

	// No further than the next header: past it, the two are alike by chance.
	for _, setting := range []string{"password", "# password"} {
		s, _, chansPath := adminServer(t)
		writeFile(t, chansPath, head+"\n"+next+setting+" = \""+token+"\"\n")
		if body, _ := openEditor(t, s, "mail"); !strings.Contains(body, token) {
			t.Errorf("%s in another channel hides a value here: %q", setting, body)
		}
	}
}

// The page offers no grants for a caller without a key, but a form that sends
// some is still carried out.
func TestGrantsForACallerWithNoKey(t *testing.T) {
	s, keysPath, _ := adminServer(t)
	writeFile(t, keysPath, "[hook]\nurl_token = \"nh_url_token_0123456789\"\nchannels = [] # none yet\n")
	k, _ := etags(t, s)
	rec := adminPost(t, s, "/admin/callers/hook/grants", adminEmail, url.Values{"etag": {k}, "channel": {"ntfy"}})
	if got := read(t, keysPath); rec.Code != http.StatusOK || !strings.HasSuffix(got, "channels = [\"ntfy\"] # none yet\n") {
		t.Errorf("%d %s\n%s", rec.Code, banner(rec), got)
	}
}

// A comment run that touches a header is about the channel under it. It stays
// when the channel above goes, and shows no more of what is in it than before.
func TestDeletingAChannelLeavesTheNextOnesComments(t *testing.T) {
	const upper = "[a]\ntype = \"ntfy\"\ntopic = \"t\"\nenabled = false\n"
	const lower = "# b pages the on-call phone\n# password = \"parked-pa55\"\n[b]\ntype = \"ntfy\"\ntopic = \"t\"\n"
	s, _, chansPath := adminServer(t)
	writeFile(t, chansPath, upper+lower)

	body, ok := openEditor(t, s, "a")
	if !ok || strings.Contains(body, "#") {
		t.Errorf("the settings of a are %q", body)
	}
	if rec := saveSettings(t, s, "a", body+"# typed last", true); rec.Code != http.StatusOK {
		t.Fatalf("save: %d %s", rec.Code, banner(rec))
	}
	if got, want := read(t, chansPath), upper+"# typed last\n\n"+lower; got != want {
		t.Errorf("saved:\n%s", got)
	}

	rec := deleteChannel(t, s, "a")
	if page := rec.Body.String(); rec.Code != http.StatusOK || strings.Contains(page, "parked-pa55") {
		t.Errorf("the confirmation is %d, or shows the parked password: %s", rec.Code, banner(rec))
	}
	_, c := etags(t, s)
	if rec := adminPost(t, s, "/admin/channels/a/delete", adminEmail, url.Values{"etag": {c}, "confirm": {"1"}}); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, banner(rec))
	}
	if got := read(t, chansPath); got != lower {
		t.Errorf("left:\n%s", got)
	}
}
