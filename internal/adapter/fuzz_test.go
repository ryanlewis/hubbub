package adapter

import (
	"encoding/json"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ryanlewis/hubbub/internal/notify"
)

// splitTags makes tags of one fuzzed string, as many and as long as ingest lets through.
func splitTags(s string) (tags []string) {
	for tag := range strings.SplitSeq(s, "|") {
		if tag = notify.TruncateBytes(tag, notify.MaxTagLen, ""); tag != "" && len(tags) < notify.MaxTags {
			tags = append(tags, tag)
		}
	}
	return tags
}

var fuzzPriorities = []notify.Priority{notify.PriorityDefault, notify.PriorityLow, notify.PriorityHigh, notify.PriorityUrgent}

// A mail server and a mail reader have to understand what is composed, and no text in a
// notification may add a header to it. The texts are not cleaned first: the adapter
// holds that line on its own.
func FuzzCompose(f *testing.F) {
	f.Add("Backup failed", "exit 1\nrepo: /srv", "borg|cron", "", byte(2))
	f.Add("a\r\nBcc: x@evil.test", "m\r\n.\r\nQUIT", "a\r\n\r\nb|=?utf-8?q?hi?=", "<p>x</p>", byte(3))
	f.Add("=?utf-8?q?hi?=", "m", "=?utf-8?q?hi?=", "", byte(1))
	f.Add("  é 漢字  ", "\n\n", "a, b| c |⚠", "<!doctype html><p>\n.\n", byte(1))
	f.Add(strings.Repeat("x", 256), strings.Repeat("y", 4096), strings.Repeat("z", 64)+"|"+strings.Repeat(" ", 64), strings.Repeat("<b>", 500), byte(0))
	a := &smtpAdapter{fromHeader: "hub@example.test", toHeader: "ops@example.test", fromAddr: "hub@example.test"}
	f.Fuzz(func(t *testing.T, title, message, tags, html string, prio byte) {
		n := mailNote()
		n.Title, n.Message, n.HTML, n.Tags = strings.ToValidUTF8(title, "\ufffd"), strings.ToValidUTF8(message, "\ufffd"), strings.ToValidUTF8(html, "\ufffd"), splitTags(strings.ToValidUTF8(tags, "\ufffd"))
		n.Priority = fuzzPriorities[int(prio)%len(fuzzPriorities)]
		if len(n.Title) > notify.MaxTitleLen {
			t.Skip() // the length of a line depends on this limit
		}
		checkHeaders(t, a, n)

		raw, err := a.compose(n)
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.SplitSeq(string(raw), "\r\n") {
			if len(line) > 998 || strings.ContainsAny(line, "\r\n") {
				t.Fatalf("a line of %d bytes: %q", len(line), line)
			}
		}
		_, plain, page := parseMail(t, string(raw))
		if n.Message = notify.SanitizeMessage(n.Message); n.Message != message {
			return // what ingest does not let through may arrive changed
		}
		if !strings.HasPrefix(crlf(plain), n.Message) {
			t.Errorf("the text starts with %q, want %q", crlf(plain), n.Message)
		}
		if body := strings.TrimSpace(n.HTML); notify.SanitizeHTMLBody(body) == body && !strings.Contains(crlf(page), body) {
			t.Errorf("the page is %q, without %q", crlf(page), body)
		}
	})
}

// ntfy refuses for good what is too long, so whatever ingest accepts has to fit, and as
// much of it as possible.
func FuzzNtfyEncode(f *testing.F) {
	f.Add("hi", "body", "a|b", byte(0))
	f.Add("é", strings.Repeat("漢", 1365), "", byte(1))
	f.Add(`"\`, strings.Repeat(`"`, 4096), strings.Repeat(`\`, 64), byte(2))
	f.Add(strings.Repeat("\u2028", 85), strings.Repeat("\u2028<&>\n\t", 400), strings.Repeat("🚨|", 16), byte(3))
	f.Add("t", strings.Repeat("x", 4095), "", byte(0))
	f.Add("t", strings.Repeat("x", 4096), "", byte(0))
	a := &ntfyAdapter{topic: "tst"}
	f.Fuzz(func(t *testing.T, title, message, tags string, prio byte) {
		n := notify.Notification{
			Title: notify.SanitizeTitle(title), Message: notify.SanitizeMessage(message),
			Tags: notify.SanitizeTags(splitTags(notify.SanitizeTitle(tags))), Priority: fuzzPriorities[int(prio)%len(fuzzPriorities)],
		}
		if n.Validate() != nil {
			return
		}
		raw, err := a.encode(n)
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			Topic, Title, Message string
			Priority              int
			Tags                  []string
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if len(raw) >= 8192 || len(got.Message) >= 4096 {
			t.Errorf("%d bytes with a message of %d, which ntfy refuses", len(raw), len(got.Message))
		}
		if want := map[notify.Priority]int{"low": 2, "default": 3, "high": 4, "urgent": 5}[n.Priority]; got.Topic != "tst" || got.Title != n.Title || got.Priority != want || !slices.Equal(got.Tags, n.Tags) {
			t.Errorf("sent %+v for %+v", got, n)
		}
		if got.Message == n.Message {
			return
		}
		kept, cut := strings.CutSuffix(got.Message, "…[truncated]")
		if !cut || !strings.HasPrefix(n.Message, kept) || !utf8.ValidString(kept) {
			t.Errorf("%q became %q", n.Message, got.Message)
		}
		// The marker takes the place of text that had to go, two bytes of the body for
		// each of its own if that was all escapes. The rest is a character cut in half.
		if len(raw) < 8191-len("…[truncated]")-8 && len(got.Message) < 4095-3 {
			t.Errorf("cut to %d bytes, %d in all, though more would fit", len(got.Message), len(raw))
		}
	})
}

// A server that says when to come back is not asked before that, and one that says
// nothing of use is given the fallback.
func FuzzParseRetryAfter(f *testing.F) {
	for _, v := range []string{"", " 120 ", "0", "-5", "+5", "1.5", "86400", "Wed, 21 Oct 2015 07:28:00 GMT", "Fri, 31 Dec 9999 23:59:59 GMT", "soon", "9223372036", "18446744074", "20000000000000000000A", "20000000000000000000+"} {
		f.Add(v)
	}
	f.Fuzz(func(t *testing.T, v string) {
		const fallback = 30 * time.Second
		got := ParseRetryAfter(v, fallback)
		if got <= 0 {
			t.Fatalf("%q gives %v", v, got)
		}
		v = strings.TrimSpace(v)
		if at, err := http.ParseTime(v); err == nil {
			if left := time.Until(at); left > 0 && got < left {
				t.Errorf("%q gives %v, want %v", v, got, left)
			}
			return
		}
		digits := strings.TrimPrefix(v, "+")
		if digits == "" || strings.Trim(digits, "0123456789") != "" || strings.Trim(digits, "0") == "" {
			if got != fallback {
				t.Errorf("%q gives %v, want the fallback", v, got)
			}
			return
		}
		// More than a Duration can hold is as long as one can be.
		want := time.Duration(math.MaxInt64)
		if secs, err := strconv.ParseInt(digits, 10, 64); err == nil && secs <= int64(want/time.Second) {
			want = time.Duration(secs) * time.Second
		}
		if got < want.Truncate(time.Second) {
			t.Errorf("%q gives %v, want %v", v, got, want)
		}
	})
}
