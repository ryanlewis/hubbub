package httpapi

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ryanlewis/hubbub/internal/config"
)

// unwatchedServer has one channel in use and one parked. The store loads a save a
// moment after the page that reports it is drawn, or seconds after, if a send to a
// channel that went is in flight. Nothing watches the files here, so it never does.
func unwatchedServer(t *testing.T) (s *Server, keysPath, chansPath string) {
	t.Helper()
	s, keysPath, chansPath = adminServer(t)
	writeFile(t, chansPath, `# Channels.

[ntfy]
type = "ntfy"
topic = "tst"

[spare]
type = "ntfy"
topic = "x"
enabled = false
`)
	store, err := config.NewStore(&config.Config{KeysFile: keysPath, ChannelsFile: chansPath})
	if err != nil {
		t.Fatal(err)
	}
	s.Store = store
	return s, keysPath, chansPath
}

func TestThePageAfterAChannelSaveShowsTheSave(t *testing.T) {
	card := regexp.MustCompile(`id="ch-([^"]+)">\s*<div class="head">\s*<span class="ident">\s*<h3>[^<]*</h3>\s*(?:<span class="tag">([^<]*)</span>)?\s*</span>\s*<span class="badge \w+">(\w+)<`)
	box := regexp.MustCompile(`name="channel" value="([^"]*)"[^>]*>[^<]*(<span class="paused">)?`)

	for name, tc := range map[string]struct {
		path  string
		form  url.Values
		cards []string
		boxes []string
	}{
		"created": {"", url.Values{"id": {"home"}, "type": {"smtp"}},
			[]string{"ntfy ntfy enabled", "spare ntfy disabled", "home smtp disabled"}, []string{"home paused", "ntfy", "spare paused"}},
		"enabled": {"/spare/toggle", url.Values{"enable": {"1"}},
			[]string{"ntfy ntfy enabled", "spare ntfy enabled"}, []string{"ntfy", "spare"}},
		"disabled": {"/ntfy/toggle", url.Values{"enable": {"0"}},
			[]string{"ntfy ntfy disabled", "spare ntfy disabled"}, []string{"ntfy paused", "spare paused"}},
		"given another type": {"/spare/settings", url.Values{"body": {"type = \"smtp\"\nenabled = false\n"}, "confirm": {"1"}},
			[]string{"ntfy ntfy enabled", "spare smtp disabled"}, []string{"ntfy", "spare paused"}},
		"deleted": {"/spare/delete", url.Values{"confirm": {"1"}},
			[]string{"ntfy ntfy enabled"}, []string{"ntfy"}},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, _ := unwatchedServer(t)
			_, c := etags(t, s)
			tc.form.Set("etag", c)
			rec := adminPost(t, s, "/admin/channels"+tc.path, adminEmail, tc.form)
			if rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, banner(rec))
			}
			var cards, boxes []string
			for _, m := range card.FindAllStringSubmatch(rec.Body.String(), -1) {
				cards = append(cards, m[1]+" "+m[2]+" "+m[3])
			}
			for _, m := range box.FindAllStringSubmatch(rec.Body.String(), -1) {
				if m[2] != "" {
					m[1] += " paused"
				}
				boxes = append(boxes, m[1])
			}
			if !slices.Equal(cards, tc.cards) {
				t.Errorf("the page lists %q, want %q", cards, tc.cards)
			}
			if !slices.Equal(boxes, tc.boxes) {
				t.Errorf("a caller can be granted %q, want %q", boxes, tc.boxes)
			}
		})
	}
}

// The page offers a new channel at once, so it has to take what is ticked there, and
// go on offering it: a grant whose box is missing is dropped by the next save.
func TestAChannelCanBeGrantedBeforeItsSaveIsLoaded(t *testing.T) {
	s, keysPath, chansPath := unwatchedServer(t)
	grant := func(channels ...string) *httptest.ResponseRecorder {
		k, _ := etags(t, s)
		return adminPost(t, s, "/admin/callers/dev/grants", adminEmail, url.Values{"etag": {k}, "channel": channels})
	}
	_, c := etags(t, s)
	if rec := adminPost(t, s, "/admin/channels", adminEmail, url.Values{"etag": {c}, "id": {"home"}, "type": {"ntfy"}}); rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, banner(rec))
	}
	rec := grant("home", "ntfy")
	if rec.Code != http.StatusOK {
		t.Errorf("grant: %d %s", rec.Code, banner(rec))
	}
	if got := mustCaller(t, keysPath, "dev").Channels; !slices.Equal(got, []string{"ntfy", "home"}) {
		t.Errorf("granted %q", got)
	}
	if !strings.Contains(rec.Body.String(), `name="channel" value="home" checked`) {
		t.Error("the page that confirms the grant does not show it")
	}

	if rec := grant("nowhere"); rec.Code != http.StatusBadRequest || !strings.Contains(banner(rec), "no channel called") {
		t.Errorf("a channel that is nowhere: %d %s", rec.Code, banner(rec))
	}
	// With a file that says nothing, it is up to the store.
	writeFile(t, chansPath, "[home")
	if rec := grant("home"); rec.Code != http.StatusBadRequest {
		t.Errorf("a channel only the broken file names: %d %s", rec.Code, banner(rec))
	}
	if rec := grant("ntfy", "spare"); rec.Code != http.StatusOK {
		t.Errorf("channels the store knows: %d %s", rec.Code, banner(rec))
	}
}

// A hand edit caught half-way leaves channels out. Their boxes have to stay, or saving
// any grant from that page takes the others away.
func TestAHalfWrittenFileTakesNoBoxesAway(t *testing.T) {
	s, _, chansPath := unwatchedServer(t)
	writeFile(t, chansPath, "[spare]\ntype = \"ntfy\"\nenabled = false\n")
	if body := adminGet(t, s, "/admin", adminEmail).Body.String(); !strings.Contains(body, `name="channel" value="ntfy" checked`) {
		t.Error("the page has no box for a channel that is in use and granted")
	}
}

func TestATestSendBeforeTheSaveIsLoadedSaysSo(t *testing.T) {
	const wait = "is still being loaded"
	s, keysPath, chansPath := unwatchedServer(t)
	test := func(id string) (int, string) {
		rec := adminPost(t, s, "/admin/channels/"+id+"/test", adminEmail, url.Values{})
		return rec.Code, banner(rec)
	}
	if code, msg := test("spare"); code != http.StatusBadRequest || !strings.Contains(msg, "is disabled") {
		t.Errorf("disabled: %d %s", code, msg)
	}
	_, c := etags(t, s)
	if rec := adminPost(t, s, "/admin/channels/spare/toggle", adminEmail, url.Values{"etag": {c}, "enable": {"1"}}); rec.Code != http.StatusOK {
		t.Fatalf("enable: %d %s", rec.Code, banner(rec))
	}
	if code, msg := test("spare"); code != http.StatusBadRequest || !strings.Contains(msg, wait) {
		t.Errorf("just enabled: %d %s", code, msg)
	}
	writeFile(t, chansPath, read(t, chansPath)+"\n[new]\ntype = \"ntfy\"\ntopic = \"n\"\n")
	if code, msg := test("new"); code != http.StatusBadRequest || !strings.Contains(msg, wait) {
		t.Errorf("just added by hand: %d %s", code, msg)
	}
	if code, msg := test("nowhere"); code != http.StatusBadRequest || !strings.Contains(msg, "unknown channel") {
		t.Errorf("in neither: %d %s", code, msg)
	}
	for _, l := range readLog(t, keysPath) {
		if l["kind"] != "admin" {
			t.Errorf("something was sent: %v", l)
		}
	}
}
