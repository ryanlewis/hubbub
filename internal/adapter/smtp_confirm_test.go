package adapter

import (
	"context"
	"strings"
	"testing"
	"time"
)

// smtpModes are the three kinds of connection. Each has its own reader over the
// socket, and the wait for the verdict has to work through all of them.
var smtpModes = []string{tlsNone, tlsSTARTTLS, tlsImplicit}

func smtpBy(t *testing.T, mode string, script smtpScript) (*fakeSMTP, *smtpAdapter) {
	t.Helper()
	if mode == tlsNone {
		srv := newFakeSMTP(t, script, nil)
		return srv, smtpTo(t, srv, "")
	}
	serverTLS, clientTLS := selfSignedTLS(t)
	script.implicit = mode == tlsImplicit
	srv := newFakeSMTP(t, script, serverTLS)
	return srv, buildSMTP(t, srv, mode, "", clientTLS)
}

// attempt is what the worker hands an adapter for a queued message: a second for
// the attempt, and a stop that can come at any time.
func attempt(t *testing.T) (ctx context.Context, stop context.CancelFunc) {
	t.Helper()
	base, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	ctx, cancel := context.WithTimeout(base, time.Second)
	t.Cleanup(cancel)
	return WithFinalWait(ctx, base), stop
}

func (s *fakeSMTP) hasMessage() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data != ""
}

func TestSMTPWaitsForASlowConfirmation(t *testing.T) {
	for _, mode := range smtpModes {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			verdict := make(chan struct{})
			srv, a := smtpBy(t, mode, smtpScript{verdict: verdict})
			ctx, _ := attempt(t)
			done := make(chan error, 1)
			go func() { done <- a.Send(ctx, mailNote()) }()

			<-ctx.Done()
			if !srv.hasMessage() {
				t.Fatal("the message was not out before the attempt was over")
			}
			select {
			case err := <-done:
				t.Fatalf("gave up with the attempt: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			close(verdict)
			if err := <-done; err != nil {
				t.Errorf("confirmed, but reported as %v", err)
			}
		})
	}
}

func TestSMTPStopEndsTheWaitForAConfirmation(t *testing.T) {
	for _, mode := range smtpModes {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			_, a := smtpBy(t, mode, smtpScript{verdict: make(chan struct{})})
			ctx, stop := attempt(t)
			done := make(chan error, 1)
			go func() { done <- a.Send(ctx, mailNote()) }()

			<-ctx.Done()
			stop()
			select {
			case err := <-done:
				wantUndelivered(t, err, false)
			case <-time.After(5 * time.Second):
				t.Fatal("still waiting after the stop")
			}
		})
	}
}

func TestSMTPGivesUpOnAConfirmation(t *testing.T) {
	for _, mode := range smtpModes {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			_, a := smtpBy(t, mode, smtpScript{verdict: make(chan struct{})})
			a.confirm = 1500 * time.Millisecond
			ctx, _ := attempt(t)
			start := time.Now()
			err := a.Send(ctx, mailNote())
			if took := time.Since(start); took < a.confirm || took > 10*time.Second {
				t.Errorf("gave up after %v, want %v from the end of the message", took, a.confirm)
			}
			wantUndelivered(t, err, false)
			if se := err.(*SendError); se.Kind != KindRetryable {
				t.Errorf("kind = %v, want it tried again", se.Kind)
			}
		})
	}
}

// Only the wait for the verdict is longer. A server that goes silent before the
// message is out, or stops taking it half-way, still ends with the attempt.
func TestSMTPAttemptStillEndsBeforeTheMessageIsOut(t *testing.T) {
	for _, verb := range []string{"EHLO", "MAIL", "RCPT", "DATA", "TEXT"} {
		t.Run(verb, func(t *testing.T) {
			t.Parallel()
			_, a := smtpBy(t, tlsNone, smtpScript{replies: map[string]string{verb: smtpHang}})
			note := mailNote()
			if verb == "TEXT" {
				note.HTML = strings.Repeat("<p>disk full</p>", 1<<20) // more than the sockets hold
			}
			ctx, _ := attempt(t)
			start := time.Now()
			wantUndelivered(t, a.Send(ctx, note), true)
			if took := time.Since(start); took > 10*time.Second {
				t.Errorf("took %v", took)
			}
		})
	}
}

// A direct send is not offered the wait, and has a caller at the other end.
func TestSMTPDirectSendDoesNotGetTheWait(t *testing.T) {
	_, a := smtpBy(t, tlsNone, smtpScript{verdict: make(chan struct{})})
	start := time.Now()
	wantUndelivered(t, a.Send(brief(t), mailNote()), false)
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("took %v", took)
	}
}

func TestFinalWaitNeverShortensAnAttempt(t *testing.T) {
	base := context.Background()
	for name, tc := range map[string]struct {
		left time.Duration
		want time.Duration
	}{
		"little left":           {time.Second, time.Minute},
		"more left than a wait": {time.Hour, time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(base, tc.left)
			defer cancel()
			got, done := FinalWait(WithFinalWait(ctx, base), time.Minute)
			defer done()
			deadline, ok := got.Deadline()
			if left := time.Until(deadline); !ok || left > tc.want || left < tc.want-30*time.Second {
				t.Errorf("%v left, want %v", left, tc.want)
			}
		})
	}
	t.Run("over already", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(base, time.Second)
		cancel()
		got, done := FinalWait(WithFinalWait(ctx, base), time.Minute)
		defer done()
		if got.Err() == nil {
			t.Error("an attempt that was over got more time")
		}
	})
}
