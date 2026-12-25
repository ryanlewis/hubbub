package config

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

// warnings gives each warning in the log as "caller: what it is about".
func warnings(log string) []string {
	var out []string
	about := regexp.MustCompile(`level=WARN .* caller=(\S+) (?:settings="?\[([^\]]*)\]"?|key="([^"]*)")`)
	for line := range strings.Lines(log) {
		if m := about.FindStringSubmatch(line); m != nil {
			out = append(out, m[1]+": "+m[2]+m[3])
		} else if strings.Contains(line, "level=WARN") {
			out = append(out, line)
		}
	}
	return out
}

// Nothing else tells an operator that a cap they set does not hold.
func TestLoadWarnsOfSettingsThatDoNothing(t *testing.T) {
	const key = "key = \"" + keyA + "\"\nchannels = []\n"
	for name, tc := range map[string]struct {
		keys string
		want []string
	}{
		"none of them":     {"[a]\n" + key, nil},
		"a cap":            {"[a]\nmax_per_hour = 5\n" + key, []string{"a: max_per_hour"}},
		"a cap of zero":    {"[a]\nmax_per_hour = 0\n" + key, []string{"a: max_per_hour"}},
		"an empty list":    {"[a]\nurl_token = []\n" + key, []string{"a: url_token"}},
		"defaults, dotted": {"[a]\ndefaults.title = \"private\"\ndefaults.priority = \"high\"\n" + key, []string{"a: defaults"}},
		"defaults, inline": {"[a]\ndefaults = { title = \"private\" }\n" + key, []string{"a: defaults"}},
		"an inline caller": {"a = { max_per_hour = 5, key = \"" + keyA + "\", channels = [] }\n", []string{"a: max_per_hour"}},
		"in capitals":      {"[a]\nMax_Per_Hour = 5\n" + key, []string{"a: max_per_hour"}},
		"all of them, and a caller without a key": {
			"[b]\nurl_token = \"nh_private_0123456789\"\nchannels = []\n[a]\nmax_per_hour = 5\nurl_token = \"nh_private_9876543210\"\n" + key + "[a.defaults]\ntitle = \"private\"\n",
			[]string{"a: url_token defaults max_per_hour", "b: url_token"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLog(t)
			r := newReloadRig(t)
			if logs.Len() > 0 {
				t.Fatalf("an ordinary file is warned of:\n%s", logs)
			}
			write(t, r.keysPath, tc.keys)
			r.poll(5)
			if got := warnings(logs.String()); !slices.Equal(got, tc.want) {
				t.Errorf("warnings = %q, want %q", got, tc.want)
			}
			if strings.Contains(logs.String(), "private") {
				t.Errorf("the log holds a value:\n%s", logs)
			}
		})
	}
}

func TestLoadWarnsOfAKeyThatCannotMatch(t *testing.T) {
	const bad = "nh_unusable_0123456789"
	logs := captureLog(t)
	r := newReloadRig(t)
	write(t, r.keysPath, `
[one]
key = " `+bad+`1"
channels = []
[three]
key = ["`+keyA+`", """`+bad+`2
""", "`+bad+`\u0000`+bad+`"]
channels = []
[fine]
key = ["`+keyB+`", "nh with a space and a é"]
channels = []
`)
	r.poll(5)
	want := []string{"one: 1 of 1", "three: 2 of 3", "three: 3 of 3"}
	if got := warnings(logs.String()); !slices.Equal(got, want) {
		t.Errorf("warnings = %q, want %q", got, want)
	}
	if strings.Contains(logs.String(), "nh_") {
		t.Errorf("the log holds a part of a key:\n%s", logs)
	}
	if !r.accepts(keyA) || !r.accepts(keyB) {
		t.Error("the keys beside them have to go on working")
	}
}

// At start and once for each file that is loaded: not at every poll, and not for a
// candidate the dashboard only checks.
func TestInertSettingsAreWarnedOfOncePerLoad(t *testing.T) {
	const capped = keysA + "max_per_hour = 5\n"
	logs := captureLog(t)
	r := newReloadRig(t)
	count := func() int { return len(warnings(logs.String())) }

	write(t, r.keysPath, capped)
	r.poll(6)
	if n := count(); n != 1 {
		t.Errorf("%d warnings over 6 polls, want 1", n)
	}
	if _, err := ParseKeys([]byte(capped), "your edit"); err != nil || count() != 1 {
		t.Errorf("a file that is only checked gave a warning (%v)", err)
	}
	write(t, r.keysPath, "broken")
	r.poll(3)
	if n := count(); n != 1 {
		t.Errorf("%d warnings after a file that does not load, want still 1", n)
	}
	write(t, r.keysPath, capped+"# changed\n")
	r.poll(6)
	if n := count(); n != 2 {
		t.Errorf("%d warnings after a second load, want 2", n)
	}
	if _, err := NewStore(&Config{KeysFile: r.keysPath, ChannelsFile: r.chansPath}); err != nil || count() != 3 {
		t.Errorf("%d warnings after a start, want 3 (%v)", count(), err)
	}
}
