package adapter

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// smtpToAll is smtpTo with these recipients.
func smtpToAll(t *testing.T, s *fakeSMTP, to ...string) *smtpAdapter {
	t.Helper()
	a := smtpTo(t, s, "")
	a.rcpt = to
	return a
}

// misses collects what an adapter reports as missed, as the worker does.
func misses(ctx context.Context) (context.Context, *[]string) {
	var got []string
	return WithMissed(ctx, func(target, reason string) { got = append(got, target+": "+reason) }), &got
}

func (s *fakeSMTP) accepted() []string {
	s.settled()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data == "" {
		return nil
	}
	return s.rcptTo
}

func TestSMTPRefusedRecipients(t *testing.T) {
	const (
		one, two, three = "one@b.test", "two@b.test", "three@b.test"
		gone            = "550 5.1.1 no such user"
		full            = "452 4.2.2 mailbox full"
		limit           = "450 4.7.1 too many messages"
	)
	type answers map[string]string
	for name, tc := range map[string]struct {
		rcpt   answers           // by address; the rest are accepted
		more   map[string]string // other steps
		mailed []string          // who got it
		missed []string
		kind   Kind // of the error, if nobody got it
		reason string
	}{
		"all accepted":                  {mailed: []string{one, two, three}},
		"one gone":                      {rcpt: answers{two: gone}, mailed: []string{one, three}, missed: []string{two + ": " + gone}},
		"one full":                      {rcpt: answers{one: full}, mailed: []string{two, three}, missed: []string{one + ": " + full}},
		"one at a limit":                {rcpt: answers{three: limit}, mailed: []string{one, two}, missed: []string{three + ": " + limit}},
		"two refused":                   {rcpt: answers{one: gone, three: full}, mailed: []string{two}, missed: []string{one + ": " + gone, three + ": " + full}},
		"all gone":                      {rcpt: answers{one: gone, two: gone, three: gone}, kind: KindPermanent, reason: gone},
		"all refused, one full":         {rcpt: answers{one: gone, two: full, three: gone}, kind: KindRetryable, reason: full},
		"all refused, one limit":        {rcpt: answers{one: gone, two: full, three: limit}, kind: KindRateLimited, reason: limit},
		"hanging up at the last":        {rcpt: answers{three: "421 4.3.2 shutting down"}, kind: KindRetryable, reason: "421"},
		"hanging up on a refusal":       {rcpt: answers{one: gone, two: "421 4.3.2 shutting down"}, kind: KindRetryable, reason: "421"},
		"dropped after a refusal":       {rcpt: answers{one: gone, two: smtpDrop}, kind: KindPermanent, reason: gone},
		"gone, and dropped":             {rcpt: answers{two: gone + " " + smtpDrop}, kind: KindPermanent, reason: gone},
		"last gone, and dropped":        {rcpt: answers{three: gone + " " + smtpDrop}, kind: KindPermanent, reason: gone},
		"last full, and dropped":        {rcpt: answers{one: gone, three: full + " " + smtpDrop}, kind: KindRetryable, reason: full},
		"last limit, and dropped":       {rcpt: answers{three: limit + " " + smtpDrop}, kind: KindRateLimited, reason: limit},
		"full, gone and dropped":  {rcpt: answers{one: full, two: gone + " " + smtpDrop}, kind: KindRetryable, reason: full},
		"limit, gone and dropped": {rcpt: answers{one: limit, three: gone + " " + smtpDrop}, kind: KindRateLimited, reason: limit},
		"dropped at DATA":               {rcpt: answers{one: gone}, more: map[string]string{"DATA": smtpDrop}, kind: KindRetryable, reason: "after 1 refused, the last with " + gone},
		"dropped after one accepted":    {rcpt: answers{two: smtpDrop}, kind: KindRetryable, reason: "rcpt to"},
		"DATA refused":                  {rcpt: answers{one: gone}, more: map[string]string{"DATA": "554 5.5.1 no"}, kind: KindPermanent, reason: "data: 554"},
		"mail refused":                  {rcpt: answers{one: gone}, more: map[string]string{"BODY": "451 4.3.0 later"}, kind: KindRetryable, reason: "body: 451"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			replies := map[string]string{}
			for verb, reply := range tc.more {
				replies[verb] = reply
			}
			for addr, reply := range tc.rcpt {
				replies["RCPT <"+addr+">"] = reply
			}
			srv := newFakeSMTP(t, smtpScript{replies: replies}, nil)
			ctx, missed := misses(context.Background())
			err := smtpToAll(t, srv, one, two, three).Send(ctx, mailNote())
			if !slices.Equal(*missed, tc.missed) {
				t.Errorf("missed %q, want %q", *missed, tc.missed)
			}
			if tc.mailed != nil {
				if err != nil {
					t.Fatalf("err = %v, want it delivered", err)
				}
				var want []string
				for _, addr := range tc.mailed {
					want = append(want, "TO:<"+addr+">")
				}
				if got := srv.accepted(); !slices.Equal(got, want) {
					t.Errorf("mailed %q, want %q", got, want)
				}
				return
			}
			var se *SendError
			if !errors.As(err, &se) || se.Kind != tc.kind || !strings.Contains(se.Reason, tc.reason) {
				t.Errorf("err = %+v, want kind %v with %q", err, tc.kind, tc.reason)
			}
		})
	}
}

// Nobody has the mail until DATA, so trying all of them again sends no second copy.
func TestSMTPAllRefusedThenSomeAccepted(t *testing.T) {
	replies := map[string]string{"RCPT <one@b.test>": "550 5.1.1 no such user", "RCPT <two@b.test>": "452 4.2.2 mailbox full"}
	first := newFakeSMTP(t, smtpScript{replies: replies}, nil)
	err := smtpToAll(t, first, "one@b.test", "two@b.test").Send(context.Background(), mailNote())
	var se *SendError
	if !errors.As(err, &se) || se.Kind != KindRetryable || !se.Undelivered || first.accepted() != nil {
		t.Fatalf("err = %+v with %q mailed, want it tried again and nobody mailed", err, first.accepted())
	}
	second := newFakeSMTP(t, smtpScript{replies: map[string]string{"RCPT <one@b.test>": replies["RCPT <one@b.test>"]}}, nil)
	ctx, missed := misses(context.Background())
	if err := smtpToAll(t, second, "one@b.test", "two@b.test").Send(ctx, mailNote()); err != nil {
		t.Fatal(err)
	}
	if got := second.accepted(); !slices.Equal(got, []string{"TO:<two@b.test>"}) || len(*missed) != 1 {
		t.Errorf("mailed %q, missed %q", got, *missed)
	}
}

// A mail that nobody confirmed is sent again. Only the send that succeeds knows who
// did not get it.
func TestSMTPUnconfirmedMailReportsNoMisses(t *testing.T) {
	replies := map[string]string{"RCPT <one@b.test>": "550 5.1.1 no such user"}
	silent := newFakeSMTP(t, smtpScript{replies: replies, verdict: make(chan struct{})}, nil)
	a := smtpToAll(t, silent, "one@b.test", "two@b.test")
	a.confirm = 1500 * time.Millisecond
	ctx, _ := attempt(t)
	ctx, missed := misses(ctx)
	wantUndelivered(t, a.Send(ctx, mailNote()), false)
	if len(*missed) != 0 {
		t.Errorf("missed %q for a mail that was not confirmed", *missed)
	}

	a.addr = newFakeSMTP(t, smtpScript{replies: replies}, nil).addr
	ctx, _ = attempt(t)
	ctx, missed = misses(ctx)
	if err := a.Send(ctx, mailNote()); err != nil {
		t.Fatal(err)
	}
	if len(*missed) != 1 {
		t.Errorf("missed %q, want the one address", *missed)
	}
}

// Each answer is quick enough, but there are too many of them.
func TestSMTPSlowRefusalsEndWithTheAttempt(t *testing.T) {
	var to []string
	replies := map[string]string{}
	for i := range 100 {
		to = append(to, fmt.Sprintf("p%d@b.test", i))
		if i > 0 {
			replies["RCPT <"+to[i]+">"] = "550 5.1.1 no such user"
		}
	}
	srv := newFakeSMTP(t, smtpScript{replies: replies, pace: 100 * time.Millisecond}, nil)
	ctx, _ := attempt(t)
	ctx, missed := misses(ctx)
	start := time.Now()
	err := smtpToAll(t, srv, to...).Send(ctx, mailNote())
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("took %v, the attempt had a second", took)
	}
	wantUndelivered(t, err, true)
	if se := err.(*SendError); se.Kind != KindRetryable || len(*missed) != 0 || !strings.Contains(se.Reason, "the last with 550 5.1.1 no such user") {
		t.Errorf("err = %v, kind = %v, missed %q; want it all tried again, and the refusals named", se, se.Kind, *missed)
	}
}

// Stopping the hub closes the connection too, and that is no answer to anything.
func TestSMTPStoppedAfterARefusalIsRetried(t *testing.T) {
	srv := newFakeSMTP(t, smtpScript{replies: map[string]string{
		"RCPT <one@b.test>": "550 5.1.1 no such user",
		"RCPT <two@b.test>": smtpHang,
	}}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(200*time.Millisecond, cancel)
	err := smtpToAll(t, srv, "one@b.test", "two@b.test").Send(ctx, mailNote())
	var se *SendError
	if !errors.As(err, &se) || se.Kind != KindRetryable {
		t.Errorf("err = %+v, want it tried again", err)
	}
}

func TestHungUp(t *testing.T) {
	for want, errs := range map[bool][]error{
		true:  {io.EOF, io.ErrUnexpectedEOF, &net.OpError{Op: "read", Err: syscall.ECONNRESET}, &net.OpError{Op: "write", Err: syscall.EPIPE}},
		false: {os.ErrDeadlineExceeded, &net.OpError{Op: "read", Err: os.ErrDeadlineExceeded}, textproto.ProtocolError("short response")},
	} {
		for _, err := range errs {
			if got := hungUp(err); got != want {
				t.Errorf("hungUp(%v) = %v", err, got)
			}
		}
	}
}
