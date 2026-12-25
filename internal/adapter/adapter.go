// Package adapter defines the channel adapter interface and typed send
// errors — the seam through which the generic outbox worker learns retry
// classification without knowing HTTP status codes from exec exit codes.
package adapter

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/ryanlewis/hubbub/internal/notify"
)

type Kind int

// In order of how far a refusal reaches: this message for good, this message for
// now, the whole channel for now. Of several, smtp goes by the last.
const (
	// KindPermanent: the request won't get better; never retried.
	KindPermanent Kind = iota
	// KindRetryable: a timeout, a network error or a refusal that can pass; retried
	// with backoff until TTL. Which refusals can pass is the channel's own: a 5xx
	// from ntfy, but a 4xx from a mail server.
	KindRetryable
	// KindRateLimited: the upstream names a send limit; nothing goes out on the
	// channel before NotBefore. That is what the upstream asked for, or a setting
	// of the channel where, as in SMTP, it cannot ask.
	KindRateLimited
)

// SendError is the one error type adapters return (besides nil = delivered).
type SendError struct {
	Kind      Kind
	NotBefore time.Time // only for KindRateLimited
	Reason    string
	// Undelivered is set if the message has certainly not arrived. It is no part
	// of whether to retry. It is for a caller who has to decide that: a connection
	// that breaks after the message went out says nothing about the message. So
	// left out, it means "can have arrived", for a Permanent too.
	Undelivered bool
}

// NotDelivered sets Undelivered.
func (e *SendError) NotDelivered() *SendError {
	e.Undelivered = true
	return e
}

func (e *SendError) Error() string { return e.Reason }

func Permanent(format string, args ...any) *SendError {
	return &SendError{Kind: KindPermanent, Reason: fmt.Sprintf(format, args...)}
}

func Retryable(format string, args ...any) *SendError {
	return &SendError{Kind: KindRetryable, Reason: fmt.Sprintf(format, args...)}
}

func RateLimited(notBefore time.Time, format string, args ...any) *SendError {
	return &SendError{Kind: KindRateLimited, NotBefore: notBefore, Reason: fmt.Sprintf(format, args...)}
}

// Adapter is the one-method interface a channel type implements. The
// runtime around it (serial worker, pacing, cooldown, TTL) is generic.
type Adapter interface {
	Send(ctx context.Context, n notify.Notification) error
}

type finalWaitKey struct{}

// WithFinalWait lets the adapter that gets ctx call FinalWait. base is what ends
// the longer wait early: the attempt's own context cannot, as a context never
// outlives its parent.
func WithFinalWait(ctx, base context.Context) context.Context {
	return context.WithValue(ctx, finalWaitKey{}, base)
}

// FinalWait is for an adapter that has handed the whole message over and only
// waits to hear what became of it. Giving up then does not take the message back,
// it only sends it again. The context it returns ends after wait, or with the
// attempt if that is later.
//
// Where nobody offered the wait it ends with ctx: a direct send has a caller on the
// line, and its response window is the limit.
func FinalWait(ctx context.Context, wait time.Duration) (context.Context, context.CancelFunc) {
	base, offered := ctx.Value(finalWaitKey{}).(context.Context)
	until := time.Now().Add(wait)
	if ends, ok := ctx.Deadline(); !offered || ctx.Err() != nil || !ok || ends.After(until) {
		return context.WithCancel(ctx)
	}
	// What else the worker has put into ctx has to stay reachable.
	longer, cancel := context.WithDeadline(context.WithoutCancel(ctx), until)
	stop := context.AfterFunc(base, cancel)
	return longer, func() { stop(); cancel() }
}

type missedKey struct{}

// WithMissed has f told what the adapter that gets ctx reports with Missed.
func WithMissed(ctx context.Context, f func(target, reason string)) context.Context {
	return context.WithValue(ctx, missedKey{}, f)
}

// Missed is for an adapter whose channel has several targets, and that has
// delivered the message, but not to this one. Send still returns nil. An error of
// its own kind was the alternative, but wherever that went unnoticed it would be
// retried, and everyone else would get a second copy.
//
// reason may be the upstream's own words.
func Missed(ctx context.Context, target, reason string) {
	if f, ok := ctx.Value(missedKey{}).(func(target, reason string)); ok {
		f(target, reason)
	}
}

// Decode fills v from a channel instance's config block. Adapters call it with
// a pointer to their own config struct, so the config file's format stays the
// config package's business — an adapter never imports a parser.
type Decode func(v any) error

// Factory decodes and validates a channel instance's config block.
type Factory func(id string, decode Decode) (Adapter, error)

var registry = map[string]Factory{}

func Register(typeName string, f Factory) {
	registry[typeName] = f
}

// executors are the types whose configuration names a program hubbub will run,
// so editing one chooses what code executes on the box rather than where a
// notification goes. The delivery path treats them like any other adapter; the
// distinction exists for /admin, which gates them behind a config flag so that
// dashboard access is not by itself a shell.
var executors = map[string]bool{}

// RegisterExecutor is Register for such a type. Kept as a separate call rather
// than a field on the factory so that adding one is a deliberate act with a
// name attached, not a struct literal someone can fill in absent-mindedly.
func RegisterExecutor(typeName string, f Factory) {
	Register(typeName, f)
	executors[typeName] = true
}

// IsExecutor reports whether configuring this type amounts to choosing a
// program to run. An unknown type answers false: it configures nothing, and
// callers check Known separately.
func IsExecutor(typeName string) bool { return executors[typeName] }

// Known reports whether a type name has a registered factory. Lets the config
// loader typo-check a disabled channel's type without building its adapter.
func Known(typeName string) bool {
	_, ok := registry[typeName]
	return ok
}

// New builds an adapter instance, validating its config block.
func New(typeName, id string, decode Decode) (Adapter, error) {
	f, ok := registry[typeName]
	if !ok {
		return nil, fmt.Errorf("channel %q: unknown adapter type %q (known: %v)", id, typeName, Types())
	}
	return f(id, decode)
}

func Types() []string {
	ts := make([]string, 0, len(registry))
	for t := range registry {
		ts = append(ts, t)
	}
	sort.Strings(ts)
	return ts
}
