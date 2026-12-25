package tomledit

import (
	"slices"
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

// The scanner is a locator, and the parser says where it is wrong. For any legal
// file, the text it calls one assignment must hold that assignment whole and
// nothing else, and setting a key must set that key and only that one.
func FuzzEditorAgreesWithParser(f *testing.F) {
	for _, seed := range [][]string{
		{"a = ", "[", `"""`, "x", `"""`, `"`, ",", `"""`, "\n", "]", "\n", "enabled = ", "x", "\n", `"""`, "]", "\n"},
		{"a = ", ", ", "\n", "[x]\n", ", ", "\n", "enabled = ", "1", "\n", "[y]\n", "b = ", "nan"},
		{"a = ", `"""`, `\`, `"`, `\`, "\n", "#", `"""`, "#", `"""`, "\n", "enabled = ", "1"},
	} {
		var picks []byte
		for _, tok := range seed {
			picks = append(picks, byte(slices.Index(fuzzTokens, tok)))
		}
		f.Add(picks)
	}
	f.Fuzz(func(t *testing.T, picks []byte) {
		src := []byte("[x]\n")
		for _, p := range picks {
			src = append(src, fuzzTokens[int(p)%len(fuzzTokens)]...)
		}
		src = append(src, '\n')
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
			if after[id]["enabled"] != true {
				t.Fatalf("enabled was not set\n%q\n%q", src, out)
			}
			if err := VerifySetting(src, out, id, "enabled"); err != nil {
				t.Fatalf("%v\n%q\n%q", err, src, out)
			}
		}
	})
}
