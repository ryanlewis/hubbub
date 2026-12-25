// Package httpapi carries the caller-facing JSON API (public port) and the
// ops surface (ops port): auth, ingest validation, the global rate cap, and
// the wait-window response contract over the outbox.
package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ryanlewis/hubbub/internal/config"
	"github.com/ryanlewis/hubbub/internal/dlog"
	"github.com/ryanlewis/hubbub/internal/metrics"
	"github.com/ryanlewis/hubbub/internal/notify"
	"github.com/ryanlewis/hubbub/internal/outbox"
)

const (
	// maxBodyBytes rejects before buffering. It has to clear the field limits
	// however the caller's JSON library writes the text, or an alert within them is
	// refused for its escapes. The longest way to write a byte is \u00XX, six for
	// one; other text is at most three for one, as \uXXXX stands for at least two
	// bytes of UTF-8. Python escapes everything but ASCII unless told not to. So:
	//
	//	title    256
	//	message  4,096
	//	html     131,072
	//	tags     16 x 64 = 1,024
	//	         136,448 x 6 = 818,688
	//
	// and 64 KB for what has no limit of its own: the names of the fields and
	// channels, and the white space. 884,224 in all. Control characters do not
	// count towards a field, as they are stripped before it is measured.
	//
	// Only an authenticated caller gets this far, but one over the rate cap does
	// too: this limit, not the cap, is what bounds the work a rejected request
	// costs.
	maxBodyBytes = 6*(notify.MaxTitleLen+notify.MaxMessageLen+notify.MaxHTMLLen+notify.MaxTags*notify.MaxTagLen) + 64<<10
	// maxClaimedIPBytes bounds the untrusted X-Forwarded-For copied into the
	// delivery log. The auth-failure line is written with no rate cap in front of
	// it, so an unauthenticated caller would otherwise choose the size of every
	// log line it provokes and fill the disk the spool lives on.
	maxClaimedIPBytes = 256
	Version           = "0.1.0"
)

type Server struct {
	Store   *config.Store
	Engine  *outbox.Engine
	Reg     *outbox.Registry
	Log     *dlog.Logger
	Metrics *metrics.Metrics
	Rate    *RateLimiter
	Window  time.Duration
	// Admin enables the dashboard. Nil means its routes are never registered,
	// so a hub without an [admin] block does not serve them at all.
	Admin *Admin
}

// PublicMux serves the caller-facing API.
func (s *Server) PublicMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/notify", s.handleNotify)
	// Reading the log is admin-scoped, not "any valid key" — the gate is in the
	// handler rather than in a wrapper here, because two different credentials
	// open it and only one of them is a bearer key.
	mux.HandleFunc("GET /v1/recent", s.handleRecent)
	mux.HandleFunc("GET /health", s.handleHealth)
	// Unauthenticated on purpose: the spec exposes shape, not secrets, so an
	// agent can be pointed at the base URL and discover the contract before it
	// has been issued a key.
	mux.HandleFunc("GET /openapi.json", s.handleOpenAPI)
	// Same reasoning, for the two audiences that arrive without a key: a person
	// who opened the base URL in a browser, and an agent that was handed the
	// host and nothing else.
	//
	// Registered on the exact root — "/{$}" — never a bare "/", which is a
	// subtree pattern: that would answer every unrouted path with the landing
	// page, turning a caller's typo'd URL into 200 OK full of HTML instead of
	// the 404 it needs to see.
	mux.HandleFunc("GET /{$}", handleIndex(s.adminLink))
	mux.HandleFunc("GET /index.html", handleIndex(s.adminLink))
	mux.HandleFunc("GET /llms.txt", handleLLMsTxt)
	mux.HandleFunc("GET /favicon.svg", handleFavicon)
	// The browsable reference. Rendered from the same resolved spec, so it can
	// only ever show what /openapi.json already says.
	mux.HandleFunc("GET /docs", s.handleDocs)
	// The dashboard rides this listener because it is the only one the
	// deployment's proxy puts an identity in front of — the ops port sits
	// outside the proxy range and would receive no identity headers at all.
	// Every route below is behind the admin guard; nothing here is public.
	if s.Admin != nil {
		s.adminRoutes(mux)
	}
	return mux
}

// OpsMux serves /metrics, /health and the test CTA. Exposure is decided by
// which port it binds — outside the proxy range means internet-unreachable —
// so it carries no auth machinery of its own.
func (s *Server) OpsMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		fmt.Fprint(w, s.Metrics.Render())
	})
	mux.HandleFunc("POST /test/{channel}", s.handleTest)
	return mux
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"version": Version,
		"uptime":  s.Metrics.Uptime().Round(time.Second).String(),
	})
}

type notifyRequest struct {
	Title   string `json:"title"`
	Message string `json:"message"`
	// Optional rich body for channels that can render one. Passed through as
	// written — see notify.SanitizeHTMLBody for why that is the trust model.
	HTML     string   `json:"html"`
	Priority string   `json:"priority"`
	Tags     []string `json:"tags"`
	// Raw so that all three inputs stay distinguishable: an omitted list means
	// "the key's full permission set", while an explicit `[]` — or a `null` from
	// a caller whose target list came back empty — is a caller that computed no
	// targets and must not fan out to everything. A *[]string cannot tell null
	// from absent: encoding/json sets the pointer to nil for both.
	Channels json.RawMessage `json:"channels"`
}

// selection reads the channels field: whether it was present, and what it
// named. A present-but-unusable value is an error rather than a silent
// fall-through to the key's whole delivery set — widening is the one direction
// this field must never move in.
func (r *notifyRequest) selection() (present bool, channels []string, err error) {
	if len(r.Channels) == 0 {
		return false, nil, nil
	}
	if err := json.Unmarshal(r.Channels, &channels); err != nil {
		return true, nil, fmt.Errorf("channels must be an array of channel names: %v", err)
	}
	// `null` unmarshals into a nil slice without complaint, which would look
	// exactly like the field being absent.
	if channels == nil {
		return true, nil, errors.New("channels was null: omit the field to use the key's full permission list")
	}
	return true, channels, nil
}

type notifyResponse struct {
	Result    string            `json:"result"`
	RequestID string            `json:"requestId"`
	Channels  map[string]string `json:"channels"`
}

func (s *Server) handleNotify(w http.ResponseWriter, r *http.Request) {
	// 1. Authenticate.
	caller, ok := s.authenticate(r)
	if !ok {
		s.Metrics.AuthFailure()
		s.Log.Append(dlog.Record{
			Kind: "auth_fail",
			Peer: r.RemoteAddr,
			// Recorded as claimed, never trusted — and never at the caller's
			// chosen length.
			ClaimedIP: clip(r.Header.Get("X-Forwarded-For"), maxClaimedIPBytes),
		})
		writeError(w, http.StatusUnauthorized, "missing or unknown bearer key")
		return
	}

	// 2. Parse + validate, strictly: unknown fields tell a caller its schema
	// is stale rather than silently dropping data.
	req, err := decodeNotify(w, r)
	if err != nil {
		s.Metrics.Request("rejected")
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	prio, err := notify.ParsePriority(req.Priority)
	if err != nil {
		s.Metrics.Request("rejected")
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// 3. Channel selection: the key's permission list is the delivery set;
	// an explicit channels list narrows, never widens — naming a channel the
	// key lacks is a 403, not a silent intersection.
	targets := caller.Channels
	present, selected, err := req.selection()
	if err != nil {
		s.Metrics.Request("rejected")
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if present {
		// An explicit `"channels": []` is the one input that could widen:
		// treating it as "field absent" fans a caller that computed no targets
		// out to every channel its key permits. Reject it instead.
		if len(selected) == 0 {
			s.Metrics.Request("rejected")
			writeError(w, http.StatusBadRequest, "channels was empty: omit the field to use the key's full permission list")
			return
		}
		for _, ch := range selected {
			if !caller.Permitted(ch) {
				s.Metrics.Request("forbidden")
				writeError(w, http.StatusForbidden, fmt.Sprintf("channel %q not permitted for this key", ch))
				return
			}
		}
		targets = selected
	}
	if len(targets) == 0 {
		s.Metrics.Request("rejected")
		writeError(w, http.StatusBadRequest, "key has no permitted channels")
		return
	}

	n := notify.Notification{
		Title:     notify.SanitizeTitle(req.Title),
		Message:   notify.SanitizeMessage(req.Message),
		HTML:      notify.SanitizeHTMLBody(req.HTML),
		Priority:  prio,
		Tags:      notify.SanitizeTags(req.Tags),
		CallerID:  caller.ID,
		RequestID: notify.NewRequestID(),
		CreatedAt: time.Now().UTC(),
	}
	if err := n.Validate(); err != nil {
		s.Metrics.Request("rejected")
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// 4. Global rate cap: after everything that can answer 4xx, before enqueue.
	// Every key shares it, so counting rejections would let one script with a
	// malformed body turn away everyone else's alerts. Once per request, however
	// many channels it goes to. Capped requests are logged — they're the runaway
	// evidence.
	if allowed, retryAfter := s.Rate.Allow(time.Now()); !allowed {
		// Rounded up, never to nearest: with 1.4s left on the window, a
		// "Retry-After: 1" sends a compliant script straight into another 429,
		// and anything under half a second would round to an immediate retry.
		w.Header().Set("Retry-After", fmt.Sprintf("%d", int(math.Ceil(retryAfter.Seconds()))))
		s.Metrics.Request("rate_capped")
		s.Log.Append(dlog.Record{
			Kind:     "request",
			CallerID: caller.ID,
			Result:   "rate_capped",
		})
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"result": "rate_capped"})
		return
	}

	// 5. Enqueue everything, wait out the response window, report what's
	// known: finished attempts concretely, in-flight as queued.
	results := s.dispatch(n, targets, false)

	status, result := statusFor(results)
	s.Metrics.Request(result)
	s.Log.Append(dlog.Record{
		Kind:      "request",
		RequestID: n.RequestID,
		CallerID:  caller.ID,
		Result:    result,
		Channels:  results,
		Title:     n.Title,
		MsgBytes:  len(n.Message),
		HTMLBytes: len(n.HTML),
		Priority:  string(n.Priority),
	})
	writeJSON(w, status, notifyResponse{Result: result, RequestID: n.RequestID, Channels: results})
}

// dispatch enqueues n for each target and collects outcomes until the
// response window closes. Channels that miss the window report "queued".
func (s *Server) dispatch(n notify.Notification, targets []string, test bool) map[string]string {
	results := make(map[string]string, len(targets))
	chs := s.Store.Channels()

	// De-duplicate targets. A repeated id — in the request's channels array or
	// in a key's channels list — would otherwise be spooled and delivered
	// twice, and since the registry keys waiters on request+channel, only one
	// of the two outcomes can resolve: the handler would then sit out its
	// whole response window waiting for an outcome that can never arrive.
	var waiting []string
	seen := make(map[string]bool, len(targets))
	for _, id := range targets {
		if seen[id] {
			continue
		}
		seen[id] = true
		ch, exists := chs.Get(id)
		if !exists || !ch.Enabled {
			// Permitted-but-disabled (or typo'd) is a visible nag, never a
			// silent skip — and not a 403, which is for permission violations.
			results[id] = "disabled"
			continue
		}
		waiting = append(waiting, id)
	}

	if len(waiting) == 0 {
		return results
	}

	// Register the waiter before enqueueing so a fast delivery can't slip
	// through before we're listening.
	outcomes := s.Reg.Add(n.RequestID, waiting)
	pending := make([]string, 0, len(waiting))
	fail := func(id string, err error) {
		s.Reg.Cancel(n.RequestID, []string{id})
		results[id] = "failed: " + err.Error()
	}
	var unqueued []string
	for _, id := range waiting {
		err := s.Engine.Enqueue(n, id, test)
		switch {
		case errors.Is(err, outbox.ErrNotQueued):
			slog.Error("alert not queued; trying one direct send", "channel", id, "requestId", n.RequestID, "err", err)
			unqueued = append(unqueued, id)
		case err != nil:
			fail(id, err)
		default:
			pending = append(pending, id)
		}
	}

	timer := time.NewTimer(s.Window)
	defer timer.Stop()
	// With the window, so that a direct send gets all of it and no more.
	closes := time.Now().Add(s.Window)
	direct := make(map[string]*outbox.Direct)
	for _, id := range unqueued {
		d, err := s.Engine.SendDirect(n, id, closes)
		if err != nil {
			fail(id, err)
			continue
		}
		direct[id] = d
		pending = append(pending, id)
	}

	for left := len(pending); left > 0; {
		select {
		case o := <-outcomes:
			results[o.Channel] = o.Status
			left--
			continue
		case <-timer.C:
		case <-s.Engine.Drained():
			// Shutting down, and the last send is over: nothing more can arrive.
			// Sitting out the window could outlast the listener's own drain.
		}
		// Window closed: deregister the rest; whatever resolved in the race gets
		// drained below, the rest settle in the log. A direct send has no file and
		// no log line to come, so it ends here.
		s.Reg.Cancel(n.RequestID, pending)
		for {
			select {
			case o := <-outcomes:
				results[o.Channel] = o.Status
			default:
				for _, id := range pending {
					if _, done := results[id]; done {
						continue
					}
					if d := direct[id]; d != nil {
						results[id] = d.GiveUp()
					} else {
						results[id] = "queued"
					}
				}
				return results
			}
		}
	}
	return results
}

// statusFor maps per-channel results onto the response contract:
// 200 all delivered · 202 all queued (promise, not receipt) · 502 all failed
// permanently · 207 anything mixed.
func statusFor(results map[string]string) (int, string) {
	var okCnt, queuedCnt, failedCnt, disabledCnt int
	for _, v := range results {
		switch {
		case v == "ok":
			okCnt++
		case v == "queued":
			queuedCnt++
		case v == "disabled":
			disabledCnt++
		default: // failed: …, dropped: …
			failedCnt++
		}
	}
	total := len(results)
	switch {
	case okCnt == total:
		return http.StatusOK, "delivered"
	case queuedCnt == total:
		return http.StatusAccepted, "queued"
	case failedCnt == total:
		return http.StatusBadGateway, "failed"
	case disabledCnt == total:
		// Nothing was attempted, so nothing failed *permanently* — 502 is
		// defined as the latter. A key left permitted a disabled channel nags
		// as 207 until the config inconsistency is fixed; 502 would instead
		// invite generic 5xx retry machinery to hammer a request that cannot
		// succeed until a human edits channels.toml.
		return http.StatusMultiStatus, "partial"
	default:
		return http.StatusMultiStatus, "partial"
	}
}

// handleTest is the per-channel test-send CTA: fires a canned notification
// through one adapter end to end. Ops port only; bypasses the rate cap
// (testing must work mid-throttle) and jumps the spool queue.
func (s *Server) handleTest(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("channel")
	chs := s.Store.Channels()
	ch, exists := chs.Get(id)
	if !exists {
		writeError(w, http.StatusNotFound, fmt.Sprintf("unknown channel %q (known: %s)", id, strings.Join(chs.IDs(), ", ")))
		return
	}
	if !ch.Enabled {
		writeError(w, http.StatusConflict, fmt.Sprintf("channel %q is disabled", id))
		return
	}

	n := notify.Notification{
		Title:     "hubbub test",
		Message:   fmt.Sprintf("test send to channel %q at %s", id, time.Now().UTC().Format(time.RFC3339)),
		Priority:  notify.PriorityDefault,
		CallerID:  "test-cta",
		RequestID: notify.NewRequestID(),
		CreatedAt: time.Now().UTC(),
	}
	results := s.dispatch(n, []string{id}, true)
	status, result := statusFor(results)
	s.Log.Append(dlog.Record{
		Kind:      "request",
		RequestID: n.RequestID,
		CallerID:  n.CallerID,
		Result:    result,
		Channels:  results,
		Title:     n.Title,
	})
	writeJSON(w, status, notifyResponse{Result: result, RequestID: n.RequestID, Channels: results})
}

func (s *Server) authenticate(r *http.Request) (*config.Caller, bool) {
	auth := r.Header.Get("Authorization")
	// RFC 7235 §2.1 makes the auth-scheme token case-insensitive, and clients
	// and proxies do emit "bearer". Matching it case-sensitively turns a
	// casing difference into a 401 plus an auth_fail line — making a client
	// bug indistinguishable in the audit trail from someone guessing keys.
	const prefix = "Bearer "
	if len(auth) < len(prefix) || !strings.EqualFold(auth[:len(prefix)], prefix) {
		return nil, false
	}
	return s.Store.Keyring().Lookup(strings.TrimSpace(auth[len(prefix):]))
}

// decodeNotify needs w: http.MaxBytesReader signals an over-length body back
// through the ResponseWriter, and only that signal marks the connection for
// close. Passed nil, the type assertion inside net/http fails silently and the
// server goes on draining the oversized body after the handler has answered.
func decodeNotify(w http.ResponseWriter, r *http.Request) (*notifyRequest, error) {
	body := http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	var req notifyRequest
	if err := dec.Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, fmt.Errorf("request body exceeds %d bytes", maxBodyBytes)
		}
		if cut := incomplete(err); cut != nil {
			return nil, cut
		}
		return nil, fmt.Errorf("invalid request: %v", err)
	}
	// A second decode is the trailing-data check, not dec.More(): More reports
	// whether another *value* follows, and a stray `}` or `]` is not the start of
	// one — `{"title":"a","message":"b"}}` sails through it. Anything but EOF here
	// means the caller sent something it did not mean to.
	if err := dec.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		if cut := incomplete(err); cut != nil {
			return nil, cut
		}
		return nil, fmt.Errorf("invalid request: trailing data after JSON object")
	}
	return &req, nil
}

// incomplete is what to tell a caller whose body stopped coming, or nil if err is
// something else. The error itself is about the connection, which is of no use to a
// caller behind a proxy, and names both its ends.
func incomplete(err error) error {
	var netErr net.Error
	if errors.As(err, &netErr) {
		return errors.New("the request body did not arrive complete")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// clip truncates s to at most max bytes, on a rune boundary, marking the cut.
func clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max] + "…"
}
