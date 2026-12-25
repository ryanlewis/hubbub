//go:build unix

package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ryanlewis/hubbub/internal/config"
	"github.com/ryanlewis/hubbub/internal/outbox"
)

// A stopping hub stays up for as long as its last send takes. Until it is gone
// it has to go on behaving like one: spooling what it is sent, and refusing a
// key that has been taken out of the file.
func TestHubStaysCorrectWhileItDrains(t *testing.T) {
	sending, release := make(chan struct{}), make(chan struct{})
	var sends atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if sends.Add(1) == 1 {
			close(sending)
			<-release
		}
	}))
	defer up.Close()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()

	dir := t.TempDir()
	write := func(name, src string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const oldKey, newKey = "nh_test_old_0123456789", "nh_test_new_0123456789"
	write("hubbub.toml", fmt.Sprintf(`
public_port = %d
response_window = "50ms"
attempt_timeout = "20s"
spool_dir = %q
delivery_log = %q
keys_file = %q
channels_file = %q
`, port, filepath.Join(dir, "spool"), filepath.Join(dir, "delivery.log"), filepath.Join(dir, "keys.toml"), filepath.Join(dir, "channels.toml")))
	write("keys.toml", "[dev]\nkey = \""+oldKey+"\"\nchannels = [\"ntfy\"]\n")
	write("channels.toml", "[ntfy]\ntype = \"ntfy\"\nserver = \""+up.URL+"\"\ntopic = \"t\"\n")

	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	post := func(key string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, base+"/v1/notify", strings.NewReader(`{"title":"t","message":"m"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("the hub stopped answering: %v", err)
		}
		defer resp.Body.Close()
		var body struct{ Result string }
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return resp.StatusCode, body.Result
	}

	exited := make(chan error, 1)
	go func() { exited <- run(filepath.Join(dir, "hubbub.toml")) }()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if resp, err := http.Get(base + "/health"); err == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the hub never came up")
		}
	}
	post(oldKey)
	<-sending
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)

	if code, result := post(oldKey); code != http.StatusAccepted || result != "queued" {
		t.Errorf("an alert sent while draining got %d %q, want 202 queued", code, result)
	}
	write("keys.toml", "[dev]\nkey = \""+newKey+"\"\nchannels = [\"ntfy\"]\n")
	for deadline := time.Now().Add(8 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if code, _ := post(oldKey); code == http.StatusUnauthorized {
			break
		}
		if time.Now().After(deadline) {
			t.Error("a key taken out of the file still authenticates while draining")
			break
		}
	}

	close(release)
	select {
	case err := <-exited:
		if err != nil {
			t.Errorf("run = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the hub never exited")
	}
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
