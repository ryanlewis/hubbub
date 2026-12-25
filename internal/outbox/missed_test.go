package outbox

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ryanlewis/hubbub/internal/adapter"
	"github.com/ryanlewis/hubbub/internal/notify"
)

// partAdapter delivers, but not to these targets. Each reason is the server's.
type partAdapter struct {
	fakeAdapter
	missed [][2]string
	takes  time.Duration
}

func (p *partAdapter) Send(ctx context.Context, n notify.Notification) error {
	if err := p.fakeAdapter.Send(ctx, n); err != nil {
		return err
	}
	time.Sleep(p.takes)
	for _, m := range p.missed {
		adapter.Missed(ctx, m[0], m[1])
	}
	return nil
}

func logged(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func wantPartial(t *testing.T, e *Engine, want map[string]int) {
	t.Helper()
	got := map[string]int{}
	for line := range strings.Lines(e.metrics.Render()) {
		var n int
		if name, value, ok := strings.Cut(line, "\"} "); ok && strings.HasPrefix(name, "notify_partial_deliveries_total{channel=\"") {
			fmt.Sscan(value, &n)
			got[strings.TrimPrefix(name, "notify_partial_deliveries_total{channel=\"")] = n
		}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("partial deliveries = %v, want %v", got, want)
	}
}

func TestPartialDeliveryIsCountedAndLogged(t *testing.T) {
	buf := logged(t)
	synctest.Test(t, func(t *testing.T) {
		a := &partAdapter{missed: [][2]string{{"one@b.test", "550 no such user"}, {"two@b.test", "452 full\nfor now"}}}
		e, reg, dir := directHub(t, a, nil)
		wantPartial(t, e, map[string]int{"ch": 0})
		if strings.Contains(buf.String(), "level=WARN") {
			t.Fatalf("warned before anything was sent:\n%s", buf)
		}

		enqueueOn(t, e, "r_1")
		time.Sleep(time.Minute)
		wantOutcomes(t, dir, "r_1", "ok")
		wantPartial(t, e, map[string]int{"ch": 1}) // one mail, two addresses
		if got := sendDirect(t, e, reg, "d_1", time.Second)(); got != "ok" {
			t.Errorf("direct send ended %q, want ok", got)
		}
		wantPartial(t, e, map[string]int{"ch": 2})
		for _, id := range []string{"r_1", "d_1"} {
			for _, target := range []string{"one@b.test", "two@b.test"} {
				n := 0
				for line := range strings.Lines(buf.String()) {
					if strings.Contains(line, "level=WARN") && strings.Contains(line, "channel=ch") && strings.Contains(line, id) && strings.Contains(line, target) {
						n++
					}
				}
				if n != 1 {
					t.Errorf("%d warnings for %s and %s, want 1:\n%s", n, id, target, buf)
				}
			}
		}
		if !strings.Contains(buf.String(), `target=two@b.test reason="452 full for now"`) {
			t.Errorf("the reason is not as the server gave it, on one line:\n%s", buf)
		}
		e.Shutdown(time.Minute)
	})
}

// Its caller has been told that the outcome is not known. The refusal is no less
// worth knowing.
func TestPartialDirectSendAfterItsWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &partAdapter{missed: [][2]string{{"one@b.test", "550 no"}}, takes: 5 * time.Second}
		e, reg, _ := directHub(t, a, nil)
		if got := sendDirect(t, e, reg, "d_1", time.Second)(); got != directCutOff {
			t.Errorf("ended %q, want %q", got, directCutOff)
		}
		time.Sleep(time.Minute)
		wantPartial(t, e, map[string]int{"ch": 1})
		e.Shutdown(time.Minute)
	})
}

func TestPartialCounterOverReloads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &partAdapter{missed: [][2]string{{"one@b.test", "550 no"}}}
		e, _, _ := directHub(t, a, nil)
		enqueueOn(t, e, "r_1")
		time.Sleep(time.Minute)

		ch, off := ChannelRuntime{ID: "ch", Enabled: true, Adapter: a}, ChannelRuntime{ID: "off"}
		set(t, e, ch, off)
		wantPartial(t, e, map[string]int{"ch": 1, "off": 0})
		ch.Settings[0]++
		set(t, e, ch, off)
		set(t, e, ChannelRuntime{ID: "ch"}, off)
		wantPartial(t, e, map[string]int{"ch": 1, "off": 0})
		set(t, e, off) // like the other counters, a removed channel's stays until a restart
		wantPartial(t, e, map[string]int{"ch": 1, "off": 0})
		e.Shutdown(time.Minute)
	})
}

// The reason is a stranger's text on the operator's terminal.
func TestMissedReasonIsOneCleanLine(t *testing.T) {
	for name, tc := range map[string]struct{ reason, want string }{
		"two lines":     {"550 no\nmailbox here", "550 no mailbox here"},
		"forged line":   {"550 no\r\ntime=now level=ERROR msg=gone", "550 no  time=now level=ERROR msg=gone"},
		"escape codes":  {"550 \x1b[2Jcleared\x00\u0085", "550  [2Jcleared  "},
		"invalid UTF-8": {"550 \xff\xfe no", "550 \ufffd no"},
		"long":          {"550 " + strings.Repeat("é", 3000), "550 " + strings.Repeat("é", 96) + "…"},
	} {
		t.Run(name, func(t *testing.T) {
			got := oneLine(tc.reason)
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
			if len(got) > 200 {
				t.Errorf("%d bytes", len(got))
			}
		})
	}
}
