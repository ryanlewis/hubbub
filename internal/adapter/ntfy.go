package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ryanlewis/hubbub/internal/notify"
)

// ntfy publishes via ntfy's JSON endpoint (POST to the server root, topic in
// the body), not header-mapped publishing: titles with emoji/unicode break
// HTTP headers. The topic token stays in the auth header.

// Both limits are ntfy's defaults, read from its v2.14.0 source, and both are
// one byte less than the number ntfy documents: it peeks that many bytes and
// treats a read that fills the buffer as over the limit. Missing either loses
// the alert, because a 4xx is permanent.
const (
	// message-size-limit is 4096. A message that reaches it stops being text
	// and becomes an attachment: a 400 where attachments are off, and "You
	// received a file" on the phone where they are on.
	ntfyMaxMessageBytes = 4096 - 1
	// The JSON publish endpoint reads at most twice message-size-limit, for
	// the whole encoded body: escapes, title, tags and topic included.
	ntfyMaxBodyBytes = 2*4096 - 1

	ntfyTruncated = "…[truncated]"
)

func init() {
	Register("ntfy", func(id string, decode Decode) (Adapter, error) {
		return newNtfy(id, decode)
	})
}

// ntfyConfig carries only this adapter's own settings. `type` and `enabled`
// belong to the instance envelope and are consumed by the config loader.
type ntfyConfig struct {
	Server string `toml:"server"`
	Topic  string `toml:"topic"`
	Token  string `toml:"token"`
}

type ntfyAdapter struct {
	id     string
	server string
	topic  string
	token  string
	client *http.Client
}

func newNtfy(id string, decode Decode) (*ntfyAdapter, error) {
	var c ntfyConfig
	if err := decode(&c); err != nil {
		return nil, fmt.Errorf("channel %q (ntfy): %w", id, err)
	}
	if c.Server == "" {
		c.Server = "https://ntfy.sh"
	}
	if c.Topic == "" {
		return nil, fmt.Errorf("channel %q (ntfy): topic is required", id)
	}
	return &ntfyAdapter{
		id:     id,
		server: strings.TrimRight(c.Server, "/"),
		topic:  c.Topic,
		token:  c.Token,
		client: &http.Client{ // per-attempt timeout comes via ctx
			// Refuse redirects rather than follow them. Go's default policy turns
			// a 301/302/303 into a GET and drops the body, so an `http://`
			// server= that redirects to https would publish nothing, return the
			// landing page's 200, and be recorded as delivered — silent loss with
			// a success line in the log. Even a body-preserving 307 would resend
			// the bearer token to whatever host the redirect names.
			CheckRedirect: func(req *http.Request, _ []*http.Request) error {
				return fmt.Errorf("%w to %s", errRedirected, req.URL.Redacted())
			},
		},
	}, nil
}

// errRedirected marks the refusal above so Send can report it as the
// configuration error it almost always is, rather than retrying it for a TTL.
var errRedirected = errors.New("server redirected the publish")

var ntfyPriorities = map[notify.Priority]int{
	notify.PriorityLow:     2,
	notify.PriorityDefault: 3,
	notify.PriorityHigh:    4,
	notify.PriorityUrgent:  5,
}

// encode builds the publish body, cutting the message until ntfy will take it.
// Only the message gives: the title is what a phone shows first, and at the
// ingest caps the title and tags still leave it over 5 KB of the body.
func (a *ntfyAdapter) encode(n notify.Notification) ([]byte, error) {
	body := map[string]any{
		"topic":    a.topic,
		"title":    n.Title,
		"priority": ntfyPriorities[n.Priority],
	}
	if len(n.Tags) > 0 {
		body["tags"] = n.Tags
	}
	for limit := ntfyMaxMessageBytes; ; {
		message := notify.TruncateBytes(n.Message, limit, ntfyTruncated)
		body["message"] = message
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		// json.Marshal's HTML-safe escaping turns each <, > and & into six
		// bytes, which would cost an XML or stack-trace excerpt most of its
		// text. Nothing here is served as a page.
		enc.SetEscapeHTML(false)
		if err := enc.Encode(body); err != nil {
			return nil, err
		}
		payload := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
		over := len(payload) - ntfyMaxBodyBytes
		// The second test only stops the loop: with nothing left to cut, an
		// absurd topic in the config is ntfy's to refuse.
		if over <= 0 || len(message) <= len(ntfyTruncated) {
			return payload, nil
		}
		// An escaped byte takes at most two, so half the excess is the least
		// that could be enough. Measuring again, rather than predicting what
		// the encoder escapes, keeps the cut from dropping text that fits.
		limit = len(message) - (over+1)/2
	}
}

func (a *ntfyAdapter) Send(ctx context.Context, n notify.Notification) error {
	payload, err := a.encode(n)
	if err != nil {
		return Permanent("encode: %v", err).NotDelivered()
	}

	var connected atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.server, bytes.NewReader(payload))
	if err != nil {
		return Permanent("build request: %v", err).NotDelivered()
	}
	req.Header.Set("Content-Type", "application/json")
	if a.token != "" {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}

	resp, err := a.client.Do(req)
	if err != nil {
		if errors.Is(err, errRedirected) {
			return Permanent("ntfy: %v — point server= at the final URL (https, no trailing redirect)", err).NotDelivered()
		}
		se := Retryable("ntfy: %v", err)
		se.Undelivered = !connected.Load()
		return se
	}
	defer resp.Body.Close()
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 256))

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusTooManyRequests:
		return RateLimited(time.Now().Add(ParseRetryAfter(resp.Header.Get("Retry-After"), 30*time.Second)),
			"ntfy: 429 rate limited").NotDelivered()
	case resp.StatusCode >= 500:
		se := Retryable("ntfy: %d %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
		// ntfy publishes first and stores second, so its own 500 can follow a
		// delivery: with a full disk under its cache, each one does. So can a
		// proxy's 502, 503 or 504, if it lost ntfy after passing the message on.
		// ntfy answers 507 only before it publishes.
		se.Undelivered = resp.StatusCode == http.StatusInsufficientStorage
		return se
	default:
		return Permanent("ntfy: %d %s", resp.StatusCode, strings.TrimSpace(string(snippet))).NotDelivered()
	}
}

// ParseRetryAfter handles both delta-seconds and HTTP-date forms. The
// fallback is used when the header is missing, unparseable, or asks for a
// non-positive delay — "Retry-After: 0" and dates already in the past (a few
// seconds of clock skew is enough) must not turn into "retry immediately"
// against the server that just throttled us.
func ParseRetryAfter(v string, fallback time.Duration) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return fallback
	}
	if digits := strings.TrimPrefix(v, "+"); digits != "" && strings.Trim(digits, "0123456789") == "" {
		// A number that is out of range comes back as the largest there is. The digits
		// are checked here because that error comes before the one for a stray letter.
		if secs, _ := strconv.ParseInt(digits, 10, 64); secs > 0 {
			return time.Duration(min(secs, int64(math.MaxInt64/time.Second))) * time.Second
		}
		return fallback
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
		return fallback
	}
	return fallback
}
