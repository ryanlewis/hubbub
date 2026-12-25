package httpapi

import (
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"testing"

	"github.com/ryanlewis/hubbub/internal/config"
)

// The store loads a save a moment after the page that reports it is drawn. Nothing
// watches the files here, so that moment does not end.
func TestThePageAfterAChannelSaveShowsTheSave(t *testing.T) {
	const file = `# Channels.

[ntfy]
type = "ntfy"
topic = "tst"

[spare]
type = "ntfy"
topic = "x"
enabled = false
`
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
			s, keysPath, chansPath := adminServer(t)
			writeFile(t, chansPath, file)
			store, err := config.NewStore(&config.Config{KeysFile: keysPath, ChannelsFile: chansPath})
			if err != nil {
				t.Fatal(err)
			}
			s.Store = store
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
