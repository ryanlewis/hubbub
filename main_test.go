//go:build unix

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ryanlewis/hubbub/internal/confedit"
	"github.com/ryanlewis/hubbub/internal/config"
	"github.com/ryanlewis/hubbub/internal/notify"
	"github.com/ryanlewis/hubbub/internal/outbox"
)

// hub is one that run has started, on its own ports and in its own folder.
type hub struct {
	t         *testing.T
	dir       string
	base, ops string
	exited    chan error
}

func (h *hub) path(name string) string { return filepath.Join(h.dir, name) }

func (h *hub) write(name, src string) {
	h.t.Helper()
	if err := os.WriteFile(h.path(name), []byte(src), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// configure writes hubbub.toml for two ports that were free a moment ago, and points
// h at them.
func (h *hub) configure(settings string) {
	h.t.Helper()
	var ports [2]int
	for i := range ports {
		l, err := net.Listen("tcp", ":0")
		if err != nil {
			h.t.Fatal(err)
		}
		defer l.Close() // not before both are taken, or they could be the same
		ports[i] = l.Addr().(*net.TCPAddr).Port
	}
	h.base, h.ops = fmt.Sprintf("http://127.0.0.1:%d", ports[0]), fmt.Sprintf("127.0.0.1:%d", ports[1])
	h.write("hubbub.toml", fmt.Sprintf(`
public_port = %d
spool_dir = %q
delivery_log = %q
keys_file = %q
channels_file = %q
%s
[ops]
bind = "127.0.0.1"
port = %d
`, ports[0], h.path("spool"), h.path("delivery.log"), h.path("keys.toml"), h.path("channels.toml"), settings, ports[1]))
}

// start returns once both listeners answer. run cannot be told to pick a port and say
// which, so another program can take one first. run then ends with that error, and
// the next try gets two others.
func (h *hub) start(settings string) {
	h.t.Helper()
	client := &http.Client{Timeout: time.Second} // whoever has the port may not answer
	up := func(url string) bool {
		resp, err := client.Get(url)
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}
	h.exited = make(chan error, 1)
	launch := func() {
		h.configure(settings)
		go func() { h.exited <- run(h.path("hubbub.toml")) }()
	}
	launch()
	for deadline := time.Now().Add(10 * time.Second); !up(h.base+"/health") || !up("http://"+h.ops+"/metrics"); {
		select {
		case err := <-h.exited:
			if !errors.Is(err, syscall.EADDRINUSE) {
				h.t.Fatalf("run = %v", err)
			}
			launch()
		case <-time.After(10 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			h.t.Fatal("the hub never came up")
		}
	}
}

// ends waits for run to return. Something has to have told it to.
func (h *hub) ends() {
	h.t.Helper()
	if err := within(h.t, "the hub to exit", h.exited); err != nil {
		h.t.Errorf("run = %v", err)
	}
}

func within[T any](t *testing.T, what string, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("still waiting for %s", what)
		panic("unreachable")
	}
}

func terminate(t *testing.T) {
	t.Helper()
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
}

// notify sends an alert. The answer has to come long before attempt_timeout.
func (h *hub) notify(key, body string) (int, string) {
	h.t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.base+"/v1/notify", strings.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		h.t.Fatalf("no answer from the hub: %v", err)
	}
	defer resp.Body.Close()
	var answer struct{ Result string }
	_ = json.NewDecoder(resp.Body).Decode(&answer)
	return resp.StatusCode, answer.Result
}

// A stopping hub stays up for as long as its last send takes. Until it is gone
// it has to go on behaving like one: spooling what it is sent, and refusing a
// key that has been taken out of the file.
func TestHubStaysCorrectWhileItDrains(t *testing.T) {
	sending, held := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(held) })
	var sends atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if sends.Add(1) == 1 {
			close(sending)
			<-held
		}
	}))
	defer up.Close()
	defer release() // or a test that fails would wait for the send

	h := &hub{t: t, dir: t.TempDir()}
	const oldKey, newKey = "nh_test_old_0123456789", "nh_test_new_0123456789"
	h.write("keys.toml", "[dev]\nkey = \""+oldKey+"\"\nchannels = [\"ntfy\"]\n")
	h.write("channels.toml", "[ntfy]\ntype = \"ntfy\"\nserver = \""+up.URL+"\"\ntopic = \"t\"\n")

	post := func(key string) (int, string) {
		t.Helper()
		return h.notify(key, `{"title":"t","message":"m"}`)
	}

	h.start("response_window = \"50ms\"\nattempt_timeout = \"20s\"")
	post(oldKey)
	<-sending
	terminate(t)
	time.Sleep(100 * time.Millisecond)

	if code, result := post(oldKey); code != http.StatusAccepted || result != "queued" {
		t.Errorf("an alert sent while draining got %d %q, want 202 queued", code, result)
	}
	h.write("keys.toml", "[dev]\nkey = \""+newKey+"\"\nchannels = [\"ntfy\"]\n")
	for deadline := time.Now().Add(8 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if code, _ := post(oldKey); code == http.StatusUnauthorized {
			break
		}
		if time.Now().After(deadline) {
			t.Error("a key taken out of the file still authenticates while draining")
			break
		}
	}

	release()
	h.ends()
	if n := sends.Load(); n != 1 {
		t.Errorf("%d sends reached the channel, want only the one under way", n)
	}
}

// Without its settings the outbox could not tell a fixed channel from any other
// reload, and would go on waiting for the old one.
func TestOutboxGetsTheWholeChannel(t *testing.T) {
	chs, err := config.ParseChannels([]byte("[on]\ntype = \"exec\"\ncommand = \"/bin/true\"\n[off]\ntype = \"exec\"\nenabled = false\n"), "channels.toml")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]outbox.ChannelRuntime{}
	for _, rt := range runtimes(chs) {
		got[rt.ID] = rt
	}
	on, _ := chs.Get("on")
	want := map[string]outbox.ChannelRuntime{
		"on":  {ID: "on", Enabled: true, Adapter: on.Adapter, Settings: on.Settings},
		"off": {ID: "off"},
	}
	if on.Adapter == nil || on.Settings == [32]byte{} || !maps.Equal(got, want) {
		t.Errorf("the outbox gets %+v, want %+v", got, want)
	}
}

func TestShutdownGraceCoversAnAttempt(t *testing.T) {
	for attempt, want := range map[time.Duration]time.Duration{
		10 * time.Second: 11 * time.Second,
		29 * time.Second: 30 * time.Second,
		time.Minute:      30 * time.Second,
	} {
		if got := shutdownGrace(attempt); got != want {
			t.Errorf("attempt_timeout %v: %v, want %v", attempt, got, want)
		}
	}
}

// What run hands on is easy to lose: a setting that does not arrive takes the zero
// value or a default, and the hub looks fine.
func TestRunGoesByItsConfig(t *testing.T) {
	const key, email = "nh_test_key_0123456789", "ops@example.com"
	arrived, held := make(chan string, 10), make(chan struct{})
	release := sync.OnceFunc(func() { close(held) })
	up := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var n struct{ Title string }
		_ = json.NewDecoder(r.Body).Decode(&n)
		arrived <- n.Title
		if n.Title == "held" {
			<-held
		}
	}))
	defer up.Close()
	defer release()
	pinged := make(chan struct{}, 1)
	deadMan := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		select {
		case pinged <- struct{}{}:
		default:
		}
	}))
	defer deadMan.Close()

	h := &hub{t: t, dir: t.TempDir()}
	h.write("keys.toml", "[dev]\nkey = \""+key+"\"\nchannels = [\"on\", \"paused\"]\n")
	ntfy := "type = \"ntfy\"\nserver = \"" + up.URL + "\"\ntopic = \"t\"\n"
	h.write("channels.toml", "[on]\n"+ntfy+"[paused]\nenabled = false\n"+ntfy)
	// From an earlier run, before the channel was paused.
	now := time.Now()
	left, err := json.Marshal(outbox.Item{Channel: "paused", EnqueuedAt: now,
		Notification: notify.Notification{Title: "left over", Message: "m", RequestID: "r_left", CreatedAt: now}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(h.path("spool/paused"), 0o700); err != nil {
		t.Fatal(err)
	}
	h.write(fmt.Sprintf("spool/paused/1-%020d-r_left.json", now.UnixNano()), string(left))

	const limit = 6
	h.start(fmt.Sprintf(`
rate_cap_per_hour = %d
response_window = "500ms"
attempt_timeout = "1m"
drain_pace = "1ms"
[admin]
auth = "exe-dev"
allowed_emails = [%q]
[heartbeat]
url = %q
interval = "20ms"`, limit, email, deadMan.URL))

	within(t, "a heartbeat", pinged)

	if c, err := net.Dial("tcp", strings.Replace(h.ops, "127.0.0.1", "127.0.0.2", 1)); err == nil {
		c.Close()
		t.Error("the ops listener accepts on an address that is not ops.bind")
	}

	// The message is still there although its channel was off, and the edit reaches the
	// outbox, or nothing would send it.
	_, etag, err := (&confedit.File{Path: h.path("channels.toml")}).Read()
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, h.base+"/admin/channels/paused/toggle", strings.NewReader(url.Values{"etag": {etag}, "enable": {"1"}}.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-ExeDev-Email", email)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("switching the channel on: %d", resp.StatusCode)
	}
	if got := within(t, "the message left in the paused channel", arrived); got != "left over" {
		t.Errorf("%q arrived first", got)
	}

	// Answered while the send is still going on, so the window is over and the attempt
	// is not.
	if code, result := h.notify(key, `{"title":"held","message":"m","channels":["paused"]}`); code != http.StatusAccepted {
		t.Errorf("an alert that takes longer than the window: %d %s, want 202", code, result)
	}
	release()
	// And no window at all would answer every one of these before it was sent.
	delivered := 0
	for range limit - 1 {
		switch code, result := h.notify(key, `{"title":"t","message":"m","channels":["on"]}`); code {
		case http.StatusOK:
			delivered++
		case http.StatusAccepted:
		default:
			t.Errorf("an alert within the cap: %d %s", code, result)
		}
	}
	if delivered == 0 {
		t.Error("no alert was delivered within the window")
	}
	if code, result := h.notify(key, `{"title":"t","message":"m"}`); code != http.StatusTooManyRequests {
		t.Errorf("an alert over the cap: %d %s, want 429", code, result)
	}

	terminate(t)
	h.ends()
}

// Starting anyway would leave a channel that fails every send, in a hub that looks well.
func TestRunRefusesToStartWithoutASpool(t *testing.T) {
	h := &hub{t: t, dir: t.TempDir()}
	h.configure("")
	h.write("keys.toml", "")
	h.write("channels.toml", "[on]\ntype = \"ntfy\"\ntopic = \"t\"\n")
	h.write("spool", "a file where the folder should be")
	exited := make(chan error, 1)
	go func() { exited <- run(h.path("hubbub.toml")) }()
	if err := within(t, "run to refuse", exited); err == nil || !strings.HasPrefix(err.Error(), "outbox: ") {
		t.Errorf("run = %v, want an error about the outbox", err)
	}
}

func TestDashboardGoesByTheConfig(t *testing.T) {
	const keys, channels = "[dev]\nkey = \"nh_test_key_0123456789\"\nchannels = []\n", "[on]\ntype = \"ntfy\"\ntopic = \"t\"\n"
	for _, allow := range []bool{false, true} {
		admin, err := buildAdmin(&config.Config{KeysFile: "k", ChannelsFile: "c", Admin: &config.AdminConfig{
			Auth: "exe-dev", AllowedEmails: []string{"ops@example.com"}, AllowExecChannels: allow}})
		if err != nil {
			t.Fatal(err)
		}
		if admin.AllowExec != allow {
			t.Errorf("allow_exec_channels = %v, but the dashboard has %v", allow, admin.AllowExec)
		}
		// Each file takes its own kind of content and not the other's.
		for _, f := range []struct {
			file          *confedit.File
			path          string
			loads, broken string
		}{{admin.Keys, "k", keys, channels}, {admin.Channels, "c", channels, keys}} {
			if err := f.file.Validate([]byte(f.loads), f.path); err != nil || f.file.Path != f.path {
				t.Errorf("%s (%s): %v", f.path, f.file.Path, err)
			}
			if f.file.Validate([]byte(f.broken), f.path) == nil {
				t.Errorf("%s: accepted an edit that the hub cannot load", f.path)
			}
		}
	}
}
