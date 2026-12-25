package httpapi

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/ryanlewis/hubbub/internal/adapter"
	"github.com/ryanlewis/hubbub/internal/adminauth"
	"github.com/ryanlewis/hubbub/internal/confedit"
	"github.com/ryanlewis/hubbub/internal/config"
	"github.com/ryanlewis/hubbub/internal/dlog"
	"github.com/ryanlewis/hubbub/internal/tomledit"
)

// Admin carries everything the dashboard needs. A nil *Admin on Server means
// no route is registered at all — the same presence-enabled shape as the ops
// listener and the heartbeat.
type Admin struct {
	Guard    *adminauth.Guard
	Keys     *confedit.File
	Channels *confedit.File

	// AllowExec permits writing channels whose settings name a command to run.
	// Off, those are SSH-only: see config.AdminConfig.AllowExecChannels for why
	// the default is the restrictive one.
	AllowExec bool
}

// keyPrefixLen is how much of a bearer key the dashboard will show. Enough to
// tell two keys apart in a list and to match one against a caller's own
// records; nowhere near enough to use.
const keyPrefixLen = 10

// maskedValue is what a credential's text becomes on screen.
const maskedValue = "••••••••"

// maskedSecret is that value as it appears in the settings editor, where it has
// to be a legal TOML string. Left unchanged on submit, it means "keep whatever
// is on disk".
const maskedSecret = `"` + maskedValue + `"`

// secretish reports whether a setting holds a credential.
//
// Erring towards masking is the right failure direction: masking a
// non-secret is a small annoyance, while missing one puts a live password in
// the DOM, in bfcache and in whatever the operator pastes into next — an
// exposure the 0600 file on disk never had.
func secretish(name string) bool {
	n := strings.ToLower(name)
	for _, s := range []string{"password", "token", "secret", "credential", "api_key", "apikey", "passphrase"} {
		if n == s || strings.HasSuffix(n, "_"+s) || strings.Contains(n, s) {
			return true
		}
	}
	return false
}

// adminLink reports whether the dashboard belongs in this visitor's navigation.
//
// Deliberately the same question the guard would answer on /admin itself, asked
// early: a link that leads to a login redirect or a 403 is worse than no link,
// and on a hub reachable from the internet the bar would otherwise announce a
// dashboard to every anonymous reader. Safe on a nil *Admin, because the pages
// that call it are served whether or not one is configured.
func (s *Server) adminLink(r *http.Request) bool {
	if s.Admin == nil {
		return false
	}
	_, _, permitted := s.Admin.Guard.Identity(r)
	return permitted
}

// adminRoutes registers the dashboard. Everything is behind the guard, and
// every mutation is behind the CSRF check as well.
func (s *Server) adminRoutes(mux *http.ServeMux) {
	// http.CrossOriginProtection rejects non-safe cross-origin browser
	// requests using Sec-Fetch-Site, falling back to Origin vs Host. The
	// visitor's browser is holding a proxy session cookie, so a form on
	// another site posting here is a real attack, not a theoretical one.
	csrf := http.NewCrossOriginProtection()

	protect := func(h http.HandlerFunc) http.Handler {
		return s.Admin.Guard.Protect(h)
	}
	mutate := func(h http.HandlerFunc) http.Handler {
		return s.Admin.Guard.Protect(csrf.Handler(h))
	}

	mux.Handle("GET /admin", protect(s.handleAdmin))
	mux.Handle("GET /admin/{$}", protect(s.handleAdmin))

	mux.Handle("POST /admin/channels", mutate(s.handleChannelCreate))
	mux.Handle("POST /admin/channels/{id}/toggle", mutate(s.handleChannelToggle))
	mux.Handle("POST /admin/channels/{id}/settings", mutate(s.handleChannelSettings))
	mux.Handle("POST /admin/channels/{id}/delete", mutate(s.handleChannelDelete))
	mux.Handle("POST /admin/channels/{id}/test", mutate(s.handleChannelTest))

	mux.Handle("POST /admin/callers", mutate(s.handleCallerCreate))
	mux.Handle("POST /admin/callers/{id}/grants", mutate(s.handleCallerGrants))
	mux.Handle("POST /admin/callers/{id}/rotate", mutate(s.handleCallerRotate))
	mux.Handle("POST /admin/callers/{id}/revoke", mutate(s.handleCallerRevoke))
	mux.Handle("POST /admin/callers/{id}/delete", mutate(s.handleCallerDelete))
}

// --- view model -------------------------------------------------------------

type adminView struct {
	Nonce      string
	Chrome     chromeView
	Channels   []adminChannel
	Callers    []adminCaller
	ChannelIDs []string
	Types      []string
	KeysETag   string
	ChansETag  string
	// Set when the file is blank and the hub is not using it, which an empty
	// list would otherwise pass off as nothing being configured.
	KeysBlank  error
	ChansBlank error
	Notice     string
	Error      string
	NewKey     *newKeyView
	Confirm    *confirmView
	Editing    string
}

type adminChannel struct {
	ID      string
	Type    string
	Enabled bool
	Body    string // masked
	// Editable is false for a block the editor cannot take apart. The page says
	// so instead of offering a form whose text is not the block's.
	Editable bool
	// Grantees is who can currently send here. Shown on the row itself because
	// it is the blast radius of the Delete button sitting next to it.
	Grantees []string
}

type adminCaller struct {
	ID       string
	Keys     []adminKey
	Channels []string
	Grants   []adminGrant
	// Recent is the delivery-log read grant. Not editable here — it is a
	// hand-edit in keys.toml — but shown, because a permission the dashboard
	// omits is one that gets granted once and forgotten.
	Recent bool
}

type adminKey struct {
	Prefix string
	Full   string // only ever set on the page that just minted it
}

type adminGrant struct {
	Channel string
	Granted bool
	// Enabled is the channel's state, not the grant's. A grant on a disabled
	// channel is live config that delivers nothing, which is worth saying next
	// to the tick rather than leaving to be discovered from a delivery log.
	Enabled bool
}

type newKeyView struct {
	CallerID string
	Key      string
}

type confirmView struct {
	Title   string
	Action  string
	File    string // the config file the diff is of, named so the diff is placeable
	Fields  map[string]string
	Diff    []confedit.DiffLine
	Added   int
	Deleted int
	// Destructive colours the Apply button as what it is. Set by the edits that
	// remove something — a spool, a working key — rather than derived from the
	// diff, because a settings save that changes one value also deletes a line.
	Destructive bool
}

// --- rendering --------------------------------------------------------------

func (s *Server) renderAdmin(w http.ResponseWriter, r *http.Request, v *adminView, status int) {
	tmpl, err := htmlPages()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "admin page unavailable")
		return
	}

	id, _, _ := s.Admin.Guard.Identity(r)
	v.Nonce = rand.Text()
	// Not adminLink(r): reaching this render means the guard already let the
	// visitor through, so asking again could only ever disagree with itself.
	v.Chrome = chromeView{
		Nav:     navView{Current: "/admin", Admin: true},
		Version: Version,
		Actor:   id.Email,
	}
	if err := s.fillAdminState(v); err != nil {
		v.Error = strings.TrimSpace(v.Error + "\n" + err.Error())
	}

	// The dashboard displays live credentials and drives state changes, so it
	// gets the same locked-down policy as /docs plus the form-action it
	// actually needs. No third-party anything, and no framing.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; "+
		"script-src 'nonce-"+v.Nonce+"'; style-src 'nonce-"+v.Nonce+"'; "+
		"img-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	// A page listing key prefixes and channel credentials must not be held by
	// a shared cache, and must not come back from bfcache after a logout.
	w.Header().Set("Cache-Control", "no-store, private")

	renderPageTemplateStatus(w, tmpl, "admin.html", v, "text/html; charset=utf-8", status)
}

// fillAdminState reads both config files fresh. The files are the source of
// truth for the editor — the in-memory store lags a hand edit by up to two
// polls, and it does not retain adapter settings at all.
func (s *Server) fillAdminState(v *adminView) error {
	chSrc, chETag, err := s.Admin.Channels.Read()
	if err != nil {
		return fmt.Errorf("reading channels: %w", err)
	}
	v.ChansETag = chETag
	v.ChansBlank = s.refuseBlank(s.Admin.Channels, chSrc)

	live := s.Store.Channels()
	for _, id := range tomledit.IDs(chSrc) {
		c := adminChannel{ID: id}
		if lc, ok := live.Get(id); ok {
			c.Type, c.Enabled = lc.Type, lc.Enabled
		}
		if body, err := tomledit.Body(chSrc, id); err == nil {
			body, err = maskSecrets(body)
			c.Body, c.Editable = string(body), err == nil
		}
		v.Channels = append(v.Channels, c)
	}
	v.ChannelIDs = live.IDs()
	// The create form offers only what this deployment will actually write.
	// Cosmetic — handleChannelCreate refuses the same types on its own, since a
	// form is a suggestion and the check has to hold against a hand-rolled POST.
	for _, t := range adapter.Types() {
		if s.Admin.AllowExec || !adapter.IsExecutor(t) {
			v.Types = append(v.Types, t)
		}
	}

	keySrc, keyETag, err := s.Admin.Keys.Read()
	if err != nil {
		return fmt.Errorf("reading keys: %w", err)
	}
	v.KeysETag = keyETag
	v.KeysBlank = s.refuseBlank(s.Admin.Keys, keySrc)

	ring, err := config.ParseKeys(keySrc, s.Admin.Keys.Path)
	if err != nil {
		return fmt.Errorf("reading keys: %w", err)
	}
	for _, c := range ring.Callers() {
		ac := adminCaller{ID: c.ID, Channels: c.Channels, Recent: c.Recent}
		for _, k := range c.Keys {
			ac.Keys = append(ac.Keys, adminKey{Prefix: prefixOf(k)})
		}
		for _, ch := range v.ChannelIDs {
			g := adminGrant{Channel: ch, Granted: c.Permitted(ch)}
			if lc, ok := live.Get(ch); ok {
				g.Enabled = lc.Enabled
			}
			ac.Grants = append(ac.Grants, g)
		}
		v.Callers = append(v.Callers, ac)
	}

	// Second pass: the same grants read the other way round. From the file, not
	// s.Store.Keyring(), so both halves of the page agree — the store lags a
	// grant the operator saved a moment ago until the watcher wakes, and one
	// typed into the file by up to two polls.
	for i := range v.Channels {
		for _, c := range ring.Callers() {
			if c.Permitted(v.Channels[i].ID) {
				v.Channels[i].Grantees = append(v.Channels[i].Grantees, c.ID)
			}
		}
	}
	return nil
}

func prefixOf(key string) string {
	if len(key) <= keyPrefixLen {
		return key
	}
	return key[:keyPrefixLen] + "…"
}

// --- masking ----------------------------------------------------------------

// maskSecrets replaces the credentials in a block's settings with a sentinel for
// display, and touches nothing else, so that text sent back unchanged is the
// text on disk. Only string values are masked: a non-string setting is not a
// password, and replacing one would produce a body that no longer type-checks.
func maskSecrets(body []byte) ([]byte, error) {
	values, err := settingValues(body)
	if err != nil {
		return nil, err
	}
	var masks []settingValue
	for _, v := range values {
		if v.secret && quotedValue(v.raw) {
			v.raw = maskedSecret
			masks = append(masks, v)
		}
	}
	return putValues(body, masks), nil
}

// settingValue is one value in a block's settings, as written.
type settingValue struct {
	start, end int
	name       string // lower case, dotted where it is nested
	raw        string
	text       string // decoded, for a string
	secret     bool
	parked     bool // in a commented-out setting
	from, to   int  // the whole setting it is part of, or the whole comment
}

// settingValues lists the values in a block's settings, commented-out ones
// included. The elements of a list each have an entry, all under the list's
// name.
func settingValues(body []byte) ([]settingValue, error) {
	var doc map[string]any
	if _, err := toml.Decode(string(body), &doc); err != nil {
		return nil, err
	}
	tokens, err := tomledit.Tokens(body)
	if err != nil {
		return nil, err
	}
	first, last := map[string]int{}, map[string]int{}
	for _, t := range tokens {
		if t.Path != nil {
			if _, seen := first[t.Path[0]]; !seen {
				first[t.Path[0]] = t.Start
			}
			last[t.Path[0]] = t.End
		}
	}
	var out []settingValue
	for _, t := range tokens {
		raw := string(body[t.Start:t.End])
		if t.Comment {
			// Only a comment with its line to itself is a setting commented out.
			// One beside a setting is a note, whatever it says.
			if t.Path != nil {
				continue
			}
			at, values := parkedValues(raw)
			for _, v := range values {
				v.start, v.end, v.parked = v.start+t.Start+at, v.end+t.Start+at, true
				v.from, v.to = t.Start, t.End
				out = append(out, v)
			}
			continue
		}
		v := settingValue{
			start: t.Start, end: t.End, raw: raw,
			name:   strings.ToLower(strings.Join(t.Path, ".")),
			secret: slices.ContainsFunc(t.Path, secretish),
			from:   first[t.Path[0]],
			to:     last[t.Path[0]],
		}
		if _, err := toml.Decode("v = "+raw, &doc); err != nil {
			return nil, err
		}
		v.text, _ = doc["v"].(string)
		out = append(out, v)
	}
	return out, nil
}

// parkedValues reads a comment as a commented-out setting, and returns none when
// it is prose. The offset is where in the comment the setting starts.
func parkedValues(comment string) (offset int, values []settingValue) {
	text := strings.TrimLeft(comment, "# \t")
	if text != "" {
		values, _ = settingValues([]byte(text))
	}
	return len(comment) - len(text), values
}

// putValues writes each value's raw text at its place in body.
func putValues(body []byte, values []settingValue) []byte {
	var out []byte
	last := 0
	for _, v := range values {
		out = append(append(out, body[last:v.start]...), v.raw...)
		last = v.end
	}
	return append(out, body[last:]...)
}

// quotedValue reports whether a raw TOML value is a string in any of the four
// spellings. Matching only `"` left `password = 'app-secret'` in the DOM, and
// counted a `"""` multi-line secret as maskable when only its opening delimiter
// was on the line being replaced.
func quotedValue(raw string) bool {
	return strings.HasPrefix(raw, `"`) || strings.HasPrefix(raw, `'`)
}

// lineMask decides what one value in a config line looks like on screen.
type lineMask func(name, raw string) string

// maskFor picks the mask a file's own text must pass through before a browser
// sees it.
//
// It asks which file rather than taking an argument so that the strict mask is
// what a caller gets by default: a preview added later for a file nobody
// considered here is over-masked at worst, instead of shipping credentials to
// the DOM because a parameter was forgotten.
func (s *Server) maskFor(f *confedit.File) lineMask {
	if f == s.Admin.Channels {
		return maskChannelSetting
	}
	return maskCallerValue
}

// maskChannelSetting blanks the credentials in channels.toml. Everything else
// in that file — servers, topics, from addresses — is what the operator opened
// the page to read, so only a secretish name is touched.
func maskChannelSetting(name, raw string) string {
	if raw == "" || !secretish(name) {
		return raw
	}
	return maskedValue
}

// maskCallerValue cuts a value in keys.toml down to what the caller list
// already shows.
//
// The rule is inverted here because the file is nothing but credentials: mask
// everything except the fields that demonstrably are not, and treat a value no
// field name could be attached to as a credential as well. A hand-written
// multi-line `key = [` array is exactly that case, and "I could not tell what
// this line was" must never resolve to "so here is the key".
func maskCallerValue(name, raw string) string {
	switch name {
	case "channels", "defaults":
		return raw
	}
	if raw == "" {
		return raw
	}
	// A prefix is what makes a diff checkable — it matches the line against the
	// row that asked for the change, which is the whole point of confirming.
	// Anything short enough that a prefix would give most of it away is blanked
	// instead; a 16-byte key is a poor key, but it is still a live one.
	if len(raw) > keyPrefixLen*2 {
		return prefixOf(raw)
	}
	return maskedValue
}

// maskDiff redacts a diff for display.
//
// Deliberately after Diff, never before it: masking the two files first would
// make a changed password diff as no change at all, and the operator would be
// told there was nothing to do while their edit sat unapplied. Diffing the real
// bytes and masking only the rendering keeps the line counts honest.
func maskDiff(d []confedit.DiffLine, mask lineMask) []confedit.DiffLine {
	out := make([]confedit.DiffLine, len(d))
	for i, l := range d {
		text := tomledit.MaskStrings([]byte(l.Text), mask)
		// MaskStrings leaves comments alone, and a setting that is commented out
		// is in one.
		if strings.HasPrefix(strings.TrimSpace(l.Text), "#") {
			if masked, err := maskSecrets(text); err == nil {
				text = masked
			}
		}
		out[i] = confedit.DiffLine{Op: l.Op, Text: string(text)}
	}
	return out
}

// unmaskSecrets puts real values back where the operator left the mask alone,
// in a setting or in one they have commented out. page is what the editor
// showed for original.
//
// A mask with no one value to stand for is refused, and so is any other bullet
// that was not on the page: it may be what is left of a mask, and what it stood
// for would be gone. The alternative is to guess, and a wrong guess writes over
// the only copy of the credential.
func unmaskSecrets(submitted, page, original, src []byte) ([]byte, error) {
	onDisk, err := settingValues(original)
	if err != nil {
		return nil, err
	}
	shown, err := settingValues(page)
	if err != nil {
		return nil, err
	}
	values, err := settingValues(submitted)
	if err != nil {
		return nil, fmt.Errorf("your edit: %w", err)
	}

	// What each mask on the page stood for, in order, and what is left of them.
	stored, before, after := map[string][]settingValue{}, map[string][]settingValue{}, map[string][]settingValue{}
	var pageMasks, masks []settingValue
	for i, v := range shown {
		if v.text == maskedValue {
			pageMasks = append(pageMasks, v)
			stored[v.name] = append(stored[v.name], onDisk[i])
			before[v.name] = append(before[v.name], v)
		}
	}
	for _, v := range values {
		if v.text == maskedValue {
			masks = append(masks, v)
			after[v.name] = append(after[v.name], v)
		} else if v.secret && strings.Contains(v.text, "•") {
			return nil, fmt.Errorf("%s has a • in it — type the whole value, put back %s to keep the one on disk, or edit the file by hand if the • belongs there", v.name, maskedSecret)
		}
	}

	if line, found := strayBullet(blankOut(submitted, masks), blankOut(page, pageMasks)); found {
		return nil, fmt.Errorf("%s has a • that would be saved as it is, and a hidden value may be lost with it — keep %s as the whole value of a setting, "+
			"or of one commented out on its own line, or edit the file by hand", placeOf(submitted, line), maskedSecret)
	}

	used := map[string]int{}
	for i, m := range masks {
		have := stored[m.name]
		if len(have) == 0 {
			return nil, fmt.Errorf("%s was left as %s but has no value on disk to keep — type a real one", m.name, maskedSecret)
		}
		// One value can only be the one meant. Several look alike on the page,
		// so they are kept only where nothing around them has changed either.
		if len(after[m.name]) != len(have) ||
			len(have) > 1 && !bytes.Equal(linesAround(page, before[m.name]), linesAround(submitted, after[m.name])) {
			return nil, fmt.Errorf("%s: it is not clear which hidden value each %s stands for — type them in full, or edit the file by hand",
				m.name, maskedSecret)
		}
		v := have[used[m.name]]
		used[m.name]++
		if v.secret && !m.parked && strings.Contains(v.text, maskedValue) {
			return nil, fmt.Errorf("%s holds the mask on disk rather than a credential — type the real one", m.name)
		}
		// Written back with other line endings, it would be another value.
		if tomledit.Normalise(v.raw, src) != v.raw {
			return nil, fmt.Errorf("%s mixes line endings on disk and cannot be kept from here — edit the file by hand", m.name)
		}
		masks[i].raw = v.raw
		if m.parked && strings.Contains(v.raw, "\n") {
			masks[i].raw = tomlString(v.text) // a comment is one line
		}
	}
	return putValues(submitted, masks), nil
}

// blankOut returns body with nothing where each of these values is.
func blankOut(body []byte, values []settingValue) []byte {
	values = slices.Clone(values)
	for i := range values {
		values[i].raw = ""
	}
	return putValues(body, values)
}

// linesAround returns the lines from the first of these values' settings to the
// last.
func linesAround(body []byte, values []settingValue) []byte {
	from, to := len(body), 0
	for _, v := range values {
		from, to = min(from, v.from), max(to, v.to)
	}
	from = bytes.LastIndexByte(body[:from], '\n') + 1
	if n := bytes.IndexByte(body[to:], '\n'); n >= 0 {
		return body[from : to+n]
	}
	return body[from:]
}

// strayBullet returns the line a bullet is on when that line was not on the page.
// Lines are taken in order, each once, so a copy of one that was there does not
// pass for it.
func strayBullet(text, page []byte) (line int, found bool) {
	left := strings.Split(string(page), "\n")
	for n, l := range strings.Split(string(text), "\n") {
		if !strings.Contains(l, "•") {
			continue
		}
		i := slices.Index(left, l)
		if i < 0 {
			return n + 1, true
		}
		left = left[i+1:]
	}
	return 0, false
}

// placeOf names a line of a block's settings, with the setting it belongs to if
// there is one.
func placeOf(body []byte, line int) string {
	tokens, _ := tomledit.Tokens(body) // the line number is enough without them
	for _, t := range tokens {
		first := 1 + bytes.Count(body[:t.Start], []byte("\n"))
		if last := first + bytes.Count(body[t.Start:t.End], []byte("\n")); first <= line && line <= last && t.Path != nil {
			return fmt.Sprintf("%s (line %d)", strings.Join(t.Path, "."), line)
		}
	}
	return fmt.Sprintf("line %d", line)
}

// --- helpers ----------------------------------------------------------------

// audit records a change and makes it live. Both are unconditional: a change
// nobody can attribute later is barely better than no change control at all.
// saved is what the edit wrote, handed to reload so the store can tell this
// save from a hand edit still being written.
func (s *Server) audit(r *http.Request, action, target string, reload func(saved []byte), saved []byte) {
	id, _, _ := s.Admin.Guard.Identity(r)
	s.Log.Append(dlog.Record{
		Kind:   "admin",
		Actor:  id.Email,
		Action: action,
		Detail: target,
	})
	s.Metrics.AdminChange(action)
	reload(saved)
}

// fail re-renders the dashboard with an error. The status is carried so a
// conflict reads as a conflict to anything scripting this.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	status := http.StatusBadRequest
	if errors.Is(err, confedit.ErrConflict) {
		status = http.StatusConflict
		err = fmt.Errorf("%w — someone edited it over SSH, or another tab saved first. Reload and reapply your change", err)
	}
	s.renderAdmin(w, r, &adminView{Error: err.Error()}, status)
}

func (s *Server) ok(w http.ResponseWriter, r *http.Request, notice string) {
	s.renderAdmin(w, r, &adminView{Notice: notice}, http.StatusOK)
}

// tomlString quotes a value for writing into a config file.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(&b, `\u%04X`, r)
				continue
			}
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func tomlStringArray(xs []string) string {
	quoted := make([]string, 0, len(xs))
	for _, x := range xs {
		quoted = append(quoted, tomlString(x))
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// newKey mints a bearer key. rand.Text is the stdlib's own
// "give me an unguessable string" and yields ~130 bits.
func newKey() string {
	return "nh_" + strings.ToLower(rand.Text())
}
