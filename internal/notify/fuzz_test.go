package notify

import (
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// What ingest accepts goes on to headers, a terminal and a script's stdin, and is not
// cleaned again on the way.
func FuzzSanitize(f *testing.F) {
	for _, s := range []string{
		"Backup failed", "a\x1b[31mb\x07\n\tc\r\n", "\u0085\u009b31m\x7f", "\xff\xfeé\x80", "🚨 漢字 \u2028\u200b", " \t\n", "\x00", "",
		strings.Repeat("é", MaxTitleLen/2), strings.Repeat("x", MaxTitleLen+1),
	} {
		f.Add(s, s, s)
	}
	f.Fuzz(func(t *testing.T, title, message, tag string) {
		n := Notification{
			Title: SanitizeTitle(title), Message: SanitizeMessage(message), HTML: SanitizeHTMLBody(message),
			Tags: SanitizeTags([]string{tag, title, message}),
		}
		clean := func(what, s, kept string) {
			if !utf8.ValidString(s) {
				t.Errorf("%s is not UTF-8: %q", what, s)
			}
			if strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) && !strings.ContainsRune(kept, r) }) {
				t.Errorf("%s has a control character: %q", what, s)
			}
		}
		clean("title", n.Title, "")
		clean("message", n.Message, "\n\t")
		clean("html", n.HTML, "\n\t")
		for _, tag := range n.Tags {
			if clean("tag", tag, ""); tag == "" {
				t.Error("an empty tag")
			}
		}
		if SanitizeTitle(n.Title) != n.Title || SanitizeMessage(n.Message) != n.Message || SanitizeHTMLBody(n.HTML) != n.HTML ||
			strings.Join(SanitizeTags(n.Tags), "\x00") != strings.Join(n.Tags, "\x00") {
			t.Errorf("cleaning it again changes %+v", n)
		}
		// Nothing but control characters may go. Bytes that are not UTF-8 become U+FFFD.
		drop := func(r rune) rune {
			if unicode.IsControl(r) {
				return -1
			}
			return r
		}
		if want := strings.Map(drop, title); n.Title != want {
			t.Errorf("title = %q, want %q", n.Title, want)
		}
		if want := strings.Map(drop, message); strings.Map(drop, n.Message) != want {
			t.Errorf("message = %q, want %q and its line breaks and tabs", n.Message, want)
		}
		if n.Validate() == nil && (strings.TrimSpace(n.Title) == "" || strings.TrimSpace(n.Message) == "" ||
			len(n.Title) > MaxTitleLen || len(n.Message) > MaxMessageLen) {
			t.Errorf("accepted %+v", n)
		}
	})
}
