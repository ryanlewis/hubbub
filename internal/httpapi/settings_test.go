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
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ryanlewis/hubbub/internal/config"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

var textarea = regexp.MustCompile(`(?s)<textarea name="body"[^>]*>(.*?)</textarea>`)

// openEditor returns what a browser would submit for a channel's settings with
// nothing typed: the first newline goes, and the rest become CRLF.
func openEditor(t *testing.T, s *Server, id string) (body string, ok bool) {
	t.Helper()
	page := adminGet(t, s, "/admin?edit="+url.QueryEscape(id), adminEmail).Body.String()
	m := textarea.FindStringSubmatch(page)
	if m == nil {
		return "", false
	}
	text := strings.ReplaceAll(html.UnescapeString(m[1]), "\r\n", "\n")
	return strings.ReplaceAll(strings.TrimPrefix(text, "\n"), "\n", "\r\n"), true
}

func saveSettings(t *testing.T, s *Server, id, body string, confirm bool) *httptest.ResponseRecorder {
	t.Helper()
	_, c := etags(t, s)
	form := url.Values{"etag": {c}, "body": {body}}
	if confirm {
		form.Set("confirm", "1")
	}
	return adminPost(t, s, "/admin/channels/"+id+"/settings", adminEmail, form)
}

const parkedHead = "[x]\ntype = \"smtp\"\nenabled = false\n"

// A masked credential comes back as the one on disk, whatever else changed
// around it — here always the block's type, and then one thing more.
func TestSavingKeepsMaskedCredentials(t *testing.T) {
	for _, tc := range []struct{ name, disk, submitted, want string }{
		{"a comment beside it", "password = \"pa55-word\"\n", "password = \"••••••••\"  # rotate in March\n", "password = \"pa55-word\"  # rotate in March\n"},
		{"no spaces", "password = \"pa55-word\"\n", "password=\"••••••••\"# soon\n", "password=\"pa55-word\"# soon\n"},
		{"other quotes round the mask", "password = \"pa55-word\"\n", "password = '••••••••'\n", "password = \"pa55-word\"\n"},
		{"beside a new setting", "password = \"pa55-word\"\n", "helo = \"h\"\npassword = \"••••••••\"\n", "helo = \"h\"\npassword = \"pa55-word\"\n"},
		{"moved", "password = \"pa55-word\"\nhost = \"h\"\n", "host = \"h\"\npassword = \"••••••••\"\n", "host = \"h\"\npassword = \"pa55-word\"\n"},
		{"the name in another case", "Password = \"pa55-word\"\n", "password = \"••••••••\"\n", "password = \"pa55-word\"\n"},
		{"a quoted name", "\"password\" = \"pa55-word\"\n", "\"password\" = \"••••••••\" # note\n", "\"password\" = \"pa55-word\" # note\n"},
		{"two in one block", "password = \"pa55-word\"\ntoken = \"t0ken-val\"\n", "token = \"••••••••\"\npassword = \"••••••••\"\n", "token = \"t0ken-val\"\npassword = \"pa55-word\"\n"},
		{"one of two replaced", "password = \"pa55-word\"\ntoken = \"t0ken-val\"\n", "password = \"new-one\"\ntoken = \"••••••••\"\n", "password = \"new-one\"\ntoken = \"t0ken-val\"\n"},
		{"deleted", "password = \"pa55-word\"\nhost = \"h\"\n", "host = \"h\"\n", "host = \"h\"\n"},
		{"beside a list left alone", "tokens = [\"t0ken-one\", \"t0ken-two\"] # a, b\n", "host = \"h\"\ntokens = [\"••••••••\", \"••••••••\"] # a, b\n", "host = \"h\"\ntokens = [\"t0ken-one\", \"t0ken-two\"] # a, b\n"},
		{"a list with one hidden value", "tokens = [\"t0ken-one\", true]\n", "tokens = [true, \"••••••••\"]\n", "tokens = [true, \"t0ken-one\"]\n"},
		{"commented out", "password = \"pa55-word\"\n", "# password = \"••••••••\"  # parked\n", "# password = \"pa55-word\"  # parked\n"},
		{"commented out with a note after it", "password = \"pa55-word\"\n", "# password = \"••••••••\" for now\n", "# password = \"pa55-word\" for now\n"},
		{"beside a commented-out one with a note", "# password = \"pa55-word\" for now\nhost = \"h\"\n", "# password = \"••••••••\" for now\nhost = \"new\"\n", "# password = \"pa55-word\" for now\nhost = \"new\"\n"},
		{"commented out and replaced", "password = \"pa55-word\"\n", "#password = \"••••••••\"\npassword = \"new-one\"\n", "#password = \"pa55-word\"\npassword = \"new-one\"\n"},
		{"commented out from several lines", "password = '''\npa\"55\nword'''\n", "# password = \"••••••••\"\n", `# password = "pa\"55\nword"` + "\n"},
		{"uncommented", "#  password = \"pa55-word\"\n", "password = \"••••••••\"\n", "password = \"pa55-word\"\n"},
		{"above an old one commented out", "password = \"pa55-word\"\n# password = \"old-word\"\n", "host = \"h\"\npassword = \"••••••••\"\n# password = \"••••••••\"\n", "host = \"h\"\npassword = \"pa55-word\"\n# password = \"old-word\"\n"},
		{"beside a mask already commented out", "password = \"pa55-word\"\n# password = \"••••••••\"\n", "host = \"h\"\npassword = \"••••••••\"\n# password = \"••••••••\"\n", "host = \"h\"\npassword = \"pa55-word\"\n# password = \"••••••••\"\n"},
		{"below bullets that were there", "# it shows as •••••••• here\npassword = \"pa55-word\" # not \"••••••••\"\n", "host = \"h\"\n# it shows as •••••••• here\npassword = \"••••••••\" # not \"••••••••\"\n", "host = \"h\"\n# it shows as •••••••• here\npassword = \"pa55-word\" # not \"••••••••\"\n"},
		{"commented out, last, after a blank line", "\npassword = \"pa55-word\"\n", "\n# password = \"••••••••\"\n", "# password = \"pa55-word\"\n"},
		{"commented out below other comments", "\n# mail\n\npassword = \"pa55-word\"\n", "\n# mail\n\n# password = \"••••••••\"\n", "# mail\n# password = \"pa55-word\"\n"},
		{"a list of one commented out over several lines", "tokens = [\n  \"t0ken-one\",\n]\n", "# tokens = [\n#   \"••••••••\",\n# ]\n", "# tokens = [\n#   \"t0ken-one\",\n# ]\n"},
		{"above a commented-out entry", "tokens = [\n  \"t0ken-one\",\n  # \"t0ken-two\", spare\n]\n", "host = \"h\"\ntokens = [\n  \"••••••••\",\n  # \"••••••••\", spare\n]\n", "host = \"h\"\ntokens = [\n  \"t0ken-one\",\n  # \"t0ken-two\", spare\n]\n"},
		{"above a commented-out list", "# tokens = [\n#   \"t0ken-one\",\n#   \"t0ken-two\" ]\n", "host = \"h\"\n# tokens = [\n#   \"••••••••\",\n#   \"••••••••\" ]\n", "host = \"h\"\n# tokens = [\n#   \"t0ken-one\",\n#   \"t0ken-two\" ]\n"},
		{"a user name that is the same", "username = \"one-t0ken\"\npassword = \"one-t0ken\"\n", "username = \"••••••••\"\npassword = \"new-one\"\n", "username = \"one-t0ken\"\npassword = \"new-one\"\n"},
		{"over several lines", "password = \"\"\"\npa55\n  word\"\"\"\n", "password = \"••••••••\" # note\n", "password = \"\"\"\npa55\n  word\"\"\" # note\n"},
		{"escapes as written", `password = "p\u0061\"55\\"` + "\n", "password = \"••••••••\"\n", `password = "p\u0061\"55\\"` + "\n"},
		{"one bullet of its own", "password = \"pa•55-word\"\n", "password = \"••••••••\"\nhost = \"h\"\n", "password = \"pa•55-word\"\nhost = \"h\"\n"},
		{"a bullet in a public setting", "from_name = \"a • b\"\n", "from_name = \"a • b\"\nhost = \"h\"\n", "from_name = \"a • b\"\nhost = \"h\"\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, chansPath := adminServer(t)
			const head = "[x]\ntype = \"ntfy\"\nenabled = false\n"
			writeFile(t, chansPath, parkedHead+tc.disk)
			body := strings.ReplaceAll("type = \"ntfy\"\nenabled = false\n"+tc.submitted, "\n", "\r\n")
			if rec := saveSettings(t, s, "x", body, false); rec.Code != http.StatusOK {
				t.Errorf("preview: status %d", rec.Code)
			}
			rec := saveSettings(t, s, "x", body, true)
			if rec.Code != http.StatusOK {
				t.Fatalf("save: status %d: %s", rec.Code, banner(rec))
			}
			if got := read(t, chansPath); got != head+tc.want {
				t.Errorf("got:\n%s\nwant:\n%s", got, head+tc.want)
			}
		})
	}
}

var bannerText = regexp.MustCompile(`(?s)<div class="banner [a-z]+">(.*?)</div>`)

func banner(rec *httptest.ResponseRecorder) string {
	m := bannerText.FindStringSubmatch(rec.Body.String())
	if m == nil {
		return ""
	}
	return html.UnescapeString(m[1])
}

// Where a mask has no one credential to stand for, the answer is a refusal that
// names the setting, before the confirmation and again after it.
func TestSavingRefusesAMaskItCannotPlace(t *testing.T) {
	for _, tc := range []struct{ name, disk, submitted, want string }{
		{"renamed", "password = \"pa55-word\"\n", "passwd = \"••••••••\"\n", "passwd was left as"},
		{"duplicated", "password = \"pa55-word\"\n", "password = \"••••••••\"\npassword = \"••••••••\"\n", "already been defined"},
		{"typed inside the mask", "password = \"pa55-word\"\n", "password = \"••••••••x\"\n", "password has a • in it"},
		{"part of the mask", "password = \"pa55-word\"\n", "password = \"•••\"\n", "password has a • in it"},
		{"in an escape", "password = \"pa55-word\"\n", `password = "\u2022\u2022"` + "\n", "password has a • in it"},
		{"one of a list removed", "tokens = [\"t0ken-one\", \"t0ken-two\"]\n", "tokens = [\"••••••••\"]\n", "tokens: it is not clear"},
		{"one of a list replaced", "tokens = [\"t0ken-one\", \"t0ken-two\"]\n", "tokens = [\"new-token\", \"••••••••\"]\n", "tokens: it is not clear"},
		{"entries swapped", "tokens = [1, \"t0ken-one\", 2, \"t0ken-two\"]\n", "tokens = [2, \"••••••••\", 1, \"••••••••\"]\n", "tokens: it is not clear"},
		{"an entry replaced by another", "tokens = [1,\n \"t0ken-one\", 2, \"t0ken-two\"]\n", "tokens = [3,\n \"••••••••\", 2, \"••••••••\"]\n", "tokens: it is not clear"},
		{"commented-out ones swapped", "# password = \"old-word\" # May\n# password = \"older-word\" # June\n", "# password = \"••••••••\" # June\n# password = \"••••••••\" # May\n", "password: it is not clear"},
		{"swapped with a commented-out one", "password = \"pa55-word\"\n# password = \"old-word\"\n", "# password = \"••••••••\"\npassword = \"••••••••\"\n", "password: it is not clear"},
		{"one of the two deleted", "password = \"pa55-word\"\n# password = \"old-word\"\n", "password = \"••••••••\"\n", "password: it is not clear"},
		{"kept and commented out", "password = \"pa55-word\"\n", "password = \"••••••••\"\n# password = \"••••••••\"\n", "password: it is not clear"},
		{"commented out without its quotes", "password = \"pa55-word\"\n", "# password = ••••••••\n", "line 3 "},
		{"commented out and altered", "password = \"pa55-word\"\n", "# password = •••••••\n", "line 3 "},
		{"commented out as a note", "password = \"pa55-word\"\n", "# password: \"••••••••\"\n", "line 3 "},
		{"in a note below its replacement", "password = \"pa55-word\"\n", "password = \"new-one\"\n# old password: \"••••••••\"\n", "line 4 "},
		{"in a note beside its replacement", "password = \"pa55-word\"\n", "password = \"new-one\" # was \"••••••••\"\n", "password (line 3) "},
		{"in a note without quotes", "password = \"pa55-word\"\n", "password = \"new-one\" # was ••••••••\n", "password (line 3) "},
		{"in a note beside a commented-out replacement", "password = \"pa55-word\"\n", "# password = \"new-one\" # was \"••••••••\"\n", "line 3 "},
		{"commented out beside its replacement", "password = \"pa55-word\"\n", "password = \"new-one\" # password = \"••••••••\"\n", "password (line 3) "},
		{"commented out beside another setting", "password = \"pa55-word\"\nhost = \"h\"\n", "host = \"h\" # password = \"••••••••\"\n", "host (line 3) "},
		{"inside another value", "password = \"pa55-word\"\n", "server = \"https://u:••••••••@h\"\n", "server (line 3) "},
		{"a second copy of bullets that were there", "# •••\npassword = \"pa55-word\"\n", "# •••\n# •••\npassword = \"••••••••\"\n", "line 4 "},
		{"a new credential with a bullet", "password = \"pa55-word\"\n", "password = \"a•b\"\n", "edit the file by hand"},
		{"a note on a list's first line changed", "tokens = [ # prod, dev\n  \"t0ken-one\",\n  \"t0ken-two\",\n]\n", "tokens = [ # dev, prod\n  \"••••••••\",\n  \"••••••••\",\n]\n", "tokens: it is not clear"},
		{"one of a list commented out", "tokens = [\n  \"t0ken-one\",\n  \"t0ken-two\",\n]\n", "tokens = [\n  \"••••••••\",\n#  \"••••••••\",\n]\n", "tokens: it is not clear"},
		{"an entry commented out in place of another", "tokens = [\n  \"t0ken-one\",\n  # \"t0ken-two\",\n]\n", "tokens = [\n  # \"••••••••\",\n]\n", "tokens: it is not clear"},
		{"a list swapped for a commented-out one", "tokens = [\n  \"t0ken-one\",\n]\n# tokens = [\n#   \"t0ken-two\",\n# ]\n", "tokens = [\n  \"••••••••\",\n]\n", "tokens: it is not clear"},
		{"beside a stray commented-out entry", "tokens = [\n  \"t0ken-one\",\n]\n# \"t0ken-two\",\n", "tokens = []\n# \"••••••••\",\n", "a commented-out entry: it is not clear"},
		{"uncommented where it would be two", "# to = \"one@b.c\", \"two@b.c\"\n", "to = [\"••••••••\"]\n", "to would not keep"},
		{"in a public setting", "host = \"h\"\n", "host = \"••••••••\"\n", "host was left as"},
		{"the mask on disk", "password = \"••••••••\"\n", "password = \"••••••••\"\nhost = \"h\"\n", "password holds the mask on disk"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, chansPath := adminServer(t)
			before := parkedHead + tc.disk
			writeFile(t, chansPath, before)
			for _, confirm := range []bool{false, true} {
				rec := saveSettings(t, s, "x", "type = \"smtp\"\nenabled = false\n"+tc.submitted, confirm)
				if rec.Code != http.StatusBadRequest || !strings.Contains(banner(rec), tc.want) {
					t.Errorf("confirm=%v: status %d, %q; want 400 and %q", confirm, rec.Code, banner(rec), tc.want)
				}
			}
			if got := read(t, chansPath); got != before {
				t.Errorf("a refused save was written:\n%s", got)
			}
		})
	}
}

// configGen writes legal config files in every spelling TOML has.
type configGen struct {
	*rand.Rand
	shapes  map[string]bool
	secrets []string // decoded, in the pieces that lie on one line
}

func (g *configGen) pick(xs ...string) string { return xs[g.IntN(len(xs))] }

func (g *configGen) word(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = "abcdefghijkmnpqrstuvwxyz23456789"[g.IntN(32)]
	}
	return string(b)
}

func (g *configGen) shape(names ...string) string {
	n := g.pick(names...)
	g.shapes[n] = true
	return n
}

// secret returns the TOML text of a credential.
func (g *configGen) secret() string {
	a, b := g.word(22+g.IntN(8)), g.word(22+g.IntN(8))
	g.secrets = append(g.secrets, a, b)
	switch g.shape("basic", "literal", "awkward", "escaped", "ml", "ml-literal", "ml-lines", "ml-quotes") {
	case "literal":
		return "'" + a + "'"
	case "awkward":
		return `"` + a + g.pick(" # ", " = [", "]", ", ", "'", `\"`, `\\`) + b + `"`
	case "escaped":
		return fmt.Sprintf(`"\u%04x%s"`, a[0], a[1:])
	case "ml":
		return `"""` + a + `"""`
	case "ml-literal":
		return "'''\n" + a + "'''"
	case "ml-lines":
		return "\"\"\"\n" + a + g.pick("\n", "\n[y]\n", "\n\n# ", " \\\n  ") + b + `"""`
	case "ml-quotes":
		return `"""` + a + `"` + b + `""""`
	}
	return `"` + a + `"`
}

// quoted is a credential on one line, as a comment might hold it.
func (g *configGen) quoted() string {
	a := g.word(22)
	g.secrets = append(g.secrets, a)
	return g.pick(`"`+a+`"`, "'"+a+"'")
}

// oddComment is a setting commented out in a way that is not TOML any more, if
// it ever was.
func (g *configGen) oddComment(name string) string {
	a, b := g.word(22), g.word(22)
	g.secrets = append(g.secrets, a, b)
	return g.pick(
		name+` = "\$`+a+`" # don't use, it's old`,
		name+` = "\$`+a+`" # don't use`,
		name+` = "\$`+a+`" # was "`+b+`"`,
		`"`+name+`" = "\$`+a+`"`,
		name+` = "`+a+`" revoked in May`,
		name+` = "`+a,
		name+` = '`+a,
		name+` = "\`+a+`" "`+b,
		name+` = "x", password = "`+a+`"`,
		name+` = { user = "x", password = '`+a+`' },`,
		name+` = ["\$`+a+`", "`+b+`"] # it's "gone"`,
		`old `+name+` = "`+a+`"`,
		// Below prose, so that it is not an entry of a list that is public.
		"spare\n# "+`"\$`+a+`", '`+b+`'`,
	)
}

// mixed is an element of a list that is not all strings.
func (g *configGen) mixed() string {
	return g.pick("42", "true", `""`, "[]", g.secret())
}

func (g *configGen) name(n string) string {
	switch g.shape("bare", "quoted", "literal name", "other case") {
	case "quoted":
		return `"` + n + `"`
	case "literal name":
		return "'" + n + "'"
	case "other case":
		return strings.ToUpper(n[:1]) + n[1:]
	}
	return n
}

// block writes one table from `name = value` pairs.
func (g *configGen) block(id string, pairs [][2]string) (top, table string) {
	shape := g.shape("table", "table", "table", "inline block", "dotted")
	var b strings.Builder
	switch shape {
	case "inline block":
		var parts []string
		for _, p := range pairs {
			parts = append(parts, g.name(p[0])+" = "+p[1])
		}
		return id + " = { " + strings.Join(parts, ", ") + " }\n", ""
	case "dotted":
		for _, p := range pairs {
			b.WriteString(id + "." + g.name(p[0]) + " = " + p[1] + "\n")
		}
		return b.String(), ""
	}
	b.WriteString(g.pick("[", "[ ") + g.pick(id, `"`+id+`"`) + "]" + g.pick("", " # note") + "\n" + g.pick("", "\n"))
	for _, p := range pairs {
		if g.IntN(4) == 0 {
			old := g.word(12)
			if !slices.Contains(channelSettings.public, p[0]) && !slices.Contains(callerSettings.public, p[0]) {
				g.secrets = append(g.secrets, old)
				b.WriteString(g.pick("", "# "+p[0]+" = [\n#  "+g.quoted()+",\n# "+g.quoted()+"]\n", "# "+g.quoted()+", # spare\n"))
			}
			b.WriteString(g.pick("# ", "#", "## ") + p[0] + " = " + g.pick(`"`+old+`"`, `"••••••••"`, "••••••••", "[", `["a", "b"]`) + "\n")
		}
		if g.IntN(4) == 0 {
			b.WriteString("# " + g.oddComment(p[0]) + "\n")
		}
		b.WriteString(g.name(p[0]) + g.pick(" = ", "=", "\t=  ") + p[1] + g.pick("", "  # why", "\t") + "\n" + g.pick("", "", "\n"))
	}
	return "", b.String() + "\n"
}

func (g *configGen) list(n int, item func() string) string {
	sep := g.pick(", ", ",\n  ", ", # note\n  ")
	var items []string
	for range n {
		items = append(items, item())
		if g.IntN(5) == 0 {
			items[len(items)-1] = "\n  # " + g.pick("", "was ") + g.quoted() + g.pick(",", " until May") + "\n  " + items[len(items)-1]
		}
	}
	return "[" + g.pick("", "\n  ") + strings.Join(items, sep) + g.pick("", "\n") + "]"
}

func (g *configGen) channels() string {
	var tops, tables string
	add := func(id string, pairs [][2]string) {
		g.Shuffle(len(pairs), func(i, j int) { pairs[i], pairs[j] = pairs[j], pairs[i] })
		top, table := g.block(id, pairs)
		tops, tables = tops+top, tables+table
	}
	add("ntfy", [][2]string{{"type", `"ntfy"`}, {"topic", `"tst"`}, {"token", g.secret()}})
	add("email", [][2]string{{"type", `"smtp"`}, {"host", `"h"`}, {"from", `"a@b.c"`}, {"to", `["a@b.c"]`}, {"password", g.secret()}})
	add("old", [][2]string{{"type", `"smtp"`}, {"enabled", "false"}, {"api_key", g.secret()},
		{"later", g.secret()}, {"tokens", g.list(1+g.IntN(3), g.secret)}, {"extra_token", g.list(1+g.IntN(3), g.mixed)}, {"pin", "9182736455"}})
	g.secrets = append(g.secrets, "9182736455")
	return "# Channels.\n\n" + tops + "\n" + tables
}

// editorSeeds is enough to write every spelling several times over; raise it by
// hand after changing how a block is taken apart.
const editorSeeds = 60

// However a file writes its settings, opening the editor and saving with nothing
// typed leaves every byte alone.
func TestSavingUnchangedSettingsChangesNothing(t *testing.T) {
	var mu sync.Mutex
	shapes := map[string]bool{}
	files, editable := 0, 0
	t.Run("seeds", func(t *testing.T) {
		for seed := range uint64(editorSeeds) {
			t.Run(fmt.Sprint(seed), func(t *testing.T) {
				t.Parallel()
				g := &configGen{Rand: rand.New(rand.NewPCG(seed, 3)), shapes: map[string]bool{}}
				chans := g.channels()
				if g.IntN(3) == 0 {
					chans = strings.ReplaceAll(chans, "\n", "\r\n")
				}
				if _, err := config.ParseChannels([]byte(chans), "c"); err != nil {
					t.Fatalf("seed %d: the generator wrote a file that does not load: %v\n%s", seed, err, chans)
				}
				s, _, chansPath := adminServer(t)
				writeFile(t, chansPath, chans)

				edited := 0
				for _, id := range []string{"ntfy", "email", "old"} {
					body, ok := openEditor(t, s, id)
					if !ok {
						continue
					}
					edited++
					rec := saveSettings(t, s, id, body, false)
					if rec.Code != http.StatusOK || !strings.Contains(banner(rec), "Nothing to change") {
						t.Fatalf("seed %d: saving %s unchanged: status %d, %q\n%s\nsubmitted:\n%s", seed, id, rec.Code, banner(rec), chans, body)
					}
					if rec := saveSettings(t, s, id, body, true); rec.Code != http.StatusOK {
						t.Fatalf("seed %d: confirming %s unchanged: %d %q", seed, id, rec.Code, banner(rec))
					}
					if got := read(t, chansPath); got != chans {
						t.Fatalf("seed %d: saving %s unchanged rewrote the file:\n%q\n%q", seed, id, chans, got)
					}
					// One line more is that line and nothing else.
					if rec := saveSettings(t, s, id, "# extra\r\n"+body, true); rec.Code != http.StatusOK {
						t.Fatalf("seed %d: adding a line to %s: %d %q\n%s", seed, id, rec.Code, banner(rec), chans)
					}
					got := read(t, chansPath)
					if i := strings.Index(got, "# extra"); i < 0 || got[:i]+got[i+strings.Index(got[i:], "\n")+1:] != chans {
						t.Fatalf("seed %d: adding a line to %s changed more:\n%q\n%q", seed, id, chans, got)
					}
					writeFile(t, chansPath, chans)
				}
				mu.Lock()
				defer mu.Unlock()
				maps.Copy(shapes, g.shapes)
				files++
				editable += edited
			})
		}
	})
	// The property says nothing about a spelling that was never written.
	if want := 15; len(shapes) != want || editable < files {
		t.Errorf("%d shapes (want %d), %d blocks edited in %d files: %v", len(shapes), want, editable, files, slices.Sorted(maps.Keys(shapes)))
	}
}

// However odd the comments around it, a credential that is left alone is the
// one on disk after another setting changes.
func TestSavingBesideAnOddComment(t *testing.T) {
	for _, comment := range []string{
		`# api_key = "pa\$\$word" # don't use, it's old`,
		`# password = "C:\pw" # was "old"`,
		`# "password" = "C:\pw"`,
		`# password = "never closed`,
		`# password = "hunter2" (expired March)`,
		`# auth = { user = "u", password = "hunter2" },`,
		`# auth = { user = "\$u", password = "hunter2" }`,
		`# tokens = ["\$a", "b"] # was "c"`,
	} {
		s, _, chansPath := adminServer(t)
		file := parkedHead + "host = \"h\"\n" + comment + "\npassword = \"live-word\"\n"
		writeFile(t, chansPath, file)
		body, ok := openEditor(t, s, "x")
		want := strings.Replace(file, `"h"`, `"h2"`, 1)
		if !ok {
			// Not offered, and refused all the same if it is sent.
			t.Logf("not editable: %s", comment)
			body, want = "type = \"smtp\"\nenabled = false\nhost = \"h2\"\npassword = \"••••••••\"\n", file
		}
		rec := saveSettings(t, s, "x", strings.Replace(body, `"h"`, `"h2"`, 1), true)
		if got := read(t, chansPath); got != want {
			t.Errorf("%s: %d %s\n%s", comment, rec.Code, banner(rec), got)
		}
	}
}

// A page that lists other values than the block on disk is no guide to what its
// masks stand for, whoever made it.
func TestMasksAreNotMatchedAcrossADifferentPage(t *testing.T) {
	const disk = "host = \"h\"\npassword = \"live\"\ntoken = \"other\"\n"
	for page, ok := range map[string]bool{
		"host = \"h\"\npassword = \"••••••••\"\ntoken = \"••••••••\"\n":   true,
		"password = \"••••••••\"\ntoken = \"••••••••\"\n":                 false, // fewer
		"host = \"h\"\ntoken = \"••••••••\"\npassword = \"••••••••\"\n":   false, // another order
		"host = \"h\"\n# password = \"••••••••\"\ntoken = \"••••••••\"\n": false, // commented out
		"host = \"h\"\npassword = \"live\"\ntoken = \"••••••••\"\n":       false, // not masked
	} {
		if _, err := unmaskSecrets([]byte("token = \"••••••••\"\n"), []byte(page), []byte(disk), []byte(disk)); (err == nil) != ok {
			t.Errorf("%q: %v", page, err)
		}
	}
}

// The last look does not depend on how the masks were matched up.
func TestAMaskOnlyEverStandsForTheValueOnDisk(t *testing.T) {
	const disk = "host = \"h\"\npassword = \"live\"\ntokens = [1, \"a\", \"b\"]\n# password = \"old\"\n# pin = \"past\"\n"
	for _, tc := range []struct {
		submitted, result string
		ok                bool
	}{
		{"Password = \"••••••••\"\n", "Password = \"live\"\n", true},
		{"password = \"••••••••\"\n", "password = \"h\"\n", false},
		{"password = \"••••••••\"\n", "password = \"••••••••\"\n", false},
		{"password = \"••••••••\"\n", "", false},
		{"password = \"typed\"\n", "password = \"typed\"\n", true},
		{"password = \"••••••••\"\n", "password = \"old\"\n", false},
		{"pin = \"••••••••\"\n", "pin = \"past\"\n", true},
		{"pin = \"••••••••\"\n", "pin = \"live\"\n", false},
		{"token = \"••••••••\"\n", "token = \"live\"\n", false},
		{"tokens = [\"••••••••\", \"••••••••\"]\n", "tokens = [\"a\", \"b\"]\n", true},
		{"tokens = [\"••••••••\", \"••••••••\"]\n", "tokens = [\"b\", \"a\"]\n", false},
	} {
		if err := checkKept([]byte(tc.submitted), []byte(tc.result), []byte(disk)); (err == nil) != tc.ok {
			t.Errorf("%q saved as %q: %v", tc.submitted, tc.result, err)
		}
	}
}

// Commenting a credential out hides it no less than leaving it in place.
func TestCommentedOutCredentialStaysHidden(t *testing.T) {
	s, _, chansPath := adminServer(t)
	writeFile(t, chansPath, parkedHead+"password = \"pa55-word\"\n")
	const submitted = "type = \"smtp\"\nenabled = false\n# password = \"••••••••\"\n"
	d := html.UnescapeString(diffOf(t, saveSettings(t, s, "x", submitted, false).Body.String()))
	if strings.Contains(d, "pa55-word") || !strings.Contains(d, `+ # password = "••••••••"`) {
		t.Errorf("diff:\n%s", d)
	}
	saveSettings(t, s, "x", submitted, true)
	if body, _ := openEditor(t, s, "x"); strings.Contains(body, "pa55-word") {
		t.Errorf("the editor shows it:\n%s", body)
	}
}

// A file that would come out of the form differently is left as it is when
// nothing was typed, confirmed or not.
func TestSavingUnchangedKeepsLineEndings(t *testing.T) {
	for _, file := range []string{
		"[x]\ntype = \"smtp\"\nenabled = false\npassword = \"pa55-word\"",
		"[x]\r\ntype = \"smtp\"\r\nenabled = false\r\npassword = \"pa55-word\"",
		"[x]\ntype = \"smtp\"\nenabled = false\r\npassword = \"\"\"pa55\r\nword\"\"\"\n",
		"\ufeff[x]\ntype = \"smtp\"\nenabled = false\n\n# password = \"pa55-word\"\n",
	} {
		s, _, chansPath := adminServer(t)
		writeFile(t, chansPath, file)
		body, _ := openEditor(t, s, "x")
		if rec := saveSettings(t, s, "x", body, true); rec.Code != http.StatusOK {
			t.Errorf("%q: status %d: %s", file, rec.Code, banner(rec))
		}
		if got := read(t, chansPath); got != file {
			t.Errorf("got  %q\nwant %q", got, file)
		}
	}
}

// The most ordinary layout there is: the credential last, a blank line above it
// and another block below. Commented out, it has to be there on the next visit.
func TestCommentedOutCredentialComesBack(t *testing.T) {
	const next = "\n[y]\ntype = \"smtp\"\nenabled = false\n"
	s, _, chansPath := adminServer(t)
	writeFile(t, chansPath, parkedHead+"\npassword = \"pa55-word\"\n"+next)
	body, _ := openEditor(t, s, "x")
	saveSettings(t, s, "x", strings.Replace(body, "password", "# password", 1), true)
	if got, want := read(t, chansPath), parkedHead+"# password = \"pa55-word\"\n"+next; got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	body, _ = openEditor(t, s, "x")
	saveSettings(t, s, "x", strings.Replace(body, "# password", "password", 1), true)
	if got, want := read(t, chansPath), parkedHead+"password = \"pa55-word\"\n"+next; got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}
