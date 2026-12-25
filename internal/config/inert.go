package config

import (
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// inertSettings are accepted in a caller's block and used by nothing yet.
var inertSettings = []string{"url_token", "defaults", "max_per_hour"}

// inertEntry is what has no effect in one caller's block. It holds names and
// positions only, as it is there to be logged and the values are credentials.
type inertEntry struct {
	caller   string
	settings []string
	keys     []inertKey
}

type inertKey struct{ place, reason string }

// findInert looks for settings by name, not by value: a max_per_hour of 0 reads as
// "none allowed" to whoever wrote it, and decodes to the same as one left out.
func findInert(entries map[string]callerTOML, md toml.MetaData) []inertEntry {
	set := map[[2]string]bool{} // caller and setting
	for _, k := range md.Keys() {
		for _, name := range inertSettings {
			// The decoder ignores case in a name.
			if len(k) > 1 && strings.EqualFold(k[1], name) {
				set[[2]string{k[0], name}] = true
			}
		}
	}
	var found []inertEntry
	for _, id := range slices.Sorted(maps.Keys(entries)) {
		e := inertEntry{caller: id}
		for _, name := range inertSettings {
			if set[[2]string{id, name}] {
				e.settings = append(e.settings, name)
			}
		}
		keys := entries[id].Key
		for i, key := range keys {
			if reason := unusable(key); reason != "" {
				e.keys = append(e.keys, inertKey{fmt.Sprintf("%d of %d", i+1, len(keys)), reason})
			}
		}
		if e.settings != nil || e.keys != nil {
			found = append(found, e)
		}
	}
	return found
}

// unusable says why no request can present a key, or "" if one can. The header it
// comes in is trimmed before the lookup, and net/http refuses a request with an ASCII
// control character in a header, a tab excepted. Anything else gets through, spaces
// inside a key and other alphabets included.
func unusable(key string) string {
	switch {
	case strings.TrimSpace(key) != key:
		return "it starts or ends with white space"
	case strings.ContainsFunc(key, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f }):
		return "it has a line break or another control character in it"
	}
	return ""
}

// warnInert logs what a loaded file sets to no effect. It is not a refusal: such a
// file has always loaded, and one that stops loading stops the hub from starting.
func (k *Keyring) warnInert(file string) {
	for _, e := range k.inert {
		if e.settings != nil {
			slog.Warn("hubbub does not use these settings of a caller yet", "file", file, "caller", e.caller, "settings", e.settings)
		}
		for _, key := range e.keys {
			slog.Warn("a caller has a key that no request can match", "file", file, "caller", e.caller, "key", key.place, "reason", key.reason)
		}
	}
}
