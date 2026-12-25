package httpapi

import (
	"fmt"
	"html"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// A comment that touches a header is about the channel under it, so a password
// commented out there hides what repeats it in that channel, on every page.
func TestAParkedPasswordAboveTheHeaderHidesItsRepeats(t *testing.T) {
	const token = "one-t0ken-value"
	const parked = "# password = \"" + token + "\"\n"
	const push = "[push]\ntype = \"smtp\"\nenabled = false\nusername = \"" + token + "\"\n"
	const other = "[other]\ntype = \"ntfy\"\ntopic = \"t\"\nenabled = false\n"
	for name, tc := range map[string]struct {
		file  string
		shown bool
	}{
		"at the top of the file":      {parked + push + other, false},
		"after a blank line":          {other + "\n" + parked + push, false},
		"touching the settings above": {other + parked + push, false},
		"among others":                {other + "\n# was\n" + parked + "# until May\n" + push, false},
		"in a list":                   {other + "\n# tokens = [\n#   \"" + token + "\",\n# ]\n" + push, false},
		"with a quoted header":        {other + "\n" + parked + strings.Replace(push, "[push]", "[ \"push\" ] # note", 1), false},
		"with CRLF":                   {strings.ReplaceAll(other+"\n"+parked+push, "\n", "\r\n"), false},
		// This one is about the channel before, or about none.
		"with a blank line below it": {other + "\n" + parked + "\n" + push, true},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, chansPath := adminServer(t)
			writeFile(t, chansPath, tc.file)
			body, ok := openEditor(t, s, "push")
			if !ok || strings.Contains(body, token) != tc.shown {
				t.Fatalf("the editor shows %q", body)
			}
			check := func(what string, page string) {
				t.Helper()
				if strings.Contains(html.UnescapeString(page), token) != tc.shown {
					t.Errorf("%s: the token is shown, or hidden, against what was expected", what)
				}
			}
			check("deleting it", deleteChannel(t, s, "push").Body.String())
			check("deleting the other", deleteChannel(t, s, "other").Body.String())
			check("saving", saveSettings(t, s, "push", body+"helo = \"h\"\r\n", false).Body.String())
			if rec := saveSettings(t, s, "push", body, true); rec.Code != http.StatusOK || read(t, chansPath) != tc.file {
				t.Errorf("saved as it was: %d %s\n%s", rec.Code, banner(rec), read(t, chansPath))
			}
			if rec := saveSettings(t, s, "push", body+"helo = \"h\"\r\n", true); rec.Code != http.StatusOK || strings.Count(read(t, chansPath), token) != 2 {
				t.Errorf("saved with a change: %d %s\n%s", rec.Code, banner(rec), read(t, chansPath))
			}
		})
	}
}

// The comments above the header and those below the settings do not run on from
// one another: a list left open above would make a public address of the entry.
func TestCommentsAboveAndBelowAreReadApart(t *testing.T) {
	const token = "one-t0ken-value"
	s, _, chansPath := adminServer(t)
	writeFile(t, chansPath, "# to = [\n[push]\ntype = \"smtp\"\nenabled = false\nusername = \""+token+"\"\n# \""+token+"\",\n[other]\ntype = \"ntfy\"\ntopic = \"t\"\n")
	if body, ok := openEditor(t, s, "push"); !ok || strings.Contains(body, token) {
		t.Errorf("the editor shows %q", body)
	}
}

// The other way round: the comment repeats what the channel under it hides.
func TestACommentAboveTheHeaderDoesNotRepeatAPassword(t *testing.T) {
	const token = "one-t0ken-value"
	s, _, chansPath := adminServer(t)
	writeFile(t, chansPath, "[other]\ntype = \"ntfy\"\ntopic = \"t\"\nenabled = false\n\n# username = \""+token+"\"\n[push]\ntype = \"smtp\"\nenabled = false\npassword = \""+token+"\"\n")
	for _, id := range []string{"other", "push"} {
		if d := diffText(t, deleteChannel(t, s, id)); strings.Contains(d, token) || !strings.Contains(d, "# username = ") {
			t.Errorf("deleting %s shows:\n%s", id, d)
		}
	}
}

// The settings of a channel with a table inside it are not all in one place, so
// they are not offered, wherever that table stands. Enabling is one line and goes
// on as before.
func TestAChannelWithATableInsideItIsNotOffered(t *testing.T) {
	const token = "one-t0ken-value"
	const push = "[push]\ntype = \"smtp\"\nenabled = false\nusername = \"" + token + "\"\n"
	for name, tc := range map[string]struct {
		file    string
		toggles bool
	}{
		"above":            {"[push.auth]\npassword = \"" + token + "\"\n\n" + push, true},
		"above, a list":    {"[[\"push\".auth]]\npassword = \"" + token + "\"\n\n" + push, true},
		"above, a note":    {"# password = \"" + token + "\"\n[push.auth]\n\n" + push, true},
		"with one between": {"[push.auth]\npassword = \"" + token + "\"\n[a]\ntype = \"ntfy\"\n" + push, true},
		"above, dotted":    {"push.auth.password = \"" + token + "\"\n" + push, true},
		"above, one line":  {"push.password = \"" + token + "\"\n" + push, true},
		"below":            {push + "[push.auth]\npassword = \"" + token + "\"\n", false},
	} {
		s, _, chansPath := adminServer(t)
		s.Admin.Channels.Validate = anyFile // the hub does not know the inner setting
		writeFile(t, chansPath, tc.file)
		page := adminGet(t, s, "/admin?edit=push", adminEmail).Body.String()
		if _, ok := openEditor(t, s, "push"); ok || strings.Contains(page, token) || !strings.Contains(page, `id="ch-push"`) {
			t.Errorf("%s: the page offers the settings, shows the token or lacks the channel", name)
		}
		for _, confirm := range []bool{false, true} {
			rec := saveSettings(t, s, "push", "type = \"smtp\"\nenabled = false\nhelo = \"h\"\n", confirm)
			if rec.Code != http.StatusBadRequest || !strings.Contains(banner(rec), "by hand") || read(t, chansPath) != tc.file {
				t.Errorf("%s: a save sent anyway: %d %q", name, rec.Code, banner(rec))
			}
		}
		_, c := etags(t, s)
		rec := adminPost(t, s, "/admin/channels/push/toggle", adminEmail, url.Values{"etag": {c}, "enable": {"1"}})
		if (rec.Code == http.StatusOK) != tc.toggles {
			t.Errorf("%s: enabling: %d %q", name, rec.Code, banner(rec))
		}
	}
}

// Whether all of a channel's settings are under its header cannot be told in a
// file that does not parse, wherever the fault is.
func TestAFileThatDoesNotParseOffersNoSettings(t *testing.T) {
	const push = "[push]\ntype = \"smtp\"\nenabled = false\nusername = \"one-t0ken-value\"\n"
	const other = "[other]\ntype = \"ntfy\"\n"
	for name, src := range map[string]string{
		"a broken line":      push + "[other]\ntype = \n",
		"a table twice":      other + push + other,
		"an unclosed string": "[other]\ntoken = \"abc\n" + push,
	} {
		s, _, chansPath := adminServer(t)
		writeFile(t, chansPath, src)
		if body, ok := openEditor(t, s, "push"); ok {
			t.Errorf("%s: offered %q", name, body)
		}
		if rec := saveSettings(t, s, "push", "type = \"smtp\"\n", true); rec.Code != http.StatusBadRequest || read(t, chansPath) != src {
			t.Errorf("%s: a save sent anyway: %d %q", name, rec.Code, banner(rec))
		}
	}
}

// parkedFile writes channels whose user names may repeat a password commented
// out somewhere, and says for each channel what must not be on a page.
func parkedFile(m *rand.Rand, ids []string) (src string, hidden map[string][]string) {
	hidden = map[string][]string{}
	n := 0
	var prev string
	for _, id := range ids {
		// Runs of comments, each with a blank line or nothing before the next. The
		// last one touches the header if there is nothing after it.
		var tokens []string
		for range m.IntN(3) {
			touches := m.IntN(2) == 0
			var run string
			var in []string
			for range 1 + m.IntN(3) {
				n++
				tok := fmt.Sprintf("t0ken-%d-value", n)
				switch m.IntN(5) {
				case 0:
					run += "# a note\n"
				case 1:
					run += "# " + []string{"host", "topic", "enabled"}[m.IntN(3)] + " = \"public\"\n"
				case 2:
					run, in = run+"# tokens = [\n#   \""+tok+"\",\n# ]\n", append(in, tok)
				default:
					run, in = run+[]string{"# ", "#", "  ## "}[m.IntN(3)]+"password = \""+tok+"\"\n", append(in, tok)
				}
			}
			src += run
			tokens = append(tokens, in...)
			if prev != "" {
				hidden[prev] = append(hidden[prev], in...)
			}
			if !touches {
				src, tokens = src+"\n", nil
			}
		}
		hidden[id] = append(hidden[id], tokens...)
		src += "[" + id + "]\ntype = \"smtp\"\nenabled = false\nfrom = \"public\"\n"
		if m.IntN(3) == 0 {
			n++
			src += fmt.Sprintf("password = \"t0ken-%d-value\"\n", n)
			hidden[id] = append(hidden[id], fmt.Sprintf("t0ken-%d-value", n))
		}
		src += "username = \"USER-" + id + "\"\n"
		prev = id
	}
	// Known only now: a user name may repeat what stands below its channel too.
	for _, id := range ids {
		user := "just-a-name"
		if h := hidden[id]; len(h) > 0 && m.IntN(4) > 0 {
			user = h[m.IntN(len(h))]
		}
		src = strings.Replace(src, "USER-"+id, user, 1)
	}
	return src, hidden
}

// Wherever a password is commented out around a channel, no page shows what
// repeats it there, what is public stays readable, and a save puts back every
// byte.
//
// HUBBUB_PARKED=1m runs it for that long instead of a fixed number of files.
func TestParkedPasswordsOnRandomFiles(t *testing.T) {
	budget, _ := time.ParseDuration(os.Getenv("HUBBUB_PARKED"))
	seed := rand.Uint64()
	for shard := range uint64(4) {
		t.Run(fmt.Sprint(shard), func(t *testing.T) {
			t.Parallel()
			m := rand.New(rand.NewPCG(seed, shard))
			s, _, chansPath := adminServer(t)
			files := 0
			for start := time.Now(); !t.Failed() && (files < 40 || time.Since(start) < budget); files++ {
				ids := []string{"a", "b.c", "d"}[:1+m.IntN(3)]
				src, hidden := parkedFile(m, slices.Clone(ids))
				for _, id := range ids {
					src = strings.Replace(src, "[b.c]", "[\"b.c\"]", 1)
					if m.IntN(9) == 0 && !strings.Contains(src, "\r") {
						src = strings.ReplaceAll(src, "\n", "\r\n")
					}
					writeFile(t, chansPath, src)
					body, ok := openEditor(t, s, id)
					pages := map[string]string{
						"the editor":   body,
						"deleting":     diffText(t, deleteChannel(t, s, id)),
						"saving":       diffText(t, saveSettings(t, s, id, body+"helo = \"h\"\r\n", false)),
						"saving as is": saveSettings(t, s, id, body, true).Body.String(),
					}
					if !ok || read(t, chansPath) != src {
						t.Errorf("not offered, or saved with nothing typed:\n%s\n--- from\n%s", read(t, chansPath), src)
					}
					for what, page := range pages {
						for _, tok := range hidden[id] {
							if strings.Contains(html.UnescapeString(page), tok) {
								t.Errorf("%s of %s shows %s:\n%s\n--- from\n%s", what, id, tok, page, src)
							}
						}
					}
					_, name, _ := strings.Cut(src, "["+id+"]")
					if id == "b.c" {
						_, name, _ = strings.Cut(src, "[\"b.c\"]")
					}
					_, name, _ = strings.Cut(name, "username = ")
					if !strings.Contains(body, "from = \"public\"") || strings.HasPrefix(name, "\"just-a-name\"") && !strings.Contains(body, "just-a-name") {
						t.Errorf("the editor hides what is public:\n%s\n--- from\n%s", body, src)
					}
				}
			}
			t.Logf("seed %d: %d files", seed, files)
		})
	}
}
