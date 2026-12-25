package tomledit

import (
	"strings"
	"testing"
)

// The value is all that changes: what an operator wrote around it stays, and an
// element that goes takes only the comment on its own line.
func TestSettingAValueKeepsTheRestOfItsLines(t *testing.T) {
	const several = "k = [\n  \"a\", # laptop\n  # \"old\", # until May\n\n  \"b\", # nas\n]  # all\n"
	for _, tc := range []struct{ name, before, value, after string }{
		{"scalar", "k = false  # parked\n", "true", "k = true  # parked\n"},
		{"spacing", "  k=false# parked\n", "true", "  k=true# parked\n"},
		{"hash in a string", "k = \"a#b\" # c\n", `"d"`, "k = \"d\" # c\n"},
		{"scalar to list", "k = \"a\" # c\n", `["a", "b"]`, "k = [\"a\", \"b\"] # c\n"},
		{"multi-line string", "k = '''\na''' # c\n", `["b"]`, "k = [\"b\"] # c\n"},
		{"CRLF", "k = 1 # c\r\nz = 2\r\n", "3", "k = 3 # c\r\nz = 2\r\n"},
		{"no newline at the end", "k = 1 # c", "3", "k = 3 # c"},

		{"add to one line", `k = ["a"] # c`, `["a", "b", "c"]`, `k = ["a", "b", "c"] # c`},
		{"add after a trailing comma", `k = ["a",] # c`, `["a", "b"]`, `k = ["a", "b",] # c`},
		{"add to an empty list", `k = [ ] # c`, `["a", "b"]`, `k = ["a", "b"] # c`},
		{"remove first", `k = [ "a", "b", "c" ] # c`, `["b", "c"]`, `k = [ "b", "c" ] # c`},
		{"remove middle", `k = ["a", "b", "c"]`, `["a", "c"]`, `k = ["a", "c"]`},
		{"remove last", `k = [ "a", "b" ]`, `["a"]`, `k = [ "a" ]`},
		{"remove all", `k = [ "a", "b" ] # c`, `[]`, `k = [] # c`},
		{"swap one", `k = ["a", 'b'] # c`, `["b", "d"]`, `k = ['b', "d"] # c`},
		{"hash and bracket in an element", `k = ["a]#", "b"] # c`, `["a]#"]`, `k = ["a]#"] # c`},

		{"add to several lines", several, `["a", "b", "c"]`, strings.Replace(several, "# nas\n", "# nas\n  \"c\",\n", 1)},
		{"remove a line", several, `["b"]`, strings.Replace(several, "  \"a\", # laptop\n", "", 1)},
		{"remove every line", several, `[]`, "k = [\n  # \"old\", # until May\n\n]  # all\n"},
		{"add where only comments are", "k = [\n    # none\n]\n", `["a"]`, "k = [\n    # none\n    \"a\",\n]\n"},
		{"comma goes before the comment", "k = [\n\t\"a\" # last\n]\n", `["a", "b"]`, "k = [\n\t\"a\", # last\n\t\"b\"\n]\n"},
		{"last without a comma", "k = [\n  \"a\", # one\n  \"b\" # two\n]\n", `["a"]`, "k = [\n  \"a\", # one\n]\n"},
		{"CRLF lines", "k = [\r\n  \"a\", # one\r\n]\r\n", `["a", "b"]`, "k = [\r\n  \"a\", # one\r\n  \"b\",\r\n]\r\n"},
		{"two on a line, one goes", "k = [\n  \"a\", \"b\", # both\n]\n", `["b"]`, "k = [\n  \"b\", # both\n]\n"},
		{"two on a line, both go", "k = [\n  \"a\", \"b\", # both\n  \"c\",\n]\n", `["c"]`, "k = [\n  \"c\",\n]\n"},
		{"first on the bracket's line", "k = [ \"a\", # one\n  \"b\" ] # c\n", `["b"]`, "k = [\n  \"b\" ] # c\n"},
		{"last on the bracket's line", "k = [ # keys\n  \"a\",\n  \"b\" ] # c\n", `["a", "b", "c"]`, "k = [ # keys\n  \"a\",\n  \"b\", \"c\" ] # c\n"},
		{"commas first", "k = [\n    \"a\" # one\n  , \"b\" # two\n  , \"c\" # three\n]\n", `["a", "c"]`, "k = [\n    \"a\" # one\n  , \"c\" # three\n]\n"},
		{"commas first, first goes", "k = [\n    \"a\" # one\n  , \"b\" # two\n]\n", `["b"]`, "k = [\n  \"b\" # two\n]\n"},
		{"comma on a line of its own", "k = [\n  \"a\" # one\n  , # why\n]\n", `["a", "b"]`, "k = [\n  \"a\" # one\n  , # why\n  \"b\",\n]\n"},
		{"multi-line element beside another", "k = [\n  \"a\", '''\nb''', # two\n]\n", `["a"]`, "k = [\n  \"a\",\n]\n"},
		{"two gone that share a line with an end", "k = [\n  \"a\", '''\nb''', \"c\", # two\n]\n", `["a"]`, "k = [\n  \"a\",\n]\n"},
		{"multi-line element", "k = [\n  '''\na''', # one\n  \"b\",\n]\n", `["b"]`, "k = [\n  \"b\",\n]\n"},
	} {
		before, after := "[x]\n"+tc.before, "[x]\n"+tc.after
		out, err := SetKeyInBlock([]byte(before), "x", "k", tc.value)
		if err != nil || string(out) != after {
			t.Errorf("%s: %v\ngot  %q\nwant %q", tc.name, err, out, after)
		}
		if err := VerifySetting([]byte(before), out, "x", "k", tc.value); err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestSettingAKeyInATableWithNoNewline(t *testing.T) {
	for before, want := range map[string]string{
		"[x]":                   "[x]\nk = 1\n",
		"[x] # note":            "[x] # note\nk = 1\n",
		"[w]\r\na = 1\r\n[x]":   "[w]\r\na = 1\r\n[x]\r\nk = 1\r\n",
		"[x]\n":                 "[x]\nk = 1\n",
		"[x]\n\n[y]\na = 1\n":   "[x]\nk = 1\n\n[y]\na = 1\n",
		"[x]\na = 1 # no break": "[x]\nk = 1\na = 1 # no break",
	} {
		if out, err := SetKeyInBlock([]byte(before), "x", "k", "1"); err != nil || string(out) != want {
			t.Errorf("%q: %v, got %q, want %q", before, err, out, want)
		}
	}
}

// Comments that touch a header are about the table under it.
func TestCommentsOnAHeaderStayWithIt(t *testing.T) {
	const note = "# goes to the on-call phone\n# password = \"parked\"\n"
	for _, tc := range []struct{ name, src, without string }{
		{"packed", "[a]\nk = 1\n" + note + "[b]\nk = 2\n", note + "[b]\nk = 2\n"},
		{"no body", "[a]\n" + note + "[b]\nk = 2\n", note + "[b]\nk = 2\n"},
		{"its own note first", "[a]\nk = 1\n# about k\n\n" + note + "[b]\n", note + "[b]\n"},
		{"at the end of the file", "[a]\nk = 1\n" + note, "\n"},
	} {
		out, err := RemoveBlock([]byte(tc.src), "a")
		if err != nil || string(out) != tc.without {
			t.Errorf("%s: %v, got %q, want %q", tc.name, err, out, tc.without)
		}
	}
}

// A comment typed at the end of a table's settings stays part of them, however
// close the next table is.
func TestACommentAtTheEndOfNewSettingsStaysTheirs(t *testing.T) {
	for _, next := range []string{"[b]\nk = 2\n", "# about b\n[b]\nk = 2\n", "\n[b]\nk = 2\n", ""} {
		const body = "k = 3\n  # typed last\n\t# and indented\n"
		out, err := ReplaceBody([]byte("[a]\nk = 1\n"+next), "a", []byte(body))
		if err != nil {
			t.Errorf("%q: %v", next, err)
			continue
		}
		if got, err := Body(out, "a"); err != nil || string(got) != body {
			t.Errorf("%q: %v, reads back as %q", next, err, got)
		}
		if !strings.HasSuffix(string(out), next) {
			t.Errorf("%q: what follows changed:\n%s", next, out)
		}
		// The blank line above it would cut it off, and is all that goes.
		if again, err := ReplaceBody([]byte("[a]\nk = 1\n"+next), "a", []byte("k = 3\n \n\n  # typed last\n\t# and indented\n")); err != nil || string(again) != string(out) {
			t.Errorf("%q: with a blank line above: %v\n%s", next, err, again)
		}
	}
}

func TestTrailingIsWhatIsLeftBeforeTheNextHeader(t *testing.T) {
	for src, want := range map[string]string{
		"[a]\nk = 1\n# b's\n[b]\n":               "# b's\n",
		"[a]\nk = 1\n# a's\n\n# x\n\n# y\n[b]\n": "\n# x\n\n# y\n",
		"[a]\nk = 1\n\n# to the end":             "\n# to the end",
		"[a]\n[b]\n# not a's\n":                  "",
		"[a]\n# b's\n[[b]]\n":                    "# b's\n",
	} {
		if got, err := Trailing([]byte(src), "a"); err != nil || string(got) != want {
			t.Errorf("%q: %v, got %q, want %q", src, err, got, want)
		}
	}
	if _, err := Trailing([]byte("[a]\n"), "b"); err == nil {
		t.Error("found what follows a table that is not there")
	}
}
