package config

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	keyA = "nh_aaaaaaaaaaaaaaaa"
	keyB = "nh_bbbbbbbbbbbbbbbb"

	keysA = "[a]\nkey = \"" + keyA + "\"\nchannels = [\"ntfy\"]\n"
	keysB = "[b]\nkey = \"" + keyB + "\"\nchannels = [\"ntfy\"]\n"

	chansNtfy  = "[ntfy]\ntype = \"ntfy\"\ntopic = \"x\"\n"
	chansEmail = "\n[email]\ntype = \"ntfy\"\ntopic = \"y\"\n"
)

// reloadRig is a store over real files, with every channel set it hands to the
// outbox recorded: a set missing a channel is what deletes that channel's queue.
type reloadRig struct {
	*Store
	keysPath, chansPath string
	handed              [][]string
}

func newReloadRig(t *testing.T) *reloadRig {
	t.Helper()
	dir := t.TempDir()
	r := &reloadRig{keysPath: filepath.Join(dir, "keys.toml"), chansPath: filepath.Join(dir, "channels.toml")}
	write(t, r.keysPath, keysA)
	write(t, r.chansPath, chansNtfy+chansEmail)
	store, err := NewStore(&Config{KeysFile: r.keysPath, ChannelsFile: r.chansPath})
	if err != nil {
		t.Fatal(err)
	}
	store.OnChannelsChange = func(chs *ChannelSet) { r.handed = append(r.handed, chs.IDs()) }
	r.Store = store
	return r
}

func (r *reloadRig) poll(n int) {
	for range n {
		r.pollOnce()
	}
}

// pollOnce is one tick of both files' watchers.
func (s *Store) pollOnce() {
	s.keysFile.check(true)
	s.channelsFile.check(true)
}

// loadSaved is a dashboard wake-up reaching both. Only the file that was saved
// is woken in fact, so what this shows of the other is stricter than needed.
func (s *Store) loadSaved() {
	s.keysFile.check(false)
	s.channelsFile.check(false)
}

func (r *reloadRig) accepts(key string) bool {
	_, ok := r.Keyring().Lookup(key)
	return ok
}

// captureLog collects what the hub would write to the journal.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// scp, cp and a shell redirect empty the file and then write it. A poll landing
// in that gap read "every channel was removed" and "every key was revoked".
func TestFileCaughtMidWriteIsNotLoaded(t *testing.T) {
	for name, partial := range map[string]struct{ keys, chans string }{
		"emptied":            {"", ""},
		"cut between tables": {"# callers\n", chansNtfy},
	} {
		t.Run(name, func(t *testing.T) {
			r := newReloadRig(t)
			r.poll(1)

			write(t, r.keysPath, partial.keys)
			write(t, r.chansPath, partial.chans)
			r.poll(1)
			if !r.accepts(keyA) {
				t.Error("a keys file caught mid-write refused a caller")
			}

			write(t, r.keysPath, keysA)
			write(t, r.chansPath, chansNtfy+chansEmail)
			r.poll(3)
			if len(r.handed) != 0 {
				t.Errorf("the outbox was handed %v; it deletes the queue of any channel missing from that", r.handed)
			}
		})
	}
}

func TestBlankFileKeepsThePreviousSet(t *testing.T) {
	for name, blank := range map[string]string{"empty": "", "whitespace": " \n\t\r\n"} {
		t.Run(name, func(t *testing.T) {
			logs := captureLog(t)
			r := newReloadRig(t)

			write(t, r.keysPath, blank)
			write(t, r.chansPath, blank)
			r.poll(5)
			if !r.accepts(keyA) || len(r.handed) != 0 {
				t.Errorf("a blank file was loaded: caller accepted %v, outbox handed %v", r.accepts(keyA), r.handed)
			}
			for _, want := range []string{"keys file is blank", "channels file is blank"} {
				if n := strings.Count(logs.String(), want); n != 1 {
					t.Errorf("%q logged %d times over 5 polls, want once:\n%s", want, n, logs)
				}
			}

			// Still being retried, not given up on.
			write(t, r.keysPath, keysB)
			r.poll(2)
			if !r.accepts(keyB) || r.accepts(keyA) {
				t.Error("the file written after the blank one never loaded")
			}

			// A second emptying is a second incident.
			write(t, r.keysPath, blank)
			r.poll(3)
			if n := strings.Count(logs.String(), "keys file is blank"); n != 2 {
				t.Errorf("the second blank file was logged %d times in all, want 2", n)
			}
		})
	}
}

func TestCommentsOnlyFileRemovesEveryEntry(t *testing.T) {
	r := newReloadRig(t)
	write(t, r.keysPath, "# all revoked while I look into it\n")
	write(t, r.chansPath, "# none for now\n")
	r.poll(2)
	if r.accepts(keyA) {
		t.Error("the caller survived a deliberate edit that removed it")
	}
	if len(r.handed) != 1 || len(r.handed[0]) != 0 {
		t.Errorf("outbox handed %v, want one empty set", r.handed)
	}
}

func TestHandRevokeTakesEffectWithinTwoPolls(t *testing.T) {
	r := newReloadRig(t)
	r.poll(3)
	write(t, r.keysPath, keysB)
	r.poll(2)
	if r.accepts(keyA) {
		t.Error("the revoked key still authenticates two polls after the edit")
	}
	if !r.accepts(keyB) {
		t.Error("its replacement does not authenticate")
	}
}

func TestEditThatChangesEveryPollLoadsOnceItSettles(t *testing.T) {
	r := newReloadRig(t)
	src := chansNtfy
	for range 4 {
		src += "# still typing\n"
		write(t, r.chansPath, src)
		r.poll(1)
	}
	if len(r.handed) != 0 {
		t.Errorf("loaded %v while the file was still changing", r.handed)
	}
	r.poll(1)
	if len(r.handed) != 1 || len(r.handed[0]) != 1 {
		t.Errorf("outbox handed %v, want the settled edit once", r.handed)
	}
}

func TestBrokenFileIsLoggedOnce(t *testing.T) {
	logs := captureLog(t)
	r := newReloadRig(t)
	write(t, r.keysPath, "[a]\nkey = \"nh_aaaa")
	r.poll(6)
	if n := strings.Count(logs.String(), "keys reload failed"); n != 1 {
		t.Errorf("logged %d times over 6 polls, want once:\n%s", n, logs)
	}
	if !r.accepts(keyA) {
		t.Error("a broken keys file must keep the previous keyring")
	}
}

// Deleting the last entry from the dashboard can leave no bytes at all, which is
// otherwise refused.
func TestDashboardSaveLoadsWithoutWaiting(t *testing.T) {
	for name, saved := range map[string]string{"entry": keysB, "blank": "", "newline": "\n"} {
		t.Run(name, func(t *testing.T) {
			r := newReloadRig(t)
			write(t, r.keysPath, saved)
			r.ReloadKeysNow([]byte(saved))
			r.loadSaved()
			if r.accepts(keyA) {
				t.Error("the deleted caller still authenticates after the dashboard save")
			}
		})
	}
}

// A save's read can fail like any other. Forgetting the save then would leave a
// deleted last caller authenticating until a restart, since the blank file it
// left is refused from anyone else.
func TestDashboardSaveSurvivesAFailedRead(t *testing.T) {
	r := newReloadRig(t)
	path := r.keysFile.path
	write(t, path, "")
	r.ReloadKeysNow(nil)
	r.keysFile.path = filepath.Join(t.TempDir(), "gone")
	r.loadSaved()
	r.keysFile.path = path
	r.poll(1)
	if r.accepts(keyA) {
		t.Error("the deleted caller still authenticates")
	}
}

// The wake-up reads at an arbitrary moment, so it must neither load a hand edit
// nor count as the second of the two reads that would.
func TestDashboardSaveDoesNotWaveThroughAHandEdit(t *testing.T) {
	t.Run("to the other file", func(t *testing.T) {
		r := newReloadRig(t)
		write(t, r.chansPath, "")
		r.poll(1)
		// The same bytes as the half-written file, so a save must be tied to its
		// own file and not only to its content.
		write(t, r.keysPath, "")
		r.ReloadKeysNow(nil)
		r.loadSaved()
		if len(r.handed) != 0 {
			t.Errorf("a keys save loaded a half-written channels file: %v", r.handed)
		}
		if r.accepts(keyA) {
			t.Error("the save itself did not load")
		}
	})

	t.Run("over the save itself", func(t *testing.T) {
		r := newReloadRig(t)
		write(t, r.chansPath, chansNtfy)
		r.poll(1)
		r.ReloadChannelsNow([]byte(chansNtfy + chansEmail + "# saved\n"))
		r.loadSaved()
		if len(r.handed) != 0 {
			t.Errorf("a save waved through the hand edit that overtook it: %v", r.handed)
		}
	})

	t.Run("after the save has loaded", func(t *testing.T) {
		r := newReloadRig(t)
		write(t, r.keysPath, "")
		r.ReloadKeysNow(nil)
		r.loadSaved()
		write(t, r.keysPath, keysB)
		r.poll(2)
		write(t, r.keysPath, "")
		r.poll(3)
		if !r.accepts(keyB) {
			t.Error("an old blank save excused a later truncation")
		}
	})
}

// A save between two polls means the file changed between them, so two reads that
// agree across it say nothing about whether it has stopped. Here a hand copy of
// a longer file is caught at exactly the bytes the poll before the save read.
func TestPollsEitherSideOfADashboardSaveDoNotSettleAFile(t *testing.T) {
	const (
		first = chansNtfy
		saved = chansNtfy + chansEmail
	)
	start := func(t *testing.T) *reloadRig {
		r := newReloadRig(t)
		write(t, r.chansPath, first)
		r.poll(1)
		r.ReloadChannelsNow([]byte(saved))
		return r
	}
	check := func(t *testing.T, r *reloadRig) {
		t.Helper()
		r.poll(1)
		write(t, r.chansPath, saved+"# the rest of the copy\n")
		r.poll(2)
		for _, ids := range r.handed {
			if len(ids) < 2 {
				t.Errorf("outbox handed %v; the short set deletes email's queue", r.handed)
				return
			}
		}
	}

	t.Run("save loaded by its wake-up", func(t *testing.T) {
		r := start(t)
		write(t, r.chansPath, saved+"# as saved\n")
		r.ReloadChannelsNow([]byte(saved + "# as saved\n"))
		r.loadSaved()
		write(t, r.chansPath, first)
		check(t, r)
	})
	t.Run("copy overtakes the wake-up", func(t *testing.T) {
		r := start(t)
		r.loadSaved()
		check(t, r)
	})
	t.Run("poll beats the wake-up", func(t *testing.T) {
		r := start(t)
		check(t, r)
	})
}

// Nobody knows what the file held while it would not read, so the reads either
// side of the failure are not two in a row.
func TestFailedReadStartsSettlingAgain(t *testing.T) {
	r := newReloadRig(t)
	path := r.keysFile.path
	write(t, path, keysB)
	r.poll(1)
	r.keysFile.path = filepath.Join(t.TempDir(), "gone")
	r.poll(1)
	r.keysFile.path = path
	r.poll(1)
	if r.accepts(keyB) {
		t.Error("loaded on one read after a failed one")
	}
	r.poll(1)
	if !r.accepts(keyB) {
		t.Error("never loaded once the file read twice in a row")
	}
}

// The page answering a delete can render while the watcher is half-way through
// loading it: no longer waiting, not yet live.
func TestBlankSaveIsNotRefusedWhileItLoads(t *testing.T) {
	r := newReloadRig(t)
	load, asked := r.keysFile.load, false
	r.keysFile.load = func(src []byte) error {
		asked = true
		if r.RefusesKeys(src) {
			t.Error("the dashboard's own delete was reported as a damaged file")
		}
		return load(src)
	}
	write(t, r.keysPath, "")
	r.ReloadKeysNow(nil)
	r.loadSaved()
	if !asked || r.accepts(keyA) {
		t.Fatal("the save did not load")
	}
}

func TestWatchLoadsADashboardSaveBetweenPolls(t *testing.T) {
	r := newReloadRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.Watch(ctx, time.Hour)

	write(t, r.keysPath, "")
	r.ReloadKeysNow(nil)
	for deadline := time.Now().Add(5 * time.Second); r.accepts(keyA); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the save never loaded")
		}
	}
}

// Applying a channel change waits for a retiring channel's last send. A key
// revoked meanwhile must not wait with it.
func TestRevokeIsNotHeldUpByAChannelReload(t *testing.T) {
	r := newReloadRig(t)
	reloading, release := make(chan struct{}), make(chan struct{})
	r.OnChannelsChange = func(*ChannelSet) { close(reloading); <-release }
	defer close(release)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.Watch(ctx, 10*time.Millisecond)

	write(t, r.chansPath, chansNtfy)
	select {
	case <-reloading:
	case <-time.After(5 * time.Second):
		t.Fatal("the channel change never loaded")
	}
	write(t, r.keysPath, keysB)
	for deadline := time.Now().Add(5 * time.Second); r.accepts(keyA); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the revoked key still authenticates while a channel reload is waiting")
		}
	}
}
