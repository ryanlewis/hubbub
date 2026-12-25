package config

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The admin dashboard validates a candidate edit before writing it, so both
// loaders have to work from bytes. Going through a temp file instead would
// leave a 0600 file full of live credentials in the config directory whenever
// the process died mid-validation.
func TestParseFromBytesMatchesLoadFromFile(t *testing.T) {
	dir := t.TempDir()

	keys := `
[ops]
key = "0123456789abcdef0123"
channels = ["ntfy"]
`
	kp := filepath.Join(dir, "keys.toml")
	write(t, kp, keys)
	fromFile, err := LoadKeys(kp)
	if err != nil {
		t.Fatalf("LoadKeys: %v", err)
	}
	fromBytes, err := ParseKeys([]byte(keys), "candidate")
	if err != nil {
		t.Fatalf("ParseKeys: %v", err)
	}
	a, okA := fromFile.Lookup("0123456789abcdef0123")
	b, okB := fromBytes.Lookup("0123456789abcdef0123")
	if !okA || !okB || a.ID != b.ID {
		t.Errorf("file and bytes disagree: %v/%v %+v %+v", okA, okB, a, b)
	}

	chans := `
[ntfy]
type = "ntfy"
topic = "t"
`
	cp := filepath.Join(dir, "channels.toml")
	write(t, cp, chans)
	cFile, err := LoadChannels(cp)
	if err != nil {
		t.Fatalf("LoadChannels: %v", err)
	}
	cBytes, err := ParseChannels([]byte(chans), "candidate")
	if err != nil {
		t.Fatalf("ParseChannels: %v", err)
	}
	if len(cFile.IDs()) != 1 || len(cBytes.IDs()) != 1 || cFile.IDs()[0] != cBytes.IDs()[0] {
		t.Errorf("file %v vs bytes %v", cFile.IDs(), cBytes.IDs())
	}
}

// The error has to name what the operator is looking at, not a scratch path
// they have never seen.
func TestParseErrorsUseTheGivenName(t *testing.T) {
	_, err := ParseKeys([]byte("[ops]\nkey = \"0123456789abcdef0123\"\n"), "your edit")
	if err == nil || !strings.Contains(err.Error(), "your edit") {
		t.Errorf("err = %v, want it to mention %q", err, "your edit")
	}
	_, err = ParseChannels([]byte("[x]\n"), "your edit")
	if err == nil || !strings.Contains(err.Error(), "your edit") {
		t.Errorf("err = %v, want it to mention %q", err, "your edit")
	}
}

func TestValidCallerID(t *testing.T) {
	ok := []string{"dev", "claude-routines", "ops_bot", "a", "A1"}
	for _, id := range ok {
		if err := ValidCallerID(id); err != nil {
			t.Errorf("ValidCallerID(%q) = %v, want nil", id, err)
		}
	}
	// A dotted id is legal TOML when quoted, but ["ops.team"] and [ops.team]
	// then look alike while meaning entirely different things — and the
	// dashboard locates a caller by matching its header in the source text.
	bad := []string{"", "ops.team", "a/b", "a b", "a[b", "a\"b", strings.Repeat("x", 65)}
	for _, id := range bad {
		if err := ValidCallerID(id); err == nil {
			t.Errorf("ValidCallerID(%q) = nil, want an error", id)
		}
	}
}

func TestParseKeysRejectsBadCallerID(t *testing.T) {
	_, err := ParseKeys([]byte("[\"ops.team\"]\nkey = \"0123456789abcdef0123\"\nchannels = []\n"), "k")
	if err == nil || !strings.Contains(err.Error(), "caller id") {
		t.Errorf("err = %v, want a caller-id complaint", err)
	}
}

// The ring is indexed by key, so a caller mid-rotation is reachable under two
// of them and must still appear exactly once.
func TestKeyringCallersDeduplicatesRotatingCallers(t *testing.T) {
	ring, err := ParseKeys([]byte(`
[zeta]
key = "zzzzzzzzzzzzzzzzzzzz"
channels = ["ntfy"]

[alpha]
key = ["aaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbb"]
channels = ["ntfy", "email"]
`), "k")
	if err != nil {
		t.Fatalf("ParseKeys: %v", err)
	}
	got := ring.Callers()
	if len(got) != 2 {
		t.Fatalf("Callers() returned %d entries, want 2: %+v", len(got), got)
	}
	if got[0].ID != "alpha" || got[1].ID != "zeta" {
		t.Errorf("Callers() = [%s %s], want sorted [alpha zeta]", got[0].ID, got[1].ID)
	}
	if len(got[0].Keys) != 2 {
		t.Errorf("alpha has %d keys, want both halves of the rotation", len(got[0].Keys))
	}
}

// A dashboard save must not reload inline: the reload state is unsynchronised
// and safe only because the watcher alone touches it. This test is the -race
// regression guard for that.
func TestReloadNowIsRaceFreeAlongsideWatch(t *testing.T) {
	dir := t.TempDir()
	kp := filepath.Join(dir, "keys.toml")
	cp := filepath.Join(dir, "channels.toml")
	write(t, kp, "[a]\nkey = \"0123456789abcdef0123\"\nchannels = []\n")
	write(t, cp, "[ntfy]\ntype = \"ntfy\"\ntopic = \"t\"\n")

	store, err := NewStore(&Config{KeysFile: kp, ChannelsFile: cp})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go store.Watch(ctx, time.Millisecond)

	for i := range 50 {
		src := "[a]\nkey = \"0123456789abcdef012" + string(rune('a'+i%26)) + "\"\nchannels = []\n"
		write(t, kp, src)
		store.ReloadKeysNow([]byte(src))
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := store.Keyring().Lookup("0123456789abcdef012" + string(rune('a'+49%26))); ok {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Error("the final edit never became live")
}

// A signal with no watcher running must not block the caller — the dashboard
// would otherwise deadlock on a hub whose watcher had stopped.
func TestReloadNowDoesNotBlockWithoutAWatcher(t *testing.T) {
	dir := t.TempDir()
	kp := filepath.Join(dir, "keys.toml")
	cp := filepath.Join(dir, "channels.toml")
	write(t, kp, "[a]\nkey = \"0123456789abcdef0123\"\nchannels = []\n")
	write(t, cp, "[ntfy]\ntype = \"ntfy\"\ntopic = \"t\"\n")
	store, err := NewStore(&Config{KeysFile: kp, ChannelsFile: cp})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	done := make(chan struct{})
	go func() {
		for range 10 {
			store.ReloadKeysNow(nil)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("ReloadKeysNow blocked with no watcher draining the channel")
	}
}

func TestAdminConfig(t *testing.T) {
	base := `
public_port = 8080
spool_dir = "s"
`
	load := func(t *testing.T, extra string) (*Config, error) {
		t.Helper()
		p := filepath.Join(t.TempDir(), "hubbub.toml")
		write(t, p, base+extra)
		return LoadConfig(p)
	}

	t.Run("absent means off", func(t *testing.T) {
		cfg, err := load(t, "")
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if cfg.Admin != nil {
			t.Errorf("Admin = %+v, want nil when [admin] is absent", cfg.Admin)
		}
	})

	t.Run("valid block loads", func(t *testing.T) {
		cfg, err := load(t, "\n[admin]\nauth = \"exe-dev\"\nallowed_emails = [\"a@b.c\"]\n")
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if cfg.Admin == nil || cfg.Admin.Auth != "exe-dev" || len(cfg.Admin.AllowedEmails) != 1 {
			t.Errorf("Admin = %+v", cfg.Admin)
		}
	})

	t.Run("empty allowlist refuses to start", func(t *testing.T) {
		_, err := load(t, "\n[admin]\nauth = \"exe-dev\"\nallowed_emails = []\n")
		if err == nil || !strings.Contains(err.Error(), "allowed_emails") {
			t.Errorf("err = %v, want a complaint about allowed_emails", err)
		}
	})

	t.Run("missing allowlist refuses to start", func(t *testing.T) {
		_, err := load(t, "\n[admin]\nauth = \"exe-dev\"\n")
		if err == nil || !strings.Contains(err.Error(), "allowed_emails") {
			t.Errorf("err = %v, want a complaint about allowed_emails", err)
		}
	})

	t.Run("unknown provider fails at load", func(t *testing.T) {
		_, err := load(t, "\n[admin]\nauth = \"google-sso\"\nallowed_emails = [\"a@b.c\"]\n")
		if err == nil || !strings.Contains(err.Error(), "exe-dev") {
			t.Errorf("err = %v, want the known providers listed", err)
		}
	})

	t.Run("missing auth fails at load", func(t *testing.T) {
		_, err := load(t, "\n[admin]\nallowed_emails = [\"a@b.c\"]\n")
		if err == nil || !strings.Contains(err.Error(), "admin.auth") {
			t.Errorf("err = %v, want a complaint about admin.auth", err)
		}
	})

	t.Run("typo'd setting fails at load", func(t *testing.T) {
		_, err := load(t, "\n[admin]\nauth = \"exe-dev\"\nallowed_email = [\"a@b.c\"]\n")
		if err == nil || !strings.Contains(err.Error(), "unknown setting") {
			t.Errorf("err = %v, want an unknown-setting error", err)
		}
	})
}

func TestLoadKeysReportsMissingFile(t *testing.T) {
	if _, err := LoadKeys(filepath.Join(t.TempDir(), "nope.toml")); !os.IsNotExist(err) {
		t.Errorf("err = %v, want a not-exist error", err)
	}
}

func TestOpsBind(t *testing.T) {
	load := func(t *testing.T, ops string) (*Config, error) {
		t.Helper()
		p := filepath.Join(t.TempDir(), "hubbub.toml")
		write(t, p, "spool_dir = \"s\"\n\n[ops]\nport = 2112\n"+ops)
		return LoadConfig(p)
	}

	t.Run("absent means every interface", func(t *testing.T) {
		cfg, err := load(t, "")
		if err != nil || cfg.Ops.Bind != "" {
			t.Fatalf("cfg.Ops = %+v, err = %v", cfg.Ops, err)
		}
	})

	for _, ip := range []string{"100.64.0.1", "127.0.0.1", "fd7a:115c:a1e0::1"} {
		t.Run("accepts "+ip, func(t *testing.T) {
			cfg, err := load(t, "bind = \""+ip+"\"\n")
			if err != nil || cfg.Ops.Bind != ip {
				t.Fatalf("cfg.Ops = %+v, err = %v", cfg.Ops, err)
			}
		})
	}

	// A hostname, or an address with the port glued on, is the likeliest
	// mistake; either would otherwise surface as a listen error at boot.
	for _, bad := range []string{"tailnet-host", "100.64.0.1:2112", "[::1]"} {
		t.Run("rejects "+bad, func(t *testing.T) {
			_, err := load(t, "bind = \""+bad+"\"\n")
			if err == nil || !strings.Contains(err.Error(), "ops.bind") {
				t.Errorf("err = %v, want an ops.bind complaint", err)
			}
		})
	}
}

// The decoder walks a table in Go's random map order, so a file holding both
// spellings loads differently from one read to the next. One lucky pass proves
// nothing: loop until the wrong answer would have shown itself.
const caseTwinLoads = 200

func TestSettingNamesDifferingOnlyInCaseAreRefused(t *testing.T) {
	keys := func(src []byte) error { _, err := ParseKeys(src, "f.toml"); return err }
	channels := func(src []byte) error { _, err := ParseChannels(src, "f.toml"); return err }
	types := func(src []byte) error { _, err := DeclaredTypes(src, "f.toml"); return err }
	hubPath := filepath.Join(t.TempDir(), "f.toml")
	hub := func(src []byte) error {
		write(t, hubPath, string(src))
		_, err := LoadConfig(hubPath)
		return err
	}

	const secret = "nh_aaaaaaaaaaaaaaaaaaaa"
	const other = "nh_bbbbbbbbbbbbbbbbbbbb"
	for _, tc := range []struct {
		name  string
		parse func([]byte) error
		src   string
		want  []string // block, then both spellings
	}{
		{"caller key and grants", keys,
			"[dev]\nkey = \"" + secret + "\"\nKey = \"" + other + "\"\nchannels = [\"ntfy\"]\nChannels = [\"ntfy\", \"email\"]\n",
			[]string{`caller "dev"`, `"Channels"`, `"channels"`}},
		{"caller defaults", keys,
			"[dev]\nkey = \"" + secret + "\"\nchannels = []\n[dev.defaults]\ntitle = \"a\"\nTitle = \"b\"\n",
			[]string{`caller "dev"`, `"defaults.Title"`, `"defaults.title"`}},
		{"caller defaults table itself", keys,
			"[dev]\nkey = \"" + secret + "\"\nchannels = []\ndefaults.title = \"a\"\nDefaults.title = \"b\"\n",
			[]string{`caller "dev"`, `"Defaults"`, `"defaults"`}},
		{"inline caller", keys,
			"dev = { key = \"" + secret + "\", KEY = \"" + other + "\", channels = [] }\n",
			[]string{`caller "dev"`, `"KEY"`, `"key"`}},
		{"dotted caller", keys,
			"dev.key = \"" + secret + "\"\ndev.Key = \"" + other + "\"\ndev.channels = []\n",
			[]string{`caller "dev"`, `"Key"`, `"key"`}},
		// The decoder pairs names with strings.EqualFold, under which U+017F
		// is an "s" — lower-casing both sides would let this one through.
		{"unicode case folding", keys,
			"[dev]\nkey = \"" + secret + "\"\nchannels = []\n\"channel\\u017f\" = [\"ntfy\"]\n",
			[]string{`caller "dev"`, `"channels"`, `"channelſ"`}},
		{"channel type", channels,
			"[x]\ntype = \"ntfy\"\nType = \"smtp\"\ntopic = \"t\"\n",
			[]string{`channel "x"`, `"Type"`, `"type"`}},
		{"adapter setting", channels,
			"[x]\ntype = \"ntfy\"\ntopic = \"t\"\nToken = \"" + secret + "\"\ntoken = \"" + other + "\"\n",
			[]string{`channel "x"`, `"Token"`, `"token"`}},
		{"disabled channel", channels,
			"[x]\ntype = \"ntfy\"\nenabled = false\ntopic = \"a\"\n'Topic' = \"b\"\n",
			[]string{`channel "x"`, `"Topic"`, `"topic"`}},
		{"disabled channel, table in an array", channels,
			"[x]\ntype = \"ntfy\"\nenabled = false\nextra = [{ a = 1, A = 2 }]\n",
			[]string{`channel "x"`, `"extra.A"`, `"extra.a"`}},
		{"disabled channel, array of tables", channels,
			"[x]\ntype = \"ntfy\"\nenabled = false\n[[x.extra]]\na = 1\nA = 2\n",
			[]string{`channel "x"`, `"extra.A"`, `"extra.a"`}},
		{"declared type", types,
			"[x]\ntype = \"ntfy\"\nType = \"smtp\"\n",
			[]string{`channel "x"`, `"Type"`, `"type"`}},
		{"hub setting", hub,
			"rate_cap_per_hour = 60\nRate_Cap_Per_Hour = 6000\n",
			[]string{`"Rate_Cap_Per_Hour"`, `"rate_cap_per_hour"`}},
		{"hub table setting", hub,
			"[ops]\nport = 2112\nPort = 2113\n",
			[]string{`"ops.Port"`, `"ops.port"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var first string
			for i := range caseTwinLoads {
				err := tc.parse([]byte(tc.src))
				if err == nil {
					t.Fatalf("load %d accepted a file with two meanings", i)
				}
				if i == 0 {
					first = err.Error()
				} else if err.Error() != first {
					t.Fatalf("one file, two complaints:\n%s\n%s", first, err)
				}
			}
			for _, w := range append(tc.want, "f.toml") {
				if !strings.Contains(first, w) {
					t.Errorf("err = %s, want it to name %s", first, w)
				}
			}
			if strings.Contains(first, secret) || strings.Contains(first, other) {
				t.Errorf("the error repeats a credential: %s", first)
			}
		})
	}
}

// Files that merely look like the above, and load today: refusing one would
// stop a working hub from starting.
func TestCaseCheckLeavesUnambiguousFilesAlone(t *testing.T) {
	ring, err := ParseKeys([]byte(`
[dev]
Key = "nh_aaaaaaaaaaaaaaaaaaaa"
CHANNELS = ["ntfy"]

[Dev]
key = "nh_bbbbbbbbbbbbbbbbbbbb"
channels = []
`), "k")
	if err != nil {
		t.Fatalf("ParseKeys: %v", err)
	}
	if c, ok := ring.Lookup("nh_aaaaaaaaaaaaaaaaaaaa"); !ok || c.ID != "dev" || !c.Permitted("ntfy") {
		t.Errorf("a capitalised setting on its own stopped working: %+v", c)
	}
	if c, ok := ring.Lookup("nh_bbbbbbbbbbbbbbbbbbbb"); !ok || c.ID != "Dev" {
		t.Errorf("caller ids differing in case are two callers, got %+v", c)
	}

	chans := []byte(`
[a]
Type = "ntfy"
Topic = "t"

[A]
type = "ntfy"
enabled = false
`)
	set, err := ParseChannels(chans, "c")
	if err != nil {
		t.Fatalf("ParseChannels: %v", err)
	}
	if len(set.IDs()) != 2 {
		t.Errorf("ids = %v, want both A and a", set.IDs())
	}
	types, err := DeclaredTypes(chans, "c")
	if err != nil || types["a"] != "ntfy" || types["A"] != "ntfy" {
		t.Errorf("DeclaredTypes = %v, %v", types, err)
	}

	p := filepath.Join(t.TempDir(), "hubbub.toml")
	write(t, p, "Public_Port = 9090\n")
	if cfg, err := LoadConfig(p); err != nil || cfg.PublicPort != 9090 {
		t.Errorf("LoadConfig = %+v, %v", cfg, err)
	}
}
