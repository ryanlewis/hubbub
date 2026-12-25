package dlog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// change is one state a delivery was in, which is what a poller has to be told of.
type change struct {
	id, outcome string
	settled     time.Time
}

// poller follows the documented recipe: since is the newest of ts and settledAt in
// the answers so far.
type poller struct {
	since time.Time
	told  map[change]int
}

func (p *poller) poll(t *testing.T, l *Logger) {
	t.Helper()
	page, err := l.Recent(Query{Since: p.since})
	if err != nil {
		t.Fatal(err)
	}
	if p.told == nil {
		p.told = map[change]int{}
	}
	for _, d := range page.Deliveries {
		p.told[change{d.RequestID, d.Outcome, d.Settled}]++
		if d.Changed().After(p.since) {
			p.since = d.Changed()
		}
	}
}

// toldOnce checks that the poller was given every delivery as it ended up, once.
func (p *poller) toldOnce(t *testing.T, l *Logger, want int) {
	t.Helper()
	if missed, repeated := p.count(t, l, want); missed > 0 || repeated > 0 {
		t.Errorf("of %d deliveries the poller never heard of %d, and heard more than once of %d", want, missed, repeated)
	}
}

// toldAll is toldOnce for when a delivery may be given more than once.
func (p *poller) toldAll(t *testing.T, l *Logger, want int) {
	t.Helper()
	if missed, _ := p.count(t, l, want); missed > 0 {
		t.Errorf("of %d deliveries the poller never heard of %d", want, missed)
	}
}

func (p *poller) count(t *testing.T, l *Logger, want int) (missed, repeated int) {
	t.Helper()
	page, err := l.Recent(Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Deliveries) != want {
		t.Errorf("the log holds %d deliveries, want %d", len(page.Deliveries), want)
	}
	for _, d := range page.Deliveries {
		switch n := p.told[change{d.RequestID, d.Outcome, d.Settled}]; {
		case n == 0:
			missed++
		case n > 1:
			repeated++
		}
	}
	return missed, repeated
}

// times reads the time of every line in the file, in file order.
func times(t *testing.T, l *Logger) []time.Time {
	t.Helper()
	st, err := l.f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, st.Size())
	if _, err := l.f.ReadAt(data, 0); err != nil {
		t.Fatal(err)
	}
	var out []time.Time
	for line := range strings.Lines(string(data)) {
		var r Record
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		out = append(out, r.Time)
	}
	return out
}

func unstamped(id, outcome string) Record {
	return Record{Kind: "request", RequestID: id, Channels: map[string]string{"ntfy": outcome}}
}

func TestLinesAreInOrderOfTime(t *testing.T) {
	l := openTestLog(t)
	var wg sync.WaitGroup
	for w := range 16 {
		wg.Go(func() {
			for i := range 100 {
				l.Append(unstamped(fmt.Sprint(w, "-", i), "ok"))
			}
		})
	}
	wg.Wait()
	early := 0
	got := times(t, l)
	for i := 1; i < len(got); i++ {
		if got[i].Before(got[i-1]) {
			early++
		}
	}
	if early > 0 {
		t.Errorf("%d of %d lines are earlier than the line before them", early, len(got))
	}
}

func TestAPollerMissesNothing(t *testing.T) {
	const writers, each = 8, 60
	l := openTestLog(t)
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for i := range each {
				id := fmt.Sprint(w, "-", i)
				settle := Record{Kind: "terminal", RequestID: id, Channel: "ntfy", Outcome: "ok"}
				switch i % 4 {
				case 0: // settled later
					l.Append(unstamped(id, "queued"))
					time.Sleep(time.Millisecond)
					l.Append(settle)
				case 1: // settled just before its request is logged
					l.Append(settle)
					l.Append(unstamped(id, "queued"))
				default:
					l.Append(unstamped(id, "ok"))
				}
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	var p poller
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		p.poll(t, l)
	}
	p.toldOnce(t, l, writers*each)
}

// The ceiling is what keeps a poll of a log with next to no deliveries cheap, and
// what decides how far back one is still found.
func TestAPollReadsTheLast32MB(t *testing.T) {
	l := openTestLog(t)
	l.Append(sent("r_above"))
	st, err := l.f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	l.Append(sent("r_within"))
	// The rest is a hole, which reads as one long line that is no record.
	if err := os.Truncate(l.f.(*os.File).Name(), st.Size()+32<<20); err != nil {
		t.Fatal(err)
	}
	wantIDs(t, l, "r_within")
}

// Each line here falls in the millisecond of the one before, and is read before the
// next is written.
func TestAPollerIsToldOfALineInTheSameMillisecond(t *testing.T) {
	l := openTestLog(t)
	// A clock that stands still, as far as the log can tell.
	l.last = time.Now().UTC().Add(maxHold / 2)
	var p poller
	for i := range 20 {
		l.Append(unstamped(fmt.Sprint("r_", i), "ok"))
		p.poll(t, l)
		p.poll(t, l)
	}
	p.toldOnce(t, l, 20)
}

// In a synctest bubble the clock stands still unless something sleeps, so a last line
// that is d ahead is a clock that was set back by exactly d.
func TestAClockSetBack(t *testing.T) {
	for _, tc := range []struct {
		name  string
		steps []time.Duration
		held  []bool
	}{
		{"half a minute", []time.Duration{30 * time.Second}, []bool{true}},
		{"the limit", []time.Duration{time.Minute}, []bool{true}},
		{"just past the limit", []time.Duration{time.Minute + 1}, []bool{false}},
		{"an hour", []time.Duration{time.Hour}, []bool{false}},
		{"ten years", []time.Duration{10 * 365 * 24 * time.Hour}, []bool{false}},
		{"small steps that add up, twice", slices.Repeat([]time.Duration{25 * time.Second}, 6),
			[]bool{true, true, false, true, true, false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				warned := captureLog(t)
				l := openTestLog(t)
				l.last, l.read = time.Now().UTC(), false
				var want []time.Time
				followed := 0
				for i, step := range tc.steps {
					l.last = l.last.Add(step)
					stamped := l.last
					if !tc.held[i] {
						stamped = time.Now()
						followed++
					}
					for range 3 {
						l.Append(unstamped("r_1", "ok"))
						want = append(want, stamped)
					}
				}
				if got := times(t, l); !slices.EqualFunc(got, want, time.Time.Equal) {
					t.Errorf("the lines are stamped %v, want %v", got, want)
				}
				if got := strings.Count(warned.String(), "clock set back"); got != followed {
					t.Errorf("%d warnings, want one each time the log follows the clock, %d:\n%s", got, followed, warned)
				}
				// Once the clock has caught up it counts again.
				time.Sleep(2 * time.Minute)
				l.Append(unstamped("r_2", "ok"))
				if !l.last.Equal(time.Now()) {
					t.Errorf("stamped %v, want the time now, %v", l.last, time.Now())
				}
			})
		})
	}
}

// The clock goes back while a line waits for the next millisecond. The wait is no longer
// for that, and the step counts like any other.
func TestAClockSetBackDuringTheWait(t *testing.T) {
	for _, step := range []time.Duration{30 * time.Second, time.Hour} {
		t.Run(step.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				warned := captureLog(t)
				l := openTestLog(t)
				start := time.Now().UTC()
				l.last, l.read = start, true
				calls := 0
				got := l.stamp(func() time.Time {
					if calls++; calls == 1 {
						return time.Now()
					}
					return time.Now().Add(-step)
				})
				l.wrote(got)
				if took := time.Since(start); took != time.Millisecond {
					t.Errorf("waited %v, want a millisecond", took)
				}
				want, warnings := start.Add(time.Millisecond), 0
				if step > maxHold {
					want, warnings = want.Add(-step), 1
				}
				if !got.Equal(want) || !l.last.Equal(want) {
					t.Errorf("stamped %v and kept %v, want %v", got, l.last, want)
				}
				if n := strings.Count(warned.String(), "clock set back"); n != warnings {
					t.Errorf("%d warnings, want %d:\n%s", n, warnings, warned)
				}
			})
		})
	}
}

// An operator who puts the clock right and restarts hears of it then, not when the next
// notification comes in, and once.
func TestOpenWarnsOfALogAheadOfTheClock(t *testing.T) {
	for _, ahead := range []time.Duration{-time.Hour, maxHold, maxHold + 1, time.Hour} {
		t.Run(ahead.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := openTestLog(t)
				l.Append(Record{Time: time.Now().Add(ahead), Kind: "read"})
				warned := captureLog(t)
				l = reopened(t, l)
				want := 0
				if ahead > maxHold {
					want = 1
				}
				if got := strings.Count(warned.String(), "rotate the log"); got != want {
					t.Errorf("%d warnings on opening, want %d:\n%s", got, want, warned)
				}
				l.Append(unstamped("r_1", "ok"))
				if got := strings.Count(warned.String(), "rotate the log"); got != want {
					t.Errorf("%d warnings after a line, want %d:\n%s", got, want, warned)
				}
			})
		})
	}
}

// A clock with a monotonic reading would never be seen to go back.
func TestTheLastTimeIsWallClockOnly(t *testing.T) {
	l := openTestLog(t)
	l.Append(unstamped("r_1", "ok"))
	if l.last != l.last.Round(0) {
		t.Error("the last time has a monotonic reading")
	}
}

// Enough polls to pass maxHold, were each to put the log a millisecond ahead.
func TestAReaderDoesNotCarryTheLogAheadOfTheClock(t *testing.T) {
	const polls = 70_000
	for _, behind := range []time.Duration{0, 30 * time.Second, maxHold} {
		t.Run(behind.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				warned := captureLog(t)
				l := openTestLog(t)
				l.last = time.Now().UTC().Add(behind)
				before, began := l.last, time.Now()
				for range polls {
					if _, _, _, err := l.tail(1); err != nil {
						t.Fatal(err)
					}
					l.Append(unstamped("r_1", "ok"))
					if ms := l.last.Truncate(time.Millisecond); !ms.After(before) {
						t.Fatalf("stamped %v after a read of %v", ms, before)
					} else {
						before = ms
					}
					if ahead := l.last.Sub(time.Now()); ahead > behind {
						t.Fatalf("the log is %v ahead of the clock, want no more than %v", ahead, behind)
					}
				}
				if took := time.Since(began); took > polls*time.Millisecond {
					t.Errorf("%d lines waited %v, want a millisecond each at most", polls, took)
				}
				// Without a read in between, a burst waits for nothing.
				start := time.Now()
				for range 100 {
					l.Append(unstamped("r_2", "ok"))
				}
				if took := time.Since(start); took != 0 {
					t.Errorf("a burst waited %v", took)
				}
				if warned.Len() > 0 {
					t.Errorf("warned of a clock that was not set back:\n%s", warned)
				}
			})
		})
	}
}

// The clock goes back by an hour while the poller holds a time from before. Whether
// hubbub was restarted meanwhile must make no difference, nor whether the clock has
// passed that time again by the next poll.
func TestAPollerIsToldOfWhatIsLoggedAfterTheClockWentBack(t *testing.T) {
	for _, tc := range []struct {
		name    string
		restart bool
		wait    time.Duration
	}{
		{"running", false, 5 * time.Minute},
		{"restarted", true, 5 * time.Minute},
		{"running, late poll", false, 2 * time.Hour},
		{"restarted, late poll", true, 2 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				captureLog(t)
				l := openTestLog(t)
				l.last = time.Now().UTC().Add(time.Hour)
				l.Append(Record{Time: l.last, Kind: "request", RequestID: "r_before", Channels: map[string]string{"ntfy": "queued"}})
				var p poller
				p.poll(t, l)
				reopen := func() {
					if tc.restart {
						l = reopened(t, l)
					}
				}
				reopen()
				l.Append(Record{Kind: "terminal", RequestID: "r_before", Channel: "ntfy", Outcome: "failed: expired"})
				l.Append(unstamped("r_1", "ok"))
				reopen()
				l.Append(unstamped("r_2", "ok"))
				time.Sleep(tc.wait)
				p.poll(t, l)
				l.Append(unstamped("r_3", "ok"))
				p.poll(t, l)
				p.toldAll(t, l, 4)

				// Rows come back until there is one with a later time than before.
				time.Sleep(time.Hour)
				l.Append(unstamped("r_4", "ok"))
				p.poll(t, l)
				p.told = nil
				p.poll(t, l)
				if len(p.told) > 0 {
					t.Errorf("with the clock past the old time, the poller is still given %v", p.told)
				}
			})
		})
	}
}

// Only a line that is in the file moves the last time. One that is not would hide the
// step from whoever reads the file, or half of it.
func TestAFailedWriteDoesNotHideTheStep(t *testing.T) {
	for _, tc := range []struct {
		name           string
		keep           int
		rows, warnings int
	}{
		{"nothing written", 0, 2, 0},
		{"cut short", -2, 2, 0},
		{"all but the newline", -1, 3, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				warned := captureLog(t)
				l, disk := openBadDisk(t, filepath.Join(t.TempDir(), "delivery.log"))
				l.last = time.Now().UTC().Add(65 * time.Second)
				l.Append(Record{Time: l.last, Kind: "request", RequestID: "r_before", Channels: map[string]string{"ntfy": "ok"}})
				var p poller
				p.poll(t, l)
				for range 3 {
					disk.keep = &tc.keep
					l.Append(unstamped("r_failed", "ok"))
				}
				// The clock is now less than a minute behind.
				time.Sleep(10 * time.Second)
				l.Append(unstamped("r_after", "ok"))
				p.poll(t, l)
				p.toldAll(t, l, tc.rows)
				if n := strings.Count(warned.String(), "clock set back"); n != tc.warnings {
					t.Errorf("%d warnings, want %d:\n%s", n, tc.warnings, warned)
				}
			})
		})
	}
}

// Nor does opening the log.
func TestOpenDoesNotHideTheStep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		captureLog(t)
		l := openTestLog(t)
		l.Append(Record{Time: time.Now().Add(65 * time.Second), Kind: "request", RequestID: "r_before", Channels: map[string]string{"ntfy": "ok"}})
		var p poller
		p.poll(t, l)
		l = reopened(t, l)
		time.Sleep(10 * time.Second)
		l.Append(unstamped("r_after", "ok"))
		p.poll(t, l)
		p.toldAll(t, l, 2)
	})
}

// Every kind of line that can change a delivery does so after the clock went back too,
// here twice, the second time from an earlier time than the first.
func TestWhateverChangesAfterTheClockWentBackCounts(t *testing.T) {
	l := openTestLog(t)
	add := func(min int, kind, id string) {
		r := Record{Time: at(0).Add(time.Duration(min) * time.Minute), Kind: kind, RequestID: id}
		if kind == "terminal" {
			r.Channel, r.Outcome = "ntfy", "ok"
		} else {
			r.Title, r.Channels = id, map[string]string{"ntfy": "queued"}
		}
		l.Append(r)
	}
	add(58, "request", "r_old")
	add(59, "request", "r_settled")
	add(60, "terminal", "r_merged")
	since := at(0).Add(time.Hour)

	add(30, "terminal", "r_settled")
	add(31, "terminal", "r_alone")
	add(32, "request", "r_new")
	add(10, "request", "r_merged")
	add(11, "request", "r_newer")

	page, err := l.Recent(Query{Since: since})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, d := range page.Deliveries {
		got = append(got, d.RequestID)
	}
	slices.Sort(got)
	if want := []string{"r_alone", "r_merged", "r_new", "r_newer", "r_settled"}; !slices.Equal(got, want) {
		t.Errorf("since %v the log has changes to %q, want %q", since, got, want)
	}
}

// Lines a few seconds out of order, as hubbub used to write them, and a record without
// a time are not the clock going back.
func TestOnlyAClockSetBackMakesRowsComeBack(t *testing.T) {
	l := openTestLog(t)
	for i, sec := range []int{10, 8, 9} {
		r := unstamped(fmt.Sprint("r_", i), "ok")
		r.Time = at(sec)
		l.Append(r)
		if _, err := l.f.Write([]byte("{}\n")); err != nil {
			t.Fatal(err)
		}
	}
	var p poller
	p.poll(t, l)
	p.poll(t, l)
	p.toldOnce(t, l, 3)
}

// A restart does not make the log forget its last time.
func TestTheLastTimeSurvivesARestart(t *testing.T) {
	for _, tail := range []string{"", "{\"ts\":\"2026-08-08T09", "\n\nnot a record\n"} {
		synctest.Test(t, func(t *testing.T) {
			l := openTestLog(t)
			last := time.Now().UTC().Add(maxHold)
			l.Append(Record{Time: last.Add(-time.Second), Kind: "auth_fail"})
			l.Append(Record{Time: last, Kind: "read"})
			if _, err := l.f.Write([]byte(tail)); err != nil {
				t.Fatal(err)
			}
			l = reopened(t, l)
			l.Append(unstamped("r_1", "ok"))
			// It may have been read before the restart.
			if want := last.Add(time.Millisecond); !l.last.Equal(want) {
				t.Errorf("after %q stamped %v, want %v", tail, l.last, want)
			}
		})
	}
}

func reopened(t *testing.T, l *Logger) *Logger {
	t.Helper()
	path := l.f.(*os.File).Name()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

// captureLog collects the service log.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func TestARecordKeepsItsOwnTime(t *testing.T) {
	l := openTestLog(t)
	l.Append(unstamped("r_1", "ok"))
	l.Append(sent("r_2"))
	if got := times(t, l)[1]; !got.Equal(at(1)) {
		t.Errorf("stamped %v, want the record's own time %v", got, at(1))
	}
}
