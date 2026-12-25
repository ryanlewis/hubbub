package tomledit

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

// fuzzTokens are the pieces FuzzEditorAgreesWithParser builds files from. Random
// bytes are almost never legal TOML; random sequences of these often are, and
// they are weighted towards what a line scanner finds hard: quotes, brackets
// and text that looks like an assignment.
var fuzzTokens = []string{
	"\n", "\r\n", " ", "\t", "a = ", "b = ", "enabled = ", "=", "1", "nan", "x", `"q"`,
	`"`, "'", `"""`, "'''", `\`, "#", "[", "]", "[[", "]]", "{", "}", ",", ".", "[x]\n", "[y]\n",
}

// fuzzSeeds are sequences worth starting from.
var fuzzSeeds = [][]string{
	{"a = ", "[", `"""`, "x", `"""`, `"`, ",", `"""`, "\n", "]", "\n", "enabled = ", "x", "\n", `"""`, "]", "\n"},
	{"a = ", "[", "'''", "x", "'''", "'", ",", "'''", "\n", "]", "\n", "enabled = ", "x", "\n", "'''", "]", "\n"},
	{"a = ", `"""`, `\`, `"`, `\`, "\n", "#", `"""`, "#", `"""`, "\n", "enabled = ", "1"},
	{"nan", ".", "a = ", "nan", "\n", "nan", "=", "nan", "\n"},
	{"[[", "'", "'", "]]", "\n", "a = ", "[[", "'", "'", "]]", "\n"},
	{"a = ", "1", "\n", "[", `"q"`, ".", "x", "]", "\n", "a = ", "1", "\n", "[", `"`, `"`, "]", "\n", "a = ", "1"},
	{"a = ", "1", "\n", "[", `"`, "x", ".", "x", `"`, "]", "\n", "a = ", "1", "\n", "[", "x", ".", "x", "]", "\n"},
	{"#", "x", "\n", "[", "x", "#", "x", "\n"},
}

// addSeeds and fuzzFile turn between tokens and the bytes the fuzzer works on.
func addSeeds(f *testing.F) {
	for _, seed := range fuzzSeeds {
		var picks []byte
		for _, tok := range seed {
			i := slices.Index(fuzzTokens, tok)
			if i < 0 {
				f.Fatalf("seed uses %q, which is not a token", tok)
			}
			picks = append(picks, byte(i))
		}
		f.Add(picks)
	}
}

func fuzzFile(picks []byte) []byte {
	src := []byte("[x]\n")
	for _, p := range picks {
		src = append(src, fuzzTokens[int(p)%len(fuzzTokens)]...)
	}
	return append(src, '\n')
}

// Every value the parser finds, Tokens finds in the same place under the same
// names: swap each one for a marker and the same settings all read as markers.
func FuzzTokensAgreeWithParser(f *testing.F) {
	addSeeds(f)
	f.Fuzz(func(t *testing.T, picks []byte) {
		src := fuzzFile(picks)
		tokens, err := Tokens(src) // first, as it has to cope with what is not legal
		var file, marked map[string]any
		if _, err := toml.Decode(string(src), &file); err != nil {
			return
		}
		if err != nil {
			t.Fatalf("%v\n%q", err, src)
		}
		var out []byte
		last := 0
		for _, tok := range tokens {
			mark := "#"
			if !tok.Comment {
				mark = fmt.Sprintf("%q", "/"+strings.Join(tok.Path, "/"))
			}
			out = append(append(out, src[last:tok.Start]...), mark...)
			last = tok.End
		}
		out = append(out, src[last:]...)
		if _, err := toml.Decode(string(out), &marked); err != nil {
			t.Fatalf("%v\n%q\n%q", err, src, out)
		}
		if want := markAll("", file); !equalAny(want, marked) {
			t.Fatalf("got %v, want %v\n%q", marked, want, src)
		}
	})
}

// markAll puts the path of each value in its place.
func markAll(path string, v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, e := range v {
			out[k] = markAll(path+"/"+k, e)
		}
		return out
	case []any:
		out := []any{}
		for _, e := range v {
			out = append(out, markAll(path, e))
		}
		return out
	case []map[string]any:
		out := []map[string]any{}
		for _, e := range v {
			out = append(out, markAll(path, e).(map[string]any))
		}
		return out
	}
	return path
}

// The scanner is a locator, and the parser says where it is wrong. For any legal
// file, the text it calls one assignment must hold that assignment whole and
// nothing else, and setting a key must set that key and only that one.
func FuzzEditorAgreesWithParser(f *testing.F) {
	addSeeds(f)
	f.Fuzz(func(t *testing.T, picks []byte) {
		src := fuzzFile(picks)
		var file map[string]map[string]any
		if _, err := toml.Decode(string(src), &file); err != nil {
			return
		}
		for _, id := range IDs(src) {
			body, err := Body(src, id)
			if err != nil {
				continue // a shape the editor declines
			}
			for _, k := range KeyLines(body) {
				span := body[k.Start:k.End]
				var one map[string]any
				if _, err := toml.Decode(string(span), &one); err != nil {
					t.Fatalf("span %q of %q does not parse: %v\n%q", span, k.Name, err, src)
				}
				_, isTable := file[id][k.Name].(map[string]any)
				if _, inline := one[k.Name].(map[string]any); isTable && !inline {
					return // `a.b = 1` then `a = 2`: not legal, but this parser drops the second
				}
				if len(one) != 1 || !equalAny(one[k.Name], file[id][k.Name]) {
					t.Fatalf("span %q is not the whole of %q\n%q", span, k.Name, src)
				}
			}

			out, err := SetKeyInBlock(src, id, "enabled", "true")
			if err != nil {
				t.Fatalf("SetKeyInBlock: %v\n%q", err, src)
			}
			var after map[string]map[string]any
			if _, err := toml.Decode(string(out), &after); err != nil {
				continue // `"enabled"` or `enabled.x` was there already; the save is refused
			}
			if err := VerifySetting(src, out, id, "enabled", "true"); err != nil {
				t.Fatalf("%v\n%q\n%q", err, src, out)
			}
		}
	})
}

// listPieces are what FuzzListEditsKeepComments fills a list with.
var listPieces = []string{
	",", " ", "\t", "\n", "\r\n", "# n\n", "# \"a\", ]\r\n", `"a"`, `'b'`, `"\u0063"`, "'''\nd # ]'''", `"#,]"`, "[1, # in\n 2]",
}

// However a list is laid out, giving it other elements gives it those and no
// others, and loses no comment but the one on the line of an element that went.
func FuzzListEditsKeepComments(f *testing.F) {
	f.Add(uint8(0b01), uint8(1), []byte{3, 7, 0, 1, 5, 6, 8, 5})
	f.Add(uint8(0b10), uint8(2), []byte{3, 7, 3, 0, 8, 5, 0, 9, 1, 0, 3})
	f.Add(uint8(0b00), uint8(0), []byte{7, 0, 8, 0, 6, 10, 5, 0, 5})
	f.Fuzz(func(t *testing.T, keep, add uint8, picks []byte) {
		src := []byte("[x]\n\t k = [")
		for _, p := range picks {
			src = append(src, listPieces[int(p)%len(listPieces)]...)
		}
		src = append(src, "] # after\nz = 1 # z\n"...)
		var file map[string]map[string]any
		if _, err := toml.Decode(string(src), &file); err != nil {
			return
		}
		old, ok := file["x"]["k"].([]any)
		if !ok {
			return
		}
		// Elements are told apart by their place, so none may repeat.
		tokens, err := Tokens(src)
		if err != nil {
			t.Fatalf("%v\n%q", err, src)
		}
		var elements []Token
		for _, tok := range tokens {
			if !tok.Comment && slices.Equal(tok.Path, []string{"x", "k"}) {
				if slices.ContainsFunc(elements, func(e Token) bool { return sameValue(text(src, e), text(src, tok)) }) {
					return
				}
				elements = append(elements, tok)
			}
		}
		if len(elements) != len(old) {
			return // a list in the list, whose elements Tokens gives one by one
		}

		var want []string
		var kept, gone []Token
		for i, e := range elements {
			if keep>>(i%8)&1 == 1 {
				kept, want = append(kept, e), append(want, text(src, e))
			} else {
				gone = append(gone, e)
			}
		}
		for i := range add % 4 {
			want = append(want, fmt.Sprintf(`"new%d"`, i))
		}
		value := "[" + strings.Join(want, ",") + "]"
		out, err := SetKeyInBlock(src, "x", "k", value)
		if err != nil {
			t.Fatalf("%v\n%q", err, src)
		}
		if err := VerifySetting(src, out, "x", "k", value); err != nil {
			t.Fatalf("%v\n%q\n%q", err, src, out)
		}

		// on reports that a comment follows an element on the same line.
		on := func(c Token) func(Token) bool {
			return func(e Token) bool {
				return e.End <= c.Start && !bytes.Contains(src[e.End:c.Start], []byte("\n"))
			}
		}
		var stay []string
		for _, tok := range tokens {
			if tok.Comment && (!tok.Inside || !slices.ContainsFunc(gone, on(tok)) || slices.ContainsFunc(kept, on(tok))) {
				stay = append(stay, text(src, tok))
			}
		}
		after, err := Tokens(out)
		if err != nil {
			t.Fatalf("%v\n%q", err, out)
		}
		var left []string
		for _, tok := range after {
			if tok.Comment {
				left = append(left, text(out, tok))
			}
		}
		if !slices.Equal(left, stay) {
			t.Fatalf("comments %q, want %q\n%q\n%q", left, stay, src, out)
		}
	})
}

func text(src []byte, t Token) string { return string(src[t.Start:t.End]) }
