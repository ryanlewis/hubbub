package dlog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// badDisk is a log file whose next write can be cut short.
type badDisk struct {
	*os.File
	// keep is how many bytes of the next write land, less than zero counting from
	// the end of it. nil writes all of them.
	keep     *int
	noLook   bool   // neither Stat nor ReadAt work, as after an I/O error
	noRead   bool   // only ReadAt does not
	atRead   func() // runs once, between the two
	atWrite  func() // runs once, between the look at the file and the write
	lastKept int    // of the write before
	lastSize int
}

func (d *badDisk) Write(p []byte) (int, error) {
	if f := d.atWrite; f != nil {
		d.atWrite = nil
		f()
	}
	n := len(p)
	if d.keep != nil {
		if n = *d.keep; n < 0 {
			n += len(p)
		}
		n = max(0, min(n, len(p)))
		d.keep = nil
	}
	d.lastKept, d.lastSize = n, len(p)
	if n == len(p) {
		return d.File.Write(p)
	}
	if n > 0 {
		if m, err := d.File.Write(p[:n]); err != nil {
			return m, err
		}
	}
	return n, syscall.ENOSPC
}

func (d *badDisk) Stat() (os.FileInfo, error) {
	if d.noLook {
		return nil, syscall.EIO
	}
	return d.File.Stat()
}

func (d *badDisk) ReadAt(p []byte, off int64) (int, error) {
	if f := d.atRead; f != nil {
		d.atRead = nil
		f()
	}
	if d.noRead {
		return 0, syscall.EIO
	}
	return d.File.ReadAt(p, off)
}

func openBadDisk(t *testing.T, path string) (*Logger, *badDisk) {
	t.Helper()
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	d := &badDisk{File: l.f.(*os.File)}
	l.f = d
	t.Cleanup(func() { l.Close() })
	return l, d
}

func sent(id string) Record {
	return Record{Time: at(1), Kind: "request", RequestID: id, CallerID: "cron", Title: id, Channels: map[string]string{"ntfy": "ok"}}
}

// requestIDs reads the log back, oldest first.
func requestIDs(t *testing.T, l *Logger) []string {
	t.Helper()
	page, err := l.Recent(Query{})
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, d := range slices.Backward(page.Deliveries) {
		ids = append(ids, d.RequestID)
	}
	return ids
}

func wantIDs(t *testing.T, l *Logger, want ...string) {
	t.Helper()
	if got := requestIDs(t, l); !slices.Equal(got, want) {
		t.Errorf("the log holds %q, want %q", got, want)
	}
}

func TestATornLineCostsOnlyItself(t *testing.T) {
	for name, tc := range map[string]struct {
		keep []int // one failed write each
		want []string
	}{
		"nothing written":                {[]int{0}, []string{"r_before", "r_after", "r_last"}},
		"a part written":                 {[]int{20}, []string{"r_before", "r_after", "r_last"}},
		"all but the newline":            {[]int{-1}, []string{"r_before", "r_torn0", "r_after", "r_last"}},
		"part, then nothing":             {[]int{20, 0}, []string{"r_before", "r_after", "r_last"}},
		"part, then only a newline":      {[]int{20, 1}, []string{"r_before", "r_after", "r_last"}},
		"part, then a newline and part":  {[]int{20, 30}, []string{"r_before", "r_after", "r_last"}},
		"part, then all but the newline": {[]int{20, -1}, []string{"r_before", "r_torn1", "r_after", "r_last"}},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "delivery.log")
			l, d := openBadDisk(t, path)
			l.Append(sent("r_before"))
			for i, keep := range tc.keep {
				d.keep = &keep
				l.Append(sent(fmt.Sprintf("r_torn%d", i)))
			}
			l.Append(sent("r_after"))
			l.Append(sent("r_last"))
			wantIDs(t, l, tc.want...)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(data, []byte("\n\n")) || data[0] == '\n' {
				t.Errorf("a blank line in the log:\n%s", data)
			}
		})
	}
}

// What a full disk or a crash cut short is still there after a restart.
func TestOpenAfterATornLine(t *testing.T) {
	whole, err := json.Marshal(sent("r_whole"))
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		before string
		want   []string
		blank  bool
	}{
		"no file yet":              {"", []string{"r_after"}, false},
		"a torn line":              {string(whole) + "\n" + `{"ts":"2026-`, []string{"r_whole", "r_after"}, false},
		"only a torn line":         {`{"ts":"2026-`, []string{"r_after"}, false},
		"a line without a newline": {string(whole), []string{"r_whole", "r_after"}, false},
		"nothing wrong":            {string(whole) + "\n", []string{"r_whole", "r_after"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "delivery.log")
			if err := os.WriteFile(path, []byte(tc.before), 0o600); err != nil {
				t.Fatal(err)
			}
			l, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			l.Append(sent("r_after"))
			wantIDs(t, l, tc.want...)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if data[0] == '\n' || bytes.Contains(data, []byte("\n\n")) {
				t.Errorf("a blank line in the log:\n%s", data)
			}
		})
	}
}

func TestATornLineAndRotation(t *testing.T) {
	part := 20
	t.Run("copied and truncated", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "delivery.log")
		l, d := openBadDisk(t, path)
		d.keep = &part
		l.Append(sent("r_torn"))
		if err := os.Truncate(path, 0); err != nil {
			t.Fatal(err)
		}
		l.Append(sent("r_after"))
		wantIDs(t, l, "r_after")
		if data, err := os.ReadFile(path); err != nil || data[0] != '{' {
			t.Errorf("the new log starts with %q (%v)", data, err)
		}
	})
	t.Run("truncated while a line is written", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "delivery.log")
		l, d := openBadDisk(t, path)
		d.keep = &part
		l.Append(sent("r_torn"))
		d.atWrite = func() { os.Truncate(path, 0) }
		l.Append(sent("r_1"))
		l.Append(sent("r_2"))
		wantIDs(t, l, "r_1", "r_2")
	})
	t.Run("truncated while it is looked at", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "delivery.log")
		l, d := openBadDisk(t, path)
		l.Append(sent("r_1"))
		d.atRead = func() { os.Truncate(path, 0) }
		l.Append(sent("r_2"))
		if data, err := os.ReadFile(path); err != nil || data[0] != '{' {
			t.Errorf("the new log starts with %q (%v)", data, err)
		}
	})
	t.Run("renamed", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "delivery.log")
		l, d := openBadDisk(t, path)
		d.keep = &part
		l.Append(sent("r_torn"))
		if err := os.Rename(path, path+".1"); err != nil {
			t.Fatal(err)
		}
		l.Append(sent("r_after"))
		wantIDs(t, l, "r_after") // the descriptor stays with the renamed file
	})
}

// If it cannot be told how the file ends, a blank line is the cheaper mistake.
func TestALineIsKeptApartWhenTheFileCannotBeLookedAt(t *testing.T) {
	l, d := openBadDisk(t, filepath.Join(t.TempDir(), "delivery.log"))
	part := 20
	d.keep = &part
	l.Append(sent("r_torn"))
	d.noLook = true
	l.Append(sent("r_after"))
	d.noLook, d.noRead = false, true
	d.keep = &part
	l.Append(sent("r_torn"))
	l.Append(sent("r_last"))
	d.noRead = false
	wantIDs(t, l, "r_after", "r_last")
}

func TestAppendingAtOnceOnABadDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "delivery.log")
	l, d := openBadDisk(t, path)
	l.f = &unsteady{badDisk: d, rnd: rand.New(rand.NewPCG(1, 2))}
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 200 {
				l.Append(sent(fmt.Sprintf("r_%d_%03d", g, i)))
			}
		})
	}
	wg.Wait()
	got := requestIDs(t, l)
	if want := l.f.(*unsteady).whole; !slices.Equal(got, want) {
		t.Errorf("%d records read back, want the %d that were written whole, in order", len(got), len(want))
	}
	last := map[string]string{}
	for _, id := range got {
		if g := id[:3]; id <= last[g] {
			t.Errorf("%s read back after %s", id, last[g])
		} else {
			last[g] = id
		}
	}
}

// unsteady cuts writes at random and keeps the ids of the records that landed.
type unsteady struct {
	*badDisk
	rnd   *rand.Rand
	whole []string
}

func (u *unsteady) Write(p []byte) (int, error) {
	if u.rnd.IntN(3) == 0 {
		n := u.rnd.IntN(len(p) + 1)
		u.keep = &n
	}
	n, err := u.badDisk.Write(p)
	if n >= len(p)-1 {
		var r Record
		if err := json.Unmarshal(p, &r); err != nil {
			panic(err)
		}
		u.whole = append(u.whole, r.RequestID)
	}
	return n, err
}

// plainRead is what Recent has to agree with: every line of the file from the byte
// given on, put together the obvious way. Newest first.
func plainRead(data []byte, from int, q Query) []Delivery {
	if from = max(from, 0); from > 0 && data[from-1] != '\n' {
		i := bytes.IndexByte(data[from:], '\n')
		if i < 0 {
			return nil
		}
		from += i + 1
	}
	settled := map[string]Record{}
	accepted := map[string]bool{}
	var records []Record
	for line := range bytes.Lines(data[from:]) {
		var r Record
		if json.Unmarshal(line, &r) != nil {
			continue
		}
		records = append(records, r)
		switch r.Kind {
		case "terminal":
			settled[r.RequestID+" "+r.Channel] = r
		case "request":
			accepted[r.RequestID] = true
		}
	}
	var out []Delivery
	for _, r := range records {
		switch {
		case r.Kind == "request":
			chs := []string{}
			for ch := range r.Channels {
				chs = append(chs, ch)
			}
			slices.Sort(chs)
			slices.Reverse(chs)
			for _, ch := range chs {
				d := Delivery{Time: r.Time, RequestID: r.RequestID, CallerID: r.CallerID, Channel: ch, Title: r.Title, Outcome: r.Channels[ch]}
				if s, ok := settled[r.RequestID+" "+ch]; ok {
					d.Outcome, d.Settled = s.Outcome, s.Time
				}
				out = append(out, d)
			}
		case r.Kind == "terminal" && !accepted[r.RequestID]:
			out = append(out, Delivery{Time: r.Time, RequestID: r.RequestID, CallerID: r.CallerID, Channel: r.Channel, Outcome: r.Outcome})
		}
	}
	out = slices.DeleteFunc(out, func(d Delivery) bool {
		return q.Channel != "" && d.Channel != q.Channel || !q.Since.IsZero() && !d.Changed().After(q.Since)
	})
	slices.Reverse(out)
	slices.SortStableFunc(out, func(a, b Delivery) int { return b.Time.Compare(a.Time) })
	return out
}

// TestLogReadsBackWhatWasWritten runs a log through bad writes, restarts and
// rotations. HUBBUB_DLOG_RUNS and HUBBUB_DLOG_SEED make it longer.
func TestLogReadsBackWhatWasWritten(t *testing.T) {
	runs, seed := 150, uint64(1)
	fmt.Sscan(os.Getenv("HUBBUB_DLOG_RUNS"), &runs)
	fmt.Sscan(os.Getenv("HUBBUB_DLOG_SEED"), &seed)
	for i := range runs {
		if randomLog(t, rand.New(rand.NewPCG(seed, uint64(i)))); t.Failed() {
			t.Fatalf("seed %d, run %d", seed, i)
		}
	}
}

func randomLog(t *testing.T, rnd *rand.Rand) {
	dir := t.TempDir()
	path := filepath.Join(dir, "delivery.log")
	l, d := openBadDisk(t, path)
	// The records that landed in the file the logger has open, by what identifies
	// each: the disk knows, whatever the logger makes of it.
	var landed []string
	var open []Record // queued, and not settled yet
	bad := rnd.IntN(3) == 0
	for n := range 5 + rnd.IntN(120) {
		if rnd.IntN(12) == 0 {
			bad = !bad
		}
		if bad && rnd.IntN(2) == 0 {
			keep := rnd.IntN(260)
			if rnd.IntN(3) == 0 {
				keep = rnd.IntN(4) - 2
			}
			d.keep = &keep
		}
		switch rnd.IntN(25) {
		case 0: // a restart
			l.Close()
			l, d = openBadDisk(t, path)
			if _, err := d.File.Stat(); err != nil {
				t.Fatal(err)
			}
			data, _ := os.ReadFile(path)
			landed = lineIDs(data)
		case 1: // rotated by rename, noticed only at a restart
			os.Rename(path, fmt.Sprintf("%s.%d", path, n))
		case 2: // rotated by copy and truncate
			if err := d.File.Truncate(0); err != nil {
				t.Fatal(err)
			}
			landed = nil
		case 3: // the same, in the middle of a write
			d.atWrite = func() { d.File.Truncate(0); landed = nil }
		case 4:
			d.noLook = true
		}
		id := fmt.Sprintf("r_%04d", n)
		r := Record{Time: at(n), RequestID: id, CallerID: "cron"}
		switch k := rnd.IntN(10); {
		case k < 3:
			r = Record{Time: at(n), Kind: "auth_fail", Detail: strings.Repeat("x", rnd.IntN(300))}
		case k < 5 && len(open) > 0:
			i := rnd.IntN(len(open))
			r.Kind, r.RequestID, r.Channel, r.Outcome = "terminal", open[i].RequestID, "ntfy", "ok"
			open = slices.Delete(open, i, i+1)
		default:
			r.Kind, r.Title = "request", strings.Repeat("t", rnd.IntN(200))
			r.Channels = map[string]string{"ntfy": "ok"}
			if rnd.IntN(3) == 0 {
				r.Channels["ntfy"] = "queued"
				open = append(open, r)
			}
			if rnd.IntN(3) == 0 {
				r.Channels["email"] = "failed: 550"
			}
		}
		l.Append(r)
		d.noLook = false
		if d.lastKept >= d.lastSize-1 {
			landed = append(landed, r.Kind+" "+r.RequestID)
		}
	}
	data, err := io.ReadAll(io.NewSectionReader(d.File, 0, 1<<30))
	if err != nil {
		t.Fatal(err)
	}
	if got := lineIDs(data); !slices.Equal(got, landed) {
		t.Errorf("the file holds\n%q\nwant\n%q", got, landed)
	}

	for range 12 {
		q := Query{Limit: rnd.IntN(12)}
		if rnd.IntN(3) == 0 {
			q.Channel = []string{"ntfy", "email", "gone"}[rnd.IntN(3)]
		}
		if rnd.IntN(3) == 0 {
			q.Since = at(rnd.IntN(120))
		}
		first := 1 + rnd.Int64N(3000)
		if rnd.IntN(3) == 0 && len(data) > 0 {
			// Exactly at the start of a line.
			line := rnd.IntN(bytes.Count(data, []byte("\n")) + 1)
			first = int64(max(1, len(bytes.Join(bytes.SplitAfter(data, []byte("\n"))[line:], nil))))
		}
		most := first
		for range rnd.IntN(8) {
			most *= 4
		}
		page, err := l.recent(q, first, most)
		if err != nil {
			t.Fatal(err)
		}
		all := plainRead(data, len(data)-int(most), q)
		want := all
		if q.Limit > 0 {
			want = all[:min(q.Limit, len(all))]
		}
		if len(page.Deliveries) != len(want) || page.Truncated != (len(all) > len(want)) {
			t.Fatalf("%+v over %d to %d of %d bytes: %d rows, truncated %v; want %d of %d",
				q, first, most, len(data), len(page.Deliveries), page.Truncated, len(want), len(all))
		}
		// A row whose request line is above the window is dated by its outcome, so
		// with a limit it can stand in for another. Without one the read goes as far
		// up as the plain one.
		if q.Limit == 0 && !slices.Equal(page.Deliveries, want) {
			t.Fatalf("%+v over %d to %d of %d bytes gave\n%+v\nwant\n%+v", q, first, most, len(data), page.Deliveries, want)
		}
	}
	l.Close()
}

// lineIDs is every record in the file, in order.
func lineIDs(data []byte) []string {
	var ids []string
	for line := range bytes.Lines(data) {
		var r Record
		if json.Unmarshal(line, &r) == nil {
			ids = append(ids, r.Kind+" "+r.RequestID)
		}
	}
	return ids
}
