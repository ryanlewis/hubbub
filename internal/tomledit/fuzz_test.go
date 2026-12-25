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
		var file, marked map[string]any
		if _, err := toml.Decode(string(src), &file); err != nil {
			return
		}
		tokens, err := Tokens(src)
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
		for _, l := range scan(src) {
			if l.structural && l.kind == kindOther && bytes.HasPrefix(bytes.TrimLeft(src[l.start:l.end], " \t"), []byte("[")) {
				return // a header the editor does not read, like ["x".y] or [""]
			}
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
