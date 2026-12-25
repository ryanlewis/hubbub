package httpapi

import (
	"fmt"
	"html"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/ryanlewis/hubbub/internal/config"
	"github.com/ryanlewis/hubbub/internal/outbox"
)

// A channel's id may hold dots, and it is one id everywhere: in the file the
// loader reads, on the page, in the delivery log and as the spool directory.
func TestAChannelIDWithDots(t *testing.T) {
	for _, id := range []string{"home.phone", "my.phone", ".phone", "phone.", "a..b", "..."} {
		t.Run(id, func(t *testing.T) {
			s, keysPath, chansPath := adminServer(t)
			const home = "[home]\ntype = \"ntfy\"\ntopic = \"x\"\nenabled = false\n"
			writeFile(t, chansPath, home)
			do := func(path string, form url.Values) string {
				t.Helper()
				_, c := etags(t, s)
				form.Set("etag", c)
				rec := adminPost(t, s, path, adminEmail, form)
				if rec.Code != http.StatusOK {
					t.Fatalf("%s: %d %s\n%s", path, rec.Code, banner(rec), read(t, chansPath))
				}
				return html.UnescapeString(rec.Body.String())
			}
			ids := func(want ...string) {
				t.Helper()
				set, err := config.ParseChannels([]byte(read(t, chansPath)), "channels.toml")
				if err != nil {
					t.Fatal(err)
				}
				slices.Sort(want)
				if got := set.IDs(); !slices.Equal(got, want) {
					t.Fatalf("the file defines %q, want %q:\n%s", got, want, read(t, chansPath))
				}
			}

			page := do("/admin/channels", url.Values{"id": {id}, "type": {"ntfy"}})
			ids("home", id)
			for _, want := range []string{`id="ch-` + id + `"`, `action="/admin/channels/` + id + `/toggle"`, `href="/admin?edit=` + id + `#ch-` + id + `"`} {
				if !strings.Contains(page, want) {
					t.Errorf("the page has no %s", want)
				}
			}
			body, ok := openEditor(t, s, id)
			if !ok {
				t.Fatal("its settings are not offered for editing")
			}
			do("/admin/channels/"+id+"/settings", url.Values{"body": {body + "topic = \"t\"\nserver = \"http://127.0.0.1:1\"\n"}, "confirm": {"1"}})
			do("/admin/channels/"+id+"/toggle", url.Values{"enable": {"1"}})
			do("/admin/channels/home/toggle", url.Values{"enable": {"1"}})
			do("/admin/channels/home/toggle", url.Values{"enable": {"0"}})
			ids("home", id)

			// As the watcher and main do, neither of which runs here.
			store, err := config.NewStore(&config.Config{KeysFile: keysPath, ChannelsFile: chansPath})
			if err != nil {
				t.Fatal(err)
			}
			s.Store = store
			var run []outbox.ChannelRuntime
			for _, ch := range s.Store.Channels().All() {
				run = append(run, outbox.ChannelRuntime{ID: ch.ID, Enabled: ch.Enabled, Adapter: ch.Adapter})
			}
			if err := s.Engine.SetChannels(run); err != nil {
				t.Fatal(err)
			}
			do("/admin/channels/"+id+"/test", url.Values{})
			spools, err := filepath.Glob(filepath.Join(filepath.Dir(filepath.Dir(chansPath)), "*", "spool", id))
			if err != nil || len(spools) != 1 {
				t.Errorf("spool directories %q, %v", spools, err)
			} else if fi, err := os.Stat(spools[0]); err != nil || !fi.IsDir() {
				t.Errorf("%v", err)
			}
			var targets []any
			sent := false
			for _, l := range readLog(t, keysPath) {
				if l["kind"] == "admin" {
					targets = append(targets, l["detail"])
				}
				if ch, ok := l["channels"].(map[string]any); ok && ch[id] != nil && len(ch) == 1 {
					sent = true
				}
			}
			if !slices.Equal(targets, []any{id, id, id, "home", "home"}) || !sent {
				t.Errorf("the log names %q, and the test send under its id: %v", targets, sent)
			}

			k, _ := etags(t, s)
			if rec := adminPost(t, s, "/admin/callers/dev/grants", adminEmail, url.Values{"etag": {k}, "channel": {id}}); rec.Code != http.StatusOK {
				t.Errorf("grant: %d %s", rec.Code, banner(rec))
			}
			if got := mustCaller(t, keysPath, "dev").Channels; !slices.Equal(got, []string{id}) {
				t.Errorf("granted %q", got)
			}

			do("/admin/channels/"+id+"/delete", url.Values{"confirm": {"1"}})
			if got := read(t, chansPath); got != home {
				t.Errorf("deleting it left:\n%s", got)
			}
		})
	}
}

// A name is taken however the file spells it.
func TestCreatingAChannelThatIsThereAlready(t *testing.T) {
	for _, header := range []string{`["home.phone"]`, `['home.phone']`, `[ "home\u002ephone" ]`} {
		s, _, chansPath := adminServer(t)
		src := header + "\ntype = \"ntfy\"\nenabled = false\n"
		writeFile(t, chansPath, src)
		_, c := etags(t, s)
		rec := adminPost(t, s, "/admin/channels", adminEmail, url.Values{"etag": {c}, "id": {"home.phone"}, "type": {"ntfy"}})
		if rec.Code != http.StatusBadRequest || !strings.Contains(banner(rec), "already exists") || read(t, chansPath) != src {
			t.Errorf("%s: %d %s\n%s", header, rec.Code, banner(rec), read(t, chansPath))
		}
	}
}

// What another table is called, or holds, is no reason to refuse an edit here.
func TestLegalNeighboursDoNotBlockAnEdit(t *testing.T) {
	const ntfy = "[ntfy]\ntype = \"ntfy\"\ntopic = \"t\"\nenabled = false\n"
	const dev = "[dev]\nkey = \"nh_dev_key_0123456789\"\nchannels = []\n"
	const old = "[old]\ntype = \"ntfy\"\nenabled = false\n"
	const cron = "[cron]\nkey = \"nh_cron_key_0123456789\"\nchannels = []\n"
	for _, other := range []string{
		"[\"ntfy.old\"]\ntype = \"ntfy\"\nenabled = false\n",
		old + "[\"old\".more]\n",
		old + "[['old'.'']]\n",
		old + "x = nan\n",
		old + "x = [{}]\n",
		cron + "[\"cron\".defaults]\npriority = \"high\"\n",
		cron + "['cron'.\"defaults\"]\npriority = \"high\"\n",
		"[\"cron\".defaults]\npriority = \"high\"\n" + cron,
	} {
		s, keysPath, chansPath := adminServer(t)
		path, action, before := chansPath, "/admin/channels/ntfy/toggle", ntfy
		want := strings.Replace(ntfy, "false", "true", 1)
		if strings.Contains(other, cron) {
			path, action, before = keysPath, "/admin/callers/dev/grants", dev
			want = strings.Replace(dev, "[]", "[\"ntfy\"]", 1)
		}
		writeFile(t, path, before+other)
		k, etag := etags(t, s)
		if path == keysPath {
			etag = k
		}
		rec := adminPost(t, s, action, adminEmail, url.Values{"etag": {etag}, "enable": {"1"}, "channel": {"ntfy"}})
		if rec.Code != http.StatusOK || read(t, path) != want+other {
			t.Errorf("%d %s\n%s", rec.Code, banner(rec), read(t, path))
		}
	}
}

// The hub knows these, so "no such table" on its own would be no help. For one it
// does not know, there is nothing to edit by hand either.
func TestATableWithoutAHeaderIsLeftToTheOperator(t *testing.T) {
	const byHand = "edit the file by hand"
	for src, want := range map[string]bool{
		"dev = { key = \"nh_test_key_0123456789\", channels = [] }\n":            true,
		"dev.key = \"nh_test_key_0123456789\"\n\"dev\".channels = []\n":          true,
		"[cron]\nkey = \"nh_test_key_0123456789\"\nchannels = [\"dev\"] # dev\n": false,
	} {
		s, keysPath, _ := adminServer(t)
		writeFile(t, keysPath, src)
		for _, action := range []string{"grants", "rotate", "delete"} {
			k, _ := etags(t, s)
			rec := adminPost(t, s, "/admin/callers/dev/"+action, adminEmail, url.Values{"etag": {k}})
			if rec.Code != http.StatusBadRequest || strings.Contains(banner(rec), byHand) != want || read(t, keysPath) != src {
				t.Errorf("%s: %d %q\n%s", action, rec.Code, banner(rec), read(t, keysPath))
			}
		}
	}
}

// Pressing Apply on a confirmation must not be how the operator finds out that
// the edit was never going to be made.
func TestNoConfirmationForAnEditTheLoaderRefuses(t *testing.T) {
	const old, cur = "nh_oldkey_aaaa_0123456789", "nh_newkey_zzzz_0123456789"
	s, keysPath, chansPath := adminServer(t)
	src := "[dev]\nKey = [\"" + old + "\", \"" + cur + "\"]\nchannels = []\n"
	writeFile(t, keysPath, src)
	k, _ := etags(t, s)
	form := url.Values{"etag": {k}, "prefix": {prefixOf(old)}, "position": {"1"}}
	first := adminPost(t, s, "/admin/callers/dev/revoke", adminEmail, form)
	form.Set("confirm", "1")
	second := adminPost(t, s, "/admin/callers/dev/revoke", adminEmail, form)
	if first.Code != http.StatusBadRequest || !strings.Contains(banner(first), `sets both "Key" and "key"`) || banner(first) != banner(second) {
		t.Errorf("asked first: %d %q\nthen: %d %q", first.Code, banner(first), second.Code, banner(second))
	}
	if read(t, keysPath) != src {
		t.Error("a refused edit was written")
	}

	before := read(t, chansPath)
	rec := saveSettings(t, s, "ntfy", "type = \"ntfy\"\n", false)
	if rec.Code != http.StatusBadRequest || !strings.Contains(banner(rec), "topic") || read(t, chansPath) != before {
		t.Errorf("settings without a topic: %d %q", rec.Code, banner(rec))
	}
}

// The hub does not load such a file, but the page still lists what is in it. What
// to mask in a channel is decided from all of its settings, so one that is split
// over two blocks is not shown.
func TestTwoTablesOfOneNameAreNotShown(t *testing.T) {
	const token = "one-t0ken-value"
	for _, again := range []string{"[home]", "[\"home\"]"} {
		s, _, chansPath := adminServer(t)
		writeFile(t, chansPath, "[home]\ntype = \"smtp\"\npassword = \""+token+"\"\n"+again+"\ntype = \"smtp\"\nusername = \""+token+"\"\n")
		if page := adminGet(t, s, "/admin?edit=home", adminEmail).Body.String(); strings.Contains(page, token) || !strings.Contains(page, `id="ch-home"`) {
			t.Errorf("%s: the page shows the token, or not the channel", again)
		}
	}
}

// A page from before the cut moved holds half a character. Loading it again is
// all that takes, so it must not send anyone to the file.
func TestAPrefixCutInsideACharacterAsksForAReload(t *testing.T) {
	s, keysPath, _ := adminServer(t)
	const key = "nh_abcdef\u00e90123456789"
	writeFile(t, keysPath, "[dev]\nkey = [\""+key+"\", \"nh_other_key_0123456789\"]\nchannels = []\n")
	k, _ := etags(t, s)
	rec := adminPost(t, s, "/admin/callers/dev/revoke", adminEmail, url.Values{"etag": {k}, "prefix": {sentBack(key[:keyPrefixLen] + "…")}, "position": {"1"}})
	if b := banner(rec); rec.Code != http.StatusBadRequest || !strings.Contains(b, "reload") || strings.Contains(b, "by hand") {
		t.Errorf("%d %q", rec.Code, b)
	}
}

// sentBack is a form value after a browser has parsed and submitted it.
func sentBack(v string) string {
	v = strings.ToValidUTF8(v, "\uFFFD")
	v = strings.ReplaceAll(v, "\x00", "\uFFFD")
	v = strings.ReplaceAll(strings.ReplaceAll(v, "\r\n", "\n"), "\r", "\n")
	return strings.ReplaceAll(v, "\n", "\r\n")
}

// The page names a key by its first characters, so those have to come back from
// a browser as they were sent.
func TestRevokingKeysWithUnusualCharacters(t *testing.T) {
	const byHand = "edit keys.toml by hand"
	for _, tc := range []struct{ name, key, refusal string }{
		{"two bytes across the cut", "nh_abcdefé0123456789", ""},
		{"three bytes across the cut", "nh_abcde€€0123456789", ""},
		{"four bytes across the cut", "nh_abcd\U0001F511\U0001F511012345", ""},
		{"all wide", strings.Repeat("\U0001F511", 6), ""},
		{"a tab", "nh_a\tbcdef0123456789", ""},
		{"a line break past the prefix", "nh_abcdefg\n0123456789", ""},
		{"a line break", "nh_a\nbcdef0123456789", byHand},
		{"a carriage return", "nh_a\rbcdef0123456789", byHand},
		{"a NUL", "nh_a\x00bcdef0123456789", byHand},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, keysPath, _ := adminServer(t)
			const other = "nh_other_key_0123456789"
			src := "[dev]\nkey = [" + tomlString(tc.key) + ", \"" + other + "\"]\nchannels = []\n"
			writeFile(t, keysPath, src)
			if p := strings.TrimSuffix(prefixOf(tc.key), "…"); len(p) > keyPrefixLen || !strings.HasPrefix(tc.key, p) {
				t.Errorf("shows %q", p)
			}

			page := adminGet(t, s, "/admin", adminEmail).Body.String()
			for _, step := range []string{"asking", "applying"} {
				form := revokeForms(page, "dev")[0]
				for name := range form {
					form.Set(name, sentBack(form.Get(name)))
				}
				rec := adminPost(t, s, "/admin/callers/dev/revoke", adminEmail, form)
				if tc.refusal != "" {
					if rec.Code != http.StatusBadRequest || !strings.Contains(banner(rec), tc.refusal) || read(t, keysPath) != src {
						t.Errorf("%s: %d %q", step, rec.Code, banner(rec))
					}
					return
				}
				if rec.Code != http.StatusOK {
					t.Fatalf("%s: %d %q", step, rec.Code, banner(rec))
				}
				page = rec.Body.String()
			}
			if got := mustCaller(t, keysPath, "dev").Keys; !slices.Equal(got, []string{other}) {
				t.Errorf("left %q", got)
			}
		})
	}
}

// namedTable is one channel or caller in a random file.
type namedTable struct {
	id    string
	shape string // what is unusual about it, "" for what every edit has to work on
}

// nameMaker writes files whose tables are hard to tell apart by their text.
type nameMaker struct{ *rand.Rand }

func (m nameMaker) pick(from ...string) string { return from[m.IntN(len(from))] }

// part spells one name in a header.
func (m nameMaker) part(name string) string {
	spelt := []string{`"` + name + `"`, `'` + name + `'`, fmt.Sprintf(`"\u%04x%s"`, name[0], name[1:])}
	if !strings.Contains(name, ".") {
		spelt = append(spelt, name, name, name)
	}
	gap := m.pick("", "", "", " ", "\t")
	return gap + m.pick(spelt...) + gap
}

// file has a table for some of the ids, each with these settings, and extra where
// a table has a header. sub is a table that may stand inside one, with its
// settings.
func (m nameMaker) file(ids []string, settings func() []string, extra, sub, subSettings string) (string, []namedTable) {
	var top, rest strings.Builder
	var tables []namedTable
	for _, i := range m.Perm(len(ids))[:1+m.IntN(len(ids))] {
		t := namedTable{id: ids[i]}
		lines := settings()
		m.Shuffle(len(lines), func(i, j int) { lines[i], lines[j] = lines[j], lines[i] })
		switch m.IntN(12) {
		case 0:
			t.shape = "inline table"
			top.WriteString(m.part(t.id) + "= { " + strings.Join(lines, ", ") + " }\n")
		case 1:
			t.shape = "dotted settings, no header"
			for _, l := range lines {
				top.WriteString(m.part(t.id) + "." + l + "\n")
			}
		default:
			if m.IntN(6) == 0 {
				n := m.IntN(len(lines))
				t.shape = "a setting in capitals"
				lines[n] = strings.ToUpper(lines[n][:1]) + lines[n][1:]
			} else if m.IntN(6) == 0 {
				n := m.IntN(len(lines))
				t.shape = "a setting in quotes"
				name, value, _ := strings.Cut(lines[n], " ")
				lines[n] = `"` + name + `" ` + value
			}
			block := m.pick("", "\n", "# about "+t.id+"\n", "\n# ["+t.id+"]\n") + "[" + m.part(t.id) + "]" + m.pick("", " # ["+t.id+"]") + "\n" + strings.Join(lines, "\n") + "\n" + extra
			if sub != "" && m.IntN(6) == 0 {
				t.shape = "a table inside it"
				inner := "[" + m.part(t.id) + "." + m.part(sub) + "]\n" + subSettings
				if m.IntN(3) == 0 {
					block, inner = inner, block // legal, if odd
				}
				block += inner
			}
			rest.WriteString(block)
		}
		tables = append(tables, t)
	}
	return top.String() + rest.String(), tables
}

// reading is what the parser makes of a file, with each table as text so that
// two can be compared whatever is in them, NaN included.
func reading(t *testing.T, src string) map[string]map[string]string {
	t.Helper()
	var file map[string]map[string]any
	if _, err := toml.Decode(src, &file); err != nil {
		t.Fatalf("%v\n%s", err, src)
	}
	out := map[string]map[string]string{}
	for id, table := range file {
		out[id] = map[string]string{}
		for k, v := range table {
			out[id][k] = fmt.Sprintf("%#v", v)
		}
	}
	return out
}

// particulars is what differs between two refusals for the same reason.
var particulars = regexp.MustCompile(`"[^"]*"|line \d+|\S+\.x\b`)

// Any edit, on any file the hub would load: the parser reads the same before and
// after except for what was asked, or the edit is refused, the same way on both
// steps, and the file is as it was. What has nothing unusual about it is never
// refused; what is, and why, is counted and logged.
//
// HUBBUB_NAMES=1m runs it for that long instead of a fixed number of files.
func TestEditsOnFilesWithLookAlikeNames(t *testing.T) {
	budget, _ := time.ParseDuration(os.Getenv("HUBBUB_NAMES"))
	seed := rand.Uint64()
	var mu sync.Mutex
	refused := map[string]int{}
	files, edits := 0, 0
	t.Run("shards", func(t *testing.T) {
		for shard := range uint64(6) {
			t.Run(fmt.Sprint(shard), func(t *testing.T) {
				t.Parallel()
				m := nameMaker{rand.New(rand.NewPCG(seed, shard))}
				s, keysPath, chansPath := adminServer(t)
				for n, start := 0, time.Now(); !t.Failed() && (n < 60 || time.Since(start) < budget); n++ {
					why, ok := m.edit(t, s, keysPath, chansPath)
					mu.Lock()
					files++
					if ok {
						edits++
					} else {
						refused[why]++
					}
					mu.Unlock()
				}
			})
		}
	})
	t.Logf("seed %d: %d files, %d edits made", seed, files, edits)
	for _, why := range slices.Sorted(maps.Keys(refused)) {
		t.Logf("%6d refused: %s", refused[why], why)
	}
}

// edit makes a file, carries out one edit and checks it. For a refusal it says
// what was refused and why.
func (m nameMaker) edit(t *testing.T, s *Server, keysPath, chansPath string) (why string, ok bool) {
	t.Helper()
	const first, second = "nh_first_key_0123456789", "nh_second_key_0123456789"
	chanIDs := []string{"home", "home.phone", "phone", "home-phone", "Home", "home.", ".home", "home.phone.old", "a.b", "a", "b", "123", "1.5", "true"}
	callerIDs := []string{"dev", "Dev", "dev-1", "1", "false", "defaults", "key"}
	path, f, ids := chansPath, s.Admin.Channels, chanIDs
	var src string
	var tables []namedTable
	action := m.pick("create", "toggle", "settings", "delete")
	if onKeys := m.IntN(2) == 0; onKeys {
		path, f, ids = keysPath, s.Admin.Keys, callerIDs
		action = m.pick("create", "grants", "rotate", "revoke", "delete")
		n := 0
		src, tables = m.file(ids, func() []string {
			n++
			return []string{fmt.Sprintf(`key = ["%s%d", "%s%d"]`, first, n, second, n), `channels = ["ntfy"]`}
		}, "", "defaults", "priority = \"high\"\n")
	} else {
		// Only a parked channel may hold a setting the hub does not know.
		extra, sub, enabled := "", "", []string{"true", "false"}
		if m.IntN(2) == 0 {
			extra, enabled = m.pick("x = nan\n", "x = [{}]\n", "x = \"\"\"\n[home]\n[\"home.phone\"]\nenabled = maybe\n\"\"\"\n", "x = [\n  [\"home\"],\n]\n"), enabled[1:]
			sub = m.pick("more", "phone", "")
		}
		src, tables = m.file(ids, func() []string {
			lines := []string{`type = "ntfy"`, `topic = "t"`, "enabled = " + m.pick(enabled...)}
			return lines[:len(lines)-m.IntN(len(enabled))]
		}, extra, sub, "")
	}
	writeFile(t, path, src)
	if err := f.Validate([]byte(src), path); err != nil {
		t.Fatalf("made a file that does not load: %v\n%s", err, src)
	}
	before := reading(t, src)

	target := namedTable{id: ids[m.IntN(len(ids))], shape: "no such table"}
	if action != "create" || m.IntN(4) == 0 {
		target = tables[m.IntN(len(tables))]
	}
	if i := slices.IndexFunc(tables, func(x namedTable) bool { return x.id == target.id }); i >= 0 {
		target = tables[i]
	}
	id := target.id
	want := maps.Clone(before)
	want[id] = maps.Clone(before[id])

	form, url := url.Values{}, "/admin/callers"
	if path == chansPath {
		url = "/admin/channels"
	}
	if action == "create" {
		form.Set("id", id)
	} else {
		url += "/" + id + "/" + action
	}
	switch action {
	case "create":
		form.Set("type", "ntfy")
		want[id] = map[string]string{"type": `"ntfy"`, "enabled": "false"}
	case "toggle":
		form.Set("enable", m.pick("0", "1"))
		want[id]["enabled"] = fmt.Sprint(form.Get("enable") == "1")
	case "settings":
		body, offered := openEditor(t, s, id)
		if !offered && target.shape == "" {
			t.Errorf("the settings of %q are not offered:\n%s", id, src)
		}
		form.Set("body", strings.Replace(body, ` = "t"`, ` = "other"`, 1))
		for k, v := range want[id] {
			if v == `"t"` {
				want[id][k] = `"other"`
			}
		}
	case "delete":
		delete(want, id)
	case "grants":
		want[id]["channels"] = `[]interface {}{}`
	case "revoke":
		form.Set("prefix", prefixOf(second))
		form.Set("position", "2")
		want[id]["key"] = regexp.MustCompile(`, "[^"]*"`).ReplaceAllString(want[id]["key"], "")
	}

	k, c := etags(t, s)
	form.Set("etag", k)
	if path == chansPath {
		form.Set("etag", c)
	}
	asks := action == "settings" || action == "delete" || action == "revoke"
	var asked *httptest.ResponseRecorder
	if asks {
		asked = adminPost(t, s, url, adminEmail, form)
		form.Set("confirm", "1")
	}
	rec := adminPost(t, s, url, adminEmail, form)
	after := read(t, path)
	fail := func(format string, args ...any) {
		t.Helper()
		t.Errorf("%s %v: %s\n--- before\n%s--- after\n%s", url, form, fmt.Sprintf(format, args...), src, after)
	}
	if asks && (asked.Code != rec.Code || rec.Code != http.StatusOK && banner(asked) != banner(rec)) {
		fail("asked first: %d %q, then %d %q", asked.Code, banner(asked), rec.Code, banner(rec))
	}
	if rec.Code != http.StatusOK {
		taken := action == "create" && before[id] != nil
		if form.Get("enable") == "1" && strings.Contains(banner(rec), "unknown setting") {
			target.shape = "enabling what only loads while parked"
		}
		if target.shape == "" && !taken || target.shape == "no such table" || after != src {
			fail("%d %s", rec.Code, banner(rec))
		}
		if taken {
			return "create: there is one already", false
		}
		return action + ", " + target.shape + ": " + particulars.ReplaceAllString(banner(rec), "_"), false
	}
	if err := f.Validate([]byte(after), path); err != nil {
		fail("%v", err)
		return "", true
	}
	got := reading(t, after)
	if action == "create" && path == keysPath {
		if len(got[id]["key"]) < 20 || got[id]["channels"] != `[]interface {}{}` || before[id] != nil {
			fail("made %v", got[id])
		}
		want[id] = got[id]
	}
	if action == "rotate" {
		added, isAdded := strings.CutPrefix(got[id]["key"], strings.TrimSuffix(before[id]["key"], "}")+", ")
		if !isAdded || len(added) < 20 || strings.Contains(added, ",") {
			fail("key is %s", got[id]["key"])
		}
		want[id]["key"] = got[id]["key"]
	}
	if !reflect.DeepEqual(got, want) {
		fail("reads as %v, want %v", got, want)
	}
	return "", true
}
