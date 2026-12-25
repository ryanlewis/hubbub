package adapter

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// wantUndelivered checks what the adapter says about whether the message can have
// arrived all the same, and that its reason is there to be passed on.
func wantUndelivered(t *testing.T, err error, want bool) {
	t.Helper()
	var se *SendError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v (%T), want *SendError", err, err)
	}
	if se.Undelivered != want {
		t.Errorf("certainly not delivered = %v, want %v (reason %q)", se.Undelivered, want, se.Reason)
	}
	if se.Reason == "" {
		t.Error("no reason")
	}
}

// brief is long enough to get the message out on a busy machine: before that, a
// timeout means something else.
func brief(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestNtfySaysWhetherItCanHaveArrived(t *testing.T) {
	for status, certain := range map[int]bool{
		400: true, 403: true, 429: true, 507: true,
		500: false, 502: false, 503: false, 504: false, 524: false,
	} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
			defer ts.Close()
			wantUndelivered(t, ntfyFor(t, ts.URL).Send(context.Background(), note()), certain)
		})
	}
	t.Run("redirected", func(t *testing.T) {
		t.Parallel()
		ts := httptest.NewServer(http.RedirectHandler("/elsewhere", http.StatusFound))
		defer ts.Close()
		wantUndelivered(t, ntfyFor(t, ts.URL).Send(context.Background(), note()), true)
	})
	t.Run("taken, then the connection drops", func(t *testing.T) {
		t.Parallel()
		ts := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			panic(http.ErrAbortHandler)
		}))
		defer ts.Close()
		a := ntfyFor(t, ts.URL)
		wantUndelivered(t, a.Send(context.Background(), note()), false)
	})
	t.Run("taken on a kept connection that drops", func(t *testing.T) {
		t.Parallel()
		sent := 0
		ts := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			if sent++; sent > 1 {
				panic(http.ErrAbortHandler)
			}
		}))
		defer ts.Close()
		a := ntfyFor(t, ts.URL)
		if err := a.Send(context.Background(), note()); err != nil {
			t.Fatal(err)
		}
		wantUndelivered(t, a.Send(context.Background(), note()), false)
	})
	t.Run("taken, and no answer", func(t *testing.T) {
		t.Parallel()
		ts := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		}))
		defer ts.Close()
		wantUndelivered(t, ntfyFor(t, ts.URL).Send(brief(t), note()), false)
	})
	t.Run("nobody listens", func(t *testing.T) {
		t.Parallel()
		ts := httptest.NewServer(nil)
		ts.Close()
		wantUndelivered(t, ntfyFor(t, ts.URL).Send(context.Background(), note()), true)
	})
	t.Run("no such host", func(t *testing.T) {
		t.Parallel()
		// A label over 63 bytes is refused before anyone is asked.
		wantUndelivered(t, ntfyFor(t, "http://"+strings.Repeat("a", 64)+".invalid").Send(context.Background(), note()), true)
	})
	t.Run("certificate refused", func(t *testing.T) {
		t.Parallel()
		ts := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		defer ts.Close()
		wantUndelivered(t, ntfyFor(t, ts.URL).Send(context.Background(), note()), true)
	})
}

func TestSMTPSaysWhetherItCanHaveArrived(t *testing.T) {
	const drop, hang = smtpDrop, smtpHang
	for name, tc := range map[string]struct {
		replies map[string]string
		certain bool
	}{
		"recipient refused":         {map[string]string{"RCPT": "550 5.1.1 no"}, true},
		"sender deferred":           {map[string]string{"MAIL": "451 4.3.0 later"}, true},
		"rate limited":              {map[string]string{"MAIL": "450 4.7.1 too many messages"}, true},
		"dropped at RCPT":           {map[string]string{"RCPT": drop}, true},
		"silent at RCPT":            {map[string]string{"RCPT": hang}, true},
		"dropped at DATA":           {map[string]string{"DATA": drop}, true},
		"dropped in the body":       {map[string]string{"TEXT": drop}, true},
		"refused after the dot":     {map[string]string{"BODY": "554 5.6.0 no"}, true},
		"deferred after the dot":    {map[string]string{"BODY": "451 4.3.0 later"}, false},
		"dropped after the dot":     {map[string]string{"BODY": drop}, false},
		"silent after the dot":      {map[string]string{"BODY": hang}, false},
		"nonsense after the dot":    {map[string]string{"BODY": "hello"}, false},
		"another 2xx after the dot": {map[string]string{"BODY": "251 2.0.0 forwarded"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := newFakeSMTP(t, smtpScript{replies: tc.replies}, nil)
			note := mailNote()
			if tc.replies["TEXT"] != "" {
				// More than the sockets hold, so that the client is still writing.
				note.HTML = strings.Repeat("<p>disk full</p>", 1<<20)
			}
			wantUndelivered(t, smtpTo(t, srv, "").Send(untilSilent(t, tc.replies), note), tc.certain)
		})
	}
	t.Run("nobody listens", func(t *testing.T) {
		t.Parallel()
		srv := newFakeSMTP(t, smtpScript{}, nil)
		a := smtpTo(t, srv, "")
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		a.addr = ln.Addr().String()
		ln.Close()
		wantUndelivered(t, a.Send(context.Background(), mailNote()), true)
	})
	t.Run("no STARTTLS", func(t *testing.T) {
		t.Parallel()
		serverTLS, clientTLS := selfSignedTLS(t)
		srv := newFakeSMTP(t, smtpScript{noTLS: true}, serverTLS)
		wantUndelivered(t, smtpTLSTo(t, srv, clientTLS, "").Send(context.Background(), mailNote()), true)
	})
}

// untilSilent has a deadline only where the server goes silent.
func untilSilent(t *testing.T, replies map[string]string) context.Context {
	for _, r := range replies {
		if r == smtpHang {
			return brief(t)
		}
	}
	return context.Background()
}

// Not in parallel: a script that is being written while another case forks is held
// open by that child for a moment, and running it then fails with "text file busy".
func TestExecSaysWhetherItCanHaveArrived(t *testing.T) {
	for name, tc := range map[string]struct {
		script  string
		ctx     func(*testing.T) context.Context
		certain bool
	}{
		"asks to be run again":       {"#!/bin/sh\nexit 75\n", nil, false},
		"fails, maybe after sending": {"#!/bin/sh\nexit 1\n", nil, false},
		"killed":                     {"#!/bin/sh\nkill -9 $$\n", nil, false},
		"out of time":                {"#!/bin/sh\nsleep 30\n", brief, false},
		"done, but a child holds on": {"#!/bin/sh\nsleep 5 &\nexit 0\n", nil, false},
		"cannot be started":          {"#!/no/such/interpreter\n", nil, true},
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
