//go:build unix

package adapter

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Nothing here runs in parallel: a script that is being written while another case forks is held
// open by that child for a moment, and running it then fails with "text file busy".
func TestExecSaysWhetherItCanHaveArrived(t *testing.T) {
	for name, tc := range map[string]struct {
		script  string
		ctx     func(*testing.T) context.Context
		certain bool
	}{
		"asks to be run again":         {"#!/bin/sh\nexit 75\n", nil, false},
		"fails, maybe after sending":   {"#!/bin/sh\nexit 1\n", nil, false},
		"killed":                       {"#!/bin/sh\nkill -9 $$\n", nil, false},
		"out of time":                  {"#!/bin/sh\nsleep 30\n", brief, false},
		"failed, and a child holds on": {"#!/bin/sh\nsleep 5 &\nexit 1\n", nil, false},
		"cannot be started":            {"#!/no/such/interpreter\n", nil, true},
		"out of time before it began": {"#!/bin/sh\nexit 0\n", func(t *testing.T) context.Context {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			a, _ := execFor(t, tc.script)
			ctx := context.Background()
			if tc.ctx != nil {
				ctx = tc.ctx(t)
			}
			wantUndelivered(t, a.Send(ctx, execNote()), tc.certain)
		})
	}
}

// chatty writes some 200 KB to stderr with one command after another, as `set -x`
// does, so that the shell itself is what a closed pipe would hit.
const chatty = "i=0; while [ $i -lt 2000 ]; do i=$((i+1)); echo 'a line of some hundred bytes, to fill what is kept and the pipe behind it, and then more' >&2; done\n"

func wantKind(t *testing.T, err error, want Kind) {
	t.Helper()
	var se *SendError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v (%T), want *SendError", err, err)
	}
	if se.Kind != want {
		t.Errorf("kind = %v, want %v (reason %q)", se.Kind, want, se.Reason)
	}
}

func sends(t *testing.T, dir string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "sent"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

// Exit 0 is the script's word that it delivered. Nothing else about the run may
// turn that into a failure, or the caller sends the alert again.
func TestExecExitZeroIsDelivered(t *testing.T) {
	for name, script := range map[string]string{
		"talks before and after it sends": chatty + "echo sent >> $dir/sent\n" + chatty + "exit 0\n",
		"one long line":                   "echo sent >> $dir/sent\nhead -c 300000 /dev/zero | tr '\\0' x >&2\n",
		"does not read its input":         "echo sent >> $dir/sent\nexec 0<&-\nexit 0\n",
	} {
		t.Run(name, func(t *testing.T) {
			a, dir := execFor(t, "#!/bin/sh\n"+script)
			if err := a.Send(context.Background(), execNote()); err != nil {
				t.Errorf("Send: %v", err)
			}
			if n := sends(t, dir); n != 1 {
				t.Errorf("sent %d times, want once", n)
			}
		})
	}
}

// The script is done, whatever a child it left behind still holds, and whether or
// not the attempt ends before the wait for that does.
func TestExecExitCodeCountsWithAChildLeftBehind(t *testing.T) {
	type attempt struct {
		code    int
		timeout time.Duration
		err     error
		took    time.Duration
	}
	var wg sync.WaitGroup
	var attempts []*attempt
	var starts []func()
	for _, code := range []int{0, 1, 75} {
		for _, timeout := range []time.Duration{time.Second, time.Minute} {
			a, _ := execFor(t, fmt.Sprintf("#!/bin/sh\nsleep 8 &\nexit %d\n", code))
			at := &attempt{code: code, timeout: timeout}
			attempts = append(attempts, at)
			starts = append(starts, func() {
				ctx, cancel := context.WithTimeout(context.Background(), timeout)
				defer cancel()
				began := time.Now()
				at.err = a.Send(ctx, execNote())
				at.took = time.Since(began)
			})
		}
	}
	// Together, as each takes execWaitDelay. All the scripts are written by now.
	for _, start := range starts {
		wg.Go(start)
	}
	wg.Wait()
	for _, at := range attempts {
		t.Run(fmt.Sprintf("exit %d, attempt %v", at.code, at.timeout), func(t *testing.T) {
			if at.took > 6*time.Second {
				t.Errorf("took %v: the child held up the channel", at.took)
			}
			switch at.code {
			case 0:
				if at.err != nil {
					t.Errorf("Send: %v", at.err)
				}
				return
			case 1:
				wantKind(t, at.err, KindPermanent)
			case 75:
				wantKind(t, at.err, KindRetryable)
			}
			if want := fmt.Sprintf("exit %d", at.code); !strings.Contains(at.err.Error(), want) {
				t.Errorf("reason = %q, want %q in it", at.err, want)
			}
		})
	}
}

// A shutdown can fall into any moment of a run, the one in which the script ends
// included. An exit 0 stands, and a script that was cut off never has one.
func TestExecCancelledAtAnyMoment(t *testing.T) {
	a, dir := execFor(t, "#!/bin/sh\necho sent >> $dir/sent\nexit 0\n")
	began := time.Now()
	for range 20 {
		if err := a.Send(context.Background(), execNote()); err != nil {
			t.Fatal(err)
		}
	}
	usual := time.Since(began) / 20
	const runs = 200
	var cut int
	for i := range runs {
		before := sends(t, dir)
		ctx, cancel := context.WithTimeout(context.Background(), usual*2*time.Duration(i)/runs)
		err := a.Send(ctx, execNote())
		cancel()
		if err != nil {
			cut++
			wantKind(t, err, KindRetryable)
		} else if sends(t, dir) != before+1 {
			t.Fatal("reported delivered, but the script did not get that far")
		}
	}
	t.Logf("%d of %d cut off", cut, runs)
}

// Only a fault in the configuration is permanent. What passes is worth another try,
// and either way the script never ran.
func TestExecStartFailures(t *testing.T) {
	script := func(t *testing.T, body string) string {
		p := filepath.Join(t.TempDir(), "channel.sh")
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for name, tc := range map[string]struct {
		command func(*testing.T) string
		kind    Kind
		reason  string
	}{
		"missing": {func(t *testing.T) string { return filepath.Join(t.TempDir(), "gone.sh") }, KindPermanent, "no such file"},
		"interpreter missing": {func(t *testing.T) string {
			return script(t, "#!/no/such/interpreter\n")
		}, KindPermanent, "no such file"},
		"not executable": {func(t *testing.T) string {
			p := script(t, "#!/bin/sh\n")
			if err := os.Chmod(p, 0o600); err != nil {
				t.Fatal(err)
			}
			return p
		}, KindPermanent, "permission denied"},
		"a directory":  {func(t *testing.T) string { return t.TempDir() }, KindPermanent, "permission denied"},
		"no shebang":   {func(t *testing.T) string { return script(t, "echo hello\n") }, KindPermanent, "exec format error"},
		"below a file": {func(t *testing.T) string { return script(t, "#!/bin/sh\n") + "/sms.sh" }, KindPermanent, "not a directory"},
		"a link to itself": {func(t *testing.T) string {
			p := filepath.Join(t.TempDir(), "channel.sh")
			if err := os.Symlink(p, p); err != nil {
				t.Fatal(err)
			}
			return p
		}, KindPermanent, "too many levels of symbolic links"},
		"its own interpreter": {func(t *testing.T) string {
			p := script(t, "")
			if err := os.WriteFile(p, []byte("#!"+p+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			return p
		}, KindPermanent, "too many levels of symbolic links"},
		"a name that is too long": {func(t *testing.T) string {
			return filepath.Join(t.TempDir(), strings.Repeat("a", 300))
		}, KindPermanent, "file name too long"},
		"a NUL in the path": {func(t *testing.T) string {
			return script(t, "#!/bin/sh\n") + "\x00"
		}, KindPermanent, "invalid argument"},
		"being written": {func(t *testing.T) string {
			p := script(t, "#!/bin/sh\n")
			f, err := os.OpenFile(p, os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { f.Close() })
			return p
		}, KindRetryable, "text file busy"},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "being written" && runtime.GOOS != "linux" {
				t.Skip("only Linux refuses to run a file that is being written")
			}
			a, err := New("exec", "sms", cfgFrom("command = "+tomlString(tc.command(t))+"\n"))
			if err != nil {
				t.Fatal(err)
			}
			err = a.Send(context.Background(), execNote())
			wantKind(t, err, tc.kind)
			wantUndelivered(t, err, true)
			if !strings.Contains(err.Error(), tc.reason) {
				t.Errorf("reason = %q, want %q in it", err, tc.reason)
			}
		})
	}
}

// tomlString quotes s. %q would write a NUL as \x00, which not every TOML knows.
func tomlString(s string) string {
	return strings.ReplaceAll(strconv.Quote(s), `\x00`, `\u0000`)
}

func TestExecNULInAnArgument(t *testing.T) {
	_, dir := execFor(t, "#!/bin/sh\n")
	a, err := New("exec", "sms", cfgFrom("command = "+tomlString(filepath.Join(dir, "channel.sh"))+"\nargs = [\"a\\u0000b\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	err = a.Send(context.Background(), execNote())
	wantKind(t, err, KindPermanent)
	wantUndelivered(t, err, true)
}

func TestWasCutOff(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		code                         int
		ctxDone, killed, killHasCode bool
		want                         bool
	}{
		{"unix, killed at the deadline", -1, true, true, false, true},
		{"unix, killed by someone else", -1, false, false, false, false},
		{"unix, exited 1 as time ran out", 1, true, true, false, false},
		{"windows, killed at the deadline", 1, true, true, true, true},
		{"windows, exited 1 by itself", 1, false, false, true, false},
		{"windows, exited 1 before the kill", 1, true, false, true, false},
	} {
		if got := wasCutOff(tc.code, tc.ctxDone, tc.killed, tc.killHasCode); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// As on a system where a kill leaves an exit code: only one that was really sent
// makes it a timeout. This one still leaves none, so that the reason tells.
func TestExecKnowsWhetherItKilledTheScript(t *testing.T) {
	old := killHasCode
	killHasCode = true
	defer func() { killHasCode = old }()
	for script, want := range map[string]struct {
		kind   Kind
		reason string
	}{
		"sleep 30\n":          {KindRetryable, "timed out"},
		"sleep 8 &\nexit 1\n": {KindPermanent, "exit 1"},
		"kill -9 $$\n":        {KindRetryable, "signal: killed"},
	} {
		a, _ := execFor(t, "#!/bin/sh\n"+script)
		err := a.Send(brief(t), execNote())
		wantKind(t, err, want.kind)
		if !strings.Contains(err.Error(), want.reason) {
			t.Errorf("%q: reason = %q, want %q in it", script, err, want.reason)
		}
	}
}

// The limit is lowered in a child of the test, which is this test again.
func TestExecOutOfDescriptors(t *testing.T) {
	if script := os.Getenv("HUBBUB_TEST_FEW_FILES"); script != "" {
		sendWithFewFiles(t, script)
		return
	}
	_, dir := execFor(t, "#!/bin/sh\necho sent >> $dir/sent\n")
	cmd := exec.Command(os.Args[0], "-test.run=^TestExecOutOfDescriptors$", "-test.v")
	cmd.Env = append(os.Environ(), "HUBBUB_TEST_FEW_FILES="+filepath.Join(dir, "channel.sh"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if n := sends(t, dir); n == 0 || !strings.Contains(string(out), "too many open files") {
		t.Errorf("sent %d times; want some sent and some refused\n%s", n, out)
	}
}

func sendWithFewFiles(t *testing.T, script string) {
	a, err := New("exec", "sms", cfgFrom(fmt.Sprintf("command = %q\n", script)))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Send(context.Background(), execNote()); err != nil {
		t.Fatal(err) // and whatever the runtime opens once is open now
	}
	lim := syscall.Rlimit{Cur: 64, Max: 64}
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
		t.Fatal(err)
	}
	var hogs []*os.File
	for {
		f, err := os.Open("/dev/null")
		if err != nil {
			break
		}
		hogs = append(hogs, f)
	}
	// One more left free each time, so that every step of a start is the one that
	// fails, until it works.
	for free := 0; ; free++ {
		err := a.Send(context.Background(), execNote())
		// A leak would show as fewer left than there were.
		var again []*os.File
		for range free {
			f, err := os.Open("/dev/null")
			if err != nil {
				t.Fatalf("with %d free, a send kept one: %v", free, err)
			}
			again = append(again, f)
		}
		for _, f := range again {
			f.Close()
		}
		if err == nil {
			return
		}
		t.Logf("%d free: %v", free, err)
		wantKind(t, err, KindRetryable)
		wantUndelivered(t, err, true)
		if len(hogs) == 0 {
			t.Fatal("never enough")
		}
		hogs[0].Close()
		hogs = hogs[1:]
	}
}

func TestExecFromADirectoryThatIsGone(t *testing.T) {
	a, dir := execFor(t, "#!/bin/sh\necho sent >> $dir/sent\n")
	gone := filepath.Join(t.TempDir(), "gone")
	if err := os.Mkdir(gone, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(gone)
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	if err := a.Send(context.Background(), execNote()); err != nil || sends(t, dir) != 1 {
		t.Errorf("err = %v after %d sends, want one and no error", err, sends(t, dir))
	}
}

// A hub runs for months. No way for a send to end may cost it a descriptor, a
// goroutine or a zombie.
func TestExecLeavesNothingBehind(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("counts in /proc")
	}
	type channel struct {
		a       Adapter
		timeout time.Duration
		runs    int
	}
	var chs []channel
	add := func(runs int, timeout time.Duration, body string) {
		a, _ := execFor(t, body)
		chs = append(chs, channel{a, timeout, runs})
	}
	add(60, time.Minute, "#!/bin/sh\nexit 0\n")
	add(60, time.Minute, "#!/bin/sh\nexit 1\n")
	add(30, time.Minute, "#!/bin/sh\n"+chatty)
	add(60, time.Minute, "#!/no/such/interpreter\n")
	add(60, time.Minute, "echo no shebang\n")
	add(60, 30*time.Millisecond, "#!/bin/sh\nsleep 30\n")
	add(60, time.Minute, "#!/bin/sh\nsleep 2.5 &\nexit 0\n")
	add(60, time.Second, "#!/bin/sh\nsleep 2.5 &\nexit 1\n")

	fds := func() int { return len(entries(t, "/proc/self/fd")) }
	filesBefore, goroutines := fds(), runtime.NumGoroutine()
	var wg sync.WaitGroup
	for _, c := range chs {
		for range c.runs {
			wg.Go(func() {
				ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
				defer cancel()
				_ = c.a.Send(ctx, execNote())
			})
		}
	}
	wg.Wait()
	deadline := time.Now().Add(5 * time.Second)
	for fds() > filesBefore || runtime.NumGoroutine() > goroutines || len(children(t)) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d descriptors, %d goroutines, children %v; had %d, %d and none",
				fds(), runtime.NumGoroutine(), children(t), filesBefore, goroutines)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func entries(t *testing.T, dir string) []os.DirEntry {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return es
}

// children are the processes this one has started and not waited for.
func children(t *testing.T) []string {
	t.Helper()
	var pids []string
	for _, task := range entries(t, "/proc/self/task") {
		// A thread can end meanwhile, and its children go to another.
		data, _ := os.ReadFile("/proc/self/task/" + task.Name() + "/children")
		pids = append(pids, strings.Fields(string(data))...)
	}
	return pids
}
