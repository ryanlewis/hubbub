package tomledit

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

// exampleFiles are the shipped operational files. They are the reason this
// package exists and the reason its boundary rules look the way they do, so
// they are also the fixtures: a rule that survives here survives the files a
// user actually edits on day one.
func exampleFiles(t *testing.T) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	for _, name := range []string{"channels.toml", "keys.toml", "hubbub.toml"} {
		p := filepath.Join("..", "..", "example", name)
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		out[name] = b
	}
	return out
}

// TestRoundTripIsByteIdentical is the highest-value test in the package:
// replacing a block with itself must not move a single byte. It runs over
// every table in every shipped example file.
func TestRoundTripIsByteIdentical(t *testing.T) {
	for name, src := range exampleFiles(t) {
		ids := IDs(src)
		if len(ids) == 0 {
			t.Logf("%s: no top-level tables, skipping", name)
			continue
		}
		for _, id := range ids {
			block, err := Block(src, id)
			if err != nil {
				t.Fatalf("%s: Block(%q): %v", name, id, err)
			}
			got, err := ReplaceBlock(src, id, block)
			if err != nil {
				t.Fatalf("%s: ReplaceBlock(%q): %v", name, id, err)
			}
			if !bytes.Equal(got, src) {
				t.Errorf("%s: ReplaceBlock(%q, Block(...)) changed the file", name, id)
			}

			body, err := Body(src, id)
			if err != nil {
				t.Fatalf("%s: Body(%q): %v", name, id, err)
			}
			got, err = ReplaceBody(src, id, body)
			if err != nil {
				t.Fatalf("%s: ReplaceBody(%q): %v", name, id, err)
			}
			if !bytes.Equal(got, src) {
				t.Errorf("%s: ReplaceBody(%q, Body(...)) changed the file", name, id)
			}
		}
	}
}

// TestTrailingDocumentationSurvives is the regression test for the bug that
// reshaped this package. example/channels.toml is [ntfy] followed by forty
// lines of commented-out [email] and [standby] documentation running to EOF; a
// "block spans to the next table or EOF" rule deletes every one of them and
// still produces valid TOML.
func TestTrailingDocumentationSurvives(t *testing.T) {
	src := exampleFiles(t)["channels.toml"]

	block, err := Block(src, "ntfy")
	if err != nil {
		t.Fatalf("Block: %v", err)
	}
	if got := string(block); !strings.Contains(got, `token = ""`) {
		t.Errorf("ntfy block is missing its last value:\n%s", got)
	}
	for _, leaked := range []string{"[email]", "smtp.mail.me.com", "[standby]", "iCloud"} {
		if strings.Contains(string(block), leaked) {
			t.Errorf("ntfy block swallowed trailing documentation containing %q:\n%s", leaked, block)
		}
	}

	// The destructive operation, against the real file.
	out, err := RemoveBlock(src, "ntfy")
	if err != nil {
		t.Fatalf("RemoveBlock: %v", err)
	}
	for _, kept := range []string{
		"# [email]",
		"# password = \"abcd-efgh-ijkl-mnop\"",
		"debug this at 2am",
		"# [standby]",
		"# Channel instances.", // the file preamble
	} {
		if !strings.Contains(string(out), kept) {
			t.Errorf("RemoveBlock(ntfy) deleted %q from the file", kept)
		}
	}
	if strings.Contains(string(out), `topic = "CHANGE-ME-unguessable-topic"`) {
		t.Error("RemoveBlock(ntfy) left the ntfy body behind")
	}
}

func TestKeysFileRotationHowToSurvives(t *testing.T) {
	src := exampleFiles(t)["keys.toml"]
	out, err := RemoveBlock(src, "dev")
	if err != nil {
		t.Fatalf("RemoveBlock: %v", err)
	}
	for _, kept := range []string{
		"# One entry per caller.",
		"# key also accepts an array",
		"# [backup-host]",
	} {
		if !strings.Contains(string(out), kept) {
			t.Errorf("RemoveBlock(dev) deleted %q", kept)
		}
	}
	if strings.Contains(string(out), "nh_dev_key_change_me") {
		t.Error("RemoveBlock(dev) left the key behind")
	}
}

// TestFilePreambleIsNotBlockLeading covers the one-blank-line hazard: delete
// the blank between a file's preamble and its first table and a naive
// leading-comment-run rule hands the whole preamble to that table, where
// RemoveBlock then eats it.
func TestFilePreambleIsNotBlockLeading(t *testing.T) {
	src := []byte(`# File preamble that belongs to nobody.
# Second preamble line.
[dev]
key = "0123456789abcdef01"
channels = []
`)
	block, err := Block(src, "dev")
	if err != nil {
		t.Fatalf("Block: %v", err)
	}
	if strings.Contains(string(block), "preamble") {
		t.Errorf("block claimed the file preamble:\n%s", block)
	}
	out, err := RemoveBlock(src, "dev")
	if err != nil {
		t.Fatalf("RemoveBlock: %v", err)
	}
	if !strings.Contains(string(out), "File preamble") {
		t.Errorf("RemoveBlock deleted the file preamble:\n%s", out)
	}
}

func TestLeadingCommentRunBelongsToTheBlock(t *testing.T) {
	src := []byte(`[first]
a = 1

# This documents second.
# Still documenting second.
[second]
b = 2
`)
	block, err := Block(src, "second")
	if err != nil {
		t.Fatalf("Block: %v", err)
	}
	if !strings.Contains(string(block), "This documents second") {
		t.Errorf("block dropped its leading comment run:\n%s", block)
	}
	if strings.Contains(string(block), "a = 1") {
		t.Errorf("block reached into the previous table:\n%s", block)
	}
}

func TestCommentSeparatedByBlankLineIsNotBlockLeading(t *testing.T) {
	src := []byte(`[first]
a = 1

# Detached note.

[second]
b = 2
`)
	block, err := Block(src, "second")
	if err != nil {
		t.Fatalf("Block: %v", err)
	}
	if strings.Contains(string(block), "Detached note") {
		t.Errorf("a blank-separated comment was claimed as block-leading:\n%s", block)
	}
}

// TestMultilineStringsAreNotHeaders is the case a line scanner cannot handle:
// the planned exec adapter carries a shell script whose body contains lines
// starting with '[' and '#'.
func TestMultilineStringsAreNotHeaders(t *testing.T) {
	src := []byte(`[deploy]
type = "exec"
script = '''
#!/bin/sh
[ -z "$1" ] && exit 1
echo "[not a table]"
'''
after = true

[other]
x = 1
`)
	block, err := Block(src, "deploy")
	if err != nil {
		t.Fatalf("Block: %v", err)
	}
	for _, want := range []string{"#!/bin/sh", `[ -z "$1" ]`, "'''", "after = true"} {
		if !strings.Contains(string(block), want) {
			t.Errorf("block truncated inside the multi-line string; missing %q:\n%s", want, block)
		}
	}
	if strings.Contains(string(block), "x = 1") {
		t.Errorf("block ran past its own table:\n%s", block)
	}
	if ids := IDs(src); len(ids) != 2 || ids[0] != "deploy" || ids[1] != "other" {
		t.Errorf("IDs = %v, want [deploy other]", ids)
	}
}

func TestMultilineBasicStringWithEscapesAndContinuation(t *testing.T) {
	src := []byte(`[a]
s = """
line one \
continued
[still inside]
escaped \""" quotes
"""
k = 1

[b]
y = 2
`)
	if ids := IDs(src); len(ids) != 2 || ids[0] != "a" || ids[1] != "b" {
		t.Fatalf("IDs = %v, want [a b]", ids)
	}
	block, err := Block(src, "a")
	if err != nil {
		t.Fatalf("Block: %v", err)
	}
	if !strings.Contains(string(block), "k = 1") {
		t.Errorf("block ended early:\n%s", block)
	}
	if strings.Contains(string(block), "y = 2") {
		t.Errorf("block ran into [b]:\n%s", block)
	}
}

func TestMultilineAndNestedArrays(t *testing.T) {
	src := []byte(`[email]
to = [
  "a@example.com",
  "b@example.com",
]
matrix = [
  [1, 2],
  [3, 4],
]
tls = "starttls"

[next]
z = 0
`)
	block, err := Block(src, "email")
	if err != nil {
		t.Fatalf("Block: %v", err)
	}
	if !strings.Contains(string(block), `tls = "starttls"`) {
		t.Errorf("block ended inside an array:\n%s", block)
	}
	if strings.Contains(string(block), "z = 0") {
		t.Errorf("block ran into [next]:\n%s", block)
	}
	if ids := IDs(src); len(ids) != 2 {
		t.Errorf("IDs = %v, want 2 entries", ids)
	}
}

func TestStringsContainingHashAreNotComments(t *testing.T) {
	src := []byte(`[ntfy]
topic = "alerts # prod"
inline = { a = "#x", b = "[y]" }
token = "z"
`)
	block, err := Block(src, "ntfy")
	if err != nil {
		t.Fatalf("Block: %v", err)
	}
	if !strings.Contains(string(block), `token = "z"`) {
		t.Errorf("block ended early:\n%s", block)
	}
}

func TestHeaderVariants(t *testing.T) {
	tests := []struct {
		name   string
		src    string
		id     string
		wantOK bool
	}{
		{"trailing comment", "[ntfy]  # the phone\nx = 1\n", "ntfy", true},
		{"internal whitespace", "[ ntfy ]\nx = 1\n", "ntfy", true},
		{"tab indented", "\t[ntfy]\nx = 1\n", "ntfy", true},
		{"quoted dotted id", "[\"ops.team\"]\nx = 1\n", "ops.team", true},
		{"prefix collision", "[dev]\nx = 1\n\n[dev2]\ny = 2\n", "dev", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Block([]byte(tc.src), tc.id)
			if tc.wantOK && err != nil {
				t.Fatalf("Block(%q) = %v, want success", tc.id, err)
			}
			if !tc.wantOK && err == nil {
				t.Fatalf("Block(%q) succeeded, want failure", tc.id)
			}
		})
	}
}

// A quoted header ["ops.team"] and a sub-table header [ops.team] look alike
// once decoded but mean entirely different things. Confusing them would let an
// edit land on the wrong entity.
func TestQuotedIDIsNotASubTable(t *testing.T) {
	for _, sub := range []string{"[ops.team]", "[ops.\"team\"]", "[ \"ops\" . team ]", "['ops'.team]", "[[ops.team]]"} {
		src := []byte("[ops]\na = 1\n\n" + sub + "\nb = 2\n")
		if _, err := Block(src, "ops.team"); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: err = %v, want ErrNotFound", sub, err)
		}
		if _, err := Block(src, "ops"); !errors.Is(err, ErrUnsupported) {
			t.Errorf("parent of %s: err = %v, want ErrUnsupported", sub, err)
		}
		if ids := IDs(src); !slices.Equal(ids, []string{"ops"}) {
			t.Errorf("%s: IDs = %q", sub, ids)
		}
	}

	src := []byte("[ops]\na = 1\n\n[\"ops.team\"]\nb = 2\n\n[ops-team.x]\nc = 3\n")
	for id, want := range map[string]string{"ops": "[ops]\na = 1\n", "ops.team": "[\"ops.team\"]\nb = 2\n"} {
		if got, err := Block(src, id); err != nil || string(got) != want {
			t.Errorf("%s: %q, %v", id, got, err)
		}
	}
}

func TestATableDefinedTwiceIsRefused(t *testing.T) {
	src := []byte("[x]\na = 1\n\n[y]\nb = 2\n\n[\"x\"]\nc = 3\n")
	if got, err := Block(src, "x"); !errors.Is(err, ErrUnsupported) {
		t.Errorf("%q, %v", got, err)
	}
	if got, err := Block(src, "y"); err != nil || string(got) != "[y]\nb = 2\n" {
		t.Errorf("the table between: %q, %v", got, err)
	}
}

// Every header the parser reads has to end the block above it, or an edit there
// takes in the next table's settings.
func TestEveryHeaderEndsTheBlockAbove(t *testing.T) {
	for _, header := range []string{
		"[y]", "[\"y\"]", "['y']", "[ y ]", "[\"y\".z]", "['y'.z]", "[y.\"z\"]", "[\"\"]", "['']", "[['']]", "[[\"\"]]",
		"[[ y ]]", "[[\"y\".z]] # note", "[\"a]b\"]", "['a\"b']", "[\"a#b\"]", "[\"y\\u002ez\"]",
	} {
		src := []byte("[x]\na = 1\n" + header + "\nb = 2\n")
		var discard map[string]any
		if _, err := toml.Decode(string(src), &discard); err != nil {
			t.Fatalf("%s: %v", header, err)
		}
		if got, err := Block(src, "x"); err != nil || string(got) != "[x]\na = 1\n" {
			t.Errorf("%s: %q, %v", header, got, err)
		}
	}
}

func TestPrefixCollisionDoesNotFalseMatch(t *testing.T) {
	src := []byte("[dev]\nx = 1\n\n[dev2]\ny = 2\n")
	block, err := Block(src, "dev")
	if err != nil {
		t.Fatalf("Block: %v", err)
	}
	if strings.Contains(string(block), "y = 2") {
		t.Errorf("[dev] matched [dev2]:\n%s", block)
	}
}

func TestArrayOfTablesIsRefused(t *testing.T) {
	src := []byte("[[product]]\nname = \"a\"\n\n[[product]]\nname = \"b\"\n")
	if _, err := Block(src, "product"); !errors.Is(err, ErrUnsupported) {
		t.Errorf("err = %v, want ErrUnsupported", err)
	}
	if ids := IDs(src); len(ids) != 0 {
		t.Errorf("IDs = %v, want none (array tables are not simple)", ids)
	}
}

// A caller defined entirely with dotted keys has no header to locate. The
// error has to say so: silently returning not-found would make the dashboard
// offer to create a duplicate.
func TestDottedKeyEntryHasNoHeader(t *testing.T) {
	src := []byte("dev.key = \"0123456789abcdef01\"\ndev.channels = []\n")
	_, err := Block(src, "dev")
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestCRLFFiles(t *testing.T) {
	src := []byte("# preamble\r\n\r\n[ntfy]\r\ntype = \"ntfy\"\r\ntopic = \"t\"\r\n\r\n# trailing note\r\n")
	block, err := Block(src, "ntfy")
	if err != nil {
		t.Fatalf("Block: %v", err)
	}
	if !strings.Contains(string(block), "topic") {
		t.Errorf("CRLF block not located:\n%q", block)
	}
	if strings.Contains(string(block), "trailing note") {
		t.Errorf("CRLF block swallowed the trailing comment:\n%q", block)
	}

	// A textarea always submits CRLF; the file here is CRLF too, so the
	// result must stay consistently CRLF rather than going mixed.
	out, err := ReplaceBody(src, "ntfy", []byte("type = \"ntfy\"\r\ntopic = \"new\"\r\n"))
	if err != nil {
		t.Fatalf("ReplaceBody: %v", err)
	}
	if bytes.Contains(bytes.ReplaceAll(out, []byte("\r\n"), nil), []byte("\n")) {
		t.Errorf("result has bare LF among CRLF:\n%q", out)
	}
	if !strings.Contains(string(out), "new") {
		t.Errorf("replacement did not land:\n%q", out)
	}
}

// The guaranteed case: an LF file edited through a browser form, which the
// HTML spec requires to submit CRLF.
func TestTextareaCRLFIsNormalisedIntoAnLFFile(t *testing.T) {
	src := []byte("[ntfy]\ntype = \"ntfy\"\ntopic = \"old\"\n")
	out, err := ReplaceBody(src, "ntfy", []byte("type = \"ntfy\"\r\ntopic = \"new\"\r\n"))
	if err != nil {
		t.Fatalf("ReplaceBody: %v", err)
	}
	if bytes.Contains(out, []byte("\r")) {
		t.Errorf("CR survived into an LF file:\n%q", out)
	}
	if !strings.Contains(string(out), `topic = "new"`) {
		t.Errorf("replacement did not land:\n%q", out)
	}
}

func TestNoTrailingNewline(t *testing.T) {
	src := []byte("[a]\nx = 1")
	out := AppendBlock(src, []byte("[b]\ny = 2\n"))
	if strings.Contains(string(out), "x = 1[b]") {
		t.Errorf("appended block was glued onto the last value:\n%q", out)
	}
	if ids := IDs(out); len(ids) != 2 {
		t.Errorf("IDs = %v, want 2", ids)
	}
	var v map[string]any
	if _, err := toml.Decode(string(out), &v); err != nil {
		t.Errorf("result does not parse: %v\n%q", err, out)
	}
}

func TestBOMSurvives(t *testing.T) {
	src := []byte("\ufeff[a]\nx = 1\n")
	out, err := ReplaceBody(src, "a", []byte("x = 2\n"))
	if err != nil {
		t.Fatalf("ReplaceBody: %v", err)
	}
	if !bytes.HasPrefix(out, []byte("\ufeff")) {
		t.Errorf("BOM lost:\n%q", out)
	}
	if bytes.Count(out, []byte("\ufeff")) != 1 {
		t.Errorf("BOM duplicated:\n%q", out)
	}
}

func TestDegenerateFiles(t *testing.T) {
	for _, src := range [][]byte{nil, []byte(""), []byte("\n\n"), []byte("# only comments\n")} {
		if ids := IDs(src); len(ids) != 0 {
			t.Errorf("IDs(%q) = %v, want none", src, ids)
		}
		if _, err := Block(src, "x"); !errors.Is(err, ErrNotFound) {
			t.Errorf("Block(%q) err = %v, want ErrNotFound", src, err)
		}
		out := AppendBlock(src, []byte("[x]\na = 1\n"))
		if ids := IDs(out); len(ids) != 1 {
			t.Errorf("AppendBlock onto %q gave IDs %v, want [x]", src, ids)
		}
	}
}

func TestAppendBlockDoesNotAdoptTrailingComments(t *testing.T) {
	src := exampleFiles(t)["channels.toml"]
	out := AppendBlock(src, []byte("[slack]\ntype = \"ntfy\"\ntopic = \"s\"\n"))
	block, err := Block(out, "slack")
	if err != nil {
		t.Fatalf("Block: %v", err)
	}
	if strings.Contains(string(block), "[standby]") || strings.Contains(string(block), "iCloud") {
		t.Errorf("appended block adopted the file's trailing documentation:\n%s", block)
	}
	if !strings.Contains(string(out), "# [standby]") {
		t.Error("append lost the trailing documentation")
	}
}

func TestSetKeyInBlock(t *testing.T) {
	src := []byte(`# preamble

# documents ntfy
[ntfy]
type = "ntfy"
# port is commented out on purpose
# enabled = false
topic = "t"

# trailing
`)
	t.Run("existing key keeps its position", func(t *testing.T) {
		out, err := SetKeyInBlock(src, "ntfy", "topic", `"new"`)
		if err != nil {
			t.Fatalf("SetKeyInBlock: %v", err)
		}
		if !strings.Contains(string(out), `topic = "new"`) {
			t.Errorf("not set:\n%s", out)
		}
		if !strings.Contains(string(out), "# port is commented out on purpose") {
			t.Error("in-block comment lost")
		}
		if !strings.Contains(string(out), "# documents ntfy") {
			t.Error("leading comment lost")
		}
		if !strings.Contains(string(out), "# trailing") {
			t.Error("trailing comment lost")
		}
	})

	t.Run("commented-out key is not the key", func(t *testing.T) {
		out, err := SetKeyInBlock(src, "ntfy", "enabled", "false")
		if err != nil {
			t.Fatalf("SetKeyInBlock: %v", err)
		}
		if !strings.Contains(string(out), "# enabled = false") {
			t.Error("the commented-out line was overwritten")
		}
		var v struct {
			Ntfy struct {
				Enabled *bool `toml:"enabled"`
			} `toml:"ntfy"`
		}
		if _, err := toml.Decode(string(out), &v); err != nil {
			t.Fatalf("result does not parse: %v\n%s", err, out)
		}
		if v.Ntfy.Enabled == nil || *v.Ntfy.Enabled {
			t.Errorf("enabled did not take effect: %v\n%s", v.Ntfy.Enabled, out)
		}
	})

	t.Run("absent key is inserted", func(t *testing.T) {
		out, err := SetKeyInBlock(src, "ntfy", "server", `"https://example.com"`)
		if err != nil {
			t.Fatalf("SetKeyInBlock: %v", err)
		}
		var v struct {
			Ntfy struct {
				Server string `toml:"server"`
				Topic  string `toml:"topic"`
			} `toml:"ntfy"`
		}
		if _, err := toml.Decode(string(out), &v); err != nil {
			t.Fatalf("result does not parse: %v\n%s", err, out)
		}
		if v.Ntfy.Server != "https://example.com" || v.Ntfy.Topic != "t" {
			t.Errorf("got %+v", v.Ntfy)
		}
	})
}

// A missed line here is a leaked password; a false positive corrupts a script
// body. Both directions matter.
func TestKeyLines(t *testing.T) {
	body := []byte(`type = "smtp"
# password = "commented out, not an assignment"
password = "s3cret"
port = 587
script = '''
not = "an assignment"
'''
to = [
  "a@b.c",
]
tls = "starttls"  # trailing comment
`)
	got := KeyLines(body)
	var names []string
	for _, k := range got {
		names = append(names, k.Name)
	}
	want := []string{"type", "password", "port", "script", "to", "tls"}
	if len(names) != len(want) {
		t.Fatalf("names = %v, want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("names = %v, want %v", names, want)
		}
	}

	for _, k := range got {
		if k.Name == "password" {
			if k.Value != `"s3cret"` {
				t.Errorf("password value = %q", k.Value)
			}
			if string(body[k.Start:k.End]) != "password = \"s3cret\"\n" {
				t.Errorf("password span = %q", body[k.Start:k.End])
			}
		}
	}
}

// A span that stops at the first newline lets a caller rewrite half a value and
// leave the rest — for the dashboard's masking, the half left behind is the
// credential it just claimed to have hidden.
func TestKeyLinesSpanWholeValues(t *testing.T) {
	body := []byte(`token = """
multi-line-secret
"""
to = [
  "a@b.c",
]
after = "plain"
`)
	spans := map[string]string{}
	for _, k := range KeyLines(body) {
		spans[k.Name] = string(body[k.Start:k.End])
	}

	want := map[string]string{
		"token": "token = \"\"\"\nmulti-line-secret\n\"\"\"\n",
		"to":    "to = [\n  \"a@b.c\",\n]\n",
		"after": "after = \"plain\"\n",
	}
	for name, w := range want {
		if spans[name] != w {
			t.Errorf("span for %s = %q, want %q", name, spans[name], w)
		}
	}
}

func TestHasTableHeader(t *testing.T) {
	tests := []struct {
		body string
		want bool
	}{
		{"type = \"ntfy\"\ntopic = \"t\"\n", false},
		{"[ntfy2]\ntype = \"ntfy\"\n", true},
		{"type = \"ntfy\"\n[sub.table]\n", true},
		{"script = '''\n[ -z \"$1\" ]\n'''\n", false},
		{"to = [\n  \"a@b\",\n]\n", false},
		{"# [commented]\ntype = \"ntfy\"\n", false},
	}
	for _, tc := range tests {
		if got := HasTableHeader([]byte(tc.body)); got != tc.want {
			t.Errorf("HasTableHeader(%q) = %v, want %v", tc.body, got, tc.want)
		}
	}
}

func TestVerifyAcceptsRealSpans(t *testing.T) {
	for name, src := range exampleFiles(t) {
		for _, id := range IDs(src) {
			start, end, err := Span(src, id)
			if err != nil {
				t.Fatalf("%s: Span(%q): %v", name, id, err)
			}
			if err := Verify(src, start, end, id); err != nil {
				t.Errorf("%s: Verify(%q): %v", name, id, err)
			}
		}
	}
}

// Verify exists so the scanner may be pragmatic. These are the spans a wrong
// scanner would produce; each must be caught by the parser rather than
// written.
func TestVerifyRejectsBadSpans(t *testing.T) {
	src := []byte("[a]\ns = \"\"\"\ntext\n\"\"\"\nk = 1\n\n[b]\ny = 2\n")
	start, end, err := Span(src, "a")
	if err != nil {
		t.Fatalf("Span: %v", err)
	}
	if err := Verify(src, start, end, "a"); err != nil {
		t.Fatalf("the correct span was rejected: %v", err)
	}

	t.Run("span cuts inside a multi-line string", func(t *testing.T) {
		cut := bytes.Index(src, []byte("text"))
		if err := Verify(src, start, cut, "a"); err == nil {
			t.Error("a span ending inside a multi-line string was accepted")
		}
	})
	t.Run("span swallows the next table", func(t *testing.T) {
		if err := Verify(src, start, len(src), "a"); err == nil {
			t.Error("a span covering two tables was accepted")
		}
	})
	t.Run("span names the wrong table", func(t *testing.T) {
		bStart, bEnd, err := Span(src, "b")
		if err != nil {
			t.Fatalf("Span(b): %v", err)
		}
		if err := Verify(src, bStart, bEnd, "a"); err == nil {
			t.Error("a span defining [b] was accepted as [a]")
		}
	})
	t.Run("out of range", func(t *testing.T) {
		if err := Verify(src, 0, len(src)+1, "a"); err == nil {
			t.Error("an out-of-range span was accepted")
		}
	})
}

func TestVerifyNeighbours(t *testing.T) {
	src := []byte("[a]\nx = 1\n\n[b]\ny = 2\n")

	t.Run("editing only the target passes", func(t *testing.T) {
		out, err := ReplaceBody(src, "a", []byte("x = 99\n"))
		if err != nil {
			t.Fatalf("ReplaceBody: %v", err)
		}
		if err := VerifyNeighbours(src, out, "a"); err != nil {
			t.Errorf("legitimate edit rejected: %v", err)
		}
	})
	t.Run("eating the neighbour is caught", func(t *testing.T) {
		mangled := []byte("[a]\nx = 1\n")
		if err := VerifyNeighbours(src, mangled, "a"); err == nil {
			t.Error("deleting [b] while editing [a] was accepted")
		}
	})
	t.Run("changing the neighbour is caught", func(t *testing.T) {
		mangled := []byte("[a]\nx = 1\n\n[b]\ny = 3\n")
		if err := VerifyNeighbours(src, mangled, "a"); err == nil {
			t.Error("changing [b] while editing [a] was accepted")
		}
	})
	t.Run("adding a neighbour is caught", func(t *testing.T) {
		mangled := []byte("[a]\nx = 1\n\n[b]\ny = 2\n\n[c]\nz = 3\n")
		if err := VerifyNeighbours(src, mangled, "a"); err == nil {
			t.Error("adding [c] while editing [a] was accepted")
		}
	})
}

func TestRemoveBlockLeavesOneSeparator(t *testing.T) {
	src := []byte("[a]\nx = 1\n\n[b]\ny = 2\n\n[c]\nz = 3\n")
	out, err := RemoveBlock(src, "b")
	if err != nil {
		t.Fatalf("RemoveBlock: %v", err)
	}
	if strings.Contains(string(out), "\n\n\n") {
		t.Errorf("removal left a double gap:\n%q", out)
	}
	if ids := IDs(out); len(ids) != 2 || ids[0] != "a" || ids[1] != "c" {
		t.Errorf("IDs = %v, want [a c]", ids)
	}
	var v map[string]any
	if _, err := toml.Decode(string(out), &v); err != nil {
		t.Errorf("result does not parse: %v\n%q", err, out)
	}
}

func TestOperationsOnMissingTable(t *testing.T) {
	src := []byte("[a]\nx = 1\n")
	if _, err := Block(src, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Block: %v", err)
	}
	if _, err := Body(src, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Body: %v", err)
	}
	if _, err := ReplaceBody(src, "nope", []byte("y = 2\n")); !errors.Is(err, ErrNotFound) {
		t.Errorf("ReplaceBody: %v", err)
	}
	if _, err := RemoveBlock(src, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("RemoveBlock: %v", err)
	}
	if _, err := SetKeyInBlock(src, "nope", "k", "1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("SetKeyInBlock: %v", err)
	}
}

func TestHeaderOnlyTable(t *testing.T) {
	src := []byte("[a]\n\n[b]\ny = 2\n")
	block, err := Block(src, "a")
	if err != nil {
		t.Fatalf("Block: %v", err)
	}
	if strings.Contains(string(block), "y = 2") {
		t.Errorf("header-only block ran into [b]:\n%q", block)
	}
	body, err := Body(src, "a")
	if err != nil {
		t.Fatalf("Body: %v", err)
	}
	if strings.TrimSpace(string(body)) != "" {
		t.Errorf("body = %q, want empty", body)
	}
}

// TOML lets a multi-line string end in one or two quotes of its own before the
// closing three, and the scanner has to end the string where the parser does.
func TestMultilineStringsEndingInQuotes(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"basic, one extra", `["""say "hi"""", """` + "\n]\nenabled = maybe\n" + `"""]`},
		{"basic, two extra", `["""say ""hi""""", """` + "\n]\nenabled = maybe\n" + `"""]`},
		{"basic, nothing else in it", `["""""""", """` + "\n]\nenabled = maybe\n" + `"""]`},
		{"literal, one extra", `['''say 'hi'''', '''` + "\n]\nenabled = maybe\n" + `''']`},
		{"literal, two extra", `['''say ''hi''''', '''` + "\n]\nenabled = maybe\n" + `''']`},
		{"inline table", `[{ a = """hi"""", b = """` + "\n}]\nenabled = maybe\n" + `""" }]`},
		{"escaped quote before the end", `["""hi\"""", """` + "\n]\nenabled = maybe\n" + `"""]`},
		{"escaped backslash before the end", `["""hi\\"""", """` + "\n]\nenabled = maybe\n" + `"""]`},
		{"line-ending backslash", "[\"\"\"hi \\\n  there\"\"\"\", \"\"\"\n]\nenabled = maybe\n\"\"\"]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assign := "note = " + tc.value + "\n"
			src := []byte("[a]\n" + assign + "enabled = false\n\n[b]\ny = 2\n")
			want := "[a]\n" + assign + "enabled = true\n\n[b]\ny = 2\n"
			var v map[string]any
			if _, err := toml.Decode(string(src), &v); err != nil {
				t.Fatalf("the fixture is not legal TOML: %v", err)
			}

			body, err := Body(src, "a")
			if err != nil {
				t.Fatalf("Body: %v", err)
			}
			if ks := KeyLines(body); len(ks) != 2 || string(body[ks[0].Start:ks[0].End]) != assign {
				t.Errorf("KeyLines = %+v, want note and enabled", ks)
			}
			out, err := SetKeyInBlock(src, "a", "enabled", "true")
			if err != nil {
				t.Fatalf("SetKeyInBlock: %v", err)
			}
			if string(out) != want {
				t.Errorf("got:\n%s\nwant:\n%s", out, want)
			}
		})
	}
}

func TestVerifySetting(t *testing.T) {
	const src = "[a]\nx = 1\ns = \"t\"\n\n[a2]\ny = 2\n"
	for _, tc := range []struct {
		name, out string
		ok        bool
	}{
		{"the named setting changed", "[a]\nx = 9\ns = \"t\"\n\n[a2]\ny = 2\n", true},
		{"the named setting removed", "[a]\ns = \"t\"\n\n[a2]\ny = 2\n", false},
		{"the named setting changed to something else", "[a]\nx = 8\ns = \"t\"\n\n[a2]\ny = 2\n", false},
		{"nothing changed", src, false},
		{"another setting changed", "[a]\nx = 9\ns = \"u\"\n\n[a2]\ny = 2\n", false},
		{"another setting removed", "[a]\nx = 9\n\n[a2]\ny = 2\n", false},
		{"another setting added", "[a]\nx = 9\ns = \"t\"\nz = 1\n\n[a2]\ny = 2\n", false},
		{"a capitalised setting removed", "[a]\nx = 9\nS = \"t\"\n\n[a2]\ny = 2\n", false},
		{"another table changed", "[a]\nx = 9\ns = \"t\"\n\n[a2]\ny = 3\n", false},
		{"the table removed", "[a2]\ny = 2\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := VerifySetting([]byte(src), []byte(tc.out), "a", "x", "9")
			if tc.ok && err != nil {
				t.Errorf("a one-setting edit was refused: %v", err)
			}
			if !tc.ok && (err == nil || !strings.Contains(err.Error(), "by hand")) {
				t.Errorf("err = %v, want a refusal that says to edit by hand", err)
			}
		})
	}

	// An absent setting is inserted, which is the same promise.
	if err := VerifySetting([]byte("[a]\n"), []byte("[a]\nx = 1\n"), "a", "x", "1"); err != nil {
		t.Errorf("inserting the named setting was refused: %v", err)
	}
	// So is setting it to what it already holds.
	if err := VerifySetting([]byte(src), []byte(src), "a", "x", "1"); err != nil {
		t.Errorf("an edit with nothing to change was refused: %v", err)
	}
}

// Every value TOML can hold has to compare equal to itself: one that does not
// blocks every edit to the rest of the file, and one that panics takes the
// request down with it.
func TestUnchangedValuesCompareEqual(t *testing.T) {
	for _, value := range []string{
		"[{}]", "[{ n = nan }]", "[[1], [\"a\"]]", "{ a = { b = [1] } }",
		"nan", "-inf", "1.5", "true", "0x1f",
		"2026-12-01T00:00:00+01:00", "2026-12-01T00:00:00Z",
		"2026-12-01T00:00:00", "2026-12-01", "07:32:00",
	} {
		src := []byte("[a]\nx = " + value + "\ny = 1\n\n[b]\nz = 1\n")
		if err := VerifyNeighbours(src, src, "b"); err != nil {
			t.Errorf("x = %s in another table: %v", value, err)
		}
		if err := VerifySetting(src, src, "a", "y", "1"); err != nil {
			t.Errorf("x = %s in the same table: %v", value, err)
		}
	}
	tables := []byte("[a]\ny = 1\n[[a.x]]\nn = 1\n[[a.x]]\nn = 2\n\n[b]\nz = 1\n")
	if err := VerifyNeighbours(tables, tables, "b"); err != nil {
		t.Errorf("array of tables: %v", err)
	}

	for _, c := range [][2]string{
		{"nan", "1.0"}, {"1.0", "nan"}, {"1", "1.0"}, {"[{ n = 1 }]", "[{ n = 2 }]"}, {"[{}]", "[{}, {}]"},
		{"2026-12-01T00:00:00+01:00", "2026-11-30T23:00:00Z"}, {"2026-12-01", "2026-12-02"},
	} {
		before, after := []byte("[a]\nx = "+c[0]+"\n\n[b]\n"), []byte("[a]\nx = "+c[1]+"\n\n[b]\n")
		if err := VerifyNeighbours(before, after, "b"); err == nil {
			t.Errorf("x = %s became %s unnoticed", c[0], c[1])
		}
	}
}

// Text that is not legal gets an answer or an error, whichever, but has to get one.
func TestTokensOnACommentInsideAHeader(t *testing.T) {
	for _, src := range []string{"[a # foo\n", "# b\n[a # foo\n", "[ # foo\n", "[a. # foo\n", "[[a # foo\n]]\n", "[a] # foo"} {
		_, err := Tokens([]byte(src))
		t.Logf("%q: %v", src, err)
	}
}

// What a comment belongs to decides whether it can be a setting commented out:
// only one with a line of its own can.
func TestTokensPlaceComments(t *testing.T) {
	tokens, err := Tokens([]byte("[x] # header\n# own\na = 1 # beside\nb = [ # in\n  2, # in\n] # beside\n# own\n"))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, tok := range tokens {
		if tok.Comment {
			got = append(got, fmt.Sprint(tok.Path, tok.Inside, tok.Table))
		}
	}
	want := []string{"[x] false []", "[] false [x]", "[x a] false []", "[x b] true []", "[x b] true []", "[x b] false []", "[] false [x]"}
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}
