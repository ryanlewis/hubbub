package config

import (
	"reflect"
	"slices"
	"testing"
)

// Both files are read again while the hub runs, half-typed ones included. Whatever is
// in them, the answer is an error or a set that the rest of the hub can use as it is.

func FuzzParseKeys(f *testing.F) {
	for _, src := range []string{
		"[dev]\nkey = \"0123456789abcdef\"\nchannels = [\"ntfy\"]\n",
		"[dev]\nkey = [\"0123456789abcdef\", \"fedcba9876543210\"]\nchannels = []\nrecent = true\n",
		"[a]\nkey = \"0123456789abcdef\"\nchannels = []\n[b]\nkey = \"0123456789abcdef\"\nchannels = []\n",
		"[dev]\nurl_token = \"t\"\nchannels = []\nmax_per_hour = 0\n[dev.defaults]\npriority = \"low\"\n",
		"[dev]\nkey = [\" 0123456789abcdef\", \"0123456789\\nabcdef\"]\nchannels = [\"\", \"..\"]\n",
		"[dev]\nkey = [1, []]\nchannels = []\n",
		"[dev]\nkey = \"short\"\nchannels = []\n", "[dev]\nkey = \"0123456789abcdef\"\n",
		"[dev]\nKey = \"0123456789abcdef\"\nkey = \"0123456789abcdef\"\nchannels = []\n",
		"[\"ops.team\"]\nkey = \"0123456789abcdef\"\nchannels = []\n",
		"[[dev]]\nkey = \"0123456789abcdef\"\n",
		"dev = 1\n", "[dev", "",
	} {
		f.Add([]byte(src))
	}
	f.Fuzz(func(t *testing.T, src []byte) {
		ring, err := ParseKeys(src, "keys.toml")
		// Go's random map order must not decide what a file means.
		again, errAgain := ParseKeys(src, "keys.toml")
		if (err == nil) != (errAgain == nil) || !reflect.DeepEqual(ring.sorted(), again.sorted()) {
			t.Fatalf("read twice: %v, then %v\n%s", err, errAgain, src)
		}
		if err != nil {
			if ring != nil {
				t.Errorf("an error and a keyring\n%s", src)
			}
			return
		}
		owned := 0
		for _, c := range ring.Callers() {
			if err := ValidCallerID(c.ID); err != nil {
				t.Errorf("%v\n%s", err, src)
			}
			if c.Channels == nil {
				t.Errorf("caller %q was let through without a channels list\n%s", c.ID, src)
			}
			for _, key := range c.Keys {
				if got, ok := ring.Lookup(key); !ok || got != c || len(key) < minKeyLen {
					t.Errorf("caller %q has the key %q, which finds %v\n%s", c.ID, key, got, src)
				}
			}
			owned += len(c.Keys)
		}
		if owned != len(ring.byKey) {
			t.Errorf("%d keys work, %d are listed under a caller\n%s", len(ring.byKey), owned, src)
		}
	})
}

// sorted is what a keyring holds, in an order that two of them share.
func (k *Keyring) sorted() []Caller {
	if k == nil {
		return nil
	}
	var out []Caller
	for _, c := range k.Callers() {
		out = append(out, *c)
	}
	return out
}

func FuzzParseChannels(f *testing.F) {
	for _, src := range []string{
		"[ntfy]\ntype = \"ntfy\"\ntopic = \"t\"\n",
		"[ntfy]\ntype = \"ntfy\"\nserver = \"http://127.0.0.1:1\"\ntopic = \"t\"\ntoken = \"tk\"\nenabled = true\n",
		"[mail]\ntype = \"smtp\"\nhost = \"mx.test\"\nfrom = \"a@b.test\"\nto = [\"c@d.test\", \"e@f.test\"]\nrate_limit_cooldown = \"15m\"\n",
		"[mail]\ntype = \"smtp\"\nhost = \"mx.test\"\nport = 465\nfrom = \"a@b.test\"\nfrom_name = \"hub\"\nto = [\"c@d.test\"]\nusername = \"u\"\npassword = \"p\"\n",
		"[sms]\ntype = \"exec\"\ncommand = \"/bin/true\"\nargs = [\"-x\"]\n",
		"[old]\ntype = \"ntfy\"\nenabled = false\nanything = [1, {a = 2}]\n[old.sub]\nx = 1\n",
		"[off]\ntype = \"ntfy\"\ntopic = \"t\"\nenabled = false\n",
		"[\"home.phone\"]\ntype = \"ntfy\"\ntopic = \"t\"\n",
		"[\"..\"]\ntype = \"ntfy\"\ntopic = \"t\"\n",
		"[x]\ntype = \"nope\"\n", "[x]\nTYPE = \"ntfy\"\ntype = \"exec\"\n",
		"[x]\ntype = \"ntfy\"\ntopic = \"t\"\ntpoic = \"t\"\n",
		"x = 1\n", "[[x]]\ntype = \"ntfy\"\n", "[x", "",
	} {
		f.Add([]byte(src))
	}
	f.Fuzz(func(t *testing.T, src []byte) {
		set, err := ParseChannels(src, "channels.toml")
		again, errAgain := ParseChannels(src, "channels.toml")
		if (err == nil) != (errAgain == nil) {
			t.Fatalf("read twice: %v, then %v\n%s", err, errAgain, src)
		}
		types, typesErr := DeclaredTypes(src, "channels.toml")
		if err != nil {
			if set != nil {
				t.Errorf("an error and a set\n%s", src)
			}
			return
		}
		if typesErr != nil || len(types) != len(set.All()) {
			t.Errorf("%d channels, %d declared, %v\n%s", len(set.All()), len(types), typesErr, src)
		}
		if !slices.Equal(set.IDs(), again.IDs()) {
			t.Fatalf("read twice: %q, then %q\n%s", set.IDs(), again.IDs(), src)
		}
		for _, ch := range set.All() {
			if err := ValidChannelID(ch.ID); err != nil {
				t.Errorf("%v\n%s", err, src)
			}
			if ch.Enabled != (ch.Adapter != nil) {
				t.Errorf("channel %q: enabled is %v, its adapter %v\n%s", ch.ID, ch.Enabled, ch.Adapter, src)
			}
			if types[ch.ID] != ch.Type {
				t.Errorf("channel %q is of type %q, declared as %q\n%s", ch.ID, ch.Type, types[ch.ID], src)
			}
			// Another digest means changed settings, which end a rate limit.
			if other, _ := again.Get(ch.ID); other.Settings != ch.Settings {
				t.Errorf("channel %q: the same file gives other settings\n%s", ch.ID, src)
			}
		}
	})
}
