package config

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/BurntSushi/toml"
)

// rejectCaseTwins refuses a file in which one table holds two setting names
// that differ only in case.
//
// TOML calls `type` and `Type` two keys; the decoder matches both to the same
// field and keeps whichever Go's random map order visits last, so one file can
// mean two things on two loads. A lone `Type` has one meaning and stays legal,
// because refusing it would stop a hub that works today from starting.
//
// It decodes the file itself rather than going through a loader's metadata:
// reading a parked block into a map there marks its settings as recognised,
// which is what the unknown-setting check relies on not happening early. Run it
// before anything else reads the file, so the refusal is the same every time.
//
// block is what a top-level table is called in the error. Its id is a name, not
// a setting, so two ids may differ only in case. Empty means the top level
// holds settings too, as hubbub.toml's does.
func rejectCaseTwins(name, block string, src []byte) error {
	var root map[string]any
	if _, err := toml.Decode(string(src), &root); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	const advice = "which are one setting because case is ignored; keep only one, in lower case"
	if block == "" {
		if a, b, found := caseTwins("", root); found {
			return fmt.Errorf("%s: sets both %q and %q, %s", name, a, b, advice)
		}
		return nil
	}
	for _, id := range slices.Sorted(maps.Keys(root)) {
		if a, b, found := caseTwins("", root[id]); found {
			return fmt.Errorf("%s: %s %q sets both %q and %q, %s", name, block, id, a, b, advice)
		}
	}
	return nil
}

// caseTwins finds the first such pair in v or any table beneath it, as paths
// from v. Names only: the values here are credentials.
func caseTwins(path string, v any) (a, b string, found bool) {
	switch t := v.(type) {
	case map[string]any:
		seen := make(map[string]string, len(t))
		for _, k := range slices.Sorted(maps.Keys(t)) {
			fold := foldName(k)
			if prev, dup := seen[fold]; dup {
				return path + prev, path + k, true
			}
			seen[fold] = k
			if a, b, found = caseTwins(path+k+".", t[k]); found {
				return a, b, true
			}
		}
	case []map[string]any: // [[x.y]]
		for _, e := range t {
			if a, b, found = caseTwins(path, e); found {
				return a, b, true
			}
		}
	case []any: // y = [{ … }]
		for _, e := range t {
			if a, b, found = caseTwins(path, e); found {
				return a, b, true
			}
		}
	}
	return "", "", false
}

// foldName maps every name strings.EqualFold calls equal to one string.
// EqualFold is how the decoder matches a name to a field, and it is wider than
// strings.ToLower: "ſ" (U+017F) is an "s" to it, so a lower-casing check would
// miss a second `channels` spelled that way.
func foldName(s string) string {
	return strings.Map(func(r rune) rune {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}
		return least
	}, s)
}
