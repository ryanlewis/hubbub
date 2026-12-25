package adapter

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/mail"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ryanlewis/hubbub/internal/notify"
)

// headerParts are what titles and tags are put together from: what has to be
// encoded, what already looks encoded, what ends a line or a list, and runs too
// long for one line.
var headerParts = []string{
	" ", " ", " ", "  ", "disk", "full", "a", ",", ", ", ":", ";", `"`, `\`, "<x@y>", "(c)", "\t",
	"=", "?", "_", "=?", "?=", "=?utf-8?q?hi?=", "=?utf-8?q?=0D=0ABcc:_a@b?=", "=20",
	"é", "ß", "漢字", "⚠", "👩‍👩‍👧", "\u00a0", "\u2028", "\ufffd",
	"\r\nBcc: a@evil.test", "\r\n\r\nbody", "\n", "\r", "\x00", "\x7f", "\u0085",
	strings.Repeat("x", 40), strings.Repeat("é", 20), strings.Repeat(" ", 30),
}

func randomText(rnd *rand.Rand, size int) string {
	var b strings.Builder
	for range 1 + rnd.IntN(40) {
		b.WriteString(headerParts[rnd.IntN(len(headerParts))])
	}
	return notify.TruncateBytes(b.String(), size, "")
}

// singleSpace is where a line can be folded: next to another space, a mail reader
// would lose one of them.
var singleSpace = regexp.MustCompile(`[^ ] [^ ]`)

// checkHeaders checks the top of a composed mail as it goes on the wire, and that
// a mail reader gets back what was sent.
func checkHeaders(t *testing.T, a *smtpAdapter, n notify.Notification) {
	t.Helper()
	raw, err := a.compose(n)
	if err != nil {
		t.Fatal(err)
	}
	head, _, _ := strings.Cut(string(raw), "\r\n\r\n")
	field := ""
	for line := range strings.SplitSeq(head, "\r\n") {
		if name, _, ok := strings.Cut(line, ":"); ok && line[0] != ' ' {
			field = name
		}
		if strings.ContainsAny(line, "\r\n") || strings.TrimSpace(line) == "" {
			t.Errorf("not a header line: %q", line)
		}
		if strings.ContainsFunc(line, func(r rune) bool { return r < ' ' || r > '~' }) {
			t.Errorf("not printable ASCII: %q", line)
		}
		if !strings.Contains(line, " ") {
			t.Errorf("nothing after the name: %q", line)
		}
		if len(line) > 998 {
			t.Errorf("%d octets, over the limit: %q", len(line), line)
		}
		text := strings.TrimSpace(strings.TrimPrefix(line, field+":"))
		if len(line) > 78 && singleSpace.MatchString(text) {
			t.Errorf("%d octets and not folded: %q", len(line), line)
		}
		if len(line) > 76 && strings.Contains(line, "=?") && (field == "Subject" || field == "Keywords") {
			t.Errorf("%d octets, over the limit with an encoded word: %q", len(line), line)
		}
		for word := range strings.FieldsSeq(line) {
			if strings.HasPrefix(word, "=?") && (!strings.HasSuffix(word, "?=") || len(word) > 75) {
				t.Errorf("a broken encoded word: %q", line)
			}
			if field == "Keywords" && strings.HasPrefix(word, "=?") && strings.ContainsAny(word, `,;:"\\()<>[]@.`) {
				t.Errorf("an encoded word with a character a list header has a use for: %q", line)
			}
		}
	}

	hdr, _, _ := parseMail(t, string(raw))
	want := []string{"Auto-Submitted", "Content-Type", "Date", "From", "Message-Id", "Mime-Version", "Subject", "To", "X-Hubbub-Request-Id"}
	if len(n.Tags) > 0 {
		want = append(want, "Keywords")
	}
	if n.Priority != notify.PriorityDefault {
		want = append(want, "Importance", "X-Priority")
	}
	slices.Sort(want)
	var got []string
	for name, values := range hdr {
		for range values {
			got = append(got, name)
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("headers = %q, want %q", got, want)
	}
	if got, want := decodeHeader(t, hdr.Get("Subject")), subjectFor(n); got != want {
		t.Errorf("Subject = %q, want %q", got, want)
	}
	if got, want := decodeHeader(t, hdr.Get("Keywords")), strings.Join(n.Tags, ", "); got != want {
		t.Errorf("Keywords = %q, want %q", got, want)
	}
}

// TestSMTPHeadersSurviveAnyTitleAndTags covers what the API lets through, and the
// same text before ingest has cleaned it: the adapter holds the line on its own.
func TestSMTPHeadersSurviveAnyTitleAndTags(t *testing.T) {
	a := smtpTo(t, newFakeSMTP(t, smtpScript{}, nil), "")
	rnd := rand.New(rand.NewPCG(1, 2))
	accepted := 0
	for i := range 4000 {
		n := mailNote()
		n.Priority = []notify.Priority{notify.PriorityDefault, notify.PriorityUrgent, notify.PriorityLow}[i%3]
		n.Title, n.Tags = randomText(rnd, notify.MaxTitleLen), nil
		for range rnd.IntN(notify.MaxTags + 1) {
			n.Tags = append(n.Tags, randomText(rnd, notify.MaxTagLen))
		}
		if i%2 == 0 {
			n.Title, n.Tags = notify.SanitizeTitle(n.Title), notify.SanitizeTags(n.Tags)
			if n.Validate() != nil {
				continue
			}
			accepted++
		}
		checkHeaders(t, a, n)
		if t.Failed() {
			t.Fatalf("title %q, tags %q", n.Title, n.Tags)
		}
	}
	if accepted < 1000 {
		t.Errorf("only %d of them were what the API accepts", accepted)
	}
}

func TestSMTPLongestHeaders(t *testing.T) {
	a := smtpTo(t, newFakeSMTP(t, smtpScript{}, nil), "")
	for name, char := range map[string]string{
		"ascii": "x", "accented": "é", "cjk": "漢", "emoji": "👩", "spaced": " x", "blank": "  x ", "double": "x  ",
	} {
		t.Run(name, func(t *testing.T) {
			n := mailNote()
			n.Title = notify.TruncateBytes(strings.Repeat(char, notify.MaxTitleLen), notify.MaxTitleLen, "")
			tag := notify.TruncateBytes(strings.Repeat(char, notify.MaxTagLen), notify.MaxTagLen, "")
			n.Tags = slices.Repeat([]string{tag}, notify.MaxTags)
			if err := n.Validate(); err != nil {
				t.Fatal(err)
			}
			for _, n.Priority = range []notify.Priority{notify.PriorityDefault, notify.PriorityUrgent} {
				checkHeaders(t, a, n)
			}
		})
	}
	t.Run("nowhere to fold", func(t *testing.T) {
		n := mailNote()
		n.Tags = append([]string{"x"}, slices.Repeat([]string{" " + strings.Repeat("x", notify.MaxTagLen-1)}, notify.MaxTags-1)...)
		checkHeaders(t, a, n)
	})
}

// TestSMTPPlainHeadersStayReadable: what needs no encoding gets none, since a mail
// rule on the server may look at the text as it was sent.
func TestSMTPPlainHeadersStayReadable(t *testing.T) {
	srv := newFakeSMTP(t, smtpScript{}, nil)
	n := mailNote()
	n.Title = "Backup of /srv/borg to the second disk failed: 14 files could not be read, exit 1"
	if err := smtpTo(t, srv, "").Send(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	const fold = "Subject: [HIGH] Backup of /srv/borg to the second disk failed: 14 files\r\n could not be read, exit 1\r\n"
	if raw := srv.body(t); !strings.Contains(raw, fold) || !strings.Contains(raw, "Keywords: borg, cron\r\n") {
		t.Errorf("got:\n%s", raw)
	}

	// As date prints it on the first nine days of a month.
	srv = newFakeSMTP(t, smtpScript{}, nil)
	n.Title, n.Tags = "Backup failed Fri Dec  5", []string{"disk  full", "cron"}
	if err := smtpTo(t, srv, "").Send(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	if raw := srv.body(t); !strings.Contains(raw, "Subject: [HIGH] Backup failed Fri Dec  5\r\n") || !strings.Contains(raw, "Keywords: disk  full, cron\r\n") {
		t.Errorf("got:\n%s", raw)
	}
}

// TestSMTPSpacesInTheSenderName: a line of white space alone would end the headers
// for some mail readers, and may not be sent.
func TestSMTPSpacesInTheSenderName(t *testing.T) {
	a := smtpTo(t, newFakeSMTP(t, smtpScript{}, nil), "")
	for _, name := range []string{
		"a" + strings.Repeat(" ", 200) + "b", strings.Repeat(" ", 200) + "b", "a" + strings.Repeat(" ", 200), strings.Repeat("a  b ", 60),
	} {
		a.fromHeader = (&mail.Address{Name: name, Address: a.fromAddr}).String()
		checkHeaders(t, a, mailNote())
	}
}

// TestSMTPPriorityIsReadableInTheRawSubject: a mail rule may look for the prefix
// without decoding the subject, so it stays as it is whatever the title needs.
func TestSMTPPriorityIsReadableInTheRawSubject(t *testing.T) {
	a := smtpTo(t, newFakeSMTP(t, smtpScript{}, nil), "")
	for prefix, priority := range map[string]notify.Priority{"[URGENT]": notify.PriorityUrgent, "[HIGH]": notify.PriorityHigh} {
		for _, title := range []string{
			"Café offline", " disk full", "disk  full", "=?utf-8?q?hi?=", strings.Repeat("x", 256), strings.Repeat("漢", 85),
		} {
			n := mailNote()
			n.Title, n.Priority = title, priority
			checkHeaders(t, a, n)
			raw, err := a.compose(n)
			if err != nil {
				t.Fatal(err)
			}
			_, rest, _ := strings.Cut(string(raw), "\r\nSubject: ")
			line, _, _ := strings.Cut(rest, "\r\n")
			if !strings.HasPrefix(strings.TrimPrefix(line, "=?utf-8?q?"), prefix) {
				t.Errorf("title %q: the first line of the subject is %q", title, line)
			}
		}
	}
}

func TestSMTPManyRecipientsAreFolded(t *testing.T) {
	names := []string{"Müller On Call", "On Call"}
	var to, want []string
	for i := range 60 {
		to = append(to, fmt.Sprintf(`"%s %d <person%d@example.test>"`, names[i%2], i, i))
		want = append(want, fmt.Sprintf("person%d@example.test", i))
	}
	a, err := newSMTP("email", cfgFrom("host = \"127.0.0.1\"\nfrom = \"hub@example.test\"\nto = ["+strings.Join(to, ", ")+"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	n := mailNote()
	checkHeaders(t, a, n)
	raw, err := a.compose(n)
	if err != nil {
		t.Fatal(err)
	}
	hdr, _, _ := parseMail(t, string(raw))
	list, err := mail.ParseAddressList(hdr.Get("To"))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for i, addr := range list {
		got = append(got, addr.Address)
		if name := fmt.Sprintf("%s %d", names[i%2], i); addr.Name != name {
			t.Errorf("name %d = %q, want %q", i, addr.Name, name)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("To = %q", got)
	}
}
